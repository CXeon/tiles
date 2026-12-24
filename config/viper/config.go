package viper

import "errors"

// ErrDecodeConfig 在 Unmarshal 或 UnmarshalKey 将配置解码到目标结构体失败时返回，
// 不透传底层解码器的配置明文值。
var ErrDecodeConfig = errors.New("viper config: decode configuration into target failed")

// Config 是 Viper 实现的配置参数。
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
