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

func sharedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 2*time.Second)
}

func sharedError(err error) error {
	switch {
	case err == nil, errors.Is(err, ErrNotFound), errors.Is(err, context.Canceled):
		return err
	default:
		return fmt.Errorf("%w: shared job state: %w", backend.ErrUnavailable, err)
	}
}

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
			storageContext, stopStorage := sharedContext(watchContext)
			var cancelled bool
			if current != lastSnapshot || time.Since(lastSaved) >= jobHeartbeat {
				cancelled, err = m.shared.save(storageContext, jobRecord{Job: job, Scope: job.Scope, Owner: owner}, operation, m.retention)
				if err == nil {
					lastSnapshot, lastSaved = current, time.Now()
				}
			} else {
				cancelled, err = m.shared.cancellationRequested(storageContext, id)
			}
			stopStorage()
			switch {
			case err == nil:
				if cancelled {
					cancel()
				}
			case errors.Is(err, ErrNotFound), time.Since(lastSaved) >= activeJobTTL/2:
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
		_, err := m.publish(finishContext, id, owner, operation)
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

func (m *Manager) publish(ctx context.Context, id, owner, operation string) (bool, error) {
	job, err := m.Get(id)
	if err != nil {
		return false, err
	}
	ctx, cancel := sharedContext(ctx)
	defer cancel()
	return m.shared.save(ctx, jobRecord{Job: job, Scope: job.Scope, Owner: owner}, operation, m.retention)
}

// CoordinationJobs includes jobs started by other replicas for internal backend coordination.
func (m *Manager) CoordinationJobs(ctx context.Context) ([]Job, error) {
	if m.shared == nil {
		return m.List(), nil
	}
	ctx, cancel := sharedContext(ctx)
	defer cancel()
	records, err := m.shared.list(ctx)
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

// CancelContext cancels an internal operation without applying caller ownership.
func (m *Manager) CancelContext(ctx context.Context, id string) (Job, error) {
	if m.shared == nil {
		return m.Cancel(id)
	}
	ctx, stop := sharedContext(ctx)
	defer stop()
	record, err := m.shared.lookup(ctx, id)
	if err != nil {
		return Job{}, sharedError(err)
	}
	job := record.snapshot()
	if !job.Done() {
		if err := m.shared.cancel(ctx, id); err != nil {
			return Job{}, sharedError(err)
		}
		m.mu.Lock()
		runner := m.jobs[id]
		m.mu.Unlock()
		if runner != nil {
			runner.cancel()
		}
	}
	return job, nil
}

func (m *Manager) awaitShared(ctx context.Context, id string) (Job, error) {
	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()
	for {
		storageContext, stop := sharedContext(ctx)
		record, err := m.shared.lookup(storageContext, id)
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
