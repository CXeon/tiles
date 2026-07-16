# Registry/etcd 实例级注册实现计划

> **供执行计划的智能体使用：** 必须使用 `superpowers:subagent-driven-development`（推荐）或 `superpowers:executing-plans`，逐项执行本计划。每个步骤使用复选框（`- [ ]`）跟踪状态。

**目标：** 将服务级 etcd 列表替换为“每个由 Registry 生成随机 UUID v4 的实例对应一个独立租约 KV”，并围绕该模型更新注册、发现、监听、缓存和实例选择 API。

**架构：** etcd 是注册数据源；key 采用 `{env}/{cluster}/{company}/{project}/{protocol}/{color}/{service}/instances/{instanceID}`，value 是单个 `Endpoint` JSON。将 key 解析、进程内规范缓存、注册生命周期以及发现/监听拆分到职责单一的文件中；`CompanyRegistry` 仅作为从规范实例 map 派生出的快照视图对外暴露。

**技术栈：** Go 1.25.5、etcd client/server v3.6.7、`github.com/google/uuid` v1.6.0、`github.com/bytedance/sonic`、`github.com/stretchr/testify`。

---

## 文件变更总览

- 修改 `go.mod`、`go.sum`：将 `github.com/google/uuid` 调整为直接依赖，并添加嵌入式 etcd 以支持可重复的集成测试。
- 修改 `registry/registry.go`：定义最终 `Client` 契约和 Registry 错误。
- 修改 `registry/types.go`：添加 `DiscoveryScope` 和 `ServiceTarget`；完成切换后删除旧 option 类型。
- 修改 `registry/etcd/registry.go`：实现公开 API 适配、归一化以及最终接口断言。
- 修改 `registry/etcd/handler.go`：仅保留共享的 handler 状态和负载均衡器构造逻辑。
- 删除 `registry/etcd/helper.go`：用下列职责单一的文件替代面向 endpoint 列表的 key/value helper。
- 新建 `registry/etcd/key.go`：构造规范 key/prefix，并解析实例 key。
- 新建 `registry/etcd/cache.go`：实现规范 `map[serviceKey]map[instanceKey]Endpoint` 缓存及快照构造。
- 新建 `registry/etcd/registration.go`：实现注册、续租、注销、所有权检查和关闭流程。
- 新建 `registry/etcd/discovery.go`：实现 scope 归一化、Discover、Watch 事件处理和 GetService。
- 新建 `registry/etcd/testutil_test.go`：提供嵌入式 etcd 和共享 Endpoint 测试夹具。
- 新建 `registry/etcd/key_test.go`、`cache_test.go`、`registration_test.go`、`discovery_test.go`：提供聚焦的单元测试和集成测试。
- 修改 `registry/README.md`、`registry/etcd/README.md`：记录 breaking API 和实例级数据模型。

当前仓库基线执行 `go test ./...` 全部通过；Registry 目前没有测试，`registry/` 之外也没有调用 Registry API 的 Go 代码。

## 审阅导航

| 任务 | 交付结果 | 审阅时重点关注 |
|---|---|---|
| 1. 测试基座 | 嵌入式 etcd 和共享测试夹具 | 是否接受新增 `go.etcd.io/etcd/server/v3` 测试依赖 |
| 2. 契约与 key | 新公开类型、错误和规范 key helper | key 层级、路径转义、旧 option 的阶段性保留 |
| 3. 规范缓存 | `map[serviceKey]map[instanceKey]Endpoint` | 快照是否深拷贝、scope 替换是否清理陈旧数据、负载均衡器是否延续 |
| 4. 注册生命周期 | UUID v4、独立 lease、原子注册和安全注销 | InstanceID 所有权、失败清理、lease 所有权事务、关闭语义 |
| 5. Discover | 当前项目和追加 scope 的项目级前缀查询 | 当前 scope 必含、去重、Color 隔离、失败时缓存不变 |
| 6. Watch | 单 Endpoint PUT 和按 key DELETE | 项目级 `WithPrefix`、DELETE 不依赖 value、风险 2/3 不越界 |
| 7. API 切换 | ServiceTarget、GetService 和旧实现清理 | breaking change 是否完整、缓存 slice 是否与负载均衡输入隔离 |
| 8. 文档与验证 | README、race/vet/全仓测试 | 旧 API 是否完全消失、验证矩阵是否充分 |

### 任务 1：建立嵌入式 etcd 测试基座

**文件：**
- 修改：`go.mod`
- 修改：`go.sum`
- 新建：`registry/etcd/testutil_test.go`

- [ ] **步骤 1：在添加 server 依赖前编写测试基座和冒烟测试**

新建 `registry/etcd/testutil_test.go`：

```go
package etcd

import (
    "context"
    "net"
    "net/url"
    "testing"
    "time"

    "github.com/CXeon/tiles/registry"
    "github.com/stretchr/testify/require"
    clientv3 "go.etcd.io/etcd/client/v3"
    "go.etcd.io/etcd/server/v3/embed"
)

func freeURL(t *testing.T) url.URL {
    t.Helper()
    listener, err := net.Listen("tcp", "127.0.0.1:0")
    require.NoError(t, err)
    address := listener.Addr().String()
    require.NoError(t, listener.Close())
    return url.URL{Scheme: "http", Host: address}
}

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

func newTestClient(t *testing.T, endpoints []string) *clientv3.Client {
    t.Helper()
    client, err := clientv3.New(clientv3.Config{
        Endpoints:   endpoints,
        DialTimeout: 5 * time.Second,
    })
    require.NoError(t, err)
    t.Cleanup(func() { require.NoError(t, client.Close()) })
    return client
}

func newTestRegistry(t *testing.T, endpoints []string) *Registry {
    t.Helper()
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
    return client
}

func testEndpoint(service string) registry.Endpoint {
    return registry.Endpoint{
        Env:      "prod",
        Cluster:  "china",
        Company:  "acme",
        Project:  "account",
        Service:  service,
        Protocol: registry.ProtocolTypeHttp,
        Color:    "clear",
        Ip:       "127.0.0.1",
        Port:     8080,
        Extra:    map[string]string{"zone": "a"},
        Weight:   100,
    }
}

func TestEmbeddedEtcd(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestClient(t, endpoints)
    _, err := client.Status(context.Background(), endpoints[0])
    require.NoError(t, err)
}
```

- [ ] **步骤 2：运行冒烟测试，确认因缺少模块而失败**

运行：

```bash
go test ./registry/etcd -run TestEmbeddedEtcd -count=1
```

预期：失败，并出现 `no required module provides package go.etcd.io/etcd/server/v3/embed`。

- [ ] **步骤 3：添加精确版本的测试依赖，并将 UUID 调整为直接依赖**

运行：

```bash
go get go.etcd.io/etcd/server/v3@v3.6.7
go get github.com/google/uuid@v1.6.0
go mod tidy
```

预期：`go.mod` 将两个模块列为直接依赖；`go.sum` 包含嵌入式 etcd server 的依赖图。

- [ ] **步骤 4：再次运行冒烟测试**

运行：

```bash
go test ./registry/etcd -run TestEmbeddedEtcd -count=1
```

预期：通过。

- [ ] **步骤 5：提交测试基座**

```bash
git add go.mod go.sum registry/etcd/testutil_test.go
git commit -m "test(registry): add embedded etcd harness"
```

### 任务 2：定义新契约和规范 key 编解码器

**文件：**
- 修改：`registry/registry.go`
- 修改：`registry/types.go`
- 新建：`registry/etcd/key.go`
- 新建：`registry/etcd/key_test.go`

- [ ] **步骤 1：编写预期失败的 key 和 scope 测试**

新建 `registry/etcd/key_test.go`：

