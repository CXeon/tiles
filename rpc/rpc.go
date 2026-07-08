package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	ErrPathRequired    = errors.New("path is required, use WithPath()")
	ErrResolverFailed  = errors.New("resolver failed to resolve service address")
	ErrInvalidResponse = errors.New("invalid response")
)

// Resolver 将服务名解析为 base URL（如 "http://192.168.1.1:8080"）
// 调用方可用 registry.Client 实现此接口，rpc 包不直接依赖 registry
type Resolver interface {
	Resolve(ctx context.Context, company, project, service, color string) (string, error)
}

// CallOption 修改单次调用的选项
type CallOption func(*CallOptions)

// CallOptions 聚合单次 Invoke 调用的所有选项
type CallOptions struct {
	Path    string
	Headers map[string]string
	Query   map[string]string
	Timeout time.Duration
}

// Response 是服务间通信的统一响应包络
// Code == 0 表示成功；非零为业务错误
type Response struct {
	Code    uint            `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// ResponseError 表示服务端返回了业务错误（HTTP 200 但 Code != 0）
type ResponseError struct {
	Code    uint
	Message string
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// Client 是通用 RPC 客户端接口
type Client interface {
	Invoke(ctx context.Context, method string, req, resp any, opts ...CallOption) error
	Close(ctx context.Context) error
}
