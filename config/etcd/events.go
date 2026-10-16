package etcd

import (
	"context"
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
	q.items = append(q.items, item)
	q.cond.Signal()
	return true
}

// close 关闭队列并唤醒所有等待者。幂等；此后 enqueue 一律失败，剩余
// items 不再投递。
func (q *eventQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.cond.Broadcast()
}

// run 是事件 worker 主循环：顺序投递队列中的事件，直到队列被关闭——由
// Close 显式触发，或由 ctx 结束时下方的伴随 goroutine 触发（sync.Cond
// 感知不了 context 取消，必须把取消转换成一次 Broadcast 唤醒）。worker
// 在 deliver 阶段捕获每个处理器的 panic，因此回调崩溃既不会终止 worker
// 也不会中断其余处理器。ctx 取消或队列关闭后立即返回，未投递的事件
// 连同队列一起被丢弃。
func (q *eventQueue) run(ctx context.Context, done chan<- struct{}) {
	watcherDone := make(chan struct{})
	defer close(done)
	defer close(watcherDone)
	go func() {
		select {
		case <-ctx.Done():
			q.close()
		case <-watcherDone:
		}
	}()
	for {
		q.mu.Lock()
		for len(q.items) == 0 && !q.closed {
			q.cond.Wait()
		}
		if q.closed {
			q.mu.Unlock()
			return
		}
		item := q.items[0]
		q.items = q.items[1:]
		q.mu.Unlock()
		q.deliver(item)
	}
}

// deliver 按注册顺序把事件交给 item 中的每个处理器。
func (q *eventQueue) deliver(item queuedEvent) {
	for _, handler := range item.handlers {
		q.invoke(handler, item.event)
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