```go
package etcd

import (
    "testing"

    "github.com/CXeon/tiles/registry"
    "github.com/stretchr/testify/require"
)

func TestBuildInstanceKeyEscapesEachSegment(t *testing.T) {
    endpoint := testEndpoint("user/read")
    endpoint.Company = "acme/platform"
    endpoint.InstanceID = "instance/one"

    key, err := buildInstanceKey(endpoint)
    require.NoError(t, err)
    require.Equal(t,
        "prod/china/acme%2Fplatform/account/http/clear/user%2Fread/instances/instance%2Fone",
        key,
    )

    service, instanceID, err := parseInstanceKey(key)
    require.NoError(t, err)
    require.Equal(t, serviceKey{Company: "acme/platform", Project: "account", Service: "user/read"}, service)
    require.Equal(t, "instance/one", instanceID)
}

func TestBuildPrefixesEndWithSlash(t *testing.T) {
    endpoint := testEndpoint("caller")
    scope := registry.DiscoveryScope{Company: "payments", Project: "ledger"}

    projectPrefix, err := buildProjectPrefix(endpoint, scope)
    require.NoError(t, err)
    require.Equal(t, "prod/china/payments/ledger/http/clear/", projectPrefix)

    servicePrefix, err := buildServicePrefix(endpoint, scope, "invoice")
    require.NoError(t, err)
    require.Equal(t, "prod/china/payments/ledger/http/clear/invoice/instances/", servicePrefix)
}

func TestBuildInstanceKeyRejectsMissingRequiredField(t *testing.T) {
    endpoint := testEndpoint("user")
    endpoint.InstanceID = "550e8400-e29b-41d4-a716-446655440000"
    endpoint.Cluster = ""

    _, err := buildInstanceKey(endpoint)
    require.ErrorIs(t, err, registry.ErrInvalidEndpoint)
}

func TestParseInstanceKeyRejectsWrongShape(t *testing.T) {
    _, _, err := parseInstanceKey("prod/china/acme/account/http/clear/user/not-instances/id")
    require.Error(t, err)
}
```

- [ ] **步骤 2：运行测试，确认因符号尚未定义而失败**

运行：

```bash
go test ./registry/etcd -run 'Test(Build|Parse)' -count=1
```

预期：失败，因为 `DiscoveryScope`、`serviceKey` 和 key helper 尚未定义。

- [ ] **步骤 3：添加最终公开类型和错误，同时暂时保留旧 option 类型**

在 `registry/types.go` 中添加：

```go
type DiscoveryScope struct {
    Company string
    Project string
}

type ServiceTarget struct {
    Company string
    Project string
    Service string
}
```

在 `registry/registry.go` 的错误变量块中添加：

```go
ErrAlreadyRegistered          = errors.New("registry client is already registered")
ErrInstanceIDConflict         = errors.New("registry instance ID already exists")
ErrRegistrationOwnershipLost = errors.New("registry registration ownership lost")
ErrInvalidDiscoveryScope      = errors.New("invalid discovery scope")
ErrInvalidServiceTarget       = errors.New("invalid service target")
ErrClientClosed               = errors.New("registry client is closed")
```

将 `registry.Client` 改为最终签名，但在任务 7 之前保留 `registry/types.go` 中的旧 option 声明，确保构建新组件期间旧 etcd 方法仍可编译：

```go
type Client interface {
    Register(ctx context.Context, endpoint Endpoint) (Endpoint, error)
    Deregister(ctx context.Context) error
    Discover(ctx context.Context, additionalScopes ...DiscoveryScope) (CompanyRegistry, error)
    Watch(ctx context.Context, additionalScopes ...DiscoveryScope) error
    GetService(ctx context.Context, target ServiceTarget) (Endpoint, error)
    Close(ctx context.Context) error
}
```

- [ ] **步骤 4：实现 key 编解码器**

新建 `registry/etcd/key.go`，严格承担以下职责：

```go
package etcd

import (
    "fmt"
    "net/url"
    "strings"

    "github.com/CXeon/tiles/registry"
)

const instancesSegment = "instances"

type serviceKey struct {
    Company string
    Project string
    Service string
}

func encodeRequired(kind, value string) (string, error) {
    if value == "" {
        return "", fmt.Errorf("%w: %s is empty", registry.ErrInvalidEndpoint, kind)
    }
    return url.PathEscape(value), nil
}

func encodeSegments(values ...string) (string, error) {
    encoded := make([]string, len(values))
    for i, value := range values {
        segment, err := encodeRequired(fmt.Sprintf("key segment %d", i), value)
        if err != nil {
            return "", err
        }
        encoded[i] = segment
    }
    return strings.Join(encoded, "/"), nil
}

func buildInstanceKey(endpoint registry.Endpoint) (string, error) {
    return encodeSegments(
        endpoint.Env,
        endpoint.Cluster,
        endpoint.Company,
        endpoint.Project,
        string(endpoint.Protocol),
        endpoint.Color,
        endpoint.Service,
        instancesSegment,
        endpoint.InstanceID,
    )
}

func buildProjectPrefix(endpoint registry.Endpoint, scope registry.DiscoveryScope) (string, error) {
    prefix, err := encodeSegments(
        endpoint.Env,
        endpoint.Cluster,
        scope.Company,
        scope.Project,
        string(endpoint.Protocol),
        endpoint.Color,
    )
    if err != nil {
        return "", err
    }
    return prefix + "/", nil
}

func buildServicePrefix(endpoint registry.Endpoint, scope registry.DiscoveryScope, service string) (string, error) {
    prefix, err := encodeSegments(
        endpoint.Env,
        endpoint.Cluster,
        scope.Company,
        scope.Project,
        string(endpoint.Protocol),
        endpoint.Color,
        service,
        instancesSegment,
    )
    if err != nil {
        return "", err
    }
    return prefix + "/", nil
}

func parseInstanceKey(key string) (serviceKey, string, error) {
    parts := strings.Split(key, "/")
    if len(parts) != 9 || parts[7] != instancesSegment {
        return serviceKey{}, "", fmt.Errorf("invalid instance key %q", key)
    }
    decoded := make([]string, len(parts))
    for i, part := range parts {
        value, err := url.PathUnescape(part)
        if err != nil {
            return serviceKey{}, "", fmt.Errorf("invalid instance key segment %q: %w", part, err)
        }
        if value == "" {
            return serviceKey{}, "", fmt.Errorf("invalid empty instance key segment %q", part)
        }
        decoded[i] = value
    }
    return serviceKey{
        Company: decoded[2],
        Project: decoded[3],
        Service: decoded[6],
    }, decoded[8], nil
}
```

- [ ] **步骤 5：运行聚焦测试和包测试**

运行：

```bash
gofmt -w registry/registry.go registry/types.go registry/etcd/key.go registry/etcd/key_test.go
go test ./registry/... -run 'Test(Build|Parse)' -count=1
```

预期：通过。

- [ ] **步骤 6：提交契约和 key 模型**

```bash
git add registry/registry.go registry/types.go registry/etcd/key.go registry/etcd/key_test.go
git commit -m "feat(registry): define instance-level key model"
```

### 任务 3：添加进程内规范缓存

**文件：**
- 新建：`registry/etcd/cache.go`
- 新建：`registry/etcd/cache_test.go`

- [ ] **步骤 1：编写预期失败的缓存行为测试**

新建 `registry/etcd/cache_test.go`：

