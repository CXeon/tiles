package configctl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CXeon/tiles/config"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// ErrNoValidSnapshot 报告远端配置中心与本地缓存都无法提供有效快照。
	ErrNoValidSnapshot = errors.New("no valid configuration snapshot")
	// ErrConfigMissing 报告当前 active release 中不存在本客户端编译的
	// Service/Color/Namespace 配置键。
	ErrConfigMissing = errors.New("configuration key missing from release")
)

// Client 是 config.Config 的 configctl 协议客户端实现：按 v1 协议读取当前
// active release 的不可变快照，所有读取方法都委托给内存中的当前快照。
type Client struct {
	cfg      Config
	scope    config.Scope
	remote   *remoteStore
	cache    *diskCache
	mu       sync.RWMutex
	snapshot *snapshot
	status   Status
	handlers []config.ChangeHandler
	loaded   bool
	closed   bool

	// closeCtx 在 Close 被调用时立即取消，用于中断正在进行中的 Load 远端请求。
	closeCtx    context.Context
	closeCancel context.CancelFunc

	// loadMu 把整个 Load 串行化：并发的首次 Load（含失败后的并发重试）
	// 逐个进入临界区，进入后复查 closed/loaded，保证恰好发布一次、恰好
	// 启动一组同步/事件 goroutine。锁序恒为 loadMu → c.mu，任何路径不得
	// 反序获取。
	loadMu sync.Mutex

	// failedSyncs 统计失败的同步尝试次数（atomic，由同步 goroutine 写
	// 入），只作为测试观测同步循环已处理失败的手段。
	failedSyncs atomic.Int64

	// sleep 是重试之间可注入的延迟源，默认 timerSleep；只能在 Load 之前
	// 替换，之后仅被同步 goroutine 读取。
	sleep func(ctx context.Context, d time.Duration) bool

	// 以下 sync* 字段属于后台同步 goroutine：syncCancel/syncDone 由
	// prepareSyncLocked 与 Close 在 c.mu 内读写；syncRemote/syncCache/
	// syncCfg/syncScope 由 prepareSyncLocked 在 c.mu 内写入一次，之后仅
	// 同步 goroutine 读取。
	syncCancel context.CancelFunc
	syncDone   chan struct{}
	syncRemote *remoteStore
	syncCache  *diskCache
	syncCfg    Config
	syncScope  config.Scope

	// events/eventsDone 同样由 prepareSyncLocked 在 c.mu 内写入一次：
	// events 是同步 goroutine 入队、事件 worker 顺序消费的有序队列；
	// eventsDone 在事件 worker 退出时关闭。
	events     *eventQueue
	eventsDone chan struct{}
}

var _ config.Config = (*Client)(nil)

// New 返回一个尚未加载的 etcd 配置客户端；构造时克隆 Endpoints 与 TLS，
// 参数的校验与默认值补齐在 Load 中进行。
func New(cfg Config) *Client {
	cfgCopy := cfg
	cfgCopy.Endpoints = slices.Clone(cfg.Endpoints)
	cfgCopy.TLS = cfg.TLS.Clone()
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &Client{
		cfg:         cfgCopy,
		sleep:       timerSleep,
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
	}
}

