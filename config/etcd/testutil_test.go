package etcd

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CXeon/tiles/config"
	"github.com/CXeon/tiles/internal/configdist"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/server/v3/embed"
)

const (
	releaseOne    = "1111111111111111111111111111111111111111"
	releaseTwo    = "2222222222222222222222222222222222222222"
	releaseThree  = "3333333333333333333333333333333333333333"
	releaseCached = "cccccccccccccccccccccccccccccccccccccccc"
)

// mustSnapshotWithRelease builds a non-stale snapshot of releaseID's payload
// or fails the test.
func mustSnapshotWithRelease(t *testing.T, releaseID, payload string) *snapshot {
	t.Helper()
	snap, err := newSnapshot(releaseID, []byte(payload), false, time.Unix(100, 0))
	if err != nil {
		t.Fatalf("newSnapshot(release %q) failed: %v", releaseID, err)
	}
	return snap
}

// writeCacheFixture writes an envelope document into a private fixture
// directory (0700) as a 0600 cache file and returns the file path.
func writeCacheFixture(t *testing.T, envelope string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create fixture directory: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restrict fixture directory: %v", err)
	}
	path := filepath.Join(dir, "application.json")
	if err := os.WriteFile(path, []byte(envelope), 0o600); err != nil {
		t.Fatalf("write fixture cache file: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("restrict fixture cache file: %v", err)
	}
	return path
}

// freeURL reserves an isolated loopback listen address for an embedded etcd
// listener. The tiny close/bind race is inherited from the registry/etcd test
// pattern this helper reuses.
func freeURL(t *testing.T) url.URL {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return url.URL{Scheme: "http", Host: address}
}

// startEmbeddedEtcd boots a single-node embedded etcd bound to isolated
// loopback ports and registers its shutdown with t. It returns the client
// endpoints.
func startEmbeddedEtcd(t *testing.T) []string {
	t.Helper()

	clientURL := freeURL(t)
	peerURL := freeURL(t)
	cfg := embed.NewConfig()
	cfg.Dir = t.TempDir()
	cfg.Logger = "zap"
	cfg.LogLevel = "error"
	cfg.ListenClientUrls = []url.URL{clientURL}
	cfg.AdvertiseClientUrls = []url.URL{clientURL}
	cfg.ListenPeerUrls = []url.URL{peerURL}
	cfg.AdvertisePeerUrls = []url.URL{peerURL}
	cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)

	server, err := embed.StartEtcd(cfg)
	require.NoError(t, err)
	select {
	case <-server.Server.ReadyNotify():
	case <-time.After(10 * time.Second):
		server.Close()
		t.Fatal("embedded etcd did not become ready")
	}
	t.Cleanup(server.Close)
	return []string{clientURL.String()}
}

// restartableEtcd wraps an embedded etcd whose lifecycle the test controls:
// one fixed loopback client/peer URL pair reserved up front, one temp data
// directory shared by every Start, and Stop cycles that wait for the server
// to fully terminate before the ports are reused.
type restartableEtcd struct {
	t         *testing.T
	cfg       *embed.Config
	server    *embed.Etcd
	endpoints []string
}

// newRestartableEtcd boots the server once on its fixed URLs and registers a
// final Stop cleanup; every later Start reuses the same URLs and data
// directory, so published state survives restarts.
func newRestartableEtcd(t *testing.T) *restartableEtcd {
	t.Helper()
	clientURL := freeURL(t)
	peerURL := freeURL(t)
	cfg := embed.NewConfig()
	cfg.Dir = t.TempDir()
	cfg.Logger = "zap"
	cfg.LogLevel = "error"
	cfg.ListenClientUrls = []url.URL{clientURL}
	cfg.AdvertiseClientUrls = []url.URL{clientURL}
	cfg.ListenPeerUrls = []url.URL{peerURL}
	cfg.AdvertisePeerUrls = []url.URL{peerURL}
	cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)
	server := &restartableEtcd{
		t:         t,
		cfg:       cfg,
		endpoints: []string{clientURL.String()},
	}
	t.Cleanup(server.Stop)
	server.Start()
	return server
}

// Start boots the embedded server on its fixed URLs, reusing the shared data
// directory, and blocks until it reports ready. Starting while already
// running is a no-op.
func (e *restartableEtcd) Start() {
	e.t.Helper()
	if e.server != nil {
		return
	}
	started, err := embed.StartEtcd(e.cfg)
	require.NoError(e.t, err)
	select {
	case <-started.Server.ReadyNotify():
	case <-time.After(10 * time.Second):
		started.Close()
		e.t.Fatal("embedded etcd did not become ready")
	}
	e.server = started
}