```go
package etcd

import (
    "testing"

    "github.com/CXeon/tiles/registry"
    "github.com/stretchr/testify/require"
)

func TestEndpointCacheUpdatesAndDeletesOneInstance(t *testing.T) {
    cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
    service := serviceKey{Company: "acme", Project: "account", Service: "user"}
    first := testEndpoint("user")
    first.InstanceID = "first"
    second := first
    second.InstanceID = "second"

    cache.upsert(service, "key/first", first)
    cache.upsert(service, "key/second", second)
    cache.delete(service, "key/first")

    endpoints, _ := cache.endpointsFor(service)
    require.Equal(t, []registry.Endpoint{second}, endpoints)
}

func TestEndpointCacheReplacesOnlyQueriedScopeAndRemovesStaleServices(t *testing.T) {
    cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
    current := registry.DiscoveryScope{Company: "acme", Project: "account"}
    other := serviceKey{Company: "other", Project: "ledger", Service: "invoice"}
    stale := serviceKey{Company: "acme", Project: "account", Service: "stale"}
    fresh := serviceKey{Company: "acme", Project: "account", Service: "fresh"}
    cache.upsert(other, "other-key", testEndpoint("invoice"))
    cache.upsert(stale, "stale-key", testEndpoint("stale"))

    snapshot := cache.replaceAndSnapshot(
        []registry.DiscoveryScope{current},
        map[serviceKey]map[string]registry.Endpoint{
            fresh: {"fresh-key": testEndpoint("fresh")},
        },
    )

    require.NotContains(t, snapshot["acme"]["account"], "stale")
    require.Contains(t, snapshot["acme"]["account"], "fresh")
    otherEndpoints, _ := cache.endpointsFor(other)
    require.Len(t, otherEndpoints, 1)
}

func TestEndpointCacheSnapshotsDoNotShareMutableCollections(t *testing.T) {
    cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
    scope := registry.DiscoveryScope{Company: "acme", Project: "account"}
    service := serviceKey{Company: "acme", Project: "account", Service: "user"}
    endpoint := testEndpoint("user")
    endpoint.InstanceID = "one"
    cache.upsert(service, "one-key", endpoint)

    snapshot := cache.snapshot([]registry.DiscoveryScope{scope})
    snapshot["acme"]["account"]["user"].Endpoints[0].Extra["zone"] = "mutated"
    delete(snapshot["acme"]["account"], "user")

    endpoints, _ := cache.endpointsFor(service)
    require.Equal(t, "a", endpoints[0].Extra["zone"])
    require.Len(t, endpoints, 1)
}

func TestEndpointCachePreservesLoadBalancerAcrossScopeReplacement(t *testing.T) {
    cache := newEndpointCache(func() registry.LoadBalancer { return registry.NewRoundRobinBalancer() })
    scope := registry.DiscoveryScope{Company: "acme", Project: "account"}
    service := serviceKey{Company: "acme", Project: "account", Service: "user"}
    cache.upsert(service, "old-key", testEndpoint("user"))
    _, before := cache.endpointsFor(service)

    cache.replaceAndSnapshot(
        []registry.DiscoveryScope{scope},
        map[serviceKey]map[string]registry.Endpoint{
            service: {"new-key": testEndpoint("user")},
        },
    )
    _, after := cache.endpointsFor(service)
    require.Same(t, before, after)
}
```

- [ ] **步骤 2：运行测试，确认因缓存尚未实现而失败**

运行：

```bash
go test ./registry/etcd -run TestEndpointCache -count=1
```

预期：失败，因为 `endpointCache` 尚未定义。

- [ ] **步骤 3：实现缓存，不把 endpoint slice 作为规范状态**

新建 `registry/etcd/cache.go`，内容如下：

```go
package etcd

import (
    "sync"

    "github.com/CXeon/tiles/registry"
)

type endpointCache struct {
    mu              sync.RWMutex
    instances       map[serviceKey]map[string]registry.Endpoint
    loadBalancers   map[serviceKey]registry.LoadBalancer
    newLoadBalancer func() registry.LoadBalancer
}

func newEndpointCache(factory func() registry.LoadBalancer) *endpointCache {
    return &endpointCache{
        instances:       make(map[serviceKey]map[string]registry.Endpoint),
        loadBalancers:   make(map[serviceKey]registry.LoadBalancer),
        newLoadBalancer: factory,
    }
}

func cloneEndpoint(endpoint registry.Endpoint) registry.Endpoint {
    cloned := endpoint
    if endpoint.Extra != nil {
        cloned.Extra = make(map[string]string, len(endpoint.Extra))
        for key, value := range endpoint.Extra {
            cloned.Extra[key] = value
        }
    }
    return cloned
}

func (c *endpointCache) ensureLoadBalancerLocked(service serviceKey) registry.LoadBalancer {
    loadBalancer := c.loadBalancers[service]
    if loadBalancer == nil {
        loadBalancer = c.newLoadBalancer()
        c.loadBalancers[service] = loadBalancer
    }
    return loadBalancer
}

func (c *endpointCache) upsert(service serviceKey, instanceKey string, endpoint registry.Endpoint) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if c.instances[service] == nil {
        c.instances[service] = make(map[string]registry.Endpoint)
    }
    c.instances[service][instanceKey] = cloneEndpoint(endpoint)
    c.ensureLoadBalancerLocked(service)
}

func (c *endpointCache) delete(service serviceKey, instanceKey string) {
    c.mu.Lock()
    defer c.mu.Unlock()
    delete(c.instances[service], instanceKey)
    if len(c.instances[service]) == 0 {
        delete(c.instances, service)
        delete(c.loadBalancers, service)
    }
}

func scopeMembership(scopes []registry.DiscoveryScope) map[[2]string]struct{} {
    membership := make(map[[2]string]struct{}, len(scopes))
    for _, scope := range scopes {
        membership[[2]string{scope.Company, scope.Project}] = struct{}{}
    }
    return membership
}

func (c *endpointCache) replaceAndSnapshot(
    scopes []registry.DiscoveryScope,
    fresh map[serviceKey]map[string]registry.Endpoint,
) registry.CompanyRegistry {
    c.mu.Lock()
    defer c.mu.Unlock()

    queried := scopeMembership(scopes)
    for service := range c.instances {
        if _, ok := queried[[2]string{service.Company, service.Project}]; ok {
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
    return c.snapshotLocked(queried)
}

func (c *endpointCache) snapshot(scopes []registry.DiscoveryScope) registry.CompanyRegistry {
    c.mu.RLock()
    defer c.mu.RUnlock()
    return c.snapshotLocked(scopeMembership(scopes))
}

func (c *endpointCache) snapshotLocked(queried map[[2]string]struct{}) registry.CompanyRegistry {
    result := make(registry.CompanyRegistry)
    for service, instances := range c.instances {
        if _, ok := queried[[2]string{service.Company, service.Project}]; !ok {
            continue
        }
        if result[service.Company] == nil {
            result[service.Company] = make(registry.ProjectRegistry)
        }
        if result[service.Company][service.Project] == nil {
            result[service.Company][service.Project] = make(registry.ServiceRegistry)
        }
        endpoints := make([]registry.Endpoint, 0, len(instances))
        for _, endpoint := range instances {
            endpoints = append(endpoints, cloneEndpoint(endpoint))
        }
        result[service.Company][service.Project][service.Service] = registry.EndpointsWithLoadBalancer{
            Endpoints:    endpoints,
            LoadBalancer: c.loadBalancers[service],
        }
    }
    return result
}

func (c *endpointCache) endpointsFor(service serviceKey) ([]registry.Endpoint, registry.LoadBalancer) {
    c.mu.RLock()
    defer c.mu.RUnlock()
    instances := c.instances[service]
    endpoints := make([]registry.Endpoint, 0, len(instances))
    for _, endpoint := range instances {
        endpoints = append(endpoints, cloneEndpoint(endpoint))
    }
    return endpoints, c.loadBalancers[service]
}
```

- [ ] **步骤 4：在竞态检测器下运行缓存测试**

运行：

```bash
gofmt -w registry/etcd/cache.go registry/etcd/cache_test.go
go test -race ./registry/etcd -run TestEndpointCache -count=1
```

预期：通过，且没有竞态报告。

- [ ] **步骤 5：提交规范缓存**

```bash
git add registry/etcd/cache.go registry/etcd/cache_test.go
git commit -m "feat(registry): add instance-keyed discovery cache"
```

### 任务 4：实现注册、所有权和生命周期状态

**文件：**
- 修改：`registry/etcd/handler.go`
- 修改：`registry/etcd/registry.go`
- 新建：`registry/etcd/registration.go`
- 新建：`registry/etcd/registration_test.go`

- [ ] **步骤 1：编写预期失败的公开注册 API 测试**

在 `registry/etcd/registration_test.go` 中编写表驱动测试，精确覆盖以下场景：

