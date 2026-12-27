# Contributing to lazy-observe

Thanks for helping. The project is a public preview (`v0.x`), and changes should preserve its single-binary direction, explicit SDK instrumentation, project isolation, and cross-platform pure-Go build.

## Before you start

Read [AGENTS.md](AGENTS.md) and the project documentation under [docs/](docs/index.md) before making changes.

Hard constraints:

- Go module directives target `1.26.11` in `go.mod` and `1.26.0` in `sdk/go/go.mod`, built with the pinned Go `1.27.5` toolchain in `mise.toml`.
- `CGO_ENABLED=0` for Linux on `amd64` and `arm64`.
- Node.js 26 (LTS, pinned in `mise.toml`) and pnpm (pinned in `mise.toml`) for CI-equivalent web and SDK work.
- No AGPL or GPL dependencies. Production Go dependencies must use Apache-2.0, MIT, or BSD-2/3-Clause licenses (`scripts/check-go-licenses.sh`). Production JavaScript dependencies may also use ISC, 0BSD, or Unlicense (`scripts/check-js-licenses.sh`).
- PoCs are local-only scratch code under `poc/<topic>/` (git-ignored, never committed); record durable design findings in the relevant issue or PR. Production code belongs under `cmd/` and `internal/`; client SDKs belong under `sdk/{go,node,browser,python}`.

## Development setup

Install mise 2026.10.13 or newer, `curl`, `tar`, and either `sha256sum` or `shasum`. Then:

```sh
mise install
mise run build
mise run storage-bins
mise run test
mise run sdk-go
mise run web
```

`mise run storage-bins` downloads checksum-pinned VictoriaMetrics, VictoriaLogs, VictoriaTraces, and `vmagent` releases into `.cache/storage-bin`.

## mise tasks

