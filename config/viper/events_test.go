package viper

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func waitCh(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting: %s", msg)
	}
}

func waitWG(t *testing.T, wg *sync.WaitGroup, msg string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	waitCh(t, done, msg)
}

func TestEventQueueDeliversInFIFOAndHandlerOrder(t *testing.T) {
	q := newEventQueue()
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go q.run(ctx, done)

	var mu sync.Mutex
	var got []string
	var wg sync.WaitGroup
	wg.Add(4)

	record := func(label string) config.ChangeHandler {
		return func(ev *config.ChangeEvent) {
			defer wg.Done()
			key := ""
			if ev != nil && len(ev.Changes) > 0 {
				key = ev.Changes[0].Key
			}
			mu.Lock()
			got = append(got, label+":"+key)
			mu.Unlock()
		}
	}

	ev1 := &config.ChangeEvent{Changes: []config.Change{{Key: "first", ChangeType: config.ChangeTypeModified}}}
	ev2 := &config.ChangeEvent{Changes: []config.Change{{Key: "second", ChangeType: config.ChangeTypeAdded}}}

	require.True(t, q.enqueue(queuedEvent{
		event:    ev1,
		handlers: []config.ChangeHandler{record("e1-h1"), record("e1-h2")},
	}))
	require.True(t, q.enqueue(queuedEvent{
		event:    ev2,
		handlers: []config.ChangeHandler{record("e2-h1"), record("e2-h2")},
	}))

	waitWG(t, &wg, "all event handlers")

	mu.Lock()
	assert.Equal(t, []string{"e1-h1:first", "e1-h2:first", "e2-h1:second", "e2-h2:second"}, got)
	mu.Unlock()

	q.close()
	waitCh(t, done, "worker exit after close")

	t.Run("compacts queue across many FIFO items", func(t *testing.T) {
		q2 := newEventQueue()
		done2 := make(chan struct{})
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()

		go q2.run(ctx2, done2)

		const total = 150
		var gotMu sync.Mutex
		gotIdx := make([]string, 0, total)
		var allWG sync.WaitGroup
		allWG.Add(total)

		for i := 0; i < total; i++ {
			key := string(rune('a' + (i % 26)))
			expected := key
			require.True(t, q2.enqueue(queuedEvent{
				event: &config.ChangeEvent{Changes: []config.Change{{Key: expected, ChangeType: config.ChangeTypeModified}}},
				handlers: []config.ChangeHandler{
					nil,
					func(ev *config.ChangeEvent) {
						defer allWG.Done()
						gotMu.Lock()
						gotIdx = append(gotIdx, ev.Changes[0].Key)
						gotMu.Unlock()
					},
				},
			}))
		}

		waitWG(t, &allWG, "150 FIFO items")
		gotMu.Lock()
		require.Len(t, gotIdx, total)
		for i := 0; i < total; i++ {
			assert.Equal(t, string(rune('a'+(i%26))), gotIdx[i])
		}
		gotMu.Unlock()

		q2.close()
		waitCh(t, done2, "worker exit after close")
	})
}

func TestEventQueueIsolatesHandlerPanic(t *testing.T) {
	q := newEventQueue()
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go q.run(ctx, done)

	var mu sync.Mutex
	var got []string
	var wg sync.WaitGroup
	wg.Add(2)

	ev1 := &config.ChangeEvent{Changes: []config.Change{{Key: "k1", ChangeType: config.ChangeTypeModified}}}
	ev2 := &config.ChangeEvent{Changes: []config.Change{{Key: "k2", ChangeType: config.ChangeTypeAdded}}}

	require.True(t, q.enqueue(queuedEvent{
		event: ev1,
		handlers: []config.ChangeHandler{
			func(*config.ChangeEvent) {
				panic("secret-boom")
			},
			func(*config.ChangeEvent) {
				defer wg.Done()
				mu.Lock()
				got = append(got, "e1-h2")
				mu.Unlock()
			},
		},
	}))
	require.True(t, q.enqueue(queuedEvent{
		event: ev2,
		handlers: []config.ChangeHandler{
			func(*config.ChangeEvent) {
				defer wg.Done()
				mu.Lock()
				got = append(got, "e2-h1")
				mu.Unlock()
			},
		},
	}))

	waitWG(t, &wg, "non-panicking handlers")

	mu.Lock()
	assert.Equal(t, []string{"e1-h2", "e2-h1"}, got)
	mu.Unlock()
	assert.Equal(t, int64(1), q.panics.Load())

	q.close()
	waitCh(t, done, "worker exit after close")
}

