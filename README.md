# Tiles

Tiles 是一个基于 Go 语言开发的微服务工具包集合，旨在为微服务项目提供常用的基础设施组件。正如其名称所示，Tiles 像瓦片一样铺设基础，让开发者能在屋顶之下自由构建丰富多彩的业务世界。

## 特性

- **单模块设计**：统一 `github.com/CXeon/tiles` 模块，一次安装即可使用所有组件
- **开箱即用**：提供微服务开发常用的基础设施组件
- **接口抽象**：核心模块均基于抽象接口设计，支持多种后端实现自由切换
- **轻量集成**：按需引用子包，不引入不需要的依赖

## 安装

```bash
go get github.com/CXeon/tiles
```

## 项目结构

```
tiles/
├── cache/                # 缓存模块（接口 + Memory / Redis 实现）
├── config/               # 配置模块（接口 + Viper / Configctl 实现）
├── context/              # 上下文模块（不可变 Meta，微服务链路字段透传）
├── db/
│   └── gormdb/           # 数据库模块（基于 GORM，支持 MySQL / PostgreSQL / SQLite）
├── errors/               # 错误模块（结构化错误码，哨兵错误，错误链）
├── gateway/              # 网关模块（接口 + Traefik 实现）
├── logger/               # 日志模块（接口 + Zap / Logrus / Slog 实现）
├── registry/             # 服务注册中心模块（接口 + Etcd 实现）
└── util/                 # 工具模块（gormlog / ip / regex）
```

## 模块说明

### Cache（缓存模块）

位于 `cache/` 目录，提供统一的缓存抽象接口，覆盖 Redis 常用数据类型操作，内存实现可作为 Redis 的开发/测试替代品。

**核心功能**：
- 统一接口覆盖 Redis 常用操作：String、Hash、List、Set、Sorted Set 及原子计数器
- 内存与 Redis 实现均满足同一接口，可通过一行代码无感知切换
- 扩展接口设计（Wrap Interface）：`RedisCache` 在基础接口之上追加 Pipeline、Pub/Sub、Scan 等 Redis 独有能力
- 错误归一：`redis.Nil`、`WRONGTYPE` 等 Redis 错误统一转换为 `cache` 包哨兵错误
- TTL 全面支持：`Set`、`Expire`、`TTL`、`SetNX` 均支持过期控制

**可用实现**：
- **Memory**：基于标准库的内存缓存，无外部依赖，适合开发、测试及 Redis 不可用时的临时替代 - [文档](cache/memory/README.md)
- **Redis**：基于 go-redis/v9，支持 Pipeline、事务 Pipeline、Pub/Sub、Scan 及原始客户端暴露 - [文档](cache/redis/README.md)

[接口文档](cache/README.md)

### Config（配置模块）

位于 `config/` 目录，提供统一的配置加载与热更新抽象接口和多种实现。

**核心功能**：
- 统一的配置接口，屏蔽本地文件与远程配置中心的差异
- 支持 `GetString`、`GetInt`、`GetBool`、`GetFloat64` 等强类型读取
- 结构体反序列化，支持 `Unmarshal` / `UnmarshalKey`（需 mapstructure tag）
- 配置热更新，通过 `Watch` 注册回调，精确感知新增、修改、删除变更
- 优雅关闭，`Close` 方法释放监听资源

