# etcd 配置运行时客户端实施计划

> **面向实施者：** 必须使用 `superpowers:subagent-driven-development`（推荐）或 `superpowers:executing-plans`，逐项执行本计划。所有步骤使用复选框（`- [ ]`）跟踪进度。

**目标：** 增加共享的 etcd 发布协议和生产可用的 `config/etcd` 实现。客户端加载一个已经编译完成的 namespace，在远端不可用时回退到本地快照，监听项目级 `active` 指针，并保持现有 `config.Config` 接口契约不变。

**架构：** `internal/configdist` 负责运行时客户端与发布器共用的键空间、release manifest、确定性编码和校验和。`config/etcd` 将 `active` 解析为一份不可变的有效配置，以原子内存快照保存，同时持久化一份明文的最后有效文件，并在 `Load()` 后启动一个可重新同步的监听循环。

**技术栈：** Go 1.25.5、etcd client/server v3.6.7、标准库 `encoding/json`、`github.com/mitchellh/mapstructure`、`github.com/stretchr/testify`。

**设计文档：** `docs/superpowers/specs/2026-09-14-etcd-config-center-design.md`

## 全局约束

- 配置作用域严格为 `Env / Cluster / Company / Project / Service / Color / Namespace`；`Color` 默认是 `clear`，`Namespace` 默认是 `application`。
- 运行时客户端只读取 `active` 和自身已编译的 `Service/Color/Namespace` 配置值，不读取 Git、源配置层或 SOPS 文件，也不在运行时合并继承层。
- 一个项目 release 使用一个 Git commit SHA 作为 release ID；release 配置值和 manifest 不可变，只有 `active` 可变。
- 首次读取远端失败时，只能回退到有效的本地快照；远端配置和本地快照都不存在时，`Load()` 必须失败。
- 缓存回退仅限网络不可达、超时、etcd 不可用等暂时性错误；认证失败、权限不足等永久性错误使 `Load()` 直接失败，不得回退本地快照。
- 当前 release 中不存在请求的 `Service/Color/Namespace` 配置键时，`Load()` 返回 `ErrConfigMissing`，不得以空配置启动。
- 使用缓存启动的客户端在 etcd 恢复后执行一次简单的全量同步，不回放历史配置事件。
- 本地缓存是明文，目录权限为 `0700`、文件权限为 `0600`，并采用原子写入。生产缓存路径不得使用 `/tmp`、共享卷、镜像层或 Git 工作树。
- etcd 连接支持用户名/密码和调用方提供的 mTLS 配置；运行时凭证仅具有只读权限。
- 配置值和密钥不得出现在日志或错误文本中。
- 除增加交叉文档链接外，不修改现有 Apollo 和 Viper 实现。

---

### 任务 1：共享发布协议和键空间

**文件：**
- 新建：`internal/configdist/keyspace.go`
- 新建：`internal/configdist/keyspace_test.go`
- 新建：`internal/configdist/release.go`
- 新建：`internal/configdist/release_test.go`

**接口关系：**
- 产出：`configdist.ProjectScope`、`configdist.RuntimeScope`、`configdist.ActiveKey`、`configdist.ManifestKey`、`configdist.ConfigKey`。
- 产出：`configdist.Manifest`、`configdist.ManifestEntry`、`configdist.Encode`、`configdist.DecodeObject`、`configdist.Checksum`。
- 依赖：不依赖新增的项目代码。

- [ ] **步骤 1：编写会失败的键空间测试**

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

- [ ] **步骤 2：运行键空间测试并确认失败**

运行：`go test ./internal/configdist -run 'TestRuntimeScope' -v`

预期：失败，因为 `ProjectScope`、`RuntimeScope` 和键构造函数尚不存在。

- [ ] **步骤 3：实现带校验和转义的键构造函数**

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

每个函数都必须拒绝空的必填维度，将空 color/namespace 规范化为默认值，并要求所有作用域维度匹配 `^[A-Za-z0-9][A-Za-z0-9._-]*$`。每个维度需要独立做 URL 路径转义，未经转义的输入不得传入 `path.Join`；该规则同时排除特殊路径段 `.` 和 `..`。Release ID 必须是匹配 `^[0-9a-f]{40}([0-9a-f]{24})?$` 的小写完整 Git 对象 ID，对它只做格式校验，不做转义。

