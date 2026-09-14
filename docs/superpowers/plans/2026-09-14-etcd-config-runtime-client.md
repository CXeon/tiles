# etcd Configuration Runtime Client Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add the shared etcd release protocol and a production-ready `config/etcd` implementation that loads one compiled namespace, falls back to a local snapshot, watches the project `active` pointer, and preserves the existing `config.Config` contract.

**Architecture:** `internal/configdist` owns the key-space, release manifest, deterministic encoding, and checksums shared by the runtime client and publisher. `config/etcd` resolves `active` to one immutable effective configuration, stores it as an atomic in-memory snapshot, persists a plaintext last-known-good file, and runs one resynchronizing watch loop after `Load()`.

**Tech Stack:** Go 1.25.5, etcd client/server v3.6.7, standard `encoding/json`, `github.com/mitchellh/mapstructure`, `github.com/stretchr/testify`.

**Spec:** `docs/superpowers/specs/2026-09-14-etcd-config-center-design.md`

## Global Constraints

- Scope is exactly `Env / Cluster / Company / Project / Service / Color / Namespace`; default `Color` is `clear`, default `Namespace` is `application`.
- The runtime client reads only `active` and its compiled `Service/Color/Namespace` payload. It never reads Git, source layers, SOPS files, or merges inheritance layers.
- One project release uses one Git commit SHA as its release ID; release payloads and manifest are immutable, while `active` is mutable.
- Initial remote failure may fall back only to a valid local snapshot; absence of both remote configuration and local snapshot makes `Load()` fail.
- A cache-started client performs simple full resynchronization when etcd returns; it does not replay historical configuration events.
- Local cache is plaintext, directory mode `0700`, file mode `0600`, and is written atomically. Documentation must prohibit `/tmp`, shared volumes, image layers, and Git worktrees for production cache paths.
- The etcd connection supports username/password and caller-supplied mTLS configuration. Runtime credentials are read-only operational credentials.
- Configuration values and secrets must never appear in logs or error text.
- Existing Apollo and Viper implementations remain unchanged except for shared documentation links.

---

### Task 1: Shared release protocol and key-space

**Files:**
- Create: `internal/configdist/keyspace.go`
- Create: `internal/configdist/keyspace_test.go`
- Create: `internal/configdist/release.go`
- Create: `internal/configdist/release_test.go`

**Interfaces:**
- Produces: `configdist.ProjectScope`, `configdist.RuntimeScope`, `configdist.ActiveKey`, `configdist.ManifestKey`, `configdist.ConfigKey`.
- Produces: `configdist.Manifest`, `configdist.ManifestEntry`, `configdist.Encode`, `configdist.DecodeObject`, `configdist.Checksum`.
- Consumes: no new project code.

- [ ] **Step 1: Write failing key-space tests**

```go
const releaseOne = "1111111111111111111111111111111111111111"

func requireValue[T any](t *testing.T, value T, err error) T {
	t.Helper()
	require.NoError(t, err)
	return value
}

func TestRuntimeScopeBuildsReleaseKeys(t *testing.T) {
	scope := RuntimeScope{
		ProjectScope: ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"},
		Service: "user", Color: "blue", Namespace: "application",
	}
	require.Equal(t, "/tiles/config/v1/prod/china/acme/account/active", requireValue(t, ActiveKey(scope.ProjectScope)))
	require.Equal(t, "/tiles/config/v1/prod/china/acme/account/releases/"+releaseOne+"/manifest", requireValue(t, ManifestKey(scope.ProjectScope, releaseOne)))
	require.Equal(t, "/tiles/config/v1/prod/china/acme/account/releases/"+releaseOne+"/user/blue/application", requireValue(t, ConfigKey(scope, releaseOne)))
}

func TestRuntimeScopeDefaultsAndRejectsEmptySegments(t *testing.T) {
	scope := RuntimeScope{ProjectScope: ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"}, Service: "user"}
	normalized, err := scope.Normalize()
	require.NoError(t, err)
	require.Equal(t, "clear", normalized.Color)
	require.Equal(t, "application", normalized.Namespace)
	_, err = (RuntimeScope{}).Normalize()
	require.ErrorIs(t, err, ErrInvalidScope)
}

func TestReleaseKeysRejectShortOrUppercaseIDs(t *testing.T) {
	scope := ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"}
	for _, releaseID := range []string{"abc123", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		_, err := ManifestKey(scope, releaseID)
		require.ErrorIs(t, err, ErrInvalidRelease)
	}
}
```

