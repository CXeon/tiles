package redis

// Option 是 Redis 客户端的可选配置函数。
type Option func(*options)

type options struct {
	instrumentOTel bool
}

func defaultOptions() *options {
	return &options{}
}

// WithOpenTelemetry 启用 redisotel 的 tracing + metrics 埋点。
// 需先 telemetry.Use(...) 注册 OTel global 才能生效。
func WithOpenTelemetry() Option {
	return func(o *options) {
		o.instrumentOTel = true
	}
}
