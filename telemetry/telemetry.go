// Package telemetry 定义 tiles 的遥测抽象与 global 能力。
// 根包只放接口和 global 封装；具体实现（OTLP HTTP、noop、otelgin）在子包。
package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Client 抽象 tiles 的遥测生命周期与能力边界。
// 不重新包装 OTel 官方 Tracer/Span/Meter 接口。
type Client interface {
	TracerProvider() trace.TracerProvider
	MeterProvider() metric.MeterProvider
	Propagator() propagation.TextMapPropagator
	TraceID(ctx context.Context) string
	Shutdown(ctx context.Context) error
}
