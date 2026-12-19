# Open-source self-hosted observability comparison: lazy-observe, SigNoz, OpenObserve, Sentry, and Traceway

This document helps engineering and operations teams compare lazy-observe with SigNoz, OpenObserve, Sentry (self-hosted), and Traceway across five dimensions: architecture trade-offs, deployment complexity, ecosystem compatibility, capabilities, and explicit boundaries.

> **Scope and methodology**
>
> - This comparison covers architecture facts and engineering trade-offs only. It omits synthetic benchmarks detached from hardware and workload conditions and avoids disparaging competing projects.
> - Every lazy-observe claim reflects the current `main` branch implementation, with links to relevant documentation. The project is in v0.x public preview. Check the [version compatibility matrix](version-matrix.md) for current compatibility details.
> - Competitor architecture details, capabilities, and licenses change across upstream releases. Verify details in each project's upstream repository and official documentation before selecting a platform.

## 1. Positioning and core differences

lazy-observe serves self-hosted teams of small, medium, and larger scale. It starts from a single binary, scales to an HA cluster, stays directly compatible with Prometheus and Victoria tooling, and covers four telemetry signals plus frontend and backend diagnostics. It does not aim to be a hyperscale multi-tenant SaaS or an editable replacement for Grafana. Five verified implementation differences set its scope:

### 1.1 Single CGO-free binary (`CGO_ENABLED=0`) and zero-dependency all-in-one startup

- **Single-binary startup.** Releases ship as a static pure-Go binary (`CGO_ENABLED=0`, Linux `amd64` and `arm64`) that embeds the compiled web UI, a SHA-256 checksum manifest, and four pinned Victoria executables (`victoria-metrics-prod`, `victoria-logs-prod`, `victoria-traces-prod`, and `vmagent-prod`). Metadata defaults to pure-Go SQLite (`modernc.org/sqlite` in WAL mode), and local blobs write to `<data_dir>/blobs/`.
- **Single port and process supervision.** Evaluation and small-to-medium deployments do not need a multi-container stack of ClickHouse, Kafka, ZooKeeper, PostgreSQL, and Redis. By default, the gateway exposes only `:3100`, with optional native OTLP/gRPC ingestion on `:4317` when you set `otlp_grpc.enabled: true`. Managed child processes bind only to loopback addresses and run with independent exponential backoff restarts and two-phase graceful draining and shutdown.
- **Upgrade path to an HA cluster.** The same binary and `storage.SignalBackend` abstraction run in both standalone and clustered-HA modes. When a single host is no longer enough, you can switch to an external VictoriaMetrics cluster (`vmselect` and `vminsert`) and split-role VictoriaLogs and VictoriaTraces. HA deployments also pair external PostgreSQL, Redis or Valkey for shared sessions and rate limiting, and S3-compatible object storage. The repository includes a Helm chart (with a three-replica cluster configuration), Docker Compose files, and systemd manifests. See [Deployment](deployment.md) and [Operations](operations.md).

### 1.2 Native Prometheus and MetricsQL compatibility with Grafana and Perses for dashboards

- **Victoria-only signal storage.** Metrics, logs, and traces always use VictoriaMetrics, VictoriaLogs, and VictoriaTraces. Fixing the storage layer avoids cross-backend semantic loss and extra adapter maintenance.
- **Prometheus protocol compatibility.** Metrics ingestion supports OTLP/HTTP (`/v1/metrics`), optional native OTLP/gRPC (disabled by default via `otlp_grpc.enabled: false`; listens on `:4317` when enabled), Prometheus remote-write 1.0 (`/api/v1/write`), and active scraping of Prometheus exporters through built-in `vmagent`. Metrics queries run PromQL and MetricsQL through standard Prometheus endpoints (`/api/v1/query`, `/api/v1/query_range`, `/api/v1/series`, `/api/v1/labels`, and `/api/v1/label/:name/values`).
- **Fixed built-in views.** lazy-observe ships fixed diagnostic workspaces (Overview, Performance, host list and details, LLM observability, Metrics/Logs/Traces query workspaces, and Profiling). It deliberately omits a drag-and-drop dashboard editor and a built-in middleware template library. Connect Grafana or Perses when you need custom dashboards or want to reuse existing Grafana dashboards. Metrics endpoints connect out of the box, while logs and traces route through a lightweight path-rewriting proxy that forwards auth headers. See [Grafana and Perses integration](grafana-perses.md).

