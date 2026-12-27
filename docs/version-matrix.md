# Server and client SDK version compatibility matrix

This document is the source of truth for version compatibility between the lazy-observe server and the four client SDKs (Go, Node, Browser, and Python). Server releases, SDK releases, and protocol changes follow this file and update it on every release.

## 1. Why a declarative matrix instead of runtime handshakes

During the pre-GA (v0.x) phase, traffic is small and changes are frequent. Adding a runtime protocol handshake (sending a protocol version header, reporting SDK versions, and branching server behavior) costs more than it pays back. Both sides would need simultaneous negotiation logic, version mapping tables, and fallback paths that would be rewritten or deleted on almost every pre-GA change.

For now, lazy-observe combines a declarative matrix with CI enforcement:

- **Single protocol version number.** Section 2 defines the protocol baseline in this document.
- **Declarative matrix document.** This file anchors compatibility to the server protocol version, and every SDK README under `sdk/` links to it.
- **Monorepo enforcement.** The server and all four SDKs live in one repository (`sdk/{go,node,browser,python}`). Protocol changes update this matrix in the same PR and run one CI suite across both sides (Section 4).
- **SDK degradation rules.** When a private ingest endpoint returns 404 or another 4xx status, SDKs degrade silently, record diagnostics, and never throw into application code.

At general availability (GA), the project will move to runtime enforcement with an `X-LO-Protocol-Version` header, SDK version reporting in diagnostics, and automated CI checks for matrix consistency. Section 6 outlines that migration path.

## 2. Protocol anchor

The current v0.x (pre-GA) server protocol baseline is **v0** (no handshake and no version negotiation field). The server pairs this protocol version with its compile-time `main.Version`: `dev` for unreleased development builds, or a semantic version such as `0.1.0` (the release tag without its `v` prefix) injected through `-ldflags` during releases. Only this document records the server protocol version; no request field carries it.

### 2.1 Supported protocol endpoints

