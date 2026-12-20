# 体检报告遗留项修复计划（audit-fix-report 第 2 节，Issue AI 除外）

> 状态：执行中。Issue AI（报告 2.1 与 #369）另见 [Issue AI 持久分析实施计划](issue-ai-analysis.md)。

## 条目来源

`audit-fix-report.md` 是 2026-12 全仓体检留在本地、未入库的报告；它第 2 节列出「已核实但未修」的项。为了不依赖该文件，各条目内容摘录如下：

- **2.1**（归 Issue AI 计划）：项目级 Issue AI 配置只在进程内存里，重启丢失、多副本分裂。
- **2.2**：`alert_events` 等表缺少服务于全局过期清理和列表查询的索引；`GET /api/v1/alerts` 没有上限或分页，而前端每 30 秒轮询。
- **2.3**：抓取目标只在写入时校验主机，实际抓取由 `vmagent` 子进程在抓取时重新解析，可被 DNS 重绑定指向内网或元数据地址。
- **2.4**：`telemetry_inbox` 与 `issue_lifecycle_events` 的领取、租约和重试时间仍用宿主机时钟，副本间时钟漂移时可能提前接管。
- **2.5**：Go、Node、Python 三端 SDK 对未匹配路由使用了三个不同的 `http.route` 哨兵值，且只有 Node 导出 `http.server.request.count`。
- **2.6**：六个 DSN 解析器对末尾 `/` 的处理不一致（Node、Browser、构建插件接受；Go、Python、MCP 拒绝）。
- **2.7**：架构级性能建议：对象清理未分页且清扫持锁期间做对象删除；告警评估在非到期 tick 重查规则元数据并逐条续租；鉴权热路径缺少本地缓存、MCP Server 实例未复用；抓取健康逐行轮询；日志 Live Tail 未做虚拟滚动；`web-e2e-real` 未接入任何流水线。

## 目标与完成条件

- 目标：`audit-fix-report.md` 第 2 节除 2.1 外的全部未修项（2.2–2.7）在 `main` 上有对应修复或有带证据的「不适用」结论。
- 完成条件：每个任务的提交经独立 review 给出 `VERDICT: APPROVED` 后并入本地 `main`；全部并入后 `mise run vet`、`mise run test`、`mise run lint`、`mise run fmt-check` 在 `main` 上通过。

## 执行协议

- 每个任务的 `dev`（含修复轮）与 `review` 各开一个全新子线程和独立 worktree；`dev` 用 Antigravity `gemini-4-neon`（`thought_level=high`），`review` 用 Claude `claude-opus-5-5`（`effort=high`）。
- `dev` → `review` →（`CHANGES_REQUESTED`）新 `dev` 基于上一轮提交修复 → 新 `review` 复审，最多 3 轮；第 3 轮仍未通过则暂停并上报。
- 每个任务一条分支 `slice/<id>-<topic>-r<轮次>`、一个提交；review 通过后由编排者推送该分支、开 PR、等 `ci-ok` 变绿后合并到 `main`（负责人 2026-12-20 确认：每个任务走 PR 和 CI），再回收 worktree 和分支，本地 `main` 用 `git pull --ff-only` 跟进。CI 红按修复轮处理：新分支、新 PR 取代旧 PR。
- 同时运行的 `dev` 不超过 5 个（16 核 / 19 GB）。

## Wave/Task DAG

| Wave | 任务 | 报告条目 | 主要改动面 | 依赖 |
| --- | --- | --- | --- | --- |
| 1 | A1 告警事件列表分页与索引 | 2.2 | `internal/db/schema`、双基线、`internal/meta/alert_catalog.go`、`internal/gateway/alert_api.go`、`web/` 告警页 | 无 |
| 1 | A2 抓取出站连接期校验（防 DNS 重绑定） | 2.3 | `internal/scrape`、`internal/outbound`、`cmd/lazy-observe` | 无 |
| 1 | A3 错误 Inbox 与生命周期事件租约改用数据库时钟 | 2.4 | `internal/meta/error_inbox.go`、`internal/errortrack` | 无 |
| 1 | A4 三端 SDK 未匹配路由遥测统一 | 2.5 | `sdk/go`、`sdk/node`、`sdk/python`、`internal/gateway/performance_api.go`、`web/` | 无 |
| 1 | A5 六个 DSN 解析器统一接受末尾可选 `/` | 2.6 | `sdk/go`、`sdk/python`、`internal/mcp/client.go`、`sdk/testdata` | 无 |
| 2 | A6 对象清理分页化与缩短 sweep 持锁 | 2.7 | `internal/blob`、`internal/janitor`、`internal/replay/cleaner.go`、`internal/meta/sourcemaps.go` | 无（避开并发上限） |
| 2 | A7 告警评估非到期 tick 的元数据重查与租约续期 | 2.7 | `internal/alert/rule_evaluator.go`、`internal/meta/alert_engine*.go` | A1（同属告警元数据面）；与 Issue AI 的 B3 串行合入 |
| 2 | A8 鉴权热路径本地缓存与 MCP Server 复用 | 2.7 | `internal/gateway/route_policy.go`、`internal/state`、`internal/mcp/server.go` | A5（`internal/mcp`）；与 Issue AI 的 B5 串行合入 |
| 2 | A9 批量抓取健康接口 | 2.7 | `internal/gateway`、`internal/scrape`、`web/src/routes/scrape-targets-page.tsx` | A2（`internal/scrape`） |
| 2 | A10 日志 Live Tail 虚拟滚动 | 2.7 | `web/src/components/logs/logs-live-view.tsx` | 无 |
| 2 | A11 `web-e2e-real` 接入定时流水线 | 2.7 | `.github/workflows`、`mise.toml` | 无 |

已定的取舍：

- A4：按 OpenTelemetry HTTP 语义约定，未匹配路由时不设置 `http.route`，不再用哨兵字符串；删除 Node 独有的 `http.server.request.count`；服务端与前端用显式的「未匹配」状态呈现。
- A5：统一为放宽（接受一个可选的末尾 `/`），因为放宽不破坏现有用户。
- A2：在主进程内起仅监听回环的正向代理，按出站策略在连接期校验，托管 vmagent 的抓取一律经它转发。

## 执行日志

| 时间 | 动作 | 结论 |
| --- | --- | --- |
| 2026-12-20 | 基线：`main` = `7c6e566`，CI run 50512334330 全绿；`gh auth status` 已登录；`git status --short` 干净 | 通过 |
| 2026-12-20 | 派发 Wave 1：A1–A5 `dev` r1（基于 `7c6e566`） | 运行中 |
