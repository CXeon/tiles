package etcd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/CXeon/tiles/internal/configdist"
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
	// ErrClientClosed 报告客户端关闭后被继续使用。
	ErrClientClosed = errors.New("configuration client closed")
)

// Client 是 config.Config 的 etcd 实现：读取当前 active release 的不可变
// 快照，所有读取方法都委托给内存中的当前快照。
type Client struct {
	cfg      Config
	scope    configdist.RuntimeScope
	remote   *remoteStore
	cache    *diskCache
	mu       sync.RWMutex
	snapshot *snapshot
	status   Status
	handlers []config.ChangeHandler
	loaded   bool
	closed   bool

	// loadMu 把整个 Load 串行化：并发的首次 Load（含失败后的并发重试，
	// README 允许失败后重试）逐个进入临界区，进入后复查 closed/loaded，
	// 保证恰好发布一次、恰好启动一组同步/事件 goroutine。锁序恒为
	// loadMu → c.mu，任何路径不得反序获取。
	loadMu sync.Mutex

	// failedSyncs 统计失败的同步尝试次数（atomic，由同步 goroutine 写
	// 入），只作为测试观测同步循环已处理失败的手段。
	failedSyncs atomic.Int64

	// sleep 是重试之间可注入的延迟源，默认 timerSleep；只能在 Load 之前
	// 替换，之后仅被同步 goroutine 读取。
	sleep func(ctx context.Context, d time.Duration) bool

	// 以下 sync* 字段属于后台同步 goroutine：syncCancel/syncDone 由
	// startSync 与 Close 在 c.mu 内读写；syncRemote/syncCache/syncCfg/
	// syncScope 由 startSync 在 c.mu 内写入一次，之后仅同步 goroutine
	// 读取，Close 只清空 c.remote/c.cache，从不触碰这些副本。
	syncCancel context.CancelFunc
	syncDone   chan struct{}
	syncRemote *remoteStore
	syncCache  *diskCache
	syncCfg    Config
	syncScope  configdist.RuntimeScope

	// events/eventsDone 同样由 startSync 在 c.mu 内写入一次（Load 幂等
	// 保证它只运行一次）：events 是同步 goroutine 入队、事件 worker 顺序
	// 消费的有序队列；eventsDone 在事件 worker 退出时关闭。applyRemote
	// 只在同步 goroutine 里无锁读取 events，Close 在 c.mu 内读取后等待
	// eventsDone，绝不改写两者。
	events     *eventQueue
	eventsDone chan struct{}
}

var _ config.Config = (*Client)(nil)

// New 返回一个尚未加载的 etcd 配置客户端；参数的校验与默认值补齐在
// Load 中进行。
func New(cfg Config) *Client {
	return &Client{cfg: cfg, sleep: timerSleep}
}

