# Config - Configctl Implementation

面向独立配置发布器 [`configctl`](https://github.com/CXeon/configctl) 的配置中心运行时客户端（底层存储基于 etcd），实现 [`config.Config`](../config.go) 接口。双方通过版本化 etcd 分发协议（[`v1`](https://github.com/CXeon/configctl/blob/main/docs/protocol-v1.md)，固定键空间 `/configctl/v1`）解耦，零代码依赖：集中 Git 配置仓库是唯一配置源码，`configctl` 校验并编译整个项目的有效配置，以不可变 release 写入 etcd 并通过项目级 `active` 指针原子激活；本客户端读取当前 active release 中自身作用域的有效配置，支持本地快照容灾与热更新。

配置的评审、修改和历史追溯都发生在 Git 仓库中；发布到 etcd 的数据是编译后的只读快照。etcd 在此仅作为分发与存储层。

## 特性

- **GitOps 单一源码**：配置只在 Git 仓库中评审与修改，`configctl` 负责校验、编译和发布，etcd 中保存不可变 release 快照
- **原子发布**：项目级 `active` 指针切换，一次发布对项目内所有客户端同时可见，客户端不会读到半成品配置
- **远端优先 / 本地快照容灾**：etcd 暂时不可用时以本机最后有效快照启动（标记为过期），认证/权限类永久错误快速失败、不回退
- **自动热更新**：`Load` 成功后自动监听项目 `active` 键，新 release 生效后按注册顺序投递精确的 added / modified / deleted 变更事件
- **故障自愈**：watch 中断或 etcd revision 被压缩后自动全量重同步，收敛到最新 active release，不丢配置、不重放历史
- **事件隔离**：慢回调只会积压在事件队列中，不阻塞配置同步；回调 panic 被捕获计数，不影响其余回调

## 快速开始

```go
import (
    "context"
    "log"

    baseConfig "github.com/CXeon/tiles/config"
    configctl "github.com/CXeon/tiles/config/configctl"
)

client := configctl.New(configctl.Config{
    Endpoints: []string{"https://etcd.internal:2379"},
    Scope: baseConfig.Scope{
        Env: "prod", Cluster: "china", Company: "acme", Project: "account",
        Service: "user", Color: "clear", Namespace: "application",
    },
    CachePath: "/var/lib/user-service/config/application.json",
})

// 首次加载：远端优先；etcd 暂时不可用时回退本地最后有效快照，
// 认证失败、权限不足等永久性错误直接返回，不使用过期快照启动。
// 调用方 ctx 被取消或到期时立即返回 ctx.Err()，同样不回退过期快照。
if err := client.Load(context.Background()); err != nil {
    log.Fatal(err)
}

// 读取配置并初始化组件（所有读方法均返回 (T, error)）
host, err := client.GetString("database.host")
if err != nil {
    log.Fatal(err)
}
port, err := client.GetInt("database.port")
if err != nil {
    log.Fatal(err)
}
initDatabase(host, port) // 示例：用读取到的配置值初始化业务组件

// 监听配置变更（Load 成功后客户端已在后台监听 active，这里只是注册回调）
err = client.Watch(func(event *baseConfig.ChangeEvent) {
    for _, change := range event.Changes {
        // Change 仅携带 Key 与 ChangeType，不携带配置值
        log.Printf("config changed: key=%s type=%s", change.Key, change.ChangeType)
    }
})
if err != nil {
    log.Fatal(err)
}

defer client.Close(context.Background())
```

`New` 只构造客户端并深拷贝 `Endpoints` 与 `*tls.Config`，不建立连接；参数校验与默认值补齐在 `Load` 中进行，配置错误（缺少端点、含空端点、作用域不完整、缓存路径为空、超时非法等）在调用 `Load` 时以错误返回。`Load` 成功后再次调用是幂等 no-op，失败后可以重试。

## 配置说明

### Config 结构体

```go
type Config struct {
    // Endpoints 是 etcd 端点列表（必填，至少一个），如 "https://etcd.internal:2379"
    Endpoints []string

    // Username 是 etcd 用户名（可选，集群启用用户认证时填写）
    Username string

    // Password 是 etcd 密码（可选，与 Username 配套）
    Password string

    // TLS 是 TLS/mTLS 配置（可选）。生产环境必须通过 mTLS 连接；
    // 为 nil 时使用非加密连接，仅适合本机开发或测试
    TLS *tls.Config

    // DialTimeout 是建立 etcd 连接的超时，默认 5s
    DialTimeout time.Duration

    // RequestTimeout 是单次 etcd 请求的超时，默认 5s
    RequestTimeout time.Duration

    // RetryMin 是后台同步重试退避的下限，默认 1s
    RetryMin time.Duration

    // RetryMax 是后台同步重试退避的上限，默认 30s
    RetryMax time.Duration

    // CachePath 是本地快照缓存文件路径（必填），如
    // "/var/lib/user-service/config/application.json"。
    // 参见下文"本地明文缓存"一节的位置与权限要求
    CachePath string

    // Scope 是配置作用域（必填），字段语义与 registry、gateway 一致：
    // Env/Cluster/Company/Project 圈定项目子树，
    // Service/Color/Namespace 圈定具体的服务配置文件。
    // Color 默认 "clear"，Namespace 默认 "application"
    Scope config.Scope
}
```

作用域各维度必须匹配 `[A-Za-z0-9][A-Za-z0-9._-]*`，首字符必须是字母或数字（同时排除 `.`、`..` 这类特殊路径段）。

### mTLS 示例

生产环境的服务器证书与 CA 由运维分发到实例，客户端以双向证书认证直连 etcd：

```go
cert, err := tls.LoadX509KeyPair(
    "/etc/user-service/tls/config-client.crt",
    "/etc/user-service/tls/config-client.key",
)
if err != nil {
    log.Fatal(err)
}
caPEM, err := os.ReadFile("/etc/user-service/tls/ca.crt")
if err != nil {
    log.Fatal(err)
}
caPool := x509.NewCertPool()
if !caPool.AppendCertsFromPEM(caPEM) {
    log.Fatal("invalid CA certificate")
}

client := configctl.New(configctl.Config{
    Endpoints: []string{
        "https://etcd-1.internal:2379",
        "https://etcd-2.internal:2379",
    },
    TLS: &tls.Config{
        Certificates: []tls.Certificate{cert},
        RootCAs:      caPool,
        MinVersion:   tls.VersionTLS12,
    },
    Scope: baseConfig.Scope{
        Env: "prod", Cluster: "china", Company: "acme", Project: "account",
        Service: "user", Color: "clear", Namespace: "application",
    },
    CachePath: "/var/lib/user-service/config/application.json",
})
```

客户端在 `New` 时克隆传入的 `Endpoints` 切片与 `*tls.Config`，构造之后的外部修改不会影响客户端。

## 客户端读取的 etcd 键（协议 v1）

本客户端实现 `configctl` 分发协议 `v1`（`ProtocolVersion = "v1"`，规范见 [protocol-v1.md](https://github.com/CXeon/configctl/blob/main/docs/protocol-v1.md)），固定键空间为：

```text
/configctl/v1/{env}/{cluster}/{company}/{project}/active
/configctl/v1/{env}/{cluster}/{company}/{project}/releases/{release-id}/manifest
/configctl/v1/{env}/{cluster}/{company}/{project}/releases/{release-id}/{service}/{color}/{namespace}
```

运行时客户端只执行以下访问（以作用域 `prod/china/acme/account` + `user/clear/application` 为例）：

```text
GET   /configctl/v1/prod/china/acme/account/active
GET   /configctl/v1/prod/china/acme/account/releases/{release-id}/user/clear/application
WATCH /configctl/v1/prod/china/acme/account/active
```

即 `active` 指针 → release ID → 自身 Service/Color/Namespace 的完整有效配置。客户端不访问 Git、不解密 SOPS、不读取公共或服务源文件、不做分层合并——这些都在发布阶段由 `configctl` 完成；`manifest` 键由发布与回滚流程读写校验，运行时客户端不读取。

`{release-id}` 是配置仓库的 Git 提交 SHA。配置键的值是单个确定性 JSON 对象，即发布器按"项目公共 → 服务默认 → 服务染色"合并后的最终结果。

## 启动行为：远端优先与缓存回退

`Load(ctx)` 先读取 `active` 和当前 release 下自身配置，成功后先落盘本地快照、再替换内存快照。失败路径按错误类别区分：

| 场景 | 远端读取结果 | 本地缓存 | `Load(ctx)` 结果 | `Status().Stale` |
|------|-------------|---------|------------------|------------------|
| 正常启动 | 成功 | — | `nil` | `false` |
| 调用方 `ctx` 被取消或到期 | — | 不读取缓存 | `ctx.Err()` | — |
| 客户端已关闭 | — | 不读取缓存 | `config.ErrClientClosed` | — |
| etcd 暂时不可用（网络不可达、单次 `RequestTimeout` 超时、etcd 不可用） | 暂时性错误 | 有有效快照 | `nil`（回退快照） | `true` |
| etcd 暂时不可用 | 暂时性错误 | 缺失或校验失败 | `ErrNoValidSnapshot` | — |
| 认证失败、权限不足 | 永久性错误 | 不读取缓存 | 原始错误 | — |
| 作用域配置错误、`active` 缺失/非法等发布协议错误 | 永久性错误 | 不读取缓存 | 原始错误 | — |
| 请求的 Service/Color/Namespace 不在当前 release 中 | `ErrConfigMissing` | 不读取缓存 | `ErrConfigMissing` | — |

要点：

- 只有网络不可达、超时、etcd 不可用等**暂时性**错误才回退本地快照；认证失败、权限不足等**永久性**错误直接失败，不得用过期快照掩盖错配（fail-closed）。
- 请求的配置键在 release 中缺失（namespace 未声明或作用域写错）是显式错误，客户端不会以空配置启动。
- 任一路径加载成功后都会立即启动后台同步，无需先调用 `Watch`：远端成功的从当前 revision 的下一个版本开始监听；快照启动的以指数退避（`RetryMin` 起、`RetryMax` 封顶、含抖动）执行全量同步，etcd 恢复后收敛到最新 `active`。

## 过期状态检查

客户端通过 `Status()` 暴露配置状态，应用必须标记并监控"使用过期快照启动"的情形：

```go
status := client.Status()
// status.ReleaseID          当前生效的 release ID（Git 提交 SHA）
// status.Stale              true 表示当前快照来自本地缓存、尚未被 etcd 重新确认
// status.LastSuccessfulSync 最近一次从 etcd 成功同步的时间
```

- 以本地快照启动时 `Stale` 为 `true`；后台全量同步成功后清除：release 未变（同 release、同校验和）时确认当前快照为最新；release 已变时应用新快照（同样为非过期）。
- 日志与指标中只能出现 release ID、键路径、校验和与错误类别，不得输出配置或密钥值。

## 自动监听与配置热更新

正常运行时客户端只监听项目 `active` 键：

1. `active` 指向新 release 后，客户端重新读取自己的完整配置并校验；
2. 先把新快照成功写入本地缓存，再原子替换内存快照（写不进缓存的快照不会成为内存状态）；
3. 事件 worker 把新旧快照逐叶子对比得到的精确 `ChangeEvent` 按注册顺序、按 release 到达顺序投递给已注册的处理器。

`Watch(handler)` 只注册回调，可调用多次；尚未 `Load` 时返回 `config.ErrNotLoaded`，客户端关闭后返回 `config.ErrClientClosed`。慢处理器只会积压在 worker 的队列里，不会拖慢远端同步；多个处理器收到各自隔离的事件副本；处理器 panic 被捕获并计数，不会中断其余处理器的投递。`Has`、`Get*` 与 `Unmarshal*` 始终读取当前内存快照，事件对处理器可见时读取方法已经反映新快照。注意队列**无上界**：处理器持续慢于配置变更速率时，积压事件会使进程内存随时间增长（稳态下处理器应尽快返回，耗时工作交由业务侧自身的队列或 worker 处理）。

watch 断开、出错或 revision 被 etcd 压缩时，客户端保留当前有效配置并以全量读取恢复，不尝试拼接历史事件，也不清空配置。

### 组件热更新需要重新反序列化

`Unmarshal` / `UnmarshalKey` 是对当前快照的一次性复制，不会随配置变更自动刷新。已经构造的组件（连接池、限流器等）要应用热更新，必须注册 `Watch`，在回调中重新反序列化，再按组件自身的原子性规则切换：

```go
type DBConfig struct {
    Host string `mapstructure:"host"`
    Port int    `mapstructure:"port"`
}

var dbCfg DBConfig
if err := client.UnmarshalKey("database", &dbCfg); err != nil {
    log.Fatal(err)
}

err = client.Watch(func(event *baseConfig.ChangeEvent) {
    var next DBConfig
    if err := client.UnmarshalKey("database", &next); err != nil {
        log.Printf("redecode database config failed: %v", err)
        return
    }
    applyDatabaseConfig(next) // 组件按自身规则原子切换
})
```

`Unmarshal` 与 `UnmarshalKey` 使用 `go-viper/mapstructure/v2`（`TagName: "mapstructure"`、`WeaklyTypedInput: true`，内置 `time.Duration` 与逗号分隔切片 decode hook），与 `config/viper` 保持一致；键名严格区分大小写（JSON 原生语义）。键不存在或值为 JSON `null` 时 `UnmarshalKey` 返回 `config.ErrKeyNotFound`。依赖可空键的业务应显式区分"键缺失"与"空对象 `{}`"两种情况。

## 本地明文缓存

本地缓存（`CachePath`）是**明文**文件，包含 release ID、内容校验和和完整有效配置——含发布器解密后的密钥。它的安全性依赖宿主机边界：

- 客户端保证：写入走同目录临时文件 + `rename` 原子替换；在 Unix/Linux/macOS 上自动收紧直接父目录权限为 `0700`、缓存文件权限为 `0600` 并 `fsync` 目录，读取时以 `Lstat` 拒绝符号链接与非普通文件，校验 schema 版本、release ID、SHA-256 校验和、载荷为单个 JSON 对象（根节点非对象拒绝）与文件/目录权限，任何一项不符（例如权限宽于 `0600`/`0700` 或存在符号链接）都拒绝加载（`ErrInvalidCache`）。
- 跨平台说明：Windows 使用 NTFS ACL 而非 POSIX 权限位且不支持目录 `FlushFileBuffers`，因此在 Windows 上仅保留符号链接/文件类型检查与内容校验和验证，跳过 POSIX `0600`/`0700` 权限位校验与目录 `fsync`。Windows 仅适用于本地开发与测试，生产服务应部署在 Linux 并配合宿主磁盘加密与目录隔离。
- 部署方保证：缓存目录放在实例私有的持久卷（如 `/var/lib/<service>/config/`），宿主机或磁盘加密；不得使用 `/tmp`、NFS 等共享卷、容器镜像层或 Git 工作目录；备份按敏感数据处理。

## 网络与权限

- **网络边界**：生产 etcd 仅在**内网**通过 mTLS 暴露，服务以客户端证书直连，不经过 Nginx 等对外网关提供配置服务。
- **账号模型**：发布账号拥有项目配置前缀的写权限；运行时服务账号拥有项目配置前缀的**只读**权限。
- **为什么隔离粒度是项目前缀**：etcd 原生授权只支持精确键与前缀，而键空间中 `releases/{release-id}` 位于 `{service}` 之前，"跨所有 release 只读单个服务前缀"无法用静态授权表达，因此可授予的最小粒度就是项目前缀。
- **已知互信边界**：同项目内任意服务在技术上可读取其他服务的有效配置（含解密后的密钥）。这是第一版接受的边界；后续引入密钥管理系统、etcd 中仅保存密钥引用后，项目内互信不再意味着密钥可被横向读取。
- **凭证分离**：直接 etcd 访问、SOPS 私钥访问、发布权限和业务服务运行权限应分别持有，不得共用。

## 日志与错误安全

**配置值和密钥不得出现在日志或错误文本中。** 本客户端自身的错误只包含 release ID（仅在校验合法后）、键路径、校验和与错误类别；`config.ErrTypeMismatch` 与 `ErrDecodeConfig` 均不包含配置明文值。业务侧同样要遵守：

- `Watch` 回调收到的 `ChangeEvent` 仅携带 `Key` 与 `ChangeType`，重新读取配置做结构化日志时需自行脱敏（例如只记录键集合、release ID、校验和）。

## 错误变量

| 变量 | 说明 |
|------|------|
| `ErrNoValidSnapshot` | 远端与本地缓存都无法提供有效快照 |
| `ErrConfigMissing` | 当前 active release 中不存在请求的 Service/Color/Namespace 配置键 |
| `ErrInvalidCache` | 本地缓存违反缓存协议（schema 版本、release ID、校验和、载荷结构非对象、符号链接、权限） |
| `ErrDecodeConfig` | 反序列化到目标结构体失败（错误文本不含配置值） |
| `config.ErrNotLoaded` | 未调用 `Load(ctx)` 就读取配置或注册 `Watch`（共享接口哨兵） |
| `config.ErrKeyNotFound` | 指定 key 不存在或 `UnmarshalKey` 值为 `null`（共享接口哨兵） |
| `config.ErrClientClosed` | 客户端关闭后继续调用 `Load(ctx)` 或 `Watch`（共享接口哨兵） |
| `config.ErrTypeMismatch` | 强类型 `Get*` 无法将配置值转换为目标类型（共享接口哨兵，不含配置值） |

`Close(ctx)` 幂等（`ctx == nil` 按 `context.Background()` 处理）：停止 watcher、后台重试和事件 worker，并在所有 worker 收尾后关闭底层 etcd 连接；若首次调用传入的 `ctx` 先到期返回 `ctx.Err()`，后续重试调用 `Close` 仍会等待剩余 worker 退出并完成收尾。

## 运行测试

```bash
go test -race github.com/CXeon/tiles/config/configctl -v
```

测试使用嵌入式 etcd，不需要外部集群。

## 相关链接

- [configctl 发布器（独立仓库，源仓库布局与发布命令）](https://github.com/CXeon/configctl)
- [Config 接口定义](../config.go)
- [Config 模块文档](../README.md)
- [tiles 项目主页](../../README.md)
