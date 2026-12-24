package configctl

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
)

// timerSleep 是同步循环默认的延迟源：阻塞 d（d<=0 时立即返回），ctx 先
// 结束时返回 false。测试可以在 Load 之前替换 Client.sleep 获得确定性短
// 间隔；配合 nextBackoff 的私有抖动源，测试与生产代码都不使用
// time.Sleep 轮询。
func timerSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// nextBackoff 计算下一次重试延迟：从 RetryMin 起按指数翻倍、以 RetryMax
// 封顶，再叠加 [delay/2, delay) 区间的私有抖动，避免大量客户端在同一
// 时刻同步重试。返回值恒不超过 RetryMax。
func nextBackoff(cfg Config, current time.Duration) time.Duration {
	next := cfg.RetryMin
	if current > 0 {
		next = current * 2
		if next <= current { // 整数溢出：直接封顶。
			next = cfg.RetryMax
		}
	}
	if next > cfg.RetryMax {
		next = cfg.RetryMax
	}
	half := next / 2
	if half <= 0 {
		return next
	}
	return half + time.Duration(rand.Int64N(int64(half)))
}

// prepareSyncLocked 在持有 c.mu 时登记后台同步与事件 worker 的状态与依赖，
// 并返回解锁后启动两个 goroutine 的函数。这样在 loaded 置为 true 的同一
// 临界区内 syncDone/eventsDone 已就绪，Close 绝不会错过刚刚启动的 worker。
func (c *Client) prepareSyncLocked(initialRevision int64) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	events := newEventQueue()
	eventDone := make(chan struct{})
	c.syncCancel = cancel
	c.syncDone = done
	c.events = events
	c.eventsDone = eventDone
	// 在锁内固化同步依赖：Close 等 syncDone 结束后再关 remote，且从不触碰
	// 这些副本。
	c.syncRemote = c.remote
	c.syncCache = c.cache
	c.syncCfg = c.cfg
	c.syncScope = c.scope
	return func() {
		go func() {
			defer close(done)
			c.syncLoop(ctx, initialRevision)
		}()
		go events.run(ctx, eventDone)
	}
}

// syncLoop 让内存快照持续收敛到远端 active release：正常路径监听精确的
// active 键；遇到 watch 错误、因 compact 被取消、channel 关闭、DELETE
// 事件、active 值非法或配置读取/缓存持久化失败时，保留当前快照，以
// 不超过 RetryMax 的指数退避重新进入 fullSync。全量同步成功后重置退避，
// 并从返回 revision 的下一个版本重建 watch。唯一的退出条件是 ctx 被取消
// （Close），取消后立即停止、不再进行任何重试；重试决策不依赖
// isTransientRemoteError 的错误分类，因此取消与"暂时性错误回退"语义不会
// 冲突。
func (c *Client) syncLoop(ctx context.Context, initialRevision int64) {
	revision := initialRevision
	var backoff time.Duration
	for {
		if ctx.Err() != nil {
			return
		}
		if c.syncRemote == nil {
			// 启动阶段启用了鉴权且 etcd 暂不可达时，建连会延迟到此重试；
			// 成功后登记到 c.remote 以便 Close 统一释放。
			remote, err := newRemoteStore(ctx, c.syncCfg)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if !c.retrySoon(ctx, &backoff) {
					return
				}
				continue
			}
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				_ = remote.close()
				return
			}
			c.setRemoteLocked(remote)
			c.syncRemote = remote
			c.mu.Unlock()
		}
		if revision <= 0 {
			// 缓存启动或失败恢复：没有可信 revision，先全量同步。
			next, err := c.fullSync(ctx)
			if err != nil {
				if !c.retrySoon(ctx, &backoff) {
					return
				}
				continue
			}
			revision, backoff = next, 0
		}
		if err := c.consumeWatch(ctx, revision+1); err != nil {
			return // ctx 已取消。
		}
		// watch 中断或新 release 应用失败：保留快照，退避后回到 fullSync。
		if !c.retrySoon(ctx, &backoff) {
			return
		}
		revision = 0
	}
}