| Target | What it runs |
| --- | --- |
| `mise run ent-generate` | Regenerate the tracked Ent client in `internal/db/ent` from `internal/db/schema`; commit the result |
| `mise run build` | Build the web UI and a pure-Go development gateway; the binary step honors `GOOS`, `GOARCH`, and `BINARY` |
| `mise run dist` | Build the current-platform release binary with embedded web and storage assets |
| `mise run dist-cross` | Build embedded release binaries for Linux on `amd64` and `arm64` |
| `mise run fmt-check` | Verify tracked non-generated Go files use `golines -m 120 --chain-split-dots` |
| `mise run mod-tidy-check` / `mise run sdk-go` | Verify the root module and the separate `sdk/go` module manifests need no `go mod tidy` changes |
| `mise run test` | Run `CGO_ENABLED=0 go test ./...` |
| `mise run vet` | Run `CGO_ENABLED=0 go vet ./...` |
| `mise run lint` | Run `alert-lease-clock-check` (verifies alert lease and membership queries read the database clock via `alertClockSQL`) and mise-managed `golangci-lint` (version pinned in `mise.toml`) |
| `mise run test-meta-pg` | Run metadata tests against the embedded PostgreSQL baseline |
| `mise run migration-check` | Validate the paired SQLite and PostgreSQL single baselines |
| `mise run ent-generate-check` | Regenerate Ent and prove the tracked `internal/db/ent` has no drift or untracked files. It also verifies atomic deterministic generation, no automatic migration packages, and no root-module manifest drift |
| `mise run license-check` | Check the production Go package graphs against the Apache-2.0/MIT/BSD allowlist for `./cmd/lazy-observe` (`linux/amd64` and `linux/arm64`) and `sdk/go` |
| `mise run vulncheck` | Run pinned `govulncheck` over the server module and `sdk/go`; fails on reachable known vulnerabilities |
| `mise run storage-bins` | Download and verify the four platform storage binaries |
| `mise run storage-bin-vulns` | Trivy-scan the pinned upstream Victoria binaries (`linux-amd64` and `linux-arm64`) via `scripts/check-storage-bin-vulns.sh`. Upstream CVEs emit warnings only; scanner or integrity errors fail |
| `mise run e2e` | Run the core Gateway and supervisor recovery checks with global AI disabled |
| `mise run e2e-restart` | Verify graceful and forced restarts with the same data directory |
| `mise run e2e-issue-ai` | Exercise durable analysis with the embedded agent, real Victoria storage, a local fake provider and a webhook |
| `mise run e2e-ha` | Run the multi-replica HA gate locally with real signal clusters, S3, and fenced alert ownership (Docker required). PR CI runs it for server code (`cmd/**`, `internal/**`, `go.mod`, `go.sum`, `sdk/go/**`), HA gate scripts and helpers, `scripts/download-storage-bins.sh`, `bench/performance-gates.json`, the Ent generation chain, and full-run paths. Chart-only changes do not trigger it; see `scripts/ci-changes.sh` for the exact rules |
| `mise run perf-release` | Build and gate both Linux embedded release sizes (`linux-amd64` and `linux-arm64`), then smoke-test the native zero-config artifact |
| `mise run perf-ha` | Gate exact medium-corpus query P95 and capacity-controlled per-replica weak scaling against a validating sink, with real-storage mirrored readback |
| `mise run performance-gates` | Run the release, query, and HA scaling gates sequentially |
| `mise run web` | Frozen pnpm install, Oxlint (`pnpm lint`), Vitest (`pnpm test`), typecheck and Vite build (`pnpm build`), Playwright mock E2E (`pnpm test:e2e`), and `scripts/check-js-licenses.sh web` |
| `mise run web-e2e-real` | Build the gateway with embedded web UI, start a real temporary instance, and run the real-backend Playwright E2E suite (`web/e2e-real`) |
| `mise run sdk-go` / `sdk-node` / `sdk-browser` / `sdk-python` / `sdk-dotnet` | Build and test one client SDK under `sdk/` (frozen installs for JS packages). `sdk-python` uses uv with no pip or system Python, and `sdk/python/pyproject.toml` sets `[tool.uv] exclude-newer = "7 days"` to match `scripts/release-age.env`. Set `LO_SDK_PYTHON_VERSION` (default `3.13`, for example `3.15t`) to pick the interpreter, and use `mise run sdk-python-release` to build PyPI artifacts with `uv build`. The CI matrix runs Python `3.9`, `3.13`, `3.15`, `3.15t`, and a non-blocking `3.16` pre-release |
| `mise run docs-build` | Build the bilingual Zensical documentation site into `site/` (English) and `site/zh/` (Simplified Chinese) using uv-managed Python |
| `mise run docs-serve` | Serve the Zensical documentation site locally (`LO_DOCS_LANG=zh` for Simplified Chinese) |
| `mise run design-lint` | Lint the root `DESIGN.md` with `designmd lint DESIGN.md` (token references, section order, and contrast) |
| `mise run helm-lint` / `mise run helm-template-test` | Lint the Helm chart and check its key-material and image-digest guards |
| `mise run workflow-check` | Run static and unit checks for workflows and release scripts: `scripts/check-github-workflows.sh`, `scripts/check-pipefail-pipelines.sh` (opt out with `# pipefail-ok: <reason>`), `scripts/ci-setup-mise-test.sh`, `scripts/merge-oci-layouts-test.sh`, `scripts/download-storage-bins-test.sh`, `scripts/check-e2e-contract.sh`, and `scripts/ci-changes-test.sh` |
| `mise run ci-changes-test` | Test that the CI change detector falls back to a full run for CI, toolchain, unclassified paths, and missing base |

When a test command changes, update `mise.toml` in the same change; mise tasks are CI entry points.

## Test layers

### Unit and package tests

```sh
mise run fmt-check
mise run mod-tidy-check
mise run test
mise run vet
mise run lint
mise run sdk-go
mise run sdk-node
mise run sdk-browser
mise run sdk-python
mise run sdk-dotnet
mise run web
```

Go tests run without CGO. Browser and Node SDK package tests use Vitest; the Python SDK uses pytest. The .NET task uses SDK 11.0.100 to test core and ASP.NET Core on .NET 10 and 11 and Fuju on .NET 11, then packs all three libraries. The .NET 10 tests are self-contained. Web contract and route tests use Vitest as well, and `mise run web` also runs Oxlint (`web/.oxlintrc.json`), typecheck and Vite build, Playwright mock E2E, and `scripts/check-js-licenses.sh web`. Browser and Node SDK packages build with tsdown.