```go
func TestRegisterGeneratesUUIDV4AndStoresOneEndpoint(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })

    registered, err := client.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    parsed, err := uuid.Parse(registered.InstanceID)
    require.NoError(t, err)
    require.Equal(t, uuid.Version(4), parsed.Version())

    key, err := buildInstanceKey(registered)
    require.NoError(t, err)
    response, err := client.handler.cli.Get(context.Background(), key)
    require.NoError(t, err)
    require.Len(t, response.Kvs, 1)
    var stored registry.Endpoint
    require.NoError(t, sonic.Unmarshal(response.Kvs[0].Value, &stored))
    require.Equal(t, registered, stored)
    require.NotZero(t, response.Kvs[0].Lease)
}

func TestRegisterRejectsCallerInstanceIDWithoutCreatingLeaseOrKV(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    endpoint := testEndpoint("user")
    endpoint.InstanceID = "caller-owned"

    _, err = client.Register(context.Background(), endpoint)
    require.ErrorIs(t, err, registry.ErrInvalidEndpoint)
    response, getErr := client.handler.cli.Get(context.Background(), "", clientv3.WithPrefix())
    require.NoError(t, getErr)
    require.Empty(t, response.Kvs)
}

func TestRegisterRejectsRepeatedClientAndGeneratedIDConflict(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    second, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    fixed := "550e8400-e29b-41d4-a716-446655440000"
    first.handler.newInstanceID = func() (string, error) { return fixed, nil }
    second.handler.newInstanceID = func() (string, error) { return fixed, nil }

    _, err = first.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    _, err = first.Register(context.Background(), testEndpoint("user"))
    require.ErrorIs(t, err, registry.ErrAlreadyRegistered)
    _, err = second.Register(context.Background(), testEndpoint("user"))
    require.ErrorIs(t, err, registry.ErrInstanceIDConflict)
    require.Nil(t, second.handler.registration)
}

func TestConcurrentRegistrationsWithDifferentIDsDoNotLoseUpdates(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    start := make(chan struct{})
    type result struct {
        endpoint registry.Endpoint
        err      error
    }
    results := make(chan result, 2)
    inputs := []struct {
        client   *Registry
        endpoint registry.Endpoint
    }{
        {client: first, endpoint: testEndpoint("user")},
        {client: second, endpoint: testEndpoint("user")},
    }
    inputs[1].endpoint.Port = 8081
    for _, input := range inputs {
        input := input
        go func() {
            <-start
            registered, err := input.client.Register(context.Background(), input.endpoint)
            results <- result{endpoint: registered, err: err}
        }()
    }
    close(start)
    firstResult := <-results
    secondResult := <-results
    require.NoError(t, firstResult.err)
    require.NoError(t, secondResult.err)
    require.NotEqual(t, firstResult.endpoint.InstanceID, secondResult.endpoint.InstanceID)

    prefix, err := buildServicePrefix(firstResult.endpoint, registry.DiscoveryScope{
        Company: "acme", Project: "account",
    }, "user")
    require.NoError(t, err)
    response, err := first.handler.cli.Get(context.Background(), prefix, clientv3.WithPrefix())
    require.NoError(t, err)
    require.Len(t, response.Kvs, 2)
}

func TestConcurrentRegistrationsWithSameGeneratedIDHaveOneWinner(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    fixed := "550e8400-e29b-41d4-a716-446655440000"
    first.handler.newInstanceID = func() (string, error) { return fixed, nil }
    second.handler.newInstanceID = func() (string, error) { return fixed, nil }
    start := make(chan struct{})
    results := make(chan error, 2)
    for _, client := range []*Registry{first, second} {
        client := client
        go func() {
            <-start
            _, err := client.Register(context.Background(), testEndpoint("user"))
            results <- err
        }()
    }
    close(start)
    registrationErrors := []error{<-results, <-results}
    successes := 0
    conflicts := 0
    for _, err := range registrationErrors {
        if err == nil {
            successes++
        } else if errors.Is(err, registry.ErrInstanceIDConflict) {
            conflicts++
        }
    }
    require.Equal(t, 1, successes)
    require.Equal(t, 1, conflicts)

    response, err := first.handler.cli.Get(context.Background(), "", clientv3.WithPrefix())
    require.NoError(t, err)
    require.Len(t, response.Kvs, 1)
}

func TestTwoClientsUseIndependentKeysAndLeases(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    firstInput := testEndpoint("user")
    secondInput := testEndpoint("user")
    secondInput.Port = 8081

    firstRegistered, err := first.Register(context.Background(), firstInput)
    require.NoError(t, err)
    secondRegistered, err := second.Register(context.Background(), secondInput)
    require.NoError(t, err)
    require.NotEqual(t, firstRegistered.InstanceID, secondRegistered.InstanceID)

    prefix, err := buildServicePrefix(firstRegistered, registry.DiscoveryScope{
        Company: firstRegistered.Company,
        Project: firstRegistered.Project,
    }, firstRegistered.Service)
    require.NoError(t, err)
    response, err := first.handler.cli.Get(context.Background(), prefix, clientv3.WithPrefix())
    require.NoError(t, err)
    require.Len(t, response.Kvs, 2)
    require.NotEqual(t, response.Kvs[0].Lease, response.Kvs[1].Lease)
}

func TestRevokingOneLeaseOnlyDeletesItsKey(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    firstRegistered, err := first.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    secondInput := testEndpoint("user")
    secondInput.Port = 8081
    secondRegistered, err := second.Register(context.Background(), secondInput)
    require.NoError(t, err)
    firstKey, err := buildInstanceKey(firstRegistered)
    require.NoError(t, err)
    secondKey, err := buildInstanceKey(secondRegistered)
    require.NoError(t, err)

    first.handler.registrationMu.Lock()
    firstLeaseID := first.handler.registration.leaseID
    first.handler.registrationMu.Unlock()
    _, err = first.handler.cli.Revoke(context.Background(), firstLeaseID)
    require.NoError(t, err)

    require.Eventually(t, func() bool {
        firstResponse, firstErr := first.handler.cli.Get(context.Background(), firstKey)
        secondResponse, secondErr := first.handler.cli.Get(context.Background(), secondKey)
        return firstErr == nil && secondErr == nil && len(firstResponse.Kvs) == 0 && len(secondResponse.Kvs) == 1
    }, 5*time.Second, 25*time.Millisecond)
}

func TestDeregisterDeletesOwnedKeyAndClearsState(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    registered, err := client.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    key, err := buildInstanceKey(registered)
    require.NoError(t, err)

    require.NoError(t, client.Deregister(context.Background()))
    response, err := client.handler.cli.Get(context.Background(), key)
    require.NoError(t, err)
    require.Empty(t, response.Kvs)
    require.Nil(t, client.handler.registration)
    require.ErrorIs(t, client.Deregister(context.Background()), registry.ErrNotRegistered)
}

func TestDeregisterPreservesReplacementOwnedByAnotherLease(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    first := newTestRegistry(t, endpoints)
    second := newTestRegistry(t, endpoints)
    fixed := "550e8400-e29b-41d4-a716-446655440000"
    first.handler.newInstanceID = func() (string, error) { return fixed, nil }
    second.handler.newInstanceID = func() (string, error) { return fixed, nil }
    registered, err := first.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    key, err := buildInstanceKey(registered)
    require.NoError(t, err)
    first.handler.registrationMu.Lock()
    firstLeaseID := first.handler.registration.leaseID
    first.handler.registrationMu.Unlock()
    _, err = first.handler.cli.Revoke(context.Background(), firstLeaseID)
    require.NoError(t, err)
    require.Eventually(t, func() bool {
        response, getErr := first.handler.cli.Get(context.Background(), key)
        return getErr == nil && len(response.Kvs) == 0
    }, 5*time.Second, 25*time.Millisecond)

    _, err = second.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    second.handler.registrationMu.Lock()
    secondLeaseID := second.handler.registration.leaseID
    second.handler.registrationMu.Unlock()

    require.ErrorIs(t, first.Deregister(context.Background()), registry.ErrRegistrationOwnershipLost)
    response, err := first.handler.cli.Get(context.Background(), key)
    require.NoError(t, err)
    require.Len(t, response.Kvs, 1)
    require.Equal(t, int64(secondLeaseID), response.Kvs[0].Lease)
    require.Nil(t, first.handler.registration)
}

func TestDeregisterContextFailureKeepsRegistration(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    registered, err := client.Register(context.Background(), testEndpoint("user"))
    require.NoError(t, err)
    key, err := buildInstanceKey(registered)
    require.NoError(t, err)
    canceled, cancel := context.WithCancel(context.Background())
    cancel()

    err = client.Deregister(canceled)
    require.ErrorIs(t, err, context.Canceled)
    require.NotNil(t, client.handler.registration)
    response, err := client.handler.cli.Get(context.Background(), key)
    require.NoError(t, err)
    require.Len(t, response.Kvs, 1)
}

type keepAliveFailLease struct {
    clientv3.Lease
}

func (l keepAliveFailLease) KeepAlive(context.Context, clientv3.LeaseID) (<-chan *clientv3.LeaseKeepAliveResponse, error) {
    return nil, errors.New("keepalive start failed")
}

func TestRegisterUUIDFailureCreatesNoLeaseOrKV(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    client.handler.newInstanceID = func() (string, error) {
        return "", errors.New("random source failed")
    }

    _, err := client.Register(context.Background(), testEndpoint("user"))
    require.ErrorContains(t, err, "random source failed")
    require.Nil(t, client.handler.registration)
    response, getErr := client.handler.cli.Get(context.Background(), "", clientv3.WithPrefix())
    require.NoError(t, getErr)
    require.Empty(t, response.Kvs)
}

func TestRegisterKeepAliveFailureRevokesLeaseAndLeavesNoState(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    client.handler.newLease = func(etcdClient *clientv3.Client) clientv3.Lease {
        return keepAliveFailLease{Lease: clientv3.NewLease(etcdClient)}
    }

    _, err := client.Register(context.Background(), testEndpoint("user"))
    require.ErrorContains(t, err, "keepalive start failed")
    require.Nil(t, client.handler.registration)
    response, getErr := client.handler.cli.Get(context.Background(), "", clientv3.WithPrefix())
    require.NoError(t, getErr)
    require.Empty(t, response.Kvs)
}

func TestClosedClientRejectsRegistrationLifecycleOperations(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    require.NoError(t, client.Close(context.Background()))
    _, err := client.Register(context.Background(), testEndpoint("user"))
    require.ErrorIs(t, err, registry.ErrClientClosed)
    require.ErrorIs(t, client.Deregister(context.Background()), registry.ErrClientClosed)
    require.NoError(t, client.Close(context.Background()))
}
```