// Load 执行首次配置加载。校验并补齐默认配置后创建 etcd 客户端，在
// RequestTimeout 内读取 active release；远端数据必须先成功写入本地缓存，
// 再发布为内存快照。远端读取失败先经 isTransientRemoteError 分类：只有
// 网络不可达、超时、etcd 不可用等暂时性错误才回退本地缓存，缓存同样
// 失败时两个原因统一归入 ErrNoValidSnapshot；认证失败、权限不足等永久
// 性错误直接返回，不读取缓存。任一路径加载成功后都会启动后台同步循环：
// 远端成功的从 active revision 的下一个版本开始监听，缓存启动的先执行
// fullSync。首次成功加载后再次调用 Load 是幂等 no-op（直接返回 nil）：
// 不重新加载、不重写缓存，也绝不再启动第二组同步/事件 goroutine——旧
// 循环仍在无锁读取 sync/events 字段，二次 startSync 的改写会构成数据
// 竞态，且会覆写旧循环的 cancel 使其永久泄漏。加载失败的 Load 不置
// loaded，可以重试；整个 Load 由 loadMu 串行化，因此并发的首次 Load
// （含失败后的并发重试）也只会逐个完整执行，首个成功者发布并启动后台
// 任务，其余随后在复查 loaded 时幂等返回 nil，结果完全一致。
func (c *Client) Load() error {
	c.loadMu.Lock()
	defer c.loadMu.Unlock()
	c.mu.RLock()
	closed, cfg, loaded := c.closed, c.cfg, c.loaded
	c.mu.RUnlock()
	if closed {
		return ErrClientClosed
	}
	if loaded {
		return nil
	}
	normalized, err := cfg.normalize()
	if err != nil {
		return err
	}
	// normalize 已填齐 scope 默认值，这里只做结构转换。
	scope := runtimeScopeFrom(normalized.Scope)

	remote, err := newRemoteStore(normalized)
	if err != nil {
		return err
	}

	remoteSnap, remoteErr := remote.loadCurrent(context.Background(), scope)
	if remoteErr == nil {
		cache := newDiskCache(normalized.CachePath)
		// 先持久化再发布：写不进缓存的快照不允许成为内存状态。
		if err := cache.save(remoteSnap.snapshot); err != nil {
			remote.close()
			return fmt.Errorf("etcd config: persist release %s: %w", remoteSnap.snapshot.releaseID, err)
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			remote.close()
			return ErrClientClosed
		}
		c.setRemoteLocked(remote)
		c.cfg = normalized
		c.scope = scope
		c.cache = cache
		c.publishLocked(remoteSnap.snapshot)
		c.mu.Unlock()
		c.startSync(remoteSnap.activeRevision)
		return nil
	}

	// 永久性错误（认证失败、权限不足、发布协议错误等）直接暴露，不回退。
	if !isTransientRemoteError(remoteErr) {
		remote.close()
		return remoteErr
	}

	// 暂时性远端故障：回退本地缓存中最近一次已知正确的快照。
	cache := newDiskCache(normalized.CachePath)
	cached, cacheErr := cache.load()
	if cacheErr != nil {
		remote.close()
		return fmt.Errorf("%w: remote load failed: %v; cache load failed: %v",
			ErrNoValidSnapshot, remoteErr, cacheErr)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		remote.close()
		return ErrClientClosed
	}
	// 远端客户端保留打开，供后台同步/watch 重试使用。
	c.setRemoteLocked(remote)
	c.cfg = normalized
	c.scope = scope
	c.cache = cache
	c.publishLocked(cached)
	c.mu.Unlock()
	// 缓存启动：没有可信的 etcd revision，同步循环先全量同步。
	c.startSync(0)
	return nil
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

// currentSnapshot 返回当前快照；尚未加载时为 nil。
func (c *Client) currentSnapshot() *snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot
}

func (c *Client) Get(key string) any {
	if snap := c.currentSnapshot(); snap != nil {
		return snap.get(key)
	}
	return nil
}

func (c *Client) GetString(key string) string {
	if snap := c.currentSnapshot(); snap != nil {
		return snap.getString(key)
	}
	return ""
}

func (c *Client) GetInt(key string) int {
	if snap := c.currentSnapshot(); snap != nil {
		return snap.getInt(key)
	}
	return 0
}

func (c *Client) GetBool(key string) bool {
	if snap := c.currentSnapshot(); snap != nil {
		return snap.getBool(key)
	}
	return false
}

func (c *Client) GetFloat64(key string) float64 {
	if snap := c.currentSnapshot(); snap != nil {
		return snap.getFloat64(key)
	}
	return 0
}

func (c *Client) Unmarshal(v any) error {
	snap := c.currentSnapshot()
	if snap == nil {
		return config.ErrNotLoaded
	}
	return snap.unmarshal(v)
}

func (c *Client) UnmarshalKey(key string, v any) error {
	snap := c.currentSnapshot()
	if snap == nil {
		return config.ErrNotLoaded
	}
	return snap.unmarshalKey(key, v)
}

