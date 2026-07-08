// Package noop 提供 telemetry.Client 的空实现，用于禁用遥测与测试。
package noop

import (
	"context"

	"github.com/CXeon/tiles/telemetry"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

type noopClient struct {
	tp   trace.TracerProvider
	mp   metric.MeterProvider
	prop propagation.TextMapPropagator
}

// New 返回一个不产生任何遥测数据的 telemetry.Client。
func New() telemetry.Client {
	return noopClient{
		tp:   tracenoop.NewTracerProvider(),
		mp:   metricnoop.NewMeterProvider(),
		prop: propagation.NewCompositeTextMapPropagator(),
	}
}

func (c noopClient) TracerProvider() trace.TracerProvider      { return c.tp }
func (c noopClient) MeterProvider() metric.MeterProvider       { return c.mp }
func (c noopClient) Propagator() propagation.TextMapPropagator { return c.prop }
func (c noopClient) TraceID(context.Context) string            { return "" }
func (c noopClient) Shutdown(context.Context) error            { return nil }
