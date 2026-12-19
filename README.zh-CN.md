# lazy-observe

[English](README.md) | [在线文档](https://eimsound.github.io/lazy-observe/zh/)

[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Release](https://img.shields.io/github/v/release/eimsound/lazy-observe?include_prereleases&label=release)](https://github.com/eimsound/lazy-observe/releases)
[![CI](https://img.shields.io/github/actions/workflow/status/eimsound/lazy-observe/ci.yml?branch=main&label=CI)](https://github.com/eimsound/lazy-observe/actions/workflows/ci.yml)
[![Pure Go](https://img.shields.io/badge/pure%20Go-CGO__ENABLED%3D0%20%7C%20linux%20amd64%2Farm64-00ADD8)](docs/zh/deployment.md)
[![Documentation](https://img.shields.io/badge/docs-eimsound.github.io-2ea44f)](https://eimsound.github.io/lazy-observe/zh/)

**lazy-observe** 是采用纯 Go 静态编译（`CGO_ENABLED=0`，支持 Linux `amd64` 与 `arm64`）的单二进制自托管可观测性平台。它在一个项目隔离的网关内统一覆盖指标、日志、链路、错误追踪、Web Vitals、会话回放、持续性能剖析、告警以及 GenAI 成本统计。默认形态下，单个二进制内嵌 VictoriaMetrics、VictoriaLogs、VictoriaTraces、`vmagent` 与 Web UI，零外部依赖即可启动；需要扩展容量或高可用时，同一份二进制可切换到集群高可用（Clustered-HA）拓扑，对接外部 Victoria 集群、PostgreSQL、Valkey 或 Redis 以及 S3 兼容对象存储。

> **公开预览期（`v0.x`）。** `v0.1.0` 是 GA 前的公开预览版。在 GA（`v1.0`）之前，元数据仍只维护一份可变基线（`001_baseline.sql`），跨不兼容 schema 变更升级可能需要重建元数据数据库。不同 `v0.x` 版本之间的协议与 SDK 也可能发生不兼容调整，升级前请先查阅 [docs/zh/version-matrix.md](docs/zh/version-matrix.md)。

## 快速上手

### 1. 启动服务

**方式一：安装预编译 Linux 二进制（`amd64` 与 `arm64`）。** 一键安装最新发行版并启动：

```sh
curl -fsSL https://raw.githubusercontent.com/eimsound/lazy-observe/main/scripts/install.sh | sh
lazy-observe server
```

`scripts/install.sh` 会从 [GitHub Releases](https://github.com/eimsound/lazy-observe/releases) 下载 `lazy-observe_linux_{amd64,arm64}.tar.gz` 并校验 `checksums.txt`。也可以直接到 Release 页面手动下载静态归档。

**方式二：Docker Compose。** 使用 `ghcr.io/eimsound/lazy-observe` 启动加固的单机 All-in-One 容器：

```sh
git clone https://github.com/eimsound/lazy-observe.git
cd lazy-observe/deploy/compose
cp .env.example .env
docker compose up -d
```

外置存储参考栈（`--profile standalone`，含 PostgreSQL、Valkey、SeaweedFS 与外部 Victoria 服务）见 [deploy/compose/README.md](deploy/compose/README.md)，Linux systemd 部署见 [deploy/systemd/README.md](deploy/systemd/README.md)。

<details>
<summary><strong>方式三：从源码构建</strong>（Linux <code>amd64</code> 与 <code>arm64</code>）</summary>

前置条件为 `mise` `>= 2026.10.13`、`curl`、`tar` 与 `sha256sum`（或 `shasum`）。`mise` 会自动安装仓库锁定的 Go、Node.js 与 pnpm 版本。

```sh
git clone https://github.com/eimsound/lazy-observe.git
cd lazy-observe
mise install
mise run dist
./bin/lazy-observe server
```

`mise run dist` 会构建 Web UI、下载并校验四个 Victoria 存储二进制的 SHA-256，并将两者嵌入 `bin/lazy-observe`。

</details>

### 2. 读取初始管理员密码并登录

首次面对空 `data_dir`（默认 `./data`）启动时，服务端会生成随机 `admin` 密码并写入 `<data_dir>/initial-admin-password`（权限 `0600`），日志只记录文件路径而不打印明文；同时日志会打印一次 `default` 项目的 `lo_...` 摄取 Token。

读取初始密码：

```sh
# 本地二进制：
cat ./data/initial-admin-password

# Docker Compose（distroless 镜像不含 shell）：
docker compose logs lazy-observe
docker run --rm --user 65532:65532 \
  -v compose_lazy-observe-data:/data:ro \
  debian:trixie-slim cat /data/initial-admin-password
```

打开 <http://localhost:3100> 并以 `admin` 登录。首次登录必须修改随机密码后才能访问其他页面，改密完成后网关会自动删除 `initial-admin-password`。如需自行指定初始密码而不强制改密，请配置 `security.admin_password_file`（`LO_SECURITY_ADMIN_PASSWORD_FILE`），详见[部署指南（首次管理员密码）](docs/zh/deployment.md)。

### 3. 获取项目摄取 Token（`lo_...`）

可以直接使用首次启动日志中的 `default` 项目 `lo_...` Token，或在 Web UI 的 **系统** 下进入 **项目** 创建新项目与摄取 Token。

- `lo_...` 令牌仅用于数据摄取，访问任何读接口都会返回 `403 ingest_only_token`。
- 如需接入查询 API、Grafana、Perses 或 MCP，请在右上角用户菜单进入 **账户设置**（`/account`）下的 **个人 API Token** 创建个人 API Token（`lou_...`），并在请求头附带 `X-LO-Project: <slug>`，详见[部署指南（查询 API、MCP 与 Grafana）](docs/zh/deployment.md)。

### 4. 发送遥测数据并在 Web UI 查看

**用 `curl` 快速发送一条错误事件。** 向 `POST /api/events/errors` 上报 JSON 事件：

```sh
NOW_ISO=$(date -u +%Y-%m-%dT%H:%M:%SZ)
EVENT_ID="quickstart-$(date -u +%Y%m%d%H%M%S)"
curl -fsS -X POST http://127.0.0.1:3100/api/events/errors \
  -H "Authorization: Bearer lo_<YOUR_PROJECT_TOKEN>" \
  -H "Content-Type: application/json" \
  -d "{\"events\":[{\"event_id\":\"${EVENT_ID}\",\"timestamp\":\"${NOW_ISO}\",\"platform\":\"go\",\"level\":\"error\",\"message\":\"hello from lazy-observe quickstart\",\"exception\":{\"type\":\"QuickstartError\",\"value\":\"hello from lazy-observe quickstart\"}}]}"
```

接口返回 `{"accepted":1}`，事件会出现在 **问题** 页面。任意标准 OpenTelemetry SDK 也可以通过 OTLP/HTTP 直接向 `http://127.0.0.1:3100` 上报，请使用 `http/protobuf`（`application/x-protobuf`）：`/v1/metrics` 与 `/v1/logs` 仅接受 Protobuf，`/v1/traces` 同时接受 Protobuf 与 JSON。开启 `LO_OTLP_GRPC_ENABLED=true` 后，也可向 `127.0.0.1:4317` 上报 OTLP/gRPC，请求头携带 `Authorization: Bearer lo_<YOUR_PROJECT_TOKEN>`。

**运行内置 Go Fiber v3 示例体验全信号。**

```sh
cd sdk/go/examples/fiber
LO_DSN='http://127.0.0.1:3100/p/default@lo_<YOUR_PROJECT_TOKEN>' \
  mise exec -- go run .
```

打开第二个终端发送示例流量：

```sh
cd sdk/go/examples/fiber
curl http://127.0.0.1:3320/trace/order-42
curl http://127.0.0.1:3320/panic
mise exec -- go run . load --url http://127.0.0.1:3320 --duration 30s --concurrency 8
```

打开 <http://localhost:3100> 查看各模块实时数据：

- **日志。** 用 LogsQL 检索 `lazy-observe-fiber-example` 或 `"order trace complete"`，查看带 `trace_id` 关联的日志。
- **指标。** 在可视化 PromQL 查询构建器或 CodeMirror 编辑器中查询 `http.server.request.duration_count` 与 `http.server.request.duration_bucket`。
- **链路。** 查看 `/trace/order-42` 的瀑布图与 SQL 子 Span。
- **问题。** 查看前面的 `QuickstartError` 事件和 `/panic` 自动归并的 Issue，以及关联日志与链路上下文。
- **性能。** 切换到 **后端接口** 标签页查看 Fiber 示例的路由吞吐量、P50/P95/P99 延迟与错误率。默认的 **Web Vitals** 标签页在接入浏览器 SDK 或向 `POST /api/events/vitals` 上报后展示地理与设备维度分解。

示例应用的全部路由见 [`sdk/go/examples/fiber/README.md`](sdk/go/examples/fiber/README.md)。

## 架构与部署拓扑

```mermaid
flowchart LR
  subgraph Producers["数据上报端"]
    SDK["应用 SDK (Go / Node / Browser / Python)"]
    OTLP["OpenTelemetry OTLP/HTTP (:3100) 与可选 OTLP/gRPC (:4317)"]
    PROM["Prometheus Remote Write 与 Exporter 抓取 (vmagent)"]
  end

  subgraph Gateway["lazy-observe 网关 (:3100 / 可选 :4317)"]
    AUTH["鉴权与项目隔离 (lo_ / lou_ / los_ / lss_)"]
    LIMIT["按项目统一摄入限速与背压"]
    SELF["自身 /metrics 与健康探针 (/livez, /readyz, /healthz)"]
    ALERT["单主租约告警引擎 (Fencing Leases + Outbox)"]
    INBOX["Error Inbox、可选 BYO AI、只读 MCP"]
  end

  subgraph Notify["告警通知渠道"]
    IM["飞书 / 钉钉 / 企业微信 / Slack / Webhook / Email"]
  end

  subgraph Storage["存储层 (All-in-One 内嵌 或 外部 Clustered-HA)"]
    VM["VictoriaMetrics + vmagent"]
    VL["VictoriaLogs"]
    VT["VictoriaTraces"]
    META["SQLite (默认) 或 PostgreSQL (HA)"]
    CACHE["Valkey / Redis (HA 会话与限流)"]
    BLOB["本地磁盘 或 S3 (Replay / Source Map / Profile)"]
  end

  subgraph Consumers["消费与查询端"]
    UI["内置 Web UI"]
    DASH["Grafana / Perses"]
    MCP["AI 助手 (MCP)"]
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

- **最小对外端口。** 默认只有 `:3100` 对外提供服务，只有显式设置 `otlp_grpc.enabled: true` 后才监听 `:4317`。All-in-One 模式下，内嵌的四个 Victoria 程序解压到 `<data_dir>/bin`，仅监听本机回环地址，并由内置 Supervisor 独立执行指数退避重启。
- **网关强制项目隔离。** 所有读写请求都在网关层按项目隔离。网关向 VictoriaMetrics 写入与查询时重写 `project_id` 标签和过滤条件，向 VictoriaLogs 与 VictoriaTraces 转发时覆盖上游 `AccountID` 与 `ProjectID` 请求头。

| 部署拓扑 | 元数据与缓存 | 信号存储与对象存储 | 适用说明 |
| --- | --- | --- | --- |
| **All-in-One**（默认） | 纯 Go SQLite（WAL 模式） | 内嵌 VictoriaMetrics、VictoriaLogs、VictoriaTraces、`vmagent` 与本地磁盘 Blob | 单二进制零外部依赖启动 |
| **Standalone** | SQLite 或外置 PostgreSQL | 外置 VictoriaMetrics、VictoriaLogs 与 VictoriaTraces；支持读写端点拆分与可选托管 `vmagent` | 将信号存储与网关宿主机分离 |
| **Clustered-HA**（`topology: ha`） | 共享 PostgreSQL（元数据、告警租约 fencing、持久化 Outbox、`vmagent` 选主）与 Valkey 或 Redis（会话、登录限流） | 外部 Victoria 集群、S3 兼容对象存储（如 SeaweedFS）与共享平台加密密钥 | 多无状态网关副本；用 `lazy-observe doctor --ha` 预检，参考 [三副本 Helm 配置](deploy/helm/lazy-observe/values-standalone-ha-cluster.yaml) |

## 核心能力

- **指标、日志与链路。** 支持 OTLP/HTTP（`:3100` 上的 `POST /v1/metrics`、`/v1/logs` 与 `/v1/traces`）、可选原生 OTLP/gRPC（`otlp_grpc.enabled: true`，监听 `:4317`，支持 gzip 与可选 TLS）、Prometheus remote-write 1.0（`POST /api/v1/write`）及受管 `vmagent` 抓取。`/v1/metrics` 与 `/v1/logs` 仅接受 `http/protobuf`（`application/x-protobuf`），`/v1/traces` 同时接受 Protobuf 与 JSON。指标页提供与 CodeMirror 双向同步的可视化 PromQL/MetricsQL 查询构建器，日志页提供 LogsQL 查询、结构化筛选、字段统计与 Live Tail。
- **错误追踪与 Source Map。** 上报错误先落入持久化元数据 Error Inbox；满载时返回 `503` 与 `Retry-After` 背压，绝不丢弃已接收数据。服务端按堆栈指纹归并 Issue 并识别回归，同时支持用专用 CI Token（`los_...`）上传 Source Map 还原压缩后的浏览器堆栈。
- **浏览器 RUM 与隐私优先会话回放。** 采集 LCP、CLS、INP、TTFB、FCP 五项 Web Vitals，并附带低基数维度标签（`country`、`device_type`、`browser_family`、`os_family`）。网关绝不将原始 IP 或原始 User-Agent 写入指标标签。SDK 自动为 `fetch` 与 `XHR` 注入 W3C `traceparent`，DOM 会话回放默认遮蔽所有输入值，支持 `[data-lo-block]` 屏蔽以及错误、HTTP 与 Web Vitals 时间线标记。
- **持续性能剖析。** 提供 Go（CPU、heap、goroutine）、Node.js（V8 CPU 与 sampled-heap）及 Python 的 pprof 火焰图。Python 剖析目前为实验性功能，仅在 Linux 无 GIL 的 free-threaded CPython 3.15t 及以上版本支持进程内 CPU 采样，详见 [docs/zh/sdk/python.md](docs/zh/sdk/python.md)。
- **单主租约告警引擎与内置 IM 渠道。** 网关进程内置 PromQL/MetricsQL、LogsQL 与平台事件（新 Issue、回归）评估器，无需部署 `vmalert` 或 Alertmanager。HA 模式通过 Rendezvous 哈希、基于数据库时钟的 PostgreSQL fencing 租约与事务级通知 Outbox 保证单主评估。支持分组、去重、风暴合并、静默、抑制规则界面与按渠道限流，内置飞书（Lark）、钉钉、企业微信、Slack、Webhook（带 `Idempotency-Key`）与 SMTP/Email。
- **GenAI 用量与成本、可选 BYO AI 与只读 MCP。** 基于 VictoriaTraces 中的 `gen_ai.*` Span 与内置定价表统计 LLM Token 用量与估算费用，无需外部 LLM API Key。管理员可在 **系统** 下的 **AI 设置** 页面配置 BYO LLM（OpenAI、Anthropic、DeepSeek 或 Ollama），启用自然语言辅助编写或解释 MetricsQL/LogsQL 查询及新 Issue 异步跨信号分析。网关用 256-bit 平台密钥加密存储 API Key 且绝不回传浏览器。外部 AI 客户端可通过只读 MCP 端点（`/mcp` 与 `lazy-observe mcp` stdio 代理）搭配 `lou_...` 用户 API Token 查询项目数据。
- **生产安全护栏与自监控。** 四类凭据严格隔离：`lo_` 仅用于摄取，`lou_` 搭配 `X-LO-Project` 用于用户读与 API，`los_` 仅用于 CI 上传 Source Map，`lss_` 用于 HTTP-only 浏览器会话 Cookie。可选按项目摄入限速（`ingest_rate_limit`）返回 HTTP `429` 加 `Retry-After` 或 gRPC `ResourceExhausted` 加 `RetryInfo`。可选 Prometheus `GET /metrics` 端点（`metrics_endpoint`）默认采用 fail-closed 鉴权，并配套内置自监控。

## 客户端 SDK

四端 SDK 均维护在 [`sdk/`](sdk/) 目录下，全部采用显式接入。导入服务端 SDK 不会做全局 Monkey-Patch，也不会覆盖全局 OpenTelemetry Provider。

| 语言 | 包名 | 安装命令 | 主要集成 | 文档 |
| --- | --- | --- | --- | --- |
| Go | `github.com/eimsound/lazy-observe/sdk/go` | `go get github.com/eimsound/lazy-observe/sdk/go@v0.1.0` | Fiber v3、`slog`、`database/sql`、运行时指标、CPU/heap/goroutine 剖析 | [docs/zh/sdk/go.md](docs/zh/sdk/go.md) |
| Node.js | `@lazy-observe/node` | `pnpm add @lazy-observe/node` | Express、Pino、Winston、运行时指标、错误上报、V8 CPU/heap 剖析 | [docs/zh/sdk/node.md](docs/zh/sdk/node.md) |
| 浏览器 | `@lazy-observe/browser`、`@lazy-observe/react` | `pnpm add @lazy-observe/browser @lazy-observe/react` | 错误捕获、Web Vitals、`fetch`/XHR 链路、会话回放、React 错误边界与路由追踪 | [docs/zh/sdk/browser.md](docs/zh/sdk/browser.md) |
| 浏览器构建 | `@lazy-observe/bundler-plugin` | `pnpm add -D @lazy-observe/bundler-plugin` | Vite 插件与 `lazy-observe-sourcemaps` CLI（使用 `los_...` 上传令牌） | [docs/zh/sdk/browser.md#source-map](docs/zh/sdk/browser.md#source-map) |
| Python | `lazy-observe` | `uv add lazy-observe` | Django（WSGI/ASGI 与流式响应）、DRF、`logging`、DB 查询、LLM 埋点、实验性 CPU 剖析（3.15t） | [docs/zh/sdk/python.md](docs/zh/sdk/python.md) |

服务端与各端 SDK 的协议及版本兼容关系见 [docs/zh/version-matrix.md](docs/zh/version-matrix.md)。

## 文档导航

双语在线文档站位于 <https://eimsound.github.io/lazy-observe/zh/>（简体中文）与 <https://eimsound.github.io/lazy-observe/>（English）。本地可运行 `LO_DOCS_LANG=zh mise run docs-serve` 预览简体中文站，或运行 `mise run docs-serve` 预览英文站。

| 文档 | 面向读者与主要内容 |
| --- | --- |
| [docs/zh/index.md](docs/zh/index.md) | 文档站首页、架构总览与核心能力清单 |
| [docs/zh/quickstart.md](docs/zh/quickstart.md) | 五分钟快速上手与 Web UI 核验指引 |
| [docs/zh/deployment.md](docs/zh/deployment.md) | 部署指南：All-in-One、Standalone、PostgreSQL、Redis、S3、Helm HA、配置说明（`config.example.yaml`）、查询 API 与 MCP |
| [docs/zh/operations.md](docs/zh/operations.md) | 运维手册：冷热备份、恢复、`doctor --ha` 预检、升级与回滚、平台密钥轮换与密码应急重置 |
| [docs/zh/grafana-perses.md](docs/zh/grafana-perses.md) | Grafana 与 Perses 对接：指标直连、日志/链路路径重写代理样例与 Provisioning 清单 |
| [docs/zh/comparison.md](docs/zh/comparison.md) | 开源平台横向对比：与 SigNoz、OpenObserve、Sentry、Traceway 的取舍及何时不要选 lazy-observe |
| [docs/zh/version-matrix.md](docs/zh/version-matrix.md) | 服务端与 SDK 协议契约、四类隔离凭据边界、摄入限速、`/metrics` 与版本兼容矩阵 |
| [deploy/compose/README.md](deploy/compose/README.md) | 加固的 Docker Compose 参考部署（All-in-One 与 `--profile standalone` 外置存储栈） |
| [deploy/systemd/README.md](deploy/systemd/README.md) | 加固的 Linux systemd 服务单元、优雅摘流与离线 CLI 维护 |
| [docs/zh/sdk/go.md](docs/zh/sdk/go.md)、[node.md](docs/zh/sdk/node.md)、[browser.md](docs/zh/sdk/browser.md)、[python.md](docs/zh/sdk/python.md) | 四端客户端 SDK 安装、配置与框架集成指南 |
| [SECURITY.md](SECURITY.md) | 安全策略、预览期支持范围与私下漏洞上报流程 |
| [CONTRIBUTING.md](CONTRIBUTING.md) | 贡献者指南：`mise` 任务、测试分层与 PR 规则 |

## 关键设计取舍与预览期说明

- **Victoria 专精存储。** 指标、日志与链路存储固定采用 VictoriaMetrics、VictoriaLogs 与 VictoriaTraces，不支持 Loki/LogQL 或 Tempo/TraceQL 后端。
- **不内置拖拽大屏，原生对接 Grafana 与 Perses。** 内置页面聚焦固定诊断工作流（**总览**、**性能**、**主机**、**LLM 可观测性**、**指标/日志/链路**、**持续剖析**），自定义大盘交由 Grafana 或 Perses，详见 [docs/zh/grafana-perses.md](docs/zh/grafana-perses.md)。
- **公开预览期（`v0.x`）。** 在 GA（`v1.0`）引入只增不改的迁移链之前，元数据基线保持可变，跨不兼容 schema 变更升级可能需要重建元数据数据库。生产选型前请先阅读 [docs/zh/comparison.md](docs/zh/comparison.md) 中的产品边界说明。
- **安全漏洞上报。** 如发现疑似安全漏洞，请通过 `eimsound/lazy-observe` 仓库的 GitHub Security Advisories 私下提交，不要在公开 Issue 中披露细节，详见 [SECURITY.md](SECURITY.md)。

## 本地开发

```sh
mise install
mise run dev
```

`mise run dev` 会启动 `:5173` 的 Vite 开发服务器、`:3100` 的 Go 网关（开发模式仅提供 API，由 Air 热重载）以及托管的 Victoria 存储程序，开发时访问 <http://localhost:5173>。开发模式默认开启自监控，如需关闭请运行 `LO_DEV_SELF_MONITORING=false mise run dev`。

本地预览 Zensical 文档站可运行 `LO_DOCS_LANG=zh mise run docs-serve`（或 `mise run docs-serve` 预览英文站）；运行 `mise run docs-build` 可在本地同时构建英文站（`site/`）与简体中文站（`site/zh/`）。

完整的 `mise` 任务、许可证门禁与测试分层见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 许可证

lazy-observe 采用 [MIT 许可证](LICENSE)发布。生产与运行时依赖树通过 `scripts/check-go-licenses.sh` 与 `scripts/check-js-licenses.sh` 严格禁止引入 AGPL/GPL 依赖。发布归档与容器镜像同时附带内嵌 VictoriaMetrics 系列组件的 Apache-2.0 许可证（[`third_party/victoria/`](third_party/victoria/)）以及 Go 与前端第三方依赖声明（[`third_party/go/THIRD_PARTY_NOTICES.txt`](third_party/go/THIRD_PARTY_NOTICES.txt) 与 [`web/THIRD_PARTY_LICENSES.md`](web/THIRD_PARTY_LICENSES.md)）。
