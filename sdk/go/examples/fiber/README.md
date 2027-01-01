# Fiber 可观测示例

该示例同时演示 Fiber v3 的 HTTP 指标、分布式 Trace、关联日志、`database/sql` 子 span、LLM 追踪、自定义业务指标和持续性能剖析。它不会安装全局 OpenTelemetry Provider，所有能力都由 `lazyobserve.Client` 显式提供。

## 启动

先启动 lazy-observe，使用首次启动日志中的项目 API Token：

```sh
cd sdk/go/examples/fiber
LO_DSN='http://127.0.0.1:3100/p/default@lo_xxx' \
  mise exec -- go run .
```

示例默认监听 `127.0.0.1:3320`，支持的环境变量如下：

- `PORT`：监听端口，默认 `3320`。
- `LO_SERVICE_NAME` 指定遥测服务名，默认值为 `lazy-observe-fiber-example`。
- `LO_PROFILING_INTERVAL` 设置采集周期的基准间隔，使用 Go 时长格式，例如 `10s`。未设置、无效或非正值时使用 SDK 默认值 `60s`。
- `LO_PROFILING`：是否启用持续性能剖析，默认 `true`，设为 `false` 可关闭。
- `LO_LLM_URL`：`/llm` 路由请求的上游地址，默认 `http://127.0.0.1:3330`。
- `LO_CAPTURE_LLM_CONTENT`：是否开启 `CaptureLLMContent`（记录 prompt 与 completion 内容属性），默认 `false`。

## Trace 演示

```sh
curl http://127.0.0.1:3320/trace/order-42
```

一次请求会形成以下调用链：

```text
GET /trace/:orderID
├── validate order
├── load order
│   └── SQL query
└── calculate order total
```

响应会返回 `trace_id`。处理日志携带相同 ID，可直接在 lazy-observe 的 Trace 和日志页面交叉查询。

## 性能测量演示

三个路由提供稳定且可区分的延迟和错误特征：

| 路由 | 行为 | 预期状态 |
|---|---|---|
| `/performance/fast` | 约 5ms | 200 |
| `/performance/slow` | 约 150ms | 200 |
| `/performance/error` | 约 30ms 的模拟上游错误 | 503 |

三个 `/performance/*` 路由均支持通过 `?delay_ms=<1..1000>` 覆盖单次请求的模拟延迟（单位毫秒，范围 `1` 到 `1000`），例如 `/performance/slow?delay_ms=250`。

Fiber 中间件记录每个路由的 HTTP span、`http.server.request.duration` 直方图和活跃请求数。示例还记录 `example.work.duration` 与 `example.work.requests` 两个业务指标。

使用同一个示例二进制生成并发流量：

```sh
cd sdk/go/examples/fiber
mise exec -- go run . load \
  --url http://127.0.0.1:3320 \
  --duration 30s \
  --concurrency 8 \
  --timeout 2s
```

`load` 子命令默认参数为 `--url http://127.0.0.1:3320`、`--duration 10s`、`--concurrency 4`、`--timeout 2s`（单次请求超时）。流量按固定比例覆盖快、慢、错误和订单 Trace 路由。示例中指标与日志的导出间隔设为 1 秒，Trace 使用 OpenTelemetry 默认的批量导出间隔（约 5 秒）；等待导出完成后，可在 lazy-observe 的“性能”页面查看吞吐量、P50/P95/P99 和错误率，在“Trace”页面查看具体慢请求。

## LLM 调用演示

`/llm` 和 `/llm?stream=1` 会向 `LO_LLM_URL` 的 `/v1/chat/completions` 发送请求。访问前，请在另一个终端启动内置的模拟 LLM 服务（默认监听 `127.0.0.1:3330`，可通过 `PORT` 修改端口），或将 `LO_LLM_URL` 指向兼容 OpenAI 的服务：

```sh
cd sdk/go/examples/fiber
mise exec -- go run ./fakellm
```

然后分别请求非流式和流式接口：

```sh
curl http://127.0.0.1:3320/llm
curl 'http://127.0.0.1:3320/llm?stream=1'
```

## 其他路由

其他已有路由可通过 `/` 返回的列表查看；`/db`、`/panic` 和 `/cpu` 分别演示数据库查询、异常捕获和 CPU profiling。访问 `/panic` 后，panic 会同时写入关联日志和 Trace，并通过错误事件协议聚合到“问题”页面；`/performance/error` 只返回模拟的 503 响应，没有异常对象，因此只计入性能错误率，不会伪造 Issue。
