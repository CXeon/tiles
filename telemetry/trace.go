package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

// TraceID 从当前 ctx 的 OTel span context 提取有效 TraceID。
// 无 span 或采样未命中时返回空字符串。
// 注意：本函数走标准库 trace.SpanContextFromContext，不读 global client，
// 因此即使未调用 Use 也不 panic，仅返回 ""。
func TraceID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.TraceID().String()
}
