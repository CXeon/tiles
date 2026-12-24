package configctl

import (
	"context"
	"fmt"
	"time"

	"github.com/CXeon/tiles/config"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// remoteSnapshot 是一次远端读取的结果：解码后的不可变快照，加上 active
// 键响应头携带的 revision，后续 watch 从该 revision 起衔接，不会漏读也
// 不会重读。
type remoteSnapshot struct {
	snapshot       *snapshot
	activeRevision int64
}

// remoteStore 封装对配置中心 etcd 集群的只读访问。
type remoteStore struct {
	client         *clientv3.Client
	requestTimeout time.Duration
}

const (
	// defaultDialKeepAliveTime / Timeout 开启 gRPC HTTP/2 PING 探活，避免长连
	// Watch 流在空闲时被云 LB/NAT/防火墙静默断开后永久假死、不再接收热更新。
	defaultDialKeepAliveTime    = 30 * time.Second
	defaultDialKeepAliveTimeout = 10 * time.Second
)

// newRemoteStore 按已归一化的 cfg 建立 etcd 连接，支持用户名/密码认证与
// 调用方提供的 mTLS 配置。clientCtx 绑定底层 etcd 客户端的生命周期（通常
// 为客户端关闭上下文），避免建连鉴权阻塞在 Close 之后。
func newRemoteStore(clientCtx context.Context, cfg Config) (*remoteStore, error) {
	client, err := clientv3.New(clientv3.Config{
		Context:              clientCtx,
		Endpoints:            cfg.Endpoints,
		DialTimeout:          cfg.DialTimeout,
		DialKeepAliveTime:    defaultDialKeepAliveTime,
		DialKeepAliveTimeout: defaultDialKeepAliveTimeout,
		Username:             cfg.Username,
		Password:             cfg.Password,
		TLS:                  cfg.TLS,
	})
	if err != nil {
		return nil, fmt.Errorf("configctl config: create client: %w", err)
	}
	return &remoteStore{client: client, requestTimeout: cfg.RequestTimeout}, nil
}

// close 关闭底层 etcd 客户端并释放其连接。
func (s *remoteStore) close() error {
	return s.client.Close()
}

// loadCurrent 在 requestTimeout 内读取 scope 当前 active 的 release 配置。
// 首先以默认的线性一致性读取读取 active 键；active 缺失或值为空、release
// ID 非法、release 中缺少该 scope 的配置键（ErrConfigMissing）均视为发布
// 协议错误直接返回。错误文本只包含键路径与合法的 release ID，不携带配置值。
func (s *remoteStore) loadCurrent(ctx context.Context, scope config.Scope) (remoteSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()

	aKey, err := activeKey(scope)
	if err != nil {
		return remoteSnapshot{}, err
	}
	activeResp, err := s.client.Get(ctx, aKey)
	if err != nil {
		return remoteSnapshot{}, fmt.Errorf("configctl config: read active key %q: %w", aKey, err)
	}
	if len(activeResp.Kvs) == 0 || len(activeResp.Kvs[0].Value) == 0 {
		return remoteSnapshot{}, fmt.Errorf("configctl config: active key %q is missing or empty", aKey)
	}
	releaseID := string(activeResp.Kvs[0].Value)

	cKey, err := configKey(scope, releaseID)
	if err != nil {
		// 不回显未校验通过的 releaseID 原文，防止 active 被误写入敏感文本时泄露。
		return remoteSnapshot{}, fmt.Errorf("configctl config: invalid release id referenced by %q: %w", aKey, err)
	}
	configResp, err := s.client.Get(ctx, cKey)
	if err != nil {
		return remoteSnapshot{}, fmt.Errorf("configctl config: read key %q of release %s: %w", cKey, releaseID, err)
	}
	if len(configResp.Kvs) == 0 {
		return remoteSnapshot{}, fmt.Errorf("%w: key %q in release %s", ErrConfigMissing, cKey, releaseID)
	}
	snap, err := newSnapshot(releaseID, configResp.Kvs[0].Value, false, time.Now())
	if err != nil {
		return remoteSnapshot{}, fmt.Errorf("configctl config: decode key %q of release %s: %w", cKey, releaseID, err)
	}
	return remoteSnapshot{snapshot: snap, activeRevision: activeResp.Header.Revision}, nil
}

// watchActive 从 startRevision 起监听 scope 的 active 键，返回事件 channel。
// 键校验错误原样向上返回给调用方，绝不把它转换成一个静默关闭的 channel。
func (s *remoteStore) watchActive(ctx context.Context, scope config.Scope, startRevision int64) (clientv3.WatchChan, error) {
	key, err := activeKey(scope)
	if err != nil {
		return nil, err
	}
	return s.client.Watch(ctx, key, clientv3.WithRev(startRevision)), nil
}