- [ ] **Step 2: Run the key-space tests and verify failure**

Run: `go test ./internal/configdist -run 'TestRuntimeScope' -v`

Expected: FAIL because `ProjectScope`, `RuntimeScope`, and key builders do not exist.

- [ ] **Step 3: Implement validated, escaped key builders**

```go
const RootPrefix = "/tiles/config/v1"

var (
	ErrInvalidScope   = errors.New("invalid configuration scope")
	ErrInvalidRelease = errors.New("invalid configuration release")
)

type ProjectScope struct {
	Env     string `json:"env"`
	Cluster string `json:"cluster"`
	Company string `json:"company"`
	Project string `json:"project"`
}

type RuntimeScope struct {
	ProjectScope
	Service   string `json:"service"`
	Color     string `json:"color"`
	Namespace string `json:"namespace"`
}

func (s RuntimeScope) Normalize() (RuntimeScope, error)
func ActiveKey(scope ProjectScope) (string, error)
func ManifestKey(scope ProjectScope, releaseID string) (string, error)
func ConfigKey(scope RuntimeScope, releaseID string) (string, error)
```

Each function must reject empty required segments, normalize empty color/namespace, require scope segments to match `^[A-Za-z0-9][A-Za-z0-9._-]*$`, URL-path-escape every scope segment independently, and never pass unescaped input to `path.Join`. This also excludes the special path segments `.` and `..`. Release IDs must be lowercase full Git object IDs matching `^[0-9a-f]{40}([0-9a-f]{24})?$`; they are validated rather than escaped.

- [ ] **Step 4: Write failing manifest and deterministic encoding tests**

```go
func TestEncodeIsDeterministicAndChecksumMatches(t *testing.T) {
	left := map[string]any{"server": map[string]any{"port": float64(8081)}, "enabled": true}
	right := map[string]any{"enabled": true, "server": map[string]any{"port": float64(8081)}}
	leftJSON, err := Encode(left)
	require.NoError(t, err)
	rightJSON, err := Encode(right)
	require.NoError(t, err)
	require.Equal(t, leftJSON, rightJSON)
	require.Len(t, Checksum(leftJSON), 64)
}

func TestDecodeObjectRejectsArrayRoot(t *testing.T) {
	_, err := DecodeObject([]byte(`["not", "an", "object"]`))
	require.ErrorIs(t, err, ErrInvalidPayload)
}

func TestManifestValidateRejectsMismatchedOrUnsortedEntries(t *testing.T) {
	manifest := Manifest{
		SchemaVersion: 1,
		ReleaseID:     releaseOne,
		SourceCommit:  releaseOne,
		Scope:         ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"},
		CreatedAt:     time.Unix(100, 0).UTC(),
		Entries: []ManifestEntry{
			{Service: "user", Color: "clear", Namespace: "logging", SHA256: strings.Repeat("a", 64), Size: 2},
			{Service: "user", Color: "clear", Namespace: "application", SHA256: strings.Repeat("b", 64), Size: 2},
		},
	}
	require.ErrorIs(t, manifest.Validate(), ErrInvalidPayload)
	manifest.Entries[0], manifest.Entries[1] = manifest.Entries[1], manifest.Entries[0]
	manifest.SourceCommit = strings.Repeat("2", 40)
	require.ErrorIs(t, manifest.Validate(), ErrInvalidPayload)
}
```

- [ ] **Step 5: Run the release tests and verify failure**

Run: `go test ./internal/configdist -run 'TestEncode|TestDecodeObject' -v`

Expected: FAIL because release types and encoding functions do not exist.

- [ ] **Step 6: Implement release types, deterministic JSON, and SHA-256**

```go
var ErrInvalidPayload = errors.New("invalid configuration payload")

type Manifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	ReleaseID     string          `json:"releaseId"`
	SourceCommit  string          `json:"sourceCommit"`
	Scope         ProjectScope    `json:"scope"`
	CreatedAt     time.Time       `json:"createdAt"`
	Entries       []ManifestEntry `json:"entries"`
}

type ManifestEntry struct {
	Service   string `json:"service"`
	Color     string `json:"color"`
	Namespace string `json:"namespace"`
	SHA256    string `json:"sha256"`
	Size      int    `json:"size"`
}

func Encode(value any) ([]byte, error)
func DecodeObject(payload []byte) (map[string]any, error)
func Checksum(payload []byte) string
func (m Manifest) Validate() error
```

