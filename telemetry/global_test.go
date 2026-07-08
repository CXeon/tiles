package telemetry

import (
	"context"
	"sync/atomic"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

type fakeClient struct {
	tp          trace.TracerProvider
	mp          metric.MeterProvider
	prop        propagation.TextMapPropagator
	shutdownCnt atomic.Int32
}

func (f *fakeClient) TracerProvider() trace.TracerProvider      { return f.tp }
func (f *fakeClient) MeterProvider() metric.MeterProvider       { return f.mp }
func (f *fakeClient) Propagator() propagation.TextMapPropagator { return f.prop }
func (f *fakeClient) TraceID(context.Context) string            { return "" }
func (f *fakeClient) Shutdown(context.Context) error {
	f.shutdownCnt.Add(1)
	return nil
}

func newFake() *fakeClient {
	return &fakeClient{
		tp:   tracenoop.NewTracerProvider(),
		mp:   metricnoop.NewMeterProvider(),
		prop: propagation.NewCompositeTextMapPropagator(),
	}
}

func TestUse_RegistersToOTelGlobal(t *testing.T) {
	defer resetGlobal(t)
	f := newFake()
	Use(f)

	if got := Current(); got != f {
		t.Fatal("Current() did not return the registered client")
	}
	if otel.GetTracerProvider() != f.tp {
		t.Fatal("OTel global tracer provider not set")
	}
}

func TestShutdown_Idempotent(t *testing.T) {
	defer resetGlobal(t)
	f := newFake()
	Use(f)

	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("first shutdown: %v", err)
	}
	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("second shutdown should be nil, got: %v", err)
	}
	if got := f.shutdownCnt.Load(); got != 1 {
		t.Fatalf("Shutdown called %d times, want 1", got)
	}
}

func TestShutdown_WithoutUse(t *testing.T) {
	defer resetGlobal(t)
	// 确保未 Use 时 Shutdown 不 panic
	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("expected nil, got: %v", err)
	}
}

// resetGlobal 清空 global client 与 OTel global，避免测试间污染。
func resetGlobal(t *testing.T) {
	t.Helper()
	globalMu.Lock()
	globalClient = nil
	globalMu.Unlock()
	otel.SetTracerProvider(tracenoop.NewTracerProvider())
	otel.SetMeterProvider(metricnoop.NewMeterProvider())
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
}
