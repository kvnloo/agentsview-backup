package sync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWatcherOnObservedBatchDeliversWhileDispatchPaused(t *testing.T) {
	backend := newFakeWatchBackend()
	primaryCalled := make(chan WatchBatch, 4)
	observed := make(chan WatchBatch, 4)

	watcher, err := newWatcherWithBackendOptions(
		time.Hour,
		time.Hour,
		func(_ context.Context, batch WatchBatch) error {
			primaryCalled <- batch
			return nil
		},
		backend,
		defaultWatchBatchMaxEntries,
		defaultWatchBatchMaxPathBytes,
		WatcherOptions{
			OnObservedBatch: func(batch WatchBatch) {
				observed <- batch
			},
		},
	)
	require.NoError(t, err)
	require.NoError(t, watcher.StartCollecting())
	t.Cleanup(watcher.Stop)

	// Primary dispatch is paused (StartCollecting), yet observed events arrive
	// immediately on the secondary observer without a second watcher.
	backend.events <- backendEvent{
		Path: "/sessions/a.jsonl",
		Root: "/sessions",
		Op:   backendOpWrite,
	}

	select {
	case batch := <-observed:
		assert.Equal(t, []string{"/sessions/a.jsonl"}, batch.Paths)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for observed batch")
	}

	select {
	case batch := <-primaryCalled:
		require.FailNowf(t, "primary callback should stay paused", "got %+v", batch)
	default:
	}

	// Handoff path (used by native macOS FSEvents) also notifies the observer.
	watcher.eventSink.TryAccumulate(func(add func(backendEvent) bool) bool {
		return add(backendEvent{
			Path: "/sessions/b.jsonl",
			Root: "/sessions",
			Op:   backendOpWrite,
		})
	})

	select {
	case batch := <-observed:
		assert.Equal(t, []string{"/sessions/b.jsonl"}, batch.Paths)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for handoff observed batch")
	}

	// A subsequent lifecycle-bearing handoff batch (e.g. macOS FSEvents
	// recovery/root-reconcile) must not panic on the mirror's lifecycle map,
	// must strip lifecycle tokens from the observed batch, and must preserve
	// the lifecycle token for the primary watcher consumer.
	gate := &recordingLifecycleGate{acknowledged: make(chan uint64, 1)}
	token := backendLifecycleToken{gate: gate, generation: 42}
	watcher.eventSink.RetainAuthoritative(token)

	select {
	case batch := <-observed:
		assert.True(t, batch.FullSync)
		assert.Empty(t, batch.lifecycleTokens)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for lifecycle-bearing handoff batch")
	}

	watcher.OpenDispatch()
	select {
	case batch := <-primaryCalled:
		assert.True(t, batch.FullSync)
		assert.Equal(t, []backendLifecycleToken{token}, batch.lifecycleTokens)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for primary dispatch")
	}
}
