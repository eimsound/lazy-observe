# lazy-observe browser SDK

Framework-independent error capture, Web Vitals, distributed tracing and privacy-first Session Replay for a self-hosted lazy-observe gateway.

## Quick start

```sh
pnpm add @lazy-observe/browser @lazy-observe/react
pnpm add -D @lazy-observe/bundler-plugin
```

Install `@lazy-observe/browser` alone if your application does not use React, and add `rrweb` when enabling session replay.

```ts
import { init } from "@lazy-observe/browser";

init({
  dsn: "http://host:3100/p/myapp@token",
  replay: { onErrorOnly: true }
});
```

Importing either package has no global side effects. `init()` installs the configured browser listeners and wrappers, and `client.close()` restores them. Every ingest request authenticates with `Authorization: Bearer <token>`; tokens are never put in URLs. Because the Beacon API cannot set that required header, unload delivery uses `fetch` with `keepalive` instead of `navigator.sendBeacon`.

## Configuration

| Option | Default | Meaning |
|---|---:|---|
| `dsn` | required | `<origin>/p/<project>@<token>[/]` (at most one optional trailing `/`) |
| `serviceName` | `location.hostname \|\| "browser"` | Service name attached to browser traces and drop diagnostics |
| `errors` | `true` | Capture `error` and `unhandledrejection`, batch and upload |
| `vitals` | `true` | Report LCP, CLS, INP, TTFB and FCP with normalized low-cardinality device/browser/OS dimensions; pass `{ country: "US" }` to attach an explicit ISO-2 country code |
| `country` | unset | Optional explicit 2-letter ISO 3166-1 alpha-2 country code attached to Web Vitals (never guessed from locale/timezone; update dynamically with `setCountry()`) |
| `fetchTracing` | `true` | Patch fetch and XHR; use `{autoPatch:false}` for explicit `wrapFetch()` only |
| `fetchTracing.allowlist` | `[]` | Extra cross-origin URL prefixes or regular expressions; same-origin is always allowed |
| `replay` | enabled | `false` disables replay; see sampling below |
| `release`, `environment` | unset | Copied to error events |
| `beforeSend` | unset | Modify an error event, or return null/undefined to drop it |
| `errorLimitPerMinute` | `60` | Per-page storm protection |
| `errorBatchSize` | `10` | Flush queue at this many events |
| `errorFlushIntervalMs` | `5000` | Periodic error queue flush |
| `delivery.errorQueueCapacity` | `100` | Maximum queued plus in-flight error events |
| `delivery.traceQueueCapacity` | `1000` | Maximum queued plus in-flight browser spans |
| `delivery.vitalQueueCapacity` | `50` | Maximum queued plus in-flight Web Vitals measurements |
| `delivery.replayQueueCapacity` | `10` | Maximum queued plus in-flight Replay segments |
| `delivery.diagnosticQueueCapacity` | `20` | Maximum queued plus in-flight drop measurements |
| `delivery.maxAttempts` | `3` | Total attempts per custom batch |
| `delivery.retryInitialMs`, `delivery.retryMaxMs` | `100`, `2000` | Capped exponential retry delay |

### Replay sampling and privacy

Replay defaults to `{sampleRate: 0.1, onErrorFullCapture: true}`. Sampled sessions upload throughout the session every 10 seconds or 500 KB. Unsampled sessions retain a local 60-second ring only; an error uploads that look-back with `X-LO-Replay-Error: 1`. `onErrorOnly: true` disables normal sampling but keeps error look-back. `replay: false` disables all recording.

rrweb is loaded asynchronously only after `init()`. All input values are masked (`maskAllInputs`), and `[data-lo-block]` subtrees are blocked by default. Set `blockSelector` to a stricter application selector. Replay uploads segments to the fixed `/api/replay/segments` path with `X-LO-Replay-Session` and `X-LO-Replay-Seq` headers (keeping cross-origin CORS preflights cacheable) and uses `CompressionStream('gzip')` when available; identity fallback is marked by `X-LO-Replay-Compression: identity`.

