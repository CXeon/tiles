# Registry/etcd Discover–Watch Revision Handoff Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让每个 discovery scope 的 Watch 从对应 Discover 快照 revision 的下一条事件开始消费，消除标准 `Discover → Watch` 调用间隙中的永久事件丢失。

**Architecture:** `endpointCache` 把初始快照和固定的 `watchStartRevision` checkpoint 绑定到同一 registration generation，并在同一写锁内发布。`Discover` 为每个 scope 保存 `GetResponse.Header.Revision + 1`；`Watch` 在启动任何 goroutine 前一次性校验所有 scope checkpoint，再为每个项目级 prefix 使用自己的 `clientv3.WithRev`。clientv3 继续负责活跃 watcher 的可恢复断线续传，compaction 自动恢复和重复 Watch 生命周期仍留给风险 3。

**Tech Stack:** Go 1.25.5、etcd client/server v3.6.7、`github.com/bytedance/sonic`、`github.com/stretchr/testify`、嵌入式 etcd 集成测试。

**执行状态：** 已完成（2026-08-03）

**实现提交：**

- `d6e5d50 feat(registry): persist discovery checkpoints`
- `53ac8e7 feat(registry): require discovery before watch`
- `28ee291 fix(registry): hand off discovery revisions to watch`
- `045b4d9 docs(registry): document revision-aware watch`
- `7374e96 fix(registry): serialize watch preparation`

**执行说明：**

- 最终审查发现 Watch 读取 checkpoint 后仍可能与注册 generation 切换竞争，因此额外增加 `7374e96`，在 watcher 启动完成前持有 `registrationMu`。
- 全仓验证暴露出与本功能无关的 RPC Content-Type 旧测试期望；`3e76aee` 仅将测试与已有生产行为对齐，并保持为独立提交。
- 实现完成后的风险复核又确认风险 6 已随缓存副本机制解决，风险 4、7 为部分解决；Task 4 中的风险清单片段保留实施当时的目标状态，当前结论以 `registry-etcd-deferred-risks.md` 为准。

## Global Constraints

- 保留 `registry.Client` 现有方法签名；只新增公开标准错误 `registry.ErrDiscoveryRequired`，并收紧 Watch 前置条件。
- 标准流程固定为 `Register → Discover(scopes...) → Watch(scopes...) → GetService`；Watch 不读取初始快照。
- 每个 Company/Project scope 独立保存同一次成功 Range 的 `Header.Revision + 1`，并与初始缓存快照在同一 cache 写锁内发布。
- Watch 启动任何 goroutine 前必须验证全部请求 scope；缺 checkpoint 返回 `ErrDiscoveryRequired`，generation 不匹配返回 `ErrNotRegistered`。
- Watch 必须使用精确的 `clientv3.WithRev(watchStartRevision)`；不得降级为 revision 0 或当前 revision。
- checkpoint 是固定的初次 Watch 起点，不随事件推进；clientv3 负责活跃 watcher 的可恢复断线续传。
- compaction 后只停止 watcher；自动重新 Discover、缓存处置、错误暴露、重试、重复 Watch 和 ctx 生命周期仍属于风险 3。
- 集成测试使用嵌入式 etcd 和真实 revision；间隙事件只写一次，不用 sleep 假定 watcher 已建立。

---

## 文件变更总览

- 修改 `registry/registry.go`：新增可由 `errors.Is` 判断的 `ErrDiscoveryRequired`，并在接口注释中说明 Watch 前置条件。
- 修改 `registry/etcd/cache.go`：增加 scope key、discovery checkpoint、按 generation 原子发布和读取 checkpoint 的能力。
- 修改 `registry/etcd/cache_test.go`：覆盖 checkpoint 原子发布、部分 scope 更新、generation 隔离和 reset 清理。
- 修改 `registry/etcd/discovery.go`：Discover 捕获每个 Range revision；Watch 全量校验 checkpoint，并把精确 revision 传给 `clientv3.Watch`。
- 修改 `registry/etcd/discovery_test.go`：覆盖调用间隙 PUT/DELETE、多 scope 不同 revision、scope 子集、缺少 Discover、重新注册和 compaction。
- 修改 `registry/README.md`、`registry/etcd/README.md`：记录标准调用顺序、scope 对齐、checkpoint、readiness 和 compaction 限制。
- 修改 `docs/superpowers/registry-etcd-deferred-risks.md`：把风险 2 改写为 revision 衔接问题，记录完成状态并链接设计文档。
- 修改 `docs/superpowers/specs/2026-07-17-registry-etcd-discover-watch-revision-design.md`：实现完成后把已批准设计标记为已实现。

当前基线 `go test ./registry/... -count=1` 通过；`registry` 包本身没有测试文件，`registry/etcd` 的嵌入式 etcd 测试通过。

## 审阅导航

| 任务 | 交付结果 | 审阅重点 |
|---|---|---|
| 1. Checkpoint 原子状态 | Discover 快照和每 scope revision 一起提交 | checkpoint 是否只在全部 Discover 成功后可见，旧 generation 是否无法提交 |
| 2. Watch 前置条件 | 未 Discover 的任何 scope 阻止全部 watcher 启动 | 错误优先级、scope 子集、重新注册行为 |
| 3. Revision 无缝衔接 | 每个 prefix 使用自己的 `WithRev` | `R+1` 是否正确、PUT/DELETE 间隙、多 scope 不同 revision、compaction 不降级 |
| 4. 文档和风险清单 | 新契约、迁移方式、剩余限制对齐 | 示例是否把相同 scopes 同时传给 Discover 和 Watch |
| 5. 完整验证 | 普通测试、race、vet、全仓测试 | 是否没有格式错误、数据竞争或旧契约残留 |

### Task 1: 原子保存 Discover 快照和 scope checkpoint

**Files:**
- Modify: `registry/registry.go:8-19`
- Modify: `registry/etcd/cache.go:9-31,84-121`
- Modify: `registry/etcd/cache_test.go:9-107`
- Modify: `registry/etcd/discovery.go:44-84`
- Modify: `registry/etcd/discovery_test.go:51-128`