| Category | Endpoint | Details |
| --- | --- | --- |
| OTLP metrics (HTTP) | `POST /v1/metrics` | OpenTelemetry protocol with standard OTLP/HTTP payload; accepts optional `Content-Encoding: gzip` (`x-gzip`) up to the 52 MiB decoded body limit, counts decoded bytes in `ingest_rate_limit`, streams validated gzip passthrough to remote VictoriaMetrics upstreams, and decodes to plaintext on loopback |
| OTLP logs (HTTP) | `POST /v1/logs` | Forwarded by the gateway to VictoriaLogs `insert/opentelemetry/v1/logs`; accepts optional `Content-Encoding: gzip` (`x-gzip`) up to 52 MiB decoded, counts decoded bytes in `ingest_rate_limit`, streams validated gzip passthrough to remote VictoriaLogs upstreams, and decodes to plaintext on loopback |
| OTLP traces (HTTP) | `POST /v1/traces` | Forwarded by the gateway to VictoriaTraces `insert/opentelemetry/v1/traces`; accepts optional `Content-Encoding: gzip` (`x-gzip`) up to 52 MiB decoded, counts decoded bytes in `ingest_rate_limit`, streams validated gzip passthrough to remote VictoriaTraces upstreams, and decodes to plaintext on loopback |
| OTLP traces (gRPC) | `opentelemetry.proto.collector.trace.v1.TraceService/Export` | Native OTLP/gRPC ingest (default `:4317`, enabled via `otlp_grpc.enabled`, supports gzip and native TLS), forwarded to VictoriaTraces `insert/opentelemetry/v1/traces` |
| OTLP metrics (gRPC) | `opentelemetry.proto.collector.metrics.v1.MetricsService/Export` | Native OTLP/gRPC ingest (default `:4317`), forwarded to VictoriaMetrics `opentelemetry/v1/metrics` with trusted `extra_label=project_id=<slug>` injected |
| OTLP logs (gRPC) | `opentelemetry.proto.collector.logs.v1.LogsService/Export` | Native OTLP/gRPC ingest (default `:4317`), forwarded to VictoriaLogs `insert/opentelemetry/v1/logs` |
| Private ingest | `POST /api/events/errors` | Error event ingestion |
| Private ingest | `POST /api/events/vitals` | Web Vitals ingestion; unknown metric names are skipped and counted (Section 5), response includes `rejected`; supports optional low-cardinality device and geography fields (details below) |
| Private query | `GET /api/v1/performance/endpoints` | Project-isolated backend HTTP endpoint latency, throughput, and error-rate aggregation from `http.server.request.duration`; each row returns `route` (`string \| null`) and `route_unmatched` (`boolean`) |
| Private query | `GET /api/v1/performance/vitals` | Project-isolated Web Vitals aggregation and breakdowns (`by_page`, `by_device`, `by_browser`, `by_os`, `by_country`), with filtering by `page`, `device_type`, `browser_family`, `os_family`, and `country` |
| Private ingest | `POST /api/events/diagnostics` | SDK diagnostics ingestion; unknown `signal` or `reason` values are skipped and counted (Section 5), response includes `rejected` |
| Private ingest | `POST /api/replay/segments` | Session replay segment ingestion on a fixed path. Clients pass metadata via `X-LO-Replay-Session` and `X-LO-Replay-Seq` headers (allowed in CORS), with `session_id` and `seq` query fallback for compatibility; conflicting header and query values return `400`. For single-layer single-member `Content-Encoding: gzip` (`x-gzip`) payloads up to the 5 MiB decoded limit, the server stores the original raw gzip bytes without re-compression when `len(rawGzip) < len(decoded)` and `<= 5 MiB`, while keeping `sha256(decoded)` deduplication and decoded-byte `ingest_rate_limit` accounting |
| Private ingest | `POST /api/profiles` | Continuous profiling (pprof) ingestion |
| Private upload | `POST /api/releases/:release/sourcemaps` | Source Map artifact upload; accepts only Source Map upload tokens (`los_...`, Section 2.2); project API tokens and user API tokens return `403` `source_map_upload_token_required`. Returns `503 Service Unavailable` when source map storage is not configured, and retryable `503 Service Unavailable` when an upload pin expires before commit or when a target digest is fenced by an active orphan sweep claim (for at most the 5-minute sweep claim TTL after a failed delete or a crashed sweeper). A failed blob write returns `500 Internal Server Error` |
| Self-monitoring metrics | `GET /metrics` | Prometheus text format 0.0.4 (`text/plain; version=0.0.4; charset=utf-8`); enabled explicitly via `metrics_endpoint.enabled` (off by default); requires admin auth by default, or an optional static scrape bearer token, or explicit `allow_unauthenticated`; when the embedded Web UI is enabled, browser document navigations (`text/html`) to `/metrics` receive the console SPA shell while all other clients follow the metrics endpoint contract (Section 2.2) |
| Self-monitoring browser config | `GET /api/system/self-monitoring` | Session-authenticated read-only endpoint (`authSessionOnly`, `Cache-Control: no-store`; rejects unauthenticated requests and `lou_...` user API tokens with `401`, and `must_change_password` sessions with `403 password_change_required`). Controlled by `self_monitoring.enabled`, `self_monitoring.web`, and `self_monitoring.web_replay`; returns `{ enabled: false }` when disabled, or `{ enabled: true, project_slug, token, service_name, release, replay_enabled? }` carrying the derived `self-monitoring-web` project ingest token (`lo_...`) when active (backward-compatible addition; protocol remains **v0**) |
| Console management | `GET`/`POST /api/alert-rules`, `PATCH`/`PUT`/`DELETE /api/alert-rules/:id` | Project-scoped native alert rule CRUD (session cookie or user API token; project API tokens are rejected). Rules carry an optional per-rule `evaluation_interval` and `repeat_interval` (details below) |
| Console query | `GET /api/alerts`, `GET /api/v1/alerts` | Project-scoped alert event list supporting optional exact filters `status` (`firing` or `resolved`), `inhibited` (`true` or `false`), `fingerprint` (max 128 Unicode characters, no whitespace or Unicode control characters), and `rule` (rule name, max 256 Unicode characters, no Unicode control characters — same validator as rule create/update), ordered by `starts_at DESC, id DESC` and returned as a JSON array. Bounded by `limit` (default `100`, maximum `500`) with keyset pagination via `before_starts_at` (non-zero RFC3339/RFC3339Nano; URL-encode `+` as `%2B` in timezone offsets) and `before_id` (positive 32-bit integer), which must be provided together; empty `status` or `inhibited` is treated as omitted, while present-but-empty `fingerprint`, `rule`, `limit`, or cursor parameters and any invalid, malformed, or out-of-range parameter values return `400` (backward-compatible addition under protocol **v0**) |
| Console management | `GET`/`PUT /api/projects/:id/alert-config` | Project-scoped platform alert configuration (`new_issue`, `regression`, `error_rate_threshold_per_min`, default `channel_ids`). Requires per-project `member` or global `admin` role (project `viewer` returns `403`; unassigned user returns `403 project_forbidden`; accepts session cookie or user API token, rejects project API tokens) |
| Console management | `GET /api/system/info` | Instance read-only metadata (`authUser`); readable by any signed-in `admin` or `user` even with zero accessible projects (rejects project API tokens with `403 ingest_only_token`) |
| Console management | `GET /api/projects`, `GET /api/projects/:id` | Lists or reads accessible projects for the current credential (`session` or `lou_` token intersected with `project_ids` when `project_scope=selected_projects`); includes effective per-project `role` (`admin`, `member`, or `viewer`). Missing `:id` returns `404 project_not_found`; inaccessible `:id` returns `403 project_forbidden` |
| Console management | `GET /api/projects/:id/members`, `PUT`/`DELETE /api/projects/:id/members/:userID` | Global `admin` only (`csrf` required on `PUT`/`DELETE`). Manages explicit `member`/`viewer` grants per project, including collaborative access on `lazy-observe` (global `admin` users cannot be added to `project_members`); returns `{"members":[...]}` on `GET`, member object on `PUT`, `204` on `DELETE`, and records `project_member.upsert` / `project_member.delete` audit events |
| Console management | `GET`/`POST /api/auth/tokens`, `DELETE /api/auth/tokens/:tokenID` | Session-cookie only (`POST` and `DELETE` require `X-CSRF-Token`). `POST` accepts optional `project_scope` (`all_accessible` default, or `selected_projects`) and `project_ids` (`[]int` / string IDs); `selected_projects` requires at least one accessible project, cannot be widened later, and fails closed to zero projects if all bound projects are deleted. `GET` returns `project_scope` and `project_ids` per token |
| Console management | `GET`/`POST /api/channels`, `PATCH`/`PUT`/`DELETE /api/channels/:id`, `POST /api/channels/:id/test` | Project-scoped notification channels: requires `X-LO-Project` and effective `member` or global `admin` role (`viewer` returns `403`, unassigned returns `403 project_forbidden`, unknown project returns `404 project_not_found`; accepts session cookie or user API token, rejects project API tokens). Secret fields in `config` remain redacted (`[REDACTED]`), channel names are unique per project, cross-project channel IDs return `404`, and `alert-rules` / `alert-config` reject bindings to channels outside the project (`400`) |
| Console management | `GET`/`POST /api/scrape-targets`, `GET /api/scrape-targets/health`, `GET`/`PATCH`/`PUT`/`DELETE /api/scrape-targets/:id`, `GET /api/scrape-targets/:id/health` | Project-scoped managed `vmagent` scrape targets: requires `X-LO-Project` and a session cookie or user API token (`lou_...`; project API tokens return `403 ingest_only_token`). Reads accept project `viewer`, `member`, or global `admin`; writes require `member` or global `admin` (`viewer` returns `403`, unassigned returns `403 project_forbidden`, unknown project returns `404 project_not_found`, session writes require `X-CSRF-Token`). Returns `503` when scraping is disabled or `storage.metrics.ingest_url` is unset. `GET /api/scrape-targets/:id/health` returns `{ status, last_scrape_at, scrape_job, last_error? }`, where optional `last_error` (omitted when `status` is `"up"` or no egress error is recorded) surfaces a sanitized reason when the scrape egress proxy refused the target (by policy or concurrency cap) or is not serving. `GET /api/scrape-targets/health` returns `{ items: [{ target_id, status, last_scrape_at, scrape_job, last_error? }] }` sorted ascending by `target_id`; disabled targets return `status: "unknown"`, `last_scrape_at: null`, and omit `last_error` without querying metrics storage, while enabled targets share the same series reduction and optional `last_error` semantics as `GET /api/scrape-targets/:id/health` (backward-compatible addition; protocol remains **v0**) |

Current enum values for `POST /api/events/diagnostics`:

- `signal`: `error`, `trace`, `vitals`, `replay`, `diagnostic`
- `reason`: `queue_full`, `retry_exhausted`, `shutdown_budget`, `server_rejected`

Each item in `POST /api/events/vitals` may include these optional low-cardinality dimension fields (omitting them stays fully backward-compatible, and the protocol version remains **v0**):

- `device_type` accepts `desktop`, `mobile`, `tablet`, or `unknown`. When the client omits it, the server falls back to low-cardinality `User-Agent` normalization. Non-allowlisted values normalize to `unknown`.
- `browser_family` accepts `chrome`, `edge`, `safari`, `firefox`, `opera`, or `other`. When the client omits it, the server falls back to `User-Agent` normalization. Non-allowlisted values normalize to `other`.
- `os_family` accepts `windows`, `macos`, `ios`, `android`, `linux`, `chromeos`, or `other`. When the client omits it, the server falls back to `User-Agent` normalization. Non-allowlisted values normalize to `other`.
- `country` accepts a two-character uppercase ASCII ISO 3166-1 alpha-2 country code (such as `US` or `CN`), excluding unknown placeholders (`XX`, `T1`, `ZZ`, `A1`, `A2`, `O1`). Invalid values normalize to `unknown`. Only when a request arrives from a proxy listed in `security.trusted_proxies` does the server extract standard edge headers first (`CF-IPCountry`, `CloudFront-Viewer-Country`, `X-Vercel-IP-Country`, `X-Country-Code`). When no trusted edge header is present, the server accepts a valid two-letter country code passed explicitly by the SDK; otherwise it records `unknown`. The server never writes real client IP addresses, raw `User-Agent` strings, or free text into metric labels.