Replay also adds structured timeline markers for captured errors, instrumented fetch/XHR requests, and Web Vitals. Request markers contain only method, URL path, status, and duration; origins, credentials, query strings, fragments, request bodies, and response bodies are never recorded. Vital markers contain only `name`, `value`, and the `web-vitals` rating. Markers observed while rrweb is loading are queued until recording starts.

### Trace behavior

Automatic fetch/XHR wrapping adds a sampled W3C header `00-<32hex>-<16hex>-01` to same-origin and configured allowlist targets. Existing fetch `traceparent` headers are preserved. Cross-origin injection requires the target CORS policy to allow `traceparent`.

Use `startSpan()` to define the causal scope of a user action. The span is active for a synchronous callback or until an asynchronous callback settles. Errors captured in that scope use the action context. Instrumented fetch/XHR requests use the same trace ID with a new request span ID; a request never replaces the action context used by errors.

```ts
import { captureException, startSpan } from "@lazy-observe/browser";

await startSpan({ name: "submit checkout" }, async (span) => {
  await fetch("/api/checkout");
  captureException(new Error("checkout rendering failed"));
  console.log(span.context.trace_id);
});
```

Nested callbacks inherit their parent trace. Overlapping top-level callbacks use separate traces. If multiple independent asynchronous scopes are pending and the currently executing scope cannot be identified without a browser-wide async hook, the SDK omits implicit trace context instead of guessing the most recent scope. Preserve the callback's `span.context` and pass it explicitly for framework work that captures an error later:

```ts
let checkoutTrace;
await startSpan({ name: "submit checkout" }, async (span) => {
  checkoutTrace = span.context;
  await scheduleFrameworkUpdate();
});

captureException(new Error("delayed framework failure"), { trace: checkoutTrace });
```

After a callback resolves, rejects, or throws, its context is removed. An unrelated later error is never attached to the last completed request or action.

For explicit instrumentation:

```ts
const client = init({ dsn, fetchTracing: { autoPatch: false } });
const tracedFetch = client.wrapFetch(window.fetch.bind(window));
```

### Delivery reliability

Errors, browser spans, Web Vitals, Replay segments, and SDK drop diagnostics use
separate bounded in-memory queues. Capacity includes the batch currently being
exported; enqueue never waits for the network. A full queue drops new telemetry,
and a failed batch (including a drained Replay segment) remains resident until
its finite retry budget is exhausted. Web Vitals use a dedicated queue
(`capacity: 50`, `batchSize: 10`, `flushIntervalMs: 1500`, `60 KiB` keepalive
budget) that deduplicates unsent readings by `(name, page)` keeping the latest
value and splits batches at `<= 32` distinct pages; permanent 4xx rejections
drop immediately as `server_rejected` (408 and 429 are transient and retry),
and exhausted or full-queue drops report with `signal: "vitals"`. Each drop
emits a local `console.warn`.

`client.diagnostics().droppedTelemetry` returns the page-local total. Drop
measurements use stable IDs and are sent to the dedicated SDK diagnostic ingest,
which writes `lazy_observe_sdk_dropped_telemetry`; they are not disguised as Web
Vitals. Diagnostic queue failure is counted locally without recursively creating
another diagnostic. An HTTP `422` from an older server rejects the whole batch,
including measurements the server does recognize. Because HTTP `422` is a
non-retryable 4xx server rejection, the SDK drops the batch immediately without
retrying and records it locally as a `diagnostic` / `server_rejected` drop whose
count is the batch size.

`visibilitychange` (`hidden`) and `pagehide` call `flush(true)` with Fetch
`keepalive` as best effort only, synchronously dispatching queued keepalive
batches even while an earlier async drain or retry is in flight. It does not
claim durable or guaranteed unload delivery. `close()` drains finite retry
budgets, restores installed hooks, and uses no disk spool.

### React

```tsx
import { ErrorBoundary, useRouteTracking } from "@lazy-observe/react";

function Route({ pathname }: { pathname: string }) {
  useRouteTracking(pathname);
  return <Page />;
}

<ErrorBoundary fallback={(error) => <p>{error.message}</p>}><App /></ErrorBoundary>
```

