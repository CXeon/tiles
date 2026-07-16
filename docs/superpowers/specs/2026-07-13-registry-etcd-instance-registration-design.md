# Registry/etcd 实例级注册设计

- 日期：2026-07-13
- 模块：`github.com/CXeon/tiles/registry`
- 对应问题：风险 1——服务级 key、聚合 endpoints 和单 lease 导致实例生命周期互相覆盖
- 状态：已批准
- 兼容性：允许 breaking change；当前没有需要迁移的已部署 etcd 数据，不兼容旧 key、旧 value 和旧 Registry API

## 1. 目标

将 etcd 注册模型从“一个服务一个 KV，value 是 endpoint 列表”改为“一个实例一个 KV，value 是单个 Endpoint”，使注册、续租、过期和注销只影响对应实例。

本次同时收敛依赖该模型的公开 API：

- Registry 在 Register 时始终生成 InstanceID，并把最终 Endpoint 返回给业务方。
- Registry 内部持有注册状态；Deregister 不再要求业务方重传 Endpoint。
- Discover 和 Watch 以项目作用域工作，始终包含当前项目，并可追加跨 company/project 作用域。
- Color 是强隔离维度，调用方不能在发现 API 中覆盖。
- 进程内规范缓存以单实例 key 保存状态，避免对共享 endpoint slice 做读改写。

## 2. 根因

当前 key：

```text
{env}/{cluster}/{company}/{project}/{protocol}/{service}@{color}
```

当前 value 是整个服务的 `[]Endpoint`，每次 PUT 又把该服务 key 绑定到当前 Handler 的 lease。etcd 的 lease 属于整个 KV，不能分别管理 value 内的多个实例，因此：

- 后注册实例会把整个服务 key 改绑到自己的 lease。
- 非 key 所有者的 lease 过期不会清理它在列表中的 endpoint。
- key 所有者的 lease 过期会删除整个服务，包括仍存活的其他实例。
- 并发注册或注销执行“GET 列表 → 修改 → PUT 列表”，最后写入者会覆盖其他并发更新。
- 已存在的 InstanceID 不执行 PUT，新建 lease 实际没有绑定任何 key。

CAS 只能避免聚合列表的丢更新，不能解决“一条 KV 只能绑定一个 lease”的生命周期冲突，因此必须改变数据模型。

## 3. Etcd 数据模型

### 3.1 Key 布局

采用不带固定命名空间和 schema 版本的层级：

```text
{env}/{cluster}/{company}/{project}/{protocol}/{color}/{service}/instances/{instanceID}
```

例如：

```text
prod/china/acme/account/http/clear/user/instances/550e8400-e29b-41d4-a716-446655440000
```

设计约束：

- 每个实例拥有独立 key。
- value 是该 key 对应的单个完整 `Endpoint` JSON。
- key 只绑定该实例自己的 lease。
- Color 位于 Service 前面，使同项目、同协议、同 Color 的全部服务构成连续前缀。
- 所有动态路径段都必须由统一 helper 使用 `url.PathEscape` 独立编码；解析时对单个路径段使用 `url.PathUnescape`。业务代码不得直接拼接 key。
- Env、Cluster、Company、Project、Protocol、Color、Service、InstanceID 是非空的 key 必需字段。更完整的字段格式、长度、IP/Port 和协议校验留到风险 7。
- 当前没有需要区分的旧数据，本 spec 不引入 Registry schema 版本。未来出现不兼容数据模型时，再单独设计版本前缀和迁移策略。
- Gateway/API 路由版本不属于 Registry schema，也不是本 key 的隔离维度。

### 3.2 前缀

当前项目的发现前缀：

```text
{env}/{cluster}/{company}/{project}/{protocol}/{color}/
```

单个服务的实例前缀：

```text
{env}/{cluster}/{company}/{project}/{protocol}/{color}/{service}/instances/
```

所有前缀都以 `/` 结尾，避免相似字段值发生前缀串扰。

## 4. InstanceID

`InstanceID` 表示一次可独立租约管理的注册生命周期身份。

- 调用方传入的 `Endpoint.InstanceID` 必须为空；非空时 Register 返回 `ErrInvalidEndpoint`，不得静默覆盖。
- Registry 在每次 Register 阶段调用 `github.com/google/uuid.NewRandom()` 生成随机 UUID v4；生成失败时 Register 返回错误且不创建 lease。
- Registry 校验生成的 InstanceID 非空并将其编码到 key。
- 不再使用包含路径分隔符的 `Endpoint.ID()` fallback 作为 etcd 实例 key。
- 同一 Client 成功注册后重复调用 Register，返回 `ErrAlreadyRegistered`。
- 如果生成的完整实例 key 已存在，返回 `ErrInstanceIDConflict`。
- 当前不支持自动接管，也不提供 `WithTakeover`。

