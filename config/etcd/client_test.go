package etcd

import (
	"context"
	"testing"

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
	require.NoError(t, client.Load())
	require.Equal(t, 8081, client.GetInt("server.port"))
	require.Equal(t, releaseOne, client.Status().ReleaseID)
	require.False(t, client.Status().Stale)
	require.False(t, client.Status().LastSuccessfulSync.IsZero())
	require.FileExists(t, client.cfg.CachePath)
}

func TestLoadFallsBackToValidCache(t *testing.T) {
	cfg := testClientConfig(t, []string{"127.0.0.1:1"}, testScope())
	require.NoError(t, newDiskCache(cfg.CachePath).save(mustSnapshotWithRelease(t, releaseCached, `{"server":{"port":8080}}`)))
	client := New(cfg)
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	require.NoError(t, client.Load())
	require.Equal(t, 8080, client.GetInt("server.port"))
	require.True(t, client.Status().Stale)
}

func TestLoadFailsWhenRemoteAndCacheAreUnavailable(t *testing.T) {
	client := New(testClientConfig(t, []string{"127.0.0.1:1"}, testScope()))
	err := client.Load()
	require.ErrorIs(t, err, ErrNoValidSnapshot)
}

func TestLoadFailsWhenConfigKeyMissing(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	putActive(t, raw, testScope(), releaseOne)
	client := New(testClientConfig(t, endpoints, testScope()))
	require.ErrorIs(t, client.Load(), ErrConfigMissing)
}

func TestIsTransientRemoteErrorClassifiesPermanentFailures(t *testing.T) {
	require.False(t, isTransientRemoteError(rpctypes.ErrGRPCAuthFailed))
	require.False(t, isTransientRemoteError(rpctypes.ErrGRPCInvalidAuthToken))
	require.False(t, isTransientRemoteError(rpctypes.ErrGRPCPermissionDenied))
	require.True(t, isTransientRemoteError(context.DeadlineExceeded))
	require.True(t, isTransientRemoteError(rpctypes.ErrGRPCTimeout))
	require.True(t, isTransientRemoteError(rpctypes.ErrGRPCStopped))
}

// ExampleNew 展示 README 中的最小客户端构造方式。本测试文件是内部测试
// 包（package etcd），因此示例使用未限定的 New/Config 而非调用方视角的
// etcdconfig.New/etcdconfig.Config；语义与 README 示例一致。New 不建立
// 连接，示例无需可用的 etcd 集群。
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
