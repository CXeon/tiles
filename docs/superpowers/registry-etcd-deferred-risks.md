# Registry/etcd 风险状态清单

- 记录日期：2026-07-13
- 最近更新：2026-08-03
- 状态：风险 2、6 已完成；风险 4、7 部分解决；风险 3、5 待解决
- 当前优先级：风险 3——Watch 生命周期和错误传播

本文记录风险 2–7 的当前状态和代码证据。风险 1 已按独立 spec 完成；风险 2 的实现依据见 [Discover–Watch revision 衔接设计](specs/2026-07-17-registry-etcd-discover-watch-revision-design.md)。当前建议处理顺序为风险 3、风险 4 的剩余项、风险 5、风险 7 的剩余项。

## 风险 2：Discover–Watch revision 衔接缺失（已完成）

标准流程保持 `Register → Discover → Watch → GetService`。Discover 为每个 Company/Project scope 保存 Range 响应的 `Header.Revision + 1`，Watch 使用该 scope 的精确 revision 建立项目级监听，因此两次调用之间发生的 PUT/DELETE 不会永久丢失。

Watch 不负责初始化缓存；未完成对应 scope Discover 时返回 `ErrDiscoveryRequired`。compaction 后的自动重新 Discover、缓存处置、重试和错误暴露仍归风险 3，本次只保证不会静默降级为无 revision Watch。

## 风险 3：Watch 生命周期和错误传播不稳（待解决，高风险）

- Watch 使用 `context.Background()`，忽略调用方传入的 ctx。
- 重复调用 Watch 会覆盖单个 `cancelFuncWatch`，旧 watcher 可能泄漏。
- watcher 遇到 compaction、解析失败或其他后台错误时只会停止，调用方无法获知缓存已经停止更新。
- 风险 2 在起始 revision 已被 compact 时只停止 watcher；自动重新 Discover、缓存新鲜度策略、重建 watcher 和错误暴露仍由本风险处理。

已解决部分：实例级 DELETE 已能根据完整 key 删除缓存；Watch 准备阶段也已与注册 generation 切换串行化，旧 generation 的 watcher 不会在新注册生命周期启动或污染新缓存。

剩余工作：定义 Watch 的 ctx、重复调用、取消和关闭语义；向调用方暴露后台错误及缓存新鲜度；为 compaction 和其他不可恢复错误设计重新 Discover、重建 watcher、退避及恢复流程。

## 风险 4：注册/注销状态机不完整（部分解决，中风险）

已解决部分：

- 重复 Register 返回 `ErrAlreadyRegistered`。
- Client 保存 endpoint、key、lease 和 generation；Deregister 按 lease 所有权删除 key，停止 KeepAlive、撤销 lease、清理注册状态和缓存。
- Deregister 后允许重新 Register，新注册使用新的 generation。

剩余工作：KeepAlive 响应通道异常关闭时，`consumeKeepAlive` 只退出 goroutine，不更新本地注册状态，也不对外暴露 lease/注册失效。需要定义失效检测、状态转换、恢复或重新注册策略，以及可观察的健康状态。

## 风险 5：Registry 与 RPC 设计未闭环（待解决，中风险）

- `rpc.Resolver` 要求 `Resolve(ctx, company, project, service, color)`。
- `registry.Client` 没有适配器实现该接口。
- `registry.ServiceTarget` 允许指定 company/project/service，但 Color 固定继承当前注册 Endpoint，不能由单次选址调用覆盖。
- `rpc/http` 已经把 color 传给 resolver。

剩余工作：明确 `rpc.Resolver` 的 color 参数是否保留，以及 Registry 到 RPC 的适配器应绑定单个注册 Client、按 Color 管理多个 Client，还是调整 Resolver 契约。当前不能直接把 `registry.Client` 当作 `rpc.Resolver` 使用。

## 风险 6：负载均衡修改共享缓存切片（已完成）

`registry.RoundRobinBalancer.Select` 仍会对传入 slice 原地排序，但 `endpointCache.endpointsFor` 已在读锁内从实例 map 构造新的 slice，并复制每个 Endpoint；锁释放后 `GetService` 才把该隔离副本交给负载均衡器。因此并发 GetService 不再共享被排序的底层数组，也不会修改缓存权威状态。

现有 `TestGetServiceSelectsFromDetachedCacheSlice` 覆盖隔离副本路径，Registry race 测试通过。该风险无需继续保留为待解决项。

## 风险 7：文档、协议和字段校验不一致（部分解决，低风险）

已解决部分：

- README 不再声明当前支持 HTTPS，代码和示例均以 HTTP 为现有协议。
- Protocol 会通过 `ProtocolType.Validate` 校验，空 Color 会归一化为 `clear`。
- Env、Cluster、Company、Project、Protocol、Color、Service 和 InstanceID 等 key segment 必须非空，并使用 `url.PathEscape` 编码。

剩余工作：注册仍未校验 IP 是否为空或格式有效、Port 是否为 0，以及文本字段的空白、长度等业务约束。HTTPS 是否需要支持属于后续能力决策；在决定支持前，文档不得宣称已支持。