UUID v4 只标识本次注册生命周期。进程重启会生成新 UUID，旧实例可能在 lease TTL 内短暂保留，这是正常的最终收敛。

## 5. 公开 API

### 5.1 Client

接口调整为：

```go
type Client interface {
    Register(ctx context.Context, endpoint Endpoint) (Endpoint, error)
    Deregister(ctx context.Context) error

    Discover(
        ctx context.Context,
        additionalScopes ...DiscoveryScope,
    ) (CompanyRegistry, error)

    Watch(
        ctx context.Context,
        additionalScopes ...DiscoveryScope,
    ) error

    GetService(ctx context.Context, target ServiceTarget) (Endpoint, error)
    Close(ctx context.Context) error
}
```

Register 接受 Endpoint 值并返回归一化后的 Endpoint，避免通过修改指针入参产生隐式输出。输入 Endpoint 的 InstanceID 必须为空；返回值包含 Registry 生成的 InstanceID，可用于业务日志、监控和诊断；它只是副本，不是注销凭据。

### 5.2 DiscoveryScope

```go
type DiscoveryScope struct {
    Company string
    Project string
}
```

语义：

- Discover 和 Watch 始终包含当前注册实例的 company/project。
- `additionalScopes` 只追加其他 company/project，不能替换或排除当前项目。
- 每个追加 scope 的 Company、Project 必须同时非空。
- 当前 scope、重复 scope 自动去重。
- Env、Cluster、Protocol、Color 永远继承当前注册实例。
- 一个 scope 发现该项目相同 Color 下的全部服务。
- 调用 Discover、Watch 前必须先成功 Register，以建立当前隔离上下文。

Color 不出现在 `DiscoveryScope` 中，调用方无法跨 Color 发现服务。

### 5.3 ServiceTarget

```go
type ServiceTarget struct {
    Company string
    Project string
    Service string
}
```

GetService 使用它定位具体服务：

- Service 必填。
- Company、Project 都为空时使用当前项目。
- Company、Project 必须同时为空或同时非空。
- Env、Cluster、Protocol、Color 继承当前注册实例。
- Color 不对调用方开放。

删除现有 `ServiceOpt`、`ServiceOption`、`WithGetOptComProj`、`GetServiceOpt`、`GetServiceOption`、`WithGetCompany` 和 `WithGetProject`，避免服务列表与项目列表形成笛卡尔积。

## 6. 注册流程

Handler 内部维护受互斥锁保护的注册状态：

```go
type registrationState struct {
    endpoint Endpoint
    key      string
    leaseID  clientv3.LeaseID
    lease    clientv3.Lease
    cancel   context.CancelFunc
}

type handler struct {
    // 其他字段省略
    registrationMu sync.Mutex
    registration   *registrationState
    closed         bool
}
```

Register、Deregister 和 Close 是低频生命周期操作，使用 `registrationMu` 串行执行完整状态转换；网络请求期间也保持该锁，以换取简单、确定的单 Client 状态语义。KeepAlive goroutine 不持有该锁。

Register 按以下顺序执行：

1. 获取 `registrationMu` 并保持到 Register 返回；已关闭 Client 返回 `ErrClientClosed`，`registration != nil` 返回 `ErrAlreadyRegistered`。
2. 校验输入 Endpoint 的 InstanceID 为空；复制并归一化 Endpoint；补默认 Color；使用 `github.com/google/uuid.NewRandom()` 生成随机 UUID v4。UUID 生成失败时直接返回，且不创建 lease。
3. 校验构造实例 key 所需的字段，生成规范 key 和单 Endpoint JSON。
4. 创建 lease。
5. 使用单个 etcd 事务注册：

   ```text
   IF Version(instanceKey) == 0
   THEN PUT instanceKey = endpointJSON WITH leaseID
   ELSE 不写入
   ```

6. 事务未写入表示实例身份冲突：撤销新 lease，返回 `ErrInstanceIDConflict`。
7. 同步调用 `lease.KeepAlive` 取得响应 channel；成功后保存 `registrationState`，再启动 goroutine 持续消费响应。
8. 返回内部 Endpoint 的副本。

