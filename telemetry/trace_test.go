package telemetry

import (
	"context"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func TestTraceID_EmptyContext(t *testing.T) {
	if got := TraceID(context.Background()); got != "" {
		t.Fatalf("expected empty trace id, got %q", got)
	}
}

func TestTraceID_NilContext(t *testing.T) {
	if got := TraceID(nil); got != "" {
		t.Fatalf("expected empty trace id for nil ctx, got %q", got)
	}
}

func TestTraceID_WithSpan(t *testing.T) {
	// noop tracer provider 产生全零 SpanContext（IsValid=false），无法验证有效 TraceID；
	// 改用真实 SDK provider + AlwaysSample 以拿到合法随机 TraceID。
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	defer tp.Shutdown(context.Background())

	tracer := tp.Tracer("test")
	ctx, span := tracer.Start(context.Background(), "span")
	defer span.End()

	got := TraceID(ctx)
	sc := trace.SpanContextFromContext(ctx)
	want := sc.TraceID().String()
	if want == "" {
		t.Fatal("tracer produced empty span context")
	}
	if !sc.IsValid() {
		t.Fatal("span context should be valid under AlwaysSample")
	}
	if got != want {
		t.Fatalf("TraceID=%q want %q", got, want)
	}
}