`GET /api/v1/performance/vitals` requires a session cookie or a user API token, rejects project API tokens, and enforces project isolation. It returns `{ start, end, step_seconds, filters, summary, total_samples, by_page, by_device, by_browser, by_os, by_country, truncated }`. Historical series without dimension labels group under `unknown` or `other` during aggregation and filtering.

Alert rule `evaluation_interval` (optional; omitting it stays backward-compatible and the protocol version remains **v0**):

- Request: a Prometheus duration such as `30s` or `1m30s`. On `PATCH`/`PUT`, omitting the key keeps the stored value; `""` or `null` resets the rule to its signal default. The server stores the canonical form (`60s` becomes `1m`).
- Bounds: a multiple of `5s` (the evaluator tick), `5s` to `1h` for `metrics` rules and `30s` to `1h` for `logs` rules. Values outside the bounds, and signal changes that would leave a stored override outside the new signal's bounds, return `400`.
- Response: `evaluation_interval` is the stored override (`""` means the signal default) and the read-only `effective_evaluation_interval` is the interval the evaluator uses (`5s` for `metrics`, `1m` for `logs` unless overridden).

Alert rule `repeat_interval` (optional; omitting it stays backward-compatible and the protocol version remains **v0**):

- Request: a whole-second Prometheus duration such as `30m`, `1h`, or `1d`. On `PATCH`/`PUT`, omitting the key keeps the stored value; `""` or `null` resets the rule to the global `alert.repeat_interval` (default `1h`). The server stores the canonical form using `d`/`h`/`m`/`s` units (`60m` becomes `1h`, `168h` becomes `7d`).
- Bounds: `1m` to `7d`. Unparsable values and values outside the bounds return `400`. There is no "never repeat" value and no maximum send count.
- Effect: changing it does not reset firing state or alert events; a rule that is already firing applies the new interval on its next evaluation. Repeats are checked on each evaluation, so the effective cadence is never shorter than the rule's `evaluation_interval`. Only native rules carry the field; platform alerts (`new_issue`, `regression`, `error_rate_spike`) are unaffected.
- Response: `repeat_interval` is the stored override (`""` means the global default) and the read-only `effective_repeat_interval` is the interval the evaluator uses.

Alert rule `name`, `severity`, and `annotations` (tightened validation; the protocol version remains **v0**):

- `name` is trimmed and must be non-empty valid UTF-8 of at most 256 Unicode characters with no Unicode control characters (including tabs, line breaks, and C1 controls such as `U+0085`). `POST`/`PATCH`/`PUT /api/alert-rules` and `GET /api/alerts?rule=` enforce the same validator and return `400` on invalid values.
- `severity` accepts only `critical`, `warning`, or `info`. On `POST` an empty value defaults to `warning`; on `PATCH`/`PUT` an empty value keeps the stored severity. Any other value returns `400`. Rules stored before this check keep their severity until it is next changed.
- Every `annotations` value is a Go `text/template` with `$labels` (the alert's label map, for example `{{$labels.instance}}`) and `$value` (the sample value as a float, for example `{{printf "%.0f" $value}}`) predeclared; missing labels render as empty strings. `POST`/`PATCH`/`PUT` return `400` on template syntax errors. Values without `{{` are stored and shown verbatim. `annotations.summary` is the alert title template; `name` stays the stable rule identifier for `alertname` matching and `/alerts?rule=<name>`.

Enum values unknown to the server do not reject the entire batch (Sections 2.3 and 5).

Backend SDKs (Go, Node, and Python) default OTLP/HTTP payload compression to `"none"` and support opt-in `"gzip"` via explicit SDK `Compression` / `compression` configuration or standard `OTEL_EXPORTER_OTLP_COMPRESSION` and per-signal `OTEL_EXPORTER_OTLP_<SIGNAL>_COMPRESSION` environment variables (precedence: explicit SDK setting > signal-specific env var > shared env var > `"none"`). The gateway enforces the 52 MiB decoded body limit and meters `ingest_rate_limit` on decoded byte size uniformly across uncompressed, decoded, and gzip-passthrough requests.

**Backend SDK HTTP server telemetry contract.** All three backend SDKs (Go Fiber, Node Express, and Python Django WSGI/ASGI and DRF) emit the same HTTP server metrics—`http.server.request.duration` (histogram in seconds) and `http.server.active_requests` (up-down counter). The former Express-only request-count counter has been removed; derive request counts from `http.server.request.duration_count`. Following OpenTelemetry HTTP semantic conventions:

- **Scheme and errors.** Both HTTP metrics use the server span’s `url.scheme` (`http` or `https`). The active counter uses the same method and scheme at request start and finish. For 5xx responses, the duration histogram and span set `error.type` to the status code string (for example, `"503"`). They omit it for 2xx, 3xx and 4xx responses. Exceptions and panics mapped to HTTP 500 use `"500"`. Express reads `req.protocol` according to the app’s `trust proxy` setting. If the connection closes before headers are sent, the SDK records `error.type="connection_closed"` and omits `http.response.status_code`. The Performance API aggregates across both labels by service, method and route.
- **Route templates.** Matched string-template routes (including Go Fiber groups, Express fixed-segment static/parameterized/nested string mounts registered after `init()` / `lo.express()`, and Django `include` mounts) set `http.route` to the low-cardinality route template and name the server span `<METHOD> <route>` without leaking concrete request paths, `req.baseUrl`, or request casing. Requests that match no route, or match a route/mount without a statically fixed string template (such as Express `RegExp`, array, or variable-segment routes/mounts, mounts registered before `init()` / `lo.express()`, or `lo.express()` installed only inside an already-mounted router), omit `http.route` from spans, metrics, and error-event tags and use only the method prefix as the span name (replacing the previous per-SDK placeholders `"_unmatched"`, `"/*"`, and `"unmatched"`, with no legacy compatibility mapping; update PromQL queries and alert rules to filter unmatched series with `http.route=""`).
- **Method normalization.** Standard HTTP methods (`CONNECT`, `DELETE`, `GET`, `HEAD`, `OPTIONS`, `PATCH`, `POST`, `PUT`, `TRACE`) are recorded verbatim. Any other method that reaches middleware is normalized to `http.request.method="_OTHER"` on spans, metrics, and error-event tags, with `http.request.method_original` recorded on spans only and `"HTTP"` used as the span name's method prefix (`HTTP` or `HTTP <route>`). (Default Fiber rejects non-standard methods with `501` before middleware runs unless enabled via `RequestMethods`; Node's HTTP parser rejects unrecognized tokens such as `FOO123` with `400` before Express runs while passing extended methods such as `PROPFIND` to middleware.)
- **Performance API and rolling upgrades.** `GET /api/v1/performance/endpoints` represents series without `http.route` explicitly as `{ route: null, route_unmatched: true }` rather than dropping them or using sentinel strings, and matched routes as `{ route: "<template>", route_unmatched: false }`. Because the web console strictly validates this response shape, during a multi-replica rolling upgrade where new web assets reach an older gateway (or an open browser tab from an older build receives `route: null`), the Performance Endpoints query temporarily enters an error state until the rollout completes and open tabs refresh.

