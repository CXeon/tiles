package etcd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CXeon/tiles/internal/configdist"
	"github.com/stretchr/testify/require"
)

func TestActiveChangeReplacesSnapshotWithoutCallingWatch(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"feature":{"enabled":false}}`)
	client := New(testClientConfig(t, endpoints, scope))
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	putRelease(t, raw, scope, releaseTwo, `{"feature":{"enabled":true}}`)
	require.Eventually(t, func() bool {
		return client.GetBool("feature.enabled") && client.Status().ReleaseID == releaseTwo
	}, 5*time.Second, 20*time.Millisecond)
	// The replacement must be durable before it is visible: the cache file
	// holds releaseTwo.
	cached, err := newDiskCache(client.cfg.CachePath).load()
	require.NoError(t, err)
	require.Equal(t, releaseTwo, cached.releaseID)
}

func TestCacheStartedClientConvergesWhenEtcdReturns(t *testing.T) {
	server := newRestartableEtcd(t)
	cfg := testClientConfig(t, server.Endpoints(), testScope())
	cfg.RetryMin = 10 * time.Millisecond
	cfg.RetryMax = 50 * time.Millisecond
	require.NoError(t, newDiskCache(cfg.CachePath).save(mustSnapshotWithRelease(t, releaseCached, `{"value":"old"}`)))
	server.Stop()
	client := New(cfg)
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	require.Equal(t, "old", client.GetString("value"))
	require.True(t, client.Status().Stale)
	server.Start()
	putRelease(t, server.Client(t), cfg.Scope, releaseTwo, `{"value":"new"}`)
	require.Eventually(t, func() bool {
		return client.GetString("value") == "new" && !client.Status().Stale
	}, 5*time.Second, 20*time.Millisecond)
}

// waitFailedSyncs blocks until the sync loop has processed (and rejected) at
// least one failed attempt, making "current snapshot kept" assertions
// deterministic without any sleeps.
func waitFailedSyncs(t *testing.T, client *Client) {
	t.Helper()
	require.Eventually(t, func() bool {
		return client.failedSyncs.Load() >= 1
	}, 5*time.Second, 20*time.Millisecond)
}

func TestWatchHandoffDoesNotMissActiveUpdate(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"handoff":"one"}`)
	client := New(testClientConfig(t, endpoints, scope))
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	// Flip active immediately after Load returns: the sync loop may not have
	// opened its watch yet, but watching from initialRevision+1 must still
	// deliver the change that happened between the Load Get and the watch.
	putRelease(t, raw, scope, releaseTwo, `{"handoff":"two"}`)
	require.Eventually(t, func() bool {
		return client.GetString("handoff") == "two" && client.Status().ReleaseID == releaseTwo
	}, 5*time.Second, 20*time.Millisecond)
}

func TestInvalidNewReleaseKeepsCurrentSnapshot(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"flag":true}`)
	client := New(testClientConfig(t, endpoints, scope))
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	// Point active at a release that carries no config key for this scope.
	putActive(t, raw, scope, releaseTwo)
	waitFailedSyncs(t, client)
	require.Equal(t, releaseOne, client.Status().ReleaseID)
	require.True(t, client.GetBool("flag"))
	// The loop must stay alive and converge once a valid release appears.
	putRelease(t, raw, scope, releaseThree, `{"flag":false}`)
	require.Eventually(t, func() bool {
		return !client.GetBool("flag") && client.Status().ReleaseID == releaseThree
	}, 5*time.Second, 20*time.Millisecond)
}

func TestDeletedActiveKeepsCurrentSnapshotAndResyncs(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"n":1}`)
	client := New(testClientConfig(t, endpoints, scope))
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	activeKey, err := configdist.ActiveKey(runtimeScopeFrom(scope).ProjectScope)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = raw.Delete(ctx, activeKey)
	require.NoError(t, err)
	waitFailedSyncs(t, client)
	require.Equal(t, releaseOne, client.Status().ReleaseID)
	require.Equal(t, 1, client.GetInt("n"))
	putRelease(t, raw, scope, releaseTwo, `{"n":2}`)
	require.Eventually(t, func() bool {
		return client.GetInt("n") == 2 && client.Status().ReleaseID == releaseTwo
	}, 5*time.Second, 20*time.Millisecond)
}

func TestCacheWriteFailureRejectsNewInMemorySnapshot(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"secret":"one"}`)
	cfg := testClientConfig(t, endpoints, scope)
	dir := t.TempDir()
	cfg.CachePath = filepath.Join(dir, "private", "application.json")
	client := New(cfg)
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	require.Equal(t, "one", client.GetString("secret"))
	// Break the cache directory deterministically (independent of the OS
	// user): replace it with a regular file so save()'s MkdirAll fails.
	require.NoError(t, os.RemoveAll(dir))
	require.NoError(t, os.WriteFile(dir, []byte("not a directory"), 0o600))
	putRelease(t, raw, scope, releaseTwo, `{"secret":"two"}`)
	waitFailedSyncs(t, client)
	// A release that cannot be persisted must never reach memory.
	require.Equal(t, releaseOne, client.Status().ReleaseID)
	require.Equal(t, "one", client.GetString("secret"))
}

func TestApplyRemoteSkipsIdenticalReleaseAndAppliesNewOne(t *testing.T) {
	client := New(testClientConfig(t, []string{"127.0.0.1:1"}, testScope()))
	snap := mustSnapshotWithRelease(t, releaseOne, `{"a":1}`)
	client.mu.Lock()
	client.publishLocked(snap)
	client.mu.Unlock()
	cache := newDiskCache(filepath.Join(t.TempDir(), "application.json"))
	client.syncCache = cache
	before := client.Status()
	require.NoError(t, client.applyRemote(remoteSnapshot{snapshot: snap}))
	require.Equal(t, before, client.Status())
	_, err := os.Stat(cache.path)
	require.True(t, os.IsNotExist(err), "identical release must not rewrite the cache")
	// Same payload under a different release ID is a new release and applies.
	require.NoError(t, client.applyRemote(remoteSnapshot{snapshot: mustSnapshotWithRelease(t, releaseTwo, `{"a":1}`)}))
	require.Equal(t, releaseTwo, client.Status().ReleaseID)
	cached, err := cache.load()
	require.NoError(t, err)
	require.Equal(t, releaseTwo, cached.releaseID)
}

func TestNextBackoffGrowsExponentiallyAndCaps(t *testing.T) {
	cfg := Config{RetryMin: 10 * time.Millisecond, RetryMax: 50 * time.Millisecond}
	var delay time.Duration
	distinct := map[time.Duration]bool{}
	for i := 0; i < 32; i++ {
		delay = nextBackoff(cfg, delay)
		require.GreaterOrEqual(t, delay, cfg.RetryMin/2)
		require.LessOrEqual(t, delay, cfg.RetryMax)
		distinct[delay] = true
	}
	require.Greater(t, len(distinct), 1, "capped retries must still jitter")
}
