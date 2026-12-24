package config

import (
	"context"
	"errors"
)

var (
	ErrNotLoaded    = errors.New("config not loaded, call Load() first")
	ErrKeyNotFound  = errors.New("config key not found")
	ErrClientClosed = errors.New("config client closed")
	ErrTypeMismatch = errors.New("config value type mismatch")
)

type ChangeType string

const (
	ChangeTypeAdded    ChangeType = "added"
	ChangeTypeModified ChangeType = "modified"
	ChangeTypeDeleted  ChangeType = "deleted"
)

// Change 表示单个配置项的变更。仅携带键路径与变更类型，不携带配置值，
// 避免敏感配置在事件日志中意外泄露；业务应在回调中重新读取或反序列化。
type Change struct {
	Key        string
	ChangeType ChangeType
}

// ChangeEvent 是配置变更事件，Changes 为空表示整体重载。
type ChangeEvent struct {
	Changes []Change
}

type ChangeHandler func(event *ChangeEvent)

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

	// Unmarshal 将整个配置反序列化到结构体。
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

// Scope 标识一份配置在配置中心中的位置：Env/Cluster/Company/Project 圈定
// 项目子树，Service/Color/Namespace 圈定具体的服务配置文件。
type Scope struct {
	Env       string
	Cluster   string
	Company   string
	Project   string
	Service   string
	Color     string
	Namespace string
}