**Interfaces:**
- Consumes: `normalizeScopes(registry.Endpoint, []registry.DiscoveryScope) ([]registry.DiscoveryScope, error)`、`endpointCache.generation`、`clientv3.GetResponse.Header.Revision`。
- Produces: `scopeKey`、`scopeKeyFor(registry.DiscoveryScope) scopeKey`、`discoveryCheckpoint{watchStartRevision int64}`、`registry.ErrDiscoveryRequired`。
- Produces: `endpointCache.replaceAndSnapshot(uint64, []registry.DiscoveryScope, map[serviceKey]map[string]registry.Endpoint, map[scopeKey]discoveryCheckpoint) (registry.CompanyRegistry, bool)`。
- Produces: `endpointCache.watchStartRevisions(uint64, []registry.DiscoveryScope) (map[scopeKey]int64, error)`，供 Tasks 2–3 使用。

- [x] **Step 1: 编写 checkpoint 缓存和 Discover revision 的失败测试**

在 `registry/etcd/cache_test.go` 增加以下测试；它们要求部分 Discover 只更新参与 scope、reset 清空 checkpoint、旧 generation 不能提交：

```go
func TestEndpointCachePublishesAndReadsCheckpointsByScope(t *testing.T) {
    cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
    const generation = 1
    current := registry.DiscoveryScope{Company: "acme", Project: "account"}
    other := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
    cache.reset(generation)

    _, currentGeneration := cache.replaceAndSnapshot(
        generation,
        []registry.DiscoveryScope{current, other},
        map[serviceKey]map[string]registry.Endpoint{},
        map[scopeKey]discoveryCheckpoint{
            scopeKeyFor(current): {watchStartRevision: 11},
            scopeKeyFor(other):   {watchStartRevision: 21},
        },
    )
    require.True(t, currentGeneration)

    _, currentGeneration = cache.replaceAndSnapshot(
        generation,
        []registry.DiscoveryScope{current},
        map[serviceKey]map[string]registry.Endpoint{},
        map[scopeKey]discoveryCheckpoint{
            scopeKeyFor(current): {watchStartRevision: 31},
        },
    )
    require.True(t, currentGeneration)

    revisions, err := cache.watchStartRevisions(generation, []registry.DiscoveryScope{current, other})
    require.NoError(t, err)
    require.Equal(t, int64(31), revisions[scopeKeyFor(current)])
    require.Equal(t, int64(21), revisions[scopeKeyFor(other)])

    cache.reset(2)
    _, err = cache.watchStartRevisions(2, []registry.DiscoveryScope{current})
    require.ErrorIs(t, err, registry.ErrDiscoveryRequired)
    _, err = cache.watchStartRevisions(generation, []registry.DiscoveryScope{current})
    require.ErrorIs(t, err, registry.ErrNotRegistered)
}

func TestEndpointCacheRejectsOldGenerationSnapshotAndCheckpoint(t *testing.T) {
    cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
    current := registry.DiscoveryScope{Company: "acme", Project: "account"}
    cache.reset(2)

    _, currentGeneration := cache.replaceAndSnapshot(
        1,
        []registry.DiscoveryScope{current},
        map[serviceKey]map[string]registry.Endpoint{},
        map[scopeKey]discoveryCheckpoint{
            scopeKeyFor(current): {watchStartRevision: 10},
        },
    )
    require.False(t, currentGeneration)

    _, err := cache.watchStartRevisions(2, []registry.DiscoveryScope{current})
    require.ErrorIs(t, err, registry.ErrDiscoveryRequired)
}
```

在 `registry/etcd/discovery_test.go` 增加真实 etcd revision 测试：

```go
func TestDiscoverPublishesResponseRevisionPlusOne(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    registered, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)

    current := registry.DiscoveryScope{Company: registered.Company, Project: registered.Project}
    prefix, err := buildProjectPrefix(registered, current)
    require.NoError(t, err)
    before, err := client.handler.cli.Get(context.Background(), prefix, clientv3.WithPrefix())
    require.NoError(t, err)

    _, err = client.Discover(context.Background())
    require.NoError(t, err)
    revisions, err := client.handler.cache.watchStartRevisions(
        currentGeneration(t, client),
        []registry.DiscoveryScope{current},
    )
    require.NoError(t, err)
    require.Equal(t, before.Header.Revision+1, revisions[scopeKeyFor(current)])
}
```

扩展现有 `TestDiscoverFailureLeavesAllCachedScopesUnchanged`。在第一次成功 `client.Discover(context.Background())` 之后、删除 `oldKey` 之前插入：

```go
current := registry.DiscoveryScope{Company: "acme", Project: "account"}
other := registry.DiscoveryScope{Company: "other", Project: "ledger"}
generation := currentGeneration(t, client)
beforeRevisions, err := client.handler.cache.watchStartRevisions(
    generation,
    []registry.DiscoveryScope{current},
)
require.NoError(t, err)
```

在现有 `require.Error(t, err)` 之后插入：

```go
afterRevisions, revisionErr := client.handler.cache.watchStartRevisions(
    generation,
    []registry.DiscoveryScope{current},
)
require.NoError(t, revisionErr)
require.Equal(t, beforeRevisions, afterRevisions)
_, revisionErr = client.handler.cache.watchStartRevisions(
    generation,
    []registry.DiscoveryScope{other},
)
require.ErrorIs(t, revisionErr, registry.ErrDiscoveryRequired)
```

- [x] **Step 2: 运行聚焦测试，确认新契约尚未实现**

Run:

```bash
go test ./registry/etcd -run 'TestEndpointCache(PublishesAndReadsCheckpointsByScope|RejectsOldGenerationSnapshotAndCheckpoint)|TestDiscover(PublishesResponseRevisionPlusOne|FailureLeavesAllCachedScopesUnchanged)' -count=1
```

Expected: FAIL to compile because `scopeKey`, `discoveryCheckpoint`, `watchStartRevisions`, `ErrDiscoveryRequired`, and the new `replaceAndSnapshot` argument do not exist.

- [x] **Step 3: 定义标准错误和 checkpoint 状态**

在 `registry/registry.go` 的标准错误组加入：

```go
ErrDiscoveryRequired = errors.New("discover required before watch")
```

在 `registry/etcd/cache.go` 顶部加入 scope/checkpoint 类型，并把 membership key 统一成 `scopeKey`：

```go
type scopeKey struct {
    Company string
    Project string
}

func scopeKeyFor(scope registry.DiscoveryScope) scopeKey {
    return scopeKey{Company: scope.Company, Project: scope.Project}
}

type discoveryCheckpoint struct {
    watchStartRevision int64
}

func scopeMembership(scopes []registry.DiscoveryScope) map[scopeKey]struct{} {
    membership := make(map[scopeKey]struct{}, len(scopes))
    for _, scope := range scopes {
        membership[scopeKeyFor(scope)] = struct{}{}
    }
    return membership
}
```

