package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	valkey "github.com/valkey-io/valkey-go"
)

const (
	// runningJobTTL is how long a running job's record outlives its last
	// heartbeat: a replica that stops writing loses its jobs after it.
	runningJobTTL     = time.Minute
	jobPollInterval   = time.Second
	jobHeartbeat      = 15 * time.Second
	maxJobRecordBytes = 32 * 1024
)

// The scripts use only commands the platform grants each manager's Valkey user
// (agent-platform.managerValkey): GET, SET, DEL, EXISTS, ZADD, ZRANGE, ZREM,
// ZREMRANGEBYSCORE and EVAL. Times are the calling replica's clock in
// milliseconds; Valkey's own TTLs decide expiry, the scores only prune the
// indexes.
var (
	// KEYS: record, index, running. ARGV: record, id, ttl, now.
	startJobScript = valkey.NewLuaScriptNoSha(`
local existing = redis.call('GET', KEYS[3])
if existing then return existing end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])
redis.call('SET', KEYS[3], ARGV[2], 'PX', ARGV[3])
redis.call('ZADD', KEYS[2], tonumber(ARGV[4]) + tonumber(ARGV[3]), ARGV[2])
return ARGV[2]
`)
	// KEYS: record, index, running, cancellation, finished.
	// ARGV: record, id, ttl, now, finished (1 or 0).
	// Returns -1 once another job runs the operation or the record expired, else
	// whether a replica asked to cancel it.
	saveJobScript = valkey.NewLuaScriptNoSha(`
if redis.call('GET', KEYS[3]) ~= ARGV[2] or redis.call('EXISTS', KEYS[1]) == 0 then return -1 end
local now = tonumber(ARGV[4])
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])
redis.call('ZADD', KEYS[2], now + tonumber(ARGV[3]), ARGV[2])
local cancelled = redis.call('EXISTS', KEYS[4])
if ARGV[5] == '1' then
  redis.call('DEL', KEYS[3], KEYS[4])
  redis.call('ZADD', KEYS[5], now, ARGV[2])
else
  redis.call('SET', KEYS[3], ARGV[2], 'PX', ARGV[3])
end
return cancelled
`)
	// KEYS: record, cancellation. Returns -1 once the record expired.
	cancellationScript = valkey.NewLuaScriptNoSha(`
if redis.call('EXISTS', KEYS[1]) == 0 then return -1 end
return redis.call('EXISTS', KEYS[2])
`)
	// KEYS: record, cancellation. ARGV: ttl. Returns 0 once the record expired.
	cancelJobScript = valkey.NewLuaScriptNoSha(`
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
redis.call('SET', KEYS[2], '1', 'PX', ARGV[1])
return 1
`)
	// KEYS: index. ARGV: now.
	listJobsScript = valkey.NewLuaScriptNoSha(`
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', ARGV[1])
return redis.call('ZRANGE', KEYS[1], 0, -1)
`)
	// KEYS: finished, index. ARGV: oldest kept finish time, kept count.
	// Returns the ids dropped from both indexes.
	trimFinishedScript = valkey.NewLuaScriptNoSha(`
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', '(' .. ARGV[1])
local excess = redis.call('ZCARD', KEYS[1]) - tonumber(ARGV[2])
if excess <= 0 then return {} end
local dropped = redis.call('ZRANGE', KEYS[1], 0, excess - 1)
redis.call('ZREM', KEYS[1], unpack(dropped))
redis.call('ZREM', KEYS[2], unpack(dropped))
return dropped
`)
)

// ValkeyStore keeps job records and cancellation requests where every replica
// reads them. All keys share one hash slot, so the scripts run on a cluster.
type ValkeyStore struct {
	client valkey.Client
	prefix string
}

type jobRecord struct {
	Job   Job
	Scope string
	Owner string
}

func (r jobRecord) snapshot() Job {
	r.Job.Scope = r.Scope
	return r.Job
}

