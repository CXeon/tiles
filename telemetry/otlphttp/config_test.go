package otlphttp

import (
	"testing"
	"time"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Endpoint != "127.0.0.1:4318" || cfg.SampleRatio != 1.0 {
		t.Fatalf("unexpected default: %+v", cfg)
	}
	if cfg.MetricInterval != 60*time.Second || cfg.Timeout != 10*time.Second {
		t.Fatalf("unexpected durations: %+v", cfg)
	}
}

func TestValidate_FillsDefaults(t *testing.T) {
	cfg := Config{ServiceName: "svc"}
	out, err := cfg.validate()
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if out.Endpoint != "127.0.0.1:4318" {
		t.Fatalf("endpoint default not applied: %q", out.Endpoint)
	}
	if out.SampleRatio != 1.0 {
		t.Fatalf("sample ratio default not applied: %v", out.SampleRatio)
	}
}

func TestValidate_RequiresServiceName(t *testing.T) {
	cfg := Config{}
	if _, err := cfg.validate(); err == nil {
		t.Fatal("expected error for missing ServiceName")
	}
}
