# DB - GormDB

基于 [GORM](https://gorm.io) 封装的数据库客户端，统一连接管理、按驱动区分连接池默认值与插件扩展，支持 MySQL、PostgreSQL、SQLite。

## 特性

- **多驱动支持**：MySQL、PostgreSQL、SQLite（基于 `glebarez/sqlite`，纯 Go 实现，无 CGO）
- **安全的连接构造**：
  - MySQL 基于 `go-sql-driver/mysql` 的 `NewConfig` + `NewConnector` 构造连接，完整支持 `Asia/Shanghai` 等含 `/` 时区与任意特殊字符密码
  - PostgreSQL 采用 libpq 单引号转义，安全处理空密码与含空格/引号/反斜杠等特殊字符的密码，兼容 GORM 时区解析与 OTel 链路属性提取
- **按驱动区分连接池默认值**：MySQL / PostgreSQL 默认最大 100 连接、空闲 10、复用 30 分钟；SQLite 默认单连接（`1 / 1 / 0 / 0`），避免 `:memory:` 并发丢表与本地文件写锁冲突
- **函数式选项与逃生舱**：支持 `WithConnectTimeout`、`WithGormConfig`、`WithGormLogger`、`WithGormPlugins` 及各驱动专属参数
- **生命周期健壮**：初始化中途失败自动关闭底层连接池；提供 `Ping(ctx)` 健康检查；对 `nil` / 零值 `Client` 与 `nil` 选项安全不 panic

## 快速开始

### MySQL

```go
import "github.com/CXeon/tiles/db/gormdb"

client, err := gormdb.New(gormdb.Config{
    Driver:   gormdb.DriverMySQL,
    Host:     "127.0.0.1",
    Port:     3306,
    Username: "root",
    Password: "password",
    Database: "mydb",
}, gormdb.WithLoc("Asia/Shanghai"))
if err != nil {
    log.Fatal(err)
}
defer client.Close()

db := client.GetDB()
db.Create(&User{Name: "alice"})
```

### PostgreSQL

```go
client, err := gormdb.New(gormdb.Config{
    Driver:   gormdb.DriverPostgreSQL,
    Host:     "127.0.0.1",
    Port:     5432,
    Username: "postgres",
    Password: "password", // 允许为空密码或包含空格、单引号、反斜杠等任意特殊字符
    Database: "mydb",
})
```

### SQLite（开发/测试）

```go
// 持久化文件（默认单连接；若需并发读可配合 WAL 模式与 WithMaxOpenConns）
client, err := gormdb.New(gormdb.Config{
    Driver:   gormdb.DriverSQLite,
    Database: "app.db",
})

// 内存模式（测试用，默认 MaxOpenConns=1 且不回收连接，并发安全不丢表）
client, err := gormdb.New(gormdb.Config{
    Driver:   gormdb.DriverSQLite,
    Database: ":memory:",
})
```

## 配置说明

### Config 结构体

支持 `mapstructure`（对接 `tiles/config` 的 `UnmarshalKey`）、`yaml` 与 `json` 标签：

```go
type Config struct {
    Driver   string `mapstructure:"driver" yaml:"driver" json:"driver"`       // "mysql" | "postgresql" | "sqlite"
    Host     string `mapstructure:"host" yaml:"host" json:"host"`             // 数据库主机（IPv4 或主机名，SQLite 不需要）
    Port     int    `mapstructure:"port" yaml:"port" json:"port"`             // 数据库端口（1-65535，SQLite 不需要）
    Username string `mapstructure:"username" yaml:"username" json:"username"` // 用户名（SQLite 不需要）
    Password string `mapstructure:"password" yaml:"password" json:"password"` // 密码（SQLite 不需要）
    Database string `mapstructure:"database" yaml:"database" json:"database"` // 数据库名；SQLite 时为文件路径或 ":memory:"
}
```

### 连接池选项（按驱动区分默认值）

用户显式传入选项时以用户值为准（包括显式传入 `0`）；传入负数会返回校验错误。

| 选项函数 | MySQL / PostgreSQL 默认值 | SQLite 默认值 | 说明 |
|---------|--------------------------|--------------|------|
| `WithMaxOpenConns(n)` | `100` | `1` | 最大打开连接数（`0` 表示不限制） |
| `WithMaxIdleConns(n)` | `10` | `1` | 最大空闲连接数（`0` 表示不保留空闲连接） |
| `WithConnMaxLifetime(d)` | `30m` | `0` | 连接最大复用时长（`0` 表示不限） |
| `WithConnMaxIdleTime(d)` | `10m` | `0` | 连接最大空闲时长（`0` 表示不限） |

> **SQLite 文件模式并发提示**：SQLite 默认使用单连接以避免多事务写锁冲突（`SQLITE_BUSY`）。若本地工具服务有高并发读需求，可在 `Database` 中开启 WAL 模式（如 `app.db?_pragma=journal_mode(WAL)`）并显式调大 `WithMaxOpenConns(...)`。

### 通用选项

| 选项函数 | 默认值 | 说明 |
|---------|--------|------|
| `WithConnectTimeout(d)` | `5s` | 建连超时（`0` 表示禁用限制；PostgreSQL 按 libpq/pgx 规范向上取整至整秒；SQLite 忽略） |
| `WithGormConfig(fn)` | nil | 通过回调自定义 `*gorm.Config`（如 `SkipDefaultTransaction`、`TranslateError`、`NamingStrategy`、`PrepareStmt`）；可多次调用，按序执行 |
| `WithGormLogger(l)` | nil | 注入自定义 GORM Logger；若与 `WithGormConfig` 同时提供非 nil Logger，`WithGormLogger` 优先生效 |
| `WithGormPlugins(plugins...)` | 无 | 在 `Open` 后通过 `db.Use` 注册 GORM 插件（如 OTel tracing）；忽略 `nil` 插件，任一注册失败会关闭连接池并返回错误 |

### MySQL 专属选项

| 选项函数 | 默认值 | 说明 |
|---------|--------|------|
| `WithCharset(s)` | `utf8mb4` | 字符集（仅 MySQL 生效） |
| `WithParseTime(b)` | `true` | 自动解析时间类型（仅 MySQL 生效） |
| `WithLoc(s)` | `Local` | 时区，支持 `Asia/Shanghai`、`UTC`、`Local` 等 IANA 名称（仅 MySQL 生效） |
| `WithMysqlReadTimeout(d)` | `0` | 单次 I/O 读超时（`0` 表示不限制） |
| `WithMysqlWriteTimeout(d)` | `0` | 单次 I/O 写超时（`0` 表示不限制） |
| `WithMysqlDefaultStringSize(n)` | `0` | string 字段默认长度（`0` 表示由 GORM MySQL 方言按字段自动决定类型） |
| `WithMysqlDisableDatetimePrecision(b)` | `false` | 禁用 datetime 精度（MySQL 5.6 之前） |
| `WithMysqlDontSupportRenameIndex(b)` | `false` | 使用删除+重建方式重命名索引 |
| `WithMysqlDontSupportRenameColumn(b)` | `false` | 使用 change 语法重命名列 |
| `WithMysqlSkipInitializeWithVersion(b)` | `false` | 跳过自动版本检测 |

### PostgreSQL 专属选项

| 选项函数 | 默认值 | 说明 |
|---------|--------|------|
| `WithPostgresqlSSLMode(s)` | `disable` | SSL 模式 |
| `WithPostgresqlTimeZone(s)` | `Asia/Shanghai` | 时区（须为合法 IANA 时区名称） |
| `WithPostgresqlPreferSimpleProtocol(b)` | `false` | 禁用 Prepared Statement 缓存 |

## 使用场景

### 与项目日志系统集成

搭配 `util/gormlog` 将 tiles logger 适配为 GORM Logger：

```go
import (
    "github.com/CXeon/tiles/db/gormdb"
    "github.com/CXeon/tiles/util/gormlog"
    zapLogger "github.com/CXeon/tiles/logger/zap"
)

log := zapLogger.NewLogger(zapLogger.Config{EnableStdout: true, Level: "info"})

gormLog := gormlog.New(log,
    gormlog.WithSlowThreshold(200*time.Millisecond),
)

client, err := gormdb.New(cfg,
    gormdb.WithGormLogger(gormLog),
)
```

### 自定义 GORM 配置、连接池与健康检查

```go
client, err := gormdb.New(cfg,
    gormdb.WithMaxOpenConns(50),
    gormdb.WithMaxIdleConns(5),
    gormdb.WithConnMaxLifetime(15*time.Minute),
    gormdb.WithConnectTimeout(3*time.Second),
    gormdb.WithGormConfig(func(c *gorm.Config) {
        c.SkipDefaultTransaction = true
        c.TranslateError = true
    }),
)
if err != nil {
    log.Fatal(err)
}
defer client.Close()

ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
defer cancel()
if err := client.Ping(ctx); err != nil {
    log.Fatal(err)
}
```

## OpenTelemetry tracing

通过 `WithGormPlugins` 注册 GORM OTel tracing 插件，自动为 SQL 操作创建 span：

```go
import otelpg "gorm.io/plugin/opentelemetry/tracing"

c, err := gormdb.New(cfg, gormdb.WithGormPlugins(
    otelpg.NewPlugin(otelpg.WithoutQueryVariables()),
))
```

需先 `telemetry.Use(...)` 注册 OTel global 才能生效。

## Client 方法与哨兵错误

- 哨兵错误：`ErrInvalidClient`（对 `nil` 或未初始化的 `*Client` 调用 `Pool()` / `Ping(ctx)` 时返回）

| 方法 | 说明 |
|------|------|
| `GetDB() *gorm.DB` | 返回底层 `*gorm.DB`，执行 ORM 操作；`Client` 为 `nil` 时返回 `nil` |
| `Pool() (*sql.DB, error)` | 返回底层 `*sql.DB`，直接操作连接池 |
| `Ping(ctx context.Context) error` | 检查数据库连接健康状态（`ctx` 为 `nil` 时按 `context.Background()` 处理） |
| `Close() error` | 关闭连接，释放连接池全部资源（对 `nil` / 零值安全且幂等） |

## 运行测试

```bash
go test -race -cover github.com/CXeon/tiles/db/gormdb/... -v
```

## 相关链接

- [GORM 官方文档](https://gorm.io/docs)
- [gormlog 工具](../../util/gormlog/README.md)
- [tiles 项目主页](../../README.md)