把 `endpointCache`、构造函数和 reset 更新为始终初始化 checkpoint map：

```go
type endpointCache struct {
    mu              sync.RWMutex
    generation      uint64
    instances       map[serviceKey]map[string]registry.Endpoint
    loadBalancers   map[serviceKey]registry.LoadBalancer
    checkpoints     map[scopeKey]discoveryCheckpoint
    newLoadBalancer func() registry.LoadBalancer
}

func newEndpointCache(factory func() registry.LoadBalancer) *endpointCache {
    return &endpointCache{
        instances:       make(map[serviceKey]map[string]registry.Endpoint),
        loadBalancers:   make(map[serviceKey]registry.LoadBalancer),
        checkpoints:     make(map[scopeKey]discoveryCheckpoint),
        newLoadBalancer: factory,
    }
}

func (c *endpointCache) reset(generation uint64) {
    c.mu.Lock()
    defer c.mu.Unlock()
    c.generation = generation
    c.instances = make(map[serviceKey]map[string]registry.Endpoint)
    c.loadBalancers = make(map[serviceKey]registry.LoadBalancer)
    c.checkpoints = make(map[scopeKey]discoveryCheckpoint)
}
```

用下面的完整版本替换 `replaceAndSnapshot`，并同步把 `snapshotLocked` 参数改为 `map[scopeKey]struct{}`、把两处 `[2]string{service.Company, service.Project}` 改为 `scopeKey{Company: service.Company, Project: service.Project}`：

```go
func (c *endpointCache) replaceAndSnapshot(
    generation uint64,
    scopes []registry.DiscoveryScope,
    fresh map[serviceKey]map[string]registry.Endpoint,
    freshCheckpoints map[scopeKey]discoveryCheckpoint,
) (registry.CompanyRegistry, bool) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if generation != c.generation {
        return nil, false
    }

    queried := scopeMembership(scopes)
    for service := range c.instances {
        key := scopeKey{Company: service.Company, Project: service.Project}
        if _, ok := queried[key]; ok {
            delete(c.instances, service)
            if _, remains := fresh[service]; !remains {
                delete(c.loadBalancers, service)
            }
        }
    }
    for service, instances := range fresh {
        copied := make(map[string]registry.Endpoint, len(instances))
        for instanceKey, endpoint := range instances {
            copied[instanceKey] = cloneEndpoint(endpoint)
        }
        c.instances[service] = copied
        c.ensureLoadBalancerLocked(service)
    }
    for key := range queried {
        c.checkpoints[key] = freshCheckpoints[key]
    }
    return c.snapshotLocked(queried), true
}
```

在 `cache.go` 增加一次性、全有或全无的 checkpoint 读取方法：

```go
func (c *endpointCache) watchStartRevisions(
    generation uint64,
    scopes []registry.DiscoveryScope,
) (map[scopeKey]int64, error) {
    c.mu.RLock()
    defer c.mu.RUnlock()
    if generation != c.generation {
        return nil, registry.ErrNotRegistered
    }

    revisions := make(map[scopeKey]int64, len(scopes))
    for _, scope := range scopes {
        key := scopeKeyFor(scope)
        checkpoint, ok := c.checkpoints[key]
        if !ok {
            return nil, registry.ErrDiscoveryRequired
        }
        revisions[key] = checkpoint.watchStartRevision
    }
    return revisions, nil
}
```

- [x] **Step 4: 让 Discover 在同一提交中发布每个 Range 的 `R+1`**

用下面的完整函数替换 `registry/etcd/discovery.go` 中的 `discover`：

```go
func (h *handler) discover(ctx context.Context, additional []registry.DiscoveryScope) (registry.CompanyRegistry, error) {
    current, generation, err := h.registeredEndpoint()
    if err != nil {
        return nil, err
    }
    scopes, err := normalizeScopes(current, additional)
    if err != nil {
        return nil, err
    }

    fresh := make(map[serviceKey]map[string]registry.Endpoint)
    freshCheckpoints := make(map[scopeKey]discoveryCheckpoint, len(scopes))
    for _, scope := range scopes {
        prefix, err := buildProjectPrefix(current, scope)
        if err != nil {
            return nil, err
        }
        response, err := h.cli.Get(ctx, prefix, clientv3.WithPrefix())
        if err != nil {
            return nil, err
        }
        for _, kv := range response.Kvs {
            service, _, err := parseInstanceKey(string(kv.Key))
            if err != nil {
                return nil, err
            }
            var endpoint registry.Endpoint
            if err := sonic.Unmarshal(kv.Value, &endpoint); err != nil {
                return nil, err
            }
            if fresh[service] == nil {
                fresh[service] = make(map[string]registry.Endpoint)
            }
            fresh[service][string(kv.Key)] = endpoint
        }
        freshCheckpoints[scopeKeyFor(scope)] = discoveryCheckpoint{
            watchStartRevision: response.Header.Revision + 1,
        }
    }
    snapshot, currentGeneration := h.cache.replaceAndSnapshot(
        generation,
        scopes,
        fresh,
        freshCheckpoints,
    )
    if !currentGeneration {
        return nil, registry.ErrNotRegistered
    }
    return snapshot, nil
}
```

在 `registry/etcd/cache_test.go` 增加测试辅助函数，并把现有两处 `replaceAndSnapshot` 调用补上第四个参数：

```go
func testCheckpoints(scopes ...registry.DiscoveryScope) map[scopeKey]discoveryCheckpoint {
    checkpoints := make(map[scopeKey]discoveryCheckpoint, len(scopes))
    for index, scope := range scopes {
        checkpoints[scopeKeyFor(scope)] = discoveryCheckpoint{
            watchStartRevision: int64(index + 1),
        }
    }
    return checkpoints
}
```

`TestEndpointCacheReplacesOnlyQueriedScopeAndRemovesStaleServices` 的调用必须变为：

```go
snapshot, currentGeneration := cache.replaceAndSnapshot(
    generation,
    []registry.DiscoveryScope{current},
    map[serviceKey]map[string]registry.Endpoint{
        fresh: {"fresh-key": testEndpoint("fresh")},
    },
    testCheckpoints(current),
)
```

`TestEndpointCachePreservesLoadBalancerAcrossScopeReplacement` 的调用必须变为：