### Storage E2E

```sh
mise run e2e
```

This starts real pinned Victoria components. The root orchestrator supplies the explicit `LO_E2E_*` paths to each fixture; normally contributors should not set them manually.

`mise run e2e-ha` is the multi-replica HA functional gate (clustering, shared state, S3, probes, shutdown). Pull request CI runs it as the `HA E2E (multi-replica)` job whenever server code or the gate's inputs change, so a local run is optional; run it before pushing when you want the result early. It requires a working Docker daemon. Exit 77 means the prerequisite was absent and must be reported as `SKIP`, never PASS.

### Real-backend web E2E

```sh
mise run web-e2e-real
```

This builds the gateway with the embedded web UI, prepares the pinned Victoria storage binaries, and starts a temporary `lazy-observe` instance with an isolated SQLite data directory, free ports below 30000, and an auto-generated bootstrap admin password. It then runs `web/e2e-real` (`pnpm test:e2e:real`) in Chromium without `VITE_MOCK=1`. The existing mock Playwright suite (`cd web && pnpm test:e2e`) stays unchanged. This suite does not run in per-PR CI; `.github/workflows/web-e2e-real.yml` runs it on a daily schedule on `main` and on manual dispatch, uploading the Playwright report, traces/screenshots, and redacted server log when a run fails.

### SDK journeys

```sh
mise run sdk-journeys
```

This builds the gateway with the embedded web UI and starts a real platform with a temporary data directory, free ports, and a known admin password provided via `security.admin_password_file` (so no forced password change occurs). It reads the `default` project ingest token from the bootstrap log and runs the Go, Node, Python, Browser, and .NET SDK journeys (`sdk/*/e2e.sh`) in that order. A missing toolchain is an error, never a skip. `LO_SDK_JOURNEYS_ONLY=go,browser` (comma or space separated) runs a subset. To run only the .NET journey, use `LO_SDK_JOURNEYS_ONLY=dotnet mise run sdk-journeys`. The Browser journey installs Chromium with `playwright install` and adds `--with-deps` only when root or passwordless sudo is available. Pull request CI runs it as the `SDK journeys` job when SDK, server, or web code changes, passing `sdk_journeys_only` from `scripts/ci-changes.sh` as `LO_SDK_JOURNEYS_ONLY`.

SDK journey scope: `sdk/go/**` runs Go and Browser (the Browser journey builds and runs the Go Fiber example), `sdk/node/**` runs Node and Browser (it runs the Node Express example), `sdk/python/**` runs Python, `sdk/dotnet/**` runs .NET, and `sdk/browser/**`, `web/**`, and `scripts/e2e-web-self-monitoring.mjs` run Browser. Mixed changes take the union. Any other path that triggers SDK journeys (server code, Go dependencies, `scripts/sdk-journeys.sh`, `scripts/download-storage-bins.sh`, `scripts/prepare-web-assets.sh`, shared `sdk/` files, CI, and unclassified paths) runs all five.

The platform and each journey run in their own process group. Interrupting `scripts/sdk-journeys.sh` (`SIGTERM`, `SIGINT`, `SIGHUP`) sends `SIGTERM` to those groups and `SIGKILL` after a timeout, leaving no example process, port, or temporary directory behind. The gateway port is picked from `14000` to `14999`, below the Linux ephemeral port range.

### Release and performance gates

```sh
mise run perf-release
mise run perf-ha
# Or run all gates sequentially:
mise run performance-gates
```

Run the relevant performance task when release packaging, SDK hot paths, queries, or platform capacity scaling change. `mise run e2e-ha` alone does not execute the controlled performance fixture and is not a substitute for `perf-ha` or `performance-gates`. The HA performance gate requires Docker and uses the same exit-77 `SKIP` contract as the HA E2E gate.

### What CI runs when

