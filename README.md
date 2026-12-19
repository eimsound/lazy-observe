# lazy-observe

[简体中文](README.zh-CN.md) | [Documentation](https://eimsound.github.io/lazy-observe/)

[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Release](https://img.shields.io/github/v/release/eimsound/lazy-observe?include_prereleases&label=release)](https://github.com/eimsound/lazy-observe/releases)
[![CI](https://img.shields.io/github/actions/workflow/status/eimsound/lazy-observe/ci.yml?branch=main&label=CI)](https://github.com/eimsound/lazy-observe/actions/workflows/ci.yml)
[![Pure Go](https://img.shields.io/badge/pure%20Go-CGO__ENABLED%3D0%20%7C%20linux%20amd64%2Farm64-00ADD8)](docs/deployment.md)
[![Documentation](https://img.shields.io/badge/docs-eimsound.github.io-2ea44f)](https://eimsound.github.io/lazy-observe/)

**lazy-observe** is a self-hosted observability platform compiled into a single pure-Go binary (`CGO_ENABLED=0`) for Linux `amd64` and `arm64`. It brings metrics, logs, traces, error tracking, Web Vitals, session replay, continuous profiling, alerting, and GenAI cost reporting into one project-isolated gateway. By default, the binary embeds VictoriaMetrics, VictoriaLogs, VictoriaTraces, `vmagent`, and the web UI for zero-dependency startup, and the same binary switches to a clustered high-availability topology backed by external Victoria clusters, PostgreSQL, Valkey or Redis, and S3-compatible object storage.

> **Public preview (`v0.x`).** `v0.1.0` is a pre-GA release. Metadata still uses a single mutable baseline (`001_baseline.sql`) until GA (`v1.0`), so upgrading across incompatible schema changes may require recreating the metadata database. Protocols and SDKs may also change incompatibly between `v0.x` releases. Review [docs/version-matrix.md](docs/version-matrix.md) before upgrading.

## Quickstart

### 1. Start lazy-observe

**Option 1. Prebuilt Linux binary (`amd64` and `arm64`).** Install the latest release binary and start the server:

```sh
curl -fsSL https://raw.githubusercontent.com/eimsound/lazy-observe/main/scripts/install.sh | sh
lazy-observe server
```

`scripts/install.sh` downloads `lazy-observe_linux_{amd64,arm64}.tar.gz` and verifies `checksums.txt` from [GitHub Releases](https://github.com/eimsound/lazy-observe/releases). You can also download the static archive directly from the release page.

**Option 2. Docker Compose.** Start the hardened all-in-one container using `ghcr.io/eimsound/lazy-observe`:

```sh
git clone https://github.com/eimsound/lazy-observe.git
cd lazy-observe/deploy/compose
cp .env.example .env
docker compose up -d
```

See [deploy/compose/README.md](deploy/compose/README.md) for the `--profile standalone` stack (PostgreSQL, Valkey, SeaweedFS, and external Victoria services) and [deploy/systemd/README.md](deploy/systemd/README.md) for Linux systemd deployment.

<details>
<summary><strong>Option 3. Build from source</strong> (Linux <code>amd64</code> and <code>arm64</code>)</summary>

Install `mise` `>= 2026.10.13`, `curl`, `tar`, and `sha256sum` or `shasum`. `mise` installs the pinned Go, Node.js, and pnpm versions automatically.

```sh
git clone https://github.com/eimsound/lazy-observe.git
cd lazy-observe
mise install
mise run dist
./bin/lazy-observe server
```

`mise run dist` builds the web UI, downloads and SHA-256-verifies the four Victoria storage binaries, and embeds both into `bin/lazy-observe`.

</details>

### 2. Read the initial admin password and sign in

On the first start against an empty `data_dir` (default `./data`), the server writes a randomly generated `admin` password to `<data_dir>/initial-admin-password` with mode `0600` and logs only the file path. It also logs a one-time `lo_...` ingest token for the `default` project.

Read the generated password:

```sh
# Local binary:
cat ./data/initial-admin-password

# Docker Compose (the distroless image has no shell):
docker compose logs lazy-observe
docker run --rm --user 65532:65532 \
  -v compose_lazy-observe-data:/data:ro \
  debian:trixie-slim cat /data/initial-admin-password
```

Open <http://localhost:3100> and sign in as `admin`. First sign-in requires replacing the generated password before any other route works, and the gateway deletes `initial-admin-password` automatically afterward. To supply an operator-managed password without forced rotation, set `security.admin_password_file` (`LO_SECURITY_ADMIN_PASSWORD_FILE`); see [docs/deployment.md](docs/deployment.md#first-admin-password).

### 3. Get a project ingest token (`lo_...`)

Use the `default` project `lo_...` token printed on first startup, or open **System**, then **Projects** to create a project and ingest token.

- `lo_...` tokens are ingest-only. Any read route returns `403 ingest_only_token`.
- For read APIs, Grafana, Perses, or MCP, create a Personal API token (`lou_...`) under **Account settings** (`/account`, via the top-right user menu), then **Personal API tokens**, and send it with `X-LO-Project: <slug>`; see [docs/deployment.md](docs/deployment.md#query-api-mcp-and-grafana).

### 4. Send telemetry and inspect it in the web UI

**Quick check with `curl`.** Send one JSON error event to `POST /api/events/errors`:

```sh
NOW_ISO=$(date -u +%Y-%m-%dT%H:%M:%SZ)
EVENT_ID="quickstart-$(date -u +%Y%m%d%H%M%S)"
curl -fsS -X POST http://127.0.0.1:3100/api/events/errors \
  -H "Authorization: Bearer lo_<YOUR_PROJECT_TOKEN>" \
  -H "Content-Type: application/json" \
  -d "{\"events\":[{\"event_id\":\"${EVENT_ID}\",\"timestamp\":\"${NOW_ISO}\",\"platform\":\"go\",\"level\":\"error\",\"message\":\"hello from lazy-observe quickstart\",\"exception\":{\"type\":\"QuickstartError\",\"value\":\"hello from lazy-observe quickstart\"}}]}"
```

The endpoint returns `{"accepted":1}`, and the event appears on **Issues**. Any standard OpenTelemetry SDK can also export to `http://127.0.0.1:3100` over OTLP/HTTP using `http/protobuf` (`application/x-protobuf`). `/v1/metrics` and `/v1/logs` require Protobuf, while `/v1/traces` accepts both Protobuf and JSON. When `LO_OTLP_GRPC_ENABLED=true`, OpenTelemetry SDKs can also export to `127.0.0.1:4317` over OTLP/gRPC with `Authorization: Bearer lo_<YOUR_PROJECT_TOKEN>`.

**Full-signal walkthrough with the Go Fiber v3 example.**

```sh
cd sdk/go/examples/fiber
LO_DSN='http://127.0.0.1:3100/p/default@lo_<YOUR_PROJECT_TOKEN>' \
  mise exec -- go run .
```

In a second terminal, send sample traffic:

```sh
cd sdk/go/examples/fiber
curl http://127.0.0.1:3320/trace/order-42
curl http://127.0.0.1:3320/panic
mise exec -- go run . load --url http://127.0.0.1:3320 --duration 30s --concurrency 8
```

Open <http://localhost:3100> to inspect live telemetry across the web UI:

- **Logs.** Search `lazy-observe-fiber-example` or `"order trace complete"` with LogsQL and inspect trace-correlated logs.
- **Metrics.** Query `http.server.request.duration_count` or `http.server.request.duration_bucket` in the visual PromQL builder or CodeMirror editor.
- **Traces.** Open the `/trace/order-42` waterfall with its SQL child span.
- **Issues.** Inspect the `QuickstartError` event and the `/panic` exception grouped into issues with correlated logs and traces.
- **Performance.** Switch to the **Backend endpoints** tab for Fiber route throughput, P50/P95/P99 latency, and error rate. The default **Web Vitals** tab shows geography and device breakdowns once you connect the Browser SDK or post to `POST /api/events/vitals`.

See [`sdk/go/examples/fiber/README.md`](sdk/go/examples/fiber/README.md) for all example routes.

## Architecture and deployment topologies

```mermaid
flowchart LR
  subgraph Producers["Producers"]
    SDK["App SDKs (Go / Node / Browser / Python)"]
    OTLP["OpenTelemetry OTLP/HTTP (:3100) & opt-in OTLP/gRPC (:4317)"]
    PROM["Prometheus Remote Write & Exporters (vmagent)"]
  end

  subgraph Gateway["lazy-observe Gateway (:3100 / opt-in :4317)"]
    AUTH["Auth & Project Isolation (lo_ / lou_ / los_ / lss_)"]
    LIMIT["Per-Project Ingest Rate Limit & Backpressure"]
    SELF["Operational /metrics & Probes (/livez, /readyz, /healthz)"]
    ALERT["Single-Owner Alert Engine (Fencing Leases + Outbox)"]
    INBOX["Error Inbox, Optional BYO AI, Read-Only MCP"]
  end

  subgraph Notify["Alert Channels"]
    IM["Feishu / DingTalk / WeCom / Slack / Webhook / Email"]
  end

  subgraph Storage["Storage (All-in-One Embedded or External Clustered-HA)"]
    VM["VictoriaMetrics + vmagent"]
    VL["VictoriaLogs"]
    VT["VictoriaTraces"]
    META["SQLite (default) or PostgreSQL (HA)"]
    CACHE["Valkey / Redis (HA sessions & rate limits)"]
    BLOB["Local Disk or S3 (Replays, Source Maps, Profiles)"]
  end

  subgraph Consumers["Consumers"]
    UI["Embedded Web UI"]
    DASH["Grafana / Perses"]
    MCP["AI Assistants via MCP"]
  end

  SDK --> AUTH
  OTLP --> AUTH
  PROM --> AUTH
  AUTH --> LIMIT
  LIMIT --> VM
  LIMIT --> VL
  LIMIT --> VT
  LIMIT --> INBOX
  INBOX --> META
  INBOX --> BLOB
  ALERT --> META
  ALERT --> VM
  ALERT --> VL
  ALERT --> IM
  AUTH --> CACHE
  SELF -.-> UI
  UI --> AUTH
  DASH --> AUTH
  MCP --> AUTH
```

- **Minimal exposed ports.** Only `:3100` listens externally by default. `:4317` opens only when `otlp_grpc.enabled` is `true`. In all-in-one mode, embedded Victoria binaries extract to `<data_dir>/bin`, bind only to loopback, and run under isolated exponential-backoff restarts.
- **Gateway-enforced project isolation.** Every read and write stays scoped to a single project. The gateway rewrites `project_id` labels and query filters for VictoriaMetrics, and it overrides upstream `AccountID` and `ProjectID` headers for VictoriaLogs and VictoriaTraces.

| Topology | Metadata and cache | Signal storage and blobs | Notes |
| --- | --- | --- | --- |
| **All-in-One** (default) | Pure-Go SQLite in WAL mode | Embedded VictoriaMetrics, VictoriaLogs, VictoriaTraces, `vmagent`, and local disk blobs | Single binary with zero external dependencies |
| **Standalone** | SQLite or external PostgreSQL | External VictoriaMetrics, VictoriaLogs, and VictoriaTraces; optional read/write endpoint splitting and supervised `vmagent` | Separates signal storage from the gateway host |
| **Clustered-HA** (`topology: ha`) | Shared PostgreSQL (metadata, alert fencing leases, durable outbox, `vmagent` leader election) and Valkey or Redis (sessions, login rate limits) | External Victoria clusters, S3-compatible object storage (such as SeaweedFS), and a shared platform encryption key | Stateless gateway replicas; validate with `lazy-observe doctor --ha` and start from the [three-replica Helm values](deploy/helm/lazy-observe/values-standalone-ha-cluster.yaml) |

## Core capabilities

- **Metrics, logs, and traces.** Ingest telemetry over OTLP/HTTP (`POST /v1/metrics`, `/v1/logs`, and `/v1/traces` on `:3100`), opt-in native OTLP/gRPC (`otlp_grpc.enabled: true` on `:4317` with gzip and optional TLS), Prometheus remote-write 1.0 (`POST /api/v1/write`), and supervised `vmagent` scraping. `/v1/metrics` and `/v1/logs` require `http/protobuf` (`application/x-protobuf`), while `/v1/traces` accepts Protobuf and JSON. Query metrics with PromQL and MetricsQL using a visual builder synced bidirectionally with CodeMirror, and inspect logs with LogsQL, structured filters, field stats, and live tailing.
- **Error tracking and source maps.** Incoming errors persist in a metadata Error Inbox that returns `503` with `Retry-After` under backpressure and never drops accepted work. Events group into issues by stack-trace fingerprint with regression detection. Dedicated CI source-map upload tokens (`los_...`) symbolicate minified browser stacks.
- **Browser RUM and privacy-first session replay.** Collect LCP, CLS, INP, TTFB, and FCP Web Vitals with low-cardinality labels (`country`, `device_type`, `browser_family`, `os_family`). The gateway never writes raw IP addresses or raw User-Agent strings as metric labels. The SDK propagates W3C `traceparent` on `fetch` and `XHR` calls and records DOM session replays with input masking enabled by default, `[data-lo-block]` redaction, and markers for errors, HTTP requests, and Web Vitals.
- **Continuous profiling.** View pprof flame graphs for Go (CPU, heap, goroutine), Node.js (V8 CPU, sampled-heap), and Python. Python profiling uses experimental in-process CPU sampling on Linux free-threaded CPython 3.15t or newer with the GIL disabled; see [docs/sdk/python.md](docs/sdk/python.md).
- **Single-owner alert engine and built-in IM channels.** Evaluate PromQL/MetricsQL rules, LogsQL rules, and platform events (new issues and regressions) inside the gateway with no `vmalert` or Alertmanager required. HA mode coordinates single ownership with Rendezvous hashing, database-clock PostgreSQL fencing leases, and a transactional notification outbox. Controls cover grouping, deduplication, storm merging, silences, an inhibition rules UI, and per-channel rate limits across Feishu (Lark), DingTalk, WeCom, Slack, Webhook (`Idempotency-Key`), and SMTP/Email.
- **GenAI usage and cost, optional BYO AI, and read-only MCP.** Report LLM token usage and estimated cost from `gen_ai.*` spans in VictoriaTraces using built-in pricing tables, with no external LLM key required. Administrators may configure a BYO LLM (OpenAI, Anthropic, DeepSeek, or Ollama) under **System**, then **AI settings** for natural-language MetricsQL and LogsQL help and asynchronous cross-signal issue analysis. The gateway encrypts API keys with the 256-bit platform key and never returns them to the browser. External AI clients query project telemetry through the read-only MCP endpoint (`/mcp` and `lazy-observe mcp` stdio proxy) with a `lou_...` user API token.
- **Production guardrails and self-observability.** Four isolated credential types separate access: `lo_` for ingest only, `lou_` with `X-LO-Project` for user reads and API access, `los_` for CI source-map uploads only, and `lss_` for HTTP-only browser session cookies. Opt-in per-project ingest rate limiting (`ingest_rate_limit`) returns HTTP `429` with `Retry-After` or gRPC `ResourceExhausted` with `RetryInfo`. Opt-in Prometheus `GET /metrics` exposition (`metrics_endpoint`) uses fail-closed authentication alongside built-in self-monitoring.

## Client SDKs

All four SDKs live under [`sdk/`](sdk/) and use explicit instrumentation. Importing a server SDK never monkey-patches modules or registers global OpenTelemetry providers.

| Language | Package | Install | Key integrations | Guide |
| --- | --- | --- | --- | --- |
| Go | `github.com/eimsound/lazy-observe/sdk/go` | `go get github.com/eimsound/lazy-observe/sdk/go@v0.1.0` | Fiber v3, `slog`, `database/sql`, runtime metrics, CPU/heap/goroutine profiling | [docs/sdk/go.md](docs/sdk/go.md) |
| Node.js | `@lazy-observe/node` | `pnpm add @lazy-observe/node` | Express, Pino, Winston, runtime metrics, errors, V8 CPU/heap profiling | [docs/sdk/node.md](docs/sdk/node.md) |
| Browser | `@lazy-observe/browser`, `@lazy-observe/react` | `pnpm add @lazy-observe/browser @lazy-observe/react` | Errors, Web Vitals, `fetch` and XHR tracing, session replay, React ErrorBoundary and route tracking | [docs/sdk/browser.md](docs/sdk/browser.md) |
| Browser builds | `@lazy-observe/bundler-plugin` | `pnpm add -D @lazy-observe/bundler-plugin` | Vite plugin and `lazy-observe-sourcemaps` CLI for `los_...` source-map uploads | [docs/sdk/browser.md#source-maps](docs/sdk/browser.md#source-maps) |
| Python | `lazy-observe` | `uv add lazy-observe` | Django (WSGI/ASGI and streaming), DRF, `logging`, DB queries, LLM calls, experimental CPU profiling on 3.15t | [docs/sdk/python.md](docs/sdk/python.md) |

Server and SDK compatibility rules live in [docs/version-matrix.md](docs/version-matrix.md).

## Documentation

Read the bilingual documentation site at <https://eimsound.github.io/lazy-observe/> (English) or <https://eimsound.github.io/lazy-observe/zh/> (Simplified Chinese). Preview it locally with `mise run docs-serve`, or run `LO_DOCS_LANG=zh mise run docs-serve` for Simplified Chinese.

| Document | Audience and topics |
| --- | --- |
| [docs/index.md](docs/index.md) | Documentation home, architecture overview, and capability summary |
| [docs/quickstart.md](docs/quickstart.md) | Five-minute quickstart through live web UI inspection |
| [docs/deployment.md](docs/deployment.md) | All-in-One, Standalone, PostgreSQL, Redis, S3, Helm HA, configuration (`config.example.yaml`), Query API, and MCP |
| [docs/operations.md](docs/operations.md) | Day-two runbook: hot and cold backups, restore, `doctor --ha` preflight, upgrades, rollbacks, key rotation, and password reset |
| [docs/grafana-perses.md](docs/grafana-perses.md) | Connecting Grafana and Perses for Prometheus metrics, plus Nginx and Caddy rewrite proxies for logs and traces |
| [docs/comparison.md](docs/comparison.md) | Comparison with SigNoz, OpenObserve, Sentry, and Traceway, including when not to choose lazy-observe |
| [docs/version-matrix.md](docs/version-matrix.md) | Server and SDK protocol contract, token boundaries, ingest rate limiting, `/metrics`, and compatibility matrix |
| [deploy/compose/README.md](deploy/compose/README.md) | Hardened Docker Compose reference for all-in-one and `--profile standalone` stacks |
| [deploy/systemd/README.md](deploy/systemd/README.md) | Hardened Linux systemd unit, graceful draining, and offline CLI maintenance |
| [docs/sdk/go.md](docs/sdk/go.md), [node.md](docs/sdk/node.md), [browser.md](docs/sdk/browser.md), [python.md](docs/sdk/python.md) | Per-language SDK installation, configuration, and framework integration guides |
| [SECURITY.md](SECURITY.md) | Security policy, supported preview scope, and private vulnerability reporting |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Contributor setup, `mise` tasks, test layers, and PR rules |

## Design trade-offs and preview status

- **Victoria-only signal storage.** Metrics, logs, and traces storage stays fixed to VictoriaMetrics, VictoriaLogs, and VictoriaTraces. Loki/LogQL and Tempo/TraceQL backends are out of scope.
- **No built-in drag-and-drop dashboards.** lazy-observe provides fixed diagnostic screens (Overview, Performance, Hosts, LLM observability, Metrics/Logs/Traces explorers, and Profiling) and delegates custom dashboards to Grafana or Perses; see [docs/grafana-perses.md](docs/grafana-perses.md).
- **Public preview (`v0.x`).** Until GA (`v1.0`) introduces append-only migrations, schema baseline changes require recreating the metadata database. Review [docs/comparison.md](docs/comparison.md) for product boundaries before adopting in production.
- **Security disclosures.** Report suspected vulnerabilities privately through GitHub Security Advisories on `eimsound/lazy-observe` rather than opening a public issue; see [SECURITY.md](SECURITY.md).

## Development

```sh
mise install
mise run dev
```

`mise run dev` starts the Vite dev server on `:5173`, the Go gateway on `:3100` in API-only mode with Air auto-rebuild, and the supervised Victoria storage binaries. Open <http://localhost:5173>. Self-monitoring is enabled by default in development; disable it with `LO_DEV_SELF_MONITORING=false mise run dev`.

To preview the Zensical documentation site locally, run `mise run docs-serve` for English or `LO_DOCS_LANG=zh mise run docs-serve` for Simplified Chinese. Run `mise run docs-build` to build both languages into `site/` and `site/zh/`.

See [CONTRIBUTING.md](CONTRIBUTING.md) for all `mise` tasks, license gates, and test suites.

## License

lazy-observe is licensed under the [MIT License](LICENSE). Production and runtime dependency graphs enforce zero AGPL or GPL dependencies through `scripts/check-go-licenses.sh` and `scripts/check-js-licenses.sh`. Release archives and container images also include the Apache-2.0 licenses of the bundled VictoriaMetrics components ([`third_party/victoria/`](third_party/victoria/)) and third-party dependency notices ([`third_party/go/THIRD_PARTY_NOTICES.txt`](third_party/go/THIRD_PARTY_NOTICES.txt) and [`web/THIRD_PARTY_LICENSES.md`](web/THIRD_PARTY_LICENSES.md)).
