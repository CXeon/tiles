// Package noop 提供 telemetry.Client 的空实现，用于禁用遥测与测试。
package noop

import (
	"context"

	"github.com/CXeon/tiles/telemetry"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type noopClient struct{}

// New 返回一个不产生任何遥测数据的 telemetry.Client。
func New() telemetry.Client {
	return noopClient{}
}

func (noopClient) TracerProvider() trace.TracerProvider      { return trace.NewNoopTracerProvider() }
func (noopClient) MeterProvider() metric.MeterProvider       { return metricnoop.NewMeterProvider() }
func (noopClient) Propagator() propagation.TextMapPropagator { return propagation.NewCompositeTextMapPropagator() }
func (noopClient) TraceID(context.Context) string            { return "" }
func (noopClient) Shutdown(context.Context) error            { return nil }
