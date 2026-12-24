package viper

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/CXeon/tiles/config"
)

type queuedEvent struct {
	event    *config.ChangeEvent
	handlers []config.ChangeHandler
}

type eventQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []queuedEvent
	head   int
	closed bool
	panics atomic.Int64
}

func newEventQueue() *eventQueue {
	q := &eventQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *eventQueue) enqueue(item queuedEvent) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	item.handlers = slices.Clone(item.handlers)
	q.items = append(q.items, item)
	q.cond.Signal()
	return true
}

func (q *eventQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.items = nil
		q.head = 0
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func (q *eventQueue) next(ctx context.Context) (queuedEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.head >= len(q.items) && !q.closed && ctx.Err() == nil {
		q.cond.Wait()
	}
	if q.closed || ctx.Err() != nil {
		return queuedEvent{}, false
	}
	item := q.items[q.head]
	q.items[q.head] = queuedEvent{}
	q.head++
	if q.head == len(q.items) {
		q.items = nil
		q.head = 0
	} else if q.head >= 64 && q.head*2 >= len(q.items) {
		remaining := len(q.items) - q.head
		copy(q.items, q.items[q.head:])
		clear(q.items[remaining:])
		q.items = q.items[:remaining]
		q.head = 0
	}
	return item, true
}

func (q *eventQueue) isStopped(ctx context.Context) bool {
	q.mu.Lock()
	stopped := q.closed || ctx.Err() != nil
	q.mu.Unlock()
	return stopped
}

func (q *eventQueue) run(ctx context.Context, done chan<- struct{}) {
	defer func() {
		if done != nil {
			close(done)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			q.close()
		case <-stopWatch:
		}
	}()
	defer func() {
		q.close()
		close(stopWatch)
		<-watchDone
	}()

	for {
		item, ok := q.next(ctx)
		if !ok {
			return
		}
		cloneEvent := len(item.handlers) > 1 && item.event != nil
		for _, h := range item.handlers {
			if h == nil {
				continue
			}
			if q.isStopped(ctx) {
				return
			}
			ev := item.event
			if cloneEvent {
				ev = &config.ChangeEvent{
					Changes: slices.Clone(item.event.Changes),
				}
			}
			q.invoke(h, ev)
		}
	}
}

func (q *eventQueue) invoke(handler config.ChangeHandler, event *config.ChangeEvent) {
	defer func() {
		if recover() != nil {
			q.panics.Add(1)
		}
	}()
	handler(event)
}