**可用实现**：
- **Viper**：本地文件（YAML/JSON/TOML/ENV）+ 环境变量绑定，基于 fsnotify 热更新 - [文档](config/viper/README.md)
- **Configctl**：对接独立配置发布器 [configctl](https://github.com/CXeon/configctl) 的 `v1` 分发协议客户端（底层基于 etcd），支持不可变 release 原子切换、本地快照容灾与热更新 - [文档](config/configctl/README.md)

**配套发布器**：[**configctl**](https://github.com/CXeon/configctl)（独立项目）——配置发布器命令，扫描集中 Git 配置仓库，校验、编译并按 `v1` 协议（`/configctl/v1`）发布不可变 release，支持原子切换与回滚

[接口文档](config/README.md)

### Context（上下文模块）

位于 `context/` 目录，基于标准 `context.Context` 提供不可变微服务链路元数据存取与 HTTP 透传能力。

**核心功能**：
- 提供不可变纯值类型 `Meta`，携带 `Env`、`Cluster`、`UserID`、`Color` 四个标准路由与身份字段
- 以标准 `context.Context` 为唯一载体，天然穿透 `WithTimeout`、`WithCancel`、`WithValue` 及 OTel span 包装，多 goroutine 并发安全
- 完整 HTTP 入站/出站闭环：`ExtractHTTPHeaders`、`InjectHTTPHeaders` 与 `NewTransport`（兼容 `rpc/http` 与 `otelhttp` 组合）
- 零第三方依赖，对 `nil` 上下文与空 Header 安全不 panic

[文档](context/README.md)

### DB（数据库模块）

位于 `db/gormdb/` 目录，基于 [GORM](https://gorm.io) 封装的数据库客户端，统一连接管理、按驱动区分连接池配置与插件扩展。

**核心功能**：
- 支持 MySQL、PostgreSQL、SQLite 三种数据库驱动，安全处理特殊字符密码、空密码与 `Asia/Shanghai` 等时区配置
- 按驱动区分开箱即用的连接池默认配置（MySQL/PostgreSQL 默认最大 100 连接、30 分钟复用；SQLite 默认单连接防内存库丢表与锁冲突），支持 `Config` 的 `mapstructure`/`yaml`/`json` 标签直连 `tiles/config`
- 通过 `Option` 函数式选项覆盖连接池、建连/读写超时、`WithGormConfig` 底层配置回调、`WithGormLogger` 及 `WithGormPlugins`（如 OTel tracing）
- 提供 `GetDB()`、`Pool()`、`Ping(ctx)` 健康检查与资源防泄漏的 `Close()`，全链路对 `nil` 友好

[文档](db/gormdb/README.md)

### Errors（错误模块）

位于 `errors/` 目录，提供统一的结构化错误类型与哨兵错误定义，支持错误链追踪。

**核心功能**：
- 8 位结构化错误码：`[严重程度(1位)][服务ID(3位)][序号(4位)]`
- 哨兵错误模式，支持跨层传递和 `errors.Is` 按错误码精确匹配
- `WithErrMsg` 附加内部诊断信息（仅写日志，不暴露给用户）
- `Wrap` 包装底层错误，保留完整错误链，兼容 `errors.As`
- 不可变设计：`WithErrMsg` / `Wrap` 均返回新实例，不修改原哨兵错误

[文档](errors/README.md)

### Logger（日志模块）

位于 `logger/` 目录，提供统一的日志抽象接口和多种主流日志库实现。

**核心功能**：
- 统一的日志接口，支持多种日志库实现（Zap、Logrus、Slog）
- 结构化日志，支持 JSON 格式输出
- 日志轮转，基于 lumberjack 自动管理日志文件
- 灵活输出，支持文件、stdout 或同时输出
- 错误字段统一，所有实现使用 `"err"` 作为错误字段名

**可用实现**：
- **Zap**：高性能日志库，适合高并发场景 - [文档](logger/zap/README.md)
- **Logrus**：社区流行，生态成熟 - [文档](logger/logrus/README.md)
- **Slog**：Go 1.21+ 官方标准库，零依赖 - [文档](logger/slog/README.md)

[接口文档](logger/README.md)

### Gateway（网关模块）

位于 `gateway/` 目录，提供服务网关的抽象接口和具体实现。

**核心功能**：
- 服务实例的动态注册、注销和更新
- 统一的网关抽象接口，屏蔽底层实现差异
- 支持多种网关实现和存储后端

**可用实现**：
- **Traefik**：基于 Traefik + etcd 的动态路由实现 - [文档](gateway/traefik/README.md)

[接口文档](gateway/README.md)

### Registry（服务注册中心模块）

位于 `registry/` 目录，提供服务注册与发现的抽象接口和具体实现。

**核心功能**：
- 服务实例的注册、注销和发现
- 实时服务监听（Watch）机制，自动更新本地缓存
- 多种负载均衡策略（RoundRobin、Random、WeightedRandom）
- 多维度流量隔离（环境、集群、公司、项目、染色）
- LoadBalancer 状态保持，确保轮询等策略的连续性

**可用实现**：
- **Etcd**：基于 etcd 的服务注册中心实现 - [文档](registry/etcd/README.md)

[接口文档](registry/README.md)

### Util（工具模块）

位于 `util/` 目录，提供微服务开发中常用的轻量工具函数集合，各子包独立引用，按需使用。

**可用工具**：
- **gormlog**：将 tiles `logger.Logger` 适配为 GORM `logger.Interface`，实现 SQL 慢查询告警与结构化日志 - [文档](util/gormlog/README.md)
- **ip**：获取本机第一个有效 IPv4 地址（自动排除回环和 Docker bridge），跨平台支持 - [文档](util/ip/README.md)
- **regex**：常用正则校验工具（邮箱等），内部预编译无额外开销 - [文档](util/regex/README.md)

## 贡献

欢迎提交 Issue 和 Pull Request！

## 许可证

本项目采用 [MIT License](LICENSE) 开源协议。
