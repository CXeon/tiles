# Registry/etcd 暂缓风险清单

- 记录日期：2026-07-13
- 最近更新：2026-08-03
- 状态：风险 2 已完成；风险 3–7 暂缓
- 当前优先级：风险 3——Watch 生命周期和错误传播

本文记录风险 2–7 的状态和代码证据。风险 1 已按独立 spec 完成；风险 2 的实现依据见 [Discover–Watch revision 衔接设计](specs/2026-07-17-registry-etcd-discover-watch-revision-design.md)。

## 风险 2：Discover–Watch revision 衔接缺失（已完成）

标准流程保持 `Register → Discover → Watch → GetService`。Discover 为每个 Company/Project scope 保存 Range 响应的 `Header.Revision + 1`，Watch 使用该 scope 的精确 revision 建立项目级监听，因此两次调用之间发生的 PUT/DELETE 不会永久丢失。

Watch 不负责初始化缓存；未完成对应 scope Discover 时返回 `ErrDiscoveryRequired`。compaction 后的自动重新 Discover、缓存处置、重试和错误暴露仍归风险 3，本次只保证不会静默降级为无 revision Watch。

## 风险 3：Watch 生命周期和错误传播不稳（高风险）

- Watch 使用 `context.Background()`，忽略调用方传入的 ctx。
- 重复调用 Watch 会覆盖单个 `cancelFuncWatch`，旧 watcher 可能泄漏。
- watcher 遇到 compaction、解析失败或其他后台错误时只会停止，调用方无法获知缓存已经停止更新。
- 风险 2 在起始 revision 已被 compact 时只停止 watcher；自动重新 Discover、缓存新鲜度策略、重建 watcher 和错误暴露仍由本风险处理。

实例级 DELETE 已能根据完整 key 删除缓存；Watch 的上下文、重复调用、错误传播、恢复和关闭语义仍在本风险中处理。

## 风险 4：注册/注销状态机不完整（中高风险）

- 已注册时返回 `ErrNotRegistered`，错误语义相反。
- 注销没有完整停止 KeepAlive、撤销 lease 和清理注册状态。
- 注销后客户端仍可能被视为已注册，无法安全注册新实例。

风险 1 会实现实例级 KV 所必需的最小注册状态：防止同一 Client 重复注册、保存当前注册信息、按 lease 所有权注销并清理状态。KeepAlive 异常后的恢复策略、状态暴露和更完整的生命周期语义在完成风险 1 后重新评估。

## 风险 5：Registry 与 RPC 设计未闭环（中风险）

- `rpc.Resolver` 要求 `Resolve(ctx, company, project, service, color)`。
- `registry.Client` 没有适配器实现该接口。
- 当前 `GetServiceOption` 只能覆盖 company/project，不能覆盖 color。
- `rpc/http` 已经把 color 传给 resolver。

风险 1 已确定 Registry 的发现和选址不能由调用方覆盖 Color，而要继承当前注册实例的 Color。后续讨论需要据此重新审视 `rpc.Resolver` 的 color 参数及 Registry 适配器边界。

## 风险 6：负载均衡修改共享缓存切片（中风险）

- `registry/round_robin.go` 对传入 endpoints 原地排序。
- `GetService` 在读锁下把缓存中的共享 slice 传给负载均衡器。
- 多个并发 GetService 可能排序同一个底层数组，产生数据竞争。

风险 1 会把缓存权威状态改成按实例 key 保存的 map，但负载均衡输入的快照复制、排序位置和并发安全仍需在本风险中单独确认。

## 风险 7：文档、协议和字段校验不一致（低到中风险）

- README 提到 HTTPS 与协议归一化，但 `registry/types.go` 只支持 HTTP。
- 当前归一化只补充默认 Color。
- Env、Cluster、Company、Project、Service、IP、Port 等进入 key 或连接信息的字段缺少完整校验。

风险 1 会定义新的版本化实例 key，并要求构成 key 的字段可安全编码；完整的字段必填规则、字符集、长度、IP/Port 校验、HTTPS 支持及文档同步在本风险中处理。
