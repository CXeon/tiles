package telemetry

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
)

var (
	globalMu     sync.RWMutex
	globalClient Client
)

// Use 注册 client 为全局，并把它持有的 provider/propagator 写入 OTel global，
// 使 otelhttp/otelgin/redisotel 等自动埋点生效。
func Use(client Client) {
	globalMu.Lock()
	defer globalMu.Unlock()
	globalClient = client
	if client != nil {
		otel.SetTracerProvider(client.TracerProvider())
		otel.SetMeterProvider(client.MeterProvider())
		otel.SetTextMapPropagator(client.Propagator())
	}
}

// Shutdown 关闭当前 global client；幂等（无 client / 已 shutdown → nil）。
func Shutdown(ctx context.Context) error {
	globalMu.Lock()
	c := globalClient
	globalClient = nil
	globalMu.Unlock()
	if c == nil {
		return nil
	}
	return c.Shutdown(ctx)
}

// Current 返回当前 global client（测试与高级用途）；业务代码不应依赖。
func Current() Client {
	globalMu.RLock()
	defer globalMu.RUnlock()
	return globalClient
}
