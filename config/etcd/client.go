package etcd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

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
}

var _ config.Config = (*Client)(nil)

// New 返回一个尚未加载的 etcd 配置客户端；参数的校验与默认值补齐在
// Load 中进行。
func New(cfg Config) *Client {
	return &Client{cfg: cfg}
}

// Load 执行首次配置加载。校验并补齐默认配置后创建 etcd 客户端，在
// RequestTimeout 内读取 active release；远端数据必须先成功写入本地缓存，
// 再发布为内存快照。远端读取失败先经 isTransientRemoteError 分类：只有
// 网络不可达、超时、etcd 不可用等暂时性错误才回退本地缓存，缓存同样
// 失败时两个原因统一归入 ErrNoValidSnapshot；认证失败、权限不足等永久
// 性错误直接返回，不读取缓存。
func (c *Client) Load() error {
	c.mu.RLock()
	closed, cfg := c.closed, c.cfg
	c.mu.RUnlock()
	if closed {
		return ErrClientClosed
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
		defer c.mu.Unlock()
		if c.closed {
			remote.close()
			return ErrClientClosed
		}
		c.setRemoteLocked(remote)
		c.cfg = normalized
		c.scope = scope
		c.cache = cache
		c.publishLocked(remoteSnap.snapshot)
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
	defer c.mu.Unlock()
	if c.closed {
		remote.close()
		return ErrClientClosed
	}
	// 远端客户端保留打开，供后续后台同步/watch 重试使用。
	c.setRemoteLocked(remote)
	c.cfg = normalized
	c.scope = scope
	c.cache = cache
	c.publishLocked(cached)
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

// Watch 注册配置变更回调。事件投递在任务 5 中增加，本阶段只完成处理器
// 注册。
func (c *Client) Watch(handler config.ChangeHandler) error {
	if handler == nil {
		return errors.New("etcd config: watch handler must not be nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClientClosed
	}
	if !c.loaded {
		return config.ErrNotLoaded
	}
	c.handlers = append(c.handlers, handler)
	return nil
}

// Close 幂等地关闭客户端，释放底层 etcd 连接。
func (c *Client) Close(_ context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.handlers = nil
	remote := c.remote
	c.remote = nil
	c.mu.Unlock()
	if remote == nil {
		return nil
	}
	return remote.close()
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
