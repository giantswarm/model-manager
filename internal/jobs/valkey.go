package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	valkey "github.com/valkey-io/valkey-go"
)

const (
	activeJobTTL    = time.Minute
	jobPollInterval = time.Second
	jobHeartbeat    = 15 * time.Second
	maxSharedJobs   = 1024
	maxJobBytes     = 32 * 1024
)

var (
	errJobCapacity = errors.New("shared job capacity reached")
	createJob      = valkey.NewLuaScriptNoSha(`
local existing = redis.call('GET', KEYS[3])
if existing then return existing end
local now = redis.call('TIME')
local millis = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', millis)
if redis.call('ZCARD', KEYS[2]) >= tonumber(ARGV[4]) then return '' end
redis.call('HSET', KEYS[1], 'record', ARGV[1])
redis.call('PEXPIRE', KEYS[1], ARGV[3])
redis.call('SET', KEYS[3], ARGV[2], 'PX', ARGV[3])
redis.call('ZADD', KEYS[2], millis + tonumber(ARGV[3]), ARGV[2])
return ARGV[2]
`)
	saveJob = valkey.NewLuaScriptNoSha(`
if redis.call('GET', KEYS[3]) ~= ARGV[2] or redis.call('EXISTS', KEYS[1]) == 0 then return -1 end
local now = redis.call('TIME')
local millis = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call('HSET', KEYS[1], 'record', ARGV[1])
redis.call('PEXPIRE', KEYS[1], ARGV[3])
redis.call('ZADD', KEYS[2], millis + tonumber(ARGV[3]), ARGV[2])
if ARGV[4] == '1' then
  redis.call('DEL', KEYS[3])
else
  redis.call('PEXPIRE', KEYS[3], ARGV[3])
end
return redis.call('HEXISTS', KEYS[1], 'cancel')
`)
	checkJob = valkey.NewLuaScriptNoSha(`
if redis.call('EXISTS', KEYS[1]) == 0 then return -1 end
return redis.call('HEXISTS', KEYS[1], 'cancel')
`)
	cancelJob = valkey.NewLuaScriptNoSha(`
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
redis.call('HSET', KEYS[1], 'cancel', '1')
return 1
`)
	listJobs = valkey.NewLuaScriptNoSha(`
local now = redis.call('TIME')
local millis = now[1] * 1000 + math.floor(now[2] / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', millis)
return redis.call('ZRANGE', KEYS[1], 0, -1)
`)
)

// ValkeyStore stores job snapshots and cancellation requests for all replicas.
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

// NewValkeyStore uses the installation's model-manager ACL user and key prefix.
func NewValkeyStore(client valkey.Client, prefix string) *ValkeyStore {
	return &ValkeyStore{client: client, prefix: prefix + "jobs:{model-manager-jobs}:"}
}

func (s *ValkeyStore) jobKey(id string) string { return s.prefix + "record:" + id }

func (s *ValkeyStore) index() string { return s.prefix + "index" }

func (s *ValkeyStore) keys(id, operation string) []string {
	return []string{s.jobKey(id), s.index(), s.prefix + "active:" + operation}
}

func (s *ValkeyStore) lookup(ctx context.Context, id string) (jobRecord, error) {
	out, err := s.client.Do(ctx, s.client.B().Hget().Key(s.jobKey(id)).Field("record").Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return jobRecord{}, ErrNotFound
	}
	if err != nil {
		return jobRecord{}, fmt.Errorf("reading shared job: %w", err)
	}
	var record jobRecord
	if err := json.Unmarshal([]byte(out), &record); err != nil {
		return jobRecord{}, fmt.Errorf("decoding shared job: %w", err)
	}
	return record, nil
}

func (s *ValkeyStore) start(ctx context.Context, record jobRecord, operation string) (string, error) {
	data, err := encodeJob(record)
	if err != nil {
		return "", err
	}
	id, err := createJob.Exec(ctx, s.client, s.keys(record.Job.ID, operation),
		[]string{data, record.Job.ID, fmt.Sprint(activeJobTTL.Milliseconds()), fmt.Sprint(maxSharedJobs)}).ToString()
	if err == nil && id == "" {
		err = errJobCapacity
	}
	return id, err
}

func (s *ValkeyStore) save(ctx context.Context, record jobRecord, operation string, retention time.Duration) (bool, error) {
	data, err := encodeJob(record)
	if err != nil {
		return false, err
	}
	ttl, finished := activeJobTTL, "0"
	if record.Job.Done() {
		ttl, finished = retention, "1"
	}
	status, err := saveJob.Exec(ctx, s.client, s.keys(record.Job.ID, operation),
		[]string{data, record.Job.ID, fmt.Sprint(max(ttl.Milliseconds(), 1)), finished}).AsInt64()
	if err == nil && status < 0 {
		err = ErrNotFound
	}
	return status == 1, err
}

func encodeJob(record jobRecord) (string, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	if len(data) > maxJobBytes {
		return "", errors.New("shared job exceeds the maximum record size")
	}
	return string(data), nil
}

func (s *ValkeyStore) cancellationRequested(ctx context.Context, id string) (bool, error) {
	status, err := checkJob.Exec(ctx, s.client, []string{s.jobKey(id)}, nil).AsInt64()
	if err == nil && status < 0 {
		return false, ErrNotFound
	}
	return status == 1, err
}

func (s *ValkeyStore) cancel(ctx context.Context, id string) error {
	found, err := cancelJob.Exec(ctx, s.client, []string{s.jobKey(id)}, nil).AsInt64()
	if err == nil && found == 0 {
		return ErrNotFound
	}
	return err
}

func (s *ValkeyStore) list(ctx context.Context) ([]jobRecord, error) {
	ids, err := listJobs.Exec(ctx, s.client, []string{s.index()}, nil).AsStrSlice()
	if err != nil {
		return nil, err
	}
	records := make([]jobRecord, 0, len(ids))
	commands := make([]valkey.Completed, 0, len(ids))
	for _, id := range ids {
		commands = append(commands, s.client.B().Hget().Key(s.jobKey(id)).Field("record").Build())
	}
	if len(commands) == 0 {
		return records, nil
	}
	for _, result := range s.client.DoMulti(ctx, commands...) {
		raw, err := result.ToString()
		if valkey.IsValkeyNil(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var record jobRecord
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}
