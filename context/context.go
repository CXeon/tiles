// Package context 提供基于标准 context.Context 的不可变微服务链路元数据存取与透传能力。
package context

import "context"

// 标准 HTTP Header 名称，供网关路由、鉴权中间件及服务间透传使用。
// 分布式追踪 TraceID 不再由此包承载，请使用 github.com/CXeon/tiles/telemetry.TraceID(ctx)。
const (
	HeaderEnv     = "X-Env"
	HeaderCluster = "X-Cluster"
	HeaderUserID  = "X-User-Id"
	HeaderColor   = "X-Color"
)

type metaKey struct{}

// Meta 保存微服务请求链路中的标准元数据。
//
// Meta 是不可变值类型（按值存储与返回），零值合法，且支持直接使用 == 比较。
// 跨包构造时请始终使用带字段名的结构体字面量（如 Meta{Env: "prod"}），
// 以便未来向后兼容地新增标准字段。
type Meta struct {
	Env     string
	Cluster string
	UserID  string
	Color   string
}

// IsZero 报告 Meta 的所有标准字段是否均为空字符串。
func (m Meta) IsZero() bool {
	return m == (Meta{})
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// WithMeta 将完整的 Meta 绑定到返回的新 context.Context 中，整体覆盖祖先中的旧 Meta。
// 若 ctx 为 nil，自动使用 context.Background()。
func WithMeta(ctx context.Context, meta Meta) context.Context {
	return context.WithValue(normalizeContext(ctx), metaKey{}, meta)
}

// WithEnv 返回携带新 Env 值的子 context.Context，保留其余字段且不修改父 context。
// 传入值原样保存，不做空白修剪。
func WithEnv(ctx context.Context, env string) context.Context {
	m := From(ctx)
	m.Env = env
	return WithMeta(ctx, m)
}

// WithCluster 返回携带新 Cluster 值的子 context.Context，保留其余字段且不修改父 context。
// 传入值原样保存，不做空白修剪。
func WithCluster(ctx context.Context, cluster string) context.Context {
	m := From(ctx)
	m.Cluster = cluster
	return WithMeta(ctx, m)
}

// WithUserID 返回携带新 UserID 值的子 context.Context，保留其余字段且不修改父 context。
// 传入值原样保存，不做空白修剪。
func WithUserID(ctx context.Context, userID string) context.Context {
	m := From(ctx)
	m.UserID = userID
	return WithMeta(ctx, m)
}

// WithColor 返回携带新 Color 值的子 context.Context，保留其余字段且不修改父 context。
// 传入值原样保存，不做空白修剪。
func WithColor(ctx context.Context, color string) context.Context {
	m := From(ctx)
	m.Color = color
	return WithMeta(ctx, m)
}

// Lookup 从 ctx 中提取 Meta，并用第二个返回值区分“未挂载”（false）与“显式挂载了空 Meta”（true）。
// 可穿透任意 context.WithTimeout / WithCancel / WithValue / OTel span 包装；ctx 为 nil 时返回 (Meta{}, false)。
func Lookup(ctx context.Context) (Meta, bool) {
	if ctx == nil {
		return Meta{}, false
	}
	m, ok := ctx.Value(metaKey{}).(Meta)
	return m, ok
}

// From 从 ctx 中提取 Meta；若 ctx 为 nil 或未挂载 Meta，返回零值 Meta{}。
func From(ctx context.Context) Meta {
	m, _ := Lookup(ctx)
	return m
}

// Env 返回 ctx 中的环境标识；不存在时返回 ""。
func Env(ctx context.Context) string {
	return From(ctx).Env
}

// Cluster 返回 ctx 中的集群标识；不存在时返回 ""。
func Cluster(ctx context.Context) string {
	return From(ctx).Cluster
}

// UserID 返回 ctx 中的当前用户 ID；不存在时返回 ""。
func UserID(ctx context.Context) string {
	return From(ctx).UserID
}

// Color 返回 ctx 中的染色标识；不存在时返回 ""。
func Color(ctx context.Context) string {
	return From(ctx).Color
}