// Stop shuts the server down and waits until it has fully stopped. Repeated
// calls (and a Stop before any Start) are safe.
func (e *restartableEtcd) Stop() {
	if e.server == nil {
		return
	}
	server := e.server
	e.server = nil
	// embed.Etcd.Close returns no value in server/v3 v3.6; the server's own
	// done channel reports the completed shutdown.
	server.Close()
	select {
	case <-server.Server.StopNotify():
	case <-time.After(10 * time.Second):
		e.t.Fatal("embedded etcd did not stop")
	}
}

// Endpoints returns the fixed client endpoints of the server.
func (e *restartableEtcd) Endpoints() []string {
	return e.endpoints
}

// Client opens an unscoped etcd client against the server for publishing
// fixtures directly; it is closed via t.
func (e *restartableEtcd) Client(t *testing.T) *clientv3.Client {
	t.Helper()
	return newRawEtcdClient(t, e.endpoints)
}

// newRawEtcdClient opens an unscoped etcd client used by tests to publish
// fixtures directly, bypassing the runtime client under test.
func newRawEtcdClient(t *testing.T, endpoints []string) *clientv3.Client {
	t.Helper()
	client, err := clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return client
}

// putRelease publishes one immutable config key for releaseID and only then
// flips the project-level active key to that release.
func putRelease(t *testing.T, raw *clientv3.Client, scope config.Scope, releaseID string, payload string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	configKey, err := configdist.ConfigKey(runtimeScopeFrom(scope), releaseID)
	require.NoError(t, err)
	_, err = raw.Put(ctx, configKey, payload)
	require.NoError(t, err)
	putActive(t, raw, scope, releaseID)
}

// putActive writes only the project-level active key. It constructs scenarios
// where the referenced release carries no config key for the client's scope.
func putActive(t *testing.T, raw *clientv3.Client, scope config.Scope, releaseID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	activeKey, err := configdist.ActiveKey(runtimeScopeFrom(scope).ProjectScope)
	require.NoError(t, err)
	_, err = raw.Put(ctx, activeKey, releaseID)
	require.NoError(t, err)
}

// testScope returns the fully populated scope every test in this package
// compiles into its client.
func testScope() config.Scope {
	return config.Scope{
		Env:       "prod",
		Cluster:   "china",
		Company:   "acme",
		Project:   "account",
		Service:   "user",
		Color:     "clear",
		Namespace: "application",
	}
}

// testClientConfig derives a client config with a unique cache file below
// t.TempDir() and short request/retry timings so unreachable endpoints fail
// fast.
func testClientConfig(t *testing.T, endpoints []string, scope config.Scope) Config {
	t.Helper()
	return Config{
		Endpoints:      endpoints,
		DialTimeout:    5 * time.Second,
		RequestTimeout: 2 * time.Second,
		RetryMin:       10 * time.Millisecond,
		RetryMax:       50 * time.Millisecond,
		CachePath:      filepath.Join(t.TempDir(), "application.json"),
		Scope:          scope,
	}
}

// newLoadedTestClient boots an embedded etcd, publishes a releaseOne payload
// of {"number":1}, loads a client against it and registers the client's Close
// with t.
func newLoadedTestClient(t *testing.T) (*Client, *clientv3.Client) {
	t.Helper()
	endpoints := startEmbeddedEtcd(t)
	raw := newRawEtcdClient(t, endpoints)
	scope := testScope()
	putRelease(t, raw, scope, releaseOne, `{"number":1}`)
	client := New(testClientConfig(t, endpoints, scope))
	require.NoError(t, client.Load())
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
	return client, raw
}

// activateNumberRelease publishes {"number":<number>} under releaseID and
// flips the active pointer to it, delegating key construction and ordering to
// putRelease.
func activateNumberRelease(t *testing.T, raw *clientv3.Client, scope config.Scope, releaseID string, number int) {
	t.Helper()
	putRelease(t, raw, scope, releaseID, fmt.Sprintf(`{"number":%d}`, number))
}

// receiveInt receives one value from values, failing the test instead of
// hanging forever when no value arrives within five seconds.
func receiveInt(t *testing.T, values <-chan int) int {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a handler delivery")
		return 0
	}
}