Use `encoding/json`; reject trailing JSON tokens, non-object roots, duplicate manifest entries, invalid entry checksums, non-positive schema versions, mismatched `ReleaseID`/`SourceCommit`, and unsorted entries. Sort manifest entries by service, then color, then namespace before encoding.

- [ ] **Step 7: Run protocol tests**

Run: `go test ./internal/configdist -v`

Expected: PASS.

- [ ] **Step 8: Commit the shared protocol**

```bash
git add internal/configdist
git commit -m "feat(config): define etcd release protocol"
```

---

### Task 2: Runtime scope, immutable snapshot, reads, and diffs

**Files:**
- Modify: `config/config.go`
- Create: `config/etcd/types.go`
- Create: `config/etcd/snapshot.go`
- Create: `config/etcd/snapshot_test.go`
- Create: `config/etcd/testutil_test.go`

**Interfaces:**
- Consumes: `configdist.RuntimeScope`, `configdist.DecodeObject`, `configdist.Checksum`.
- Produces: `config.Scope`, `etcd.Config`, `etcd.Status`, internal `snapshot`, `newSnapshot`, `snapshot.get`, and `diffSnapshots`.

Create these test-only helpers in `snapshot_test.go` and `testutil_test.go`:

```go
const (
	releaseOne    = "1111111111111111111111111111111111111111"
	releaseTwo    = "2222222222222222222222222222222222222222"
	releaseThree  = "3333333333333333333333333333333333333333"
	releaseCached = "cccccccccccccccccccccccccccccccccccccccc"
)

func mustSnapshotWithRelease(t *testing.T, releaseID, payload string) *snapshot
func mustSnapshot(t *testing.T, payload string) *snapshot
func changeKeys(event *config.ChangeEvent) []string
func changeTypes(event *config.ChangeEvent) []config.ChangeType
```

Put the constants and `mustSnapshotWithRelease` in `testutil_test.go`; `mustSnapshot` uses `releaseOne`. The change helpers preserve event order while extracting exactly one field from each change.

- [ ] **Step 1: Write failing snapshot access and conversion tests**

```go
func TestSnapshotReadsNestedValuesAndUnmarshals(t *testing.T) {
	payload := []byte(`{"database":{"host":"mysql.internal","port":3306},"enabled":"true"}`)
	snap, err := newSnapshot("1111111111111111111111111111111111111111", payload, false, time.Unix(100, 0))
	require.NoError(t, err)
	require.Equal(t, "mysql.internal", snap.getString("database.host"))
	require.Equal(t, 3306, snap.getInt("database.port"))
	require.True(t, snap.getBool("enabled"))
	var database struct {
		Host string `mapstructure:"host"`
		Port int    `mapstructure:"port"`
	}
	require.NoError(t, snap.unmarshalKey("database", &database))
	require.Equal(t, "mysql.internal", database.Host)
}

func TestDiffSnapshotsReturnsSortedLeafChanges(t *testing.T) {
	oldSnap := mustSnapshot(t, `{"a":1,"nested":{"remove":true,"same":"x"}}`)
	newSnap := mustSnapshot(t, `{"a":2,"nested":{"add":"y","same":"x"}}`)
	event := diffSnapshots(oldSnap, newSnap)
	require.Equal(t, []string{"a", "nested.add", "nested.remove"}, changeKeys(event))
	require.Equal(t, []config.ChangeType{config.ChangeTypeModified, config.ChangeTypeAdded, config.ChangeTypeDeleted}, changeTypes(event))
}

func TestSnapshotUnmarshalErrorDoesNotLeakValue(t *testing.T) {
	snap := mustSnapshot(t, `{"database":{"password":"actual-secret"}}`)
	var target struct {
		Database struct {
			Password int `mapstructure:"password"`
		} `mapstructure:"database"`
	}
	err := snap.unmarshal(&target)
	require.ErrorIs(t, err, ErrDecodeConfig)
	require.NotContains(t, err.Error(), "actual-secret")
}
```

- [ ] **Step 2: Run snapshot tests and verify failure**

Run: `go test ./config/etcd -run 'TestSnapshot|TestDiffSnapshots' -v`

Expected: FAIL because the package and snapshot implementation do not exist.

- [ ] **Step 3: Add the public scope and runtime options**

Add to `config/config.go`:

