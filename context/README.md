# Context（上下文模块）

提供基于标准 `context.Context` 的微服务链路元数据存取与 HTTP 透传能力，用于在服务内部和跨服务调用之间安全传递通用路由与用户身份字段。

## 特性

- **标准 `context.Context` 为唯一载体**：不定义自定义 `context.Context` 包装类型，天然穿透任意 `context.WithTimeout`、`WithCancel`、`WithValue`、`otelgin` / OTel span 包装，绝不丢字段
- **不可变纯值模型**：`Meta` 仅包含 `Env`、`Cluster`、`UserID`、`Color` 4 个 `string` 字段，按值存储与返回，零 map 分配，天然多 goroutine 并发安全，支持直接使用 `==` 比较
- **完整入站/出站透传闭环**：提供 `ExtractHTTPHeaders`、`InjectHTTPHeaders` 以及可与 `otelhttp.NewTransport` 和 `rpc/http` 无缝组合的 `NewTransport`
- **零 panic 与零第三方依赖**：仅依赖 Go 标准库，对 `nil` `context.Context`、`nil` `http.Header`、`req.Header == nil` 均安全处理

## 快速开始

### 1. 在 HTTP 中间件中提取上下文（入站）

`ExtractHTTPHeaders` 会在读取 Header 后对每个值执行 `strings.TrimSpace` 并整体覆盖绑定到新的 `context.Context`，无论注册在 `otelgin.Middleware` 之前还是之后均可安全工作：

```go
import (
	"github.com/gin-gonic/gin"

	tilecontext "github.com/CXeon/tiles/context"
	"github.com/CXeon/tiles/telemetry/otelgin"
)

func SetupRouter() *gin.Engine {
	r := gin.New()
	r.Use(otelgin.Middleware("user-service"))
	r.Use(TileContextMiddleware())
	return r
}

func TileContextMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := tilecontext.ExtractHTTPHeaders(c.Request.Context(), c.Request.Header)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
```

> [!WARNING]
> **安全边界提示**：`ExtractHTTPHeaders` 无条件信任入站 HTTP Header 中的 `X-User-Id`、`X-Env`、`X-Cluster`、`X-Color` 等字段，仅应在会强制剥离或覆写客户端伪造头的可信 API 网关（如 Traefik ForwardAuth）之后使用。切勿在直接暴露公网且无网关清洗的服务入口信任客户端传入的 `X-User-Id`。

### 2. 在鉴权中间件中写入 UserID

若服务内部自行校验 JWT/Token，可通过单字段派生函数 `WithUserID` 写入用户身份，同时保留已有 `Env` / `Cluster` / `Color`：

```go
func AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		uid := verifyToken(c.GetHeader("Authorization"))
		ctx := tilecontext.WithUserID(c.Request.Context(), uid)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
```

### 3. 在 Handler / Service 中读取字段

```go
import (
	tilecontext "github.com/CXeon/tiles/context"
	"github.com/CXeon/tiles/logger"
	"github.com/CXeon/tiles/telemetry"
)

func GetUserHandler(c *gin.Context) {
	ctx := c.Request.Context()
	meta := tilecontext.From(ctx) // 返回值类型 Meta，零值安全

	log.Info("request received", logger.Fields{
		"trace_id": telemetry.TraceID(ctx), // 从 OTel span context 提取
		"env":      meta.Env,
		"cluster":  meta.Cluster,
		"user_id":  meta.UserID,
		"color":    meta.Color,
	})
}

func (svc *UserService) GetUser(ctx context.Context, id string) (*User, error) {
	// 高频读取单字段可直接使用快捷函数；向下游直接透传 ctx 即可，无需手工复制
	uid := tilecontext.UserID(ctx)
	_ = uid
	return svc.repo.Find(ctx, id)
}
```

### 4. 在出站 HTTP / RPC 调用中透传（出站）

**方式一：通过 `NewTransport` 自动透传（推荐，配合 `rpc/http`）**

```go
import (
	"net/http"
	"time"

	tilecontext "github.com/CXeon/tiles/context"
	rpchttp "github.com/CXeon/tiles/rpc/http"
)

httpClient := &http.Client{
	Timeout:   5 * time.Second,
	Transport: tilecontext.NewTransport(http.DefaultTransport),
}

client, err := rpchttp.New(rpchttp.Config{
	BaseURL:    "http://order-service:8080",
	HTTPClient: httpClient,
}, nil)
```

`NewTransport` 严格遵循 Go `http.RoundTripper` 契约：
- 绝不原地修改入参 `*http.Request` 及其 `Header`；
- 仅补写 `req.Header` 中尚未设置的非空字段，**绝不覆盖调用方通过 `rpchttp.WithHeader(...)` 显式指定的 Header**；
- 当底层 `base` 实现了 `CloseIdleConnections()`（如 `*http.Transport`）时，自动透传调用，兼容 `rpc/http.Client.Close()`。

若需同时叠加 `otelhttp.NewTransport` 传播 `traceparent` / `baggage`，可将 `tilecontext.NewTransport` 包在 `otelhttp` 外层（便于 `otelhttp` 钩子感知已注入的 `X-*` Header）：

