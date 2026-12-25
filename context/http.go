package context

import (
	"context"
	"net/http"
	"strings"
)

// ExtractHTTPHeaders 从入站 HTTP Header 提取标准元数据并整体覆盖绑定到返回的新 context.Context。
//
// 读取 HeaderEnv、HeaderCluster、HeaderUserID、HeaderColor 并对值执行 strings.TrimSpace；
// ctx 为 nil 时自动使用 context.Background()，headers 为 nil 时视为全空 Header 并清空祖先残留 Meta。
//
// 安全提示：本函数无条件信任入站请求头中的 X-User-Id 等字段，仅应在会强制剥离或覆写客户端伪造头的
// 可信网关（如 Traefik ForwardAuth）之后使用；切勿在直接暴露公网且无网关清洗的服务入口信任 X-User-Id。
func ExtractHTTPHeaders(ctx context.Context, headers http.Header) context.Context {
	meta := Meta{
		Env:     strings.TrimSpace(headers.Get(HeaderEnv)),
		Cluster: strings.TrimSpace(headers.Get(HeaderCluster)),
		UserID:  strings.TrimSpace(headers.Get(HeaderUserID)),
		Color:   strings.TrimSpace(headers.Get(HeaderColor)),
	}
	return WithMeta(ctx, meta)
}

// InjectHTTPHeaders 将 ctx 中非空的标准元数据字段通过 headers.Set 写入出站 HTTP Header。
//
// 空字段不会写入（不输出空值 Header，也不删除 headers 上已有键）；
// ctx 为 nil 或 headers 为 nil 时安全忽略。
func InjectHTTPHeaders(ctx context.Context, headers http.Header) {
	if ctx == nil || headers == nil {
		return
	}
	m := From(ctx)
	if m.Env != "" {
		headers.Set(HeaderEnv, m.Env)
	}
	if m.Cluster != "" {
		headers.Set(HeaderCluster, m.Cluster)
	}
	if m.UserID != "" {
		headers.Set(HeaderUserID, m.UserID)
	}
	if m.Color != "" {
		headers.Set(HeaderColor, m.Color)
	}
}

type transport struct {
	base http.RoundTripper
}

// NewTransport 返回包装 base 的 http.RoundTripper，自动将 req.Context() 中的非空元数据注入出站 HTTP Header。
//
// 当 base 为 nil 时回退使用 http.DefaultTransport。
// 遵循 http.RoundTripper 契约：绝不原地修改入参 req 及其 Header，也不会覆盖调用方显式设置的非空 Header
// （例如通过 rpc/http.WithHeader 指定的覆盖值）；无须补写任何 Header 时直接透传原始 req。
// 返回的 Transport 会转发 CloseIdleConnections() 到底层 base。
func NewTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{base: base}
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return t.base.RoundTrip(req)
	}

	m := From(req.Context())
	if m.IsZero() {
		return t.base.RoundTrip(req)
	}

	needEnv := m.Env != "" && req.Header.Get(HeaderEnv) == ""
	needCluster := m.Cluster != "" && req.Header.Get(HeaderCluster) == ""
	needUserID := m.UserID != "" && req.Header.Get(HeaderUserID) == ""
	needColor := m.Color != "" && req.Header.Get(HeaderColor) == ""
	if !needEnv && !needCluster && !needUserID && !needColor {
		return t.base.RoundTrip(req)
	}

	cloned := req.Clone(req.Context())
	if cloned.Header == nil {
		cloned.Header = make(http.Header)
	}
	if needEnv {
		cloned.Header.Set(HeaderEnv, m.Env)
	}
	if needCluster {
		cloned.Header.Set(HeaderCluster, m.Cluster)
	}
	if needUserID {
		cloned.Header.Set(HeaderUserID, m.UserID)
	}
	if needColor {
		cloned.Header.Set(HeaderColor, m.Color)
	}
	return t.base.RoundTrip(cloned)
}

// CloseIdleConnections 将空闲连接清理请求转发到底层 RoundTripper（如 *http.Transport）。
func (t *transport) CloseIdleConnections() {
	type closeIdler interface {
		CloseIdleConnections()
	}
	if ci, ok := t.base.(closeIdler); ok {
		ci.CloseIdleConnections()
	}
}