- [ ] **步骤 2：运行注册测试，确认因签名和状态尚未实现而失败**

运行：

```bash
go test ./registry/etcd -run 'Test(Register|Concurrent|TwoClients|Revoking|Deregister|ClosedClient)' -count=1
```

预期：失败，因为公开签名、注册状态、UUID 生成器和所有权事务尚未实现。

- [ ] **步骤 3：向 handler 添加最终注册状态**

在 `registration.go` 中添加以下定义，并在 `handler.go` 中添加相应字段：

```go
type registrationState struct {
    endpoint registry.Endpoint
    key      string
    leaseID  clientv3.LeaseID
    lease    clientv3.Lease
    cancel   context.CancelFunc
}

type instanceIDGenerator func() (string, error)
type leaseFactory func(*clientv3.Client) clientv3.Lease

func generateUUID() (string, error) {
    id, err := uuid.NewRandom()
    if err != nil {
        return "", err
    }
    return id.String(), nil
}
```

在 `handler` 中添加：

```go
registrationMu sync.Mutex
registration   *registrationState
closed         bool
newInstanceID  instanceIDGenerator
newLease       leaseFactory
cache          *endpointCache
```

在 `NewRegistry` 中初始化这些字段，不要在 `h` 自身的复合字面量中引用 `h`：

```go
h := &handler{
    conf:          conf,
    newInstanceID: generateUUID,
    newLease:      clientv3.NewLease,
}
h.cache = newEndpointCache(h.createLoadBalancer)
```

旧缓存字段只保留到任务 7 删除旧方法为止；在新的 Discover/Watch/GetService 完成切换前，将成功注册的 Endpoint 同步到 `currentEndpoint`，保持中间提交可工作。

- [ ] **步骤 4：实现原子 Register**

用以下实现替换旧的 endpoint 列表注册流程：

```go
func (h *handler) register(ctx context.Context, input registry.Endpoint) (registry.Endpoint, error) {
    h.registrationMu.Lock()
    defer h.registrationMu.Unlock()
    if h.closed {
        return registry.Endpoint{}, registry.ErrClientClosed
    }
    if h.registration != nil {
        return registry.Endpoint{}, registry.ErrAlreadyRegistered
    }
    if input.InstanceID != "" {
        return registry.Endpoint{}, registry.ErrInvalidEndpoint
    }

    endpoint, err := normalizeEndpoint(input)
    if err != nil {
        return registry.Endpoint{}, err
    }
    endpoint.InstanceID, err = h.newInstanceID()
    if err != nil {
        return registry.Endpoint{}, fmt.Errorf("generate instance ID: %w", err)
    }
    key, err := buildInstanceKey(endpoint)
    if err != nil {
        return registry.Endpoint{}, err
    }
    value, err := sonic.Marshal(endpoint)
    if err != nil {
        return registry.Endpoint{}, fmt.Errorf("marshal endpoint: %w", err)
    }

    lease := h.newLease(h.cli)
    grant, err := lease.Grant(ctx, 10)
    if err != nil {
        _ = lease.Close()
        return registry.Endpoint{}, err
    }
    transaction, err := h.cli.Txn(ctx).
        If(clientv3.Compare(clientv3.Version(key), "=", 0)).
        Then(clientv3.OpPut(key, string(value), clientv3.WithLease(grant.ID))).
        Commit()
    if err != nil || !transaction.Succeeded {
        releaseLease(lease, grant.ID)
        if err != nil {
            return registry.Endpoint{}, err
        }
        return registry.Endpoint{}, registry.ErrInstanceIDConflict
    }

    keepAliveContext, cancel := context.WithCancel(context.Background())
    responses, err := lease.KeepAlive(keepAliveContext, grant.ID)
    if err != nil {
        cancel()
        releaseLease(lease, grant.ID)
        return registry.Endpoint{}, err
    }
    h.registration = &registrationState{
        endpoint: cloneEndpoint(endpoint),
        key:      key,
        leaseID:  grant.ID,
        lease:    lease,
        cancel:   cancel,
    }
    currentEndpoint := cloneEndpoint(endpoint)
    h.currentEndpoint = &currentEndpoint
    go consumeKeepAlive(keepAliveContext, responses)
    return cloneEndpoint(endpoint), nil
}

func consumeKeepAlive(ctx context.Context, responses <-chan *clientv3.LeaseKeepAliveResponse) {
    for {
        select {
        case _, ok := <-responses:
            if !ok {
                return
            }
        case <-ctx.Done():
            return
        }
    }
}
```

定义以下有超时边界的清理 helper，并在 Grant 之后的每条失败路径中使用：

```go
const cleanupTimeout = 5 * time.Second

func releaseLease(lease clientv3.Lease, leaseID clientv3.LeaseID) {
    cleanupContext, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
    defer cancel()
    _, _ = lease.Revoke(cleanupContext, leaseID)
    _ = lease.Close()
}
```

- [ ] **步骤 5：实现具备所有权保护的 Deregister 和 Close**

严格使用以下 lease 比较事务：

```go
func (h *handler) deregister(ctx context.Context) error {
    h.registrationMu.Lock()
    defer h.registrationMu.Unlock()
    if h.closed {
        return registry.ErrClientClosed
    }
    if h.registration == nil {
        return registry.ErrNotRegistered
    }
    state := h.registration
    transaction, err := h.cli.Txn(ctx).
        If(clientv3.Compare(clientv3.LeaseValue(state.key), "=", state.leaseID)).
        Then(clientv3.OpDelete(state.key)).
        Commit()
    if err != nil {
        return err
    }
    h.releaseRegistrationLocked(state)
    h.registration = nil
    h.currentEndpoint = nil
    if !transaction.Succeeded {
        return registry.ErrRegistrationOwnershipLost
    }
    return nil
}

func (h *handler) releaseRegistrationLocked(state *registrationState) {
    state.cancel()
    releaseLease(state.lease, state.leaseID)
}
```

将 Close 实现为幂等的终止状态转换；Deregister 因网络错误无法确定结果时不得清除 registration：

```go
func (h *handler) close(ctx context.Context) error {
    h.registrationMu.Lock()
    defer h.registrationMu.Unlock()
    if h.closed {
        return nil
    }
    h.closed = true
    if h.cancelFuncWatch != nil {
        h.cancelFuncWatch()
        h.cancelFuncWatch = nil
    }
    if h.registration != nil {
        h.releaseRegistrationLocked(h.registration)
        h.registration = nil
        h.currentEndpoint = nil
    }
    if h.cli == nil {
        return nil
    }
    return h.cli.Close()
}
```

- [ ] **步骤 6：修改公开 Register/Deregister 适配层**

在 `registry/etcd/registry.go` 中：

