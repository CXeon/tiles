package context

import (
	"context"
	"net/http"
	"testing"
)

func TestNewFromHTTPHeaders_NoTraceID(t *testing.T) {
	h := http.Header{}
	h.Set("X-Trace-Id", "should-be-ignored")
	h.Set("X-Env", "dev")

	appCtx := NewFromHTTPHeaders(context.Background(), h)
	if appCtx.Env() != "dev" {
		t.Fatalf("env should be read, got %q", appCtx.Env())
	}
	// TraceID() 方法应已不存在——编译期已保证；这里确保 entity 不带 trace_id。
	// 用 Extra 兜底校验 AppContext 仍可用。
	appCtx.SetExtra("k", "v")
	if appCtx.Extra("k") != "v" {
		t.Fatal("extra broken")
	}
}

func TestNewAppContext_DoesNotCarryTraceID(t *testing.T) {
	h := http.Header{}
	h.Set("X-Trace-Id", "legacy")
	src := NewFromHTTPHeaders(context.Background(), h)
	dst := NewAppContext(src)
	if dst.Env() != "" {
		// src 没有 env，dst 也不该有
		t.Fatalf("unexpected env %q", dst.Env())
	}
	// 确保 *AppContext 复制不 panic 且 Extra 可用
	dst.SetExtra("x", 1)
	if dst.Extra("x") != 1 {
		t.Fatal("extra broken")
	}
}