```go
type Scope struct {
	Env       string
	Cluster   string
	Company   string
	Project   string
	Service   string
	Color     string
	Namespace string
}
```

Create `config/etcd/types.go` with:

```go
var ErrDecodeConfig = errors.New("decode configuration into target failed")

type Config struct {
	Endpoints     []string
	Username      string
	Password      string
	TLS           *tls.Config
	DialTimeout   time.Duration
	RequestTimeout time.Duration
	RetryMin      time.Duration
	RetryMax      time.Duration
	CachePath     string
	Scope         config.Scope
}

type Status struct {
	ReleaseID         string
	Stale             bool
	LastSuccessfulSync time.Time
}
```

Defaults: dial timeout `5s`, request timeout `5s`, retry minimum `1s`, retry maximum `30s`, color `clear`, namespace `application`. Validation requires at least one endpoint, all other scope fields, a non-empty cache path, positive timeouts, and `RetryMin <= RetryMax`. Clone caller-provided TLS configuration before use.

- [ ] **Step 4: Implement immutable snapshots and precise diffs**

```go
type snapshot struct {
	releaseID string
	checksum  string
	data      map[string]any
	payload   []byte
	stale     bool
	loadedAt  time.Time
}

func newSnapshot(releaseID string, payload []byte, stale bool, loadedAt time.Time) (*snapshot, error)
func (s *snapshot) get(key string) any
func (s *snapshot) getString(key string) string
func (s *snapshot) getInt(key string) int
func (s *snapshot) getBool(key string) bool
func (s *snapshot) getFloat64(key string) float64
func (s *snapshot) unmarshal(target any) error
func (s *snapshot) unmarshalKey(key string, target any) error
func diffSnapshots(oldSnapshot, newSnapshot *snapshot) *config.ChangeEvent
```

Decode with `configdist.DecodeObject`, clone returned map/slice values before exposing them, walk dot-separated paths, use explicit numeric/string conversions compatible with current Apollo/Viper behavior, and use `mapstructure.Decode` for unmarshal operations. Translate mapstructure failures to `ErrDecodeConfig` with only the requested key path and target type; never wrap raw conversion errors because they may contain configuration values. Flatten only leaf values for diffs, compare with `reflect.DeepEqual`, and sort keys before constructing changes.

- [ ] **Step 5: Run snapshot tests**

Run: `go test ./config/etcd -run 'TestSnapshot|TestDiffSnapshots' -v`

Expected: PASS.

- [ ] **Step 6: Commit scope and snapshot behavior**

```bash
git add config/config.go config/etcd/types.go config/etcd/snapshot.go config/etcd/snapshot_test.go config/etcd/testutil_test.go
git commit -m "feat(config): add etcd snapshot model"
```

---

### Task 3: Secure atomic local snapshot cache

**Files:**
- Create: `config/etcd/cache.go`
- Create: `config/etcd/cache_test.go`
- Modify: `config/etcd/testutil_test.go`

**Interfaces:**
- Consumes: internal `snapshot`, `newSnapshot`.
- Produces: `diskCache`, `newDiskCache`, `diskCache.load`, `diskCache.save`.

Add `func writeCacheFixture(t *testing.T, envelope string) string` to `testutil_test.go`; it creates a private parent directory, writes one `0600` cache fixture, and returns its path.

- [ ] **Step 1: Write failing cache round-trip, permission, and corruption tests**

```go
func TestDiskCacheRoundTripAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "application.json")
	cache := newDiskCache(path)
	want := mustSnapshotWithRelease(t, "1111111111111111111111111111111111111111", `{"server":{"port":8081}}`)
	require.NoError(t, cache.save(want))
	got, err := cache.load()
	require.NoError(t, err)
	require.Equal(t, want.releaseID, got.releaseID)
	require.True(t, got.stale)
	fileInfo, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
	dirInfo, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
}

func TestDiskCacheRejectsChecksumMismatch(t *testing.T) {
	path := writeCacheFixture(t, `{"schemaVersion":1,"releaseId":"1111111111111111111111111111111111111111","sha256":"bad","data":{"enabled":true}}`)
	_, err := newDiskCache(path).load()
	require.ErrorIs(t, err, ErrInvalidCache)
}
```

- [ ] **Step 2: Run cache tests and verify failure**

Run: `go test ./config/etcd -run 'TestDiskCache' -v`

Expected: FAIL because `diskCache` and `ErrInvalidCache` do not exist.

