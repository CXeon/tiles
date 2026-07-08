package otlphttp

import (
	"context"
	"errors"

	"github.com/CXeon/tiles/telemetry"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

type client struct {
	tp         *sdktrace.TracerProvider
	mp         *sdkmetric.MeterProvider
	propagator propagation.TextMapPropagator
}

// New 构造 OTLP HTTP telemetry client。永远构建真实 OTLP client；
// 禁用遥测请由业务方直接 telemetry.Use(noop.New())，不在此分支。
func New(ctx context.Context, cfg Config) (telemetry.Client, error) {
	cfg, err := cfg.validate()
	if err != nil {
		return nil, err
	}
	res, err := buildResource(cfg)
	if err != nil {
		return nil, err
	}
	tp, err := buildTracerProvider(ctx, cfg, res)
	if err != nil {
		return nil, err
	}
	mp, err := buildMeterProvider(ctx, cfg, res)
	if err != nil {
		_ = tp.Shutdown(ctx)
		return nil, err
	}
	return &client{
		tp:         tp,
		mp:         mp,
		propagator: buildPropagator(),
	}, nil
}

func (c *client) TracerProvider() trace.TracerProvider      { return c.tp }
func (c *client) MeterProvider() metric.MeterProvider       { return c.mp }
func (c *client) Propagator() propagation.TextMapPropagator { return c.propagator }
func (c *client) TraceID(ctx context.Context) string        { return telemetry.TraceID(ctx) }

func (c *client) Shutdown(ctx context.Context) error {
	return errors.Join(c.tp.Shutdown(ctx), c.mp.Shutdown(ctx))
}