`useRouteTracking()` can also run without an argument to watch browser back/forward and hash changes. Pass your router's current pathname for client-side push navigation. Page values are normalized by removing query and hash.

## Public API

`@lazy-observe/browser` exports `init`, `startSpan`, `captureException`,
`setPage`, `setCountry`, `wrapFetch`, configuration/payload/diagnostic/vital
types, and the independently testable helpers `parseDsn`, `redactDsn`,
`MAX_ERROR_EVENT_BYTES`, `sanitizeErrorEvent`, `sanitizeUrl`, `parseStack`,
`isInApp`, `MinuteRateLimiter`, `ReplayRingBuffer`, trace helpers
(`createTraceContext`, `isTraceparent`, `parseTraceparent`, `traceparent`), and
Web Vitals dimension helpers (`collectVitalDimensions`, `detectBrowserFamily`,
`detectDeviceType`, `detectOSFamily`, `normalizeCountryCode`). The client
returned by `init` exposes `sessionId`, `startSpan`, `captureException`,
`wrapFetch`, `setPage`, `setCountry`, `diagnostics`, `flush`, and `close`.

`@lazy-observe/react` exports `ErrorBoundary` and `useRouteTracking`. `withProfiler` is intentionally outside this delivery.

## Compatibility

See the [server and client SDK version compatibility matrix](https://github.com/eimsound/lazy-observe/blob/main/docs/version-matrix.md) for supported protocol endpoints, degradation rules, and compatible server versions.

## Development

On a clean checkout, build `@lazy-observe/bundler-plugin` before installing the
full workspace so `dist/cli.js` exists when pnpm links workspace binaries:

```sh
mise exec -- pnpm install --frozen-lockfile --filter @lazy-observe/bundler-plugin
mise exec -- pnpm --filter @lazy-observe/bundler-plugin build
mise exec -- pnpm install --frozen-lockfile
mise exec -- pnpm build
mise exec -- pnpm test
LO_E2E_PLATFORM_URL=http://127.0.0.1:3100 \
LO_E2E_TOKEN=lo_... \
LO_E2E_ADMIN_PASSWORD=... \
  mise exec -- ./e2e.sh
```

You can also run `mise run sdk-browser` from the repository root to execute the
two-step install, build, typecheck, unit tests, and license check.

`mise run sdk-browser` and the CI `Browser SDK` job only run unit tests. The real-platform
journey is `./e2e.sh`. The standard way to run it is `mise run sdk-journeys` from the
repository root. It starts a throwaway platform (temporary data dir, free ports, known
admin password) and runs the Go, Node, Python and Browser journeys in turn; the CI
`SDK journeys` job runs the same task. To run only this journey, point it at an
already running lazy-observe platform. It builds and starts the Go Fiber and Node Express examples
plus both Vite examples, then uses Chromium to verify cross-origin error, Web Vitals
and Replay ingest, W3C trace propagation, React ErrorBoundary capture, and
platform-side query persistence.

- `LO_E2E_PLATFORM_URL`: base URL of the running platform.
- `LO_E2E_TOKEN`: the `default` project's API token (`lo_...`). It only builds the
  ingest DSN; project tokens are ingest-only and get `403` on read routes.
- `LO_E2E_ADMIN_PASSWORD`: the `admin` password. Every read in the journey uses the
  admin session cookie plus `X-LO-Project: default`.

On a fresh data directory the platform writes the bootstrap admin password to
`<data_dir>/initial-admin-password` (mode 0600) and logs only that path, plus the
`default` project token once on first start. When not running as root, `./e2e.sh`
checks `sudo -n true` first and only invokes `sudo` (`apt-get update`) and passes
`--with-deps` (`playwright install --with-deps --only-shell chromium`, falling
back to browser-only installation if system package installation fails) when
running as root or when passwordless `sudo` succeeds. Otherwise it skips
`--with-deps` and runs `playwright install --only-shell chromium`.

See `examples/vanilla` and `examples/react` for Vite demos that can report to a
local gateway.