注册过程不执行“先 GET 再 PUT”，因此不同 InstanceID 的并发注册互不覆盖，相同 InstanceID 的冲突判断也是原子的。

任何失败都不能留下非空的 `registration`。如果成功写入后启动 KeepAlive 失败，Register 必须尝试撤销 lease，并且不能发布成功的本地注册状态。

## 7. 注销流程

Deregister 不接收 Endpoint，只使用内部 `registrationState`：

1. 获取 `registrationMu` 并保持到 Deregister 返回；已关闭 Client 返回 `ErrClientClosed`，`registration == nil` 返回 `ErrNotRegistered`。
2. 使用 etcd 事务验证 key 仍属于当前 lease：

   ```text
   IF LeaseValue(instanceKey) == registrationState.leaseID
   THEN DELETE instanceKey
   ELSE 不删除
   ```

3. 删除成功后停止 KeepAlive、撤销 lease、关闭 lease handle，并将 `registration` 置空。
4. 如果 key 已不存在或已不属于当前 lease，不得删除现有 key；清理本地租约资源，将 `registration` 置空，并返回 `ErrRegistrationOwnershipLost`。
5. 如果 etcd 请求因 ctx 或网络错误未能确定结果，不停止 KeepAlive，保留完整 `registration` 供调用方重试，不把失败伪装成成功注销。

lease 所有权比较是防御性约束。即使 InstanceID 由 Registry 生成且注册事务拒绝冲突，它仍能防止 UUID 碰撞、异常重连、人工修改或未来扩展误删其他注册。

## 8. Discover、Watch 与缓存

### 8.1 Discover

Discover 将当前 scope 与 `additionalScopes` 归一化、去重，并对每个项目级同色前缀执行一次 `WithPrefix()` Range。

每个 KV 解码为一个 Endpoint，再按 company/project/service 组织为现有 `CompanyRegistry` 返回值。风险 1 保留该返回类型，避免同时扩展外部结果模型。

Discover 先在局部变量中完成所有 scope 的读取和解码；任一 scope 失败时不修改缓存。全部成功后，才以每个已查询 scope 的结果替换该 scope 对应的缓存快照，并返回不共享内部 map/slice 的结果副本。

### 8.2 Watch

Watch 改为按项目级同色前缀监听，并使用 `WithPrefix()`：

- PUT：根据完整 key 新增或替换单个 Endpoint。
- DELETE：根据完整实例 key 删除缓存，不读取 Delete 事件的 value。

风险 1 只负责使 Watch 适配实例级 KV 和项目作用域。Watch 的初始快照、revision 衔接、调用方 ctx、重复调用、错误传播和关闭语义属于风险 2、3，本 spec 不提前决定。

### 8.3 进程内规范缓存

etcd 是注册数据源。Handler 在进程内使用以下结构作为缓存的规范存储形态：

```go
map[serviceKey]map[instanceKey]Endpoint
```

内部 key 明确定义为：

```go
type serviceKey struct {
    Company string
    Project string
    Service string
}
```

env、cluster、protocol、color 由当前 Client 的当前注册生命周期隔离上下文固定；`instanceKey` 使用完整、规范化的 etcd key 字符串。

缓存同时绑定内部注册代次。每次成功 Register 都创建新代次并重置缓存；Deregister 和 Close 使当前代次失效。Discover、Watch 和 GetService 只能读写其启动时所属的代次，因此旧 Discover 的延迟响应或旧 Watch 的后续事件不能进入新的 Env、Cluster、Protocol、Color 隔离上下文。

现有 `CompanyRegistry` 不再作为 Handler 的内部缓存形态。它是从上述规范缓存快照生成的对外发现结果视图；负载均衡输入同样从快照生成。

约束：

- PUT 只更新一个 instanceKey。
- DELETE 只删除一个 instanceKey。
- Discover 返回值和负载均衡输入由缓存快照生成，不能向调用方暴露可修改的内部 map/slice。
- 负载均衡器修改输入 slice 的并发问题仍由风险 6 单独处理；风险 1 不依赖共享 slice 保存规范状态。

## 9. 错误语义

新增或修正以下错误：

```go
ErrAlreadyRegistered
ErrNotRegistered
ErrInvalidEndpoint
ErrInstanceIDConflict
ErrRegistrationOwnershipLost
ErrInvalidDiscoveryScope
ErrInvalidServiceTarget
ErrClientClosed
```

