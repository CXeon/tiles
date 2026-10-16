# etcd 统一配置中心设计

**状态：** 已确认设计<br>
**日期：** 2026-09-14

## 1. 目标与边界

本设计为 Tiles 提供基于 etcd 的统一配置中心实现，并以集中 Git 配置仓库作为唯一配置源码。开发者提交配置后，发布器把经过校验和编译的有效配置发布至 etcd；业务进程通过 `config/etcd` 读取并热更新自身配置。

本设计的目标是：

- 沿用现有 `config.Config` 的读取、反序列化、监听和关闭接口；
- 沿用网关和注册中心的 `Env / Cluster / Company / Project / Service / Color` 隔离语义；
- 支持项目公共配置、服务默认配置和服务染色配置的确定性覆盖；
- 通过不可变 release 和原子 `active` 指针，使一次项目配置发布不会暴露半成品；
- 在 etcd 不可用时，允许应用使用本机最后有效快照启动；
- 不把 Apollo Portal、审批流、配置 UI 或自建配置服务纳入第一版。

以下内容不属于第一版：Apollo 迁移、项目级染色配置、继承键删除语法、运行时密钥管理系统，以及 CI 平台的具体实现。CI 确定后只需执行本文定义的 `configctl publish`。

在 CI 落地之前，持有 SOPS 私钥和 etcd 发布权限的人可以在本地执行 `configctl publish` 绕过 Git 评审；“Git 仓库是唯一配置源码”在第一版仅靠发布纪律维持。这是已知且接受的治理缺口，CI 接入后关闭。

## 2. 术语与作用域

配置作用域为：

```text
Env / Cluster / Company / Project / Service / Color / Namespace
```

- `Env`、`Cluster`、`Company`、`Project`、`Service`、`Color` 与 `registry`、`gateway` 的语义一致；
- `Color` 默认值为 `clear`；
- `Namespace` 是独立配置单元，例如 `application`、`feature-flags`、`logging`；
- 一个项目 release 包含该项目下所有已声明服务、颜色和 namespace 的有效配置；
- `active` 是项目级指针。一次指针切换同时使该项目的所有客户端看到同一 release。

`Protocol`、实例 ID、IP 和端口是服务发现数据，不属于配置作用域。

## 3. 集中配置仓库

### 3.1 目录即声明

配置仓库不使用额外项目清单。发布器扫描目录和文件；配置维护者对目录、文件名和内容负责。

```text
config/
└── prod/china/acme/account/
    ├── _project/
    │   └── clear/
    │       ├── application.yaml
    │       ├── application.secrets.sops.yaml
    │       └── feature-flags.yaml
    ├── user/
    │   ├── clear/
    │   │   └── application.yaml
    │   └── blue/
    │       └── feature-flags.yaml
    └── file/
        └── clear/
            └── application.yaml
```

规则如下：

1. 项目根目录由 `Env/Cluster/Company/Project` 确定。
2. `_project/clear/` 是项目公共配置；第一版不支持 `_project/<non-clear>/`。
3. 除 `_project` 外的一级目录为服务名，二级目录为颜色。
4. `namespace.yaml` 是普通配置；`namespace.secrets.sops.yaml` 是同 namespace 的 SOPS 加密密钥片段。
5. 每个实际服务必须提供 `clear/application.yaml`，即使内容是 `{}`。这声明服务存在并确保它可继承项目公共配置。
6. 非 `clear` 颜色以目录存在为准。某种颜色部署但没有差异时，提交 `application.yaml` 内容 `{}` 作为显式存在标记。
7. 对某个服务/颜色生成的 namespace 集合，是项目公共 `clear`、服务 `clear` 和当前颜色目录中出现的 namespace 文件名的并集。客户端只读取业务实际需要的 namespace。
8. 未识别的文件、目录、名称格式或空的 SOPS 文件均为发布错误。

### 3.2 合并语义

对服务 `user`、颜色 `blue`、namespace `application`，按下列优先级合并存在的源片段：

```text
_project/clear/application
→ user/clear/application
→ user/blue/application
```

同一层的普通 YAML 和已解密的 SOPS YAML 先作为并列片段合并；若同一叶子键同时存在于两者，发布失败，防止密钥片段隐式覆盖普通配置。

- map 深度合并；
- 标量和数组由高优先级层整体覆盖；数组不会自动追加；
- 同一键在不同层的类型不一致时发布失败；
- 各 namespace 独立，不跨 namespace 合并；
- 第一版不支持删除继承键。需要改变公共行为时，以明确业务值覆盖，例如 `enabled: false` 或空数组。

## 4. 密钥处理