### 1.3 Storage-layer project isolation and least-privilege token boundaries

- **Gateway-enforced tenant isolation.** Storage ports stay private. Every read and write passes through the gateway, which validates and rewrites tenant boundaries:
  - **VictoriaMetrics.** On writes, the gateway overwrites the `project_id` label for OTLP, Web Vitals, and Prometheus remote-write 1.0, and decodes and rewrites protobuf labels. On reads, it strips client `extra_filters` and `extra_label` parameters and injects trusted filters.
  - **VictoriaLogs and VictoriaTraces.** On both reads and writes, the gateway removes and overwrites upstream `AccountID` and `ProjectID` tenant headers.
- **Strict separation across three token types.** See the [version compatibility matrix](version-matrix.md):
  - **Project API token (`lo_`).** Embedded in SDK DSNs, including public browser pages, and restricted to telemetry ingestion. Any read route, including `/mcp` and `/api/system/info`, returns `403 ingest_only_token`.
  - **User API token (`lou_`).** Each token inherits the issuing user's global role (`admin` or `user`) and explicit per-project `member` or `viewer` memberships, and can be narrowed at creation to `selected_projects`. Pair it with the `X-LO-Project` header for Grafana, Perses, MCP, and CLI tools. It cannot ingest telemetry.
  - **Source Map upload token (`los_`).** Stored in a separate database table as a project-level CI secret for `POST /api/releases/:release/sourcemaps`. This keeps public browser `lo_` tokens from tampering with release Source Maps and avoids putting personal `lou_` tokens in CI pipelines. Any other route returns `403 upload_only_token`.

### 1.4 Single-leader leased alert engine, durable outbox, and built-in Chinese IM channels

- **Built-in evaluator.** You do not need to deploy or operate `vmalert` or Alertmanager. The gateway process evaluates PromQL and MetricsQL rules, LogsQL threshold rules, and platform events such as new issues and regressions. In multi-replica HA deployments, Rendezvous consistent hashing and PostgreSQL rule leases with a monotonically increasing fencing epoch allow at most one valid committer per rule at a time. Lease expiration always reads the database clock, with millisecond clock handling on SQLite to avoid whole-second truncation.
- **Durable notification outbox.** Alert state transitions and notification enqueueing commit atomically in a single database transaction. Dispatch workers claim due tasks with database row locks (PostgreSQL `FOR UPDATE SKIP LOCKED`) and take over expired claims. They apply bounded exponential backoff retries, retain dead letters, and send HTTP `Idempotency-Key` headers for durable at-least-once delivery. Within a channel, each alert delivers notifications in causal order. A firing notification that is still pending or retrying holds back its resolved notification until the firing delivery succeeds or moves to dead letters. Alert state and queued notifications survive Redis failures and replica restarts.
- **Noise reduction and built-in IM channels.** The engine supports `group_wait`, `repeat_interval`, `storm_threshold`, silences, inhibition rules, and per-channel rate limits. Built-in channels cover Feishu/Lark (interactive cards), DingTalk (Markdown), WeCom (Markdown), Slack (Blocks), Webhook (JSON, custom headers, and `Idempotency-Key`), and SMTP/Email (STARTTLS and implicit TLS). The dispatcher checks business error codes returned inside HTTP 200 responses by Feishu, DingTalk, and WeCom (`code`, `StatusCode`, and `errcode`).

### 1.5 Four signals, error tracking, session replay, continuous profiling, and four SDKs