- [ ] **Step 3: Implement the versioned cache envelope and atomic write**

```go
var ErrInvalidCache = errors.New("invalid configuration cache")

type cacheEnvelope struct {
	SchemaVersion int             `json:"schemaVersion"`
	ReleaseID     string          `json:"releaseId"`
	SHA256        string          `json:"sha256"`
	SavedAt       time.Time       `json:"savedAt"`
	Data          json.RawMessage `json:"data"`
}

type diskCache struct {
	path string
}

func newDiskCache(path string) *diskCache
func (c *diskCache) load() (*snapshot, error)
func (c *diskCache) save(s *snapshot) error
```

`save` must create/chmod the immediate parent to `0700`, create a `0600` temporary file in the same directory, encode the envelope, `Sync`, close, rename to the target, chmod the target to `0600`, and sync the parent directory. Remove only the exact temporary file on failure. `load` must reject wrong schema version, empty or invalid release ID, checksum mismatch, invalid JSON object payload, a cache file whose permission bits are broader than `0600`, or an immediate cache directory whose permission bits are broader than `0700`. Mark the loaded snapshot stale.

- [ ] **Step 4: Run cache tests**

Run: `go test ./config/etcd -run 'TestDiskCache' -v`

Expected: PASS.

- [ ] **Step 5: Commit local cache support**

```bash
git add config/etcd/cache.go config/etcd/cache_test.go config/etcd/testutil_test.go
git commit -m "feat(config): persist last-known-good etcd snapshot"
```

---

### Task 4: Initial remote load with local fallback

**Files:**
- Create: `config/etcd/client.go`
- Create: `config/etcd/remote.go`
- Create: `config/etcd/client_test.go`
- Modify: `config/etcd/testutil_test.go`

**Interfaces:**
- Consumes: `config.Config`, `config.Scope`, `configdist.ActiveKey`, `configdist.ConfigKey`, `diskCache`, and `snapshot`.
- Produces: `etcd.Client`, `etcd.New`, `Client.Load`, all `config.Config` read methods, `Client.Status`, and internal `remoteStore.loadCurrent`.

- [ ] **Step 1: Add an embedded-etcd test harness**

Create the same isolated listener and `embed.StartEtcd` pattern used by `registry/etcd/testutil_test.go`, but keep helpers local to package `config/etcd`:

```go
func startEmbeddedEtcd(t *testing.T) []string
func newRawEtcdClient(t *testing.T, endpoints []string) *clientv3.Client
func putRelease(t *testing.T, raw *clientv3.Client, scope config.Scope, releaseID string, payload string)
func testScope() config.Scope
func testClientConfig(t *testing.T, endpoints []string, scope config.Scope) Config
```

`putRelease` must write the immutable config key first and the project `active` key second. `testClientConfig` uses a unique cache file under `t.TempDir()` and short request/retry durations; all helpers register cleanup for clients and embedded servers they create.

- [ ] **Step 2: Write failing remote-load and fallback tests**

```go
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
```

- [ ] **Step 3: Run initial-load tests and verify failure**

Run: `go test ./config/etcd -run 'TestLoad' -v`

Expected: FAIL because `Client`, `New`, and remote loading do not exist.

- [ ] **Step 4: Implement the remote store**

```go
type remoteSnapshot struct {
	snapshot       *snapshot
	activeRevision int64
}

type remoteStore struct {
	client         *clientv3.Client
	requestTimeout time.Duration
}

func newRemoteStore(cfg Config) (*remoteStore, error)
func (s *remoteStore) loadCurrent(ctx context.Context, scope configdist.RuntimeScope) (remoteSnapshot, error)
func (s *remoteStore) close() error
```

`loadCurrent` performs a default linearizable `Get(active)`, rejects missing/empty active values, then gets the immutable config key for that release. It returns the active response header revision for watch handoff. Errors may include key paths and release IDs, but never payload bytes.

- [ ] **Step 5: Implement the one-shot client and local fallback**

```go
var (
	ErrNoValidSnapshot = errors.New("no valid configuration snapshot")
	ErrClientClosed    = errors.New("configuration client closed")
)

type Client struct {
	cfg       Config
	scope     configdist.RuntimeScope
	remote    *remoteStore
	cache     *diskCache
	mu        sync.RWMutex
	snapshot  *snapshot
	status    Status
	loaded    bool
	closed    bool
}

func New(cfg Config) *Client
func (c *Client) Load() error
func (c *Client) Status() Status
```