```go
_, currentGeneration := cache.replaceAndSnapshot(
    generation,
    []registry.DiscoveryScope{scope},
    map[serviceKey]map[string]registry.Endpoint{
        service: {"new-key": testEndpoint("user")},
    },
    testCheckpoints(scope),
)
```

- [x] **Step 5: 格式化并验证 checkpoint 行为**

Run:

```bash
gofmt -w registry/registry.go registry/etcd/cache.go registry/etcd/cache_test.go registry/etcd/discovery.go registry/etcd/discovery_test.go
go test ./registry/etcd -run 'TestEndpointCache|TestDiscover' -count=1
go test ./registry/... -count=1
```

Expected: all commands exit 0; checkpoint tests pass, and existing Discover/cache tests remain green.

- [x] **Step 6: 提交原子 checkpoint 状态**

```bash
git add registry/registry.go registry/etcd/cache.go registry/etcd/cache_test.go registry/etcd/discovery.go registry/etcd/discovery_test.go
git commit -m "feat(registry): persist discovery checkpoints"
```

### Task 2: 在启动任何 watcher 前校验 Discover 前置条件

**Files:**
- Modify: `registry/etcd/discovery.go:104-124`
- Modify: `registry/etcd/discovery_test.go:180-240,297-328`

**Interfaces:**
- Consumes: Task 1 的 `endpointCache.watchStartRevisions`、`registry.ErrDiscoveryRequired` 和现有 `buildProjectPrefix`/`watchPrefix`。
- Produces: `handler.watch` 的全有或全无前置校验；本任务暂不改变 `watchPrefix(context.Context, uint64, string)` 签名。
- Guarantees: 返回任何前置错误时没有 watcher goroutine 启动；scope 子集允许启动；新 generation 必须重新 Discover。

- [x] **Step 1: 编写 Watch 前置条件、scope 子集和 generation 错误测试**

在 `registry/etcd/discovery_test.go` 增加：

```go
func requireNoWatchUpdate(
    t *testing.T,
    client *Registry,
    endpoint registry.Endpoint,
    instanceID string,
) {
    t.Helper()
    endpoint.InstanceID = instanceID
    key, err := buildInstanceKey(endpoint)
    require.NoError(t, err)
    value, err := sonic.Marshal(endpoint)
    require.NoError(t, err)
    service, _, err := parseInstanceKey(key)
    require.NoError(t, err)
    generation := currentGeneration(t, client)

    timer := time.NewTimer(750 * time.Millisecond)
    defer timer.Stop()
    ticker := time.NewTicker(25 * time.Millisecond)
    defer ticker.Stop()
    for {
        select {
        case <-timer.C:
            cached, _ := client.handler.cache.endpointsFor(generation, service)
            require.Empty(t, cached)
            return
        case <-ticker.C:
            _, err := client.handler.cli.Put(context.Background(), key, string(value))
            require.NoError(t, err)
            cached, _ := client.handler.cache.endpointsFor(generation, service)
            require.Empty(t, cached)
        }
    }
}

func TestWatchRequiresDiscoverBeforeStartingAnyWatcher(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)

    err = client.Watch(context.Background())
    require.ErrorIs(t, err, registry.ErrDiscoveryRequired)
    require.Nil(t, client.handler.cancelFuncWatch)
    requireNoWatchUpdate(t, client, testEndpoint("unwatched"), "unwatched-id")
}

func TestWatchRejectsUndiscoveredAdditionalScopeWithoutStartingCurrentWatcher(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    _, err = client.Discover(context.Background())
    require.NoError(t, err)

    err = client.Watch(context.Background(), registry.DiscoveryScope{
        Company: "payments",
        Project: "ledger",
    })
    require.ErrorIs(t, err, registry.ErrDiscoveryRequired)
    require.Nil(t, client.handler.cancelFuncWatch)
    requireNoWatchUpdate(t, client, testEndpoint("unwatched"), "unwatched-id")
}

func TestWatchAllowsSubsetOfDiscoveredScopes(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    other := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
    _, err = client.Discover(context.Background(), other)
    require.NoError(t, err)

    require.NoError(t, client.Watch(context.Background()))
}

func TestWatchRejectsMismatchedCacheGeneration(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    _, err = client.Discover(context.Background())
    require.NoError(t, err)

    client.handler.cache.reset(currentGeneration(t, client) + 1)
    err = client.Watch(context.Background())
    require.ErrorIs(t, err, registry.ErrNotRegistered)
}

func TestWatchRequiresRediscoverAfterReregister(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    _, err = client.Discover(context.Background())
    require.NoError(t, err)
    require.NoError(t, client.Deregister(context.Background()))

    _, err = client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    err = client.Watch(context.Background())
    require.ErrorIs(t, err, registry.ErrDiscoveryRequired)
}
```

- [x] **Step 2: 运行新测试，确认当前 Watch 会错误地直接启动**

Run:

```bash
go test ./registry/etcd -run 'TestWatch(RequiresDiscoverBeforeStartingAnyWatcher|RejectsUndiscoveredAdditionalScopeWithoutStartingCurrentWatcher|AllowsSubsetOfDiscoveredScopes|RejectsMismatchedCacheGeneration|RequiresRediscoverAfterReregister)' -count=1
```

Expected: the tests expecting `ErrDiscoveryRequired` or `ErrNotRegistered` fail because current Watch does not inspect cache checkpoints.

- [x] **Step 3: 在 Watch 中先校验全部 checkpoint，再构造所有 prefix**

用下面的函数替换 `registry/etcd/discovery.go` 中的 `watch`。本任务先建立前置条件；下一任务再把已读取的 revision 传入 etcd Watch：

```go
func (h *handler) watch(ctx context.Context, additional []registry.DiscoveryScope) error {
    current, generation, err := h.registeredEndpoint()
    if err != nil {
        return err
    }
    scopes, err := normalizeScopes(current, additional)
    if err != nil {
        return err
    }
    if _, err := h.cache.watchStartRevisions(generation, scopes); err != nil {
        return err
    }

    prefixes := make([]string, 0, len(scopes))
    for _, scope := range scopes {
        prefix, err := buildProjectPrefix(current, scope)
        if err != nil {
            return err
        }
        prefixes = append(prefixes, prefix)
    }

    watchContext, cancel := context.WithCancel(context.Background())
    h.cancelFuncWatch = cancel
    for _, prefix := range prefixes {
        go h.watchPrefix(watchContext, generation, prefix)
    }
    return nil
}
```

