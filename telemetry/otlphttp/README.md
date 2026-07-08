# telemetry/otlphttp

OTLP HTTP 默认生产实现。

## 配置

| 字段 | 默认 | 说明 |
|---|---|---|
| ServiceName | "tiles-service" | 必填 |
| ServiceVersion | "0.0.0" | |
| Environment | "dev" | |
| Endpoint | "127.0.0.1:4318" | OTLP HTTP host:port |
| Insecure | true | true=http，false=https |
| SampleRatio | 1.0 | -1 表示 AlwaysSample |
| MetricInterval | 60s | |
| Timeout | 10s | |

## 用法

见 `telemetry/README.md`。
