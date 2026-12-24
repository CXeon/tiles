# Config（配置模块）

提供统一的配置加载与热更新抽象接口，屏蔽本地文件与远程配置中心的差异。

## 接口定义

```go
type Config interface {
	// Load 从配置源加载配置（必须首先调用）。
	// 首次加载成功后再次调用应为幂等 no-op；客户端已关闭时返回 ErrClientClosed。
	Load(ctx context.Context) error

	// Has 检查指定 key 是否存在（支持 "." 分隔的嵌套路径）。
	// 未调用 Load 时返回 ErrNotLoaded。
	Has(key string) (bool, error)

	// Get 系列方法通过 key 读取配置值（支持 "." 分隔的嵌套路径）。
	// 未调用 Load 时返回 ErrNotLoaded；key 不存在时返回 ErrKeyNotFound；
	// 强类型方法在值无法转换为目标类型时返回 ErrTypeMismatch（错误文本不得携带配置值）。
	Get(key string) (any, error)
	GetString(key string) (string, error)
	GetInt(key string) (int, error)
	GetBool(key string) (bool, error)
	GetFloat64(key string) (float64, error)

	// Unmarshal 将整个配置反序列化到结构体（需 mapstructure tag）。
	// 未调用 Load 时返回 ErrNotLoaded。
	Unmarshal(v any) error
	// UnmarshalKey 将指定 key 下的子配置反序列化到结构体。
	// 未调用 Load 时返回 ErrNotLoaded；key 不存在时返回 ErrKeyNotFound。
	UnmarshalKey(key string, v any) error

	// Watch 注册配置变更回调，Load 后可调用，生命周期随 Close 结束。
	// 未调用 Load 时返回 ErrNotLoaded；客户端已关闭时返回 ErrClientClosed。
	// 回调执行时 Get*/Unmarshal* 必须已反映新配置，且回调内再次调用读方法不得死锁。
	Watch(handler ChangeHandler) error

	// Close 停止监听并释放资源（幂等）。
	Close(ctx context.Context) error
}
```

## 变更事件

```go
type ChangeEvent struct {
	Changes []Change // 精确变更列表，为空表示整体重载
}

// Change 仅携带键路径与变更类型，不携带配置值，避免敏感信息在事件日志中意外泄露。
type Change struct {
	Key        string
	ChangeType ChangeType // "added" | "modified" | "deleted"
}
```

## 快速开始

以 Viper 实现为例：

```go
import (
	"context"
	"log"

	baseConfig "github.com/CXeon/tiles/config"
	viperConfig "github.com/CXeon/tiles/config/viper"
)

cfg := viperConfig.New(viperConfig.Config{
	ConfigPaths: []string{"./configs"},
	ConfigName:  "app",
	ConfigType:  "yaml",
})

if err := cfg.Load(context.Background()); err != nil {
	log.Fatal(err)
}
defer cfg.Close(context.Background())

// 读取配置
host, err := cfg.GetString("database.host")
if err != nil {
	log.Fatal(err)
}
port, err := cfg.GetInt("database.port")
if err != nil {
	log.Fatal(err)
}

// 反序列化到结构体
type DBConfig struct {
	Host string `mapstructure:"host"`
	Port int    `mapstructure:"port"`
}
var dbCfg DBConfig
if err := cfg.UnmarshalKey("database", &dbCfg); err != nil {
	log.Fatal(err)
}

// 监听变更（Change 不含配置值，在回调中按需重新读取）
if err := cfg.Watch(func(event *baseConfig.ChangeEvent) {
	for _, change := range event.Changes {
		log.Printf("[%s] %s", change.ChangeType, change.Key)
	}
}); err != nil {
	log.Fatal(err)
}
```

## 可用实现

| 实现 | 包路径 | 特点 | 文档 |
|------|--------|------|------|
| **Viper** | `github.com/CXeon/tiles/config/viper` | 本地文件（YAML/JSON/TOML）+ 局部 `.env`/环境变量覆盖，基于 fsnotify 热更新；注意 Viper 会将 key 强制转小写 | [文档](viper/README.md) |
| **Configctl** | `github.com/CXeon/tiles/config/configctl` | 对接独立项目 [configctl](https://github.com/CXeon/configctl) 的 `v1` 协议客户端（底层基于 etcd）：读取不可变 release 并监听 `active` 指针原子切换，支持本地快照容灾与热更新（key 区分大小写） | [文档](configctl/README.md) |

Configctl 客户端与独立发布器 [**configctl**](https://github.com/CXeon/configctl) 之间通过版本化 etcd 分发协议（`v1`，固定前缀 `/configctl/v1`）解耦，两仓零代码依赖。面向运维人员的仓库布局与发布命令指南见 [configctl 仓库](https://github.com/CXeon/configctl)。

## 错误变量

| 变量 | 说明 |
|------|------|
| `ErrNotLoaded` | 未调用 `Load(ctx)` 就读取配置或注册 `Watch` |
| `ErrKeyNotFound` | 指定 key 不存在（或 `UnmarshalKey` 目标值为 `null`） |
| `ErrClientClosed` | 客户端关闭后继续调用 `Load(ctx)` 或 `Watch` |
| `ErrTypeMismatch` | 强类型 `Get*` 无法将配置值转换为目标类型（错误文本不含配置值） |

## 相关链接

- [Viper 实现](viper/README.md)
- [Configctl 实现](configctl/README.md)
- [configctl 发布器（独立仓库）](https://github.com/CXeon/configctl)
- [tiles 项目主页](../README.md)
