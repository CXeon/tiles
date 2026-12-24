package configctl

import (
	"context"
	"testing"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
)

func TestLoadUsesActiveReleaseAndPersistsCache(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"server":{"port":8081}}`)
	client := New(testClientConfig(t, endpoints, scope))
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	require.NoError(t, client.Load(context.Background()))

	hasPort, err := client.Has("server.port")
	require.NoError(t, err)
	require.True(t, hasPort)

	port, err := client.GetInt("server.port")
	require.NoError(t, err)
	require.Equal(t, 8081, port)
	require.Equal(t, releaseOne, client.Status().ReleaseID)
	require.False(t, client.Status().Stale)
	require.False(t, client.Status().LastSuccessfulSync.IsZero())
	require.FileExists(t, client.cfg.CachePath)
}

func TestReadMethodsReturnErrNotLoadedBeforeLoad(t *testing.T) {
	client := New(testClientConfig(t, []string{"127.0.0.1:1"}, testScope()))

	_, err := client.Has("server.port")
	require.ErrorIs(t, err, config.ErrNotLoaded)
	_, err = client.Get("server.port")
	require.ErrorIs(t, err, config.ErrNotLoaded)
	_, err = client.GetString("server.port")
	require.ErrorIs(t, err, config.ErrNotLoaded)
	_, err = client.GetInt("server.port")
	require.ErrorIs(t, err, config.ErrNotLoaded)
	_, err = client.GetBool("server.port")
	require.ErrorIs(t, err, config.ErrNotLoaded)
	_, err = client.GetFloat64("server.port")
	require.ErrorIs(t, err, config.ErrNotLoaded)
	require.ErrorIs(t, client.Unmarshal(&struct{}{}), config.ErrNotLoaded)
	require.ErrorIs(t, client.UnmarshalKey("server", &struct{}{}), config.ErrNotLoaded)
	require.ErrorIs(t, client.Watch(func(*config.ChangeEvent) {}), config.ErrNotLoaded)
}

func TestLoadFallsBackToValidCache(t *testing.T) {
	cfg := testClientConfig(t, []string{"127.0.0.1:1"}, testScope())
	require.NoError(t, newDiskCache(cfg.CachePath).save(mustSnapshotWithRelease(t, releaseCached, `{"server":{"port":8080}}`)))
	client := New(cfg)
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	require.NoError(t, client.Load(context.Background()))

	port, err := client.GetInt("server.port")
	require.NoError(t, err)
	require.Equal(t, 8080, port)
	require.True(t, client.Status().Stale)
}

func TestLoadHonorsCallerContextCancellationWithoutCacheFallback(t *testing.T) {
	cfg := testClientConfig(t, []string{"127.0.0.1:1"}, testScope())
	require.NoError(t, newDiskCache(cfg.CachePath).save(mustSnapshotWithRelease(t, releaseCached, `{"server":{"port":8080}}`)))
	client := New(cfg)
	t.Cleanup(func() { _ = client.Close(context.Background()) })

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, client.Load(canceledCtx), context.Canceled)
	_, err := client.GetInt("server.port")
	require.ErrorIs(t, err, config.ErrNotLoaded)
}

func TestLoadHonorsCallerContextDeadlineWithoutCacheFallback(t *testing.T) {
	cfg := testClientConfig(t, []string{"127.0.0.1:1"}, testScope())
	cfg.RequestTimeout = 5 * time.Second
	require.NoError(t, newDiskCache(cfg.CachePath).save(mustSnapshotWithRelease(t, releaseCached, `{"server":{"port":8080}}`)))
	client := New(cfg)
	t.Cleanup(func() { _ = client.Close(context.Background()) })

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, client.Load(shortCtx), context.DeadlineExceeded)
	_, err := client.GetInt("server.port")
	require.ErrorIs(t, err, config.ErrNotLoaded)
}

func TestLoadFailsWhenRemoteAndCacheAreUnavailable(t *testing.T) {
	client := New(testClientConfig(t, []string{"127.0.0.1:1"}, testScope()))
	err := client.Load(context.Background())
	require.ErrorIs(t, err, ErrNoValidSnapshot)
}

func TestLoadFailsWhenConfigKeyMissing(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	putActive(t, raw, testScope(), releaseOne)
	client := New(testClientConfig(t, endpoints, testScope()))
	require.ErrorIs(t, client.Load(context.Background()), ErrConfigMissing)
}

func TestLoadDoesNotLeakMalformedActiveValue(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	putActive(t, raw, testScope(), "top-secret-leaked-value")
	client := New(testClientConfig(t, endpoints, testScope()))
	err := client.Load(context.Background())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "top-secret-leaked-value")
}

func TestConfigNormalizeRejectsEmptyEndpointAndNewClonesSlice(t *testing.T) {
	endpoints := []string{"127.0.0.1:2379"}
	cfg := testClientConfig(t, endpoints, testScope())
	client := New(cfg)
	endpoints[0] = "mutated-endpoint"
	require.Equal(t, []string{"127.0.0.1:2379"}, client.cfg.Endpoints)

	badCfg := testClientConfig(t, []string{"  "}, testScope())
	badClient := New(badCfg)
	require.Error(t, badClient.Load(context.Background()))
}

func TestCloseAcceptsNilContextAndAfterCloseLoadAndWatchReturnConfigErrClientClosed(t *testing.T) {
	client := New(testClientConfig(t, []string{"127.0.0.1:1"}, testScope()))
	require.NoError(t, client.Close(nil))
	require.ErrorIs(t, client.Load(context.Background()), config.ErrClientClosed)
	require.ErrorIs(t, client.Watch(func(*config.ChangeEvent) {}), config.ErrClientClosed)
}

func TestIsTransientRemoteErrorClassifiesPermanentFailures(t *testing.T) {
	require.False(t, isTransientRemoteError(rpctypes.ErrGRPCAuthFailed))
	require.False(t, isTransientRemoteError(rpctypes.ErrGRPCInvalidAuthToken))
	require.False(t, isTransientRemoteError(rpctypes.ErrGRPCPermissionDenied))
	require.False(t, isTransientRemoteError(context.Canceled))
	require.True(t, isTransientRemoteError(context.DeadlineExceeded))
	require.True(t, isTransientRemoteError(rpctypes.ErrGRPCTimeout))
	require.True(t, isTransientRemoteError(rpctypes.ErrGRPCStopped))
}

// ExampleNew 展示 README 中的最小客户端构造方式。本测试文件是内部测试
// 包（package configctl），因此示例使用未限定的 New/Config；语义与 README
// 示例一致。New 不建立连接，示例无需可用的 etcd 集群。
func ExampleNew() {
	cfg := New(Config{
		Endpoints: []string{"https://etcd.internal:2379"},
		Scope: config.Scope{
			Env: "prod", Cluster: "china", Company: "acme", Project: "account",
			Service: "user", Color: "clear", Namespace: "application",
		},
		CachePath: "/var/lib/user-service/config/application.json",
	})
	_ = cfg
	// Output:
}
