# Registry/etcd Discover–Watch revision 衔接设计

- 日期：2026-07-17
- 模块：`github.com/CXeon/tiles/registry/etcd`
- 对应问题：风险 2——Discover 快照与 Watch 增量事件之间可能存在永久丢失的 revision 窗口
- 状态：待审阅
- 兼容性：保留现有 `registry.Client` 方法签名；新增一个标准错误，并收紧 `Watch` 的前置条件

## 1. 决策摘要

Registry 保留 `Discover` 和 `Watch` 两个职责独立的 API，并明确标准调用顺序：

```text
Register → Discover → Watch → GetService
```

- `Discover` 负责读取当前完整快照并初始化进程内缓存。
- `Watch` 不重复读取初始快照，只负责接收 Discover 快照之后的增量事件。
- 每个项目 scope 的 Discover 响应都保存自己的 `response.Header.Revision + 1`。
- Watch 对每个 scope 使用 `clientv3.WithRev(nextRevision)`，补收 Discover 与 Watch 之间已经发生的事件。
- Watch 请求的每个 scope 都必须已在当前注册代次成功 Discover；否则返回明确错误，并且不启动任何 watcher。

因此，本设计不再把“Watch 不初始化缓存”本身视为缺陷。风险 2 的准确问题是：**Discover 已读到 revision `R` 的快照，但当前 Watch 没有从 `R+1` 接续，可能永久漏掉两次调用之间的 PUT 或 DELETE。**

## 2. 背景与根因

当前 Discover 对每个规范化 scope 执行一次项目级前缀 Range：

```go
response, err := h.cli.Get(ctx, prefix, clientv3.WithPrefix())
```

Range 响应的 `Header.Revision` 表示生成该快照时 etcd KV 存储的全局 revision。当前实现只消费 `response.Kvs`，没有保存这个 revision。

当前 Watch 随后执行：

```go
h.cli.Watch(ctx, prefix, clientv3.WithPrefix())
```

未指定起始 revision 时，etcd 只保证发送 watcher 建立之后的事件。假设：

```text
revision 100：Discover 返回包含实例 A 的快照
revision 101：实例 A 被删除
revision 102：实例 B 被创建
revision 103：未指定 revision 的 Watch 才在服务端建立
```

本地缓存会继续保留 A、缺少 B。因为实例使用每次注册生成的新 InstanceID，A 的旧 key 后续通常不会再发生事件；其他实例的事件也不会清理 A，所以缓存可能永久错误。

etcd Watch 的 `start_revision` 是包含式起点。Discover 在 revision `R` 返回的快照已经覆盖所有 `<= R` 的状态，因此 Watch 必须从 `R+1` 开始：

```text
Discover 快照：(-∞, R]
Watch 增量：[R+1, +∞)
```

