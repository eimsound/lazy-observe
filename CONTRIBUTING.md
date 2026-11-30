# Contributing to lazy-observe

Thanks for helping. The project is a public preview (v0.x), and changes should preserve its single-binary direction, explicit SDK instrumentation, project isolation, and cross-platform pure-Go build.

## Before you start

Read [AGENTS.md](AGENTS.md), [requirements](.agents/docs/requirements.md), the [architecture decision records](.agents/docs/adr/), and the [glossary](.agents/docs/GLOSSARY.md).

Hard constraints:

- Go 1.26 with the exact module directive currently at 1.26.11.
- `CGO_ENABLED=0` for Linux on amd64/arm64.
- Node.js 26 (LTS, pinned in `mise.toml`) and pnpm (version pinned in `mise.toml`) for CI-equivalent web/SDK work.
- No AGPL or GPL dependencies. Production Go dependencies must use Apache-2.0, MIT, or BSD-2/3-Clause licenses (`scripts/check-go-licenses.sh`); production JavaScript dependencies may additionally use ISC, 0BSD, or Unlicense, permissive licenses that ship alongside MIT (`scripts/check-js-licenses.sh`).
- PoCs are local-only scratch code under `poc/<topic>/` (git-ignored, never committed); findings worth keeping go into `.agents/docs/research/<topic>.md`. Production code belongs under `cmd/` and `internal/`; client SDKs belong under `sdk/{go,node,browser,python}`.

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

`mise run storage-bins` downloads checksum-pinned VictoriaMetrics, VictoriaLogs, VictoriaTraces, and vmagent releases into `.cache/storage-bin`.

## mise tasks