所有 scope 的 checkpoint 和 prefix 都必须在创建 goroutine 前验证/构造完成；不要在循环中先启动一部分 watcher 再处理后续 scope 错误。

- [x] **Step 4: 迁移现有允许直接 Watch 的生命周期测试**

在 `TestOldWatchCannotPopulateCacheAfterReregisterWithDifferentColor` 第一次 `Watch` 前加入同 generation 的 Discover：

```go
_, err = client.Discover(context.Background())
require.NoError(t, err)
require.NoError(t, client.Watch(context.Background()))
```

本任务还没有接入 `WithRev`，因此把该测试原来的单次 `putTestInstance` readiness 操作替换为以下显式重试；它只负责确认 watcher 已经接收过一个事件，revision 间隙由 Task 3 的单次写入测试负责：

```go
ready := testEndpoint("ready")
ready.InstanceID = "ready-id"
readyKey, err := buildInstanceKey(ready)
require.NoError(t, err)
readyValue, err := sonic.Marshal(ready)
require.NoError(t, err)
require.Eventually(t, func() bool {
    if _, putErr := client.handler.cli.Put(
        context.Background(),
        readyKey,
        string(readyValue),
    ); putErr != nil {
        return false
    }
    cached, _ := client.handler.cache.endpointsFor(
        currentGeneration(t, client),
        serviceKey{Company: "acme", Project: "account", Service: "ready"},
    )
    return len(cached) == 1
}, 5*time.Second, 25*time.Millisecond)
```

保留测试后半部分，继续证明旧 watcher 的 generation 不能污染重新注册后的缓存。

- [x] **Step 5: 格式化并验证 Watch 契约**

Run:

```bash
gofmt -w registry/etcd/discovery.go registry/etcd/discovery_test.go
go test ./registry/etcd -run 'TestWatch|TestOldWatchCannotPopulateCacheAfterReregisterWithDifferentColor' -count=1
go test ./registry/... -count=1
```

Expected: all commands exit 0; direct Watch and missing additional scope return `ErrDiscoveryRequired`, generation mismatch returns `ErrNotRegistered`, and no partial watcher starts.

- [x] **Step 6: 提交 Watch 前置条件**

```bash
git add registry/etcd/discovery.go registry/etcd/discovery_test.go
git commit -m "feat(registry): require discovery before watch"
```

### Task 3: 用每个 scope 的 `R+1` 建立 Watch

**Files:**
- Modify: `registry/etcd/discovery.go:104-138`
- Modify: `registry/etcd/discovery_test.go:34-49,180-240`

**Interfaces:**
- Consumes: Task 1 的 per-scope revision map 和 Task 2 的全有或全无 Watch 前置校验。
- Produces: `watchTarget{prefix string, watchStartRevision int64}`。
- Produces: `handler.watchPrefix(context.Context, uint64, string, int64)`，第四个参数是不可变的初始 `watchStartRevision`。
- Guarantees: 每个项目 prefix 使用自己的 `clientv3.WithRev`；compacted response 使该 watcher 返回，且不创建无 revision watcher。

- [x] **Step 1: 编写 Discover–Watch 调用间隙的 PUT/DELETE 回归测试**

在 `registry/etcd/discovery_test.go` 增加：

```go
func TestWatchReplaysPutBetweenDiscoverAndWatch(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    emptyScope := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
    _, err = client.Discover(context.Background(), emptyScope)
    require.NoError(t, err)

    invoice := testEndpoint("invoice")
    invoice.Company = emptyScope.Company
    invoice.Project = emptyScope.Project
    putTestInstance(t, client.handler.cli, invoice, "gap-invoice")
    require.NoError(t, client.Watch(context.Background(), emptyScope))

    require.Eventually(t, func() bool {
        cached, _ := client.handler.cache.endpointsFor(
            currentGeneration(t, client),
            serviceKey{Company: "payments", Project: "ledger", Service: "invoice"},
        )
        return len(cached) == 1 && cached[0].InstanceID == "gap-invoice"
    }, 5*time.Second, 25*time.Millisecond)
}

func TestWatchReplaysDeleteBetweenDiscoverAndWatch(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    key := putTestInstance(t, client.handler.cli, testEndpoint("user"), "stale-user")
    _, err = client.Discover(context.Background())
    require.NoError(t, err)

    _, err = client.handler.cli.Delete(context.Background(), key)
    require.NoError(t, err)
    require.NoError(t, client.Watch(context.Background()))

    require.Eventually(t, func() bool {
        cached, _ := client.handler.cache.endpointsFor(
            currentGeneration(t, client),
            serviceKey{Company: "acme", Project: "account", Service: "user"},
        )
        return len(cached) == 0
    }, 5*time.Second, 25*time.Millisecond)
}

func TestWatchReplaysDeleteAndPutBetweenDiscoverAndWatch(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    oldKey := putTestInstance(t, client.handler.cli, testEndpoint("user"), "old-user")
    _, err = client.Discover(context.Background())
    require.NoError(t, err)

    _, err = client.handler.cli.Delete(context.Background(), oldKey)
    require.NoError(t, err)
    replacement := testEndpoint("user")
    replacement.Port = 8081
    putTestInstance(t, client.handler.cli, replacement, "new-user")
    require.NoError(t, client.Watch(context.Background()))

    require.Eventually(t, func() bool {
        cached, _ := client.handler.cache.endpointsFor(
            currentGeneration(t, client),
            serviceKey{Company: "acme", Project: "account", Service: "user"},
        )
        return len(cached) == 1 && cached[0].InstanceID == "new-user" && cached[0].Port == 8081
    }, 5*time.Second, 25*time.Millisecond)
}
```

这些测试必须把事件只写一次并放在 Discover 返回后、Watch 调用前；不要用循环重复写入来掩盖 revision 缺口。

- [x] **Step 2: 编写不同 scope revision 和 scope 子集的端到端测试**

增加以下测试。第一次 Discover 同时建立 current/other checkpoint；在只刷新 current 前写入 other 事件，使 other checkpoint 明确小于 current checkpoint；Watch 必须为二者使用不同 revision：