`Load` validates/defaults configuration, creates the etcd client, tries remote with `RequestTimeout`, persists remote data before publishing it in memory, and falls back to `diskCache.load` on any remote load error. Wrap both causes under `ErrNoValidSnapshot` if fallback fails. Add compile-time assertion `var _ config.Config = (*Client)(nil)` and implement read methods by delegating to the current immutable snapshot. `Watch` may register handlers at this stage; Task 5 adds delivery. `Close` must safely close the etcd client even before background synchronization exists.

- [ ] **Step 6: Run client tests under the race detector**

Run: `go test -race ./config/etcd -run 'TestLoad' -v`

Expected: PASS.

- [ ] **Step 7: Commit initial remote and fallback loading**

```bash
git add config/etcd/client.go config/etcd/remote.go config/etcd/client_test.go config/etcd/testutil_test.go
git commit -m "feat(config): load etcd release with cache fallback"
```

---

### Task 5: Active-pointer watch and full resynchronization

**Files:**
- Modify: `config/etcd/client.go`
- Modify: `config/etcd/remote.go`
- Create: `config/etcd/sync.go`
- Create: `config/etcd/sync_test.go`
- Modify: `config/etcd/testutil_test.go`

**Interfaces:**
- Consumes: `remoteStore.loadCurrent`, `remoteSnapshot.activeRevision`, `diskCache.save`.
- Produces: internal `Client.startSync`, `Client.syncLoop`, `Client.applyRemote`, and `remoteStore.watchActive`.

- [ ] **Step 1: Write failing hot-update and cache-recovery tests**

```go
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
	server.Start()
	putRelease(t, server.Client(t), cfg.Scope, releaseTwo, `{"value":"new"}`)
	require.Eventually(t, func() bool {
		return client.GetString("value") == "new" && !client.Status().Stale
	}, 5*time.Second, 20*time.Millisecond)
}
```

Extend the test harness with a restartable embedded-etcd wrapper:

```go
type restartableEtcd struct {
	t         *testing.T
	cfg       *embed.Config
	server    *embed.Etcd
	endpoints []string
}

func newRestartableEtcd(t *testing.T) *restartableEtcd
func (e *restartableEtcd) Start()
func (e *restartableEtcd) Stop()
func (e *restartableEtcd) Endpoints() []string
func (e *restartableEtcd) Client(t *testing.T) *clientv3.Client
```

Allocate fixed loopback client/peer URLs once, reuse one temporary data directory across `Start`, wait for `ReadyNotify`, wait for `StopNotify` in `Stop`, make repeated `Stop` safe, and register final cleanup.

- [ ] **Step 2: Run synchronization tests and verify failure**

Run: `go test -race ./config/etcd -run 'TestActiveChange|TestCacheStartedClient' -v`

Expected: FAIL because `Load()` does not start synchronization.

- [ ] **Step 3: Implement exact-key watch creation**

```go
func (s *remoteStore) watchActive(ctx context.Context, scope configdist.ProjectScope, startRevision int64) (clientv3.WatchChan, error) {
	key, err := configdist.ActiveKey(scope)
	if err != nil {
		return nil, err
	}
	return s.client.Watch(ctx, key, clientv3.WithRev(startRevision)), nil
}
```

Propagate key-validation errors before starting or restarting a watch; never convert them into a silently closed channel.

- [ ] **Step 4: Implement one resynchronizing state machine**

```go
func (c *Client) startSync(initialRevision int64)
func (c *Client) syncLoop(ctx context.Context, initialRevision int64)
func (c *Client) fullSync(ctx context.Context) (int64, error)
func (c *Client) applyRemote(next remoteSnapshot) error
```

Behavior:

1. Remote-started clients watch from `initialRevision + 1` so changes between `Get` and watch creation are not lost.
2. Cache-started clients begin with `fullSync` because they have no trustworthy etcd revision.
3. Any watch error, cancellation by compaction, channel close, DELETE event, malformed active value, or config fetch failure keeps the current snapshot and returns to `fullSync` with exponential backoff capped by `RetryMax`.
4. A successful full sync resets backoff and establishes a new watch from the returned revision plus one.
5. `applyRemote` validates and persists the cache before replacing in-memory state. Identical release IDs and checksums are no-ops.
6. Retries stop immediately when the client context is canceled.

Use a private jitter source or injectable delay function so tests use deterministic short intervals; never call `time.Sleep` directly in tests.

