# lazy-observe Node SDK

Explicit Express, Pino, and Winston instrumentation backed by manually assembled OpenTelemetry providers. Importing `@lazy-observe/node` installs no hooks, patches no modules, and changes no global provider. Calling `init()` starts runtime instrumentation and, when `express` is present, wraps Express's `Router` `.use` method for the lifetime of the process to record mount templates—even if `lo.express()` is never used—and `shutdown()` does not undo it.

## Requirements

Node.js `>=22.15` (declared in `engines.node`). The SDK is built on OpenTelemetry JS 3.x (`@opentelemetry/api` 1.10, stable SDK packages 3.1, OTLP exporters 0.302), whose packages all require Node.js `>=22.15.0`. Node.js 20 and Node.js 22.0 through 22.14 are not supported.

The SDK uses `@opentelemetry/api` 1.10 and its built-in Logs API; it no longer depends on `@opentelemetry/api-logs` or `@opentelemetry/sdk-trace-node`. The OTel 3.x trace SDK no longer reads `OTEL_BSP_*` environment variables as batch span processor fallbacks; sampling has always been configured only through `sampleRate`.

## Quick start

```sh
pnpm add @lazy-observe/node
```

To build from a local repository checkout, run `mise exec -- pnpm install --frozen-lockfile` and `mise exec -- pnpm build` in `sdk/node`.

Put `init()` in its own module (with no top-level `await`) and import it **first** in your entry file, before importing Express route modules. ES module static imports execute before the importing file's body, so any `router.use(...)` registered before `init()` cannot be tracked and those mounted routes are reported without a template.

```ts
// instrument.ts
import { init } from "@lazy-observe/node";

export const lo = init({ dsn: "http://host:3100/p/myapp@token" });
```

```ts
// main.ts — import ./instrument first
import { lo } from "./instrument.js";
import express from "express";
import { apiRouter } from "./routes/api.js";

const app = express();
app.use(lo.express());
app.use("/api", apiRouter);
const logger = lo.pino();
```

CommonJS applications follow the same rule—`require("./instrument")` first, before requiring route modules:

```js
const { lo } = require("./instrument");
const express = require("express");
const { apiRouter } = require("./routes/api");
```

Install the error middleware after routes and before the application's final error handler:

```ts
app.use(lo.expressError());
app.use((error, req, res, next) => res.status(500).json({ error: error.message }));
```

Flush before exit with an explicit caller budget:

```ts
await lo.shutdown({ timeoutMs: 10_000 });
```

## Configuration

