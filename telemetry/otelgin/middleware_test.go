package otelgin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/CXeon/tiles/telemetry"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestMiddleware_ProducesSpanContext(t *testing.T) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	defer tp.Shutdown(context.Background())

	// otelgin 读 OTel global，直接设置 global 即可
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))
	defer func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	}()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Middleware("test-svc"))

	var gotTID string
	r.GET("/ping", func(c *gin.Context) {
		gotTID = telemetry.TraceID(c.Request.Context())
		c.Status(http.StatusOK)
	})

	srv := httptest.NewServer(r)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/ping")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	if gotTID == "" {
		t.Fatal("handler saw empty trace id; middleware did not produce span context")
	}
}
