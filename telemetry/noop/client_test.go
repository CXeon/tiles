package noop

import (
	"context"
	"testing"

	"github.com/CXeon/tiles/telemetry"
)

func TestNew_ImplementsClient(t *testing.T) {
	var _ telemetry.Client = New()
}

func TestNoop_TraceID_Empty(t *testing.T) {
	c := New()
	if got := c.TraceID(context.Background()); got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
}

func TestNoop_Shutdown_Nil(t *testing.T) {
	c := New()
	if err := c.Shutdown(context.Background()); err != nil {
		t.Fatalf("expected nil, got: %v", err)
	}
}

func TestNoop_Providers_NonNil(t *testing.T) {
	c := New()
	if c.TracerProvider() == nil || c.MeterProvider() == nil || c.Propagator() == nil {
		t.Fatal("noop providers/propagator must not be nil")
	}
}