#### Issue AI settings and connectivity

Authenticated users can read `enabled`, `provider` and `model` with `GET /api/ai/status`. Settings responses indicate key presence with `has_api_key`. Administrators can supply `api_key` or send `clear_api_key: true` to remove the key. Send the last read `revision` as `expected_revision` to reject conflicting updates with `409`.

Administrators use `GET /api/ai/settings` and `PUT /api/ai/settings`. PUT preserves omitted fields. Send `null` to clear either nullable limit. The shared `max_tokens` setting remains separate from the Issue AI output limit.

| Field | Default | Accepted values |
| --- | --- | --- |
| `issue_analysis_retry_count` | 1 | 0–5 retries |
| `issue_analysis_context_budget_bytes` | 24576 | 4096–1048576 bytes |
| `issue_analysis_history_retention_days` | `null` | 1–365 days or `null` to inherit `retention.logs` |
| `issue_analysis_inherited_history_retention_seconds` | `1209600` | Read-only on GET and PUT. Global log retention in seconds |
| `issue_analysis_max_output_tokens` | `null` | 1024–1000000 tokens or `null` |
| `issue_analysis_connect_timeout_seconds` | 3 | 1–60 seconds for DNS, TCP and TLS |
| `issue_analysis_total_timeout_seconds` | 300 | 30–3600 seconds through the end of the HTTP response body |

`provider_settings` is an object. Omitting it preserves settings for the same provider and selects defaults when switching providers. Supplying an object replaces the settings and fills missing keys with defaults. DeepSeek accepts two independent string keys, `thinking.type` (`enabled` by default or `disabled`) and `reasoning_effort` (`low`, `high` by default, or `max`). Disabling thinking preserves the configured effort. OpenAI, Anthropic and Ollama accept only `{}`. Unknown keys, invalid values and a `null` object return HTTP 400 even when AI is disabled. Responses include `provider_field_specs`, which lists each provider’s keys, types, options, defaults and descriptions.

`POST /api/ai/test` makes one synchronous, non-streaming request from the gateway using the saved, enabled Issue AI thinking, output and timeout settings. With a null output limit, Anthropic receives `max_tokens: 16384`. OpenAI, DeepSeek and Ollama omit the output limit. A successful response includes `executed_from: "gateway"`, `latency_ms`, `model`, `echo`, `finish_reason` and, when available, `provider_request_id`. Disabled AI returns HTTP 409. A failed provider call returns HTTP 502 with a diagnostic `kind` and `executed_from`. It leaves settings and the enabled state unchanged and omits provider error text and credentials.

#### Issue AI analysis and job status

Members and administrators generate or refresh an analysis with `POST /api/issues/:id/ai-analysis`. Supply a new `Idempotency-Key` for each action and reuse it when retrying that action. Missing, blank or invalid keys return `400`. Keys are limited to 255 UTF-8 bytes after trimming and must contain no control characters.

- `202 Accepted` returns `{job_id, status, coalesced}` and `Location: /api/issue-ai/jobs/:job_id`. Requests for an issue with an active job join that job. Replaying the key for the same actor, project and issue returns the same job ID, even after AI is disabled.
- A new request while AI is disabled returns `409 ai_disabled`. Reusing a key for a different issue within the same actor and project returns `409 idempotency_key_conflict`.
- Each gateway process allows 6 requests per minute per actor across projects and 10 per minute per project across actors. A `429 rate_limited` response includes `Retry-After` in seconds.

Project readers, including viewers, can use these endpoints.

- `GET /api/issues/:id/ai-analysis` returns `200 OK` with `{analysis, active_job}`. Either value can be `null`. The latest successful analysis includes `summary`, `probable_causes`, `suggested_actions`, `ai_analysis_at`, optional `job_id` and `stale` (newer events exist). It stays available during a refresh and after failure or cancellation.
- `GET /api/issue-ai/jobs/:job_id` returns `404` for missing jobs and jobs in other projects. Poll while `status` is `pending` or `running`. Stop at `succeeded`, `failed` or `cancelled`. Reader-visible fields include job, project and issue IDs, trigger, requester, status, terminal reason, timestamps, attempt counts and limits, preparation failures and context budget. Owner, epoch, lease and credentials are excluded.
- `GET /api/issues/:id` and `GET /api/v1/issues/:id` may include the same job object as `active_ai_job` while a run is active.
- `GET /api/issue-ai/jobs/:job_id/attempts` returns `{job_id, attempts}` in sequence order, with an empty array before the first attempt. Each record includes the model configuration, response content, non-streaming `response_reasoning` when supplied, timing and diagnostics. `raw_usage` preserves the provider's JSON as a string. Unknown token counts are `null`.
- `GET /api/issue-ai/jobs/:job_id/attempts/:seq/invocation` returns the system prompt, messages, public model settings, endpoint and request limits for one attempt. A missing sequence returns `404`.
- `GET /api/issue-ai/jobs/:job_id/context` returns the immutable `context_text`, `context_bytes`, SHA-256 `digest`, creation time and versioned `omission_manifest` with counts, bytes and reasons by evidence category. It returns `404` until the snapshot is saved.

These reads use non-streaming REST responses and consume no AI capacity. Issue AI has no SSE endpoints. Every job subresource returns `404` for missing jobs and jobs in other projects.

The job field `waiting_for_agent` is true only when the job is `pending`, `eligible_at` has arrived and no agent has sent a heartbeat in the last 90 seconds by the database clock. A heartbeat exactly 90 seconds old still counts as live.

If the gateway cannot create a job, read its data or validate a stored manifest, the corresponding endpoint returns `503 service_unavailable`. Issue detail remains available without `active_ai_job` if the active job lookup fails. If only the agent check fails, issue detail keeps the job with `waiting_for_agent: false`.

#### Automatic Issue AI analysis by project

Viewers, members and administrators with project access can read `GET /api/projects/:id/ai-config`. It returns `project_id`, `automatic_issue_analysis_enabled` (default `false`), `automatic_daily_limit` (integer 1–10000, default `20`), `notify_on_automatic_analysis` (boolean, default `false`) and, when available, `updated_at` and `updated_by`.

Only administrators can use `PUT /api/projects/:id/ai-config`. Send any combination of `automatic_issue_analysis_enabled`, `automatic_daily_limit` and `notify_on_automatic_analysis` in a JSON object. Omitted fields keep their values. Unknown fields, nulls, incorrect types and out-of-range limits return HTTP 400. The response shows the saved configuration. The metadata database stores the settings across restarts and enforces the limit over a rolling 24 hours. New issues trigger automatic analysis only when both global AI and `automatic_issue_analysis_enabled` are enabled.