CI runs on GitHub-hosted runners. A `changes` job classifies the diff, each business job runs only when its paths change, and a final `ci-ok` job aggregates the results; `ci-ok` is the only required check. Skipped jobs count as passing, so a plain documentation change finishes without running any business job.

| Changed paths | Jobs that run |
| --- | --- |
| `*.md` (except `docs/**`, `DESIGN.md`, and `web/THIRD_PARTY_LICENSES.md`), `LICENSE`, `NOTICE`, `.air.toml`, `.github/ISSUE_TEMPLATE/**`, and local agent/tooling metadata (see `scripts/ci-changes.sh`) | None (`ci-ok` passes directly) |
| `docs/**` | `docs` (Zensical bilingual docs build; `docs/pyproject.toml` also triggers `go` via `*pyproject.toml`) |
| `DESIGN.md` | `design` (`mise run design-lint`) |
| `web/THIRD_PARTY_LICENSES.md` | `web` |
| `sdk/node/**`, `sdk/python/**`, `sdk/dotnet/**` | The matching SDK job, plus SDK journeys limited to the languages in the "SDK journey scope" list above |
| `sdk/browser/**` | Browser SDK job, `web`, embedded-UI `build`, and the Browser SDK journey (the embedded web UI bundles `sdk/browser`) |
| `sdk/go/**` | Go SDK job plus gateway Go checks, build, E2E, restart, and HA E2E (the server links `sdk/go` through `replace`), plus Go and Browser SDK journeys |
| `web/**` | `web`, embedded-UI `build`, and the Browser SDK journey |
| `scripts/e2e-web-self-monitoring.mjs` | Go checks and the Browser SDK journey |
| Other `sdk/**` files (`sdk/scripts/**` and shared root files) | Every SDK job and every SDK journey (`sdk/scripts/**` also triggers `go`) |
| `*pnpm-workspace.yaml`, `*pnpm-lock.yaml`, `*pyproject.toml`, `*.sh` | Adds `go` (`workflow-check` validates the 7-day release age and `pipefail` rules) on top of the file's normal group |
| `cmd/**` except `cmd/perf-gate/**`, `internal/**`, `go.mod`, `go.sum`, `scripts/sdk-journeys.sh`, `scripts/prepare-web-assets.sh`, `scripts/download-storage-bins.sh` | Adds all five SDK journeys |
| `cmd/perf-gate/**` | Same as `cmd/**` minus SDK journeys (the performance gate is not part of the platform binary) |
| `internal/db/**`, `internal/meta/**`, `internal/embeddedpg/**`, `entc.mod`, `entc.sum`, `tools/entgen/**`, `scripts/generate-ent.sh` | Go checks, build, E2E, restart, HA E2E, PostgreSQL metadata tests, and all five SDK journeys |
| `cmd/**`, `internal/**` | Go checks, build, E2E, restart, and HA E2E |
| `go.mod`, `go.sum` | Same as above plus PostgreSQL metadata tests and the packaging chain |
| `scripts/e2e-multi-replica.sh` and its helpers (`scripts/e2e-{path-router,otlp-payload,otlp-sink}/**`), `scripts/lib/uv-python.sh`, `bench/performance-gates.json`, `scripts/download-storage-bins.sh` | Adds HA E2E |
| `scripts/e2e.sh`, `scripts/e2e-restart.sh`, and other single-replica `scripts/e2e*` scripts | Go checks, E2E, and restart |
| Packaging chain (`Dockerfile`, `.dockerignore`, `.goreleaser.yaml`, `go.mod`, `go.sum`, `mise.toml`, `internal/embed/**`, `scripts/download-storage-bins.sh`, `scripts/prepare-embedded-storage.sh`, `scripts/prepare-web-assets.sh`, `scripts/check-embedded-artifact.sh`, `scripts/lib/uv-python.sh`, `scripts/check-container-smoke.sh`) | Zero-config artifact smoke plus native `arm64` build and smoke |
| `scripts/install-trivy.sh` | Adds the `trivy-pin` job (downloads Trivy and checks its sha256 on `amd64` and `arm64`; no GitHub API, no token) on top of the groups above |
| `.golangci.yml`, `scripts/check-{js,python}-licenses.sh`, `scripts/web-third-party-licenses.sh` | Go checks plus the matching target jobs (Go SDK for `.golangci.yml`; `web`, Node SDK, and Browser SDK for `check-js-licenses.sh`; `web` for `web-third-party-licenses.sh`; Python SDK for `check-python-licenses.sh`) |
| `.github/renovate.json`, `.trivyignore.yaml` | Go checks only (`workflow-check` validates them) |
| `deploy/**`, `config.example.yaml`, `.gitignore`, and other `tools/**`, `bench/**`, and `scripts/**` files | Go checks only |
| `.github/**` (except `ISSUE_TEMPLATE/**` and `renovate.json`), `mise.toml`, `scripts/ci-*`, `scripts/mise-release.env`, `Dockerfile*`, unclassified paths | Everything |

