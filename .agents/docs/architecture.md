# Architecture

This document describes the current main branch after the M1–M5 implementation and release-hardening review. Release builds default to the verified manifest and compressed storage executables embedded in the `lazy-observe` binary; an external `storage_bin_dir` is only a development/offline override. The document distinguishes implemented behavior from compatibility work that remains outside the v1 scope.

## Accepted architecture transitions

All architecture decisions (0001–0019) are indexed below, aligned with the cross-cutting heuristics in [DECISION-PRINCIPLES.md](DECISION-PRINCIPLES.md). Accepted decisions deliberately change or constrain choices relative to earlier [requirements.md](requirements.md) v1.1 baselines:

- [ADR 0001](adr/0001-nightingale-style-alert-engine.md): Lazy-observe owns a single-owner alert engine inside the gateway (rendezvous hashing + fenced PostgreSQL rule leases + `platform_alert_transitions` claim log + causal FIFO `notification_outbox`), replacing `vmalert`, Alertmanager, and the legacy in-memory `alert.Engine`.
- [ADR 0002](adr/0002-pre-release-single-database-baseline.md): Merges the pre-freeze and post-freeze migration boundaries. Before the first supported release, SQLite and PostgreSQL each maintain one mutable `001_baseline.sql` with bounded PostgreSQL advisory locks (no Ent auto-migrate, no Atlas, no AGPL code); freeze introduces append-only forward SQL migrations without down-migrations.
- [ADR 0003](adr/0003-keep-ent-behind-metadata-persistence-seam.md): Isolates generated Ent types behind behavioral `internal/meta` seams returning value DTOs, enforced by `internal/meta/ent_boundary_test.go`.
- [ADR 0004](adr/0004-metrics-backed-application-performance.md): Aggregates endpoint latency, throughput, and error rate from OpenTelemetry HTTP metric histograms, reserving sampled traces for drill-down investigation.
- [ADR 0005](adr/0005-centralize-current-user-access-behavior.md): Places login hardening, current-user profile/password/token lifecycle, and explicit metadata vs. Redis session adapters behind `internal/account` (extended by [ADR 0018](adr/0018-project-scoped-access-control.md) for project membership).
- [ADR 0006](adr/0006-bound-accepted-asynchronous-telemetry-work.md): Uses a bounded, metadata-backed Error Inbox before returning `2xx`, pins immutable Source Map snapshots, batches inbox error-rate accounting, and retains completed dedup receipts per `error_inbox.receipt_retention` (inheriting `retention.logs` when `0`).
- [ADR 0007](adr/0007-headless-logs-exploration-workspace.md): Keeps the Logs exploration workspace as a framework-free state machine verified directly by Vitest async timing tests.
- [ADR 0009](adr/0009-three-token-capability-separation.md): Merges project API token (`lo_`, ingest-only) and source map upload token (`los_`, CI upload-only) policies alongside `lou_` (user read/MCP) and `lss_` (session) credentials in physically separate tables with explicit `403` codes.
- [ADR 0010](adr/0010-sqlite-alert-lease-millisecond-clock.md): Requires `alert_engine_members`, `alert_rule_leases`, `source_map_upload_pins`, `source_map_sweep_claims`, `platform_alert_transitions`, `telemetry_inbox`, and `issue_lifecycle_events` to read database time exclusively via `alertClockSQL` / `alertLeaseExpiry`.
- [ADR 0011](adr/0011-monorepo-sdks-and-github-hosting.md): Hosts the server and all four SDKs (`sdk/{go,node,browser,python}`) in one GitHub repository under MIT, using change-scoped GitHub-hosted CI and automated release notes (no `CHANGELOG.md`; `bench.yml` runs on a weekly cron schedule plus manual/release dispatch).
- [ADR 0012](adr/0012-signal-storage-is-victoria-only.md): Fixes signal storage to VictoriaMetrics, VictoriaLogs, and VictoriaTraces; rejects Loki/Tempo adapters; and removes the legacy `storage.metrics.kind` knob and `prometheus` AST-injection backend dual-track while preserving PromQL/MetricsQL and remote-write 1.0 protocol compatibility.
- [ADR 0013](adr/0013-python-profiling-on-cpython-315-sampling.md): Limits experimental Python in-process CPU profiling to Linux free-threaded CPython 3.15t+ with runtime GIL disabled, failing safe via feature probing.
- [ADR 0014](adr/0014-renovate-and-embedded-victoria-cve-policy.md): Unifies dependency updates under hosted Renovate (`7 days` release age, fail-closed `timestamp-required` for Docker Hub, Dependency Dashboard disabled in favor of Mend Web Portal) and embeds unmodified official Victoria binaries whose Trivy CVE hits only warn (`storage-bin-scan` fails only on execution errors).
- [ADR 0015](adr/0015-no-built-in-dashboards.md): Ships fixed diagnostic views only and delegates custom dashboards to Grafana or Perses (`docs/grafana-perses.md` and `deploy/integrations/` cover metrics, LogsQL logs, and Jaeger-compatible traces).
- [ADR 0016](adr/0016-web-self-monitoring.md): Activates web console self-monitoring (`@lazy-observe/browser` / `@lazy-observe/react`) only after session sign-in via `GET /api/system/self-monitoring`, keeping `web_replay` opt-in (`false`) and retaining `data-lo-block` on non-`viewer` admin routes and sensitive cards.
- [ADR 0017](adr/0017-per-replica-local-ingest-rate-limiting.md): Executes all telemetry ingest rate limiting per replica locally in memory (zero Redis in ingest hot paths), with fine-to-coarse admission (`body size -> IP -> session [Replay] -> project`) on public ingest endpoints.
- [ADR 0018](adr/0018-project-scoped-access-control.md): Simplifies global roles to `admin` and `user`, eliminates `all_users` visibility in favor of mandatory `project_members(project_id, user_id, role)` (`member` / `viewer`), adds fail-closed `lou_` `project_scope` (`all_accessible` / `selected_projects`), and keeps `data-lo-block` continuity (`#364` core slices `#428`, `#430`, and `#431` are merged on `main`); companion Issue `#425` remains pending to move notification channels to project scope (staying in Alerting nav, overriding `#370` Q3) and allow project `member` writes and tests.