// Watch 注册配置变更回调，仅在 Load 之后可用。注册本身不做任何投递：
// 后台同步应用新 release 时，由事件 worker 把精确的 ChangeEvent 按注册
// 顺序、按 release 到达顺序投递给已注册的处理器；慢处理器只会积压在
// worker 的队列里，不会拖慢远端同步。已关闭的客户端一律返回
// ErrClientClosed（包括 nil handler 的情形），未加载返回 ErrNotLoaded，
// handler 为 nil 返回参数错误。
func (c *Client) Watch(handler config.ChangeHandler) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClientClosed
	}
	if handler == nil {
		return errors.New("etcd config: watch handler must not be nil")
	}
	if !c.loaded {
		return config.ErrNotLoaded
	}
	c.handlers = append(c.handlers, handler)
	return nil
}

// Close 幂等地关闭客户端：在 c.mu 内标记已关闭并摘除全部处理器引用后，
// 取消根 context（同步循环与事件 worker 共享它），关闭并唤醒事件队列，
// 然后释放锁、以调用方 ctx 为界等待同步 goroutine 和事件 worker 结束
// （等待期间绝不持有 c.mu，期间读取方法仍返回最后一份快照）。调用方
// ctx 先结束则返回 ctx.Err()。两个 worker 都收尾后才关闭底层 etcd 连接：
// 根 context 已取消，worker 固有的依赖副本只会快速失败，不会因此挂住。
// 再次调用 Close 直接返回 nil。
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.handlers = nil
	cancel := c.syncCancel
	events, eventsDone := c.events, c.eventsDone
	remote, syncDone := c.remote, c.syncDone
	c.remote = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if events != nil {
		events.close()
	}
	expired := false
	for _, done := range []chan struct{}{syncDone, eventsDone} {
		if done == nil || expired {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			expired = true
		}
	}
	var err error
	if remote != nil {
		err = remote.close()
	}
	if expired {
		return ctx.Err()
	}
	return err
}

// runtimeScopeFrom 把已归一化的 config.Scope 转换为 configdist.RuntimeScope。
func runtimeScopeFrom(scope config.Scope) configdist.RuntimeScope {
	return configdist.RuntimeScope{
		ProjectScope: configdist.ProjectScope{
			Env:     scope.Env,
			Cluster: scope.Cluster,
			Company: scope.Company,
			Project: scope.Project,
		},
		Service:   scope.Service,
		Color:     scope.Color,
		Namespace: scope.Namespace,
	}
}

// isTransientRemoteError 判断远端读取失败是否为暂时性错误（网络不可达、
// 超时、etcd 不可用等），只有这类错误才允许回退本地快照。认证失败、
// 权限不足等永久性错误返回 false，必须直接暴露给调用方而不是用过期
// 快照掩盖。未识别的错误同样返回 false（fail-closed，宁可失败也不以
// 未经确认的快照启动）。
//
// 该分类只服务于 Load 的缓存回退决策。后台同步循环（sync.go）从不咨询
// 它：除自身 context 取消外的一切失败都退避重试，取消则经 ctx.Err()
// 检查与可中断休眠立即退出。context.Canceled 在 Load 路径仍归为暂时性：
// Load 以 context.Background() 为父级，取消哨兵只会来自客户端自身正在
// 关闭（Close 竞态），此时回退缓存正是期望行为；若改为永久性会使该场景
// 的 Load 行为回退，而同步循环的退出语义完全由 ctx 驱动、不受此分类
// 影响。
func isTransientRemoteError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, clientv3.ErrNoAvailableEndpoints) {
		return true
	}
	// clientv3 会把请求超时/取消转换成裸的 context 哨兵错误。
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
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
// 和 Canceled。Unauthenticated、PermissionDenied、InvalidArgument（认证
// 失败）等其余状态码一律视为永久。
func isTransientGRPCCode(code codes.Code) bool {
	switch code {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return true
	default:
		return false
	}
}