- `ErrAlreadyRegistered`：同一 Client 已注册或正在注册。
- `ErrNotRegistered`：Deregister、Discover、Watch 或 GetService 缺少当前注册上下文。
- `ErrInvalidEndpoint`：Endpoint 为空、字段无效，或调用方传入了非空 InstanceID。
- `ErrInstanceIDConflict`：Registry 生成的实例 key 已存在；可能由 UUID 碰撞或外部异常写入导致。
- `ErrRegistrationOwnershipLost`：注销时 key 已不存在或不再属于当前 lease。
- `ErrInvalidDiscoveryScope`：追加 scope 的 company/project 不完整。
- `ErrInvalidServiceTarget`：service 为空，或 company/project 只指定一个。
- `ErrClientClosed`：对已经关闭的 Client 执行生命周期或发现操作。

## 10. 并发与资源清理

- 注册状态使用独立 mutex 保护，不与服务缓存锁混用。
- 同一 Client 的 Register、Deregister、Close 使用该 mutex 串行执行完整状态转换。
- 可以在持锁期间执行一次性的 etcd 生命周期请求，但不在持锁期间等待长期运行的 KeepAlive goroutine。
- Register 任一步骤失败都要清理该步骤已经创建的 lease 资源。
- Close 使用内部注册状态执行尽力而为的停止续租和 lease 清理，然后关闭 etcd client。
- 更完整的 KeepAlive 丢失后的状态恢复和可观测性留在风险 4。

## 11. 测试要求

至少覆盖：

1. InstanceID 为空时生成有效 UUID v4，Register 返回包含该 ID 的最终 Endpoint。
2. 调用方提供非空 InstanceID 时返回 `ErrInvalidEndpoint`，且不创建 lease 或写入 KV。
3. 两个 Client 注册同一服务时生成不同 InstanceID，etcd 中存在两个独立 KV。
4. 一个实例 lease 过期或被撤销，只删除该实例 key。
5. 并发注册生成不同 InstanceID 时不丢失更新。
6. 使用内部可控 UUID 生成器或直接测试注册事务，验证相同实例 key 的并发注册只有一个成功，另一个得到 `ErrInstanceIDConflict`；可控生成器不得暴露为公开 API。
7. 同一 Client 重复 Register 得到 `ErrAlreadyRegistered`。
8. Deregister 只删除当前 lease 拥有的 key，并清空本地状态。
9. 旧 lease 不能删除已经归属其他 lease 的 key。
10. 当前 scope 始终存在，additionalScopes 只追加且会去重。
11. Discover 按项目级同色前缀读取全部服务，不返回其他 Color。
12. Watch 的 PUT/DELETE 分别只增删一个实例，并且 Delete 不依赖 event value。
13. ServiceTarget 默认当前 company/project，并拒绝不完整的跨项目目标。
14. 缓存和 Discover 返回值不暴露内部可变集合。
15. Deregister 后以不同隔离上下文重新 Register 时不返回旧缓存，旧 Watch 事件也不能写入新注册代次。

需要优先使用可重复的 etcd 集成测试验证 lease 与事务行为；纯 helper、归一化和缓存逻辑使用单元测试。

## 12. Breaking changes

- 旧服务级 key 和 endpoints 列表 value 不再读取。
- Register 拒绝调用方传入 InstanceID，改由 Registry 生成随机 UUID v4，并返回归一化 Endpoint。
- Deregister 不再接收 Endpoint。
- Discover、Watch 不再接收服务列表和 ServiceOption，而是隐式包含当前 scope 并接受 additionalScopes。
- GetService 改为接收 ServiceTarget。
- 删除旧 ServiceOption 与 GetServiceOption 系列 API。

调用方必须与本次修改同步升级；本项目不提供双写、双读或旧 key 数据迁移。

## 13. 不在本 spec 范围内

- Watch 初始快照与 revision 无缝衔接（风险 2）。
- Watch 上下文、重复调用、后台错误和完整关闭语义（风险 3）。
- KeepAlive 丢失后的自动恢复或重新注册策略（风险 4）。
- Registry 到 `rpc.Resolver` 的适配及 color 参数闭环（风险 5）。
- 负载均衡器自身的并发安全重构（风险 6）。
- HTTPS、完整字段格式/长度、IP/Port 及文档一致性（风险 7）。
- 旧服务级 key/value 兼容和数据迁移。
- Registry schema 版本机制；未来出现不兼容数据模型时单独设计。
- Gateway/API 路由版本管理。
- 强制接管、fencing token 或一个 Client 同时注册多个实例。