func TestEventQueueCloseStopsWorkerAndDiscardsPending(t *testing.T) {
	q := newEventQueue()
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go q.run(ctx, done)

	started := make(chan struct{})
	release := make(chan struct{})
	var pendingCalled atomic.Bool

	require.True(t, q.enqueue(queuedEvent{
		event: &config.ChangeEvent{Changes: []config.Change{{Key: "blocking", ChangeType: config.ChangeTypeModified}}},
		handlers: []config.ChangeHandler{
			func(*config.ChangeEvent) {
				close(started)
				<-release
			},
		},
	}))

	waitCh(t, started, "blocking handler started")

	require.True(t, q.enqueue(queuedEvent{
		event: &config.ChangeEvent{Changes: []config.Change{{Key: "pending-1", ChangeType: config.ChangeTypeAdded}}},
		handlers: []config.ChangeHandler{
			func(*config.ChangeEvent) {
				pendingCalled.Store(true)
			},
		},
	}))
	require.True(t, q.enqueue(queuedEvent{
		event: &config.ChangeEvent{Changes: []config.Change{{Key: "pending-2", ChangeType: config.ChangeTypeDeleted}}},
		handlers: []config.ChangeHandler{
			func(*config.ChangeEvent) {
				pendingCalled.Store(true)
			},
		},
	}))

	q.close()
	q.close() // idempotent

	assert.False(t, q.enqueue(queuedEvent{
		event: &config.ChangeEvent{},
		handlers: []config.ChangeHandler{
			func(*config.ChangeEvent) {
				pendingCalled.Store(true)
			},
		},
	}))

	close(release)
	waitCh(t, done, "worker exit after close")
	assert.False(t, pendingCalled.Load())
}

func waitGoroutines(t *testing.T, baseline int, msg string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			t.Fatalf("%s: got %d goroutines, baseline %d", msg, runtime.NumGoroutine(), baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEventQueueStopsOnContextCancel(t *testing.T) {
	time.Sleep(time.Millisecond)
	runtime.Gosched()
	baseline := runtime.NumGoroutine()

	q := newEventQueue()
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())

	go q.run(ctx, done)

	cancel()
	waitCh(t, done, "worker exit after ctx cancel")

	assert.False(t, q.enqueue(queuedEvent{event: &config.ChangeEvent{}}))
	waitGoroutines(t, baseline, "companion goroutine leaked after context cancel")

	t.Run("close stops companion goroutine without ctx cancel", func(t *testing.T) {
		runtime.Gosched()
		subBaseline := runtime.NumGoroutine()

		q2 := newEventQueue()
		done2 := make(chan struct{})
		go q2.run(context.Background(), done2)

		q2.close()
		waitCh(t, done2, "worker exit after close")

		waitGoroutines(t, subBaseline, "companion goroutine leaked after close")
	})

	t.Run("already cancelled ctx skips queued items", func(t *testing.T) {
		q3 := newEventQueue()
		var called atomic.Bool
		require.True(t, q3.enqueue(queuedEvent{
			event: &config.ChangeEvent{},
			handlers: []config.ChangeHandler{
				func(*config.ChangeEvent) {
					called.Store(true)
				},
			},
		}))

		ctx3, cancel3 := context.WithCancel(context.Background())
		cancel3()
		done3 := make(chan struct{})
		go q3.run(ctx3, done3)

		waitCh(t, done3, "worker exit for pre-cancelled ctx")
		assert.False(t, called.Load())
		assert.False(t, q3.enqueue(queuedEvent{event: &config.ChangeEvent{}}))
	})
}

func TestEventQueueIsolatesEventChangesBetweenHandlers(t *testing.T) {
	q := newEventQueue()
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go q.run(ctx, done)

	var wg sync.WaitGroup
	wg.Add(2)

	var h1Called bool
	var h2Changes []config.Change
	want := []config.Change{
		{Key: "app.name", ChangeType: config.ChangeTypeModified},
		{Key: "app.port", ChangeType: config.ChangeTypeAdded},
	}
	ev := &config.ChangeEvent{
		Changes: []config.Change{
			{Key: "app.name", ChangeType: config.ChangeTypeModified},
			{Key: "app.port", ChangeType: config.ChangeTypeAdded},
		},
	}

	require.True(t, q.enqueue(queuedEvent{
		event: ev,
		handlers: []config.ChangeHandler{
			func(got *config.ChangeEvent) {
				defer wg.Done()
				h1Called = true
				if got != nil && len(got.Changes) > 0 {
					got.Changes[0] = config.Change{Key: "mutated", ChangeType: config.ChangeTypeDeleted}
					got.Changes = got.Changes[:1]
				}
			},
			func(got *config.ChangeEvent) {
				defer wg.Done()
				if got != nil {
					h2Changes = append([]config.Change(nil), got.Changes...)
				}
			},
		},
	}))

	waitWG(t, &wg, "both handlers receive event")

	assert.True(t, h1Called)
	assert.Equal(t, want, h2Changes)
	assert.Equal(t, want, ev.Changes)

	q.close()
	waitCh(t, done, "worker exit after close")
}
