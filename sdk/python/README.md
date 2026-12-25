# lazy-observe Python SDK

Explicit Django and Django REST Framework (DRF) instrumentation for the
lazy-observe observability platform, aligned with the Go Fiber SDK. It covers
HTTP metrics, traces, 5xx Issue capture, correlated logs, explicit database
spans, and LLM call tracking. Experimental, opt-in
[continuous profiling](#continuous-profiling-experimental) is available on a
narrow set of interpreters. Importing the package installs no hooks and changes
no global OpenTelemetry providers.

## Install

Requires Python 3.9 or newer. The PyPI package name is `lazy-observe`, and the
import name is `lazy_observe`.

```sh
uv add lazy-observe
# or, with pip:
pip install lazy-observe
```

Add the optional `django` extra (`Django>=4.2` and `djangorestframework>=3.14`)
when using the Django or DRF adapters:

```sh
uv add "lazy-observe[django]"
# or, with pip:
pip install "lazy-observe[django]"
```

See the [version compatibility matrix](https://github.com/eimsound/lazy-observe/blob/main/docs/version-matrix.md)
for server compatibility and degradation rules.

## Three-line setup

```python
import lazy_observe

lo = lazy_observe.init({"dsn": "http://host:3100/p/myapp@token", "service_name": "checkout-api"})
```

Add the middleware to Django `settings.py`:

```python
MIDDLEWARE = ["lazy_observe.DjangoMiddleware", ...]
REST_FRAMEWORK = {
    "EXCEPTION_HANDLER": "lazy_observe.drf.exception_handler",
}
LOGGING = {
    "version": 1,
    "disable_existing_loggers": False,
    "handlers": {"lazy_observe": {"class": "lazy_observe.LazyObserveLogHandler"}},
    "loggers": {"": {"handlers": ["lazy_observe"], "level": "INFO"}},
}
```

Shut the SDK down cleanly on process exit:

```python
lo.shutdown(timeout=10.0)
```

`init` never raises. Check `lo.err()`. On invalid configuration, `lo` is a safe
degraded instance.

## Signals

| Python SDK | Go SDK equivalent |
| --- | --- |
| `lazy_observe.DjangoMiddleware` (server span, `http.server.request.duration`, `http.server.active_requests`, `traceparent` extraction, unhandled exception capture as HTTP 500, error event, and Issue; follows OpenTelemetry HTTP semantic conventions by omitting `http.route` and using `<METHOD>` as the span name when no route matches, replacing the previous `"unmatched"` placeholder—update dashboards or alert rules matching `"unmatched"` to filter on `http.route=""`—and normalizing unknown HTTP methods to `http.request.method="_OTHER"` on spans, metrics, and error tags with `http.request.method_original` on spans only and `"HTTP"` as the span name's method prefix) | `lo.Fiber()` |
| `lazy_observe.drf.exception_handler` (queues 5xx API exceptions for Issue aggregation) | Fiber 5xx capture |
| `LazyObserveLogHandler` (injects `service.name`, `trace_id`, and `span_id`, exports OTLP logs) | `lo.Slog()` |
| `lo.django_db()` context manager (explicit `connection.execute_wrapper`, DB CLIENT spans, `db.client.operation.duration`, optional SQL capture) | `lo.WrapDB` |
| `lo.llm_transport()` httpx transport (OpenAI, Anthropic, and Ollama spans with `gen_ai.*` attributes and token usage) | `lo.LLMTransport` |
| `lo.capture_exception(exc)` (error event with stack and trace correlation) | `lo.CaptureException(ctx, err)` |
| `process.runtime.python.threads`, `.memory.rss`, and `.gc.count` | `process.runtime.go.goroutines`, `.memory.heap_alloc`, and `.gc.count` |
| `profiling=True` (experimental, opt-in CPU profiling with `type=cpu` on Linux with free-threaded CPython 3.15+ and the GIL disabled; see below) | pprof CPU, heap, and goroutine profiling |
| `lo.shutdown()` and `lo.diagnostics().dropped_telemetry` (drains bounded queues, flushes OTel, returns first failure) | `lo.Shutdown(ctx)` and `lo.Diagnostics().DroppedTelemetry` |

Both HTTP metrics use the server span’s `url.scheme` (`http` or `https`). The active counter uses the same method and scheme at request start and finish. For 5xx responses, the duration histogram and span set `error.type` to the status code string (for example, `"503"`). They omit it for 2xx, 3xx and 4xx responses. Django determines the scheme with `request.is_secure()`. Set `SECURE_PROXY_SSL_HEADER` only if your trusted proxy strips incoming copies of that header and sets it itself.

All signals are opt-in switches (`metrics`, `logs`, and `traces` follow the Go
matrix: all three false means all enabled). Optional `compression` (`""`,
`"none"`, or `"gzip"`, default `"none"`) controls OTLP/HTTP payload compression
and honors `OTEL_EXPORTER_OTLP_<SIGNAL>_COMPRESSION` and
`OTEL_EXPORTER_OTLP_COMPRESSION` when empty. Explicit config takes precedence
over env vars. `lo.diagnostics().dropped_telemetry` exposes bounded-delivery
losses, and `lazy_observe_sdk_dropped_telemetry` is exported as a
low-cardinality metric.

See the [examples/django](https://github.com/eimsound/lazy-observe/tree/main/sdk/python/examples/django)
project for a runnable Django and DRF app, and
[docs/sdk/python.md](https://github.com/eimsound/lazy-observe/blob/main/docs/sdk/python.md)
for the full configuration table and parity notes.

## Continuous profiling (experimental)

Off by default. Opt in with `profiling=True`:

```python
lo = lazy_observe.init({
    "dsn": "http://host:3100/p/myapp@token",
    "service_name": "checkout-api",
    "profiling": True,
    "profiling_interval": 60,  # seconds between window starts (default 60)
})
```

- **Supported environment.** Sampling runs only on Linux with a free-threaded
  CPython 3.15+ build (`python3.15t`) when `sys._is_gil_enabled()` is `False`
  at run time. The rest of the SDK still supports CPython 3.9+.
- **Fallback behavior elsewhere.** On CPython 3.9 to 3.14, the regular 3.15 GIL
  build, a 3.15t build whose GIL was switched back on (`PYTHON_GIL=1`,
  `-X gil=1`, or a C extension that needs the GIL), macOS, and Windows, the SDK
  logs one warning and does not sample. The warning carries a stable
  `reason=<code>` and a link to the
  [per-code explanation](https://github.com/eimsound/lazy-observe/blob/main/docs/sdk/python.md#continuous-profiling).
  Sampling also stops for good if the GIL comes back or the sampler keeps
  failing.
- **Sampling schedule.** Every `profiling_interval` seconds (default 60), the
  profiler records one 10-second window at 100 Hz (CPU time across all threads)
  and uploads it to `/api/profiles`.
- **Measured overhead (3.15.2t).** The sampling thread uses about 1.75% of one
  core with one thread and about 9% with 64 threads while a window runs.
  Averaged over the default 60-second interval, that is about one sixth as
  much. Importing the sampler increases RSS by 15 to 19 MiB.
- **Greenlets are unsupported.** Code running inside a greenlet is invisible to
  the sampler. gevent and eventlet make more than 50% of ticks fail, so
  profiling turns itself off (`sample_failure_rate`). Libraries that use
  greenlets locally, such as SQLAlchemy asyncio, do not trigger that cutoff,
  but CPU time spent inside their greenlets is missing from the flame graph.
- **Service-wide aggregation.** The flame graph is a sum over all processes and
  instances of the service, and cannot be split by process or instance.

## Development

The interpreter and the virtualenv come from [uv](https://docs.astral.sh/uv/); no system Python
or pip is involved. The standard entry is the repository's mise task, which pins uv, creates
`sdk/python/.venv`, installs the `[test]` extras and runs pytest. `LO_SDK_PYTHON_VERSION`
picks the interpreter (default `3.13`; the CI matrix uses `3.9`, `3.13`, `3.15`, `3.15t`
and the non-blocking pre-release `3.16`):

```sh
mise run sdk-python
LO_SDK_PYTHON_VERSION=3.15t mise run sdk-python
```

The equivalent by hand, from `sdk/python`:

```sh
uv venv --python 3.15t .venv
uv pip install --python .venv/bin/python -e ".[test]"
.venv/bin/python -m pytest -q tests
```

Only 3.15t actually samples; on 3.9, 3.13 and the 3.15 GIL build the profiling tests check that the
switch warns and samples nothing, and the real-sampler tests are skipped.

`pyproject.toml` sets `[tool.uv] exclude-newer = "7 days"`: uv only resolves package versions that
have been on PyPI for at least seven days, the same minimum release age as the repository's
`scripts/release-age.env`. It applies to `uv pip install` and to the build backend that `uv build`
resolves. Release artifacts are built the same way; the local dry run verifies the version in
`pyproject.toml` against the tag and runs `uv build` with a uv-managed Python 3.13
(`--managed-python`, never the system interpreter) into `sdk/python/dist`:

```sh
SDK_TAG=sdk-python-v0.1.0 mise run sdk-python-release
```

To run the real-platform journey:

```sh
LO_E2E_PLATFORM_URL=http://127.0.0.1:3100 \
LO_E2E_TOKEN=lo_... \
LO_E2E_ADMIN_PASSWORD=... \
  ./e2e.sh
```

`mise run sdk-python` and the CI `Python SDK` matrix only run pytest. The real-platform
journey is `./e2e.sh`. The standard way to run it is `mise run sdk-journeys` from the
repository root: it starts a throwaway platform (temporary data dir, free ports, known
admin password) and runs the Go, Node, Python and Browser journeys in turn; the CI
`SDK journeys` job runs the same task. To run only this journey, point it at an
already running lazy-observe platform:

- `LO_E2E_PLATFORM_URL`: base URL of the running platform.
- `LO_E2E_TOKEN`: the `default` project's API token (`lo_...`). It only builds the
  ingest DSN; project tokens are ingest-only and get `403` on read routes.
- `LO_E2E_ADMIN_PASSWORD`: the `admin` password. Every read in the journey uses the
  admin session cookie plus `X-LO-Project: default`.
- `LO_E2E_PYTHON` (optional): interpreter with the `[test]` extras installed;
  defaults to `.venv/bin/python`.