- [ ] **步骤 4：编写会失败的 manifest 与确定性编码测试**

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

- [ ] **步骤 5：运行 release 测试并确认失败**

运行：`go test ./internal/configdist -run 'TestEncode|TestDecodeObject' -v`

预期：失败，因为 release 类型和编码函数尚不存在。

- [ ] **步骤 6：实现 release 类型、确定性 JSON 和 SHA-256**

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

使用 `encoding/json`；拒绝尾随 JSON token、非对象根节点、重复 manifest 条目、无效条目校验和、非正数 schema 版本、`ReleaseID` 与 `SourceCommit` 不一致以及条目未排序等情况。编码前依次按 service、color、namespace 对 manifest 条目排序。

- [ ] **步骤 7：运行协议测试**

运行：`go test ./internal/configdist -v`

预期：通过。

- [ ] **步骤 8：提交共享协议实现**

```bash
git add internal/configdist
git commit -m "feat(config): define etcd release protocol"
```

---

### 任务 2：运行时作用域、不可变快照、读取与差异计算

**文件：**
- 修改：`config/config.go`
- 新建：`config/etcd/types.go`
- 新建：`config/etcd/snapshot.go`
- 新建：`config/etcd/snapshot_test.go`
- 新建：`config/etcd/testutil_test.go`

**接口关系：**
- 依赖：`configdist.RuntimeScope`、`configdist.DecodeObject`、`configdist.Checksum`。
- 产出：`config.Scope`、`etcd.Config`、`etcd.Status`，以及内部的 `snapshot`、`newSnapshot`、`snapshot.get`、`diffSnapshots`。

在 `snapshot_test.go` 和 `testutil_test.go` 中创建以下测试辅助项：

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

常量和 `mustSnapshotWithRelease` 放入 `testutil_test.go`；`mustSnapshot` 使用 `releaseOne`。变更辅助函数必须保持事件顺序，并从每个变更中只提取指定字段。

- [ ] **步骤 1：编写会失败的快照读取和类型转换测试**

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

- [ ] **步骤 2：运行快照测试并确认失败**

运行：`go test ./config/etcd -run 'TestSnapshot|TestDiffSnapshots' -v`

预期：失败，因为对应包和快照实现尚不存在。

- [ ] **步骤 3：增加公共作用域和运行时选项**

在 `config/config.go` 中增加：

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

创建 `config/etcd/types.go`，内容包括：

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

默认值：连接超时 `5s`、请求超时 `5s`、最小重试间隔 `1s`、最大重试间隔 `30s`、color 为 `clear`、namespace 为 `application`。校验要求至少一个 endpoint、其他作用域字段全部非空、缓存路径非空、所有超时为正数，且 `RetryMin <= RetryMax`。调用方传入的 TLS 配置必须克隆后再使用。

- [ ] **步骤 4：实现不可变快照和精确差异计算**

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

使用 `configdist.DecodeObject` 解码；对外暴露 map/slice 前必须克隆；按点号分隔路径逐级查找；数值和字符串转换需要与当前 Apollo/Viper 行为兼容；反序列化使用 `mapstructure.Decode`。mapstructure 失败时统一转换为 `ErrDecodeConfig`，错误中只包含请求的键路径和目标类型；不得包装原始转换错误，因为其中可能包含配置值。差异计算只展开叶子值，使用 `reflect.DeepEqual` 比较，并在构造变更前对键排序。

- [ ] **步骤 5：运行快照测试**

运行：`go test ./config/etcd -run 'TestSnapshot|TestDiffSnapshots' -v`

预期：通过。

- [ ] **步骤 6：提交作用域和快照行为**

```bash
git add config/config.go config/etcd/types.go config/etcd/snapshot.go config/etcd/snapshot_test.go config/etcd/testutil_test.go
git commit -m "feat(config): add etcd snapshot model"
```