// Load 执行首次配置加载。校验并补齐默认配置后创建 etcd 客户端，在调用方
// ctx 与 RequestTimeout 双重约束下读取 active release；远端数据必须先成功
// 写入本地缓存，再发布为内存快照。
//
// 调用方 ctx 被取消或到期时立即返回 ctx.Err()，不会静默回退本地缓存；
// 客户端在加载期间关闭则返回 config.ErrClientClosed。除此之外的远端读取
// 失败经 isTransientRemoteError 分类：只有网络不可达、单次请求超时、etcd
// 不可用等暂时性错误才回退本地缓存，缓存同样失败时归入 ErrNoValidSnapshot；
// 认证失败、权限不足等永久性错误直接返回，不读取缓存。
//
// 首次成功加载后再次调用 Load 是幂等 no-op（直接返回 nil）；加载失败不置
// loaded，可以重试。
func (c *Client) Load(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c.loadMu.Lock()
	defer c.loadMu.Unlock()

	c.mu.RLock()
	closed, cfg, loaded, closeCtx := c.closed, c.cfg, c.loaded, c.closeCtx
	c.mu.RUnlock()
	if closed {
		return config.ErrClientClosed
	}
	if loaded {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	normalized, err := cfg.normalize()
	if err != nil {
		return err
	}
	scope := normalized.Scope

	dialCfg := normalized
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ctx.Err()
		}
		if remaining < dialCfg.DialTimeout {
			dialCfg.DialTimeout = remaining
		}
	}

	var remoteSnap remoteSnapshot
	remote, remoteErr := newRemoteStore(closeCtx, dialCfg)
	if remoteErr == nil {
		loadCtx, cancelLoad := context.WithCancel(ctx)
		var stopCloseWatch func() bool
		if closeCtx != nil {
			stopCloseWatch = context.AfterFunc(closeCtx, cancelLoad)
		}
		remoteSnap, remoteErr = remote.loadCurrent(loadCtx, scope)
		if stopCloseWatch != nil {
			stopCloseWatch()
		}
		cancelLoad()
	}

	closeRemote := func() {
		if remote != nil {
			_ = remote.close()
		}
	}

	if remoteErr == nil {
		if c.isClosed() {
			closeRemote()
			return config.ErrClientClosed
		}
		if err := ctx.Err(); err != nil {
			closeRemote()
			return err
		}
		cache := newDiskCache(normalized.CachePath)
		// 先持久化再发布：写不进缓存的快照不允许成为内存状态。
		if err := cache.save(remoteSnap.snapshot); err != nil {
			closeRemote()
			return fmt.Errorf("configctl config: persist release %s: %w", remoteSnap.snapshot.releaseID, err)
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			closeRemote()
			return config.ErrClientClosed
		}
		c.setRemoteLocked(remote)
		c.cfg = normalized
		c.scope = scope
		c.cache = cache
		c.publishLocked(remoteSnap.snapshot)
		startSync := c.prepareSyncLocked(remoteSnap.activeRevision)
		c.mu.Unlock()
		startSync()
		return nil
	}

	if c.isClosed() {
		closeRemote()
		return config.ErrClientClosed
	}
	// 调用方主动取消或超出调用方 deadline：立即上抛，不回退过期缓存。
	if err := ctx.Err(); err != nil {
		closeRemote()
		return err
	}

	// 永久性错误（认证失败、权限不足、发布协议错误等）直接暴露，不回退。
	if !isTransientRemoteError(remoteErr) {
		closeRemote()
		return remoteErr
	}

	// 暂时性远端故障：回退本地缓存中最近一次已知正确的快照。
	// 若故障发生在建连鉴权阶段（remote == nil），后台 syncLoop 会在重试
	// 退避中延迟建连，待 etcd 恢复后自动全量收敛。
	cache := newDiskCache(normalized.CachePath)
	cached, cacheErr := cache.load()
	if cacheErr != nil {
		closeRemote()
		return fmt.Errorf("%w: remote load failed: %w; cache load failed: %w",
			ErrNoValidSnapshot, remoteErr, cacheErr)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		closeRemote()
		return config.ErrClientClosed
	}
	// 远端客户端保留打开（若已建立），供后台同步/watch 重试使用。
	if remote != nil {
		c.setRemoteLocked(remote)
	}
	c.cfg = normalized
	c.scope = scope
	c.cache = cache
	c.publishLocked(cached)
	// 缓存启动：没有可信的 etcd revision，同步循环先全量同步。
	startSync := c.prepareSyncLocked(0)
	c.mu.Unlock()
	startSync()
	return nil
}

func (c *Client) isClosed() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.closed
}

// Status 返回客户端当前配置状态；尚未 Load 时为零值。
func (c *Client) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.status
}

// publishLocked 把快照发布为当前内存状态，调用方必须持有 c.mu。
func (c *Client) publishLocked(snap *snapshot) {
	c.snapshot = snap
	c.status = Status{
		ReleaseID:          snap.releaseID,
		Stale:              snap.stale,
		LastSuccessfulSync: snap.loadedAt,
	}
	c.loaded = true
}

// setRemoteLocked 记录新的远端存储并关闭被替换的旧实例，调用方必须持有
// c.mu。
func (c *Client) setRemoteLocked(remote *remoteStore) {
	if c.remote != nil && c.remote != remote {
		c.remote.close()
	}
	c.remote = remote
}

// currentSnapshot 返回当前快照；尚未加载时返回 config.ErrNotLoaded。
func (c *Client) currentSnapshot() (*snapshot, error) {
	c.mu.RLock()
	snap := c.snapshot
	c.mu.RUnlock()
	if snap == nil {
		return nil, config.ErrNotLoaded
	}
	return snap, nil
}

func (c *Client) Has(key string) (bool, error) {
	snap, err := c.currentSnapshot()
	if err != nil {
		return false, err
	}
	return snap.has(key), nil
}

func (c *Client) Get(key string) (any, error) {
	snap, err := c.currentSnapshot()
	if err != nil {
		return nil, err
	}
	return snap.get(key)
}

func (c *Client) GetString(key string) (string, error) {
	snap, err := c.currentSnapshot()
	if err != nil {
		return "", err
	}
	return snap.getString(key)
}

func (c *Client) GetInt(key string) (int, error) {
	snap, err := c.currentSnapshot()
	if err != nil {
		return 0, err
	}
	return snap.getInt(key)
}

func (c *Client) GetBool(key string) (bool, error) {
	snap, err := c.currentSnapshot()
	if err != nil {
		return false, err
	}
	return snap.getBool(key)
}

func (c *Client) GetFloat64(key string) (float64, error) {
	snap, err := c.currentSnapshot()
	if err != nil {
		return 0, err
	}
	return snap.getFloat64(key)
}