- [ ] **Step 5: Add missed-update and malformed-release tests**

```go
func TestWatchHandoffDoesNotMissActiveUpdate(t *testing.T)
func TestInvalidNewReleaseKeepsCurrentSnapshot(t *testing.T)
func TestDeletedActiveKeepsCurrentSnapshotAndResyncs(t *testing.T)
func TestCacheWriteFailureRejectsNewInMemorySnapshot(t *testing.T)
```

Each test must assert the retained release ID and value, not merely the absence of a panic.

- [ ] **Step 6: Run synchronization tests**

Run: `go test -race ./config/etcd -run 'TestActive|TestCacheStarted|TestWatchHandoff|TestInvalidNewRelease|TestDeletedActive|TestCacheWriteFailure' -v`

Expected: PASS.

- [ ] **Step 7: Commit automatic synchronization**

```bash
git add config/etcd/client.go config/etcd/remote.go config/etcd/sync.go config/etcd/sync_test.go
git commit -m "feat(config): watch active etcd release"
```

---

### Task 6: Ordered change handlers and complete shutdown

**Files:**
- Modify: `config/etcd/client.go`
- Modify: `config/etcd/sync.go`
- Create: `config/etcd/events.go`
- Create: `config/etcd/events_test.go`

**Interfaces:**
- Consumes: `diffSnapshots`, `config.ChangeHandler`.
- Produces: `Client.Watch`, `Client.Close`, internal non-blocking ordered `eventQueue`.

Before the tests, extend `config/etcd/testutil_test.go` with these exact helpers:

```go
func newLoadedTestClient(t *testing.T) (*Client, *clientv3.Client)
func activateNumberRelease(t *testing.T, raw *clientv3.Client, scope config.Scope, releaseID string, number int)
func receiveInt(t *testing.T, values <-chan int) int
```

`newLoadedTestClient` starts embedded etcd, publishes `releaseOne` with `{"number":1}`, loads the client, and registers `Close`. `activateNumberRelease` delegates to `putRelease`; `receiveInt` selects between the channel and a five-second timer so failures do not hang.

- [ ] **Step 1: Write failing handler ordering and shutdown tests**

```go
func TestWatchRequiresLoadAndDeliversChangesInOrder(t *testing.T) {
	client := New(testClientConfig(t, []string{"127.0.0.1:1"}, testScope()))
	require.ErrorIs(t, client.Watch(func(*config.ChangeEvent) {}), config.ErrNotLoaded)
	loaded, raw := newLoadedTestClient(t)
	versions := make(chan int, 2)
	require.NoError(t, loaded.Watch(func(event *config.ChangeEvent) {
		versions <- int(event.Changes[0].NewValue.(float64))
	}))
	activateNumberRelease(t, raw, loaded.cfg.Scope, releaseTwo, 2)
	activateNumberRelease(t, raw, loaded.cfg.Scope, releaseThree, 3)
	require.Equal(t, 2, receiveInt(t, versions))
	require.Equal(t, 3, receiveInt(t, versions))
}

func TestSlowHandlerDoesNotBlockSnapshotRefresh(t *testing.T) {
	client, raw := newLoadedTestClient(t)
	block := make(chan struct{})
	require.NoError(t, client.Watch(func(*config.ChangeEvent) { <-block }))
	activateNumberRelease(t, raw, client.cfg.Scope, releaseTwo, 2)
	activateNumberRelease(t, raw, client.cfg.Scope, releaseThree, 3)
	require.Eventually(t, func() bool { return client.GetInt("number") == 3 }, 5*time.Second, 20*time.Millisecond)
	close(block)
}

func TestCloseStopsSyncAndRejectsFurtherWatch(t *testing.T) {
	client, _ := newLoadedTestClient(t)
	require.NoError(t, client.Close(context.Background()))
	require.ErrorIs(t, client.Watch(func(*config.ChangeEvent) {}), ErrClientClosed)
	require.NoError(t, client.Close(context.Background()))
}
```

- [ ] **Step 2: Run event tests and verify failure**

Run: `go test -race ./config/etcd -run 'TestWatch|TestSlowHandler|TestClose' -v`

Expected: FAIL because event dispatch is not implemented completely.

- [ ] **Step 3: Implement the ordered queue and handler isolation**