---

### 任务 3：安全的原子本地快照缓存

**文件：**
- 新建：`config/etcd/cache.go`
- 新建：`config/etcd/cache_test.go`
- 修改：`config/etcd/testutil_test.go`

**接口关系：**
- 依赖：内部的 `snapshot`、`newSnapshot`。
- 产出：`diskCache`、`newDiskCache`、`diskCache.load`、`diskCache.save`。

在 `testutil_test.go` 中增加 `func writeCacheFixture(t *testing.T, envelope string) string`；它创建私有父目录，写入一个权限为 `0600` 的缓存测试文件，并返回该文件路径。

- [ ] **步骤 1：编写会失败的缓存往返、权限和损坏检测测试**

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

- [ ] **步骤 2：运行缓存测试并确认失败**

运行：`go test ./config/etcd -run 'TestDiskCache' -v`

预期：失败，因为 `diskCache` 和 `ErrInvalidCache` 尚不存在。

- [ ] **步骤 3：实现带版本的缓存封装和原子写入**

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

`save` 必须创建直接父目录或将其权限设为 `0700`，在同一目录创建权限为 `0600` 的临时文件，编码缓存封装后依次执行 `Sync`、关闭、重命名为目标文件、将目标权限设为 `0600`，最后同步父目录。失败时只删除本次创建的那个临时文件。`load` 必须拒绝 schema 版本错误、release ID 为空或格式无效、校验和不匹配、JSON 根节点不是有效对象、缓存文件权限宽于 `0600`，或直接父目录权限宽于 `0700` 的情况；从缓存加载的快照必须标记为过期状态。

- [ ] **步骤 4：运行缓存测试**

运行：`go test ./config/etcd -run 'TestDiskCache' -v`

预期：通过。

- [ ] **步骤 5：提交本地缓存支持**

```bash
git add config/etcd/cache.go config/etcd/cache_test.go config/etcd/testutil_test.go
git commit -m "feat(config): persist last-known-good etcd snapshot"
```

---

### 任务 4：首次远端加载与本地回退

**文件：**
- 新建：`config/etcd/client.go`
- 新建：`config/etcd/remote.go`
- 新建：`config/etcd/client_test.go`
- 修改：`config/etcd/testutil_test.go`

**接口关系：**
- 依赖：`config.Config`、`config.Scope`、`configdist.ActiveKey`、`configdist.ConfigKey`、`diskCache`、`snapshot`。
- 产出：`etcd.Client`、`etcd.New`、`Client.Load`、`config.Config` 的全部读取方法、`Client.Status`，以及内部的 `remoteStore.loadCurrent`。

- [ ] **步骤 1：增加嵌入式 etcd 测试工具**

采用 `registry/etcd/testutil_test.go` 已使用的隔离监听器和 `embed.StartEtcd` 模式，但辅助函数只保留在 `config/etcd` 包内部：

```go
func startEmbeddedEtcd(t *testing.T) []string
func newRawEtcdClient(t *testing.T, endpoints []string) *clientv3.Client
func putRelease(t *testing.T, raw *clientv3.Client, scope config.Scope, releaseID string, payload string)
func putActive(t *testing.T, raw *clientv3.Client, scope config.Scope, releaseID string)
func testScope() config.Scope
func testClientConfig(t *testing.T, endpoints []string, scope config.Scope) Config
```

`putRelease` 必须先写不可变配置键，再写项目级 `active` 键；`putActive` 只写项目级 `active` 键，用于构造 release 中没有配置键的场景。`testClientConfig` 在 `t.TempDir()` 下使用唯一缓存文件，并设置较短的请求和重试时间；所有辅助函数都要为其创建的客户端和嵌入式服务注册清理逻辑。