## Accepted, deferred, or pending implementation

- [ADR 0008](adr/0008-run-issue-ai-as-durable-jobs.md) with [ADR 0019](adr/0019-issue-ai-agent-pulls-work.md) (`accepted`, **implementation in progress**, `#369`): Issue AI runs as durable analysis jobs with `claim_epoch` fencing, isolated from the Error Inbox. The platform (gateway replicas plus the metadata database) owns job state, context snapshots, attempts, output validation and settlement; an Agent only claims, renews, executes one fixed model request and submits the provider result through a single Agent port. `all-in-one` and `standalone` embed the Agent in process; `ha` uses an external registered `lazy-observe agent` authenticated by a dedicated `loa_` token. Leases use the database clock only (no Redis or in-memory TTL lease). The earlier plan to strip Issue AI from `main` was never carried out and is withdrawn.
- Companion slice for [ADR 0018](adr/0018-project-scoped-access-control.md) (`#425`, **pending implementation**): The `#364` core (`#428`, `#430`, `#431`) is merged on `main`; only companion Issue `#425` remains pending to migrate notification channels to project scope and allow project `member` channel management and tests.

## Settled boundaries without standalone ADRs

- **Generated Ent tracked in git**: `internal/db/ent` stays committed (`mise run ent-generate` refreshes it; validated by `ent-generate-check`).
- **Release scope**: `v0.x` builds are public previews ("published" != "supported"); first public release stays paused until owner approval; artifacts target Linux `amd64`/`arm64` only (no Darwin binaries or Homebrew tap) with release notes generated from `git log` via `.goreleaser.yaml` (no `CHANGELOG.md`).
- **Notification & SDK payload restraint**: IM alerts stay streamlined at source without adding a separate byte-budget truncator; `@lazy-observe/browser` keeps standard JSON (+gzip for Replay) rather than switching to Protobuf; metadata remains a single SQLite file without multi-database sharding.

## Pending evaluation queue

- Fold error-rate bucket accounting into the Issue projection transaction with periodic flushing (architecture proposal, awaiting design sign-off).
- Unify lease/claim primitives across domains prior to freezing `001_baseline.sql` (architecture proposal, awaiting design sign-off).

