# telemetry

tiles 的遥测抽象层。根包定义 `Client` 接口与 global 能力，具体实现放子包。

## 用法

```go
import (
    "context"
    "github.com/CXeon/tiles/telemetry"
    "github.com/CXeon/tiles/telemetry/otlphttp"
)

func main() {
    client, err := otlphttp.New(context.Background(), otlphttp.DefaultConfig())
    if err != nil { panic(err) }
    defer telemetry.Shutdown(context.Background())
    telemetry.Use(client)
    // 之后 otelhttp/otelgin/redisotel 自动读 OTel global
}
```

## 禁用遥测

`otlphttp.Config` 不含 `Enabled` 字段——要不要埋点是业务部署侧决策，不放进 impl 包。
业务 bootstrap 里显式二选一：

```go
import (
    "github.com/CXeon/tiles/telemetry"
    "github.com/CXeon/tiles/telemetry/noop"
    "github.com/CXeon/tiles/telemetry/otlphttp"
)

func main() {
    if telemetryEnabled { // 来自业务配置/环境变量
        c, err := otlphttp.New(ctx, otlphttp.DefaultConfig())
        if err != nil { return err }
        defer telemetry.Shutdown(ctx)
        telemetry.Use(c)
    } else {
        telemetry.Use(noop.New()) // 禁用：所有埋点走 no-op，零开销
    }
}
```

## 获取 TraceID

```go
tid := telemetry.TraceID(ctx) // 无 span 返回 ""
```

## 子包

- `otlphttp`：默认生产实现（OTLP HTTP exporter）。
- `noop`：禁用/测试用空实现。
- `otelgin`：Gin 中间件封装。

## 迁移说明

旧 `X-Trace-ID` 头与响应 `trace_id` 字段已移除。trace id 唯一来源是 OTel span context。