```go
func TestWatchUsesIndependentRevisionForEachScope(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    registered, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    current := registry.DiscoveryScope{Company: registered.Company, Project: registered.Project}
    other := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
    _, err = client.Discover(context.Background(), other)
    require.NoError(t, err)

    invoice := testEndpoint("invoice")
    invoice.Company = other.Company
    invoice.Project = other.Project
    putTestInstance(t, client.handler.cli, invoice, "gap-invoice")

    _, err = client.Discover(context.Background())
    require.NoError(t, err)
    putTestInstance(t, client.handler.cli, testEndpoint("user"), "gap-user")

    revisions, err := client.handler.cache.watchStartRevisions(
        currentGeneration(t, client),
        []registry.DiscoveryScope{current, other},
    )
    require.NoError(t, err)
    require.Less(t, revisions[scopeKeyFor(other)], revisions[scopeKeyFor(current)])

    require.NoError(t, client.Watch(context.Background(), other))
    require.Eventually(t, func() bool {
        generation := currentGeneration(t, client)
        users, _ := client.handler.cache.endpointsFor(
            generation,
            serviceKey{Company: "acme", Project: "account", Service: "user"},
        )
        invoices, _ := client.handler.cache.endpointsFor(
            generation,
            serviceKey{Company: "payments", Project: "ledger", Service: "invoice"},
        )
        return len(users) == 1 && users[0].InstanceID == "gap-user" &&
            len(invoices) == 1 && invoices[0].InstanceID == "gap-invoice"
    }, 5*time.Second, 25*time.Millisecond)
}

func TestWatchSubsetDoesNotConsumeUnrequestedScope(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    other := registry.DiscoveryScope{Company: "payments", Project: "ledger"}
    _, err = client.Discover(context.Background(), other)
    require.NoError(t, err)

    putTestInstance(t, client.handler.cli, testEndpoint("user"), "gap-user")
    invoice := testEndpoint("invoice")
    invoice.Company = other.Company
    invoice.Project = other.Project
    putTestInstance(t, client.handler.cli, invoice, "gap-invoice")

    require.NoError(t, client.Watch(context.Background()))
    require.Eventually(t, func() bool {
        users, _ := client.handler.cache.endpointsFor(
            currentGeneration(t, client),
            serviceKey{Company: "acme", Project: "account", Service: "user"},
        )
        return len(users) == 1 && users[0].InstanceID == "gap-user"
    }, 5*time.Second, 25*time.Millisecond)
    require.Never(t, func() bool {
        invoices, _ := client.handler.cache.endpointsFor(
            currentGeneration(t, client),
            serviceKey{Company: "payments", Project: "ledger", Service: "invoice"},
        )
        return len(invoices) != 0
    }, 500*time.Millisecond, 25*time.Millisecond)
}
```

- [x] **Step 3: 先运行 gap 测试，确认缺少 `WithRev` 时发生行为失败**

Run:

```bash
go test ./registry/etcd -run 'TestWatch(Replays|UsesIndependentRevisionForEachScope|SubsetDoesNotConsumeUnrequestedScope)' -count=1
```

Expected: FAIL at runtime; the one-shot gap PUT/DELETE tests do not converge because the current `watchPrefix` starts after those events. 此时尚未加入下面签名不兼容的 compaction 测试，因此该命令必须真正执行测试，而不是停在编译阶段。

- [x] **Step 4: 编写 compacted checkpoint 会终止 watcher 的测试**

增加以下测试，直接等待 `watchPrefix` 返回，证明实现不会去掉 revision 后从当前时点继续：

```go
func TestWatchPrefixStopsWhenStartRevisionIsCompacted(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    registered, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    _, err = client.Discover(context.Background())
    require.NoError(t, err)

    current := registry.DiscoveryScope{Company: registered.Company, Project: registered.Project}
    revisions, err := client.handler.cache.watchStartRevisions(
        currentGeneration(t, client),
        []registry.DiscoveryScope{current},
    )
    require.NoError(t, err)
    startRevision := revisions[scopeKeyFor(current)]

    compacted := testEndpoint("compacted")
    compacted.InstanceID = "compacted-id"
    key, err := buildInstanceKey(compacted)
    require.NoError(t, err)
    value, err := sonic.Marshal(compacted)
    require.NoError(t, err)
    firstPut, err := client.handler.cli.Put(context.Background(), key, string(value))
    require.NoError(t, err)
    require.Equal(t, startRevision, firstPut.Header.Revision)
    secondPut, err := client.handler.cli.Put(context.Background(), key, string(value))
    require.NoError(t, err)
    require.Greater(t, secondPut.Header.Revision, startRevision)
    _, err = client.handler.cli.Compact(
        context.Background(),
        secondPut.Header.Revision,
        clientv3.WithCompactPhysical(),
    )
    require.NoError(t, err)

    prefix, err := buildProjectPrefix(registered, current)
    require.NoError(t, err)
    generation := currentGeneration(t, client)
    watchContext, cancel := context.WithCancel(context.Background())
    defer cancel()
    done := make(chan struct{})
    go func() {
        client.handler.watchPrefix(
            watchContext,
            generation,
            prefix,
            startRevision,
        )
        close(done)
    }()

    select {
    case <-done:
    case <-time.After(5 * time.Second):
        t.Fatal("watcher did not stop after compacted response")
    }
}
```

- [x] **Step 5: 运行 compaction 测试，确认新签名尚未实现**

Run:

```bash
go test ./registry/etcd -run TestWatchPrefixStopsWhenStartRevisionIsCompacted -count=1
```

Expected: FAIL to compile because `watchPrefix` does not yet accept `startRevision`. The test compacts at a revision strictly greater than `startRevision`, matching etcd v3.6.7's `startRevision < compactRevision` condition.

- [x] **Step 6: 构造不可变 watch target，并给每个 prefix 添加自己的 `WithRev`**

在 `registry/etcd/discovery.go` 增加：

```go
type watchTarget struct {
    prefix             string
    watchStartRevision int64
}
```

用下面的完整实现替换 `watch` 和 `watchPrefix`：