The sections below are the source of truth for current runtime behavior.

## Process model

`lazy-observe server` is the public process and Fiber gateway. In all-in-one mode it starts four verified release executables, one at a time, and waits for each `/health` endpoint before continuing:

| Child | Loopback address | Role | Persistent path |
| --- | --- | --- | --- |
| `victoria-metrics-prod` | `127.0.0.1:18428` | Metrics storage and query | `data/storage/metrics` |
| `victoria-logs-prod` | `127.0.0.1:19428` | Logs and raw error events | `data/storage/logs` |
| `victoria-traces-prod` | `127.0.0.1:20428` | Trace storage and Jaeger-compatible query | `data/storage/traces` |
| `vmagent-prod` | `127.0.0.1:22428` | Prometheus exporter scraping and remote write | Queue under `data/storage/scrape` |

Release builds compress and embed the four platform-specific executables. On
first use the gateway validates their manifest and SHA-256 values, extracts them
under `data_dir/bin`, and executes only those verified files; `storage_bin_dir`
remains a development override. The supervisor owns each child lifecycle,
prefixes its output, reloads vmagent after scrape configuration changes, and
restarts an unexpected exit with equal-jitter exponential backoff capped by
`process.restart_max`. During recovery `/livez` remains healthy while
`/healthz` and `/readyz` name the restarting component. A healthy restart resets
that component's retry index. Shutdown first disables every restart loop, then
stops vmagent before storage processes so pending remote writes can drain, and
finally enforces the configured timeout.

Standalone mode never starts or controls the three external storage services.
It starts—and therefore supervises and restarts—vmagent only when
`storage.metrics.ingest_url` is non-empty. Alert evaluation always runs inside
the lazy-observe application process.

Both topologies construct the same `storage.SignalBackend`. The gateway only
depends on that interface for metrics query/write bases, logs/traces bases,
health checks, and tenant headers. Embedded mode supplies the
managed loopback addresses; standalone supplies the configured external
addresses. HTTP handlers do not keep a second URL map or a standalone-specific
code path.

The production web application is embedded in the same release binary and served by the gateway with SPA fallback. During source development Vite can instead serve it on port 5173 and proxy `/api` to the gateway.

## Data flow

### Ingest

```text
project API token -> gateway authentication -> project lookup
    |                    |                    |
    |                    |                    +-> project-scoped metadata/blob keys
    |                    +-> strip untrusted tenant/filter controls
    +-> OTLP or platform event
             | metrics       -> inject project_id -> VictoriaMetrics
             | logs          -> tenant headers   -> VictoriaLogs
             | traces        -> tenant headers   -> VictoriaTraces
             | errors        -> durable metadata Inbox
             |                    +-> worker -> VLogs + fingerprinted Issue row
             | replay/maps   -> blob + metadata index
             + profiles      -> gzip pprof blob + metadata index
```

The public signal endpoints are OTLP/HTTP `/v1/metrics`, `/v1/logs`, and `/v1/traces`. Error events, Vitals, replay segments, source maps, and profiles use platform endpoints. The gateway body limit is 52 MiB. A successful error-event response means the complete batch is durably present in the metadata Inbox; it does not mean VictoriaLogs indexing and Issue derivation have already completed. Capacity exhaustion rejects new work without evicting accepted entries.

vmagent reads generated scrape configuration, scrapes exporter endpoints, and remote-writes metrics. The in-process alert evaluator reads enabled rules from metadata, elects one candidate per `(project_id, signal, rule_id)` using rendezvous hashing, and must acquire a database lease with a monotonic fencing epoch before committing. It evaluates MetricsQL/PromQL through the project-filtered metrics boundary and LogsQL through VictoriaLogs `stats_query` with trusted tenant headers. State, user-visible alert events, and notification Outbox rows commit atomically; dispatch workers retry durable at-least-once deliveries with stable idempotency keys.