| Trigger | Workflow | Scope |
| --- | --- | --- |
| Pull request, push to `main` or `integration/**` | `ci.yml` | Change-scoped jobs above, aggregated by `ci-ok` |
| Push to `main` touching `docs/**` or `.github/workflows/docs.yml`, or manual dispatch | `docs.yml` | Builds and deploys the bilingual Zensical documentation site to GitHub Pages |
| `v*` tag or manual release dispatch | `release.yml` | Runs `amd64`/`arm64` container smoke, a Trivy image scan, a Trivy scan of the embedded Victoria binaries (`mise run storage-bin-vulns`), and the performance gates before building archives. Fixable `CRITICAL` or `HIGH` findings fail the image scan. Findings in the embedded upstream binaries only warn (upstream binaries are embedded as released and never rebuilt), and that scan fails only on scanner or integrity errors (Trivy error, not analyzing exactly four Go binaries, or report and exit-code mismatch) |
| `sdk/go/v*`, `sdk-node-v*`, `sdk-browser-v*`, `sdk-python-v*`, or `sdk-dotnet-v*` tag, or manual dry-run dispatch | `sdk-release.yml` | Verifies and publishes the matching SDK (Go module proxy warm-up, npm, PyPI, or NuGet trusted publishing). Manual dispatch runs a dry run without publishing |
| Manual dispatch, weekly schedule on `main` | `bench.yml` | Runs ingest, release, query, and HA performance gates on demand and weekly |
| Manual dispatch, daily schedule on `main` | `web-e2e-real.yml` | Runs `mise run web-e2e-real` against a real temporary server with embedded web assets, uploading Playwright report, traces, and redacted server log on failure |

Performance gates are noisy on shared runners, so they run only on manual dispatch, on the weekly `bench.yml` schedule, and before a release. The PR job runs only the functional HA assertions of `e2e-ha`, never `perf-ha`. Run performance gates locally when your change is performance-sensitive.