```go
func (h *handler) watch(ctx context.Context, additional []registry.DiscoveryScope) error {
    current, generation, err := h.registeredEndpoint()
    if err != nil {
        return err
    }
    scopes, err := normalizeScopes(current, additional)
    if err != nil {
        return err
    }
    revisions, err := h.cache.watchStartRevisions(generation, scopes)
    if err != nil {
        return err
    }

    targets := make([]watchTarget, 0, len(scopes))
    for _, scope := range scopes {
        prefix, err := buildProjectPrefix(current, scope)
        if err != nil {
            return err
        }
        targets = append(targets, watchTarget{
            prefix:             prefix,
            watchStartRevision: revisions[scopeKeyFor(scope)],
        })
    }

    watchContext, cancel := context.WithCancel(context.Background())
    h.cancelFuncWatch = cancel
    for _, target := range targets {
        go h.watchPrefix(
            watchContext,
            generation,
            target.prefix,
            target.watchStartRevision,
        )
    }
    return nil
}

func (h *handler) watchPrefix(
    ctx context.Context,
    generation uint64,
    prefix string,
    watchStartRevision int64,
) {
    responses := h.cli.Watch(
        ctx,
        prefix,
        clientv3.WithPrefix(),
        clientv3.WithRev(watchStartRevision),
    )
    for response := range responses {
        if response.Err() != nil {
            return
        }
        for _, event := range response.Events {
            if err := h.applyWatchEvent(generation, event); err != nil {
                return
            }
        }
    }
}
```

不要更新 cache checkpoint：它只表示初次 Watch 的固定起点；活跃 watcher 的续传 revision 由 clientv3 内部维护。

- [x] **Step 7: 格式化并验证 revision 衔接**

Run:

```bash
gofmt -w registry/etcd/discovery.go registry/etcd/discovery_test.go
go test ./registry/etcd -run 'TestWatch(Replays|UsesIndependentRevisionForEachScope|SubsetDoesNotConsumeUnrequestedScope)|TestWatchPrefixStopsWhenStartRevisionIsCompacted' -count=1
go test ./registry/... -count=1
```

Expected: all commands exit 0; an initially empty additional scope receives its one-shot gap PUT, gap DELETE/replace events are replayed, each scope uses its own revision, an omitted scope stays snapshot-only, and compacted history stops the watcher.

- [x] **Step 8: 提交 revision handoff**

```bash
git add registry/etcd/discovery.go registry/etcd/discovery_test.go
git commit -m "fix(registry): hand off discovery revisions to watch"
```

### Task 4: 更新公开契约、README 和风险清单

**Files:**
- Modify: `registry/registry.go:26-30`
- Modify: `registry/README.md:20-29,58-71,120-176`
- Modify: `registry/etcd/README.md:87-120,144-217`
- Modify: `docs/superpowers/registry-etcd-deferred-risks.md:1-24`
- Modify: `docs/superpowers/specs/2026-07-17-registry-etcd-discover-watch-revision-design.md:3-7`

**Interfaces:**
- Consumes: Tasks 1–3 的最终公开错误、标准调用顺序、scope 对齐规则、readiness 和 compaction 行为。
- Produces: 与代码一致的 `registry.Client` 注释、两份 README 示例、风险 2 完成记录和设计文档实现状态。

- [x] **Step 1: 更新 `registry.Client` 注释和标准错误表**

把 `registry/registry.go` 中的 Discover/Watch 注释改为：

```go
// Discover 一次性拉取当前项目和追加项目作用域内的实例列表，
// 并保存每个作用域用于后续 Watch 的 revision checkpoint。
Discover(ctx context.Context, additionalScopes ...DiscoveryScope) (CompanyRegistry, error)

// Watch 从对应 Discover checkpoint 开始订阅实例变更；
// 每个请求作用域都必须在当前注册代次成功 Discover。
Watch(ctx context.Context, additionalScopes ...DiscoveryScope) error
```

在 `registry/README.md` 的调用顺序、scope 规则和标准错误表中加入以下内容：

```markdown
2. `Discover` 拉取当前项目及追加项目的完整快照，填充进程内缓存，并保存每个 scope 的 Watch 起始 revision。
3. `Watch` 从对应 Discover 快照的下一条 revision 开始订阅相同作用域的实例变更。

- `Watch` 请求的每个 scope 都必须在当前注册代次成功 `Discover`，否则返回 `ErrDiscoveryRequired`，且不会启动任何 watcher。
- `Discover {current, A, B}` 后可以只 `Watch {current, A}`；B 保持一次性快照，不接收增量。
- `Watch` 返回只表示后台 watcher 已启动，不保证缓存已经追平历史事件。

| `ErrDiscoveryRequired` | 当前注册代次尚未 Discover 全部 Watch scope |
```

- [x] **Step 2: 修正公开示例，让 Discover 和 Watch 使用同一组 scopes**

把 `registry/README.md` 示例中的追加 scope 调用改为：

```go
scopes := []registry.DiscoveryScope{
    {
        Company: "shared-company",
        Project: "shared-project",
    },
}
_, err = client.Discover(ctx, scopes...)
if err != nil {
    log.Fatal(err)
}
if err := client.Watch(ctx, scopes...); err != nil {
    log.Fatal(err)
}
```

把 `registry/etcd/README.md` 的追加 scope 示例改为：

```go
scopes := []registry.DiscoveryScope{
    {Company: "payments", Project: "ledger"},
    {Company: "shared", Project: "identity"},
}
result, err := client.Discover(ctx, scopes...)
if err != nil {
    log.Fatal(err)
}
if err := client.Watch(ctx, scopes...); err != nil {
    log.Fatal(err)
}
```

把同一文件的完整示例改为单个 payments scope，但仍复用同一个 slice：

```go
scopes := []registry.DiscoveryScope{
    {Company: "payments", Project: "ledger"},
}
_, err = client.Discover(ctx, scopes...)
if err != nil {
    log.Fatal(err)
}
if err := client.Watch(ctx, scopes...); err != nil {
    log.Fatal(err)
}
```

- [x] **Step 3: 在 etcd README 记录 checkpoint 和 compaction 边界**

用下面内容替换 `registry/etcd/README.md` 的“实时监听”核心说明，并在“进程内缓存”补充 checkpoint 条目：

````markdown
## 实时监听

标准顺序是先 Discover，再 Watch：

```go
scopes := []registry.DiscoveryScope{
    {Company: "payments", Project: "ledger"},
}
_, err := client.Discover(ctx, scopes...)
if err != nil {
    log.Fatal(err)
}
if err := client.Watch(ctx, scopes...); err != nil {
    log.Fatal(err)
}
```

每个 scope 的 Discover 会把 Range 响应 `Header.Revision + 1` 与初始缓存快照一起保存。Watch 使用项目级同色 prefix、`WithPrefix()` 和该 scope 自己的 `WithRev(watchStartRevision)`，因此 Discover 返回后、watcher 在服务端建立前发生的 PUT/DELETE 仍会被补收。

