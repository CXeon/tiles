// Package otlphttp 是 telemetry 的默认生产实现，通过 OTLP HTTP 上报 traces 与 metrics。
package otlphttp

import (
	"errors"
	"time"
)

// Config 是 OTLP HTTP 客户端的配置。不含 Enabled：禁用与否由业务方在
// bootstrap 决定（telemetry.Use(noop.New())），不放进 impl 包。
type Config struct {
	ServiceName     string
	ServiceVersion  string
	Environment     string
	Endpoint        string        // host:port，如 "127.0.0.1:4318"
	Insecure        bool          // true 用 http，false 用 https
	SampleRatio     float64       // 0~1，AlwaysSample 用 -1，默认 1.0
	MetricInterval  time.Duration // metrics 上报间隔，默认 60s
	Timeout         time.Duration // exporter 超时，默认 10s
}

// DefaultConfig 返回开箱即用的默认配置（endpoint 指向本地 collector，全采样）。
func DefaultConfig() Config {
	return Config{
		ServiceName:    "tiles-service",
		ServiceVersion: "0.0.0",
		Environment:    "dev",
		Endpoint:       "127.0.0.1:4318",
		Insecure:       true,
		SampleRatio:    1.0,
		MetricInterval: 60 * time.Second,
		Timeout:        10 * time.Second,
	}
}

// validate 归一化并校验配置。返回 normalized cfg 与 error。
func (cfg Config) validate() (Config, error) {
	if cfg.Endpoint == "" {
		cfg.Endpoint = "127.0.0.1:4318"
	}
	if cfg.ServiceName == "" {
		return cfg, errors.New("ServiceName is required")
	}
	if cfg.SampleRatio == 0 {
		cfg.SampleRatio = 1.0
	}
	if cfg.MetricInterval == 0 {
		cfg.MetricInterval = 60 * time.Second
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	return cfg, nil
}
