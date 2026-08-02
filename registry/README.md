# Registry（服务注册中心模块）

Registry 提供服务注册、发现、监听和负载均衡抽象。当前 etcd 实现采用“一个实例一个 KV、一个实例一个 lease”的数据模型，实例之间的注册、续租、过期和注销互不覆盖。

## Client 接口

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

调用顺序：

1. `Register` 建立当前 Client 的环境、集群、协议和 Color 隔离上下文。
2. `Discover` 拉取当前项目及追加项目的完整快照，填充进程内缓存，并保存每个 scope 的 Watch 起始 revision。
3. `Watch` 从对应 Discover 快照的下一条 revision 开始订阅相同作用域的实例变更。
4. `GetService` 从缓存中选择实例。
5. `Deregister` 注销当前 Client 自己注册的实例。
6. `Close` 停止后台任务并释放 etcd 资源。

同一 Client 在 Deregister 后可以重新 Register。每次成功注册都会建立新的内部缓存代次；旧发现结果和旧 Watch 事件不会进入新的 Env、Cluster、Protocol、Color 隔离上下文。

## Endpoint

```go
type Endpoint struct {
    InstanceID string
    Env        string
    Cluster    string
    Company    string
    Project    string
    Service    string
    Protocol   ProtocolType
    Color      string
    Ip         string
    Port       uint16
    Extra      map[string]string
    Weight     uint16
}
```

注册时的约束：

- 输入 `InstanceID` 必须为空。
- Registry 使用 `github.com/google/uuid.NewRandom()` 生成随机 UUID v4。
- `Register` 返回包含最终 InstanceID 和默认 Color 的 Endpoint 副本。
- Color 为空时归一化为 `clear`。
- 返回的 InstanceID 用于日志、监控和诊断，不是注销凭据；`Deregister` 使用 Client 内部注册状态。

## 发现作用域

```go
type DiscoveryScope struct {
    Company string
    Project string
}
```

- `Discover` 和 `Watch` 始终包含当前注册实例的 Company/Project。
- `additionalScopes` 只追加其他 Company/Project，重复项自动去重。
- Company 和 Project 必须同时非空。
- Env、Cluster、Protocol、Color 始终继承当前注册实例，调用方不能跨 Color 发现。
- 每个 scope 会发现该项目相同 Color 下的全部服务。
- `Watch` 请求的每个 scope 都必须在当前注册代次成功 `Discover`，否则返回 `ErrDiscoveryRequired`，且不会启动任何 watcher。
- `Discover {current, A, B}` 后可以只 `Watch {current, A}`；B 保持一次性快照，不接收增量。
- `Watch` 返回只表示后台 watcher 已启动，不保证缓存已经追平历史事件。

## 服务选择

```go
type ServiceTarget struct {
    Company string
    Project string
    Service string
}
```

- Service 必填。
- Company、Project 都为空时使用当前项目。
- Company、Project 必须同时为空或同时非空。
- `GetService` 使用创建 Client 时配置的负载均衡策略选择实例。

## 发现结果

```go
type CompanyRegistry map[string]ProjectRegistry
type ProjectRegistry map[string]ServiceRegistry
type ServiceRegistry map[string]EndpointsWithLoadBalancer

type EndpointsWithLoadBalancer struct {
    Endpoints    []Endpoint
    LoadBalancer LoadBalancer
}
```

`CompanyRegistry` 是进程内规范缓存生成的对外快照。缓存绑定当前注册代次；返回的 map、slice 和 `Endpoint.Extra` 不与内部缓存共享，调用方修改结果不会污染缓存。

## 快速开始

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

    endpoint, err := client.GetService(ctx, registry.ServiceTarget{Service: "order-service"})
    if err != nil {
        log.Fatal(err)
    }
    log.Printf("selected %s:%d", endpoint.Ip, endpoint.Port)
}
```

## 标准错误

| 错误 | 含义 |
|---|---|
| `ErrServiceNotFound` | 服务未在缓存中找到 |
| `ErrNotRegistered` | 操作需要成功注册后的当前隔离上下文 |
| `ErrInvalidEndpoint` | Endpoint 字段无效，或调用方提供了 InstanceID |
| `ErrAlreadyRegistered` | 同一 Client 已经注册 |
| `ErrInstanceIDConflict` | Registry 生成的实例 key 已存在 |
| `ErrRegistrationOwnershipLost` | 注销时 key 已不存在或不再属于当前 lease |
| `ErrInvalidDiscoveryScope` | 追加 scope 的 Company/Project 不完整 |
| `ErrDiscoveryRequired` | 当前注册代次尚未 Discover 全部 Watch scope |
| `ErrInvalidServiceTarget` | Service 为空，或 Company/Project 只提供一个 |
| `ErrClientClosed` | Client 已关闭 |

## Etcd 实现

包路径：`github.com/CXeon/tiles/registry/etcd`。配置、key 模型和生命周期细节参见 [etcd 实现文档](etcd/README.md)。
