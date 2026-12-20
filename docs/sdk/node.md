# Node SDK

The Node SDK instruments Express, Pino, Winston, runtime metrics, and platform error events explicitly. Importing `@lazy-observe/node` does not patch modules or set a global OpenTelemetry provider.

## Install

`@lazy-observe/node` requires Node.js `>=22.15`.

```sh
pnpm add @lazy-observe/node
```

To build from a local repository checkout, run from `sdk/node`:

```sh
mise exec -- pnpm install --frozen-lockfile
mise exec -- pnpm build
```

## Express setup

```ts
import express from "express";
import { init } from "@lazy-observe/node";

const lo = init({
  dsn: "http://127.0.0.1:3100/p/default@TOKEN",
  serviceName: "checkout-api"
});
const app = express();
app.use(lo.express());
const logger = lo.pino();

app.get("/", (_req, res) => {
  logger.info("hello from express");
  res.json({ ok: true });
});

app.use(lo.expressError());
app.use((error: Error, _req, res, _next) => {
  res.status(500).json({ error: error.message });
});
```

Install `expressError()` after your routes and before the application's final error handler. Shut down providers during process termination:

```ts
await lo.shutdown();
```

## Configuration

| Option | Default | Behavior |
| --- | --- | --- |
| `dsn` | required | `<origin>/p/<project>@<token>[/]` (at most one optional trailing `/`). This `lo_...` project API token can only ingest. Read routes reject it with `403 ingest_only_token`. Querying requires a `lou_...` user API token and the `X-LO-Project` header. See the [deployment guide](../deployment.md#query-api-mcp-and-grafana). |
| `serviceName` | `process.title` | OpenTelemetry service name and logger field. |
| `serviceVersion` | unset | OpenTelemetry service version. |
| `metrics`, `logs`, `traces` | `true` independently | Enable or disable each signal. |
| `sampleRate` | `1` | Parent-based head sampling, from `0` through `1`. |
| `compression` | `"none"` | OTLP/HTTP payload compression (`""`, `"none"`, or `"gzip"`). When empty or unset, honors `OTEL_EXPORTER_OTLP_<SIGNAL>_COMPRESSION` then `OTEL_EXPORTER_OTLP_COMPRESSION`, defaulting to `"none"`. Explicit config overrides env vars. |
| `teeToStdout` | `true` | Also write Pino and Winston records locally. |
| `exportIntervalMs` | `5000` | Metrics and log export interval in milliseconds. |
| `runtimeMetricsIntervalMs` | `1000` | Event loop, heap, and active-handle collection interval in milliseconds. |
| `captureUnhandledErrors` | `false` | Report unhandled rejections and observe uncaught exceptions. |
| `captureLLMContent` | `false` | Capture `gen_ai.prompt` and `gen_ai.completion` span attributes, truncated to 4 KiB each. |
| `profiling` | `true` | Collect and upload V8 CPU and sampled-heap pprof profiles. |
| `profilingInterval` | `60000` | Cycle interval in milliseconds. Each cycle includes a 10-second CPU window. |
| `release`, `environment`, `tags` | unset | Fields copied to error events. |
| `delivery.errorQueueCapacity` | `100` | Maximum queued plus in-flight custom error events. |
| `delivery.profileQueueCapacity` | `6` | Maximum queued plus in-flight profiles. |
| `delivery.maxAttempts` | `3` | Total attempts for each custom delivery batch. |
| `delivery.retryInitialMs`, `delivery.retryMaxMs` | `100`, `2000` | Capped exponential retry delay in milliseconds. |
| `shutdownTimeoutMs` | `10000` | Default shutdown budget in milliseconds when `shutdown()` omits `timeoutMs`. |

The Express middleware extracts W3C `traceparent` explicitly and records request count, duration, and active requests. Runtime collection uses `perf_hooks` and an unreferenced timer.

## Pino and Winston

`pino` and `winston-transport` are optional peer dependencies. The SDK loads them lazily only when you call `lo.pino()` or `lo.winston()`. Install them in your application only when you use those integrations.

```ts
const pinoLogger = lo.pino({ level: "info" });
```

```ts
import winston from "winston";

const winstonLogger = winston.createLogger({
  transports: [lo.winston()]
});
```

Both integrations add `service.name`, `trace_id`, and `span_id` when context is available and export OTLP logs.

## Error reporting

`expressError()` records the exception on the active request span and sends a platform error event. Report handled errors directly when needed:

```ts
try {
  await chargeCard();
} catch (error) {
  await lo.reportError(error, { url: "/checkout" });
  throw error;
}
```

Before queuing an error event, the built-in `sanitize` pipeline strips URL credentials, query strings (`?...`), and fragments (`#...`) by default. It also caps long messages, tags, and stack frames, and trims each event to fit the 200 KiB gateway budget. The bounded `DeliveryQueue` splits batches by byte budget, drops permanent 4xx rejections immediately as `server_rejected`, and retries transient failures (`408`, `429`, `5xx`, timeouts, and network errors) using `Retry-After` or Full Jitter exponential backoff.

Setting `captureUnhandledErrors: true` installs an `uncaughtExceptionMonitor` listener. It observes both `uncaughtException` and unhandled promise rejections under Node's default throw behavior without suppressing Node's normal fatal exit semantics. Prefer explicit error handling when possible.

## LLM calls

`lo.wrapLLMFetch(baseFetch?)` explicitly wraps a Fetch implementation for OpenAI-compatible `/chat/completions`, Anthropic `/v1/messages`, and Ollama `/api/chat` calls without patching global `fetch` or provider SDKs. Pass the returned function to the official OpenAI client's `fetch` option or call it directly:

```ts
const tracedFetch = lo.wrapLLMFetch();
const openai = new OpenAI({ apiKey: process.env.OPENAI_API_KEY, fetch: tracedFetch });
```

By default, spans record `gen_ai.operation.name`, `gen_ai.provider.name`, deprecated `gen_ai.system` for compatibility, request and response models, and token usage attributes when returned by the provider, including input (`gen_ai.usage.input_tokens`), output (`gen_ai.usage.output_tokens`), cache-read (`gen_ai.usage.cache_read.input_tokens`), cache-creation (`gen_ai.usage.cache_creation.input_tokens`), and reasoning (`gen_ai.usage.reasoning_tokens`) tokens, as well as usage from final SSE chunks. OpenAI streaming usage is recorded only when the server returns it, for example with `stream_options.include_usage`. Otherwise the SDK records `gen_ai.usage.missing=true` without guessing token counts.

Enable `captureLLMContent: true` only after reviewing your privacy requirements. It records `gen_ai.prompt` and `gen_ai.completion`, truncated to 4 KiB each. The application must redact secrets, personal data, and other sensitive content before it reaches the SDK.

## Continuous profiling and replay

Profiling starts by default. You can configure it explicitly:

```ts
const lo = init({
  dsn,
  serviceName: "checkout-api",
  profiling: true,
  profilingInterval: 60_000
});
```

The SDK uses a Node inspector session without opening a debug port. Each cycle samples CPU at 1 ms for 10 seconds and takes one sampled-heap profile, converts both to pprof, gzips them, and uploads them to `/api/profiles`. Upload failures back off up to 15 minutes. An inspector setup failure disables profiling after one warning. Calling `shutdown()` stops the profiler. Set `profiling: false` when the process cannot tolerate profiling or when another inspector profiler owns the session.

Session replay is browser-only.

See the runnable [Express example](https://github.com/eimsound/lazy-observe/blob/main/sdk/node/examples/express/src/main.ts).
