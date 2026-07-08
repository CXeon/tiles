package otlphttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CXeon/tiles/telemetry"
	"go.opentelemetry.io/otel"
)

func TestNew_SendsTracesToCollector(t *testing.T) {
	var tracesHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" && r.Method == http.MethodPost {
			tracesHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	host := srv.URL[len("http://"):]
	cfg := Config{
		ServiceName: "test-svc",
		Endpoint:    host,
		Insecure:    true,
		SampleRatio: 1.0,
		Timeout:     2 * time.Second,
	}
	c, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	prevTP := otel.GetTracerProvider()
	prevMP := otel.GetMeterProvider()
	prevProp := otel.GetTextMapPropagator()
	telemetry.Use(c)
	defer func() {
		// 清理 telemetry.globalClient 与 OTel global，避免泄漏到后续测试
		_ = telemetry.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetMeterProvider(prevMP)
		otel.SetTextMapPropagator(prevProp)
	}()

	tracer := otel.Tracer("test")
	_, span := tracer.Start(context.Background(), "hi")
	span.End()

	// 触发 flush：Shutdown 会 ForceFlush 并关闭 exporter
	if err := c.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if tracesHits.Load() == 0 {
		t.Fatal("collector received no trace export request")
	}
}