Automatic jobs set `eligible_at` and `context_cutoff_at` to 10 seconds after `created_at`. Manual jobs set both to `created_at`. Before the first call the platform waits up to five seconds for index visibility. Retries reuse the same context. Disabling project automation only stops future automatic jobs. Enabling it does not backfill issues. Disabling global AI cancels pending and running jobs. Re-enabling it does not revive them.

#### Issue AI agent credentials and registry

These endpoints require an instance administrator. Session requests that create or revoke tokens also require CSRF protection when enabled.

| Endpoint | Result |
| --- | --- |
| `POST /api/ai/agent-tokens` | Send `{"name":"runner"}` with a nonempty name of up to 128 characters. The `201` response includes metadata and the secret in `value` once. |
| `GET /api/ai/agent-tokens` | Lists metadata including the prefix, creator, last use and revocation time. |
| `DELETE /api/ai/agent-tokens/:tokenID` | Revokes the numeric ID and returns `204`. Repeating the request preserves the original revocation time. |
| `GET /api/ai/agents` | Lists registered agents, newest heartbeat first. `alive` includes heartbeats exactly 90 seconds old by the database clock. |

`loa_` bearer tokens are reserved for the six endpoints below. Other protected HTTP routes return `403 agent_only_token` and OTLP/gRPC returns `Unauthenticated`. The agent port rejects `lo_`, `los_` and `lou_` with `403 agent_token_required`. Missing, invalid or revoked credentials and sessions alone receive `401`. Every authentication checks the database, so revocation takes effect on the next request across replicas.

#### Issue AI agent HTTP port

Send `Authorization: Bearer loa_…` and the JSON field `protocol_version: "issue-ai-agent/v1"` on every request. The body limit is 20 MiB. Unknown fields are rejected. All responses carry `Cache-Control: no-store`. The last four operations require `job_id`, `owner` and `claim_epoch`.

| Endpoint | Behavior |
| --- | --- |
| `POST /api/ai/agent-port/register` | Register or send a heartbeat. The platform sets the token ID from authentication and forces mode `external`. |
| `POST /api/ai/agent-port/claim` | Supply `owner` and `limit` to receive claims, epochs and `lease_duration_ms`. |
| `POST /api/ai/agent-port/start-attempt` | Obtain the fixed invocation, credentials and `attempt_id`. Replaying within an epoch reuses that attempt. |
| `POST /api/ai/agent-port/renew-lease` | Extend a lease and return remaining time, cancellation or a stale epoch. |
| `POST /api/ai/agent-port/complete-attempt` | Submit one provider result or error. Replaying returns the original settlement. |
| `POST /api/ai/agent-port/release` | Return an unstarted job at shutdown. |

Check the operation outcome even on HTTP 200. A version mismatch returns `409 protocol_mismatch` with `retryable: true` and `expected_protocol_version`. On a mismatch, network failure, response body read failure, HTTP 408, 429 or 5xx (including `503 transient`), the agent retains the same provider response and pauses claims while retrying settlement within its lease. A `400 invalid_request`, `422 rejected`, 401, 403 or stale epoch ends that submission.

`ai.agent.mode` defaults to `auto`, resolving to `external` in HA and `embedded` elsewhere. `ai.agent.concurrency` defaults to 1 (1–64, at most 8 held per instance on SQLite), `ai.agent.lease_duration` to 30s and `ai.agent.lease_renew_interval` to 10s. Run `lazy-observe agent --platform-url https://observe.example.com --token-file /run/secrets/agent`. Tokens come only from files. Non-loopback URLs require HTTPS by default. Connectivity tests originate at the gateway. See the [deployment guide](deployment.md).

#### Alert notification payloads

When the server configures `external_url` (`LO_EXTERNAL_URL`), outbound alert notifications derive absolute console URLs at send time (leaving `external_url` empty omits all link fields and produces byte-identical payloads to prior **v0** releases; adding these optional fields is backward-compatible and keeps the protocol at **v0**):

- **Webhook JSON.** Top-level `url` (optional string, omitted when `external_url` is unset) and per-alert `alerts[].url` (optional string, omitted when `external_url` is unset or for storm/test deliveries). Existing relative `annotations.link` and `annotations.issue` fields emitted for Issue alerts remain unchanged.
- **Email (`smtp`).** For `issue_ai_analysis`, the message body contains a single `AI analysis: <ai_summary>` line with an optional console link above it. Other notifications use the indented JSON payload, encoded without HTML escaping (`&`, `<`, and `>` stay literal). When `url` is derived, the body starts with `View in lazy-observe: <url>` followed by `\r\n\r\n` before the JSON.
- **Rendered annotations.** Native rule alerts carry annotations rendered at evaluation time (the raw template text when rendering fails), identical across Webhook `alerts[].annotations`, the SMTP JSON body, IM channels, and the console alert events. A `resolved` alert reuses the annotations rendered during its last firing evaluation.
- **Issue AI analysis.** When `notify_on_automatic_analysis` is true at publication, a successful automatic job triggers an `issue_ai_analysis` notification with that job’s `annotations.ai_summary` and a console link when configured. Manual jobs never trigger this notification. `new_issue` alerts may carry `annotations.ai_summary` (one line, at most 500 characters) when automatic Issue AI analysis already finished. `ai_probable_causes` and `ai_suggested_actions` are no longer emitted, and `regression` alerts carry no AI annotation. The full analysis stays on the Issue in the console.
- **Email subject.** The `Subject` header uses the same title as IM channels (for example `[FIRING][CRITICAL] <project> / <summary> (+2 more)`), RFC 2047 encoded when it contains non-ASCII text.
- **Console deep-link query parameters.** Console links target `<external_url>` with `project=<slug>` supported on any console route, plus `fingerprint`, `rule`, and `status` query parameters on `/alerts` (for example `/alerts?fingerprint=<fp>&project=<slug>`, `/alerts?project=<slug>&rule=<rule>`, `/alerts?project=<slug>&status=firing`, `/issues/<id>?project=<slug>`, `/issues?project=<slug>`, and `/alerts/channels?project=<slug>`). A `project` the signed-in user cannot open (deleted, renamed, or no access) shows an error page instead of falling back to another project.

### 2.2 DSN format and credential contracts

User DSN format:

```
http(s)://<host>/p/<project-slug>@<token>[/]
```

All SDKs, `@lazy-observe/bundler-plugin`, and `lazy-observe mcp` accept at most one optional trailing `/` (normalized to the same endpoint, project slug, and token) and reject multiple trailing slashes, extra path segments, userinfo, query strings, and fragments.