- [ ] **步骤 2：编写会失败的远端加载和缓存回退测试**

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
	require.True(t, isTransientRemoteError(rpctypes.ErrGRPCUnavailable))
}
```

- [ ] **步骤 3：运行首次加载测试并确认失败**

运行：`go test ./config/etcd -run 'TestLoad|TestIsTransientRemoteError' -v`

预期：失败，因为 `Client`、`New` 和远端加载逻辑尚不存在。

- [ ] **步骤 4：实现远端存储访问层**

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

`loadCurrent` 首先使用默认的线性一致性读取执行 `Get(active)`，拒绝 active 缺失或值为空的情况，然后读取该 release 下的不可变配置键；配置键不存在时返回 `ErrConfigMissing`，与 active 缺失同样视为发布协议错误。它返回 active 响应头中的 revision，供后续 watch 无缝衔接。错误中可以包含键路径和 release ID，但不得包含配置值字节。

- [ ] **步骤 5：实现单次加载客户端和本地回退**

```go
var (
	ErrNoValidSnapshot = errors.New("no valid configuration snapshot")
	ErrConfigMissing   = errors.New("configuration key missing from release")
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
func isTransientRemoteError(err error) bool
```

`Load` 校验并补齐默认配置，创建 etcd 客户端，在 `RequestTimeout` 内尝试远端读取；远端数据必须先成功持久化，再发布为内存快照。远端读取错误先经 `isTransientRemoteError` 分类：暂时性错误（网络不可达、超时、etcd 不可用）才回退 `diskCache.load`，缓存也失败时将两个原因统一归入 `ErrNoValidSnapshot`；认证失败、权限不足等永久性错误直接返回，不读取缓存。增加编译期断言 `var _ config.Config = (*Client)(nil)`，所有读取方法都委托给当前不可变快照。此阶段 `Watch` 可以完成处理器注册，事件投递在任务 5 中增加。即使后台同步尚未实现，`Close` 也必须能安全关闭 etcd 客户端。

- [ ] **步骤 6：在竞态检测器下运行客户端测试**

运行：`go test -race ./config/etcd -run 'TestLoad|TestIsTransientRemoteError' -v`

预期：通过，且无数据竞态。

- [ ] **步骤 7：提交首次远端加载和缓存回退**

```bash
git add config/etcd/client.go config/etcd/remote.go config/etcd/client_test.go config/etcd/testutil_test.go
git commit -m "feat(config): load etcd release with cache fallback"
```

---

### 任务 5：监听 active 指针并支持全量重新同步

**文件：**
- 修改：`config/etcd/client.go`
- 修改：`config/etcd/remote.go`
- 新建：`config/etcd/sync.go`
- 新建：`config/etcd/sync_test.go`
- 修改：`config/etcd/testutil_test.go`

**接口关系：**
- 依赖：`remoteStore.loadCurrent`、`remoteSnapshot.activeRevision`、`diskCache.save`。
- 产出：内部的 `Client.startSync`、`Client.syncLoop`、`Client.applyRemote`、`remoteStore.watchActive`。

- [ ] **步骤 1：编写会失败的热更新和缓存恢复测试**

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

扩展测试工具，增加一个可重启的嵌入式 etcd 封装：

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

只分配一次固定的 loopback client/peer URL，多次 `Start` 共用同一个临时数据目录；启动时等待 `ReadyNotify`，`Stop` 时等待 `StopNotify`，重复调用 `Stop` 必须安全，并注册最终清理逻辑。

- [ ] **步骤 2：运行同步测试并确认失败**

运行：`go test -race ./config/etcd -run 'TestActiveChange|TestCacheStartedClient' -v`

预期：失败，因为 `Load()` 尚未启动同步逻辑。

- [ ] **步骤 3：实现精确键监听**

```go
func (s *remoteStore) watchActive(ctx context.Context, scope configdist.ProjectScope, startRevision int64) (clientv3.WatchChan, error) {
	key, err := configdist.ActiveKey(scope)
	if err != nil {
		return nil, err
	}
	return s.client.Watch(ctx, key, clientv3.WithRev(startRevision)), nil
}
```

启动或重新启动 watch 前必须向上返回键校验错误，不能将错误转换成一个静默关闭的 channel。

- [ ] **步骤 4：实现单一的可重新同步状态机**

```go
func (c *Client) startSync(initialRevision int64)
func (c *Client) syncLoop(ctx context.Context, initialRevision int64)
func (c *Client) fullSync(ctx context.Context) (int64, error)
func (c *Client) applyRemote(next remoteSnapshot) error
```

行为要求：

1. 从远端成功启动的客户端从 `initialRevision + 1` 开始监听，避免遗漏 `Get` 与建立 watch 之间发生的变化。
2. 使用缓存启动的客户端先执行 `fullSync`，因为它没有可信的 etcd revision。
3. 遇到 watch 错误、因 compact 被取消、channel 关闭、DELETE 事件、active 值格式错误或配置读取失败时，保留当前快照，并以不超过 `RetryMax` 的指数退避重新进入 `fullSync`。
4. 全量同步成功后重置退避，并从返回 revision 的下一个版本建立新 watch。
5. `applyRemote` 必须先校验并持久化缓存，再替换内存状态；release ID 和校验和均相同时不做任何操作。
6. 客户端 context 被取消后立即停止重试。

使用私有抖动源或可注入的延迟函数，使测试能够使用确定性的短间隔；测试中不得直接调用 `time.Sleep`。

- [ ] **步骤 5：增加防遗漏更新和无效 release 测试**

```go
func TestWatchHandoffDoesNotMissActiveUpdate(t *testing.T)
func TestInvalidNewReleaseKeepsCurrentSnapshot(t *testing.T)
func TestDeletedActiveKeepsCurrentSnapshotAndResyncs(t *testing.T)
func TestCacheWriteFailureRejectsNewInMemorySnapshot(t *testing.T)
```

每个测试都必须断言保留下来的 release ID 和配置值，不能只验证“没有 panic”。

- [ ] **步骤 6：运行同步测试**

运行：`go test -race ./config/etcd -run 'TestActive|TestCacheStarted|TestWatchHandoff|TestInvalidNewRelease|TestDeletedActive|TestCacheWriteFailure' -v`

预期：通过，且无数据竞态。

- [ ] **步骤 7：提交自动同步实现**

```bash
git add config/etcd/client.go config/etcd/remote.go config/etcd/sync.go config/etcd/sync_test.go
git commit -m "feat(config): watch active etcd release"
```

---

### 任务 6：有序变更处理器和完整关闭流程

**文件：**
- 修改：`config/etcd/client.go`
- 修改：`config/etcd/sync.go`
- 新建：`config/etcd/events.go`
- 新建：`config/etcd/events_test.go`

**接口关系：**
- 依赖：`diffSnapshots`、`config.ChangeHandler`。
- 产出：`Client.Watch`、`Client.Close`，以及内部非阻塞的有序 `eventQueue`。

编写测试前，在 `config/etcd/testutil_test.go` 中增加以下辅助函数：

```go
func newLoadedTestClient(t *testing.T) (*Client, *clientv3.Client)
func activateNumberRelease(t *testing.T, raw *clientv3.Client, scope config.Scope, releaseID string, number int)
func receiveInt(t *testing.T, values <-chan int) int
```

`newLoadedTestClient` 启动嵌入式 etcd，发布内容为 `{"number":1}` 的 `releaseOne`，加载客户端并注册 `Close`。`activateNumberRelease` 委托给 `putRelease`；`receiveInt` 在结果 channel 和五秒定时器之间 select，避免测试失败时永久挂起。

- [ ] **步骤 1：编写会失败的处理器顺序和关闭测试**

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

- [ ] **步骤 2：运行事件测试并确认失败**

运行：`go test -race ./config/etcd -run 'TestWatch|TestSlowHandler|TestClose' -v`

预期：失败，因为事件分发尚未完整实现。

- [ ] **步骤 3：实现有序队列和处理器隔离**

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

`applyRemote` 先替换内存快照，再复制已注册处理器；只有至少一个叶子值发生变化时才将差异事件入队。队列通过互斥锁、条件变量和追加操作实现，慢回调不能阻塞远端同步。在事件 worker 内部捕获回调 panic，然后继续执行下一个处理器；panic 诊断信息不得包含事件值。

- [ ] **步骤 4：完成 Watch 和 Close 生命周期**

```go
func (c *Client) Watch(handler config.ChangeHandler) error
func (c *Client) Close(ctx context.Context) error
```

拒绝 nil 处理器。`Close` 必须幂等：标记客户端已关闭、取消根 context、关闭并唤醒事件队列、等待同步和事件 worker 结束；若调用方 context 先结束则返回 `ctx.Err()`，最后关闭 etcd。等待期间不得持有 `Client.mu`。关闭后的读取仍返回最后一份快照；会改变生命周期的方法返回 `ErrClientClosed`。

- [ ] **步骤 5：运行事件测试和包级完整测试**

运行：`go test -race ./config/etcd -v`

预期：通过，且无数据竞态报告。

- [ ] **步骤 6：提交事件分发和关闭流程**

```bash
git add config/etcd/client.go config/etcd/sync.go config/etcd/events.go config/etcd/events_test.go
git commit -m "feat(config): deliver ordered etcd change events"
```

---

### 任务 7：运行时文档和仓库级验证

**文件：**
- 新建：`config/etcd/README.md`
- 修改：`config/README.md`
- 修改：`README.md`
- 测试：`config/etcd/*_test.go`
- 测试：`internal/configdist/*_test.go`

**接口关系：**
- 依赖：任务 1–6 产出的全部运行时接口。
- 产出：初始化说明、运行安全要求，以及最终运行时验证证据。

- [ ] **步骤 1：先把 README 示例写成可编译测试**

编写文档前，先在 `config/etcd/client_test.go` 中增加 `ExampleNew`：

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

- [ ] **步骤 2：运行示例测试**

运行：`go test ./config/etcd -run ExampleNew -v`

预期：通过。

- [ ] **步骤 3：记录运行时行为和安全边界**

`config/etcd/README.md` 必须包括：完整 `Config` 字段、mTLS 示例、客户端实际读取的 etcd 键、远端优先/缓存回退启动表、过期状态检查、自动监听 active、组件热更新时需要重新反序列化、明文缓存权限，以及禁止记录配置值的警告。网络章节必须明确：生产 etcd 通过内网 mTLS 直连，不经过 Nginx 对外暴露。

更新 `config/README.md` 和根目录 `README.md`，将 `config/etcd` 列为面向 GitOps 的远程配置实现。不得描述 Apollo 迁移，也不得声称 etcd 自带配置管理 UI。

- [ ] **步骤 4：运行专项验证**

运行：`go test -race ./internal/configdist ./config/etcd`

预期：通过，且无数据竞态报告。

- [ ] **步骤 5：运行全仓库验证**

运行：`go test ./...`

预期：仓库全部包测试通过。

- [ ] **步骤 6：检查格式和依赖状态**

运行：`gofmt -w internal/configdist/*.go config/config.go config/etcd/*.go`

运行：`go mod tidy`

运行：`git diff --check`

预期：`git diff --check` 无输出；`go.mod` 保持 etcd v3.6.7，只将新包直接导入的依赖提升为直接依赖。

- [ ] **步骤 7：提交运行时文档和最终调整**

```bash
git add README.md config/README.md config/etcd internal/configdist go.mod go.sum
git commit -m "docs(config): document etcd runtime client"
```

---

## 自审记录

- **设计覆盖：** §2 作用域和默认值 → 任务 1–2；§5.1 键空间和发布协议 → 任务 1；§6 运行时读取和生命周期 → 任务 2、4–6；§6.2 明文缓存 → 任务 3；§7 认证和网络边界 → 任务 2、4、7；§8 客户端与兼容性测试 → 任务 2–7。
- **占位项检查：** 所有引用的生产类型和测试辅助函数都有明确的所属文件与函数签名，不存在延后实现的占位内容。
- **类型一致性：** `Client` 实现现有 `config.Config` 的全部方法；`config.Scope` 只转换一次成为 `configdist.RuntimeScope`；发布器使用的 release 类型只定义在 `internal/configdist`；`Status` 是增量能力，不改变共享接口。
