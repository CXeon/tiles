// Package otelgin 封装官方 otelgin，避免根 telemetry 包依赖 Gin。
// 只负责 OTel span 创建/恢复；不读写 X-Trace-ID，不处理业务响应 trace_id。
package otelgin

import (
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
)

// Middleware 返回 Gin 中间件，从入站请求恢复/创建 OTel span。
// serviceName 用作 span 的 instrumentation 名字。
func Middleware(serviceName string) gin.HandlerFunc {
	return otelgin.Middleware(serviceName)
}