```go
type queuedEvent struct {
	event    *config.ChangeEvent
	handlers []config.ChangeHandler
}

type eventQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []queuedEvent
	closed bool
}

func newEventQueue() *eventQueue
func (q *eventQueue) enqueue(item queuedEvent) bool
func (q *eventQueue) run(ctx context.Context, done chan<- struct{})
func (q *eventQueue) close()
```

`applyRemote` replaces the in-memory snapshot first, takes a copy of registered handlers, and enqueues a diff only when at least one leaf changed. The queue uses a mutex/condition and append operation so slow callbacks never block remote synchronization. Recover a callback panic inside the event worker and continue with the next handler; do not include event values in panic diagnostics.

- [ ] **Step 4: Complete Watch and Close lifecycle**

```go
func (c *Client) Watch(handler config.ChangeHandler) error
func (c *Client) Close(ctx context.Context) error
```

Reject nil handlers. `Close` is idempotent: mark closed, cancel the root context, close/wake the event queue, wait for sync and event workers or return `ctx.Err()`, then close etcd. Never hold `Client.mu` while waiting. Reads after close return the last snapshot; mutating lifecycle methods return `ErrClientClosed`.

- [ ] **Step 5: Run event and full package tests**

Run: `go test -race ./config/etcd -v`

Expected: PASS with no race reports.

- [ ] **Step 6: Commit events and shutdown**

```bash
git add config/etcd/client.go config/etcd/sync.go config/etcd/events.go config/etcd/events_test.go
git commit -m "feat(config): deliver ordered etcd change events"
```

---

### Task 7: Runtime documentation and repository verification

**Files:**
- Create: `config/etcd/README.md`
- Modify: `config/README.md`
- Modify: `README.md`
- Test: `config/etcd/*_test.go`
- Test: `internal/configdist/*_test.go`

**Interfaces:**
- Consumes: all runtime interfaces from Tasks 1–6.
- Produces: documented initialization, operational security requirements, and final runtime verification evidence.

- [ ] **Step 1: Write README examples that compile as tests**

Add `ExampleNew` to `config/etcd/client_test.go` before documenting it:

```go
func ExampleNew() {
	cfg := etcdconfig.New(etcdconfig.Config{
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
```

- [ ] **Step 2: Run the example test**

Run: `go test ./config/etcd -run ExampleNew -v`

Expected: PASS.

- [ ] **Step 3: Document runtime behavior and security boundaries**

`config/etcd/README.md` must include: full `Config` fields, mTLS example, exact etcd keys read, remote-first/cache-fallback startup table, stale status inspection, automatic active watch, re-unmarshal requirement for components, plaintext cache permissions, and a warning that config values must not be logged. Its network section must state that production etcd is reached directly over internal mTLS and is not exposed through Nginx.

Update `config/README.md` and root `README.md` to list `config/etcd` as the GitOps-oriented remote configuration implementation. Do not describe Apollo migration or claim that etcd provides a management UI.

- [ ] **Step 4: Run focused verification**

Run: `go test -race ./internal/configdist ./config/etcd`

Expected: PASS with no race reports.

- [ ] **Step 5: Run repository verification**

Run: `go test ./...`

Expected: PASS for all repository packages.

- [ ] **Step 6: Inspect formatting and dependency state**

Run: `gofmt -w internal/configdist/*.go config/config.go config/etcd/*.go`

Run: `go mod tidy`

Run: `git diff --check`

Expected: no output from `git diff --check`; `go.mod` keeps etcd v3.6.7 and promotes only dependencies directly imported by the new packages.

- [ ] **Step 7: Commit runtime docs and final adjustments**

```bash
git add README.md config/README.md config/etcd internal/configdist go.mod go.sum
git commit -m "docs(config): document etcd runtime client"
```

---

## Self-Review Record

- **Spec coverage:** §2 scope and defaults → Tasks 1–2; §5.1 key-space/release protocol → Task 1; §6 runtime reads and lifecycle → Tasks 2, 4–6; §6.2 plaintext cache → Task 3; §7 authentication/network boundaries → Tasks 2, 4, and 7; §8 client/compatibility tests → Tasks 2–7.
- **Placeholder scan:** all referenced production types and test helpers have an owning file and an explicit signature; no deferred implementation placeholders remain.
- **Type consistency:** `Client` implements every method of the existing `config.Config`; `config.Scope` converts once to `configdist.RuntimeScope`; publisher-facing release types live only in `internal/configdist`; `Status` is additive and does not change the shared interface.
