# telemetry/otelgin

封装官方 `otelgin`，从入站 Gin 请求恢复/创建 OTel span。

```go
import (
    "github.com/gin-gonic/gin"
    "github.com/CXeon/tiles/telemetry/otelgin"
)

r := gin.New()
r.Use(otelgin.Middleware("my-service"))
```

不读写 `X-Trace-ID`，不处理业务响应 `trace_id`。
