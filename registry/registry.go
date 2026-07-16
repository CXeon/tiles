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
	ErrInvalidServiceTarget      = errors.New("invalid service target")
	ErrClientClosed              = errors.New("registry client is closed")
	ErrEmptyService              = errors.New("service name cannot be empty")
	ErrEmptyServices             = errors.New("services is empty")
	ErrEmptyCompanyOrProject     = errors.New("company or project cannot be empty")
	ErrCurrentEndpointNil        = errors.New("currentEndpoint is nil, cannot determine isolation context")
	ErrComProjEmpty              = errors.New("ComProj cannot be empty")
)

type Client interface {
	Register(ctx context.Context, endpoint Endpoint) (Endpoint, error)

	Deregister(ctx context.Context) error

	// Discover 一次性拉取当前项目和追加项目作用域内的实例列表。
	Discover(ctx context.Context, additionalScopes ...DiscoveryScope) (CompanyRegistry, error)

	// Watch 订阅当前项目和追加项目作用域内的实例变更。
	Watch(ctx context.Context, additionalScopes ...DiscoveryScope) error

	// Update(ctx context.Context, endpoint *Endpoint) error

	GetService(ctx context.Context, target ServiceTarget) (Endpoint, error)

	Close(ctx context.Context) error
}