```go
func (r *Registry) Register(ctx context.Context, endpoint registry.Endpoint) (registry.Endpoint, error) {
    return r.handler.register(ctx, endpoint)
}

func (r *Registry) Deregister(ctx context.Context) error {
    return r.handler.deregister(ctx)
}

func (r *Registry) Close(ctx context.Context) error {
    return r.handler.close(ctx)
}

func normalizeEndpoint(endpoint registry.Endpoint) (registry.Endpoint, error) {
    normalized := cloneEndpoint(endpoint)
    if err := normalized.Protocol.Validate(); err != nil {
        return registry.Endpoint{}, fmt.Errorf("%w: %v", registry.ErrInvalidEndpoint, err)
    }
    if normalized.Color == "" {
        normalized.Color = "clear"
    }
    return normalized, nil
}
```

- [ ] **步骤 7：运行集成测试和竞态测试**

运行：

```bash
gofmt -w registry/etcd/handler.go registry/etcd/registry.go registry/etcd/registration.go registry/etcd/registration_test.go
go test -race ./registry/etcd -run 'Test(Register|Concurrent|TwoClients|Revoking|Deregister|ClosedClient)' -count=1
```

预期：通过，包括两个相互独立的租约 KV 以及所有权丢失保护。

- [ ] **步骤 8：提交注册生命周期实现**

```bash
git add registry/etcd/handler.go registry/etcd/registry.go registry/etcd/registration.go registry/etcd/registration_test.go
git commit -m "feat(registry): register independently leased instances"
```

### 任务 5：实现项目级 Discover 和原子缓存替换

**文件：**
- 新建：`registry/etcd/discovery.go`
- 新建：`registry/etcd/discovery_test.go`
- 修改：`registry/etcd/registry.go`

- [ ] **步骤 1：编写预期失败的 scope 归一化测试**

在 `discovery_test.go` 中添加：

```go
func TestNormalizeScopesAlwaysIncludesCurrentAndDeduplicates(t *testing.T) {
    current := testEndpoint("caller")
    scopes, err := normalizeScopes(current, []registry.DiscoveryScope{
        {Company: "acme", Project: "account"},
        {Company: "other", Project: "ledger"},
        {Company: "other", Project: "ledger"},
    })
    require.NoError(t, err)
    require.Equal(t, []registry.DiscoveryScope{
        {Company: "acme", Project: "account"},
        {Company: "other", Project: "ledger"},
    }, scopes)
}

func TestNormalizeScopesRejectsIncompleteScope(t *testing.T) {
    _, err := normalizeScopes(testEndpoint("caller"), []registry.DiscoveryScope{{Company: "other"}})
    require.ErrorIs(t, err, registry.ErrInvalidDiscoveryScope)
}
```

- [ ] **步骤 2：编写预期失败的 Discover 集成测试**

在 `discovery_test.go` 中添加以下 helper 和集成测试；直接写入 etcd 时，每个 key 使用一个 `Endpoint` JSON：

```go
func putTestInstance(
    t *testing.T,
    client *clientv3.Client,
    endpoint registry.Endpoint,
    instanceID string,
) string {
    t.Helper()
    endpoint.InstanceID = instanceID
    key, err := buildInstanceKey(endpoint)
    require.NoError(t, err)
    value, err := sonic.Marshal(endpoint)
    require.NoError(t, err)
    _, err = client.Put(context.Background(), key, string(value))
    require.NoError(t, err)
    return key
}

func TestDiscoverReadsAllServicesInCurrentAndAdditionalScopes(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    _, err = client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)

    putTestInstance(t, client.handler.cli, testEndpoint("user"), "user-id")
    invoice := testEndpoint("invoice")
    invoice.Company = "other"
    invoice.Project = "ledger"
    putTestInstance(t, client.handler.cli, invoice, "invoice-id")
    wrongColor := testEndpoint("hidden")
    wrongColor.Color = "blue"
    putTestInstance(t, client.handler.cli, wrongColor, "hidden-id")

    result, err := client.Discover(context.Background(), registry.DiscoveryScope{
        Company: "other",
        Project: "ledger",
    })
    require.NoError(t, err)
    require.Len(t, result["acme"]["account"]["user"].Endpoints, 1)
    require.Len(t, result["other"]["ledger"]["invoice"].Endpoints, 1)
    require.NotContains(t, result["acme"]["account"], "hidden")
}

func TestDiscoverRemovesStaleEntriesForQueriedScope(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    staleKey := putTestInstance(t, client.handler.cli, testEndpoint("stale"), "stale-id")
    initial, err := client.Discover(context.Background())
    require.NoError(t, err)
    require.Contains(t, initial["acme"]["account"], "stale")

    _, err = client.handler.cli.Delete(context.Background(), staleKey)
    require.NoError(t, err)
    putTestInstance(t, client.handler.cli, testEndpoint("fresh"), "fresh-id")
    refreshed, err := client.Discover(context.Background())
    require.NoError(t, err)
    require.NotContains(t, refreshed["acme"]["account"], "stale")
    require.Contains(t, refreshed["acme"]["account"], "fresh")
}

func TestDiscoverFailureLeavesAllCachedScopesUnchanged(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    oldKey := putTestInstance(t, client.handler.cli, testEndpoint("user"), "old-id")
    _, err = client.Discover(context.Background())
    require.NoError(t, err)

    _, err = client.handler.cli.Delete(context.Background(), oldKey)
    require.NoError(t, err)
    putTestInstance(t, client.handler.cli, testEndpoint("user"), "new-id")
    invalid := testEndpoint("broken")
    invalid.Company = "other"
    invalid.Project = "ledger"
    invalid.InstanceID = "broken-id"
    invalidKey, err := buildInstanceKey(invalid)
    require.NoError(t, err)
    _, err = client.handler.cli.Put(context.Background(), invalidKey, "{")
    require.NoError(t, err)

    _, err = client.Discover(context.Background(), registry.DiscoveryScope{
        Company: "other",
        Project: "ledger",
    })
    require.Error(t, err)
    cached, _ := client.handler.cache.endpointsFor(serviceKey{
        Company: "acme",
        Project: "account",
        Service: "user",
    })
    require.Len(t, cached, 1)
    require.Equal(t, "old-id", cached[0].InstanceID)
}

func TestDiscoverReturnsDetachedMapSliceAndExtra(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    putTestInstance(t, client.handler.cli, testEndpoint("user"), "user-id")
    result, err := client.Discover(context.Background())
    require.NoError(t, err)

    result["acme"]["account"]["user"].Endpoints[0].Extra["zone"] = "mutated"
    delete(result["acme"]["account"], "user")
    cached, _ := client.handler.cache.endpointsFor(serviceKey{
        Company: "acme",
        Project: "account",
        Service: "user",
    })
    require.Len(t, cached, 1)
    require.Equal(t, "a", cached[0].Extra["zone"])
}
```

- [ ] **步骤 3：确认新测试按预期失败**

运行：

```bash
go test ./registry/etcd -run 'Test(NormalizeScopes|Discover)' -count=1
```

预期：失败，因为 scope 归一化和前缀 Range 发现尚未实现。

- [ ] **步骤 4：实现 scope 归一化和 Discover**

在 `discovery.go` 中：

```go
func normalizeScopes(current registry.Endpoint, additional []registry.DiscoveryScope) ([]registry.DiscoveryScope, error) {
    scopes := make([]registry.DiscoveryScope, 0, len(additional)+1)
    seen := make(map[[2]string]struct{}, len(additional)+1)
    appendScope := func(scope registry.DiscoveryScope) {
        key := [2]string{scope.Company, scope.Project}
        if _, ok := seen[key]; ok {
            return
        }
        seen[key] = struct{}{}
        scopes = append(scopes, scope)
    }
    appendScope(registry.DiscoveryScope{Company: current.Company, Project: current.Project})
    for _, scope := range additional {
        if scope.Company == "" || scope.Project == "" {
            return nil, registry.ErrInvalidDiscoveryScope
        }
        appendScope(scope)
    }
    return scopes, nil
}

func (h *handler) registeredEndpoint() (registry.Endpoint, error) {
    h.registrationMu.Lock()
    defer h.registrationMu.Unlock()
    if h.closed {
        return registry.Endpoint{}, registry.ErrClientClosed
    }
    if h.registration == nil {
        return registry.Endpoint{}, registry.ErrNotRegistered
    }
    return cloneEndpoint(h.registration.endpoint), nil
}

func (h *handler) discover(ctx context.Context, additional []registry.DiscoveryScope) (registry.CompanyRegistry, error) {
    current, err := h.registeredEndpoint()
    if err != nil {
        return nil, err
    }
    scopes, err := normalizeScopes(current, additional)
    if err != nil {
        return nil, err
    }
    fresh := make(map[serviceKey]map[string]registry.Endpoint)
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
    }
    return h.cache.replaceAndSnapshot(scopes, fresh), nil
}
```

