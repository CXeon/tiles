package registry

import (
	"context"
	"errors"
)

// 标准错误变量
var (
	ErrServiceNotFound           = errors.New("service not found in cache")
	ErrNotRegistered             = errors.New("service not registered")
	ErrInvalidEndpoint           = errors.New("endpoint is nil or invalid")
	ErrAlreadyRegistered         = errors.New("registry client is already registered")
	ErrInstanceIDConflict        = errors.New("registry instance ID already exists")
	ErrRegistrationOwnershipLost = errors.New("registry registration ownership lost")
	ErrInvalidDiscoveryScope     = errors.New("invalid discovery scope")
	ErrDiscoveryRequired         = errors.New("discover required before watch")
	ErrInvalidServiceTarget      = errors.New("invalid service target")
	ErrClientClosed              = errors.New("registry client is closed")
)

type Client interface {
	Register(ctx context.Context, endpoint Endpoint) (Endpoint, error)

	Deregister(ctx context.Context) error

	// Discover 一次性拉取当前项目和追加项目作用域内的实例列表，
	// 并保存每个作用域用于后续 Watch 的 revision checkpoint。
	Discover(ctx context.Context, additionalScopes ...DiscoveryScope) (CompanyRegistry, error)

	// Watch 从对应 Discover checkpoint 开始订阅实例变更；
	// 每个请求作用域都必须在当前注册代次成功 Discover。
	Watch(ctx context.Context, additionalScopes ...DiscoveryScope) error

	// Update(ctx context.Context, endpoint *Endpoint) error

	GetService(ctx context.Context, target ServiceTarget) (Endpoint, error)

	Close(ctx context.Context) error
}