| Field | Default | Meaning |
|---|---|---|
| `dsn` | required | `http(s)://host[:port]/p/<slug>@<token>[/]` (at most one optional trailing `/`); the token is sent as `Authorization: Bearer <token>`. The token is a project API token (`lo_...`) and can only ingest. Every read route answers it with `403 ingest_only_token`, so querying needs a user API token (`lou_...`) plus `X-LO-Project` ([deployment guide](https://github.com/eimsound/lazy-observe/blob/main/docs/deployment.md#query-api-mcp-and-grafana)) |
| `serviceName` | `process.title` | OTel `service.name` and logger field |
| `serviceVersion` | unset | OTel `service.version` |
| `metrics`, `logs`, `traces` | `true` each | Independent signal switches |
| `sampleRate` | `1` | Parent-based head sampling ratio, from `0` to `1` |
| `compression` | `"none"` | OTLP/HTTP payload compression (`""`, `"none"`, or `"gzip"`). When empty or unset, honors `OTEL_EXPORTER_OTLP_<SIGNAL>_COMPRESSION` then `OTEL_EXPORTER_OTLP_COMPRESSION`, defaulting to `"none"`; explicit config overrides env vars |
| `teeToStdout` | `true` | Pino/Winston records are also written to stdout |
| `exportIntervalMs` | `5000` | Metrics and logs export interval |
| `runtimeMetricsIntervalMs` | `1000` | Explicit event-loop, heap, and active-handle collection interval |
| `captureUnhandledErrors` | `false` | Report `unhandledRejection` and observe `uncaughtException` without suppressing it |
| `captureLLMContent` | `false` | Capture prompt/completion span attributes, truncated to 4 KiB each |
| `profiling` | `true` | Continuously collect and upload sampled CPU and heap pprof profiles |
| `profilingInterval` | `60000` | Profiling cycle interval in milliseconds; each cycle contains a 10 second CPU window |
| `release`, `environment`, `tags` | unset | Fields attached to error events |
| `delivery.errorQueueCapacity` | `100` | Maximum queued plus in-flight custom error events |
| `delivery.profileQueueCapacity` | `6` | Maximum queued plus in-flight profiles |
| `delivery.maxAttempts` | `3` | Total attempts for each custom delivery batch |
| `delivery.retryInitialMs`, `delivery.retryMaxMs` | `100`, `2000` | Capped exponential retry delay |
| `shutdownTimeoutMs` | `10000` | Default shutdown budget when the caller omits `timeoutMs` |

## Signals and integrations

- `lo.express()` creates a server span plus `http.server.request.duration` and `http.server.active_requests` (aligned with the Go and Python SDKs; the former Express-only request-count counter has been removed—derive request counts from `http.server.request.duration_count`). Route, method, status, scheme, host, and protocol attributes follow OpenTelemetry HTTP semantic conventions:
  - Both HTTP metrics use the server span’s `url.scheme` (`http` or `https`). The active counter uses the same method and scheme at request start and finish. For 5xx responses, the duration histogram and span set `error.type` to the status code string (for example, `"503"`). They omit it for 2xx, 3xx and 4xx responses. Express reads `req.protocol` according to the app’s `trust proxy` setting. If the connection closes before headers are sent, the SDK records `error.type="connection_closed"` and omits `http.response.status_code`.
  - **Route templates.** `http.route` and the span name are built only from route and mount templates—never from concrete request paths, `req.baseUrl`, or request casing. Direct string routes (`app.get("/orders/:id", ...)`) and string routes under fixed-segment static, parameterized, or nested string mounts (`app.use("/api", router)`, `app.use("/tenants/:tenantId", router)`, nested `outer.use("/v2", inner)`, and mounted sub-apps) registered after `init()` or `lo.express()` report the full template (including when a handler throws and triggers error unwinding). Unmatched requests (404), middleware-only responses with no matched route, matched `RegExp` or array routes (e.g., `app.get(/^\/re\/(\d+)$/)`, `app.get(["/a/:id", "/b/:id"])`), `RegExp`, array, or variable-segment mounts (wildcards, optional or repeated segments, custom regex groups), routers mounted before `init()` / `lo.express()`, and `lo.express()` installed only inside an already-mounted router omit `http.route` from spans and metrics and use only the method as the span name (shown as "Unmatched route" in the console; replaces the previous `"/*"` placeholder—update dashboards or alert rules that matched `"/*"` to filter on `http.route=""`). Note: `init()` wraps Express's `Router` `.use` for the lifetime of the process even if `lo.express()` is never used, and `shutdown()` does not undo it; loading both the CommonJS and ES module builds of `@lazy-observe/node` in the same process reports mounted routes without a template; and a route that matched and then called `next()` keeps its template even if the request ends in 404.
  - **Method normalization.** Standard HTTP methods (`CONNECT`, `DELETE`, `GET`, `HEAD`, `OPTIONS`, `PATCH`, `POST`, `PUT`, `TRACE`) are recorded verbatim. Any other method accepted by Node's HTTP parser (for example `PROPFIND`; unrecognized method tokens are rejected with `400` before Express runs) is recorded as `http.request.method="_OTHER"` on spans and metrics, with `http.request.method_original` on spans only and `"HTTP"` as the span name's method prefix (`HTTP` or `HTTP <route>`).
- `lo.expressError()` records the exception on the request span and sends error protocol v1 events with `platform: "node"`. V8 frames are outermost-first and dependency frames have `in_app: false`.
- `lo.pino(options?)` returns a configured Pino logger. `lo.winston()` returns a Winston transport. Both add `service.name`, `trace_id`, and `span_id`, export through OTLP logs, and tee to stdout by default.
- Runtime metrics cover mean event-loop delay, heap used/total, and active handles. Collection uses `perf_hooks` and an explicit unref'd timer.
- Continuous profiling uses Node's inspector sampler without opening a debug port. Each cycle runs 1 ms CPU sampling for 10 seconds plus one sampled-heap profile. Collection and upload are decoupled; profiles retain one stable `upload_id` across retries. Inspector setup failure disables profiling with one warning.
- `lo.reportError(error)` constructs and enqueues an application error, then resolves without waiting for export.
- `lo.wrapLLMFetch(fetch?)` explicitly wraps a Fetch implementation for OpenAI-compatible `/chat/completions`, Anthropic `/v1/messages`, and Ollama `/api/chat` calls. It records `gen_ai.*` model and token attributes, including usage from final SSE chunks, without patching Fetch or a provider SDK.

### LLM calls

The returned function can be passed to the official OpenAI client's `fetch` option or called directly:

```ts
const tracedFetch = lo.wrapLLMFetch();
const openai = new OpenAI({ apiKey: process.env.OPENAI_API_KEY, fetch: tracedFetch });
```

By default spans record `gen_ai.operation.name`, current `gen_ai.provider.name` (plus deprecated `gen_ai.system` for compatibility), request/response model, and provider-returned token usage attributes for input (`gen_ai.usage.input_tokens`), output (`gen_ai.usage.output_tokens`), cache-read (`gen_ai.usage.cache_read.input_tokens`), cache-creation (`gen_ai.usage.cache_creation.input_tokens`), and reasoning (`gen_ai.usage.reasoning_tokens`) tokens, without capturing prompt or completion content. OpenAI streaming usage is recorded only when returned by the server (for example with `stream_options.include_usage`); otherwise `gen_ai.usage.missing=true` is recorded and no value is guessed.

Set `captureLLMContent: true` only after reviewing your privacy requirements. This records `gen_ai.prompt` and `gen_ai.completion`, each truncated to 4 KiB. **The application is responsible for redacting secrets, personal data, and other sensitive content before it reaches the SDK.**

### Browser-to-server trace continuity

The Express middleware explicitly extracts the W3C `traceparent` request header. A request instrumented by `@lazy-observe/browser` therefore keeps the browser trace ID; the Express server span uses the browser span as its remote parent. No HTTP library is patched.

### Winston

```ts
import winston from "winston";
const logger = winston.createLogger({ transports: [lo.winston()] });
```

See `examples/express` for a complete runnable application.

## Delivery reliability

Custom error and profile delivery is bounded, non-blocking, in-memory, and
at-least-once. Capacity includes an active export. A full queue drops new work;
retry exhaustion drops the retained batch only after three attempts. Both emit
a local warning. `lo.diagnostics().droppedTelemetry` exposes the local total;
when metrics are enabled, the same drops are exported as
`lazy_observe_sdk_dropped_telemetry` with only `signal` and `reason` attributes.

`shutdown({timeoutMs})` stops accepting new custom telemetry, drains both queues
and shuts down the OTel providers within the caller budget, and rejects with the
export error or timeout. When multiple queues or OTel providers fail,
`shutdown()` rejects with an `AggregateError`. OTel traces and logs keep their
native bounded processors (queue 2048, maximum export batch 512), without
another wrapper queue. There is no disk spool.

## Public API

`init`, `parseDSN`, `redactDSN`, `MAX_ERROR_EVENT_BYTES`, `parseV8Stack`,
`sanitizeErrorEvent`, `sanitizeUrl`, `extractTraceparent`,
`resolveCompression`, `resolveSignals`, and the configuration, compression,
delivery, diagnostic, shutdown, DSN, error, and stack-frame types are exported.
A client exposes `express`, `expressError`, `pino`, `winston`, `wrapLLMFetch`,
`reportError`, `diagnostics`, `signals`, and `shutdown`.

## Compatibility

See the [server and client SDK version compatibility matrix](https://github.com/eimsound/lazy-observe/blob/main/docs/version-matrix.md) for supported protocol endpoints, degradation rules, and compatible server versions.

## Dependency policy

There is no `@opentelemetry/auto-instrumentations`, `require-in-the-middle`, or equivalent module loader. Direct production dependencies and licenses are recorded in [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md).
