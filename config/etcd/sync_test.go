package etcd

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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

func TestApplyRemoteNoOpBranchRefreshesStatusWithoutCacheWrite(t *testing.T) {
	client := New(testClientConfig(t, []string{"127.0.0.1:1"}, testScope()))
	// Start from a cache-like snapshot: stale, loaded long ago.
	staleSnap, err := newSnapshot(releaseOne, []byte(`{"a":1}`), true, time.Unix(100, 0))
	require.NoError(t, err)
	client.mu.Lock()
	client.publishLocked(staleSnap)
	client.mu.Unlock()
	cache := newDiskCache(filepath.Join(t.TempDir(), "application.json"))
	client.syncCache = cache
	require.True(t, client.Status().Stale)

	// The same release and checksum arrives from etcd: the snapshot was just
	// re-confirmed, so Stale must clear and LastSuccessfulSync advance, while
	// the cache is not rewritten and no event is disturbed (task 6).
	confirmed, err := newSnapshot(releaseOne, []byte(`{"a":1}`), false, time.Now())
	require.NoError(t, err)
	require.NoError(t, client.applyRemote(remoteSnapshot{snapshot: confirmed}))
	status := client.Status()
	require.Equal(t, releaseOne, status.ReleaseID)
	require.False(t, status.Stale)
	require.Equal(t, confirmed.loadedAt, status.LastSuccessfulSync)
	_, err = os.Stat(cache.path)
	require.True(t, os.IsNotExist(err), "unchanged release must not rewrite the cache")

	// A different release still persists first and only then swaps memory.
	require.NoError(t, client.applyRemote(remoteSnapshot{snapshot: mustSnapshotWithRelease(t, releaseTwo, `{"a":1}`)}))
	require.Equal(t, releaseTwo, client.Status().ReleaseID)
	cached, err := cache.load()
	require.NoError(t, err)
	require.Equal(t, releaseTwo, cached.releaseID)
}

func TestSecondLoadIsIdempotentNoOp(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"v":1}`)
	client := New(testClientConfig(t, endpoints, scope))
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	beforeCache, err := os.ReadFile(client.cfg.CachePath)
	require.NoError(t, err)
	beforeStatus := client.Status()
	// A second Load must be an idempotent no-op: nil return, no re-load, no
	// cache rewrite, and no second sync loop whose field writes would race
	// the live loop's unlocked reads.
	require.NoError(t, client.Load())
	require.Equal(t, beforeStatus, client.Status())
	afterCache, err := os.ReadFile(client.cfg.CachePath)
	require.NoError(t, err)
	require.Equal(t, beforeCache, afterCache)
	// The one live sync loop keeps converging afterwards.
	putRelease(t, raw, scope, releaseTwo, `{"v":2}`)
	require.Eventually(t, func() bool {
		return client.GetInt("v") == 2 && client.Status().ReleaseID == releaseTwo
	}, 5*time.Second, 20*time.Millisecond)
}

func TestConcurrentFirstLoadPublishesExactlyOnce(t *testing.T) {
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"v":1}`)
	client := New(testClientConfig(t, endpoints, scope))
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })

	const loaders = 8
	results := make([]error, loaders)
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	for i := range loaders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-barrier
			results[i] = client.Load()
		}()
	}
	close(barrier)
	wg.Wait()
	// Every concurrent Load agrees: success, one consistent published
	// snapshot, and no sync failure (a second started loop would watch over
	// a remote that setRemoteLocked just closed and go into retry backoff).
	for _, err := range results {
		require.NoError(t, err)
	}
	require.Equal(t, releaseOne, client.Status().ReleaseID)
	require.Equal(t, 1, client.GetInt("v"))
	require.False(t, client.Status().Stale)
	require.Equal(t, int64(0), client.failedSyncs.Load())
	// The single live sync loop keeps converging afterwards.
	putRelease(t, raw, scope, releaseTwo, `{"v":2}`)
	require.Eventually(t, func() bool {
		return client.GetInt("v") == 2 && client.Status().ReleaseID == releaseTwo
	}, 5*time.Second, 20*time.Millisecond)
}

func TestCacheStartedClientClearsStaleWhenReleaseUnchanged(t *testing.T) {
	server := newRestartableEtcd(t)
	cfg := testClientConfig(t, server.Endpoints(), testScope())
	require.NoError(t, newDiskCache(cfg.CachePath).save(mustSnapshotWithRelease(t, releaseCached, `{"value":"old"}`)))
	server.Stop()
	client := New(cfg)
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	require.True(t, client.Status().Stale)
	beforeCache, err := os.ReadFile(cfg.CachePath)
	require.NoError(t, err)
	server.Start()
	// etcd returns with active pointing at the very release the cache
	// holds: the snapshot is confirmed in place, not replaced.
	putRelease(t, server.Client(t), cfg.Scope, releaseCached, `{"value":"old"}`)
	require.Eventually(t, func() bool {
		return !client.Status().Stale && client.Status().ReleaseID == releaseCached
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, "old", client.GetString("value"))
	afterCache, err := os.ReadFile(cfg.CachePath)
	require.NoError(t, err)
	require.Equal(t, beforeCache, afterCache, "unchanged release must not rewrite the cache")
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
