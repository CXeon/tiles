package configctl

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/CXeon/tiles/config"
)

// queuedEvent 是一次待投递的变更事件：事件本体加上入队那一刻已注册
// 处理器的复制。快照在入队时固化，之后新注册的 Watch 处理器只影响
// 之后的事件。
type queuedEvent struct {
	event    *config.ChangeEvent
	handlers []config.ChangeHandler
}

// eventQueue 是同步循环与变更处理器之间的有序缓冲。enqueue 只在队列
// 互斥锁内做追加与唤醒，绝不执行用户回调，因此慢处理器无法拖慢远端
// 同步；投递由 run 启动的单独 worker 顺序完成，保证 FIFO。close 之后
// 剩余事件被丢弃：客户端已在关闭，处理器不应再观察到后续事件。
type eventQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []queuedEvent
	head   int
	closed bool

	// panics 统计被捕获的处理器 panic 次数（atomic，事件 worker 写入）。
	// 它是 panic 的唯一诊断痕迹：一个数字不可能携带配置键或配置值，
	// 与 failedSyncs 一样只作为测试观测手段存在。
	panics atomic.Int64
}

// newEventQueue 返回一个空的开端队列。
func newEventQueue() *eventQueue {
	queue := &eventQueue{}
	queue.cond = sync.NewCond(&queue.mu)
	return queue
}

// enqueue 把 item 追加到队尾并唤醒 worker，永不阻塞。队列已关闭时丢弃
// item 并返回 false，调用方据此得知客户端正在关闭。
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

// close 关闭队列并唤醒所有等待者。幂等；此后 enqueue 一律失败，剩余
// items 被清空并不再投递。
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

// run 是事件 worker 主循环：顺序投递队列中的事件，直到队列被关闭或 ctx
// 取消。worker 在 deliver 阶段为多个处理器隔离事件副本，并捕获每个处理器
// 的 panic；退出前等待取消监听伴随 goroutine 退出，避免遗留 goroutine。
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
		for _, handler := range item.handlers {
			if handler == nil {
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
			q.invoke(handler, ev)
		}
	}
}

// invoke 执行单个处理器并捕获其 panic：计数后继续下一个处理器，一个坏
// 处理器不能中断其余处理器的投递，也不能终止 worker。被捕获的 panic
// 只留下次数，不记录任何可能包含配置值的文本。
func (q *eventQueue) invoke(handler config.ChangeHandler, event *config.ChangeEvent) {
	defer func() {
		if recover() != nil {
			q.panics.Add(1)
		}
	}()
	handler(event)
}