Metrics reads and writes may use different external addresses. OTLP metrics,
Prometheus remote-write, and Web Vitals use `storage.metrics.ingest_url`; queries
use `storage.metrics.query_url`. Remote-write 1.0 bodies are decoded and every
client-supplied `project_id` label is replaced before the request is re-encoded.
The gateway emits the canonical Snappy/protobuf content headers and remote-write
version `0.1.0`, so project integrity does not depend on VictoriaMetrics'
`extra_label` extension. Web Vitals use VictoriaMetrics' Prometheus text-import
API.

### Query

UI sessions use an HTTP-only session cookie. MCP clients, scripts, and CLIs use a user API token plus `X-LO-Project`. Project API tokens are ingest-only and every query route rejects them with `403 ingest_only_token` (ADR 0009); user tokens cannot ingest telemetry. Before a query reaches storage, the gateway resolves its project and applies the same isolation boundary as ingest:

- Metrics queries enforce VictoriaMetrics `extra_filters[]={project_id="<slug>"}`.
- Metrics autocomplete uses the same isolated label-name and label-value APIs,
  so switching projects cannot reuse another project's storage suggestions;
  PromQL prettification is an authenticated parser-only route and never reads
  series data.
- LogsQL requests receive trusted VictoriaLogs tenant headers.
- Jaeger-compatible trace requests receive trusted VictoriaTraces tenant headers.
- Issues, replay metadata, source maps, profiles, alert data, and scrape targets are filtered by project-owned metadata.

### Isolation enforcement

VictoriaMetrics single-node has no native tenant boundary. The gateway overwrites the incoming `project_id` label on writes and removes client-supplied `extra_filters`, `extra_filters[]`, and `extra_label` before adding its trusted `extra_filters[]` filter. It rewrites Prometheus remote-write 1.0 protobuf labels directly.

VictoriaLogs and VictoriaTraces use their native `AccountID`/`ProjectID` headers. Incoming tenant headers are removed or overwritten. Their loopback endpoints are implementation details and must not be exposed publicly.

## Storage boundaries

| Store | Owns | Does not own |
| --- | --- | --- |
| SQLite or PostgreSQL | Users, sessions, projects, tokens, rules, silences, channels, inhibition, alert events, Issues, Issue lifecycle facts, bounded pending error payloads and receipts, scrape targets, replay/source-map/profile indexes | Finalized raw signal streams and blob bodies |
| Local blob store or S3 | Replay segments, source maps, gzip pprof payloads | Relational indexes |
| VictoriaMetrics | Metrics | Logs, traces, platform metadata and alert state |
| VictoriaLogs | OTLP logs and raw structured error events | Issue aggregate state |
| VictoriaTraces | OTLP traces | Application metadata |

SQLite is the zero-configuration default at `data/meta/lazy-observe.db`. It uses the pure-Go `modernc.org/sqlite` driver, WAL, foreign keys, a five-second busy timeout, and one open connection. PostgreSQL uses pgx. Before the first supported release, both dialects create the current schema from one embedded `001_baseline.sql`; the single `schema_version` row identifies that baseline and is not a supported upgrade chain.

Local blob keys are rooted under the configured data directory and partitioned by project. S3 uses the same logical keys; a custom endpoint enables path-style requests for S3-compatible services.

## Security model

### API tokens and sessions

- The first boot creates `admin` with a random password written to
  `<data_dir>/initial-admin-password` (mode 0600, logged only as a path) unless
  `security.admin_password_file` supplies one; a generated password must be
  replaced at the first sign-in (`must_change_password`), a deployer-provided one
  is kept as given.
- The first boot also creates the `default` project and a random `lo_...` project API token, logged once.
- Project API tokens authenticate telemetry ingest only; they are embedded in browser pages and SDK configuration and never authorize reads (ADR 0009). Admins create, list, and revoke them through `/api/projects/:id/tokens`. SDKs encode the project and token in a DSN for configuration, but send the token only through `Authorization: Bearer <token>`.
- User API tokens use the `lou_...` prefix and authenticate API calls through `Authorization: Bearer <token>` with the issuing user's current RBAC role. They can select a query project with `X-LO-Project`, but cannot ingest telemetry. Users create, list, and revoke their own tokens through `/api/auth/tokens` or Settings; the secret is returned only on creation.
- Login creates an opaque server-side session and returns its token in an HTTP-only,
  `SameSite=Lax` cookie with a seven-day expiry. Production wiring explicitly chooses
  either the metadata-backed or Redis-backed account session adapter. Session lists
  expose a backend-neutral opaque revocation reference, never the authentication token.