func (c *Client) Unmarshal(v any) error {
	snap, err := c.currentSnapshot()
	if err != nil {
		return err
	}
	return snap.unmarshal(v)
}

func (c *Client) UnmarshalKey(key string, v any) error {
	snap, err := c.currentSnapshot()
	if err != nil {
		return err
	}
	return snap.unmarshalKey(key, v)
}

// Watch 注册配置变更回调，仅在 Load 之后可用。注册本身不做任何投递：
// 后台同步应用新 release 时，由事件 worker 把精确的 ChangeEvent 按注册
// 顺序、按 release 到达顺序投递给已注册的处理器；慢处理器只会积压在
// worker 的队列里，不会拖慢远端同步。已关闭的客户端一律返回
// config.ErrClientClosed（包括 nil handler 的情形），未加载返回
// config.ErrNotLoaded，handler 为 nil 返回参数错误。
func (c *Client) Watch(handler config.ChangeHandler) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return config.ErrClientClosed
	}
	if handler == nil {
		return errors.New("configctl config: watch handler must not be nil")
	}
	if !c.loaded {
		return config.ErrNotLoaded
	}
	c.handlers = append(c.handlers, handler)
	return nil
}

// Close 幂等地关闭客户端：在 c.mu 内标记已关闭、取消 closeCtx 与同步根
// context、摘除全部处理器引用并关闭事件队列，然后释放锁、以调用方 ctx
// 为界等待同步 goroutine 和事件 worker 结束（等待期间绝不持有 c.mu，期间
// 读取方法仍返回最后一份快照）。
//
// 若首次 Close 因调用方 ctx 先到期而返回 ctx.Err()，仍在运行中的 worker
// 不会被丢弃：后续再次调用 Close 会继续等待剩余 worker 退出，并在所有
// worker 均收尾后关闭底层 etcd 连接。全部收尾完成后再调用 Close 直接
// 返回 nil。
func (c *Client) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.handlers = nil
		if c.closeCancel != nil {
			c.closeCancel()
		}
		if c.syncCancel != nil {
			c.syncCancel()
			c.syncCancel = nil
		}
		if c.events != nil {
			c.events.close()
		}
	}
	syncDone := c.syncDone
	eventsDone := c.eventsDone
	c.mu.Unlock()

	var waitErr error
	if syncDone != nil {
		if err := waitChan(ctx, syncDone); err != nil {
			waitErr = err
		} else {
			c.mu.Lock()
			if c.syncDone == syncDone {
				c.syncDone = nil
			}
			c.mu.Unlock()
		}
	}

	if eventsDone != nil {
		if err := waitChan(ctx, eventsDone); err != nil {
			if waitErr == nil {
				waitErr = err
			}
		} else {
			c.mu.Lock()
			if c.eventsDone == eventsDone {
				c.eventsDone = nil
			}
			c.mu.Unlock()
		}
	}

	if waitErr != nil {
		return waitErr
	}

	c.mu.Lock()
	remote := c.remote
	c.remote = nil
	c.mu.Unlock()

	if remote != nil {
		return remote.close()
	}
	return nil
}

func waitChan(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isTransientRemoteError 判断远端读取失败是否为暂时性错误（网络不可达、
// 单次请求超时、etcd 不可用等），只有这类错误才允许回退本地快照。认证
// 失败、权限不足等永久性错误返回 false，必须直接暴露给调用方而不是用过期
// 快照掩盖。未识别的错误同样返回 false（fail-closed，宁可失败也不以未经
// 确认的快照启动）。
//
// 注意：调用方主动取消或超时的 Load(ctx) 已在调用本函数前直接返回
// ctx.Err()，不会走到缓存回退路径。
func isTransientRemoteError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, clientv3.ErrNoAvailableEndpoints) {
		return true
	}
	// clientv3 会把单次 RequestTimeout 超时转换成裸的 context.DeadlineExceeded。
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// 网络层错误（连接拒绝、DNS 失败、I/O 超时等）。
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	// etcd 服务端错误经 rpctypes.Error 转换为不含 Is 方法的 EtcdError，
	// 只能按 gRPC 状态码分类。
	var etcdErr rpctypes.EtcdError
	if errors.As(err, &etcdErr) {
		return isTransientGRPCCode(etcdErr.Code())
	}
	// 未转换的 gRPC 状态错误（含 rpctypes 哨兵自身）按状态码分类。
	var grpcErr interface{ GRPCStatus() *status.Status }
	if errors.As(err, &grpcErr) {
		return isTransientGRPCCode(grpcErr.GRPCStatus().Code())
	}
	return false
}

// isTransientGRPCCode 报告 gRPC 状态码是否属于暂时性故障：Unavailable
// （无法连接、etcd 不可用、服务端 request timed out）、DeadlineExceeded
// 和服务端取消（Canceled）。Unauthenticated、PermissionDenied、
// InvalidArgument（认证失败）等其余状态码一律视为永久。
func isTransientGRPCCode(code codes.Code) bool {
	switch code {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return true
	default:
		return false
	}
}
