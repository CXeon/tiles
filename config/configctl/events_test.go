package configctl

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
		require.Equal(t, []config.Change{{Key: "number", ChangeType: config.ChangeTypeModified}}, event.Changes)
		val, err := loaded.GetInt("number")
		require.NoError(t, err)
		versions <- val
	}))
	activateNumberRelease(t, raw, loaded.cfg.Scope, releaseTwo, 2)
	require.Equal(t, 2, receiveInt(t, versions))
	activateNumberRelease(t, raw, loaded.cfg.Scope, releaseThree, 3)
	require.Equal(t, 3, receiveInt(t, versions))
}

func TestSlowHandlerDoesNotBlockSnapshotRefresh(t *testing.T) {
	client, raw := newLoadedTestClient(t)
	block := make(chan struct{})
	require.NoError(t, client.Watch(func(*config.ChangeEvent) { <-block }))
	activateNumberRelease(t, raw, client.cfg.Scope, releaseTwo, 2)
	activateNumberRelease(t, raw, client.cfg.Scope, releaseThree, 3)
	require.Eventually(t, func() bool {
		val, err := client.GetInt("number")
		return err == nil && val == 3
	}, 5*time.Second, 20*time.Millisecond)
	close(block)
}

func TestCloseStopsSyncAndRejectsFurtherWatch(t *testing.T) {
	client, _ := newLoadedTestClient(t)
	require.NoError(t, client.Close(context.Background()))
	require.ErrorIs(t, client.Watch(func(*config.ChangeEvent) {}), config.ErrClientClosed)
	require.NoError(t, client.Close(context.Background()))
}

func TestCloseRetryWaitsForLiveWorkersAfterTimeout(t *testing.T) {
	client, raw := newLoadedTestClient(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	require.NoError(t, client.Watch(func(*config.ChangeEvent) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	}))

	activateNumberRelease(t, raw, client.cfg.Scope, releaseTwo, 2)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, client.Close(shortCtx), context.DeadlineExceeded)

	// Retry Close with a longer timeout while handler is still blocked; then
	// unblock handler and confirm second Close actually waited until exit.
	retryDone := make(chan error, 1)
	go func() {
		retryDone <- client.Close(context.Background())
	}()

	select {
	case err := <-retryDone:
		t.Fatalf("second Close returned early before blocked handler finished: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-retryDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("second Close did not return after handler unblocked")
	}
}

func TestMultipleHandlersReceiveIsolatedEvents(t *testing.T) {
	client, raw := newLoadedTestClient(t)
	require.NoError(t, client.Watch(func(event *config.ChangeEvent) {
		event.Changes[0].Key = "mutated"
		event.Changes[0].ChangeType = config.ChangeTypeDeleted
	}))
	observed := make(chan config.Change, 1)
	require.NoError(t, client.Watch(func(event *config.ChangeEvent) {
		observed <- event.Changes[0]
	}))

	activateNumberRelease(t, raw, client.cfg.Scope, releaseTwo, 2)
	select {
	case got := <-observed:
		require.Equal(t, config.Change{Key: "number", ChangeType: config.ChangeTypeModified}, got)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second handler")
	}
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
		require.Len(t, event.Changes, 1)
		val, err := client.GetInt("number")
		require.NoError(t, err)
		values <- val
	}))
	activateNumberRelease(t, raw, client.cfg.Scope, releaseTwo, 2)
	require.Equal(t, 2, receiveInt(t, values))
	activateNumberRelease(t, raw, client.cfg.Scope, releaseThree, 3)
	require.Equal(t, 3, receiveInt(t, values))
	// Both events reached the panicking handler before the healthy one, and
	// both panics were captured by the worker instead of killing it.
	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 2, client.events.panics.Load())
}
