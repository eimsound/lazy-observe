# Go SDK

Go SDK 为 Fiber v3、`slog`、`database/sql`、LLM HTTP 调用、运行时指标（`process.runtime.go.*`）和 pprof 提供显式集成。导入该包不会安装全局钩子，也不会设置全局 OpenTelemetry Provider。

> **Fiber v3 要求。** Go SDK 仅支持 Fiber v3。`lo.Fiber()` 返回 Fiber v3 处理器（`github.com/gofiber/fiber/v3`，`func(fiber.Ctx) error`）。SDK 不支持 Fiber v2，也不提供兼容层，因此 Fiber v2 应用无法调用 `app.Use(lo.Fiber())`。请先参考 [Fiber v3 迁移说明](https://github.com/eimsound/lazy-observe/blob/main/sdk/go/README.md#fiber-v3-migration-notes) 将应用迁移到 v3。

## 安装

Go SDK 需要 Go 1.26 及以上版本。它以嵌套模块 `github.com/eimsound/lazy-observe/sdk/go` 的形式通过 `sdk/go/vX.Y.Z` 标签发布：

```sh
go get github.com/eimsound/lazy-observe/sdk/go@v0.1.0
```

如需基于本仓库的本地检出目录开发，可将模块路径指向本地目录：

```sh
go mod edit \
  -replace github.com/eimsound/lazy-observe/sdk/go=/absolute/path/to/lazy-observe/sdk/go
```

在仓库内开发时，请从独立模块目录 `sdk/go/examples/fiber` 运行 Fiber 示例。该目录下的 `go.mod` 将仅用于示例的依赖（例如 `modernc.org/sqlite`）与 `sdk/go/go.mod` 隔离。

## 初始化与关闭

包名为 `lazyobserve`，与模块路径后缀 `/sdk/go` 不同，导入时请显式指定包别名：

```go
import (
    "context"
    "log/slog"
    "time"

    lazyobserve "github.com/eimsound/lazy-observe/sdk/go"
)

lo := lazyobserve.Init(lazyobserve.Config{
    DSN:         "http://127.0.0.1:3100/p/default@TOKEN",
    ServiceName: "checkout-api",
})
if err := lo.Err(); err != nil {
    slog.Error("lazy-observe initialization failed", "error", err)
}

defer func() {
    ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
    defer cancel()
    if err := lo.Shutdown(ctx); err != nil {
        slog.Error("lazy-observe shutdown failed", "error", err)
    }
}()
```

配置无效时，`Init` 不会 panic，而是返回一个安全的降级客户端。DSN 格式必须为 `http(s)://host[:port]/p/<project>@<token>[/]`（允许至多一个可选末尾 `/`），不能包含查询参数或片段（fragment）。

启用指标后，SDK 会自动导出三项 Go 运行时指标：`process.runtime.go.goroutines`、`process.runtime.go.memory.heap_alloc` 和 `process.runtime.go.gc.count`。如需创建自定义业务 Span 或指标，可调用 `lo.TracerProvider()` 与 `lo.MeterProvider()` 获取当前实例独立的 Provider，不会修改 OpenTelemetry 全局状态。

## Fiber 与日志

```go
app := fiber.New()
app.Use(lo.Fiber())
slog.SetDefault(lo.Slog())

app.Get("/orders/:id", func(c fiber.Ctx) error {
    slog.InfoContext(c.Context(), "loading order", "id", c.Params("id"))
    return c.SendStatus(fiber.StatusNoContent)
})
```

`Fiber()` 会提取 W3C `traceparent`，创建服务端 Span，记录 `http.server.request.duration` 与 `http.server.active_requests` 指标，并将 panic 恢复为 HTTP 500，同时输出带关联上下文的堆栈日志。遵循 OpenTelemetry HTTP 语义约定：命中路由时设置 `http.route` 并将 Span 命名为 `<METHOD> <route>`；未匹配路由时不在 Span、指标与错误事件标签上设置 `http.route`，Span 名称仅保留低基数的 `<METHOD>`（取代此前的 `"_unmatched"` 占位符；如有既有仪表盘或告警规则匹配该字符串，请改为按 `http.route=""` 筛选）。HTTP 方法会对照标准方法集合（`CONNECT`、`DELETE`、`GET`、`HEAD`、`OPTIONS`、`PATCH`、`POST`、`PUT`、`TRACE`）规范化：当应用通过 Fiber 的 `RequestMethods` 配置放行其他方法时（默认 Fiber 在中间件前直接返回 `501`），未知方法在 Span、指标和错误事件标签中统一记为 `http.request.method="_OTHER"`，仅在 Span 上记录 `http.request.method_original`，并将 Span 名称的方法段设为 `"HTTP"`。对于已恢复的 panic 以及最终状态码为 5xx 的处理器返回错误，中间件会异步将其作为错误事件上报，并由平台聚合为 Issue。`url.scheme` 读取 Fiber v3 的 `Ctx.Scheme()`，仅当应用通过 `fiber.Config{TrustProxy: true, TrustProxyConfig: ...}` 显式信任上游代理时才采信转发的协议头。请使用带上下文的 `slog` 方法，以便附加 `trace_id` 和 `span_id`。

两项 HTTP 指标沿用服务端 Span 的 `url.scheme`（`http` 或 `https`）。活跃请求计数增减时使用同一组方法和协议属性。对于 5xx 响应，耗时直方图和 Span 将 `error.type` 设为状态码字符串（如 `"503"`），2xx、3xx 和 4xx 响应则省略该属性。

如需更严格的宿主隔离，可调用 `lo.FiberWithOptions(lazyobserve.FiberOptions{...})`：

```go
app.Use(lo.FiberWithOptions(lazyobserve.FiberOptions{
    // 将业务错误映射为状态码，不在中间件内部调用 Fiber 的 ErrorHandler。
    StatusFromError: func(err error) int { return fiber.StatusInternalServerError },
    // 在记录 Span、指标、日志和错误事件后重新 panic，适用于外层恢复中间件负责 HTTP 500 响应的场景。
    RepanicOnPanic:  true,
    // 在记录 url.path、panic 日志和错误事件 URL 前对敏感路径段脱敏。
    RedactPath:      func(path string) string { return "/redacted" },
}))
```

SDK 不会调用 `slog.SetDefault`，是否替换默认 logger 由应用自行决定。

## 数据库插桩

```go
db, err := lo.WrapDB("postgres", os.Getenv("DATABASE_URL"))
if err != nil {
    return err
}
defer db.Close()

row := db.QueryRowContext(c.Context(), "SELECT status FROM orders WHERE id = $1", id)
```

`WrapDB` 替代 `sql.Open`，在不修改或注册驱动的情况下创建客户端 Span 并注册连接池指标。`lo.Shutdown` 会自动注销对应的 `metric.Registration`。对于短生命周期或动态轮换的数据库连接池，请使用 `lo.WrapDBContext(poolCtx, driverName, dsn)`，使连接池指标在 `poolCtx` 取消时（以及 `Shutdown` 时）立即注销，避免回调泄漏。数据库驱动按常规方式导入即可。默认不采集 SQL 文本；设置 `CaptureDBStatement: true` 后会以 `db.query.text` 和 `db.statement` 采集查询语句，但绝不采集绑定参数值。

## LLM 调用

通过 `lo.LLMTransport(base)` 显式包装 `http.RoundTripper`（传入 `nil` 时默认包装 `http.DefaultTransport`），再将其赋给 `http.Client` 或模型厂商 SDK 的自定义 HTTP 客户端选项：

```go
httpClient := &http.Client{Transport: lo.LLMTransport(nil)}
```

该传输层可识别 OpenAI 兼容的 `/chat/completions`、Anthropic `/v1/messages` 以及 Ollama `/api/chat` 请求，不修改 `http.DefaultClient` 或厂商 SDK。Span 记录 `gen_ai.operation.name`（`chat`）、`gen_ai.provider.name`（同时保留已弃用的 `gen_ai.system`）、请求与响应模型以及输入和输出 Token 数（包含 SSE 末尾分片里的用量）。如果服务端未返回用量（例如未开启 `stream_options.include_usage` 的流式响应），SDK 会记录 `gen_ai.usage.missing=true`，不猜测数值。

请先确认隐私合规要求再设置 `CaptureLLMContent: true`。开启后会记录 `gen_ai.prompt` 与 `gen_ai.completion` 属性，每项截断至 4 KiB，敏感信息由应用在进入 SDK 前自行脱敏。

## 配置与能力开关

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `DSN` | 必填 | 网关地址、项目与项目 API Token。该 Token 为 `lo_...` 项目 API Token，仅能用于摄取；读取路由会返回 `403 ingest_only_token`。查询需使用 `lou_...` 用户 API Token 并携带 `X-LO-Project` 请求头，见[部署指南](../deployment.md)的“查询 API、MCP 与 Grafana”一节。 |
| `ServiceName` | 可执行文件名 | OpenTelemetry `service.name` 及 `slog` 字段。 |
| `Metrics`、`Logs`、`Traces` | 全为 `false` 时全部启用 | 只要任一字段设为 `true`，这三个布尔值就构成显式启用集合。 |
| `SampleRate` | `1` | 基于父 Span 的头部采样；`0` 表示“未设置”并回退为 `1`，显式有效范围为 `(0, 1]`。 |
| `Compression` | `"none"` | OTLP/HTTP 载荷压缩方式（`""`、`"none"` 或 `"gzip"`）。留空时依次读取 `OTEL_EXPORTER_OTLP_<SIGNAL>_COMPRESSION` 与 `OTEL_EXPORTER_OTLP_COMPRESSION`，默认 `"none"`；显式配置优先于环境变量。 |
| `TeeToStderr` | 启用 | 设为指向 `false` 的指针可关闭本地文本输出。 |
| `CaptureDBStatement` | `false` | 在数据库 Span 中以 `db.query.text` 和 `db.statement` 附带 SQL 语句文本。 |
| `CaptureLLMContent` | `false` | 在 LLM Span 中记录 `gen_ai.prompt` 与 `gen_ai.completion`，每项截断至 4 KiB。 |
| `Release`、`Environment` | 空 | 附加到错误事件的部署元数据。 |
| `Tags` | 空 | 初始化时复制并附加到错误事件的应用标签。 |
| `ExportInterval` | 5 秒 | 指标与日志的周期性导出间隔。 |
| `Profiling` | 启用 | 设为指向 `false` 的指针可关闭 CPU、heap 和 goroutine 性能剖析。 |
| `ProfilingCPU` | 启用 | 设为指向 `false` 的指针可关闭 CPU pprof 采样，同时保留 heap 和 goroutine 快照（适用于其他剖析器占用 `runtime/pprof.StartCPUProfile` 的场景）。 |
| `ProfilingInterval` | 60 秒 | 剖析周期启动之间的基准间隔，首次启动和后续每个周期均附带随机抖动。 |
| `Delivery` | `DeliveryConfig` 默认值 | 限制自定义错误与剖析队列容量及重试预算。零值字段默认解析为 `ErrorQueueCapacity: 100`、`ProfileQueueCapacity: 6`、`MaxAttempts: 3`、`RetryInitial: 100ms` 和 `RetryMax: 1s`。 |

仅启用指标和链路追踪的示例：

```go
lo := lazyobserve.Init(lazyobserve.Config{
    DSN:     dsn,
    Metrics: true,
    Traces:  true,
})
```

因为三个信号全为零值时会全部启用，如需关闭全部信号，直接不初始化 SDK 即可。

## 错误上报

Fiber 中间件会上报已恢复的 panic 以及最终状态码大于等于 500 的处理器错误。返回 4xx 错误不会创建 Issue。不返回错误而直接写出 5xx 响应时，请求仍会体现在指标和链路中，但不会生成异常事件。

在 Fiber 之外，可通过核心 API 上报错误：

```go
eventID := lo.CaptureException(ctx, err)
```

已恢复的 panic 和 `lo.CaptureException(ctx, err)` 会附带外层优先顺序的 Go 堆栈，而 Fiber 处理器返回的 5xx 错误不附带堆栈帧。错误事件包含已配置的 `Release`、`Environment`、`Tags`、`service.name` 以及当前活跃的 `trace_id` 和 `span_id`。Fiber 还会补充请求方法、路由、状态码以及去除查询参数后的请求 URL。SDK 不采集请求体、请求头、Cookie、鉴权凭据或 URL 查询字符串。

错误发送使用有界非阻塞队列，每批最多发送 20 条事件。入队前，SDK 会按网关 200 KiB 的单事件预算逐项裁剪，按 UTF-8 字符边界安全截断消息、异常类型与值、Release、Environment、URL、标签和堆栈帧。队列满或重试耗尽时会丢弃事件，更新 `lo.Diagnostics().DroppedTelemetry`，并在启用指标时更新 `lazy_observe_sdk_dropped_telemetry` 指标（带 `signal` 和 `reason` 属性），绝不阻塞请求；其中队列满时输出限速的本地警告（并在下一个时间窗口汇报被抑制的丢弃数）以避免高 QPS 故障刷屏日志，重试耗尽时则对每次丢弃的批次记录本地警告。`Shutdown` 会排空队列并报告最近一次导出失败。

## 持续性能剖析

除非显式关闭，性能剖析在调用 `Init` 后自动启动：

```go
enabled := true
lo := lazyobserve.Init(lazyobserve.Config{
    DSN:               dsn,
    ServiceName:       "checkout-api",
    Profiling:         &enabled,
    ProfilingInterval: time.Minute,
})
```

每个周期会先采集 10 秒 CPU 窗口（除非 `ProfilingCPU` 为 `false`），再获取 heap 和 goroutine 快照，随后将 gzip 压缩后的 pprof 负载上传至 `/api/profiles`。首次启动与后续周期间隔均带随机抖动，防止集群内多实例同步出现峰值。如果其他剖析器已经占用 `pprof.StartCPUProfile`，SDK 只记录一次警告，并继续采集 heap 和 goroutine 快照。

剖析上传复用 SDK 专用的摄取 HTTP 客户端与有界 `Delivery` 重试预算（包含 `MaxAttempts`、Full Jitter 指数退避及服务端 `Retry-After` 支持），遇到永久性 4xx 响应或超过 10 MiB 的负载会立即丢弃，绝不导致业务请求失败。如果 `Shutdown` 中断了正在采集的 CPU 窗口，只有已运行至少 5 秒的窗口会被上传；更短的窗口直接丢弃，且不计入丢弃遥测。heap 和 goroutine 快照为瞬时采集，仍会在关闭前完成，所有已入队数据将在 `Shutdown` 上下文截止时间内上传。

可运行的完整示例见 [Fiber 示例](https://github.com/eimsound/lazy-observe/blob/main/sdk/go/examples/fiber/README.md)，包含嵌套订单链路、数据库子 Span、关联日志、可控的快/慢/报错路由以及用于填充 Performance 页面的并发压测生成器。
