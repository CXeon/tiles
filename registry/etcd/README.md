# Registry Etcd 实现

`github.com/CXeon/tiles/registry/etcd` 使用 etcd KV、事务和 lease 实现实例级服务注册与发现。

## 数据模型

每个服务实例拥有独立 KV：

```text
{env}/{cluster}/{company}/{project}/{protocol}/{color}/{service}/instances/{instanceID}
```

示例：

```text
prod/china/acme/account/http/clear/user/instances/550e8400-e29b-41d4-a716-446655440000
```

- value 是该实例的单个完整 `Endpoint` JSON，不是 Endpoint 列表。
- key 只绑定该实例自己的 lease。
- key 不包含固定 `/tiles/registry/` 命名空间。
- key 不包含 Registry schema 版本或 Gateway/API 路由版本。
- 所有动态路径段都独立进行 URL path segment 转义。

注册使用 etcd 事务实现“只创建、不覆盖”：

```text
IF Version(instanceKey) == 0
THEN PUT instanceKey = endpointJSON WITH leaseID
ELSE 不写入
```

因此不同实例并发注册不会互相覆盖；相同实例 key 只有一个注册成功。

## 配置

```go
type Config struct {
    Endpoints   []string
    Username    string
    Password    string
    DialTimeout time.Duration

    // 0 = RoundRobin，1 = Random，2 = WeightedRandom
    LoadBalancerStrategy uint8
}
```

## 注册与注销

```go
registered, err := client.Register(ctx, registry.Endpoint{
    Env:      "prod",
    Cluster:  "china",
    Company:  "acme",
    Project:  "account",
    Service:  "user-service",
    Protocol: registry.ProtocolTypeHttp,
    Ip:       "192.168.1.100",
    Port:     8080,
    Weight:   100,
})
if err != nil {
    log.Fatal(err)
}
log.Printf("registered instance %s", registered.InstanceID)

defer client.Deregister(ctx)
```

注册行为：

- 输入 InstanceID 必须为空；非空返回 `registry.ErrInvalidEndpoint`。
- Registry 使用 `uuid.NewRandom()` 生成 UUID v4。
- 每个 Client 当前只维护一个注册实例。
- 注册失败会清理已创建的 lease，不发布本地注册状态。
- 重复注册返回 `registry.ErrAlreadyRegistered`。

注销行为：

- `Deregister` 不接收 Endpoint，只使用内部注册状态。
- 删除前比较 key 当前绑定的 lease 是否仍为本 Client 的 lease。
- key 已不存在或已被其他 lease 接管时，不删除当前 key，并返回 `registry.ErrRegistrationOwnershipLost`。
- etcd 请求因 context 或网络错误无法确定结果时保留注册状态和 KeepAlive，调用方可以重试。
- Deregister 后允许重新 Register；新注册会创建新的缓存代次，旧代次的发现结果和 Watch 事件会被丢弃。

## 服务发现

```go
result, err := client.Discover(ctx)
```

`Discover()` 始终读取当前注册实例的 Company/Project，并读取该项目相同 Env、Cluster、Protocol、Color 下的全部服务。

追加其他项目：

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

追加 scope 不会替换或排除当前项目，重复 scope 会去重。任一 scope 读取或解析失败时，本次 Discover 不修改任何缓存；全部成功后，只替换本次查询 scope 的缓存快照。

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

## 获取服务实例

当前项目：

```go
endpoint, err := client.GetService(ctx, registry.ServiceTarget{
    Service: "order-service",
})
```

已发现的其他项目：

```go
endpoint, err := client.GetService(ctx, registry.ServiceTarget{
    Company: "payments",
    Project: "ledger",
    Service: "invoice-service",
})
```

Company 和 Project 必须同时为空或同时非空。GetService 从进程内缓存复制实例 slice 后调用负载均衡器，负载均衡器不会修改内部规范缓存。

## 进程内缓存

内部缓存的规范结构是：

```go
map[serviceKey]map[instanceKey]registry.Endpoint
```

- `serviceKey` 包含 Company、Project、Service。
- `instanceKey` 是完整、规范化的 etcd key。
- Env、Cluster、Protocol、Color 固定在当前 Client 的当前注册代次中。
- 每次成功 Register 都重置并切换缓存代次；Deregister 和 Close 使当前代次失效，异步返回的旧 Discover/Watch 更新不能污染新代次。
- discovery checkpoint 按 Company/Project scope 保存，并与对应 Discover 快照在同一缓存写锁内发布。
- `CompanyRegistry` 只是由缓存生成的返回快照，不作为内部规范状态。
- 返回值会复制 map、slice 和 `Endpoint.Extra`，调用方不能修改内部缓存。

## 完整示例

```go
package main

import (
    "context"
    "log"
    "time"

    "github.com/CXeon/tiles/registry"
    registryEtcd "github.com/CXeon/tiles/registry/etcd"
)

func main() {
    ctx := context.Background()
    client, err := registryEtcd.NewRegistry(registryEtcd.Config{
        Endpoints:            []string{"localhost:2379"},
        DialTimeout:          5 * time.Second,
        LoadBalancerStrategy: 0,
    })
    if err != nil {
        log.Fatal(err)
    }
    defer client.Close(ctx)

    registered, err := client.Register(ctx, registry.Endpoint{
        Env:      "prod",
        Cluster:  "china",
        Company:  "acme",
        Project:  "account",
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

    endpoint, err := client.GetService(ctx, registry.ServiceTarget{Service: "order-service"})
    if err != nil {
        log.Fatal(err)
    }
    log.Printf("selected %s:%d", endpoint.Ip, endpoint.Port)
}
```

## 测试

Registry etcd 测试使用嵌入式 etcd，无需预先启动外部服务：

```bash
go test ./registry/...
go test -race ./registry/...
go vet ./registry/...
```
