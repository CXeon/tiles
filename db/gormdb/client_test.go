package gormdb

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	otelpg "gorm.io/plugin/opentelemetry/tracing"
)

func TestNew_WithGormPlugins_Registers(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithBatcher(exp),
	)
	defer tp.Shutdown(context.Background())

	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() { otel.SetTracerProvider(prevTP) }()

	c, err := New(Config{Driver: DriverSQLite, Database: ":memory:"},
		WithGormPlugins(otelpg.NewPlugin(otelpg.WithoutQueryVariables())),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	type row struct{ ID int }
	if err := c.GetDB().AutoMigrate(&row{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	c.GetDB().Create(&row{ID: 1})
	c.GetDB().First(&row{}, 1)

	_ = tp.ForceFlush(context.Background())
	if len(exp.GetSpans()) == 0 {
		t.Fatal("expected gorm tracing spans, got none")
	}
}