`<token>` is a project API token with the `lo_...` prefix. The SDK parses the project slug and token, sends the credential only in the `Authorization: Bearer <token>` header, and never transmits the full DSN in plaintext. Over native OTLP/gRPC (default `:4317`), clients pass the project API token in incoming gRPC metadata as `authorization: Bearer <token>` (case-insensitive scheme). Missing, malformed, invalid, or revoked tokens return `Unauthenticated`. User API tokens (`lou_...`) and Source Map upload tokens (`los_...`) return `PermissionDenied`. Auth store or upstream storage failures return `Unavailable` with a sanitized error message.

Project API tokens are ingest-only. A token embedded in an SDK DSN works only on the ingest endpoints in Section 2.1. Every read route, including `/mcp` and `/api/system/info`, returns `403` with `code: ingest_only_token` when given a project API token. Read operations accept a session cookie (newly issued session tokens use the `lss_...` prefix to stay distinct from `los_...` upload tokens, while existing sessions remain compatible by digest) or a user API token (`lou_...`) paired with `X-LO-Project` (or `:id` on `/api/projects/:id*`).

Global user roles are `admin` and `user`. A `user` account can access a project (including `default` and the protected self-monitoring project `lazy-observe`) only when explicitly granted `member` or `viewer` membership via `/api/projects/:id/members/:userID`. Nonexistent projects return `404` with `code: project_not_found`, and unauthorized projects return `403` with `code: project_forbidden`, never `401`. `GET /api/system/info` stays readable for any signed-in user regardless of project membership. User API tokens (`lou_...`) default to `project_scope: "all_accessible"`. At creation (`POST /api/auth/tokens`), a token may be restricted to `project_scope: "selected_projects"` with `project_ids`. Effective authorization is always the intersection of the user's current project permissions and `project_ids`, including for global `admin` tokens. If every bound project is deleted, the token fails closed with zero accessible projects. `selected_projects` `lou_` tokens also receive `403` with `code: project_forbidden` on instance-wide admin endpoints (`/api/users*`, `/api/audit`, `/api/ai/settings`, `/api/ai/agent-tokens*`, `/api/ai/agents`, `POST /api/ai/test`, `POST /api/projects`, `/api/system/error-inbox`, and `/metrics`), even when owned by a global `admin`.

Source Map uploads use a dedicated project-level secret called the Source Map upload token (`los_...`). The DSN shape stays unchanged (`http(s)://<host>/p/<project-slug>@<los_...>[/]`), so `@lazy-observe/bundler-plugin` and the `lazy-observe-sourcemaps` CLI parse it as usual. Keep this upload token in CI secrets and never ship it to browsers. Global `admin` users create and revoke upload tokens in the web UI under System, Projects, Manage tokens, matching project API token privileges. They can also manage them via `GET|POST /api/projects/:id/source-map-upload-tokens` and `DELETE /api/projects/:id/source-map-upload-tokens/:tokenID`, both requiring `admin`. The plaintext token returns once on creation, and create and revoke actions write `source_map_upload_token.create` and `source_map_upload_token.revoke` audit records. Authorization rules:

- `POST /api/releases/:release/sourcemaps` accepts only `los_` tokens and writes only to the project that owns the token. Project API tokens (`lo_`) and user API tokens (`lou_`) return `403` with `code: source_map_upload_token_required`. Missing, unknown, or revoked tokens return `401`.
- Any `los_` token sent to any other route (ingest, query, `/mcp`, or admin API) returns `403` with `code: upload_only_token`.
- Revocation takes effect immediately on the local replica. In HA deployments with Redis or Valkey enabled, the gateway publishes an immediate cross-replica auth cache invalidation message; otherwise, or if publishing fails, other replicas pick up the revocation within 30 seconds when their auth cache TTL expires, matching project API tokens.

MCP (`lazy-observe mcp`) uses the same DSN shape, supplied via `LO_MCP_DSN` or `--dsn-file` (preferred; passing `--dsn` warns on stderr because it exposes the `lou_` token in process listings). Here `<token>` must be a `lou_...` user API token created in the web UI under Account settings (`/account`, via the top-right user menu), Personal API tokens, and `<project-slug>` travels in the `X-LO-Project` header. `lazy-observe mcp` rejects non-`lou_` tokens at startup instead of waiting for the first tool call to fail with `403`.

#### Unified ingest rate limiting and backpressure contract

The gateway can enforce per-project (`project.ID`) token-bucket rate limiting through `ingest_rate_limit` across all HTTP ingest endpoints and the native OTLP/gRPC service. It is disabled by default. When enabled, it limits traffic by `requests_per_second`, `burst`, and optional `bytes_per_second`, with bounded eviction controlled by `max_tracked_projects`:

- **HTTP ingest routes.** Requests over the limit fail before reaching upstream storage with `429 Too Many Requests`, a `Retry-After: <positive integer seconds>` header (minimum `1` second, maximum `300` seconds), and the sanitized JSON body `{"code":"ingest_rate_limited","error":"project ingest rate limit exceeded"}`.
- **OTLP/gRPC ingest service.** Shares the same rate limiter instance and returns gRPC `codes.ResourceExhausted` with `google.rpc.RetryInfo` (`retry_delay` set to a positive integer number of seconds).
- **Project isolation.** Each project has an isolated token bucket, so rate limiting one project does not affect any other project.
- **Per-replica scope.** Thresholds apply to each application replica independently and never use Redis. In multi-replica HA, a project's effective ceiling is roughly `per-replica threshold × application replica count`. For a strict global quota across replicas, enforce it at the reverse proxy, Ingress, or load balancer in front of the gateway.

#### Endpoint anti-abuse quotas

Independently of `ingest_rate_limit`, the gateway always enforces built-in anti-abuse quotas on public or large-payload ingest endpoints. Each quota is a process-local fixed one-minute window per application replica, with a bounded key set. These quotas never call Redis, so a Redis outage never turns ingest into `503`:

| Endpoint | Body limit | Per-replica quotas |
|---|---|---|
| `POST /api/replay/segments` | 5 MiB per segment | 600/min per project, 300/min per client IP, 120/min per session |
| `POST /api/profiles` | 10 MiB profile plus 1 MiB multipart overhead | 120/min per project, 240/min per client IP |
| `POST /api/v1/write` (Prometheus Remote Write) | 8 MiB decoded | 16 concurrent requests, 600/min per project |

Rejected requests return `429 Too Many Requests` with `Retry-After: <positive integer seconds>` (the time until the window resets, at least `1` second; `1` for the Remote Write concurrency limit) and a JSON body `{"error":"<reason>"}`. Client IPs follow `security.trusted_proxies`.

Replay and Profile check quotas from the narrowest key to the broadest after the body limit: per client IP, then per session (Replay only, after validating `session_id` and `seq` metadata), then per project. A request rejected by a narrower quota, or with invalid Replay metadata, does not count against the shared per-project quota, so one flooding client IP or session cannot exhaust it for the rest of the project.

#### Self-monitoring `/metrics` authentication and low-cardinality contract

`GET /metrics` is gated by `metrics_endpoint.enabled` (default `false`) and shares the exact path `/metrics` with the web console Metrics page via conservative content negotiation when the embedded Web UI is enabled (`serve_web_ui: true`):