第一版采用 SOPS + age：Git 中的密钥只以 `*.secrets.sops.yaml` 密文保存。age 公钥和 `.sops.yaml` 可提交；age 私钥不得进入 Git，只能放在授权发布者或未来 CI 的受保护密钥存储中。

发布器仅在内存中解密密钥片段、编译和写入 etcd，且不得将明文写入日志、构建缓存或普通发布产物。SOPS 解决 Git 泄露风险，但 etcd 和运行进程仍会持有真实密钥；因此它不替代后续的 Vault 或云密钥管理系统。

未来引入密钥管理系统后，可将配置值改为密钥引用；运行时密钥解析应由独立组件负责，而非由 `config` 包隐式处理。

## 5. 发布与存储模型

### 5.1 etcd 键空间

```text
/tiles/config/v1/{env}/{cluster}/{company}/{project}/active
/tiles/config/v1/{env}/{cluster}/{company}/{project}/releases/{release-id}/manifest
/tiles/config/v1/{env}/{cluster}/{company}/{project}/releases/{release-id}/{service}/{color}/{namespace}
```

`release-id` 使用配置仓库 Git 提交 SHA。一次项目发布的所有有效配置均使用同一个 release ID；内容不要求相同。有效配置以确定性序列化形式写入 etcd，manifest 记录源提交、作用域和每个条目的内容校验和。

### 5.2 `configctl`

发布器是独立命令 `configctl`，不属于应用运行时客户端。它提供：

- `configctl validate`：只读取仓库，执行目录、YAML、SOPS、合并、类型、完整性和可选 schema 校验；不连接 etcd。
- `configctl render`：渲染指定服务/颜色/namespace 的有效配置；默认脱敏密钥值。
- `configctl publish`：校验并编译整个项目，写入 release 后原子切换 `active`。

发布步骤：

1. 扫描项目目录，解密 SOPS 并编译所有有效配置；
2. 执行完整校验；任何错误立即退出且不修改 etcd；
3. 把完整不可变快照和 manifest 写入新的 `releases/{release-id}`；
4. 再次校验已写入 manifest 与条目校验和；
5. 读取 `active` 的 revision，并用 etcd compare-and-swap 将其更新为新的 release ID；
6. 比较失败表示并发发布，命令失败并要求基于最新状态重试。

第 3 步的写入对客户端不可见，因为 `active` 仍指向旧 release。只有第 5 步成功才算配置生效。即使只修改一个服务或一个颜色，也必须编译并写入该项目完整 release。

回滚不重新编译：只把 `active` 通过 compare-and-swap 切回已存在、且 manifest 完整的 release。第一版不自动删除旧 release，以保留安全回滚窗口；清理策略以后单独设计。

### 5.3 校验

发布器的必选校验包括：路径和命名、YAML 语法、SOPS 解密、目录声明、同层叶子键冲突、合并类型冲突、必需 `clear/application.yaml`、release manifest 完整性和内容校验和。

可选 JSON Schema 可以按服务和 namespace 提供。没有 schema 时，发布仍可执行通用结构校验；提供 schema 后则必须通过。服务特定字段约束不应由通用 `config` 客户端猜测。

### 5.4 运维注意事项

- 每次发布都把项目全部有效配置复制到新的 release 前缀下，第一版不清理旧 release；etcd 存储随发布次数线性增长。规划配额时按“项目有效配置总量 × 保留的发布数”估算，并定期执行压缩与碎片整理。
- 单个配置键的值受 etcd 默认 1.5MB 请求上限约束。单个 namespace 的有效配置应远低于该值；超限时发布失败，应拆分 namespace 而不是调大上限。
- 客户端按“revision 被压缩即全量重同步”设计，压缩策略不会造成配置丢失；但压缩窗口过短会放大全量读流量，应覆盖正常发布周期。

## 6. 运行时客户端

新增 `config/etcd`，实现既有 `config.Config`。客户端配置包含 etcd endpoints、mTLS/认证信息、本地缓存路径以及完整作用域：

```go
type Scope struct {
	Env, Cluster, Company, Project string
	Service, Color, Namespace       string
}
```

该类型定义在 `config` 包，避免 `config` 反向依赖 `registry`；字段语义与 `registry.Endpoint` 保持一致。

客户端只读取：

```text
active 指针 → release ID → 自身 Service/Color/Namespace 的完整有效配置
```

它不访问 Git、不解密 SOPS、不读取公共或服务源文件，也不做分层合并。

### 6.1 生命周期

