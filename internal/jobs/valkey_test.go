package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/jobs/valkeytest"
)

func sharedManager(t *testing.T, opts ...Option) (*Manager, *ValkeyStore) {
	t.Helper()
	prefix := valkeytest.Prefix()
	store := NewValkeyStore(valkeytest.Client(t, prefix), prefix)
	m := NewManager(append([]Option{WithValkey(store)}, opts...)...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, m.Shutdown(ctx))
	})
	return m, store
}

func startShared(t *testing.T, m *Manager, model string, fn RunFunc) Job {
	t.Helper()
	job, created, err := m.Start(StartRequest{Type: TypePull, Backend: "ollama", Model: model, Scope: "static:test", ApplicationOwned: true}, fn)
	require.NoError(t, err)
	require.True(t, created)
	return job
}

func TestValkeyKeepsTheNewestFinishedJobs(t *testing.T) {
	m, _ := sharedManager(t, WithMaxJobs(2))
	finish := func(context.Context, func(backend.Progress)) (any, error) { return nil, nil }
	var ids []string
	for _, model := range []string{"first", "second", "third"} {
		job := startShared(t, m, model, finish)
		_, err := m.Await(t.Context(), job.ID)
		require.NoError(t, err)
		ids = append(ids, job.ID)
	}
	listed, err := m.ListAll(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 2)
	require.ElementsMatch(t, ids[1:], []string{listed[0].ID, listed[1].ID})
	_, err = m.store.lookup(t.Context(), ids[0])
	require.ErrorIs(t, err, ErrNotFound)
}

func TestValkeyCancelsAJobWhoseRecordIsGone(t *testing.T) {
	m, store := sharedManager(t)
	block := func(ctx context.Context, _ func(backend.Progress)) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	job := startShared(t, m, "orphan", block)
	require.NoError(t, store.client.Do(t.Context(), store.client.B().Del().Key(store.recordKey(job.ID)).Build()).Error())
	require.Eventually(t, func() bool {
		current, err := m.Get(job.ID)
		return err == nil && current.Phase == PhaseCancelled
	}, 5*time.Second, 50*time.Millisecond)
}

func TestValkeyCancelReachesTheRunningReplica(t *testing.T) {
	prefix := valkeytest.Prefix()
	newReplica := func() *Manager {
		m := NewManager(WithValkey(NewValkeyStore(valkeytest.Client(t, prefix), prefix)))
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, m.Shutdown(ctx))
		})
		return m
	}
	first, second := newReplica(), newReplica()
	block := func(ctx context.Context, _ func(backend.Progress)) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	running := startShared(t, first, "model", block)
	duplicate, created, err := second.Start(StartRequest{Type: TypePull, Backend: "ollama", Model: "model", Scope: "static:test", ApplicationOwned: true}, block)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, running.ID, duplicate.ID)
	other, err := second.ListAll(t.Context())
	require.NoError(t, err)
	require.Equal(t, running.ID, other[0].ID)
	cancelled, err := second.Cancel(t.Context(), running.ID)
	require.NoError(t, err)
	require.Equal(t, running.ID, cancelled.ID)
	require.Eventually(t, func() bool {
		job, err := first.Get(running.ID)
		return err == nil && job.Phase == PhaseCancelled
	}, 5*time.Second, 50*time.Millisecond)
}