func digest(value any) string {
	data, _ := json.Marshal(value)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// NewValkeyStore keeps its keys under prefix, the key prefix of the Valkey
// user the installation gives model-manager.
func NewValkeyStore(client valkey.Client, prefix string) *ValkeyStore {
	return &ValkeyStore{client: client, prefix: prefix + "jobs:{jobs}:"}
}

func (s *ValkeyStore) recordKey(id string) string       { return s.prefix + "record:" + id }
func (s *ValkeyStore) cancellationKey(id string) string { return s.prefix + "cancel:" + id }
func (s *ValkeyStore) runningKey(operation string) string {
	return s.prefix + "running:" + operation
}
func (s *ValkeyStore) indexKey() string    { return s.prefix + "index" }
func (s *ValkeyStore) finishedKey() string { return s.prefix + "finished" }

func milliseconds(d time.Duration) string { return strconv.FormatInt(max(d.Milliseconds(), 1), 10) }

func now() string { return strconv.FormatInt(time.Now().UnixMilli(), 10) }

func (s *ValkeyStore) lookup(ctx context.Context, id string) (jobRecord, error) {
	raw, err := s.client.Do(ctx, s.client.B().Get().Key(s.recordKey(id)).Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return jobRecord{}, ErrNotFound
	}
	if err != nil {
		return jobRecord{}, fmt.Errorf("reading job %s: %w", id, err)
	}
	return decodeJob(raw)
}

// start records a new running job unless the same operation already runs, and
// returns the id of the job that runs it.
func (s *ValkeyStore) start(ctx context.Context, record jobRecord, operation string) (string, error) {
	data, err := encodeJob(record)
	if err != nil {
		return "", err
	}
	keys := []string{s.recordKey(record.Job.ID), s.indexKey(), s.runningKey(operation)}
	return startJobScript.Exec(ctx, s.client, keys, []string{data, record.Job.ID, milliseconds(runningJobTTL), now()}).ToString()
}

// save writes the job's current state and reports whether a replica asked to
// cancel it. A finished job is kept for retention, and only the newest
// maxFinished finished jobs are listed.
func (s *ValkeyStore) save(ctx context.Context, record jobRecord, operation string, retention time.Duration, maxFinished int) (bool, error) {
	data, err := encodeJob(record)
	if err != nil {
		return false, err
	}
	id := record.Job.ID
	ttl, finished := runningJobTTL, "0"
	if record.Job.Done() {
		ttl, finished = retention, "1"
	}
	keys := []string{s.recordKey(id), s.indexKey(), s.runningKey(operation), s.cancellationKey(id), s.finishedKey()}
	status, err := saveJobScript.Exec(ctx, s.client, keys, []string{data, id, milliseconds(ttl), now(), finished}).AsInt64()
	if err != nil {
		return false, err
	}
	if status < 0 {
		return false, ErrNotFound
	}
	if finished == "1" {
		if err := s.trimFinished(ctx, retention, maxFinished); err != nil {
			return false, err
		}
	}
	return status == 1, nil
}

func (s *ValkeyStore) trimFinished(ctx context.Context, retention time.Duration, keep int) error {
	oldest := strconv.FormatInt(time.Now().Add(-retention).UnixMilli(), 10)
	dropped, err := trimFinishedScript.Exec(ctx, s.client, []string{s.finishedKey(), s.indexKey()}, []string{oldest, strconv.Itoa(keep)}).AsStrSlice()
	if err != nil || len(dropped) == 0 {
		return err
	}
	keys := make([]string, 0, len(dropped))
	for _, id := range dropped {
		keys = append(keys, s.recordKey(id))
	}
	return s.client.Do(ctx, s.client.B().Del().Key(keys...).Build()).Error()
}

func (s *ValkeyStore) cancellationRequested(ctx context.Context, id string) (bool, error) {
	status, err := cancellationScript.Exec(ctx, s.client, []string{s.recordKey(id), s.cancellationKey(id)}, nil).AsInt64()
	if err != nil {
		return false, err
	}
	if status < 0 {
		return false, ErrNotFound
	}
	return status == 1, nil
}

func (s *ValkeyStore) requestCancellation(ctx context.Context, id string) error {
	found, err := cancelJobScript.Exec(ctx, s.client, []string{s.recordKey(id), s.cancellationKey(id)}, []string{milliseconds(runningJobTTL)}).AsInt64()
	if err == nil && found == 0 {
		return ErrNotFound
	}
	return err
}

func (s *ValkeyStore) list(ctx context.Context) ([]jobRecord, error) {
	ids, err := listJobsScript.Exec(ctx, s.client, []string{s.indexKey()}, []string{now()}).AsStrSlice()
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	commands := make(valkey.Commands, 0, len(ids))
	for _, id := range ids {
		commands = append(commands, s.client.B().Get().Key(s.recordKey(id)).Build())
	}
	records := make([]jobRecord, 0, len(ids))
	for _, result := range s.client.DoMulti(ctx, commands...) {
		raw, err := result.ToString()
		if valkey.IsValkeyNil(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		record, err := decodeJob(raw)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

func encodeJob(record jobRecord) (string, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	if len(data) > maxJobRecordBytes {
		return "", errors.New("job record exceeds the maximum size")
	}
	return string(data), nil
}

func decodeJob(raw string) (jobRecord, error) {
	var record jobRecord
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return jobRecord{}, fmt.Errorf("decoding job record: %w", err)
	}
	return record, nil
}