将 `Registry.Discover(ctx, additionalScopes...)` 直接连接到该方法。

- [ ] **步骤 5：在竞态检测器下运行发现测试**

运行：

```bash
gofmt -w registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/registry.go
go test -race ./registry/etcd -run 'Test(NormalizeScopes|Discover)' -count=1
```

预期：通过。

- [ ] **步骤 6：提交发现功能**

```bash
git add registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/registry.go
git commit -m "feat(registry): discover project-scoped instances"
```

### 任务 6：使 Watch 适配单实例 PUT 和仅含 key 的 DELETE 事件

**文件：**
- 修改：`registry/etcd/discovery.go`
- 修改：`registry/etcd/discovery_test.go`
- 修改：`registry/etcd/registry.go`

- [ ] **步骤 1：编写预期失败的事件处理测试**

添加：

```go
func TestApplyWatchEventUpsertsOneInstanceAndDeletesByKey(t *testing.T) {
    handler := &handler{cache: newEndpointCache(func() registry.LoadBalancer {
        return registry.NewRoundRobinBalancer()
    })}
    endpoint := testEndpoint("user")
    endpoint.InstanceID = "one"
    key, err := buildInstanceKey(endpoint)
    require.NoError(t, err)
    value, err := sonic.Marshal(endpoint)
    require.NoError(t, err)

    err = handler.applyWatchEvent(&clientv3.Event{
        Type: clientv3.EventTypePut,
        Kv:   &mvccpb.KeyValue{Key: []byte(key), Value: value},
    })
    require.NoError(t, err)
    endpoints, _ := handler.cache.endpointsFor(serviceKey{Company: "acme", Project: "account", Service: "user"})
    require.Len(t, endpoints, 1)

    err = handler.applyWatchEvent(&clientv3.Event{
        Type: clientv3.EventTypeDelete,
        Kv:   &mvccpb.KeyValue{Key: []byte(key)},
    })
    require.NoError(t, err)
    endpoints, _ = handler.cache.endpointsFor(serviceKey{Company: "acme", Project: "account", Service: "user"})
    require.Empty(t, endpoints)
}

func TestWatchUsesProjectPrefixAndObservesAllServicesOfCurrentColor(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    _, err := client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    _, err = client.Discover(context.Background())
    require.NoError(t, err)
    require.NoError(t, client.Watch(context.Background()))

    user := testEndpoint("user")
    user.InstanceID = "user-id"
    order := testEndpoint("order")
    order.InstanceID = "order-id"
    userKey, err := buildInstanceKey(user)
    require.NoError(t, err)
    orderKey, err := buildInstanceKey(order)
    require.NoError(t, err)
    userValue, err := sonic.Marshal(user)
    require.NoError(t, err)
    orderValue, err := sonic.Marshal(order)
    require.NoError(t, err)
    require.Eventually(t, func() bool {
        if _, putErr := client.handler.cli.Put(context.Background(), userKey, string(userValue)); putErr != nil {
            return false
        }
        if _, putErr := client.handler.cli.Put(context.Background(), orderKey, string(orderValue)); putErr != nil {
            return false
        }
        userEndpoints, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "user",
        })
        orderEndpoints, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "order",
        })
        return len(userEndpoints) == 1 && len(orderEndpoints) == 1
    }, 5*time.Second, 50*time.Millisecond)

    wrongColor := testEndpoint("hidden")
    wrongColor.Color = "blue"
    putTestInstance(t, client.handler.cli, wrongColor, "hidden-id")
    require.Never(t, func() bool {
        hidden, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "hidden",
        })
        return len(hidden) != 0
    }, 500*time.Millisecond, 25*time.Millisecond)

    _, err = client.handler.cli.Delete(context.Background(), userKey)
    require.NoError(t, err)
    require.Eventually(t, func() bool {
        userEndpoints, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "user",
        })
        orderEndpoints, _ := client.handler.cache.endpointsFor(serviceKey{
            Company: "acme", Project: "account", Service: "order",
        })
        return len(userEndpoints) == 0 && len(orderEndpoints) == 1
    }, 5*time.Second, 25*time.Millisecond)
}
```

- [ ] **步骤 2：运行测试，确认旧列表解码逻辑失败**

运行：

```bash
go test ./registry/etcd -run 'Test(ApplyWatchEvent|WatchUsesProjectPrefix)' -count=1
```

预期：失败，因为旧 Watch 期望服务级 endpoint 列表，并会读取 DELETE 事件的 value。

- [ ] **步骤 3：实现 Watch 事件处理**

在 `discovery.go` 中添加：

```go
func (h *handler) applyWatchEvent(event *clientv3.Event) error {
    service, _, err := parseInstanceKey(string(event.Kv.Key))
    if err != nil {
        return err
    }
    switch event.Type {
    case clientv3.EventTypePut:
        var endpoint registry.Endpoint
        if err := sonic.Unmarshal(event.Kv.Value, &endpoint); err != nil {
            return err
        }
        h.cache.upsert(service, string(event.Kv.Key), endpoint)
    case clientv3.EventTypeDelete:
        h.cache.delete(service, string(event.Kv.Key))
    }
    return nil
}

func (h *handler) watch(ctx context.Context, additional []registry.DiscoveryScope) error {
    current, err := h.registeredEndpoint()
    if err != nil {
        return err
    }
    scopes, err := normalizeScopes(current, additional)
    if err != nil {
        return err
    }
    watchContext, cancel := context.WithCancel(context.Background())
    h.cancelFuncWatch = cancel
    for _, scope := range scopes {
        prefix, err := buildProjectPrefix(current, scope)
        if err != nil {
            cancel()
            return err
        }
        go h.watchPrefix(watchContext, prefix)
    }
    return nil
}

func (h *handler) watchPrefix(ctx context.Context, prefix string) {
    responses := h.cli.Watch(ctx, prefix, clientv3.WithPrefix())
    for response := range responses {
        if response.Err() != nil {
            return
        }
        for _, event := range response.Events {
            if err := h.applyWatchEvent(event); err != nil {
                return
            }
        }
    }
}
```

调用方 context、初始 revision 衔接、重复 Watch 和异步错误语义刻意保持不变，留给风险 2 和风险 3 处理。

- [ ] **步骤 4：连接并验证 Watch**

将 `Registry.Watch(ctx, additionalScopes...)` 连接到 `handler.watch`，然后运行：

```bash
gofmt -w registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/registry.go
go test -race ./registry/etcd -run 'Test(ApplyWatchEvent|WatchUsesProjectPrefix)' -count=1
```

预期：通过；DELETE 事件的 value 为空时仍能正确删除。

- [ ] **步骤 5：提交 Watch 适配**

```bash
git add registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/registry.go
git commit -m "feat(registry): watch instance-level keys"
```

### 任务 7：完成 ServiceTarget 实例选择并删除旧实现

**文件：**
- 修改：`registry/types.go`
- 修改：`registry/registry.go`
- 修改：`registry/etcd/handler.go`
- 修改：`registry/etcd/registry.go`
- 修改：`registry/etcd/discovery.go`
- 修改：`registry/etcd/discovery_test.go`
- 删除：`registry/etcd/helper.go`

- [ ] **步骤 1：编写预期失败的 ServiceTarget 和接口测试**

添加：

