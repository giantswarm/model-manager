package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/giantswarm/model-manager/internal/backend"
)

// storeTimeout bounds one call to the shared store.
const storeTimeout = 2 * time.Second

func sharedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, storeTimeout)
}

func sharedError(err error) error {
	switch {
	case err == nil, errors.Is(err, ErrNotFound), errors.Is(err, context.Canceled):
		return err
	default:
		return fmt.Errorf("%w: shared job state: %w", backend.ErrUnavailable, err)
	}
}

// runShared runs the job and, beside it, writes its state to the store: on
// every change and at least every jobHeartbeat. It cancels the job when a
// replica asked to, when the record is gone, or when it could not write for
// half of runningJobTTL, so no job runs that the other replicas no longer see.
func (m *Manager) runShared(ctx context.Context, id, owner, operation string, cancel context.CancelFunc, fn RunFunc) {
	watchContext, stopWatch := context.WithCancel(context.WithoutCancel(ctx))
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		ticker := time.NewTicker(jobPollInterval)
		defer ticker.Stop()
		lastSaved := time.Now()
		var lastSnapshot string
		for {
			select {
			case <-watchContext.Done():
				return
			case <-ticker.C:
			}
			job, err := m.Get(id)
			if err != nil {
				cancel()
				return
			}
			current := digest(job)
			callContext, stopCall := sharedContext(watchContext)
			var cancelled bool
			if current != lastSnapshot || time.Since(lastSaved) >= jobHeartbeat {
				cancelled, err = m.store.save(callContext, jobRecord{Job: job, Scope: job.Scope, Owner: owner}, operation, m.retention, m.maxJobs)
				if err == nil {
					lastSnapshot, lastSaved = current, time.Now()
				}
			} else {
				cancelled, err = m.store.cancellationRequested(callContext, id)
			}
			stopCall()
			switch {
			case err == nil:
				if cancelled {
					cancel()
				}
			case errors.Is(err, ErrNotFound), time.Since(lastSaved) >= runningJobTTL/2:
				cancel()
				return
			}
		}
	}()
	m.run(ctx, id, fn)
	stopWatch()
	<-watched
	finishContext, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFinish()
	for {
		err := m.publish(finishContext, id, owner, operation)
		if err == nil || errors.Is(err, ErrNotFound) {
			return
		}
		select {
		case <-finishContext.Done():
			slog.WarnContext(ctx, "persisting job outcome failed", "job", id)
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (m *Manager) publish(ctx context.Context, id, owner, operation string) error {
	job, err := m.Get(id)
	if err != nil {
		return err
	}
	ctx, cancel := sharedContext(ctx)
	defer cancel()
	_, err = m.store.save(ctx, jobRecord{Job: job, Scope: job.Scope, Owner: owner}, operation, m.retention, m.maxJobs)
	return err
}

// ListAll returns every job, newest first, whoever started it and on whichever
// replica: the application's own coordination, never a caller's answer.
func (m *Manager) ListAll(ctx context.Context) ([]Job, error) {
	if m.store == nil {
		return m.List(), nil
	}
	ctx, cancel := sharedContext(ctx)
	defer cancel()
	records, err := m.store.list(ctx)
	if err != nil {
		return nil, sharedError(err)
	}
	result := make([]Job, 0, len(records))
	for _, record := range records {
		result = append(result, record.snapshot())
	}
	sort.Slice(result, func(i, j int) bool { return jobBefore(result[i], result[j]) })
	return result, nil
}

// lookupShared answers the application's own duplicate start, which has no
// caller whose access GetFor could check.
func (m *Manager) lookupShared(ctx context.Context, id string) (Job, bool, error) {
	ctx, stop := sharedContext(ctx)
	defer stop()
	record, err := m.store.lookup(ctx, id)
	if err != nil {
		return Job{}, false, sharedError(err)
	}
	return record.snapshot(), false, nil
}

func (m *Manager) cancelShared(ctx context.Context, id string) (Job, error) {
	ctx, stop := sharedContext(ctx)
	defer stop()
	record, err := m.store.lookup(ctx, id)
	if err != nil {
		return Job{}, sharedError(err)
	}
	job := record.snapshot()
	if job.Done() {
		return job, nil
	}
	if err := m.store.requestCancellation(ctx, id); err != nil {
		return Job{}, sharedError(err)
	}
	m.mu.Lock()
	running := m.jobs[id]
	m.mu.Unlock()
	if running != nil {
		running.cancel()
	}
	return job, nil
}

func (m *Manager) awaitShared(ctx context.Context, id string) (Job, error) {
	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()
	for {
		callContext, stop := sharedContext(ctx)
		record, err := m.store.lookup(callContext, id)
		stop()
		if err != nil {
			return Job{}, sharedError(err)
		}
		if job := record.snapshot(); job.Done() {
			return job, nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return Job{}, ctx.Err()
		}
	}
}