- Watch 不读取或重建初始快照。
- Watch 的每个 scope 都必须已在当前注册代次成功 Discover；否则返回 `registry.ErrDiscoveryRequired`，且不启动任何 watcher。
- PUT 解码单个 Endpoint，并按完整实例 key 新增或替换缓存项。
- DELETE 只使用事件中的实例 key 删除缓存，不依赖 DELETE value。
- Watch 返回时后台 watcher 可能仍在补放历史事件，不提供“缓存已经追平”的 readiness 保证。
- 如果起始 revision 已被 compact，当前 watcher 会停止；不会静默去掉 `WithRev` 后从当前时点继续。自动重新 Discover、缓存处置、重试和错误暴露属于后续 Watch 生命周期设计。

进程内 checkpoint 按 Company/Project scope 保存，只用于初次建立 Watch，不随 Watch 事件推进，也不持久化。每次 Register 的新 generation、Deregister 和 Close 都会清空 checkpoint。
````

- [x] **Step 4: 把风险 2 更新为已完成的 revision 衔接问题**

把 `docs/superpowers/registry-etcd-deferred-risks.md` 的顶部状态和风险 2 改为：

```markdown
# Registry/etcd 暂缓风险清单

- 记录日期：2026-07-13
- 最近更新：2026-08-03
- 状态：风险 2 已完成；风险 3–7 暂缓
- 当前优先级：风险 3——Watch 生命周期和错误传播

本文记录风险 2–7 的状态和代码证据。风险 1 已按独立 spec 完成；风险 2 的实现依据见 [Discover–Watch revision 衔接设计](specs/2026-07-17-registry-etcd-discover-watch-revision-design.md)。

## 风险 2：Discover–Watch revision 衔接缺失（已完成）

标准流程保持 `Register → Discover → Watch → GetService`。Discover 为每个 Company/Project scope 保存 Range 响应的 `Header.Revision + 1`，Watch 使用该 scope 的精确 revision 建立项目级监听，因此两次调用之间发生的 PUT/DELETE 不会永久丢失。

Watch 不负责初始化缓存；未完成对应 scope Discover 时返回 `ErrDiscoveryRequired`。compaction 后的自动重新 Discover、缓存处置、重试和错误暴露仍归风险 3，本次只保证不会静默降级为无 revision Watch。
```

同时在风险 3 的证据列表增加：

```markdown
- 风险 2 在起始 revision 已被 compact 时只停止 watcher；自动重新 Discover、缓存新鲜度策略、重建 watcher 和错误暴露仍由本风险处理。
```

代码、测试和 README 全部完成后，把设计文档顶部状态从 `待审阅` 改为 `已实现`。

- [x] **Step 5: 检查文档不存在旧调用方式或过时风险描述**

Run:

```bash
rg -n -C 2 'Discover|Watch|ErrDiscoveryRequired|compac|revision' registry/README.md registry/etcd/README.md docs/superpowers/registry-etcd-deferred-risks.md
! rg -n 'client\.Watch\(ctx\)' registry/README.md registry/etcd/README.md
```

Expected: both commands exit 0. The first command shows the new contract and limitations; the negated search proves all three Watch examples migrated away from bare `Watch(ctx)` and therefore cannot silently omit an additional scope. A future no-additional-scope example may use `Discover(ctx)` followed by `Watch(ctx)`, but must then be reviewed explicitly instead of being hidden among this migration's examples.

- [x] **Step 6: 格式化 Go 注释、检查文档 diff 并提交**

Run:

```bash
gofmt -w registry/registry.go
git diff --check
go test ./registry/... -count=1
```

Expected: all commands exit 0.

```bash
git add registry/registry.go registry/README.md registry/etcd/README.md
git add -f docs/superpowers/registry-etcd-deferred-risks.md docs/superpowers/specs/2026-07-17-registry-etcd-discover-watch-revision-design.md
git commit -m "docs(registry): document revision-aware watch"
```

### Task 5: 完整验证风险 2 实现

**Files:**
- Verify: `registry/registry.go`
- Verify: `registry/etcd/cache.go`
- Verify: `registry/etcd/discovery.go`
- Verify: `registry/etcd/cache_test.go`
- Verify: `registry/etcd/discovery_test.go`
- Verify: `registry/README.md`
- Verify: `registry/etcd/README.md`
- Verify: `docs/superpowers/registry-etcd-deferred-risks.md`

**Interfaces:**
- Consumes: Tasks 1–4 的全部代码、测试、文档和四个提交。
- Produces: 普通测试、race、vet、全仓测试、diff 和工作区状态的最终验证证据；不新增生产接口。

- [x] **Step 1: 运行 Registry 普通测试**

Run:

```bash
go test ./registry/... -count=1
```

Expected: `registry/etcd` passes; no test reports a failure.

- [x] **Step 2: 运行 Registry race 测试**

Run:

```bash
go test -race ./registry/... -count=1
```

Expected: exit 0 with no `DATA RACE` report.

- [x] **Step 3: 运行 Registry vet**

Run:

```bash
go vet ./registry/...
```

Expected: exit 0 with no diagnostics.

- [x] **Step 4: 运行全仓测试，排除公开错误和注释调整造成的回归**

Run:

```bash
go test ./... -count=1
```

Expected: every package passes.

- [x] **Step 5: 核对验收矩阵和仓库状态**

Run:

```bash
git diff --check
git status --short
git log -4 --oneline
```

Expected:

- `git diff --check` has no output.
- `git status --short` has no output.
- the log contains the checkpoint, Watch precondition, revision handoff, and documentation commits from Tasks 1–4.

逐项确认以下证据都已由测试或文档覆盖：

1. 每 scope 保存 `Header.Revision + 1`，快照与 checkpoint 同锁提交。
2. Discover 失败、旧 generation 和 reset 不发布或复用 checkpoint。
3. 任一 Watch scope 未 Discover 时返回 `ErrDiscoveryRequired`，且不启动部分 watcher。
4. generation 不一致时返回 `ErrNotRegistered`。
5. 间隙 PUT、DELETE、DELETE+PUT 能由 `WithRev` 补收。
6. 多 scope 使用不同 revision，Watch 子集不会消费未请求 scope。
7. compacted revision 使 watcher 停止，不降级为无 revision Watch。
8. README 和风险清单明确标准流程、行为迁移、readiness 与 compaction 限制。