```go
func TestNormalizeServiceTargetDefaultsCurrentScope(t *testing.T) {
    current := testEndpoint("caller")
    service, err := normalizeServiceTarget(current, registry.ServiceTarget{Service: "user"})
    require.NoError(t, err)
    require.Equal(t, serviceKey{Company: "acme", Project: "account", Service: "user"}, service)
}

func TestNormalizeServiceTargetRejectsIncompleteOrEmptyTarget(t *testing.T) {
    current := testEndpoint("caller")
    cases := []registry.ServiceTarget{
        {},
        {Company: "other", Service: "user"},
        {Project: "ledger", Service: "user"},
    }
    for _, target := range cases {
        _, err := normalizeServiceTarget(current, target)
        require.ErrorIs(t, err, registry.ErrInvalidServiceTarget)
    }
}

func TestGetServiceSelectsFromDetachedCacheSlice(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client, err := NewRegistry(Config{Endpoints: endpoints, DialTimeout: 5 * time.Second})
    require.NoError(t, err)
    _, err = client.Register(context.Background(), testEndpoint("caller"))
    require.NoError(t, err)
    putTestInstance(t, client.handler.cli, testEndpoint("user"), "user-id")
    _, err = client.Discover(context.Background())
    require.NoError(t, err)

    selected, err := client.GetService(context.Background(), registry.ServiceTarget{Service: "user"})
    require.NoError(t, err)
    require.Equal(t, "user-id", selected.InstanceID)
}

func TestClosedClientRejectsDiscoveryOperations(t *testing.T) {
    endpoints := startEmbeddedEtcd(t)
    client := newTestRegistry(t, endpoints)
    require.NoError(t, client.Close(context.Background()))
    _, err := client.Discover(context.Background())
    require.ErrorIs(t, err, registry.ErrClientClosed)
    require.ErrorIs(t, client.Watch(context.Background()), registry.ErrClientClosed)
    _, err = client.GetService(context.Background(), registry.ServiceTarget{Service: "user"})
    require.ErrorIs(t, err, registry.ErrClientClosed)
}

var _ registry.Client = (*Registry)(nil)
```

- [ ] **步骤 2：运行测试，确认目标解析和切换尚未完成**

运行：

```bash
go test ./registry/... -run 'Test(NormalizeServiceTarget|GetService|ClosedClient)' -count=1
```

预期：失败，因为 GetService 仍使用旧 option，或者 `normalizeServiceTarget` 尚未实现；在所有签名一致前，接口断言也会失败。

- [ ] **步骤 3：实现目标归一化和实例选择**

添加：

```go
func normalizeServiceTarget(current registry.Endpoint, target registry.ServiceTarget) (serviceKey, error) {
    if target.Service == "" {
        return serviceKey{}, registry.ErrInvalidServiceTarget
    }
    if target.Company == "" && target.Project == "" {
        return serviceKey{Company: current.Company, Project: current.Project, Service: target.Service}, nil
    }
    if target.Company == "" || target.Project == "" {
        return serviceKey{}, registry.ErrInvalidServiceTarget
    }
    return serviceKey{Company: target.Company, Project: target.Project, Service: target.Service}, nil
}

func (h *handler) getService(ctx context.Context, target registry.ServiceTarget) (registry.Endpoint, error) {
    current, err := h.registeredEndpoint()
    if err != nil {
        return registry.Endpoint{}, err
    }
    service, err := normalizeServiceTarget(current, target)
    if err != nil {
        return registry.Endpoint{}, err
    }
    endpoints, loadBalancer := h.cache.endpointsFor(service)
    if len(endpoints) == 0 || loadBalancer == nil {
        return registry.Endpoint{}, registry.ErrServiceNotFound
    }
    selected := loadBalancer.Select(endpoints)
    if selected == nil {
        return registry.Endpoint{}, registry.ErrServiceNotFound
    }
    return cloneEndpoint(*selected), nil
}
```

`endpointsFor` 返回的本地 slice 必须与缓存分离，因为当前轮询负载均衡器会对输入进行排序。

- [ ] **步骤 4：完成公开 API 切换并删除旧状态**

在一次保持可编译的修改中完成以下全部操作：

- 将 `Registry.GetService` 改为接收 `registry.ServiceTarget`。
- 从 `registry/types.go` 删除 `ServiceOpt`、`ServiceOption`、`WithGetOptComProj`、`GetServiceOpt`、`GetServiceOption`、`WithGetCompany` 和 `WithGetProject`。
- 使用 `rg` 确认无引用后，从 `registry/registry.go` 删除废弃错误 `ErrEmptyService`、`ErrEmptyServices`、`ErrEmptyCompanyOrProject`、`ErrCurrentEndpointNil` 和 `ErrComProjEmpty`。
- 从 `handler` 删除 `currentEndpoint`、`endpoints`、`lock`、全局 `lease` 和全局 `leaseID`。
- 将 `createLoadBalancer` 从 `helper.go` 移到 `handler.go`。
- 删除 `helper.go` 及 `handler.go` 中已被替换的部分，以移除旧列表 marshal/unmarshal、GET-list、PUT-list、服务级 Watch 和基于 option 的 GetService 代码。
- 保留 `Endpoint.ID()`，因为它仍是公开 helper；但构造 etcd key 时不得调用它。
- 在 `registry/etcd/registry.go` 中添加 `var _ registry.Client = (*Registry)(nil)`。

- [ ] **步骤 5：运行聚焦测试并编译所有包**

运行：

```bash
gofmt -w registry/registry.go registry/types.go registry/etcd/handler.go registry/etcd/registry.go registry/etcd/discovery.go registry/etcd/discovery_test.go
go test -race ./registry/... -count=1
go test ./... -run '^$'
```

预期：Registry 测试通过且没有竞态；仓库中的每个包都能使用 breaking interface 成功编译。

- [ ] **步骤 6：提交最终 API 切换**

```bash
git add registry/registry.go registry/types.go registry/etcd/handler.go registry/etcd/registry.go registry/etcd/discovery.go registry/etcd/discovery_test.go registry/etcd/helper.go
git commit -m "refactor(registry): finalize instance-level client API"
```

### 任务 8：更新文档并运行完整验证矩阵

**文件：**
- 修改：`registry/README.md`
- 修改：`registry/etcd/README.md`

- [ ] **步骤 1：重写公开示例，使用 Register 返回的注册状态**

两份 README 都必须展示以下准确生命周期：

```go
registered, err := client.Register(ctx, registry.Endpoint{
    Env:      "prod",
    Cluster:  "china",
    Company:  "mycompany",
    Project:  "myproject",
    Service:  "user-service",
    Protocol: registry.ProtocolTypeHttp,
    Ip:       "192.168.1.100",
    Port:     8080,
})
if err != nil {
    log.Fatal(err)
}
log.Printf("registered instance %s", registered.InstanceID)
defer client.Deregister(ctx)

_, err = client.Discover(ctx, registry.DiscoveryScope{
    Company: "shared-company",
    Project: "shared-project",
})
if err != nil {
    log.Fatal(err)
}
if err := client.Watch(ctx); err != nil {
    log.Fatal(err)
}

endpoint, err := client.GetService(ctx, registry.ServiceTarget{Service: "order-service"})
```

文档必须说明：输入 `InstanceID` 必须为空；随机 UUID v4 由 Registry 生成；当前 scope 始终参与发现；Color 不可覆盖；key 不包含固定命名空间，也不包含 schema/API 路由版本。

- [ ] **步骤 2：删除所有旧 API 示例和术语**

运行：

```bash
rg -n 'ServiceOption|WithGetOptComProj|GetServiceOption|WithGetCompany|WithGetProject|Deregister\(ctx,|Discover\(ctx, \[\]|Watch\(ctx, \[\]' registry/README.md registry/etcd/README.md
```

预期：修改完成后没有匹配项。

- [ ] **步骤 3：运行格式化、测试、竞态测试和 vet**

运行：

```bash
gofmt -w registry/*.go registry/etcd/*.go
go test ./registry/... -count=1
go test -race ./registry/... -count=1
go vet ./registry/...
go test ./... -count=1
```

预期：所有命令均以 0 退出；Registry 集成测试在嵌入式 etcd 上通过；整个仓库保持测试通过。

- [ ] **步骤 4：检查最终 diff 中是否残留禁止的旧行为**

运行：

```bash
rg -n 'marshalEndpoints|unmarshalEndpoints|putEndpoints|getEndpoints|ServiceOption|GetServiceOption|currentEndpoint|endpoints\s+registry.CompanyRegistry' registry --glob '*.go'
git diff --check
git status --short
```

预期：旧实现搜索没有匹配项，`git diff --check` 以 0 退出，status 只列出预期的 Registry 源码、测试和文档变更。

- [ ] **步骤 5：提交文档**

```bash
git add registry/README.md registry/etcd/README.md
git commit -m "docs(registry): document instance-level registration"
```

- [ ] **步骤 6：记录最终验证证据**

运行：

```bash
git status --short
git log --oneline -8
```

预期：工作区干净，任务提交按执行顺序列出。