- **Browser document navigation (`serve_web_ui: true`).** `GET` or `HEAD` on the exact path `/metrics` receives the public web console SPA shell (`index.html`, `200`, `Vary: Accept, Sec-Fetch-Dest, Sec-Fetch-Mode`), regardless of whether `metrics_endpoint.enabled` is `true` or `false`, when all of the following hold: (1) `Sec-Fetch-Dest` and `Sec-Fetch-Mode`, if present, are `document` and `navigate` respectively (matched case-insensitively); (2) `Accept` explicitly lists `text/html` (case-insensitively); and (3) content negotiation between the server's two offers—`text/plain; version=0.0.4; charset=utf-8` first, then `text/html; charset=utf-8`—selects `text/html; charset=utf-8` with a non-zero quality weight. Each offer takes the weight (`q`, default `1`) of its most specific matching range (`type/subtype` with more matching media-type parameters outranks bare `type/subtype`, which outranks `type/*`, which outranks `*/*`; at equal specificity, `q=0` rejects the offer and otherwise the highest weight applies). Ranges whose media-type parameters before `q` do not match the offer (case-insensitively, for example `text/html;level=1`, `text/html;charset=iso-8859-1`, or `text/plain;version=1.0.0`) are ignored for that offer, while `text/*` and `*/*` match both offers and therefore count towards `text/plain; version=0.0.4; charset=utf-8` as well. The higher non-zero weight wins; on equal non-zero weights, the offer matched earlier in client preference order (`q` weight, then specificity, then header order) wins, with any remaining tie going to the server's first offer (`text/plain; version=0.0.4; charset=utf-8`). For example, `text/html, text/plain`, Java's legacy `text/html, image/gif, image/jpeg, *; q=.2, */*; q=.2`, and `text/plain;version=1.0.0, text/html;q=0.1` receive HTML, whereas `text/plain, text/html`, `text/html;q=0.1, */*;q=0.9`, `text/html;q=0.1, text/*;q=0.9`, `text/plain;version=1.0.0, text/html;q=0.1, */*;q=0.2`, `text/plain;version=0.0.4, text/html;q=0.9`, and `text/html;level=1, */*;q=0.1` do not. A client that does not explicitly list `text/html` never receives HTML; scrapers must not list `text/html` in `Accept`.
- **Trailing slash (`/metrics/`) and sub-paths (`/metrics/<anything>`).** Content negotiation applies only to the exact path `/metrics`. Bare `/metrics/` never serves the console SPA (even with browser `Accept` / `Sec-Fetch-*` headers) and behaves like the metrics endpoint: `404` when `metrics_endpoint.enabled` is `false` (and for `HEAD /metrics/` in all modes), or `GET` metrics exposition under the active authentication policy when `metrics_endpoint.enabled` is `true` (`401` anonymous / exposition for an authenticated admin in admin-default mode, `401` without the configured bearer token in bearer-token mode, exposition in `allow_unauthenticated` mode). Any deeper sub-path `/metrics/<anything>` always returns `404`.
- **All other clients (scrapers, API clients, `curl`, `fetch()`).** Requests with no `Accept`, `Accept: */*`, `Accept: text/*`, `text/html;q=0`, Prometheus/OpenMetrics/vmagent/Alloy scrape headers, non-document `Sec-Fetch-*` headers, or non-`GET`/`HEAD` methods (such as `POST /metrics`) never receive HTML. When `serve_web_ui` is `true`, all `GET` and `HEAD` responses on exact `/metrics` carry `Vary: Accept, Sec-Fetch-Dest, Sec-Fetch-Mode`; when `serve_web_ui` is `false`, only `200` `GET /metrics` exposition responses carry it (`401`, `403`, and `404` responses do not). When `metrics_endpoint.enabled` is `false`, they return `404` (non-browser `HEAD /metrics` and non-`GET`/`HEAD` requests such as `POST /metrics` also return `404` in both states). When `metrics_endpoint.enabled` is `true`, `GET /metrics` serves the Prometheus text exposition (`Cache-Control: no-store`) and authentication fails closed:

- **`metrics_endpoint.bearer_token` configured.** Accepts only a matching `Authorization: Bearer <token>` header using constant-time comparison. Combining it with `allow_unauthenticated: true` is forbidden. All other requests return `401`.
- **No `bearer_token` and `allow_unauthenticated: false` (default when enabled).** Requires an authenticated `admin` session or an `all_accessible` `admin` user API token (`lou_...`). Anonymous requests return `401`, project API tokens return `403` `ingest_only_token`, upload tokens return `403` `upload_only_token`, `selected_projects` `lou_` tokens (even when owned by a global `admin`) return `403` `project_forbidden`, and non-admin users return `403`.
- **No `bearer_token` and explicit `allow_unauthenticated: true`.** Allows unauthenticated scraping for internal network or Pod scraping setups.
- **Label cardinality.** Metric labels use bounded static enums only (such as `surface`, `status_class`, `protocol`, `signal`, and `outcome`). The endpoint never exposes `project_id`, `trace_id`, dynamic URLs, or credentials.

### 2.3 Protocol version change rules

- **Breaking changes** (endpoint path or semantic changes, removed or redefined request or response fields, authentication changes, or DSN format changes) bump the server protocol version (for example, from v0 to v1).
- Every protocol version bump must update this matrix (endpoint list, compatibility table, and affected SDK versions) before release.
- New endpoints and new optional response fields are backward-compatible. Document them in Section 2.1 without bumping the protocol version.
- **New request-side enum values** are backward-compatible. The server skips and counts unknown values while still writing known values in the same batch instead of rejecting the batch. Both `POST /api/events/vitals` (metric names) and `POST /api/events/diagnostics` (`signal` and `reason`) implement this and return `accepted` and `rejected` counts. Structural errors (missing fields, empty `signal` or `reason`, invalid timestamps, non-positive counts, overly long `service` values) still reject the entire batch with `422` and write nothing.

## 3. Compatibility matrix

| Server version | Go SDK | Node SDK | Browser SDK | Python SDK | Status |
| --- | --- | --- | --- | --- | --- |
| `dev` (`main` development baseline) | 0.1.0 | 0.1.0 | 0.1.0 | 0.1.0 | Verified |
| `v0.2.0` | 0.1.0 | 0.1.0 | 0.1.0 | 0.1.0 | Verified |
| `v0.1.0` | 0.1.0 | 0.1.0 | 0.1.0 | 0.1.0 | Verified |

Notes:

- `v0.1.0` is the initial preview release on protocol **v0**, paired with all four SDK packages in `sdk/{go,node,browser,python}` at version `0.1.0`. `dev` tracks the unreleased `main` branch baseline (`main.Version=dev`) on protocol **v0**.
- `Verified` means the server build, e2e suite, and each SDK's test suite passed on the same repository commit (Section 4).
- This file is authoritative and updates on every server or SDK release. Any unlisted combination, such as a newly released SDK before server re-verification, is unverified and unsupported until tested.