- Session authentication resolves the current User from metadata before applying RBAC.
  A role change or User deletion therefore takes effect on an existing Redis session.
- When CSRF protection is enabled, session-authenticated mutations require a matching
  double-submit token. The session and CSRF cookies can be marked `Secure` independently
  of TLS termination location.
- Project-token authentication is cached and invalidated with a metadata revision when tokens change.

### Login hardening

The following controls are implemented:

- Passwords are stored as salted Argon2id hashes and compared in constant time. An
  unknown username still performs equivalent Argon2id work; this complements the
  random delay rather than representing a synthetic account.
- Missing users, incorrect passwords, and malformed credential requests return the
  same `401 invalid_credentials` status and body. Credential failures wait for a
  cryptographically random 0.5–1 second before responding.
- Every login attempt consumes a fixed-window source-IP bucket. A syntactically valid
  username also consumes a second bucket keyed by the SHA-256 hash of its normalized
  value. Each bucket permits ten attempts per minute, so changing source IPs does not
  bypass the per-username bound.
- A single application replica keeps the counters in process. Deployments with
  multiple Gateway instances use the Redis limiter, whose counter increment and
  expiry are atomic and shared by all instances.
- Exhausted buckets return `429 rate_limited`. Metadata, session, or limiter failures
  return `503 service_unavailable` instead of being disguised as invalid credentials;
  rate-limit and lockout responses include `Retry-After`.
- Five consecutive credential failures temporarily lock the normalized account key for
  15 minutes. The gate is process-local in zero-configuration mode and shared through
  Redis in a multi-replica deployment.
- Login removes a newly created session if the following metadata update fails. Password
  changes return `503 service_unavailable` when the password commit succeeds but other
  sessions cannot be revoked; this cross-store outcome is observable and is not reported
  as an atomic rollback.
- Successful login, invalid credentials, rate limiting, service failure, and logout
  are written to the management audit trail without recording passwords.
- The web login page maps `401`, `429`, server, and network failures to stable localized
  messages and does not display raw backend errors.

The following topics are deliberately recorded for later design and are not currently
implemented: MFA or Passkeys, progressive backoff beyond the fixed temporary lockout,
CAPTCHA, login-security metrics and alerts, sliding session renewal, and durable
cross-store compensation. No decision about these deferred controls is implied here.

### RBAC

Global user roles are `admin` and `user`, with explicit per-project authorization via `project_members(project_id, user_id, role)` (`member` or `viewer`) ([ADR 0018](adr/0018-project-scoped-access-control.md)):

- **Global `admin`:** Administers instance-wide settings, users, audit logs, projects, project API tokens, source-map upload tokens, and `project_members` grants, and holds implicit access to every project (including `default` and the protected self-monitoring project `lazy-observe`) without appearing in `project_members`.
- **Global `user` & explicit `project_members`:** Carries no default project visibility (no `all_users` switch). Every project—including `default` and `lazy-observe`—is accessible only when a global `admin` explicitly grants `member` (alert rule, issue, scrape target, and manual AI trigger writes) or `viewer` (project read-only) in `project_members`. Missing projects return `404 project_not_found`, and unauthorized existing projects return `403 project_forbidden` (never `401`); `GET /api/system/info` stays readable for any signed-in user regardless of project membership.
- **`lou_` user API tokens & fail-closed `project_scope`:** `lou_` tokens use either `project_scope: "all_accessible"` (default) or `selected_projects` bound to `user_api_token_projects`. Effective authorization on every request is the intersection of the issuing user's current accessible projects and the bound project subset, evaluated under the user's effective per-project role (`admin`, `member`, or `viewer`). `selected_projects` is immutable after creation, fails closed to zero accessible projects if all bound projects are deleted, and is rejected (`403 project_forbidden`) on instance-wide admin endpoints even when owned by a global `admin`. Project API tokens (`lo_`) remain ingest-only ([ADR 0009](adr/0009-three-token-capability-separation.md)), so every read route including `/mcp` and `/api/system/info` answers them with `403` and `code: ingest_only_token`. Reads use a session cookie or a `lou_` user API token plus the `X-LO-Project` header.
- **Notification channels (pending `#425`):** Notification channels remain instance-wide shared resources with `admin`-only create/update/delete/test restrictions (`GET /api/channels` requires global `admin` or effective `member` role on `X-LO-Project` for non-admin/scoped credentials) until companion Issue `#425` moves them to project scope and enables project `member` self-service management and testing.