- `Load()` 先尝试读取 `active` 和当前 release 下自身配置；成功后校验、先落盘本地快照，再替换内存快照。
- 初始读取失败时，仅当错误属于暂时性类别（网络不可达、超时、etcd 不可用）才回退最后一次有效本地快照；认证失败、权限不足等永久性错误使 `Load()` 直接失败，不得用过期快照掩盖错配。远端与快照都不可用时 `Load()` 返回错误。
- 当前 release 中不存在客户端请求的 `Service/Color/Namespace` 配置键（namespace 未声明或作用域配置错误）时，`Load()` 返回显式错误，不得以空配置启动。
- `Load()` 成功后立即启动后台同步；无需先调用 `Watch()`。使用本地快照启动时，后台以退避重试方式执行一次完整读取，etcd 恢复后以最新 `active` 收敛。
- 正常运行仅监听项目 `active`。指针变化后，客户端重新读取自己的完整配置，校验成功后先落盘本地快照，再替换内存快照。
- Watch 断开、出错或 revision 被压缩时，保留当前有效配置并以全量读取恢复；不尝试拼接历史事件，也不清空配置。
- `Watch(handler)` 仅注册处理器。内部配置先原子替换，随后由单独的顺序 worker 投递精确 `ChangeEvent`，慢处理器不能阻塞 etcd 同步。
- `Close()` 停止 watcher、重试和事件 worker，并关闭 etcd 客户端。

`Get*` 与 `Unmarshal*` 始终读取当前内存快照。`Unmarshal` 是一次复制；业务若需对已经构造的组件应用热更新，必须注册 `Watch`，重新反序列化并按自身原子性规则更新组件。

### 6.2 本地快照

本地快照使用明文，包含 release ID、内容校验和和完整配置。其安全性依赖宿主机边界：缓存目录权限 `0700`、文件权限 `0600`、原子写入和加密磁盘/卷。不得使用 `/tmp`、共享卷、容器镜像或 Git 工作目录；备份也按敏感数据处理。

应用必须标记并监控“使用过期快照”的状态。客户端日志和指标只能记录 release ID、键路径、校验和与错误类别，不能输出配置或密钥值。

## 7. 权限与网络

- etcd 仅在内网通过 mTLS 暴露；不经过 Nginx 对公网提供服务。
- 发布账号拥有项目配置前缀的写权限。
- 运行时服务账号拥有项目配置前缀的读权限。etcd 原生授权只支持精确键和前缀；`releases/{release-id}/{service}` 中 release-id 位于 service 之前，“跨所有 release 只读单个服务前缀”无法用静态授权表达，因此可授予的最小粒度就是项目前缀。
- 隔离边界因此是项目：同项目内任意服务在技术上可读取其他服务的有效配置（含解密后的密钥）。这是第一版接受的已知互信边界；后续引入密钥管理系统、etcd 中仅保存密钥引用后，项目内互信不再意味着密钥可被横向读取。
- 直接 etcd 访问、SOPS 私钥访问、发布权限和业务服务运行权限应分离。

## 8. 测试策略

1. **编译器单测：** 目录扫描、三层覆盖、数组替换、类型冲突、空 `{}` 染色标记、SOPS/普通文件键冲突、namespace 并集和脱敏渲染。
2. **客户端集成测试：** 使用嵌入式 etcd 覆盖首次加载、`active` 的原子切换、热更新事件、离线快照启动、鉴权错误快速失败、配置键缺失报错、etcd 恢复后的全量收敛、watch 失败恢复与 `Close()`。
3. **端到端发布测试：** `validate → publish → 客户端读取`；验证错误发布不影响旧 release、完整 release 后才可切换 `active`、回滚只切换指针。
4. **兼容性测试：** 验证 `config/etcd` 与现有 `config.Config` 的 `Get*`、`Unmarshal*` 和 `ChangeEvent` 契约一致。

## 9. 已确认的决策

- 新项目选 etcd，不以 Apollo 作为实现；
- 集中 Git 配置仓库是唯一配置源码；
- 发布器编译有效配置，客户端不做运行时分层合并；
- 公共 `clear` → 服务 `clear` → 服务 `color` 覆盖；不支持项目级颜色配置；
- 多 namespace；
- 目录扫描代替独立项目清单；
- Git 中用 SOPS + age 保存密钥密文；
- 一个项目一个不可变 release，使用项目级 `active` 原子激活；
- 本地明文有效快照可离线启动；etcd 恢复后简单全量同步最新 release；
- CI 平台和外部密钥管理系统的选型延后，但不得改变上述运行时契约。
- （2026-10-16 评审补充）运行时 etcd 授权粒度为项目前缀只读，接受项目内互信；
- （2026-10-16 评审补充）鉴权/权限类永久错误在初始加载时快速失败，缓存回退仅限暂时性错误；
- （2026-10-16 评审补充）请求的配置键在 release 中缺失时 `Load()` 显式失败，不以空配置启动。