The embedded-binary scan never blocks a release because of an upstream CVE. Findings appear as `::warning::` annotations and in the job step summary, and upstream releases determine when they clear. The scan does not check whether pins are outdated. Dependency upgrades, including hand-pinned components (Victoria, Trivy, the mise bootstrap, and E2E images), come from Renovate (`.github/renovate.json`). Renovate waits 7 days after publication (`scripts/release-age.env`), except for registries without timestamps. Before tagging a release, check Renovate’s [Dependency Dashboard](https://github.com/eimsound/lazy-observe/issues?q=is%3Aissue+is%3Aopen+%22Dependency+Dashboard%22+in%3Atitle) and open pull requests for pending upgrades to hand-pinned components. If the dashboard is missing or reports lookup errors, check the [Mend job logs](https://developer.mend.io/github/eimsound/lazy-observe). When bumping a pin manually, update the version and every sha256 line together, including the trailing `# <tag>` marker Renovate uses to sync digests. Trivy has no marker: Renovate bumps only `trivy_version`, and maintainers fill in the two sha256 values from the release's `*_checksums.txt`. Renovate does not run `gh release verify`, so review the diff of the first pin PR and the first Actions PR manually.

### PostgreSQL dialect tests

```sh
mise run test-meta-pg
```

The test uses embedded PostgreSQL and may download and start a local test server. CI runs this dialect separately. Tests that need an already running full gateway may use the explicit `LO_E2E_*` variables documented in the relevant test or script; do not make network-dependent E2E behavior implicit in unit tests.

## Metadata baseline

Before GA (`v1.0`), the project does not maintain a database upgrade chain. Schema changes update the complete baseline in both directories:

```text
internal/meta/migrations/001_baseline.sql
internal/meta/migrations/postgres/001_baseline.sql
```

Keep the complete logical schema aligned across SQLite and PostgreSQL. Baseline creation and its single marker row run in one transaction. Existing development databases are disposable and must be recreated after incompatible changes. Before GA (`v1.0`), a new ADR must freeze this baseline and define append-only upgrades. Update the Ent schema in `internal/db/schema`, run `mise run ent-generate`, commit the regenerated `internal/db/ent` tree with the schema change, then run both dialect tests. The tree is generated code tracked in git: do not edit or reformat it by hand.

Runtime code does not include Ent automatic migration. Ent code generation uses the isolated `entc.mod` manifest so Atlas tooling cannot modify the production `go.mod`; generated `migrate` and `enttest` packages are removed deliberately. The tracked client in `internal/db/ent` is not regenerated by other mise tasks. Run `mise run ent-generate-check` after schema or generator changes (CI runs it too) to prove the committed client matches the schema and generation is atomic and deterministic.

Run `mise run migration-check` before committing a schema change. It verifies that each dialect contains exactly one `001_baseline.sql` and that their filenames match. Run `mise run license-check` after dependency changes; it checks Linux on `amd64` and `arm64` and rejects production packages outside the allowed license set.

## Commit and pull request style

Commit messages use one of the repository's allowed change prefixes followed by a concise Chinese description:

```text
fix|feat|docs|chore: 中文简述
```

Examples are `fix: 修复回放项目隔离`、`feat: 增加集群性能门禁`、`docs: 更新部署指南` and `chore: 迁移构建任务到 mise`. Keep each commit scoped to one reviewable feature point or milestone.

Before opening a GitHub pull request:

- Run the relevant mise tasks and report the exact commands and real results.
- Add or update tests for behavior changes.
- Update documentation and `config.example.yaml` when public behavior changes.
- Check new dependency licenses.
- Preserve unrelated work in a dirty worktree.
- Run `mise run workflow-check` when workflows or shell scripts change, then report the pull request's `ci-ok` result separately from local results.

Use the pull request template; do not mark a check as complete unless you ran it.

Protocol changes between the gateway and the SDKs update [docs/version-matrix.md](docs/version-matrix.md) in the same pull request.

## .NET preview release

1. Configure NuGet trusted publishing for `eimsound/lazy-observe`, workflow `.github/workflows/sdk-release.yml`, environment `nuget`. Allow branch `main` and tags matching `sdk-dotnet-v*` in that GitHub environment. Set its non-secret variable `NUGET_USER` to the individual NuGet username. Verify it in the environment settings. The workflow uses GitHub OIDC via `NuGet/login` for a short-lived key. Never store a permanent API key or log credentials.
2. With SDK 11.0.100 installed, run `SDK_TAG=sdk-dotnet-v0.1.0-preview.2 mise run --skip-tools sdk-dotnet-release`. This validates the release, tests and packs locally, leaving only three verified `.nupkg` files in `dist/dotnet/package/release`.
3. After merge, manually run **SDK release** on `main` with `tag` set to `sdk-dotnet-v0.1.0-preview.2`. Both the local task and manual run are dry runs.
4. Once the compatibility matrix is updated and CI and the dry run pass on the same commit, push the tag `sdk-dotnet-v0.1.0-preview.2` on that commit. Only the tag push authorizes the workflow to publish after validation. It pushes `LazyObserve.0.1.0-preview.2.nupkg`, `LazyObserve.AspNetCore.0.1.0-preview.2.nupkg`, then `LazyObserve.Fuju.0.1.0-preview.2.nupkg`. Check all three versions on nuget.org before announcing availability.