// consumeWatch 阻塞在 startRevision 起的 active 键 watch 上，直到 watch
// 本身中断（服务端错误、因 compact 被取消、channel 关闭）、收到 DELETE
// 或非法更新、或新 release 应用失败。仅当 ctx 被取消时返回非 nil error；
// 返回 nil 表示调用方应退避后重新 fullSync。任何退出路径都不修改当前
// 快照。
func (c *Client) consumeWatch(ctx context.Context, startRevision int64) error {
	// 专属子 context：consumeWatch 的每条返回路径（含 DELETE、fullSync
	// 失败等非取消退出）都注销服务端 watcher。否则 watcher 会遗弃在共享
	// gRPC 流上，长驻进程反复中断会不断累积。
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	watchChan, err := c.syncRemote.watchActive(wctx, c.syncScope, startRevision)
	if err != nil {
		// watchActive 只在 active 键校验失败时报错；这里显式把它作为同步
		// 失败上抛给退避重试路径，绝不转换成静默关闭的 channel。
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case resp, ok := <-watchChan:
			if !ok {
				return nil
			}
			if err := resp.Err(); err != nil {
				return nil
			}
			if len(resp.Events) == 0 {
				continue
			}
			for _, event := range resp.Events {
				if event.Type != mvccpb.PUT {
					// active 指针被删除：保留快照，交给 fullSync 判断。
					return nil
				}
			}
			// 单批 WatchResponse 中可能包含连续多个 PUT 事件，只需执行一次
			// fullSync 即可收敛到当前最新 active release。
			if _, err := c.fullSync(ctx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return nil
			}
		}
	}
}

// fullSync 全量读取当前 active release 并应用，返回读取 active 键时的
// etcd revision，供调用方从其下一个版本重建 watch。etcd 恢复后以此拿到
// 最新 release，不重放历史配置事件。
func (c *Client) fullSync(ctx context.Context) (int64, error) {
	snap, err := c.syncRemote.loadCurrent(ctx, c.syncScope)
	if err != nil {
		return 0, err
	}
	if err := c.applyRemote(snap); err != nil {
		return 0, err
	}
	return snap.activeRevision, nil
}

// applyRemote 校验并应用一个远端快照：release ID 与校验和都和当前快照
// 相同时跳过缓存持久化与事件投递，但仍刷新状态元数据——快照刚刚被
// etcd 重新确认，定义上不再过期，必须清除 Stale 并推进
// LastSuccessfulSync；否则必须先把快照成功持久化到本地缓存，才允许替换
// 内存状态。替换成功后在 c.mu 锁外把 diffSnapshots 计算出的差异事件
// 入队：只有至少一个叶子值发生了变化才入队，且事件对 worker 可见时
// 读取方法已经反映新快照。入队走队列自己的锁，不会执行用户回调，也
// 不阻塞下一次远端同步。错误文本只含 release ID，不携带配置值。
func (c *Client) applyRemote(next remoteSnapshot) error {
	if next.snapshot == nil || next.snapshot.releaseID == "" {
		return errors.New("configctl config: refusing snapshot without release id")
	}
	c.mu.RLock()
	current := c.snapshot
	c.mu.RUnlock()
	if current != nil &&
		current.releaseID == next.snapshot.releaseID &&
		current.checksum == next.snapshot.checksum {
		// 同一 release、同一校验和：不重写缓存、不投递事件，只把当前
		// 快照确认为最新（新快照 stale=false、loadedAt 为本次确认时间，
		// 配置数据与旧快照逐字节一致）。
		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.closed {
			c.publishLocked(next.snapshot)
		}
		return nil
	}
	if err := c.syncCache.save(next.snapshot); err != nil {
		return fmt.Errorf("configctl config: persist release %s: %w", next.snapshot.releaseID, err)
	}
	c.mu.Lock()
	if c.closed {
		// 客户端正在关闭：快照已持久化，跳过内存替换。
		c.mu.Unlock()
		return nil
	}
	c.publishLocked(next.snapshot)
	handlers := slices.Clone(c.handlers)
	c.mu.Unlock()
	// 没有处理器时无需构造事件；diffSnapshots 的键已排序、值已克隆，
	// 队列拿到的事件与内存快照互不可变。
	if len(handlers) > 0 && c.events != nil {
		if event := diffSnapshots(current, next.snapshot); len(event.Changes) > 0 {
			c.events.enqueue(queuedEvent{event: event, handlers: handlers})
		}
	}
	return nil
}

// retrySoon 记录一次失败的同步尝试，并按指数退避（含抖动、不超过
// RetryMax）休眠。仅当 ctx 已取消时返回 false，调用方必须立即退出而不
// 是继续重试。
func (c *Client) retrySoon(ctx context.Context, backoff *time.Duration) bool {
	c.failedSyncs.Add(1)
	*backoff = nextBackoff(c.syncCfg, *backoff)
	return c.sleep(ctx, *backoff)
}
