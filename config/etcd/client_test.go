package etcd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
)

func TestLoadUsesActiveReleaseAndPersistsCache(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"server":{"port":8081}}`)
	client := New(testClientConfig(t, endpoints, scope))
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
