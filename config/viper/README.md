# Config - Viper Implementation

基于 [spf13/viper](https://github.com/spf13/viper)（`v1.21.0`）与 [go-viper/mapstructure/v2](https://github.com/go-viper/mapstructure/v2) 实现的本地配置文件加载器，实现 [`config.Config`](../config.go) 接口。

## 特性

- **多格式支持**：基于 `spf13/viper v1.21.0` 支持 YAML、JSON、TOML、ENV 等格式的主配置文件，并使用 `go-viper/mapstructure/v2` 完成结构体反序列化
- **不可变快照并发安全**：配置加载与热更新均构造全新的不可变配置快照，读操作无锁/短锁读取快照并返回深拷贝副本，完全并发安全；在 `Watch` 回调中调用读方法不会死锁
- **局部 `.env` 与隔离环境变量覆盖**：支持通过 `EnvFile` 加载指定 `.env` 文件，解析结果仅作用于当前配置实例，不写入全局进程环境变量（`os.Environ`），避免污染同一进程内的其他模块或实例
- **自管可关闭 `fsnotify` 热更新**：通过自建 `fsnotify` 目录监听、防抖与独立异步事件队列实现热更新（兼容 macOS/kqueue 下的 symlink 原子替换，如 K8s ConfigMap 挂载更新），`Close(ctx)` 可干净停止监听协程并释放全部资源
- **无值变更事件**：`ChangeEvent` 仅报告 `Key` 与 `ChangeType`（`added` / `modified` / `deleted`），不携带配置明文，避免敏感信息在事件日志中意外泄露
- **错误脱敏**：配置文件解析失败、`.env` 语法错误、类型转换失败（`ErrTypeMismatch`）及结构体解码失败（`ErrDecodeConfig`）均经过脱敏处理，绝不把配置文件或 `.env` 中的明文内容带入错误文本

## 核心规则：主配置文件声明全量有效键

**主配置文件必须存在且声明所有有效配置键。**

- 不再支持缺失主配置文件的空配置模式（已移除 `AllowMissingFile`），`ConfigName` 必填且对应的主配置文件必须存在于 `ConfigPaths` 中，否则 `Load(ctx)` 返回错误。
- `.env` 文件（`EnvFile`）与进程环境变量（`DisableAutoEnv == false` 时）**仅用于覆盖主配置文件中已声明的对应叶子 key**，不会凭空新增主配置文件里未声明的键。
- 覆盖优先级：**进程环境变量（未禁用时） > `EnvFile` 指定的 `.env` 文件 > 主配置文件**。
- 覆盖仅作用于叶子配置项，不会用同名标量环境变量替换整个容器对象（例如设置了 `APP_DATABASE` 不会覆盖 `database` 整棵子树）。

对于数据库密码、API Key 等不适合直接明文写入版本库的敏感字段，应在主配置文件中声明占位键（如 `""` 或 `null`），再由 `.env` 或进程环境变量注入实际值：

```yaml
# configs/config.yaml
database:
  host: "127.0.0.1"
  port: 5432
  password: "" # 必须先在主配置文件中声明占位键，再由环境变量或 .env 覆盖
```

## 快速开始

```go
package main

import (
	"context"
	"errors"
	"log"
	"time"

	baseConfig "github.com/CXeon/tiles/config"
	viperConfig "github.com/CXeon/tiles/config/viper"
)

type DatabaseConfig struct {
	Host     string        `mapstructure:"host"`
	Port     int           `mapstructure:"port"`
	Password string        `mapstructure:"password"`
	Timeout  time.Duration `mapstructure:"timeout"`
}

func main() {
	ctx := context.Background()

	// 创建配置实例（不直接执行 I/O）
	cfg := viperConfig.New(viperConfig.Config{
		ConfigPaths: []string{".", "./configs"},
		ConfigName:  "config",
		ConfigType:  "yaml",
		EnvPrefix:   "APP",
		EnvFile:     ".env.local",
	})

	// 1. 加载配置（必须在读取和 Watch 前调用）
	if err := cfg.Load(ctx); err != nil {
		log.Fatal(err)
	}
	defer cfg.Close(context.Background())

	// 2. 检查键是否存在
	hasTLS, err := cfg.Has("database.tls")
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("has database.tls: %v", hasTLS)

	// 3. 读取强类型配置值（所有读方法均返回 (T, error)）
	host, err := cfg.GetString("database.host")
	if err != nil {
		log.Fatal(err)
	}
	port, err := cfg.GetInt("database.port")
	if err != nil {
		if errors.Is(err, baseConfig.ErrTypeMismatch) {
			log.Fatalf("database.port 类型不匹配: %v", err)
		}
		log.Fatal(err)
	}
	log.Printf("database endpoint: %s:%d", host, port)

	// 4. 反序列化到结构体（沿用 mapstructure tag）
	var dbCfg DatabaseConfig
	if err := cfg.UnmarshalKey("database", &dbCfg); err != nil {
		if errors.Is(err, viperConfig.ErrDecodeConfig) {
			log.Fatalf("database 配置解码失败: %v", err)
		}
		log.Fatal(err)
	}

	// 5. 注册热更新回调（Change 仅携带 Key 与 ChangeType，需在回调内重新读取）
	if err := cfg.Watch(func(event *baseConfig.ChangeEvent) {
		for _, change := range event.Changes {
			log.Printf("config changed: key=%s type=%s", change.Key, change.ChangeType)
		}
		var updated DatabaseConfig
		if err := cfg.UnmarshalKey("database", &updated); err != nil {
			log.Printf("reload database config failed: %v", err)
			return
		}
		log.Printf("reloaded database host=%s port=%d", updated.Host, updated.Port)
	}); err != nil {
		log.Fatal(err)
	}
}
```

## 配置说明

### `Config` 结构体

```go
type Config struct {
	// ConfigPaths 是配置文件搜索路径，默认为 ["."]。
	ConfigPaths []string
	// ConfigName 是配置文件名（不含扩展名，必填），如 "config"。
	ConfigName string
	// ConfigType 是文件类型："yaml"、"json"、"toml"、"env" 等，默认 "yaml"。
	ConfigType string
	// EnvPrefix 是环境变量前缀，如 "APP" -> APP_DATABASE_HOST。
	EnvPrefix string
	// DisableAutoEnv 为 true 时禁用进程环境变量自动覆盖。
	// 默认 false，即默认用进程环境变量覆盖主配置文件中已声明的对应 key。
	DisableAutoEnv bool
	// EnvFile 是显式指定的 .env 文件路径，仅用于覆盖主配置文件中已声明的对应 key。
	// 空字符串表示不加载任何 .env 文件；非空路径不存在或解析失败时 Load 返回错误。
	// .env 内容仅作用于当前实例，不会写入全局进程环境变量。
	EnvFile string
}
```

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `ConfigPaths` | `[]string` | `["."]` | 配置文件搜索目录列表；`New` 时会进行深拷贝 |
| `ConfigName` | `string` | 无（必填） | 主配置文件名（不含扩展名）；为空或文件不存在时 `Load` 返回错误 |
| `ConfigType` | `string` | `"yaml"` | 配置文件格式，如 `"yaml"`、`"json"`、`"toml"`、`"env"` |
| `EnvPrefix` | `string` | `""` | 环境变量前缀（自动转大写并拼接 `_`）；为空时直接匹配全大写下划线键名，如 `DATABASE_HOST` |
| `DisableAutoEnv` | `bool` | `false` | 为 `true` 时禁用进程环境变量自动覆盖；默认 `false`（启用自动覆盖） |
| `EnvFile` | `string` | `""` | 显式 `.env` 文件路径。为空时不加载任何 `.env` 文件；非空时文件必须存在且语法合法，内容仅作用于当前实例，不修改 `os.Environ` |

> **说明**：构造器 `viper.New(cfg)` 只保存配置拷贝与默认参数，不触发文件读取或环境变量解析；`Load(ctx)` 成功后再次调用为幂等 no-op，客户端调用 `Close(ctx)` 后再调用 `Load(ctx)` 或 `Watch(...)` 会返回 `config.ErrClientClosed`。

### 方法与结构体反序列化

| 方法 | 说明 |
|------|------|
| `Load(ctx context.Context) error` | 读取主配置文件与 `EnvFile` 并构建不可变快照；幂等，`Close` 后返回 `config.ErrClientClosed` |
| `Has(key string) (bool, error)` | 检查指定 key（`.` 分隔嵌套路径）是否在主配置中声明 |
| `Get(key string) (any, error)` | 返回对应配置值（容器节点返回应用环境变量覆盖后的深拷贝） |
| `GetString(key string) (string, error)` | 读取并转换为 `string` |
| `GetInt(key string) (int, error)` | 读取并转换为 `int` |
| `GetBool(key string) (bool, error)` | 读取并转换为 `bool` |
| `GetFloat64(key string) (float64, error)` | 读取并转换为 `float64` |
| `Unmarshal(v any) error` | 将整份有效配置（含环境变量覆盖）反序列化到结构体 |
| `UnmarshalKey(key string, v any) error` | 将指定 `key` 下的子配置反序列化到结构体；`key` 不存在或值为 `nil` 返回 `config.ErrKeyNotFound` |
| `Watch(handler config.ChangeHandler) error` | 注册变更回调并按需启动 `fsnotify` 监听；回调仅在有效配置发生变更时异步投递 |
| `Close(ctx context.Context) error` | 幂等停止文件监听与事件队列，释放资源 |

`Unmarshal` 与 `UnmarshalKey` 使用 `go-viper/mapstructure/v2` 解码，沿用 Viper 原生默认的 `mapstructure` tag（默认开启 `WeaklyTypedInput`，并内置 `time.Duration` 字符串解析与逗号分隔字符串转切片等 decode hook）。目标结构体的字段 tag 请使用 `` `mapstructure:"..."` ``。

### 错误变量

| 变量 | 来源包 | 触发场景 |
|------|--------|----------|
| `config.ErrNotLoaded` | `github.com/CXeon/tiles/config` | 未调用 `Load(ctx)` 就调用 `Has` / `Get*` / `Unmarshal*` / `Watch` |
| `config.ErrKeyNotFound` | `github.com/CXeon/tiles/config` | 查询的 `key` 未在主配置文件中声明，或 `UnmarshalKey` 对应的配置有效值为 `nil` |
| `config.ErrClientClosed` | `github.com/CXeon/tiles/config` | 客户端调用 `Close(ctx)` 后再调用 `Load(ctx)` 或 `Watch` |
| `config.ErrTypeMismatch` | `github.com/CXeon/tiles/config` | `GetString` / `GetInt` / `GetBool` / `GetFloat64` 无法将配置值转换为目标类型 |
| `viper.ErrDecodeConfig` | `github.com/CXeon/tiles/config/viper` | `Unmarshal` 或 `UnmarshalKey` 解码到目标结构体失败 |

## 使用场景

### 纯文件模式（禁用进程环境变量覆盖）

若希望配置完全由主配置文件决定、不受运行环境中的进程环境变量干扰，可将 `DisableAutoEnv` 设为 `true`：

```go
cfg := viperConfig.New(viperConfig.Config{
	ConfigPaths:    []string{"./configs"},
	ConfigName:     "app",
	ConfigType:     "yaml",
	DisableAutoEnv: true,
})
if err := cfg.Load(context.Background()); err != nil {
	log.Fatal(err)
}
```

### 主配置文件 + `.env` + 进程环境变量叠加

适用于本地开发与容器化部署：主配置文件提供结构与非敏感默认值，并为敏感项保留占位键；本地开发使用 `EnvFile` 覆盖，生产环境通过进程环境变量覆盖（进程环境变量优先级高于 `.env`）：

```go
cfg := viperConfig.New(viperConfig.Config{
	ConfigPaths: []string{"./configs"},
	ConfigName:  "app",
	ConfigType:  "yaml",
	EnvPrefix:   "APP",        // APP_DATABASE_PASSWORD 覆盖 database.password
	EnvFile:     ".env.local", // 不写入 os.Environ，仅作用于当前 cfg 实例
})
if err := cfg.Load(context.Background()); err != nil {
	log.Fatal(err)
}

password, err := cfg.GetString("database.password")
if err != nil {
	log.Fatal(err)
}
_ = password
```

### Watch 热更新

`ChangeEvent` 中的 `Change` 仅包含 `Key` 与 `ChangeType`（不携带 `OldValue` / `NewValue`），回调触发时新快照已经生效，直接在回调中重新调用 `Get*` 或 `UnmarshalKey` 即可获取最新有效配置（含环境变量覆盖）：

```go
if err := cfg.Watch(func(event *baseConfig.ChangeEvent) {
	for _, change := range event.Changes {
		switch change.ChangeType {
		case baseConfig.ChangeTypeAdded:
			log.Printf("config added: %s", change.Key)
		case baseConfig.ChangeTypeModified:
			log.Printf("config modified: %s", change.Key)
		case baseConfig.ChangeTypeDeleted:
			log.Printf("config deleted: %s", change.Key)
		}
	}

	// 重新读取最新配置（并发安全，不会死锁）
	var dbCfg DatabaseConfig
	if err := cfg.UnmarshalKey("database", &dbCfg); err != nil {
		log.Printf("re-unmarshal database failed: %v", err)
		return
	}
	applyDatabaseConfig(dbCfg)
}); err != nil {
	log.Fatal(err)
}
```

> **注意**：`Watch` 监听的是主配置文件变更；对于已被进程环境变量或 `EnvFile` 覆盖的叶子键，如果主配置文件中修改了它的底层值而有效覆盖值未变，不会误触发 `ChangeTypeModified`。

## 注意事项：配置键名大小写

`spf13/viper` 在读取并解析配置文件时，会**将配置树中所有的键名（key）强制转为小写**（例如 YAML 中的 `Server.HttpPort` 或 `Users.Alice` 在加载后会变成 `server.httpport` 和 `users.alice`）。相应地，`Has`、`Get*`、`UnmarshalKey` 在查找配置键时也不区分大小写。

因此，如果配置中包含需要**严格区分大小写**的动态业务标识（例如区分大小写的 Tenant ID、User ID、AppKey 或路由标识），**切勿直接作为 YAML/JSON map 的键名使用**，而应改用**对象数组**，将业务 ID 作为结构体字段的值来保存（字段值中的大小写不会被修改）：

```yaml
# 不推荐：map 键名 "AcmeCorp" 会被 viper 强制降为小写 "acmecorp"
tenants:
  AcmeCorp:
    rate_limit: 100

# 推荐：改用对象数组，字段值 "AcmeCorp" 的大小写会被完整保留
tenants:
  - id: "AcmeCorp"
    rate_limit: 100
```

此外，需要注意的是，`spf13/viper` 在解析与键枚举时会**忽略空的嵌套 map**（例如 `section: {}`），这类空 map 不会保留在配置快照中（`Has("section")` 会返回 `false`）。如需在主配置文件中预留占位项，请声明具体的叶子键或显式占位值（如 `placeholder: ""`）。

## 运行校验与测试

```bash
go vet ./config ./config/viper/...
go test -race -count=1 ./config/viper/... -v
```

## 相关链接

- [spf13/viper](https://github.com/spf13/viper)
- [go-viper/mapstructure/v2](https://github.com/go-viper/mapstructure/v2)
- [Config 接口定义](../config.go)