```go
base := http.DefaultTransport.(*http.Transport).Clone()
httpClient := &http.Client{
	Timeout:   5 * time.Second,
	Transport: tilecontext.NewTransport(otelhttp.NewTransport(base)),
}
```

> [!NOTE]
> `otelhttp.Transport`（`v0.69.0`）本身未实现 `CloseIdleConnections()`，叠加后 `http.Client.CloseIdleConnections()` / `rpc/http.Client.Close()` 不会穿透到 `base`。如需在优雅退出时主动关闭空闲连接，请保留对 `base` 的引用并在停机钩子中调用 `base.CloseIdleConnections()`（或用一个实现 `CloseIdleConnections()` 的薄封装包住 `otelhttp.NewTransport(base)`）。

**方式二：手动注入到指定 `http.Header`**

```go
req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
tilecontext.InjectHTTPHeaders(ctx, req.Header) // 仅写入非空字段
```

### 5. 非 HTTP 场景与单元测试

MQ 消费者、定时任务或单元测试无需伪造 `http.Header`，可直接构造 `Meta`：

```go
ctx := tilecontext.WithMeta(context.Background(), tilecontext.Meta{
	Env:     "prod",
	Cluster: "cn",
	UserID:  "user-1001",
	Color:   "canary",
})
```

## API 概览

### HTTP Header 常量

| 常量 | Header 名称 | 说明 |
|------|------------|------|
| `HeaderEnv` | `X-Env` | 环境标识（如 `dev` / `test` / `prod`），对齐网关路由 |
| `HeaderCluster` | `X-Cluster` | 集群标识，对齐网关路由 |
| `HeaderUserID` | `X-User-Id` | 当前用户 ID（由网关 ForwardAuth 或鉴权中间件注入） |
| `HeaderColor` | `X-Color` | 染色标识（蓝绿/灰度全链路路由），对齐网关路由 |

### `Meta` 结构体

```go
type Meta struct {
	Env     string
	Cluster string
	UserID  string
	Color   string
}

func (m Meta) IsZero() bool
```

### 写入与派生函数

所有写入函数均返回新的标准 `context.Context`，不修改父上下文；若传入 `ctx == nil` 自动兜底为 `context.Background()`，且原样保存传入字符串（不做 `TrimSpace`）：

| 函数 | 说明 |
|------|------|
| `WithMeta(ctx, meta)` | 整体覆盖绑定 `Meta` |
| `WithEnv(ctx, env)` | 仅更新 `Env`，保留其余字段 |
| `WithCluster(ctx, cluster)` | 仅更新 `Cluster`，保留其余字段 |
| `WithUserID(ctx, userID)` | 仅更新 `UserID`，保留其余字段 |
| `WithColor(ctx, color)` | 仅更新 `Color`，保留其余字段 |

### 读取函数

所有读取函数对 `ctx == nil` 安全不 panic，可穿透任意 `WithTimeout` / `WithCancel` / `WithValue` / OTel span 包装：

| 函数 | 返回类型 | 说明 |
|------|---------|------|
| `Lookup(ctx)` | `(Meta, bool)` | 提取 `Meta`，区分未挂载（`false`）与显式挂载空 `Meta`（`true`） |
| `From(ctx)` | `Meta` | 提取 `Meta`，未挂载时返回零值 `Meta{}` |
| `Env(ctx)` | `string` | 快捷读取 `Env` |
| `Cluster(ctx)` | `string` | 快捷读取 `Cluster` |
| `UserID(ctx)` | `string` | 快捷读取 `UserID` |
| `Color(ctx)` | `string` | 快捷读取 `Color` |

### HTTP 透传函数

| 函数 | 说明 |
|------|------|
| `ExtractHTTPHeaders(ctx, headers)` | 从入站 Header 提取 4 个字段并 `TrimSpace`，通过 `WithMeta` 整体覆盖 |
| `InjectHTTPHeaders(ctx, headers)` | 将 `ctx` 中非空字段以 `headers.Set` 写入出站 Header（空字段不输出） |
| `NewTransport(base)` | 包装 `http.RoundTripper` 自动注入缺失的非空 Header，支持 `CloseIdleConnections` 透传 |

## 职责边界与演进约定

- **构造 `Meta` 请使用带字段名的字面量**（如 `Meta{Env: "prod"}`）：未来若需新增平台级标准链路字段，将直接向 `Meta` 追加字段发布 minor 版本，使用 keyed literal 可保证无缝向后兼容。
- **进程内自定义上下文数据**：请直接使用 Go 原生 `context.WithValue` + 包私有未导出 key，避免字符串 key 冲突并保持编译期类型安全。
- **跨服务自定义字符串透传**：请使用 `tiles/telemetry` 已启用的 OpenTelemetry `Baggage`。
- **分布式追踪 `TraceID`**：不再由本包承载，请统一通过 `telemetry.TraceID(ctx)` 从 OTel span context 提取。

## 运行测试

```bash
go test -v -race -cover github.com/CXeon/tiles/context/...
```

## 相关链接

- [tiles 项目主页](../README.md)