| Target | What it runs |
| --- | --- |
| `mise run ent-generate` | Regenerate the tracked Ent client in `internal/db/ent` from `internal/db/schema`; commit the result |
| `mise run build` | Build the Web UI and a pure-Go development gateway; the binary step honors `GOOS`, `GOARCH`, and `BINARY` |
| `mise run dist` | Build the current-platform release binary with embedded Web and storage assets |
| `mise run dist-cross` | Build embedded release binaries for Linux on amd64/arm64 |
| `mise run fmt-check` | Verify tracked non-generated Go files use `golines -m 120 --chain-split-dots` |
| `mise run mod-tidy-check` / `mise run sdk-go` | Verify the root module and the separate `sdk/go` module manifests need no `go mod tidy` changes |
| `mise run test` | Run `CGO_ENABLED=0 go test ./...` |
| `mise run vet` | Run `CGO_ENABLED=0 go vet ./...` |
| `mise run lint` | mise-managed golangci-lint (version pinned in `mise.toml`) |
| `mise run test-meta-pg` | Run metadata tests against the embedded PostgreSQL baseline |
| `mise run migration-check` | Validate the paired SQLite/PostgreSQL single baselines |
| `mise run ent-generate-check` | Regenerate Ent and prove the tracked `internal/db/ent` has no drift or untracked files, generation is atomic and deterministic, and automatic migration code and root-module drift stay absent |
| `mise run license-check` | Check the production Go package graphs against the Apache-2.0/MIT/BSD allowlist: `./cmd/lazy-observe` for linux/amd64 and linux/arm64, plus the separate `sdk/go` module |
| `mise run vulncheck` | Run pinned `govulncheck` over the server module and `sdk/go`; fails on reachable known vulnerabilities |
| `mise run storage-bins` | Download and verify the four platform storage binaries |
| `mise run e2e` | Build, download storage, run opt-in Gateway, recovery, and restart E2E |
| `mise run e2e-ha` | Run the multi-replica HA gate locally (real signal clusters, S3, fenced alert ownership); Docker is required. PR CI runs it for server code (`cmd/**`, `internal/**`, `go.mod`, `go.sum`, `sdk/go/**`), the HA gate script and the helpers it compiles, `scripts/download-storage-bins.sh`, and `bench/performance-gates.json`; `scripts/ci-changes.sh` is the authoritative list (it also covers the Ent generation chain and full-run paths such as `.github/**`, `mise.toml`, `Dockerfile*`), and chart-only changes do not trigger it |
| `mise run perf-release` | Gate all four embedded release sizes and smoke-test the native zero-config artifact |
| `mise run perf-ha` | Gate exact medium-corpus query P95 and capacity-controlled per-replica weak scaling against a validating sink, with real-storage mirrored readback |
| `mise run performance-gates` | Run the release, query, and HA scaling gates sequentially |
| `mise run web` | Frozen pnpm install, Node test runner, typecheck, and production build |
| `mise run web-e2e-real` | Build the gateway with embedded Web UI, start a real temporary instance, and run the real-backend Playwright E2E suite (`web/e2e-real`) |
| `mise run sdk-go` / `sdk-node` / `sdk-browser` / `sdk-python` | Build and test one client SDK under `sdk/` (frozen installs for the JS packages). `sdk-python` uses uv (no pip, no system Python; `[tool.uv] exclude-newer = "7 days"` in `sdk/python/pyproject.toml` applies the same 7-day minimum release age as `scripts/release-age.env`, and `mise run sdk-python-release` builds the PyPI artifacts with `uv build`): `LO_SDK_PYTHON_VERSION=3.15t mise run sdk-python` picks the interpreter, default `3.13`; the CI matrix runs `3.9`, `3.13`, `3.15`, `3.15t` and a non-blocking `3.16` pre-release |
| `mise run helm-lint` / `mise run helm-template-test` | Lint the chart and check its key-material and image-digest guards |
| `mise run workflow-check` | Statically validate GitHub Actions workflows, reject shell pipelines that close early under `pipefail` (opt out with `# pipefail-ok: <reason>`), self-test the pinned mise bootstrap, and test the CI change detector's full-run fallbacks |
| `mise run ci-changes-test` | Test that the CI change detector falls back to a full run for CI, toolchain, unclassified paths and missing base |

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
mise run web
```

Go tests run without CGO. Browser and Node SDK package tests use Vitest; the Python SDK uses pytest. Web contract and route tests use Vitest as well, and the Web task also runs Oxlint (`web/.oxlintrc.json`), typecheck and the production build. SDK packages are built with tsdown.

### Storage E2E

```sh
mise run e2e
```

This starts real pinned Victoria components. The root orchestrator supplies the explicit `LO_E2E_*` paths to each fixture; normally contributors should not set them manually.

`mise run e2e-ha` is the multi-replica HA functional gate (clustering, shared
state, S3, probes, shutdown). Pull request CI runs it as the `HA E2E
(multi-replica)` job whenever server code or the gate's inputs change, so a
local run is optional; run it before pushing when you want the result early.
It requires a working Docker daemon. Exit 77 means the prerequisite was absent
and must be reported as `SKIP`, never PASS.

### Real-backend Web E2E

```sh
mise run web-e2e-real
```

This builds the gateway with the embedded Web UI, prepares the pinned Victoria storage binaries, starts a real temporary `lazy-observe` instance with an isolated SQLite data directory, free ports below 30000, and an auto-generated bootstrap admin password, then runs `web/e2e-real` (`pnpm test:e2e:real`) in Chromium without `VITE_MOCK=1`. The existing mock Playwright suite (`cd web && pnpm test:e2e`) stays unchanged.

### SDK journeys

```sh
mise run sdk-journeys
```

This builds the gateway with the embedded Web UI, then starts a real platform with a
temporary data directory, free ports and a known admin password (provided through
`security.admin_password_file`, so no forced password change), reads the default
project's ingest token from the bootstrap log, and runs the Go, Node, Python and
Browser SDK journeys (`sdk/*/e2e.sh`) against it in that order. A missing toolchain
is an error, never a skip. `LO_SDK_JOURNEYS_ONLY=go,browser` (comma or space separated) runs a subset. The
Browser journey installs Chromium with `playwright install` and adds `--with-deps`
only when root or passwordless sudo is available. Pull request CI runs it as the
`SDK journeys` job when SDK, server, or Web code changes, and passes the languages to run
(`sdk_journeys_only` from `scripts/ci-changes.sh`) as `LO_SDK_JOURNEYS_ONLY`.

SDK journey scope: `sdk/go/**` runs Go and Browser (the Browser journey builds and runs the Go Fiber example),
`sdk/node/**` runs Node and Browser (it runs the Node Express example), `sdk/python/**` runs Python,
`sdk/browser/**` and `web/**` run Browser. Mixed changes take the union; any other path that triggers SDK journeys (server code, Go dependencies,
the journey, storage-binary and web-asset scripts, shared `sdk/` files, CI and unclassified paths) runs all four.

The platform and each journey run in their own process group. Interrupting `scripts/sdk-journeys.sh`
(SIGTERM, SIGINT, SIGHUP) sends SIGTERM to those groups and SIGKILL after a timeout, so no example process,
port or temporary directory is left behind. The gateway port is picked from
14000-14999, below the Linux ephemeral port range.

### Release and performance gates

```sh
mise run perf-release
mise run perf-ha
# Or run all gates sequentially:
mise run performance-gates
```

Run the relevant performance task when release packaging, SDK hot paths,
queries, or platform capacity scaling change. `mise run e2e-ha` alone does not execute
the controlled performance fixture and is not a substitute for `perf-ha` or
`performance-gates`. The HA performance gate requires Docker and uses the same
exit-77 `SKIP` contract as the HA E2E gate.

### What CI runs when

CI runs on GitHub-hosted runners. A `changes` job classifies the diff, each
business job runs only when its surface changed, and a final `ci-ok` job
aggregates the results; `ci-ok` is the only required check. Skipped jobs count
as passing, so a documentation-only change finishes without running any
business job.

| Changed paths | Jobs that run |
| --- | --- |
| `*.md`, `docs/**`, `LICENSE`, `.agents/**`, `.claude/**` | None |
| `sdk/node/**`, `sdk/browser/**`, `sdk/python/**` | The matching SDK job, plus SDK journeys limited to the languages in the "SDK journey scope" list below |
| `sdk/go/**` | Go SDK job plus the gateway Go checks, build, E2E, and HA E2E (the server links `sdk/go` through `replace`), plus Go and Browser SDK journeys |
| `web/**` | Web, the embedded-UI build, and the Browser SDK journey only |
| other `sdk/**` files (shared scripts and docs) | Every SDK job and every SDK journey |
| `cmd/**` except `cmd/perf-gate/**`, `internal/**`, `go.mod`, `go.sum`, `scripts/sdk-journeys.sh`, `scripts/prepare-web-assets.sh`, `scripts/download-storage-bins.sh` | Adds all four SDK journeys |
| `cmd/perf-gate/**` | Same as `cmd/**` minus SDK journeys (the performance gate is not part of the platform binary) |
| `internal/db/**`, `internal/meta/**` | Adds PostgreSQL metadata tests |
| `cmd/**`, `internal/**` | Go checks, build, E2E, restart, HA E2E |
| `go.mod`, `go.sum` | Same as above plus PostgreSQL metadata tests |
| `scripts/e2e-multi-replica.sh` and its helpers, `bench/performance-gates.json`, `scripts/download-storage-bins.sh` | Adds HA E2E |
| `scripts/e2e.sh`, `scripts/e2e-restart.sh` and other single-replica E2E scripts | Go checks and E2E |
| Packaging chain (`Dockerfile`, `.dockerignore`, `.goreleaser.yaml`, `go.mod`, `go.sum`, `mise.toml`, `internal/embed/**`, `scripts/download-storage-bins.sh`, `scripts/prepare-embedded-storage.sh`, `scripts/prepare-web-assets.sh`, `scripts/check-embedded-artifact.sh`, `scripts/check-container-smoke.sh`) | Zero-config artifact smoke plus native arm64 build and smoke |
| `scripts/install-trivy.sh` | Adds the `trivy-pin` job (downloads Trivy and checks its sha256 on amd64 and arm64; no GitHub API, no token), on top of the groups above |
| `.github/renovate.json`, `.trivyignore.yaml` | Go checks only (`workflow-check` validates them) |
| `.github/**`, `mise.toml`, `scripts/ci-*`, `scripts/mise-release.env`, `Dockerfile*` | Everything |

| Trigger | Workflow | Scope |
| --- | --- | --- |
| Pull request, push to `main` or `integration/**` | `ci.yml` | Change-scoped jobs above, aggregated by `ci-ok` |
| `v*` tag or manual release dispatch | `release.yml` | amd64/arm64 container smoke, a Trivy image scan, a Trivy scan of the embedded Victoria binaries (`mise run storage-bin-vulns`), and the performance gates, all before archives are built. Fixable CRITICAL/HIGH findings fail the image scan; findings in the embedded upstream binaries only warn (ADR 0014: we embed the official upstream binaries and never rebuild them), and that scan fails only when it could not run (Trivy error, not exactly four Go binaries analyzed, report and exit code disagree) |
| Manual dispatch, weekly schedule on `main` | `bench.yml` | Performance gates on demand and weekly |

Performance gates are noisy on shared runners, so they run only on manual
dispatch, on the weekly `bench.yml` schedule, and before a release; the PR job
runs only the functional HA assertions of `e2e-ha`, never `perf-ha`. Run them
locally when your change is performance-sensitive.

The embedded-binary scan never blocks a release because of a CVE: findings show up as `::warning::` annotations and
in the job's step summary, and upstream decides when they go away. The scan does not check whether the pins are
outdated either. Dependency upgrades, including the hand-pinned points (Victoria, Trivy, the mise bootstrap, the E2E
images), come from Renovate (`.github/renovate.json`, ADR 0014), which waits 7 days after a release is published
(`scripts/release-age.env`; registries that publish no timestamps are exempt, see ADR 0014). Before tagging a release, check the Mend Web Portal (`https://developer.mend.io/github/eimsound/lazy-observe`) and
confirm that no upgrade for a hand-pinned point is waiting to be merged. When bumping a pin by hand, change the version
and every sha256 line together, including the trailing `# <tag>` marker Renovate uses to sync digests (Trivy has no marker: Renovate only bumps `trivy_version` there, and the two sha256 values are filled in from the release's `*_checksums.txt`, see `.agents/docs/plans/renovate.md`); Renovate does
not run `gh release verify`, so review the diff of the first pin PR and the first Actions PR yourself
(`.agents/docs/plans/renovate.md`).

### PostgreSQL dialect tests

```sh
mise run test-meta-pg
```

The test uses embedded PostgreSQL and may download/start a local test server. CI runs this dialect separately. Tests that need an already running full gateway may use the explicit `LO_E2E_*` variables documented in the relevant test or script; do not make network-dependent E2E behavior implicit in unit tests.

## Metadata baseline

Before the first supported release, the project does not maintain a database upgrade chain.
Schema changes update the complete baseline in both directories:

```text
internal/meta/migrations/001_baseline.sql
internal/meta/migrations/postgres/001_baseline.sql
```

Keep the complete logical schema aligned across SQLite and PostgreSQL. Baseline creation and its single marker row run in one transaction. Existing development databases are disposable and must be recreated after incompatible changes. Before the first supported release, a new ADR must freeze this baseline and define append-only upgrades. Update the Ent schema in `internal/db/schema`, run `mise run ent-generate`, commit the regenerated `internal/db/ent` tree with the schema change, then run both dialect tests. The tree is generated code tracked in git: do not edit or reformat it by hand.

Runtime code does not include Ent automatic migration. Ent code generation uses the isolated `entc.mod` manifest so Atlas tooling cannot modify the production `go.mod`; generated `migrate` and `enttest` packages are removed deliberately. The tracked client in `internal/db/ent` is not regenerated by other mise tasks. Run `mise run ent-generate-check` after schema or generator changes (CI runs it too) to prove the committed client matches the schema and generation is atomic and deterministic.

Run `mise run migration-check` before committing a schema change. It verifies that each dialect contains exactly one `001_baseline.sql` and that their filenames match. Run `mise run license-check` after dependency changes; it checks Linux on amd64/arm64 and rejects production packages outside the allowed license set.

## Commit and pull request style

Commit messages use one of the repository's allowed change prefixes followed
by a concise Chinese description:

```text
fix|feat|chore: 中文简述
```

Examples are `fix: 修复回放项目隔离`、`feat: 增加集群性能门禁` and
`chore: 迁移构建任务到 mise`. Keep each commit scoped to one reviewable
feature point or milestone.

Before opening a GitHub pull request:

- Run the relevant mise tasks and report the exact commands and real results.
- Add or update tests for behavior changes.
- Update documentation and `config.example.yaml` when public behavior changes.
- Check new dependency licenses.
- Preserve unrelated work in a dirty worktree.
- Run `mise run workflow-check` when workflows or shell scripts change, then report the
  pull request's `ci-ok` result separately from local results.

Use the pull request template; do not mark a check as complete unless you ran it.

Protocol changes between the gateway and the SDKs update
[docs/version-matrix.md](docs/version-matrix.md) in the same pull request.