### Upgrading the server from `v0.1.0` to `v0.2.0`

**Use a new metadata database.** The `001_baseline.sql` files changed for both SQLite and PostgreSQL. The new server refuses to start against the old database with `metadata migration 1 checksum mismatch`. Replacing the binary in place or rolling out new replicas against the same metadata database will fail.

1. Follow the [operations guide](operations.md) to back up data, configuration and the platform key. Keep the old binary or image digest and the matching backups for rollback.
2. For All-in-One, start with an empty data directory. For HA, provision a separate empty PostgreSQL database and check the new configuration with `lazy-observe doctor --ha` first.
3. The new database does not inherit projects, tokens or alert rules. Reconfigure them and verify ingestion and queries before switching traffic.

All four SDKs still use ingest protocol **v0**. Clients calling Issue AI directly must handle asynchronous analysis. Send a new `Idempotency-Key` with each new `POST /api/issues/:id/ai-analysis` request and reuse it for retries. After `202 Accepted`, poll the job at the returned `Location`. On success, read the result from `GET /api/issues/:id/ai-analysis`.

### 3.1 SDK runtime requirements

Minimum SDK runtimes are part of the compatibility contract. Update this section in the same PR as any SDK runtime change.

| SDK | Runtime requirement | Rationale |
| --- | --- | --- |
| Go SDK (`github.com/eimsound/lazy-observe/sdk/go`) | Go `>=1.26.0` (`go` directive in `sdk/go/go.mod`) | Matches the Go module directive and OpenTelemetry Go / Fiber v3 dependencies; the repository dev and CI toolchain runs Go 1.27.5 |
| Node SDK (`@lazy-observe/node`) | Node.js `>=22.15` (`engines.node` in `package.json`) | Both OpenTelemetry JS 3.x and OTLP exporter 0.302.x specify `engines.node >=22.15.0`; the repository dev and CI toolchain runs Node 26.15.1 |
| Browser bundler plugin (`@lazy-observe/bundler-plugin`) | Node.js `>=22.15` (`engines.node` in `package.json`) | Build-time Vite plugin and `lazy-observe-sourcemaps` CLI align with the repository Node.js runtime baseline (`>=22.15`) |
| Python SDK (`lazy-observe`) | Python `>=3.9` (`requires-python` in `pyproject.toml`) | Matches the package `requires-python` declaration and OpenTelemetry Python / `httpx` dependencies (experimental continuous profiling requires Linux free-threaded CPython `>=3.15t`) |

## 4. Maintenance rules

### 4.1 Server releases

The server release workflow (`.github/workflows/release.yml`, triggered by `v*` tags) builds `sdk/go` from the same commit because the root `go.mod` contains `replace github.com/eimsound/lazy-observe/sdk/go => ./sdk/go`.

1. CI (including e2e tests) must pass on the release commit.
2. Once the release version is chosen, add a new row to the matrix with the matching SDK versions before publishing the release.

### 4.2 SDK releases

SDKs publish from this repository using prefixed tags: `sdk/go/vX.Y.Z` for Go (Go nested module convention), and `sdk-node-vX.Y.Z`, `sdk-browser-vX.Y.Z`, and `sdk-python-vX.Y.Z` for Node, Browser, and Python.

1. Server build, e2e tests, and the target SDK's tests must pass on the tagged commit in one CI run.
2. Update the target SDK column in Section 3.
3. Tag and publish the SDK.

### 4.3 Protocol changes

Any change to endpoints, fields, DSN format, or authentication must update this document (Section 2 and Section 3) before release. Bump the protocol version whenever a change breaks compatibility.

## 5. SDK degradation rules

When an SDK sends telemetry and encounters any of these server conditions:

- A private ingest endpoint returns 404 or another 4xx status (endpoint missing, removed, or authentication rejected).
- A response contains unknown fields that the SDK does not recognize.
- A request contains fields or enum values the server does not recognize and rejects.

The SDK must follow four rules:

1. **Silent degradation.** Drop the failed payload. For retryable signals such as replay segments or profile chunks, the SDK may buffer and retry with backoff.
2. **Diagnostics reporting.** Record the degradation reason (HTTP status code, endpoint, and SDK version) in the diagnostics buffer and send it on the next diagnostics flush. If the diagnostics endpoint also fails, keep an in-process counter only and never block.
3. **Never throw.** Degradation must never throw exceptions into application code, block business threads, or alter application behavior.
4. **Forward compatibility with newer servers.** Ignore any unknown response fields and parse only recognized structures.

These rules apply only to runtime SDKs. `POST /api/releases/:release/sourcemaps` (Section 2.1) is called by build-time tools (`@lazy-observe/bundler-plugin` Vite plugin and the `lazy-observe-sourcemaps` CLI) and does not silently degrade. When a DSN is configured and upload fails (including 4xx), the Vite build fails and the CLI exits non-zero. When no DSN is configured, both warn and skip upload.

Today, `POST /api/events/vitals` (metric names) and `POST /api/events/diagnostics` (`signal` and `reason`) tolerate unknown enum values. Instead of rejecting the full batch, the server skips unknown entries, counts them in `rejected`, and writes the known entries (`accepted`). Servers with partial acceptance do not drop valid items in the same batch when a new enum value appears.

**Cost of running a newer SDK against an older server.** Take a diagnostics batch that includes newer enum values such as the `vitals` signal or the `server_rejected` reason. An older server without partial acceptance rejects the entire batch with HTTP `422`, dropping known diagnostics in the same batch (such as `error` or `queue_full`) alongside the unknown values. The Browser SDK treats HTTP `422` as non-retryable (`server_rejected`) and drops the batch immediately without retrying. It increments `droppedTelemetry` by the batch size, logs `console.warn` for the local `diagnostic` drop without recursively reporting it back to `/api/events/diagnostics`, and never throws or disrupts application code. Against a server with partial acceptance, unknown values are skipped and counted while known diagnostics write normally, and `rejected > 0` does not trigger degradation.

On every endpoint, structural errors (missing `page`, empty metric name, invalid timestamp, empty `signal` or `reason`, overly long `service`, or non-positive `dropped`) reject the entire batch with `422` and write nothing.

## 6. Pre-GA roadmap

Before GA, lazy-observe will upgrade the declarative matrix to runtime enforcement:

1. **Protocol version header.** Add `X-LO-Protocol-Version` on both server and SDKs. SDKs report their implemented protocol version, and the server decides how to handle requests. Unknown or incompatible versions follow the degradation rules without denying service or altering application behavior.
2. **Diagnostics version reporting.** Include runtime and SDK version metadata in diagnostics payloads so the server can track SDK version distribution and degradation rates.
3. **Automated CI matrix check.** Add a release CI script that verifies matrix SDK versions match published versions, starting with a read-only dry-run check in server CI.
4. **Matrix reassessment.** Once runtime verification runs stably, decide whether to retire the declarative matrix or keep it as a historical reference table.