This is a single-team system with projects as data partitions, not an application-level multi-tenant control plane. Strong tenant separation between unrelated organizations should use separate instances.

### Browser privacy

Session Replay masks all input values and blocks `[data-lo-block]` subtrees by default. Cross-origin trace header injection is limited to an explicit allowlist. These defaults reduce exposure but do not replace an application-specific privacy review.

Setting both `security.tls_cert` and `security.tls_key` enables native gateway TLS with a minimum of TLS 1.2. A trusted reverse proxy may terminate TLS instead; leave both fields empty in that topology.

## Web exploration modules

The [Logs exploration workspace](adr/0007-headless-logs-exploration-workspace.md) is a headless TypeScript module behind one state-machine interface: callers can read a snapshot, subscribe, send typed events, and dispose it. It owns Project-scoped draft and executed LogsQL intent, URL normalization, Historical execution identities and independent result slots, refresh/cancel rules, and the Live connection/retry/deduplication/bounded-row lifecycle. It has no React, React Query, Router, or browser-global dependency.

The Logs React adapter executes finite query plans through React Query, connects Router location replacement and VictoriaLogs tail streams, and returns every asynchronous result with its workspace identity. `LogsPage` owns rendering, pure visual preferences, metadata autocomplete, drawers, and file saving; scrolling away from the Live viewport changes only visual following and never pauses the network stream.

## Extension points and current limits

- **Standalone:** implemented through `storage.SignalBackend` for external VictoriaMetrics queries and optional writes, VictoriaLogs, and VictoriaTraces. Signal storage is fixed to the Victoria family ([ADR 0012](adr/0012-signal-storage-is-victoria-only.md)): Loki/LogQL and Tempo/TraceQL adapters are out of scope, and the legacy `storage.metrics.kind` knob and `kind: prometheus` PromQL AST path have been removed while preserving protocol-level PromQL/MetricsQL and remote-write 1.0 compatibility.
- **PostgreSQL:** implemented as an optional metadata backend and required for multi-replica metadata and alert-engine coordination. Durable error Inbox claims, rule membership, leases, fencing, state, and notification Outbox correctness live in PostgreSQL. Redis supplies shared sessions and rate limits.
- **S3:** implemented for replay, source-map, and profile blobs. Metadata remains SQLite or PostgreSQL.
- **MCP:** `/mcp` exposes project-scoped read-only observability tools over HTTP, including bounded Replay metadata; `lazy-observe mcp --dsn ...` provides a stdio proxy for MCP clients. Raw Replay events and URL queries are not exposed.
- **HA:** implemented for standalone application replicas through one shared writable PostgreSQL, Redis, S3, and external signal clusters. Each application replica hosts an alert-engine candidate, but rendezvous ownership plus a fenced database lease permits only one current owner to commit each rule. External dependencies and persistent volumes remain operator responsibilities.
- **AI:** an optional provider-neutral chat client supports OpenAI, Anthropic, and native Ollama protocols. Implemented features include connectivity checks, natural-language MetricsQL/LogsQL generation, bounded query execution and explanation, asynchronous new-Issue analysis, and project-scoped GenAI token/cost/call aggregation. AI remains disabled by default and outside mandatory ingest/query paths.
- **Release and performance gates:** release builds cover Linux on amd64/arm64 with CGO disabled. Local mise gates validate embedded payloads and zero-configuration startup, query P95, Go SDK middleware overhead, and real multi-replica scaling. GitHub Actions workflows consume the same entry points on GitHub-hosted runners; CI runs only the jobs whose surface a change touches, and CI, performance, and release runs are reported independently.

See [Deployment](../../docs/deployment.md) for concrete configuration and operational boundaries.
