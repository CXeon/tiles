package etcd

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/stretchr/testify/require"
)

func TestWatchRequiresLoadAndDeliversChangesInOrder(t *testing.T) {
	client := New(testClientConfig(t, []string{"127.0.0.1:1"}, testScope()))
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	require.ErrorIs(t, client.Watch(func(*config.ChangeEvent) {}), config.ErrNotLoaded)
	loaded, raw := newLoadedTestClient(t)
	versions := make(chan int, 2)
	require.NoError(t, loaded.Watch(func(event *config.ChangeEvent) {
		versions <- int(event.Changes[0].NewValue.(float64))
	}))
	activateNumberRelease(t, raw, loaded.cfg.Scope, releaseTwo, 2)
	activateNumberRelease(t, raw, loaded.cfg.Scope, releaseThree, 3)
	require.Equal(t, 2, receiveInt(t, versions))
	require.Equal(t, 3, receiveInt(t, versions))
}

func TestSlowHandlerDoesNotBlockSnapshotRefresh(t *testing.T) {
	client, raw := newLoadedTestClient(t)
	block := make(chan struct{})
	require.NoError(t, client.Watch(func(*config.ChangeEvent) { <-block }))
	activateNumberRelease(t, raw, client.cfg.Scope, releaseTwo, 2)
	activateNumberRelease(t, raw, client.cfg.Scope, releaseThree, 3)
	require.Eventually(t, func() bool { return client.GetInt("number") == 3 }, 5*time.Second, 20*time.Millisecond)
	close(block)
}

func TestCloseStopsSyncAndRejectsFurtherWatch(t *testing.T) {
	client, _ := newLoadedTestClient(t)
	require.NoError(t, client.Close(context.Background()))
	require.ErrorIs(t, client.Watch(func(*config.ChangeEvent) {}), ErrClientClosed)
	require.NoError(t, client.Close(context.Background()))
}

// TestPanickingHandlerDoesNotStopDelivery verifies the worker's panic
// isolation: a handler that panics is skipped for the rest of that event,
// while later handlers and later events keep being delivered in order.
func TestPanickingHandlerDoesNotStopDelivery(t *testing.T) {
	client, raw := newLoadedTestClient(t)
	var calls atomic.Int64
	require.NoError(t, client.Watch(func(*config.ChangeEvent) {
		calls.Add(1)
		panic("handler exploded")
	}))
	values := make(chan int, 2)
	require.NoError(t, client.Watch(func(event *config.ChangeEvent) {
		values <- int(event.Changes[0].NewValue.(float64))
	}))
	activateNumberRelease(t, raw, client.cfg.Scope, releaseTwo, 2)
	activateNumberRelease(t, raw, client.cfg.Scope, releaseThree, 3)
	require.Equal(t, 2, receiveInt(t, values))
	require.Equal(t, 3, receiveInt(t, values))
	// Both events reached the panicking handler before the healthy one, and
	// both panics were captured by the worker instead of killing it.
	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 2, client.events.panics.Load())
}