- **Built-in diagnostics.** Alongside OTLP/HTTP (`/v1/metrics`, `/v1/logs`, and `/v1/traces`), optional native OTLP/gRPC (disabled by default via `otlp_grpc.enabled: false`; listens on `:4317` for traces, metrics, and logs when enabled), and Prometheus remote-write 1.0, lazy-observe includes:
  - **Error tracking.** Receives error events through a durable metadata inbox so accepted events survive backpressure and restarts, and returns `503` explicitly when the inbox is full. Groups events into issues by stack fingerprint, detects regressions, and maps minified frontend frames back to source code with Source Maps.
  - **Browser RUM and session replay.** Collects LCP, CLS, INP, TTFB, and FCP Web Vitals, links `fetch` and `XHR` requests to backend traces, and records privacy-first DOM session replays that mask all input values by default and honor `[data-lo-block]` subtrees.
  - **Continuous profiling.** Aggregates pprof flame graphs for Go (CPU, heap, and goroutine), Node.js (V8 CPU and sampled-heap), and Python (experimental; Linux free-threaded CPython 3.15t or newer without the GIL for in-process CPU sampling; see [Python SDK](sdk/python.md)).
  - **GenAI analytics (on by default) and read-only MCP.** Tracks LLM calls, token usage, and estimated cost from `gen_ai.*` spans in VictoriaTraces using a built-in model pricing table, without turning on AI under **System**, then **AI settings**, or configuring an external LLM API key. `/mcp` and `lazy-observe mcp` expose project-isolated read-only MCP tools.
  - **Optional platform AI assistant (off by default).** Admins can configure a BYO LLM (OpenAI, Anthropic, DeepSeek, or native Ollama) under System, AI settings. It powers only natural-language MetricsQL/LogsQL generation and explanation and asynchronous cross-signal analysis for new issues.
- **Four explicit SDKs.** Maintained in the same repository: [Go SDK](sdk/go.md) (Fiber v3, `slog`, `database/sql`), [Node SDK](sdk/node.md) (Express, Pino, Winston), [Browser and React SDK](sdk/browser.md) (with `@lazy-observe/bundler-plugin` Vite plugin and CLI), and [Python SDK](sdk/python.md) (Django, DRF, `logging`, DB, and LLM instrumentation). None of them rely on invasive global monkey-patching, and all follow the shared degradation rules and [version compatibility matrix](version-matrix.md).

## 2. Side-by-side comparison matrix

> The table below summarizes typical self-hosted deployments. Verify exact versions and capability boundaries in each project's upstream repository.