参考：[etcd v3.6 API — Revisions and Watch API](https://etcd.io/docs/v3.6/learning/api/)。

## 3. 目标

本次设计必须做到：

1. 保持 Discover 负责快照、Watch 负责增量的职责边界。
2. 消除标准 `Discover → Watch` 流程中的永久事件丢失窗口。
3. 支持当前项目和任意追加 company/project scope；每个 scope 独立记录自己的 revision。
4. Watch 启动前验证全部请求 scope 都已有当前注册代次的成功 Discover 游标。
5. 快照和对应 revision 游标原子发布，失败的 Discover 不得留下可用游标。
6. Register、Deregister、Close 和重新 Register 时沿用现有 generation 隔离，旧游标不能被新注册生命周期使用。
7. 明确 revision 已被 compact 时必须重新读取快照，不能猜测新的起始 revision 或静默降级为“从当前开始”。
8. 更新 README 和风险清单，使标准调用顺序、scope 对齐规则和剩余限制与实现一致。

## 4. 非目标

以下问题继续属于风险 3 或后续独立设计，本次不提前决定：

- Watch 是否使用调用方传入的 ctx，及 ctx 取消后的语义。
- 重复调用 Watch 时是拒绝、替换还是合并已有 watcher。
- 单个 `cancelFuncWatch` 被覆盖和旧 watcher 泄漏问题。
- 普通网络断开、解析失败和 etcd Watch 错误的重试、退避及对外传播。
- Watch 返回时是否已经追平所有历史事件的 readiness 保证。
- Watch 运行期间再次调用 Discover 的并发覆盖和周期性全量校准策略。
- 将 Discover 和 Watch 合并成新的公开 API。

本设计保证符合条件的历史事件不会永久丢失，但不保证 `Watch` 方法返回的瞬间缓存已经追平到 etcd 的最新 revision。后台 watcher 仍可能需要短暂时间补放历史事件。

## 5. 术语与不变量

### 5.1 Scope identity

Discovery scope 的公开身份仍是：

```go
type DiscoveryScope struct {
    Company string
    Project string
}
```

Env、Cluster、Protocol 和 Color 由当前注册 Endpoint 和注册 generation 固定。因此，在同一个 generation 内，`Company + Project` 足以标识一个项目级 Watch scope；跨 generation 的同名 scope 不是同一个游标所有者。

### 5.2 Next revision

内部直接保存下一条需要消费的 revision，而不是保存快照 revision 后在多个调用点重复执行 `+1`：

```go
type watchCursor struct {
    nextRevision int64
}
```

若某个 scope 的 Range 响应 revision 是 `R`，则保存：

```text
nextRevision = R + 1
```

游标不对外暴露，也不持久化到 etcd 或本地磁盘。进程重启后必须重新 Register 和 Discover。

### 5.3 核心不变量

对任一当前 generation 的 scope：

1. 缓存快照与 `nextRevision` 必须来自同一次成功的 Discover Range。
2. 对外可见的游标意味着对应快照已经成功发布到缓存。
3. 没有游标时，不得为该 scope 启动无 revision 的 Watch。
4. Watch 必须使用游标中的精确 revision，不得替换为 0、当前 revision 或其他猜测值。
5. generation 变化时，缓存、游标和旧 Watch 事件必须一起失效。

## 6. 状态模型

revision 游标属于发现缓存的一部分，而不是注册状态或 watcher 生命周期状态。原因是缓存快照与游标必须在同一临界区原子提交，避免出现“新游标 + 旧缓存”或“新缓存 + 旧游标”。

`endpointCache` 增加按 scope 保存的游标：

```go
type scopeKey struct {
    Company string
    Project string
}

type endpointCache struct {
    mu            sync.RWMutex
    generation    uint64
    instances     map[serviceKey]map[string]registry.Endpoint
    loadBalancers map[serviceKey]registry.LoadBalancer
    watchCursors  map[scopeKey]watchCursor
    // 其他字段省略
}
```

约束：

- `reset(generation)` 同时清空 instances、load balancers 和 watch cursors。
- 成功 Register 建立新 generation 后，必须先 Discover 才能 Watch。
- Deregister 和 Close 将 generation 重置为 0，并清空全部游标。
- Discover 只更新本次查询 scope 的快照和游标；没有参与本次 Discover 的旧 scope 保持不变。
- Watch 读取游标时必须同时校验 generation。

## 7. Discover 流程

Discover 保持当前“全部读取成功后再提交”的事务式本地语义，并扩展为同时提交 revision 游标。

步骤如下：

1. 读取当前注册 Endpoint 和 generation。
2. 将当前项目与 `additionalScopes` 归一化、去重。
3. 在局部变量中为每个 scope 构造项目级 prefix。
4. 对每个 prefix 执行线性一致的 `Get(..., WithPrefix())`；本设计不添加 `WithSerializable()`。
5. 解码该响应中的所有实例，并记录该 scope 的：

   ```text
   nextRevision = response.Header.Revision + 1
   ```

6. 任一 scope 的 Get、key 解析或 value 解码失败时，返回错误；不得修改任何缓存或游标。
7. 全部 scope 成功后，在 `endpointCache` 的同一写锁内：
   - 再次校验 generation；
   - 替换本次查询 scope 的实例快照；
   - 更新这些 scope 的 watch cursor；
   - 构造并返回 `CompanyRegistry` 快照。
8. 如果 generation 已变化，返回 `registry.ErrNotRegistered`，局部快照和游标全部丢弃。

多个 scope 当前由多次 Range 分别读取，因此它们可以得到不同 revision：

```text
acme/account     nextRevision = 101
payments/ledger nextRevision = 106
```

这不影响无缝衔接。每个 scope 只需从自己的快照 revision 之后继续。此设计不要求多个项目构成同一全局时点的原子快照；若未来需要该语义，应另行设计使用同一 etcd Txn revision 的多 Range 快照。

## 8. Watch 流程

Watch 不读取初始快照，步骤如下：

1. 读取当前注册 Endpoint 和 generation。
2. 将当前项目与 `additionalScopes` 归一化、去重。
3. 在缓存读锁下，为所有请求 scope 读取当前 generation 的 watch cursor。
4. 如果任一 scope 没有游标，返回新增错误：

   ```go
   var ErrDiscoveryRequired = errors.New("discover required before watch")
   ```

   此检查是全有或全无的：不得为已发现的部分 scope 启动 watcher 后，再因另一个 scope 缺少游标而返回错误。
5. 为每个 scope 构造不可变的启动参数：prefix、generation、nextRevision。
6. 继续使用项目级 prefix，并添加精确的起始 revision：

   ```go
   h.cli.Watch(
       watchContext,
       prefix,
       clientv3.WithPrefix(),
       clientv3.WithRev(nextRevision),
   )
   ```

7. PUT 和 DELETE 继续复用当前实例级 key 事件处理，并通过 generation 防止旧 Watch 污染新注册生命周期。

### 8.1 Scope 对齐规则

Watch 的每个请求 scope 必须已被成功 Discover，但不要求两次调用的 scope 集合完全相等：

- Discover `{current, A, B}` 后 Watch `{current, A}`：允许；B 保持一次性快照，不接收增量。
- Discover `{current}` 后 Watch `{current, A}`：拒绝；任何 watcher 都不启动。
- Discover `{current, A}` 后 Watch `{current, A}`：推荐的常规用法。

调用方若希望追加项目持续更新，必须把同一个 `DiscoveryScope` 同时传给 Discover 和 Watch。README 示例必须展示这一点。

## 9. Compaction

etcd 只在 compaction 保留窗口内提供历史事件。如果 Watch 的 `nextRevision` 已被 compact，etcd 会取消该 watcher，并返回 `CompactRevision`/compacted 错误。

此时必须遵守以下规则：

1. 不得去掉 `WithRev` 后从当前时点继续，因为这会重新引入无法检测的事件缺口。
2. 在当前 generation 下原子删除受影响 scope 的旧游标；缓存快照可以保留供诊断或短暂读取，但不能再据此建立 Watch。
3. 必须重新对该 scope 执行完整 Discover，取得新快照及新的 `Header.Revision + 1`，再建立 Watch。
4. 新快照、游标和重启的 watcher 仍必须绑定原 generation；generation 已变化时直接丢弃恢复结果。

compaction 通知发生在后台 Watch response 中。自动恢复的循环、失败重试、退避、取消和最终错误暴露与风险 3 的 watcher 生命周期强相关，因此本次实现只需：

- 识别 compacted response；
- 使对应 watcher 停止，绝不静默降级为无 revision Watch；
- 按 generation 原子失效对应 scope 的旧游标，使再次调用 Watch 返回 `ErrDiscoveryRequired`；
- 保留清晰的内部恢复入口，供风险 3 的实现完成“重新 Discover → 重新 Watch”。

在风险 3 完成前，README 必须把 compaction 后需要重新 Discover/Watch 记录为限制。本 spec 不把 compaction 自动恢复宣称为风险 2 的完成条件。

## 10. 并发与代次隔离

### 10.1 Discover 提交与 Watch 读取

Discover 在缓存写锁内同时发布快照和游标。Watch 在缓存读锁内一次性复制所有请求 scope 的游标，因此只可能看到：

- Discover 提交前的完整状态；或
- Discover 提交后的完整状态。

Watch 不会看到只提交了一部分 scope 的中间状态。

### 10.2 重新注册

成功 Register 会创建新 generation 并重置缓存。旧 generation 的：

- Discover 延迟响应不能提交快照或游标；
- Watch 请求参数不能从新 generation 读取；
- PUT/DELETE 事件不能更新新缓存。

因此，Deregister 后重新 Register 必须再次 Discover，不能复用上一次注册生命周期的 revision。

### 10.3 重复 Discover/Watch

本设计只保证标准启动流程中的一次 `Discover → Watch` 衔接。Watch 运行时再次 Discover 可能用较旧快照覆盖已经应用的较新 Watch 事件；重复 Watch 也可能产生 watcher 覆盖和泄漏。这些行为继续由风险 3 统一定义，本次不得把它们描述为安全操作。

## 11. 错误语义

新增公开标准错误：

```go
ErrDiscoveryRequired = errors.New("discover required before watch")
```

使用规则：

- 已 Register、但当前 generation 的任一 Watch scope 没有成功 Discover 游标时返回该错误。
- 未 Register 时仍返回 `ErrNotRegistered`。
- Client 已关闭时仍返回 `ErrClientClosed`。
- scope 参数不完整时仍返回 `ErrInvalidDiscoveryScope`。
- Watch 前置检查失败时不得启动任何 watcher。
- Discover 网络、解析或 generation 失败时不发布新的游标。

compacted response 是 Watch 建立后的后台错误，不映射为 `ErrDiscoveryRequired`。它的最终对外错误形式留给风险 3。

## 12. 文档更新

实现本 spec 时同步更新：

1. `registry/README.md`：把标准调用顺序明确为 Register、Discover、Watch、GetService。
2. `registry/etcd/README.md`：说明 Watch 不初始化缓存，而是从 Discover 保存的 revision 接续。
3. 追加 scope 示例必须在 Discover 和 Watch 中传入相同 scope：

   ```go
   scopes := []registry.DiscoveryScope{
       {Company: "payments", Project: "ledger"},
   }
   _, err := client.Discover(ctx, scopes...)
   if err != nil {
       return err
   }
   if err := client.Watch(ctx, scopes...); err != nil {
       return err
   }
   ```

4. 记录 `ErrDiscoveryRequired`、按 scope 保存 revision、compaction 限制，以及 Watch 返回时不保证已经追平历史事件。
5. `docs/superpowers/registry-etcd-deferred-risks.md`：把风险 2 的问题陈述更新为 revision 衔接，并链接本 spec；不要继续声称 Watch 必须自行初始化缓存。

## 13. 测试要求

至少覆盖以下测试：

1. Discover 保存每个 scope 的 `Header.Revision + 1`。
2. 在 Discover 返回后、Watch 建立前删除已有实例，Watch 能补收 DELETE 并清除缓存。
3. 在 Discover 返回后、Watch 建立前创建新实例，Watch 能补收 PUT 并加入缓存。
4. 同一窗口连续发生 DELETE 和 PUT 时，最终缓存与 etcd 最新状态一致。
5. 多 scope 分别取得不同 revision 时，每个 Watch 使用自己的 `nextRevision`，两边都不漏事件。
6. Watch 请求任一未 Discover scope 时返回 `ErrDiscoveryRequired`，且不启动任何 watcher。
7. Discover 某个 scope 失败时，全部快照和游标保持调用前状态。
8. Discover 完成前发生 Deregister/重新 Register 时，旧 generation 不得提交游标。
9. Deregister 后重新 Register，未重新 Discover 就 Watch 时返回 `ErrDiscoveryRequired`。
10. Watch 使用 compacted revision 时停止、失效旧游标，且不降级为无 revision Watch。
11. 普通测试、race 测试和 vet 继续通过：

    ```bash
    go test ./registry/... -count=1
    go test -race ./registry/... -count=1
    go vet ./registry/...
    ```

测试应使用嵌入式 etcd 和真实 revision，不通过 sleep 假设 watcher 已建立；等待异步缓存结果时使用有超时的 `require.Eventually` 或等价同步手段。

## 14. 已考虑但未采用的方案

### 14.1 Watch 内部自动 Discover

优点是调用方只需调用 Watch。缺点是 Discover 与 Watch 职责重复，现有显式 Discover 返回值失去清晰定位，也违背已经确认的标准流程。拒绝。

### 14.2 不使用 revision，只依赖调用间隔很短

实现最简单，但事件窗口概率不能降为零，漏掉实例级 DELETE 后缓存可能永久陈旧。服务数量少只降低全量读取成本，不提供正确性保证；实例变化频繁还会增加撞上窗口的概率。拒绝作为正确性方案。

### 14.3 用周期性 Discover 代替 revision 衔接

可以把陈旧时间限制在轮询周期内，适合作为额外的容错校准，但会持续产生全量读取，并且在一个周期内仍可能路由到失效实例。当前选择 etcd 原生 revision 历史完成精确衔接；周期性校准不属于本次范围。

### 14.4 所有 scope 使用单个 revision

可以把多个 Range 放入同一 etcd Txn，从同一全局 revision 获取原子快照，但会改变当前逐 scope 失败和查询结构。本需求只要求各 scope 自身不漏事件，按 scope 保存 revision 已足够。暂不引入多 Range Txn。

## 15. 验收标准

满足以下条件后，风险 2 可视为已关闭：

1. 文档和代码都明确要求先 Discover，再 Watch。
2. Watch 不执行初始快照读取。
3. 每个 scope 的快照与 `nextRevision` 原子提交并绑定当前 generation。
4. Watch 对每个 scope 使用其 Discover revision 的下一条 revision。
5. Discover 与 Watch 之间发生的 PUT/DELETE 集成测试证明不会永久丢失。
6. 未 Discover 的 scope 不允许启动 Watch，且错误可通过 `errors.Is` 判断。
7. compaction 不会导致实现静默退化为无 revision Watch，剩余恢复限制已写入 README。
8. README、风险清单、普通测试、race 测试和 vet 与新契约一致。