| Dimension | lazy-observe | SigNoz | OpenObserve | Sentry (self-hosted) | Traceway |
| --- | --- | --- | --- | --- | --- |
| Architecture and storage engine | Single Go (`CGO_ENABLED=0`) gateway plus VictoriaMetrics, VictoriaLogs, VictoriaTraces, and vmagent; SQLite or PostgreSQL for metadata; local disk or S3 for blobs; optional Redis or Valkey | Go Query Service, custom OTel Collector, ClickHouse, and SQLite or PostgreSQL for metadata | Rust monolith or split-role cluster (Router, Ingester, Compactor, Querier); object-storage-first (S3 or local Parquet) with SQLite (single node) or PostgreSQL plus NATS (cluster) | Multi-service pipeline: Python and Rust (Relay), Snuba, ClickHouse, Apache Kafka, ZooKeeper, PostgreSQL, Redis, and Symbolicator | Go backend with ClickHouse (production telemetry) and PostgreSQL (metadata); lightweight SQLite mode for local or small setups |
| Minimum deployment footprint | Single binary with zero external dependencies (default SQLite and four embedded Victoria binaries); exposes `:3100` by default (optional `:4317` OTLP/gRPC); switches to external Victoria cluster HA | Multi-container Docker Compose or Helm stack (ClickHouse, Keeper/ZooKeeper, OTel Collector, and SigNoz) | Single binary with local disk and SQLite for quick startup; HA cluster splits roles and requires PostgreSQL, NATS, and S3 | Heavy official Docker Compose multi-container stack with higher memory and operations overhead | Lightweight SQLite mode for fast trials; production setups typically pair ClickHouse and PostgreSQL |
| Query languages and Grafana or Perses compatibility | Native PromQL and MetricsQL (direct Grafana and Perses Prometheus data source); LogsQL; Jaeger API (through a lightweight proxy, see [integration guide](grafana-perses.md)); no built-in drag-and-drop dashboard editor | ClickHouse Query Builder, PromQL, and ClickHouse SQL; built-in editable dashboards as an all-in-one UI, not an official Grafana data source plugin | SQL and PromQL; full built-in dashboard editor and reporting | Custom Discover and SnQL query syntax with built-in views; not built for the Prometheus or Grafana data source stack | Native OTLP/HTTP ingestion with built-in query and dashboard views; not built around PromQL or Grafana data sources |
| Error tracking, replay, and profiling | Fingerprint issue grouping, Source Maps, and regression detection; Web Vitals and privacy-first DOM session replay; Go, Node, and Python (3.15t experimental) pprof flame graphs; built-in LLM analytics and read-only MCP | Exception tracking and grouping from OTel spans; backend-APM-focused rather than native DOM session replay and built-in flame graphs (check upstream) | Logs, metrics, traces, RUM with session replay, and OTLP continuous profiling; not centered on a standalone Sentry-style error workflow (check upstream) | Mature error tracking, native multi-platform SDKs (including mobile), session replay, profiling, Cron monitoring, and release health | Three signals, exception grouping with Source Maps, RUM and session replay (Web and Flutter), LLM observability, and experimental Go pprof flame graphs |
| Alert noise reduction and Feishu, DingTalk, WeCom | Built-in single-leader leases, fencing, and durable outbox; `group_wait`, silences, inhibitions, storm aggregation, and rate limits; native Feishu, DingTalk, WeCom, Slack, Webhook, and SMTP/Email | Custom Alertmanager with Slack, PagerDuty, OpsGenie, Teams, Email, and Webhook; Feishu, DingTalk, and WeCom typically use generic webhooks | Slack, Email, and custom webhook templates; Feishu, DingTalk, and WeCom typically use custom webhook templates | Issue and metric alerts with Slack, PagerDuty, Jira, and webhooks; Feishu, DingTalk, and WeCom typically need webhooks or third-party integrations | Built-in Slack, Email, Webhook, GitHub, Telegram, and Pushover; Feishu, DingTalk, and WeCom typically use generic webhooks |
| Project or tenant isolation and token boundaries | Single-team multi-project data partitioning; gateway rewrites `project_id` and `AccountID`/`ProjectID`; three separated token types (`lo_` ingest-only, `lou_` user read/write, `los_` Source Map upload-only) | Multi-user and RBAC; some SSO and enterprise governance controls sit under Enterprise (`ee/`, check upstream) | Native multi-organization and stream-level isolation; enterprise tier adds finer RBAC and SSO (check upstream) | Mature multi-organization, multi-team, multi-project, and fine-grained permission model | Organization and project isolation (check upstream for current model) |
| License | MIT (embedded Victoria binaries are Apache-2.0; zero AGPL or GPL production or runtime dependencies; see [LICENSE](https://github.com/eimsound/lazy-observe/blob/main/LICENSE)) | MIT core plus proprietary `ee/` enterprise license (open-core; check upstream) | AGPL-3.0 (plus enterprise licensing terms; check upstream) | FSL-1.1-Apache-2.0 (source-available, restricts commercial hosting competition, converts to Apache-2.0 after 2 years; most SDKs are MIT or Apache-2.0; check upstream) | MIT (no BSL or open-core restrictions; check upstream) |

### Typical fit at a glance

- **Choose lazy-observe** when you want low-overhead self-hosted observability that starts as a single binary and scales to an external Victoria cluster with PostgreSQL and S3. It fits teams that already use Prometheus, Grafana, or Perses and value an MIT license, native Feishu, DingTalk, and WeCom alerts, and strict token separation across ingest, read, and Source Map upload.
- **Choose SigNoz** when your team has standardized on OpenTelemetry and wants a ClickHouse-backed backend APM and three-signal platform with built-in editable dashboards.
- **Choose OpenObserve** when log and metric volumes are high, you want S3 plus Parquet to minimize long-term storage cost, and AGPL-3.0 plus a built-in dashboard suite fit your requirements.
- **Choose Sentry (self-hosted)** when mature error tracking, native mobile SDKs (iOS, Android, Flutter), release health, and Cron monitoring are your top priorities and you have the capacity to run a heavy multi-container stack.
- **Choose Traceway** when you prefer MIT licensing and a Go plus ClickHouse architecture and want built-in dashboards or Flutter mobile session replay out of the box.

## 3. When not to choose lazy-observe

Do not choose lazy-observe right now if your team has any of these hard requirements:

1. **Multi-tenant commercial SaaS or petabyte-scale ClickHouse OLAP ad-hoc analytics.**
   - lazy-observe is built as a single-team self-hosted system that partitions data by project, not as a commercial SaaS control plane for external tenants. Deploy separate instances when unrelated organizations need hard isolation.
   - If your workload depends on massive columnar OLAP aggregations or custom ClickHouse SQL reporting, ClickHouse-based or object-storage lakehouse platforms such as SigNoz or OpenObserve fit better.

2. **In-product drag-and-drop dashboard editing without Grafana or Perses.**
   - lazy-observe ships fixed diagnostic pages only. It does not provide an editable dashboard engine or built-in host and middleware dashboard templates.
   - If you require every custom dashboard to be built inside a single UI with no external tools, pick a product with a built-in dashboard editor, or plan a Grafana or Perses deployment alongside lazy-observe.

3. **Native mobile SDKs (iOS, Android, or Flutter) or Cron monitoring.**
   - This repository ships four SDKs: Go (Fiber v3), Node.js (Express), Browser and React, and Python (Django and DRF). It has no native iOS, Android, or Flutter SDK and no dedicated Cron or heartbeat monitor.
   - Python continuous profiling is experimental and works only on Linux free-threaded CPython 3.15t or newer without the GIL because of CPython GIL sampling blind spots (see [Python SDK](sdk/python.md)). Native OTLP/gRPC (`:4317`) is disabled by default (`otlp_grpc.enabled: false`), requires explicit opt-in, and covers traces, metrics, and logs only; private signals (errors, vitals, replay, and profiles) still use HTTP.

4. **GA-grade in-place database upgrades across major versions or a commercial SLA.**
   - lazy-observe is in v0.x public preview and has not shipped its first supported GA release. SQLite and PostgreSQL each maintain a single mutable `001_baseline.sql` file, with no promise of in-place upgrade or downgrade migrations across incompatible schema changes. Upgrades may require rebuilding the metadata database (see [Operations](operations.md)), and protocol or SDK contracts may still break (see the [version compatibility matrix](version-matrix.md)).
   - This is an MIT-licensed community open-source project with no commercial SLA or round-the-clock support contract.

5. **Reusing existing non-Victoria signal stores such as Loki, Tempo, Jaeger, Mimir, or Thanos.**
   - Metrics, logs, and traces storage is fixed to the Victoria stack (VictoriaMetrics, VictoriaLogs, and VictoriaTraces). Loki LogQL and Tempo TraceQL adapters are out of scope, while protocol-level Prometheus remote-write 1.0 ingest and PromQL/MetricsQL queries remain supported.
   - Trace storage limits and release cadence are tied to upstream VictoriaTraces (currently v0.x) and cannot be swapped for Tempo or Jaeger.

## Related documents

- [Deployment (all-in-one, standalone, and Helm HA)](deployment.md)
- [Operations (backup, restore, upgrade, rollback, and incident runbooks)](operations.md)
- [Grafana and Perses integration](grafana-perses.md)
- [Server and client SDK version compatibility matrix](version-matrix.md)
