# Issue AI 持久分析实施计划

> 状态：已完成（PR [#513](https://github.com/eimsound/lazy-observe/pull/513) 已合入，`#369` 已于 2026-12-25 关闭）。Issue AI 仍是可选后续能力，不进入核心可观测性闭环的验收门禁。

## 目标与来源

- 源规格：[Issue AI 持久分析 PRD](../specs/issue-ai-analysis.md)
- 架构决策：[ADR 0008](../adr/0008-run-issue-ai-as-durable-jobs.md)（持久任务与接管纪元）、[ADR 0019](../adr/0019-issue-ai-agent-pulls-work.md)（Agent 拉取执行与拓扑）
- 领域词汇：[GLOSSARY.md](../GLOSSARY.md)
- 最终状态：自动与手工 Issue AI 意图都进入可恢复的持久任务；HTTP 触发不等待模型；单进程拓扑由内嵌 Agent 执行，`ha` 拓扑由外置 `lazy-observe agent` 执行；固定上下文、准确调用记录、预算、数据库租约、接管纪元、取消、非流式单次执行与运行态轮询、权限和分析完成通知都能通过公开接口验证；AI 成败不影响 Issue、告警或错误摄取。
- 完成条件：Issue AI 独立 E2E 门禁（任务 B14 新增的 mise 任务）与 `mise run e2e-ha`（含外置 Agent）通过，且本文件「最终验证」逐项勾选。
- 范围外：把 Issue AI 纳入核心预生产质量验收、集群级容量配额与公平调度、MCP 与写工具、货币成本、任务级 token 汇总、WebSocket、旧同步接口或发布前旧数据库的兼容路径。

## 现状（仓库证据，基于 `7c6e566`）

- `internal/issueai/service.go` 是进程内队列加内存纪元表：`HandleIssueChange` 入队，`run`/`process` 直接调模型；项目策略存在 `policies map[int]ProjectPolicy`，默认开启、每日 20 次，重启即丢，多副本各自为政（体检报告 2.1）。
- `internal/gateway/issue_ai_analysis.go`：`postIssueAIAnalysis` 同步等待模型；`/api/projects/:id/ai-config` 读写上述内存 map，`member` 可写；`Gateway.HandleIssueChange` 丢弃 AI 入队的错误（`_ = g.issueAI.HandleIssueChange(...)`）。
- `issues` 表只有 `ai_analysis`、`ai_analysis_at` 两列投影；没有任务、尝试、快照、调用记录或流事件表。`DeleteProject` 用显式表清单删除，`DeleteExpiredClosedIssues` 直接删 `issues`，SQLite 外键开启。
- `internal/ai` 提供 OpenAI 兼容、Anthropic、Ollama 三种协议的 `Chat`/`ChatStream`。流只产出 `Content`，不区分思考与正文，不返回 `finish_reason`、原始 `usage` 或 Provider 请求 ID；OpenAI 兼容流在 `finish_reason` 处停止且请求未要求流式 `usage`；密钥脱敏按分块进行。
- `ai_settings` 单行表只有 `enabled`、`provider`、`base_url`、`model`、`api_key_ciphertext`、`max_tokens`；网关副本的内存快照每 5 秒刷新（`aiDefaultRefreshInterval`）。
- `internal/meta/alert_engine.go` 的 `alertClockSQL`/`alertLeaseExpiry` 与 `internal/meta/notification_outbox.go` 提供数据库时钟租约、条件结算和双方言测试的现成模式；`mise run lint` 里的 `alert-lease-clock-check` 只检查 `CURRENT_TIMESTAMP` 与 `datetime('now')`，发现不了由 Go 传入的时间。
- `internal/alert/service.go` 的 `HandleIssueChange` 把 `new_issue`/`regression` 平台事件耐久写入 `notification_outbox`，普通通知的幂等键钉在生命周期事件 ID 上；`annotations.ai_summary` 只在分析已完成时附带，实际几乎从不命中。
- `Config.EffectiveTopology()` 在未显式设置拓扑时，对 PostgreSQL + Redis + S3 的 Standalone 推导为 `ha`；Helm Chart 即属此类。

## 公理设计基线

### 功能需求、约束与设计参数

| FR | 系统必须做到 | DP（唯一归属） |
| --- | --- | --- |
| FR1 | 管理员能配置并持久化全局 Issue AI 设置与项目自动分析策略 | DP1 设置与策略：`ai_settings` 新列、`project_ai_configs`、Provider 强类型字段声明及其管理 API |
| FR2 | 分析意图成为可恢复的持久任务：创建与合并、单活动运行、预算、重试调度、取消、成功后原子发布，迟到的执行者不能写入 | DP2 任务状态机与存储：`internal/meta` 的 Issue AI 任务行为（数据库时钟租约、隔离条件写）与 `internal/issueai` 的领域规则 |
| FR3 | 每次运行使用固定截止点的不可变上下文，并公开省略清单 | DP3 上下文快照：`internal/issueai` 的聚合与确定性裁剪，快照随任务原子落库 |
| FR4 | Agent 能领取、续租、执行一次已固定的非流式模型请求并结算；单进程拓扑内嵌，`ha` 拓扑外置注册 | DP4 Agent：端口实现、运行循环与两种绑定 |
| FR5 | 自动（`new_issue`）与手工意图、以及全局开关的开与关，经权限、限流、审计后进入同一入口 | DP5 意图入口：生命周期事件消费、`POST /api/issues/:id/ai-analysis` 的 `202` 契约、「关闭并取消」操作 |
| FR6 | 读者能看到最近成功分析、当前运行、非流式思考与诊断；管理员能管理设置、策略、Agent | DP6 读取接口与界面：网关读取处理器、运行态轮询、`web/` 的 Issue 卡片与设置页 |
| FR7 | 自动分析成功后可选发送精简通知；运行历史按保留期清理且不丢最近成功投影 | DP7 下游与维护：完成通知记账与入队、历史清理 |

FR4 的二级分解（都只属于 DP4）：

| 子 FR | DP |
| --- | --- |
| FR4.1 执行一次已固定的请求并返回 Provider 事实 | `internal/ai` 的单次调用执行器 |
| FR4.2 平台侧接受领取、开始尝试、续租、完成、释放 | `internal/issueai` 的端口实现与平台侧清扫 |
| FR4.3 进程内运行 | 内嵌 Agent 循环 |
| FR4.4 进程外运行 | 端口的 HTTP 绑定、`lazy-observe agent` |
| FR4.5 Agent 身份与可见性 | `loa_` Token、认证器、Agent 注册表 |

约束（C）：

- C1 `CGO_ENABLED=0`；不引入白名单外许可证的依赖。
- C2 数据库是唯一权威；租约、到期与重试时间只用数据库时钟（P01、P07）。
- C3 AI 的成功、失败、取消都不得延迟或改变错误摄取、Issue 生命周期与告警分发（P09）。
- C4 凭据按能力隔离；凭据、鉴权头、所有者标识不进入产品记录、日志与读取接口（P04）。
- C5 发布前单一可变数据库基线：直接改双方言 `001_baseline.sql`，不加兼容层（ADR 0002）。
- C6 遥测内容是不可信数据，不具有指令权威；输出必须通过严格契约校验。

### 依赖矩阵（行依赖列，`X` 为依赖）

| | DP1 | DP2 | DP3 | DP4 | DP5 | DP6 | DP7 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| FR1 设置 | X | | | | | | |
| FR2 任务 | X | X | | | | | |
| FR3 上下文 | | X | X | | | | |
| FR4 Agent | X | X | X | X | | | |
| FR5 入口 | X | X | | X | X | | |
| FR6 读取 | X | X | X | X | X | X | |
| FR7 下游 | X | X | | X | | | X |

矩阵为下三角，没有环。容易成环的地方这样处理：

- 任务的创建、领取、开始尝试与发布要读全局开关、重试次数、上下文预算和每日上限，所以任务依赖设置（FR2 → DP1），设置不反向依赖任务。
- 「关闭全局 AI 同时取消活动任务」不放在设置里，而是意图入口（DP5）的一个操作，它在同一事务里调用设置写入与任务取消。
- FR4.1 的执行器不依赖其他任何 DP；DP1 的 Provider 强类型字段由设置层自己声明并校验，执行器只接收已经解析好的调用。
- 意图入口在任务提交后唤醒内嵌 Agent（FR5 → DP4）。平台侧清扫属于 DP4，只提供注册点；完成通知的规划由 DP7 注册进去（FR7 → DP4），`internal/issueai` 不导入 `internal/alert`，所以 FR4 不依赖 DP7。

### 分层边界

- `internal/meta`：只拥有 Ent、事务、方言和原子条件写；不含重试策略、错误分类或输出契约。
- `internal/ai`：只拥有 Provider 协议；不读任务，不重试，不解析 Issue AI 输出契约。
- `internal/issueai`：拥有领域状态机、上下文、错误分类、退避、输出契约、Agent 端口实现、平台侧清扫和内嵌 Agent 循环；不处理 HTTP。
- `internal/issueai/agentapi`（或等价的单一包）：Agent 端口的请求与响应类型及协议版本，网关处理器与 Agent HTTP 客户端共用。
- `internal/gateway`：只做 HTTP、权限、限流、审计与响应映射，不编排事务顺序。
- `cmd/lazy-observe`：进程装配、拓扑推导、`agent` 子命令。
- 上层不得读写下层私有状态；「未知」用可空类型表达，不用 `0`、`-1` 之类的哨兵；读取函数不改全局状态。

## 数据模型

全部写入双方言基线与 `internal/db/schema`，由任务 B1 一次建齐，使后续任务不再同时改生成代码；2026-12-24 决议取消流式输出后，由任务 B3b 从双方言基线与 Ent schema 中删除 `issue_ai_attempt_events` 与 `issue_ai_attempts.events_incomplete`。

| 表 | 关键列与约束 |
| --- | --- |
| `issue_ai_jobs` | `project_id`、`issue_id`、`trigger`（`automatic`/`manual`）、`requested_by`（可空，自动为系统）、`lifecycle_event_id`（可空，唯一，不建外键：生命周期行另行清理）、`status`（`pending`/`running`/`succeeded`/`failed`/`cancelled`）、`terminal_reason`（可空）、`context_cutoff_at`（自动任务创建时为 DB 当前时间 + 10 秒，手工为当前时间）、`max_attempts` 与 `context_budget_bytes`（创建时快照）、`attempts_used`、`prepare_failures`、`eligible_at`（自动任务创建时为 DB 当前时间 + 10 秒，手工为当前时间）、`claim_owner`、`claim_epoch`、`lease_until`（可空）、`completion_notice_state`（可空：`pending`/`enqueued`/`skipped`）、`created_at`/`started_at`/`finished_at`/`updated_at`。部分唯一索引保证同一 `issue_id` 至多一个 `pending`/`running`；索引 `(status, eligible_at, created_at, id)`、`(status, lease_until)`、`(project_id, trigger, created_at)` |
| `issue_ai_job_requests` | 幂等键：`(project_id, actor, idempotency_key)` 唯一，记录 `issue_id`、`job_id`、`coalesced`。同一键用于另一个 Issue 时返回 `409` |
| `issue_ai_context_snapshots` | `job_id` 唯一、完整上下文、`digest`、`omission_manifest`（JSON）、字节数；只能整份存在或不存在 |
| `issue_ai_attempts` | `job_id`、`seq`（任务内唯一）、`claim_epoch`（`(job_id, claim_epoch)` 唯一）、`status`（`running`/`succeeded`/`failed`/`lease_lost`/`cancelled`）、`error_class`（可空）、`error_message`（可空，已脱敏且有长度上限）、`http_status`（可空）、调用记录（系统提示词、消息、公开模型参数、Provider、模型、思考配置、规范化的端点 `base_url`、协议、连接与总超时、响应上限；不含凭据）、响应正文与非流式思考内容、Provider 原始 `usage`（按原文保存为文本，不用 `JSONB`）、可空的规范化 token 维度、`provider_request_id`、`finish_reason`、解析错误、`started_at`/`finished_at`、`next_retry_at`（可空） |
| `issues` | 保留 `ai_analysis`、`ai_analysis_at` 作为最近成功投影，新增可空 `ai_analysis_job_id` |
| `project_ai_configs` | `project_id` 唯一、`automatic_issue_analysis_enabled`（默认关）、`automatic_daily_limit`（默认 20，API 允许 `1–10000`）、`notify_on_automatic_analysis`（默认关）、`updated_at`、`updated_by` |
| `ai_settings` | 新增 `issue_analysis_retry_count`（默认 1）、`issue_analysis_context_budget_bytes`（默认 24 KiB）、`issue_analysis_history_retention_days`（可空）、`issue_analysis_max_output_tokens`（可空，配置时允许 `1024–1000000`；Anthropic 留空默认 `16384`）、`issue_analysis_connect_timeout_seconds`（默认 3）、`issue_analysis_total_timeout_seconds`（默认 300）、`provider_settings`（内部 JSON） |
| `ai_agent_tokens` | 名称、摘要（唯一）、展示前缀、`created_by`、`created_at`、`revoked_at`、`last_used_at` |
| `ai_agents` | `instance_id` 唯一、`token_id`（内嵌为空）、名称、`mode`（`embedded`/`external`）、版本、协议版本、并发度、`registered_at`、`last_heartbeat_at` |

删除语义（两种方言行为必须一致）：

- 删除 Issue 时其任务随之删除；删除任务时其幂等键、快照与尝试随之删除。
- `issues.ai_analysis_job_id` 在任务被删除时置空，投影本身保留。
- 删除项目时清除 `project_ai_configs` 与该项目的全部任务。
- 实现方式（数据库级联或显式删除）由 B1 按仓库既有约定选择，但必须让 `DeleteProject`、已关闭 Issue 的保留期清理和 Issue AI 历史清理在表里有数据时都能成功。

时间与文本：

- `eligible_at`、`lease_until`、`last_heartbeat_at`，以及用于每日上限统计的 `issue_ai_jobs.created_at` 等参与跨副本判定的时间只由数据库时钟计算，经 `alertLeaseExpiry` 一类的方言助手写入，不接受 Go 传入的当前时间；`issue_ai_jobs` 与 `ai_agents` 加入数据库时钟守卫，并同步 ADR 0010 与 `AGENTS.md` 里的表清单。
- 端口边界统一清理 NUL 字符与非法 UTF-8，保证 SQLite 与 PostgreSQL 接受同样的数据。

## Agent 端口

所有写操作的隔离条件见 ADR 0019 第 4 条：`status = 'running' AND claim_epoch = ? AND claim_owner = ?`，涉及尝试的写入还要求尝试属于该纪元且未结算。每次调用都校验协议版本。共 6 个操作：

| 操作 | 语义 |
| --- | --- |
| 注册 / 心跳 | 上报实例、版本、协议版本、并发度。只更新注册表 |
| 领取 | 同一事务先按清扫规则结算撞见的租约过期任务，再取至多 N 个 `eligible_at` 到期的 `pending` 任务，按 `(eligible_at, created_at, id)`；刚结算回 `pending` 的任务要等退避到期。`eligible_at` 早于数据库当前时间 24 小时以上的 `pending` 任务不可领取，在同一事务终止为 `cancelled/agent_unavailable`。事务内读取全局开关、写租约、递增 `claim_epoch`，响应带上平台配置的租约时长；平台按元数据库方言限制每个 Agent 同时持有的任务数（SQLite 为 8）。Agent 领取后立即开始续租 |
| 开始尝试 | 平台确保上下文快照存在（首次在此构建并原子落库，最多等五秒索引可见）、读取一次最新设置、预算足够时创建尝试并保存准确调用记录，返回本次调用（端点、协议、模型、参数、凭据、提示词、消息、超时、响应上限）。同一纪元重复调用返回同一尝试与同一调用；凭据不落库，重放时取自当前设置，若当前 Provider 或规范化 `base_url` 与尝试记录不一致，则不返回凭据并把该尝试结算为 `failed/configuration_changed`，回到 `pending` 时不加退避（见 ADR 0019 第 4 条）。预算耗尽或已取消则返回终态；上下文准备失败按 `prepare_failures` 处理（上限 10 次） |
| 续租 | 延长租约；返回租约时长与剩余时长，或「已取消」「纪元陈旧」 |
| 完成尝试 | 提交 Provider 事实（正文、非流式思考、`finish_reason`、原始 `usage`、请求 ID、HTTP 状态或错误事实）；任务已不存在时返回「纪元陈旧」；平台校验输出契约、分类错误，条件事务里记为成功并发布、按退避回到 `pending`，或终止。幂等：重复提交返回首次结算结果，已取消的尝试返回「已取消」。响应区分「可重试的失败」与「明确拒绝」；协议版本不匹配属于可重试 |
| 释放 | Agent 关闭时归还尚未开始尝试的任务，不计 `prepare_failures`，不改变 `eligible_at` |

平台侧清扫（每个网关副本，每 30 秒，数据库时钟）：结算租约过期的 `running` 任务（`lease_lost` 用一秒初始、30 秒上限的基础设施退避）；把 `pending` 且 `eligible_at` 早于数据库当前时间 24 小时以上的任务终止为 `cancelled/agent_unavailable`，不论是否已有尝试；运行其他模块注册进来的同周期工作（完成通知的规划由 DP7 注册）。

## 公开接口（协议面，随实现写入版本矩阵）

- `POST /api/issues/:id/ai-analysis`：必须带 `Idempotency-Key`；统一 `202`，返回 `job_id`、`status`、`coalesced` 与指向任务状态资源的 `Location`。
- `GET /api/issues/:id/ai-analysis`：最近成功分析与当前运行状态。当前运行带布尔字段 `waiting_for_agent`：任务为 `pending`、`eligible_at` 已到期，且没有任何 Agent 的最近心跳在 90 秒内（数据库时钟）时为真。
- `GET /api/issue-ai/jobs/:job_id`（及其尝试、上下文、调用记录子资源；前端活动期定时轮询状态，不提供 SSE 流端点）。
- `GET/PUT /api/projects/:id/ai-config`：项目自动分析策略（仅管理员可写）。
- AI 设置 API 增加 Issue AI 字段与 Provider 强类型字段；连接测试按 Issue AI 的思考、最大输出与超时策略执行，并标明测试从哪一侧发出。
- Agent Token 与 Agent 注册表的管理 API；Agent 端口的 HTTP 绑定（仅 `loa_` Token 可访问）。
- 配置：`ai.agent.mode`、`ai.agent.concurrency`（1–64，默认 1；元数据库为 SQLite 时上限 8）、`ai.agent.lease_duration`（平台侧，默认 30 秒，随领取与续租响应返回）、`ai.agent.lease_renew_interval`（Agent 侧，默认 10 秒；实际间隔不超过平台返回的租约时长的三分之一）。

路径与字段名以实现时仓库既有约定为准，偏离本表时在 PR 里说明。

## 关键行为规则

以下各条是多个任务共同遵守的规则，任务书直接引用。

- **自动任务去重与每日上限**：自动任务以 `lifecycle_event_id` 唯一去重，生命周期事件重投不会产生第二次运行。创建自动任务的事务锁定所属项目行，按数据库时钟统计该项目近 24 小时的自动任务数，超过 `automatic_daily_limit` 则不创建。
- **自动任务沉降窗口**：创建自动任务时，将不可变的 `eligible_at` 与 `context_cutoff_at` 统一设为数据库当前时间加 10 秒（给 SDK 批量导出、外层根 Span 收尾和索引刷盘留出时间），首次尝试仍保留最多 5 秒索引可见性等待；手工任务两者仍为数据库当前时间（0 延迟）。
- **加锁顺序**：设置行、项目行、任务行。创建任务对 `ai_settings` 行加共享锁（PostgreSQL `FOR SHARE`），「关闭并取消」加排他锁；统计每日上限时锁项目行用 `FOR NO KEY UPDATE`，不与错误摄取的外键锁冲突。领取、开始尝试与成功发布不锁设置行，先以条件写锁住任务行，再读开关、写其他行。多行任务更新按 `id` 升序加锁；领取与清扫用 `FOR UPDATE SKIP LOCKED`；取消时先更新任务，再用单独一条语句更新尝试；`DeleteProject` 先锁项目行；成功发布与删除 Issue 之间的死锁按可重试错误处理。
- **取消**：任何取消路径都在同一事务把任务未结算的尝试置为 `cancelled` 并写入 `finished_at`。
- **自动入口的错误处理**：先走告警路径，再创建任务。策略拒绝（全局关闭、项目未开启、超过上限、已有活动任务）不是错误。创建任务遇到瞬时存储错误时先在进程内短重试 3 次，仍失败才把错误返回给生命周期分发以触发重投。普通告警通知的幂等键钉在生命周期事件 ID 上，重投不得重复通知；风暴汇总沿用现有的按时间桶去重，重投跨桶时多一条汇总可以接受。
- **手工限流**：按操作者与项目两级限流，沿用网关的单副本本地限流。现有每分钟 2 次的自动限流由每日上限取代。
- **`max_tokens`**：未设置时，OpenAI 兼容与 Ollama 协议省略该字段；Anthropic 协议要求必填，留空时默认补 `16384` 并写入调用记录；手动配置时允许 `1024–1000000`。
- **分析完成通知**：只有 `trigger = 'automatic'` 的任务可能通知（手工意图合并进自动任务时仍算自动）。成功发布的事务读取项目的 `notify_on_automatic_analysis`，开启则写 `completion_notice_state = 'pending'`。清扫把它规划成平台事件 `issue_ai_analysis`，走与 `new_issue` 相同的渠道解析、静默、抑制与渠道限流，不参与风暴合并；写入发件箱后置为 `enqueued`，没有可用渠道或被静默则置为 `skipped`。通知只含 `ai_summary` 与控制台链接；`ai_summary` 取自该任务成功尝试的结果，不读 `issues` 投影。`regression` 告警不附带旧分析。
- **内部指标**：平台侧记录领取冲突、接管、`lease_lost`、结算结果与完成通知结果；Agent 侧记录续租失败与结算重试。低基数标签，不含任务或所有者标识。
- **同波任务的合入顺序**：数据库基线与生成的 Ent 默认只由 B1 改动，且 B1 排在体检计划的 A1 合入之后；后续切片确需调整时在 PR 里说明，并与同波任务串行合入。同一波里先通过 review 的先合入，后合入的由编排者 rebase；出现非平凡冲突（或需要重新生成 Ent）时开修复轮。

## Wave/Task DAG

每个任务一条分支、一个提交、一个 PR；`dev` 与 `review` 均使用全新独立子线程与 worktree，经独立复审通过后走 PR 与 CI 合入 `main`。合入 `main` 的每一步都必须保持现有行为可用，直到 B8b、B8c 两步切换。

| Wave | 任务 | 交付 | 依赖 |
| --- | --- | --- | --- |
| 1 | B1 数据模型 | 上表全部表、列、索引与删除语义进入 Ent schema 和双方言基线，重新生成 Ent；schema 一致性测试扩展到比较部分索引的 `WHERE` 条件 | 体检计划 A1 已合入 |
| 1 | B2 非流式单次调用执行器 | 基于现有 `internal/ai` 与 `internal/outbound` 用纯 `net/http` 重写约 ~1,000 行 `Execute(ctx, invocation)`（放弃旧流式 r1–r6 分支，不引入官方 Go SDK）：支持 OpenAI 兼容/Anthropic/Ollama 非流式请求、非流式思考内容提取（`reasoning_content`/`thinking`）、`finish_reason`、原始 `usage` 文本、请求 ID、连接/总超时、8 MiB 响应上限、完整文本先脱敏再截断（原文 + URL 编码 + 单层 JSON 转义）、`max_tokens` 规则（Anthropic 默认 `16384`） | 无 |
| 2 | B3 任务存储与状态机 | 创建或合并、幂等键、单活动约束、`lifecycle_event_id` 去重、每日上限、数据库时钟领取与续租、隔离条件写、每纪元一个尝试、幂等结算、`lease_lost`、`prepare_failures`、过期清扫的存储操作、取消、成功发布（含 `completion_notice_state`）、历史删除；事务内读取全局开关；纳入数据库时钟守卫 | B1 |
| 2 | B3b 流事件清理与自动任务 +10s 窗口 | 按 P03 从双方言 `001_baseline.sql`、Ent schema、`internal/meta/issue_ai_jobs.go` 及一致性测试中删除 `issue_ai_attempt_events` 表、`issue_ai_attempts.events_incomplete` 列与 `AppendIssueAIAttemptEvents` 相关代码并重新生成 Ent；在 `CreateAutomaticIssueAIJob` 落实 `eligible_at` 与 `context_cutoff_at` 设为 DB 当前时间 + 10s（手工任务不变） | B3 |
| 2 | B4 设置与策略存储 | `ai_settings` 新字段与 Provider 强类型字段（首个为 DeepSeek 的 `thinking.type` 与 `reasoning_effort`）的存储、校验与管理 API（`automatic_daily_limit` 允许 `1–10000`，`issue_analysis_max_output_tokens` 可空或 `1024–1000000`）；连接测试改用 Issue AI 策略；`project_ai_configs` 的存储操作与双方言测试。**不改** `/api/projects/:id/ai-config` 路由与现有内存策略 | B1、B2、B3b（改基线与 Ent 时先合入 B3b 或串行） |
| 3 | B5 Agent 凭据与注册表 | `loa_` Token 的存储、认证器、创建/吊销 API 与审计；`ai_agents` 注册与心跳存储、列表 API；ADR 0009 凭据表加一行 | B1、B4（同改路由表与权限表，串行合入） |
| 3 | B6 上下文快照 | 固定截止点的聚合、确定性裁剪、省略清单、原子落库；重试复用快照 | B3 |
| 4 | B7 Agent 端口实现 | 平台侧 6 接口端口（无流事件上报）：领取、开始尝试、续租、完成尝试（输出契约、错误分类、退避、预算、发布、拒绝分类）、释放；平台侧清扫；平台侧内部指标；NUL 与非法 UTF-8 清理 | B2、B3b、B4、B6 |
| 5 | B8a 内嵌 Agent 与关闭取消 | 进程内 Agent 循环（启动、提交后唤醒、30 秒兜底、并发上限、领取即续租、关闭即取消在途请求、结算背压，无 250ms 流事件缓冲）；装配进服务端并启动平台侧清扫；引入 `ai.agent.concurrency` 与租约配置；「关闭全局 AI 并取消活动任务」同事务操作。B9 之前所有拓扑都内嵌。此时没有入口创建任务，对外行为不变 | B5、B7 |
| 6 | B8b 自动入口切换 | `new_issue` 改为创建持久任务（去重、每日上限、+10s 沉降窗口、错误处理规则）；`/api/projects/:id/ai-config` 改为读写 `project_ai_configs`、仅管理员可写、默认关闭；删除进程内队列与内存策略（修复体检报告 2.1）。`notify_on_automatic_analysis` 在 B11 之前不对外暴露。旧的同步手工路径暂留，写投影时把 `ai_analysis_job_id` 置空 | B8a |
| 7 | B8c 手工入口切换 | 手工 `POST` 统一 `202`（幂等键、两级限流、审计）；`GET /api/issue-ai/jobs/:job_id` 与 Issue GET 上的当前运行字段；现有 Issue 卡片、API 客户端与 mock 改到新契约；删除同步路径 | B8b |
| 8 | B9 外置 Agent | 6 接口端口的 HTTP 绑定与客户端、`lazy-observe agent` 子命令、`ai.agent.mode` 与拓扑推导、HTTPS 与 Token 文件要求、轮询间隔与退避、Agent 侧指标、Helm 可选 Deployment 与 `NOTES.txt`、部署文档、连接测试的发起侧标注、`mise run e2e-ha` 覆盖；端口路由的越权矩阵测试 | B8c |
| 8 | B10 读取接口 | 纯 REST 读取接口：尝试、非流式思考、上下文快照、省略清单、调用记录、当前运行的 `waiting_for_agent`、秘密排除（无 SSE 端点） | B8c |
| 8 | B11 历史清理与完成通知 | 历史保留期清理（保留最近成功投影，跳过完成通知仍为 `pending` 的任务）；完成通知的规划（注册进平台侧清扫）与入队；对外暴露 `notify_on_automatic_analysis` | B8c |
| 9 | B12 Issue 页界面 | 最近成功分析与当前运行分开展示、活动期轻量定时轮询、完成后展示结构化卡片与可折叠思考/终态诊断/上下文与省略清单/调用记录、无 Agent 时的说明；`agent_unavailable` 的文案为「24 小时内未被执行（没有可用 Agent 或排队过长）」 | B10 |
| 9 | B13 设置界面 | AI 设置页的 Issue AI 字段与 Provider 强类型控件、Agent Token 与 Agent 列表、项目自动分析策略与通知开关 | B4、B5、B9、B11 |
| 10 | B14 独立门禁与文档 | Issue AI 独立 E2E mise 任务（内嵌路径，假 Provider）、用户文档与版本矩阵收尾、逐条核对规格 | 全部 |

Wave 8 的三个任务都会动路由表与版本矩阵，按上面的合入顺序规则处理；Wave 9 的两个界面任务共用 i18n 与 API 客户端文件，同样处理。

## 各任务的验收要点

- **B1**：`mise run migration-check`、`mise run ent-generate-check`、`mise run test-meta-pg` 通过；部分唯一索引在两种方言下都拒绝第二个活动任务；表里有数据时，删除项目、已关闭 Issue 的保留期清理和按任务删除历史在两种方言下都成功，且投影保留、`ai_analysis_job_id` 置空。
- **B2**：表格测试覆盖三种协议的非流式请求映射、`max_tokens` 规则（含 Anthropic 默认 `16384`）、非流式思考内容提取、`finish_reason`、原始 `usage` 文本保真、请求 ID、连接/总超时与 8 MiB 上限；完整响应与错误文本在截断前先脱敏再截断（原文、URL 编码、单层 JSON 转义）；执行器不重试、不读任务、不引入官方 Go SDK。
- **B3**：双方言测试覆盖并发创建只产生一个活动任务、相同与不同幂等键及跨 Issue 复用返回冲突、同一 `lifecycle_event_id` 在首个任务终态后重投不再创建、两个并发创建不会同时越过每日上限、领取顺序、未到期重试不阻塞就绪任务、数据库时钟偏移下不提前接管、取消后同纪元的完成被拒、重复完成返回首次结果且不二次结算、同纪元重复开始尝试返回同一尝试、被拒的写入留有警告日志、`lease_lost` 消耗预算、`prepare_failures` 推迟并在第 10 次后终止、全局关闭与创建的竞态不留下活动任务、取消运行中的任务后没有遗留的 `running` 尝试且对它的提交返回「已取消」、释放不改变 `eligible_at`、已超过 24 小时期限的 `pending` 任务不会被领取而是被终止、失败刷新不清空最近成功投影。
- **B3b**：`mise run migration-check`、`mise run ent-generate-check`、`mise run test-meta-pg` 通过；仓库中不再存在 `issue_ai_attempt_events` 表、`events_incomplete` 列与 `AppendIssueAIAttemptEvents` 接口；双方言测试验证自动任务创建时 `eligible_at` 与 `context_cutoff_at` 均为 DB 当前时间 + 10 秒、手工任务仍为 DB 当前时间。
- **B4**：全部数值边界与默认值（含 `automatic_daily_limit` `1–10000`、`issue_analysis_max_output_tokens` 可空或 `1024–1000000`）；Provider 未声明的字段被拒绝；连接测试使用 Issue AI 策略；项目策略存储默认关闭、可持久化；现有 `/api/projects/:id/ai-config` 行为与 RBAC 测试不变。
- **B5**：`loa_` 认证器只认 `loa_`；吊销立即生效；明文只返回一次且不进日志与审计。
- **B6**：超预算的混合证据按固定优先级裁剪，省略清单逐类给出候选、纳入、省略的条目数与字节数；截止点之后的事件不进入快照；提交失败不留下半份快照。
- **B7**：每个真实模型请求有且只有一个持久尝试，丢失「开始尝试」的响应后重试不多消耗预算；错误分类与规格逐项一致；结构化输出修复经新纪元消耗预算；陈旧纪元、已取消、已结算的完成被正确处理；含 NUL 的 Provider 输出在两种方言下结果一致；清扫在没有任何 Agent 时也能把过期的 `running` 任务结算掉；连续准备失败的任务不会饿死其他任务；「开始尝试」的响应丢失后管理员切换 Provider，重放不会把新密钥与旧端点一起返回；尝试 1 因 `lease_lost` 回到 `pending` 后长期没有 Agent，任务会终止，之后的手工刷新能创建新任务；遥测内容只出现在带分隔的数据消息里、不进入系统提示词，含指令的遥测不改变输出契约校验。
- **B8a**：内嵌 Agent 用假 Provider 跑通领取到发布；进程重启后任务恢复执行；平台明确拒绝时 Agent 退出背压并继续领取，协议版本不匹配时保留响应继续重试，续租遇到版本不匹配不算续租失败（用假端口验证，内嵌 Agent 自身不会版本不匹配）；「开始尝试」连续失败达到上限后 Agent 放弃该任务并由租约过期计入 `prepare_failures`；`ha` 拓扑在 B9 之前同样由内嵌 Agent 执行；两个副本下「关闭」与「创建」竞态后没有活动任务，重新开启不复活；此切片合入后对外行为与现有测试不变。
- **B8b**：项目未开启时没有自动任务；瞬时存储错误在进程内重试耗尽后触发生命周期重投，普通通知不重复（风暴汇总按时间桶去重）；策略接口不含 `notify_on_automatic_analysis`；`member` 写策略得到 `403`；仓库里不再有进程内队列和内存策略；重启后策略保留。
- **B8c**：阻塞的假 Provider 返回前手工请求已得到 `202` 且 `Location` 可读；缺少幂等键被拒绝；仓库里不再有同步模型调用路径；关闭 AI 模块不影响 Issue 摄取与告警测试。
- **B9**：`ha` 拓扑下网关不调模型；外置 Agent 经 HTTP 完成一次完整分析；Agent 中途被杀后另一个 Agent 接管且旧 Agent 的迟到提交被拒；协议版本不匹配的调用被拒并给出明确错误；`loa_` 不能访问 Agent 端口以外的任何路由，其他三类 Token 与会话不能访问 Agent 端口；非回环的明文平台地址默认被拒；经 HTTP 复测版本不匹配下的结算背压；显式 `external` 且元数据库为 SQLite 时，单个 Agent 同时持有的任务数受平台限制。
- **B10**：查看者可读、不消耗 AI 容量；非流式思考内容、上下文快照、省略清单与调用记录经纯 REST 返回且无 SSE 端点；没有存活 Agent 且任务就绪时 `waiting_for_agent` 为真；任何读取结果都不含凭据、纪元或所有者标识。
- **B11**：缩短保留期会清理已有历史但保留最近成功投影，完成通知仍为 `pending` 的任务不被清理；通知发出前又有一次手工刷新成功时，通知里的摘要仍是该自动任务自己的结果；完成通知默认关闭、幂等、在「发布成功后、入队前」崩溃仍会补发，失败不影响任务终态；`regression` 不带旧分析。
- **B12、B13**：按 `DESIGN.md`；`mise run web` 通过；设置页不提供 JSON 编辑器。
- **B14**：新门禁可独立运行与失败；`mise run e2e` 在全局 AI 关闭时仍通过。

## 最终验证

- [x] `mise run fmt-check`、`mise run vet`、`mise run test`、`mise run lint`
- [x] `mise run migration-check`、`mise run ent-generate-check`、`mise run test-meta-pg`
- [x] `mise run web`、`mise run docs-build`
- [x] `mise run e2e`、`mise run e2e-restart`、`mise run e2e-ha`（含外置 Agent）
- [x] `mise run e2e-issue-ai`（独立内嵌 Agent 旅程）
- [x] `mise run helm-lint`、`mise run helm-template-test`、`mise run workflow-check`
- [x] 逐条核对规格的用户故事、设置、上下文、持久执行、界面与范围外决策，每条至少有一个公开契约或真实产品断言覆盖
- [x] 未修改 `.agents/docs/requirements.md`；没有发布前旧 schema 或旧 API 的兼容层

### 规格核对索引

| 用户故事与决策 | 可复核的断言或契约 |
| --- | --- |
| 1 重试、设置与模型调用 | `TestAISettingsIssueAnalysisLimits`、`TestAIConnectivityIssuePolicy`、`TestExecutorRequests`、`TestExecutorResults`、`TestExecuteTimeouts`、`TestExecuteBoundedResponses`、`TestPortClassification` 覆盖三协议参数、默认值、超时与上限、错误分类和退避。`TestPortReplayAndRepair` 验证修复消耗预算、逐次热读取和指令隔离。 |
| 2 历史保留 | `TestAISettingsInheritedHistoryRetention`、`TestIssueAIJobsCleaner` 和 `TestIssueAIJobHistoryDeletionAndCompletionNotices` 验证继承、缩短保留期、跳过待通知任务及保留最近成功投影。 |
| 3 手工触发与权限 | `TestIssueAIManualAdmission`、`TestIssueAIManualLimits`、`TestIssueAIManualIsolation`、`TestIssueAIEmbeddedE2E` 覆盖审计、限流、跨项目权限、异步 202、幂等冲突、合并与失败刷新。 |
| 4 读取、上下文与隐私 | `TestIssueAIReadAPI`、`TestIssueAIReadAPIBoundaries`、`TestIssueAIReadAPIUnavailable`、`TestContextOmissionManifestValidation` 验证 REST 读取和异常清单。`TestSnapshot*` 覆盖截止点、索引等待、项目隔离、裁剪、原子提交与重用。`TestExecutorMasksValues`、`TestExecuteErrorRedaction` 和独立 E2E 验证脱敏、思考、原始用量与未知 token。 |
| 5 全局开关 | `TestIssueAIJobDisableRaceWithCreateLeavesNoActiveJob`、`TestIssueAIJobCancelRunningCancelsAttempt`、`TestIssueAIDisableCASRollback` 与独立 E2E 覆盖并发关闭、回滚、迟到结果与重新开启。 |
| 6 项目策略 | `TestIssueAIProjectConfig`、`TestIssueAIAutomaticIntake`、`TestIssueAIAutomaticLifecycleRedelivery`、`TestIssueAIJobConcurrentDailyLimit`、`TestIssueAIJobSettlingWindow` 覆盖双开关、生命周期去重、滚动上限和沉降窗口。项目开关只管未来新 Issue 的契约见版本矩阵。 |
| 7 持久执行 | `TestAgentEmbeddedPublishAndRestart`、`TestIssueAIJobClaimOrderBackoffAndPerAgentCap`、`TestIssueAIJobFenceMatrixAndAllRejectionWarns`、`TestSweeperNoAgents`、`TestAgentPortTakeover` 和 `TestAgentPortBackpressure` 验证重启、领取与租约、无 Agent 清扫、HTTP 接管与结算背压。HA E2E 验证外置进程与跨副本发布。 |
| 8 Agent 管理 | `TestAIAgentConfig`、`TestAIAgentManagementAndRevocation`、`TestAgentPortIsolation`、`TestAgentPortClientErrors`、`TestIssueAIWaitingForAgent`、`TestIssueAIJobPendingPast24HoursTerminatedNotClaimed` 覆盖拓扑、凭据隔离、协议、心跳与等待期限。 |
| 9 通知 | `TestIssueAICompletionNotice*`、`TestIssueAIAnalysisIsAttachedToPlatformNotification` 和独立 E2E 覆盖通知开关、自动任务自身摘要、静默与抑制、重放、删除、回归告警与控制台链接。 |
| 界面与范围边界 | `web/e2e/observability.spec.ts`、`web/e2e/ai-settings.spec.ts`、`web/src/lib/api/ai-contract.test.ts` 验证运行态轮询、终态诊断、结构化控件和权限。核心 E2E 全程关闭 AI。快照类别、六操作端口、非流式调用及只读 DTO 限定证据、调度与输出范围，无工具调用工作流、任务级用量与计费、流事件或旧同步兼容入口。 |

## 执行日志

| 时间 | 动作 | 结论 |
| --- | --- | --- |
| 2026-12-20 | 负责人确认重启 `#369`：单进程拓扑内嵌 Agent、`ha` 拓扑外置 Agent；每个任务走 PR 和 CI | 写入 ADR 0019 与本计划 |
| 2026-12-20 | 设计独立审查第 1 轮：`CHANGES_REQUESTED`，11 条阻塞（隔离条件、开始尝试幂等、无 Agent 时的恢复、背压退出、全局开关一致性、自动入口去重、完成通知记账、删除语义、Anthropic `max_tokens`、B4 与 B8 的拆分） | 全部采纳并改写 ADR 0019、规格与本计划 |
| 2026-12-20 | 设计独立审查第 2 轮：`CHANGES_REQUESTED`，第 1 轮 11 条中 9 条已解决；3 条阻塞（重放「开始尝试」缺字段且可能把新密钥发往旧端点、首次尝试后 Agent 消失的任务永久 `pending`、取消后尝试仍为 `running`），另有 13 条非阻塞 | 全部采纳：尝试记录补端点等字段并加 `configuration_changed`、24 小时期限改按 `eligible_at`、尝试增加 `cancelled` 状态；同时落定加锁顺序、准备失败上限、按尝试的 SSE、`waiting_for_agent` 与清扫注册点 |
| 2026-12-20 | 设计独立审查第 3 轮：`APPROVED`，无阻塞项；11 条非阻塞建议各自指定了承接任务 | 逐条写入本计划与 ADR 0019：领取时终止超期任务、续租遇版本不匹配可重试、多行更新的加锁细则、尝试表补 `error_message`/`http_status`、「开始尝试」重试出口、提交携带 `events_incomplete`、SSE 末批不丢、通知摘要取自任务自身、平台侧执行 SQLite 并发上限 |
| 2026-12-20 | 设计经 PR [#476](https://github.com/eimsound/lazy-observe/pull/476) 合入（`340895b`） | B0 完成 |
| 2026-12-20 | B2 `dev` r1（`b486905`）→ `review` r1：`CHANGES_REQUESTED`，9 条阻塞（推理与正文通道交替时密钥泄漏；密钥以 JSON 转义形式或在 Ollama 原始用量里未被脱敏；连接超时被报成总超时；连接阶段可达两倍上限；`stream_options` 被拒后的隐式重发触发条件过宽；响应头之后失败时丢失状态码等事实；`Retry-After` 溢出为负；非流式 JSON 被当作空的成功结果；11 个变异未被测试发现），另有 14 条非阻塞 | `dev` r2 |
| 2026-12-20 | B2 `dev` r2（`744b1a4`）完成：开发方报告 24 条全部修复、13 个变异全部被新测试发现；`fmt-check`、`vet`、`lint`、`test`、`-race`、`-count=10` 均首次通过。接口变化：密钥改为不可打印的 `Secret` 类型，新增 `InvocationSpec.Validate()`、`Refusal` 与 `StreamUsageRejected`，移除可注入的 HTTP 客户端 | `review` r2 |
| 2026-12-20 | B2 `review` r2：`CHANGES_REQUESTED`。通道交替脱敏（3 万次随机测试）、JSON 转义脱敏、超时归因、`Retry-After`、协商重发与响应头后的事实保留均经复审确认；6 条阻塞：密钥类型放在未导出字段里时仍会被 `fmt` 打印出明文；`finish_reason` 原值未脱敏、脱敏之后的清洗步骤会把百分号编码还原成密钥；正文字段形状不认识时被静默丢弃并报告成功（第 2 轮引入）；仅凭 `Content-Type: application/json` 就按非流式读取，带该头的 SSE 流全部失败（第 2 轮引入）；`finish_reason` 后的宽限计时不重置，仍在输出的流被截断并报告成功；6 个变异未被测试发现。复审方门禁通过，`-count=10` 首次因包内既有的已知抖动失败、重跑通过 | `dev` r3 进行中（最后一轮，同时变基到 `07f0498`）；编排者决定：承载答案的字段形状不认识即报 `malformed_stream`，本轮不解析内容分片数组；按响应体首个非空白字节判定流式与否 |
| 2026-12-20 | B2 `dev` r3（`329a17d`，基于 `07f0498`，最后一轮）完成：开发方报告第 2 轮 6 条阻塞与 8 条非阻塞全部修复，只动 `internal/ai`；`fmt-check`、`vet`、`lint`、`test`、`-race` 通过，`-count=20` 第 1 次只失败在已知的既有抖动用例，第 2 次通过。未做：解析到多个地址且首个地址无响应时耗尽连接超时的问题，属于 `internal/outbound`，不在本切片范围 | 启动 B2 `review` r3（最后一轮）。本轮口径：密钥类型经间接层隐藏；脱敏是每条输出路径的最后一步；承载答案的字段严格解码，可选事实宽松解码；流式与单条 JSON 由响应体判定；OpenAI 兼容流在答案完整后短暂等待用量帧，完整答案不因尾部故障被丢弃。多地址拨号问题记为 `internal/outbound` 的后续项 |
| 2026-12-20 | B2 `review` r3（`329a17d`，最后一轮）：`CHANGES_REQUESTED`。第 2 轮发现除一条外均确认已修；13 份按真实供应商形态构造的响应全部成功；三个读取器各模糊测试 3 分钟无 panic；门禁通过（`mise run test` 首次只失败在其他工作树占用端口 23428，既有抖动用例在基线上同样抖动）。阻塞 5 条：响应体摘录在脱敏之前按 4096 字节截断，跨截断点的密钥泄漏 63 字节中的 62 字节（第 3 轮回归）；先清洗后脱敏的顺序使含特殊字符的密钥原样匹配失效，42 种位置泄漏（第 3 轮回归）；`finish_reason` 之后的容错过宽，形状错误的合法 JSON 或回调过慢会把截断的答案报成成功；去掉错误路径最终脱敏的变异通过全部测试；服务端在完整响应后多发字节时，标准库会把含密钥的内容写进进程日志（第 1、2 轮与主线旧客户端同样如此）。非阻塞 9 条 | **B2 按轮数上限暂停，已向用户报告。** Issue AI 后续切片（B3 起）顺延；复审给后续切片的接口注意事项已记入编排笔记 |
| 2026-12-20 | 用户决定 B2 放行第 4 轮（只修阻塞项，范围卡死；仍不通过则再次暂停）。B2 `dev` r4 已启动（全新子线程与工作树，先变基到 `main` `e575bdc`）：摘要先脱敏再截断；脱敏与清洗的顺序改为脱敏、清洗、再脱敏；收紧 `finish_reason` 之后的容错，并让宽限计时在处理帧期间停表；补 `finalizeExecuteError` 的测试；`DisableKeepAlives` 仅在不破坏现有测试时采用。第 3 轮的开发工作树已回收，分支保留。 |
| 2026-12-20 | B2 `dev` r4（`6b4cf29`，基于 `e575bdc`，只动 `internal/ai`）完成：变基无冲突。开发方报告第 3 轮 4 条阻塞全部修复：摘要改为多读取一段（上限随密钥长度推导，封顶 1 MiB）后先脱敏再截断，截断不切开 UTF-8 字符或脱敏标记；清洗与脱敏的顺序改为脱敏、清洗、再脱敏；`finish_reason` 之后只容忍“语法无效且是连接结束前最后一段数据”的尾帧，形状不对的合法 JSON 一律报错；宽限计时在处理帧（含回调）期间停表、之后重新计时；补上 `finalizeExecuteError` 的测试。`DisableKeepAlives` 试过后撤回（会破坏回调出错时及时中断流），该项按约定留作后续。自报门禁：`fmt-check`、`vet`、`lint`（第 2 次）、`test`（第 3 次，前两次只失败在端口 23428 被占）、`-race -count=5` 通过；`-count=20` 两次各只失败在已知的既有抖动用例。本轮改动量不小（两个源文件约 500 行、测试约 850 行），已启动全新第 4 轮复审并要求重点审新增代码。 |
| 2026-12-20 | 体检计划 A1 已合入 `main`（`b37f0a9`），B1 的前置条件满足。B1 `dev` r1 已启动（全新子线程与工作树）：按「数据模型」一节把全部表、列、约束、索引与删除语义写入 Ent schema 和双方言基线并重新生成 Ent，把 schema 一致性测试扩展到比较部分索引的 `WHERE` 条件；只新增、不改现有行为，不实现任务存储与任何 HTTP 接口。已知 B1 会与体检计划的 A6 变基轮、A8 在基线和生成代码上冲突，后合入的一方需变基并重新生成 Ent。 |
| 2026-12-20 | B2 `review` r4（`6b4cf29`）：`CHANGES_REQUESTED`，**B2 在第 4 轮再次暂停，已向用户报告**。第 3 轮的 N3、N4 确认已修，N5 按约定撤回；N1 对原文与 JSON 转义形式已关闭（428,904 例，仅百分号编码形式仍有失败）；门禁除已知抖动外通过。阻塞 4 条：（1）传输错误分类处仍是先清洗后脱敏，含 `|`、`;` 等字符的密钥经畸形响应头回显后在 `Error()` 中泄露大半，且本轮新增的文档注释称该形式已覆盖；此代码自第 1 轮起未变，此前未测到。（2）本轮引入的回归：Ollama 响应体在 4096 至 6400 字节后停住时，原先立即返回 `malformed_stream`，现在为等待多读的字节而拖到总超时，错误类别变为 `total_timeout` 且摘要为空。（3）N1 残留：URL 路径里百分号编码的密钥跨过预览的 4096 字节边界时留下明文片段；上一轮行为相同，文档已把该形式列为不覆盖，复审说明可由编排者判定为范围外。（4）3 个会带回 N1 的变异体存活，需补两种形式的边界测试。非阻塞：1 MiB 读取上限处先截断后脱敏、超长密钥、两处注释不准确等。复审另给出后续任务须知的 5 条调用契约。B3 只依赖 B1，可继续；B4 需等 B2。 |
| 2026-12-20 | B1 `dev` r1（`e8ae98c`，基于 `b37f0a9`）完成：新建 `issue_ai_jobs`、`issue_ai_job_requests`、`issue_ai_context_snapshots`、`issue_ai_attempts`、`issue_ai_attempt_events`、`project_ai_configs`、`ai_agent_tokens`、`ai_agents`，新增 `issues.ai_analysis_job_id` 与 `ai_settings` 的 7 列；删除语义用数据库级联，`DeleteProject` 另加显式删除（并在 PostgreSQL 上新增一次对项目行的 `FOR UPDATE`）；枚举在 `internal/meta/issue_ai_types.go` 定义一次并由测试与 Ent、两份基线对齐；一致性测试新增对部分索引 `WHERE` 条件的三处比较。手写改动 17 个文件，生成代码 80 个文件，无依赖变化。开发方自报 `ent-generate-check`、`migration-check`、`fmt-check`、`vet`、`lint`、`test`、`test-meta-pg`、`e2e-ha`、arm64 构建通过；`-race -count=3` 首次因 `/tmp` 空间不足链接失败、换目录后通过；**`mise run e2e` 未通过**：两次运行及一次直接运行都只失败在端口 23428 被其他工作树占用，已要求复审取得一次干净结果。开发方在计划之外新增了若干列（规范化的 token 计数、`tool_calls` 等）并给任务与尝试加了多列行级约束，已要求复审逐列对照计划，并把计划中的每个状态转移在两种方言上实际执行一遍。已启动全新复审。 |
| 2026-12-20 | B1 `review` r1（`e8ae98c`）：`CHANGES_REQUESTED`（第 1 轮，共 3 轮）。表结构对照计划完整，两种方言各 71 步状态机探测无差异，24 个计划内或外键查询全部走索引，删除语义正确，33 个变异体杀死 28 个，全部门禁通过（`mise run test` 第二次通过，首次为 23428 端口）。唯一阻塞项：`DeleteProject` 新加的 `SELECT … FOR UPDATE` 项目行锁在 PostgreSQL 上与现有事务死锁（`CommitNativeAlertEvaluation` 带通知、`RecordPlatformErrorRates`、`CheckPlatformErrorRateRecoveries`：`main` 上 3/3 正常，本提交 3/3 报 40P01，改成 `FOR NO KEY UPDATE` 后正常）；`CommitPlatformAlertTransition` 在 `main` 上同样死锁，属既有问题。非阻塞：PostgreSQL 上 `issue_ai_attempt_events.id` 为 32 位；`issue_analysis_max_output_tokens` 与 `automatic_daily_limit` 在两种方言接受的范围不同；`http_status` 约束 100–599 过窄；一致性测试有 5 个存活变异体。已启动全新的 `dev` r2 子线程：变基到 `main`（`166ccd1`，两份基线保留双方并重新生成 Ent），改用 `FOR NO KEY UPDATE` 并补 PostgreSQL 回归测试，事件表 id 与两个设置列改为 64 位，`http_status` 放宽到 100–999，补测试杀死三个只改 PostgreSQL 基线的变异体；`updated_by` 默认空串沿用现有约定不改。审查方给 B3–B11 的注意事项已存入私有笔记，供后续任务简报引用。 |
| 2026-12-20 | B1 `dev` r2（`773fa8a`，基于 `166ccd1`）完成：变基时两份基线保留双方，`mise run ent-generate` 后工作树干净；`DeleteProject` 的项目行锁改为 `FOR NO KEY UPDATE`，新增 PostgreSQL 回归测试 `TestPostgresDeleteProjectLockNoDeadlockAndSerializes`（恢复 `FOR UPDATE` 时三个并发场景均报 40P01，修复后四个子测试通过）；PostgreSQL 上 `issue_ai_attempt_events.id`、`issue_analysis_max_output_tokens`、`automatic_daily_limit` 改为 `BIGINT`（Ent 字段相应改为 `int64`）；`http_status` 约束放宽到 100–999；新增 `TestPostgresIssueAIColumnTypesMatchEntSchema`，三个只改 PostgreSQL 基线的变异体均被杀死。编排方核对：单提交、无 AI 署名，相对上一轮手写文件只有 9 个有变化，另有 21 个生成文件，未动依赖、`web/`、`sdk/`、`docs/`。开发方门禁全部通过且均为首次运行通过：`ent-generate-check`、`migration-check`、`fmt-check`、`vet`、`lint`、arm64 构建、`mise run test`（38 个包）、`test-meta-pg`、`-race -count=3`、`e2e`（339 秒）、`e2e-ha`。已启动全新的 `review` r2 子线程。后续任务须知的 Go 类型变化：`IssueAIAttemptEvent.ID` 为 `int64`，`AISetting.IssueAnalysisMaxOutputTokens` 为 `*int64`，`ProjectAIConfig.AutomaticDailyLimit` 为 `int64`。 |
| 2026-12-20 | B1 `review` r2（`773fa8a`）：`CHANGES_REQUESTED`（第 2 轮，共 3 轮）。生产代码与表结构确认正确：三个死锁复现各 3/3 正常、与 `main` 相同，恢复 `FOR UPDATE` 则报 40P01；压力下 `DeleteProject` 的死锁率与 `main` 持平；按 B3 的方式建任务在任何顺序下都不留孤儿；事件 id、两个设置列、`http_status` 在两种方言行为一致；46 个变异体杀死 43 个；全部门禁首次通过（含 `e2e` 346 秒）。唯一阻塞项在新增的回归测试 `TestPostgresDeleteProjectLockNoDeadlockAndSerializes`：(a) 失败路径上延迟清理先执行 `DROP TRIGGER` 再释放闸门，会永久挂起到测试超时；(b) 子测试 `Serializes_with_FOR_NO_KEY_UPDATE_holder` 在把项目行锁整条删掉后仍然通过。审查方验证过约 16 行的修法。已启动全新的 `dev` r3（末轮）子线程，只允许改这一个测试文件。审查方给后续任务的补充：B3 建任何任务（含手动）前都要先以 `FOR NO KEY UPDATE` 锁项目行，否则创建方可能收到 40P01；B4 数据库无上限，API 上限由 B4 决定，超过 2^53 的值在 JavaScript 里丢精度；B5 心跳用 `INSERT … ON CONFLICT` 会每次消耗一个 `ai_agents.id`，应先更新；B7 状态码 100–999 可直接存，其余写 NULL。 |
| 2026-12-20 | B1 `dev` r3（末轮，`3699859`，基于 `166ccd1`）完成：只改 `internal/meta/issue_ai_schema_test.go`（+34/−3）。(a) 延迟清理先释放闸门并取消上下文再 `DROP TRIGGER`，注入提前返回或 11 秒延迟后测试在约 10.3 秒正常失败，不再挂起（修复前挂到超时）；(b) 串行化子测试新增一条通知渠道，并在 `DeleteProject` 被阻塞时由持锁事务执行 `SELECT … FROM notification_channels … FOR UPDATE NOWAIT`：有锁时通过，把锁删掉则报 55P03 失败；(c) 第二道屏障加上 `pg_blocking_pids` 条件。编排方核对：相对 `773fa8a` 的差异只有这一个文件，提交说明逐字节相同，单提交、无 AI 署名。开发方门禁：`fmt-check`、`vet`、`lint`、`ent-generate-check`、`migration-check`、`test-meta-pg`、该测试 `-race` 20 轮、`-race -count=3` 通过；`mise run test` 前两次因 23428 端口失败，在私有网络命名空间内单跑 `internal/embed` 通过，第三次整体通过；`e2e`、`e2e-ha` 本轮未跑（非测试代码与上一轮相同，由 PR 的 CI 覆盖）。已启动全新的终审子线程，范围限定在这一个测试文件的差异。 |
| 2026-12-20 | B1 终审（第 3 轮，`3699859`）：`APPROVED`，无阻塞项。上一轮两处均确认修复：注入提前返回或 11 秒延迟后四个子测试各在约 10.2 秒正常失败（上一轮的测试挂到超时）；删除项目行锁后串行化子测试以 55P03 失败（上一轮的测试仍通过）。另外强制的 7 种失败路径都及时失败且不残留触发器、函数、咨询锁；`-race` 下 30/30，限两核 10/10；差异确认只有一个测试文件；`fmt-check`、`vet`、`lint`、`ent-generate-check`、`migration-check`、`mise run test`、`test-meta-pg`、`-race -count=3` 均首次通过，`e2e`、`e2e-ha` 按约定未重跑。非阻塞遗留：把锁挪到 `notification_channels` 删除之前的变异体存活（仍满足计划的锁顺序，给首个被删的 `notification_outbox` 加一行即可补上）；提前失败时要等满 10 秒且报的是屏障超时而非根因。已开 PR [#482](https://github.com/eimsound/lazy-observe/pull/482)，等待 CI。 |
| 2026-12-20 | PR [#482](https://github.com/eimsound/lazy-observe/pull/482)（B1）CI 通过（13 项成功、7 项按变更面跳过、0 项失败，必过检查 `ci-ok` 通过；其中三组网关 E2E、同数据目录重启、HA E2E 与 PostgreSQL 元数据测试均成功，补上了终审未在最终提交上重跑的 `e2e`、`e2e-ha`），以 rebase 合入 `main`（`f61e9a4`，树与已复审提交一致）；工作树与本地、远端切片分支已回收。**B1 完成。** 与新 `main` 试合并：A7 r2、A2 r4、A4 r4、A10 r3、B2 r4 无冲突；A8 r3 在两份基线与 `schema_consistency_test.go` 冲突（放行后需变基）。已启动 B3（任务存储与状态机）`dev` r1 子线程（基于 `f61e9a4`），任务书带上了 B1 三轮复审给出的全部注意事项。B4 仍被 B2 阻塞。 |
| 2026-12-20 | B3 `dev` r1（`072c97c`，基于 `f61e9a4`，分支 `slice/b3-issue-ai-job-store-r1`）完成：单提交 8 个文件——`internal/meta/issue_ai_jobs.go`（新增，任务创建/领取/上下文快照/开始尝试/准备失败/追加事件/续租/结算/释放/清扫/取消/全量取消/历史删除/完成通知流转与只读查询）、`issue_ai_jobs_test.go`、`issue_ai_types.go`、`store.go`（`DeleteProject` 在项目行锁之后、子表删除之前调用 `lockProjectIssueAIJobsTx`）、`scripts/check-alert-lease-clock`（守卫新增 `issue_ai_jobs`、`ai_agents` 两张表及 `eligible_at`/`lease_until`/`last_heartbeat_at`/`created_at`/`finished_at` 列）、`AGENTS.md` 与 ADR 0010 表清单；未改 schema、生成代码与依赖。编排方核对：恰好一个提交、无 AI 署名；与 A7 r3、B2 r4 试合并无冲突。开发方自报门禁（未经复审独立验证）：`fmt-check`、`vet`、`lint`、`ent-generate-check`、`migration-check`、`mise run test`、`test-meta-pg`、`-race -count=5 ./internal/meta/... ./internal/issueai/...`、新测试带 PostgreSQL 的 `-race` 20 次、arm64 构建、`e2e-ha` 通过；`mise run e2e` 因端口 23428 被占退出码 1，改在 `unshare -rn` 私有网络命名空间内跑 `scripts/e2e.sh` 通过。已启动全新 opus 复审 r1（第 1 轮，共至多 3 轮）：两种方言真实并发事务验证围栏、锁序、数据库时钟、预算记账、发布与取消，并核对开发方所用咨询锁键 7304 是否与既有生产键冲突、`DisableGlobalAIAndCancelIssueAIJobs` 是否越层写设置。 |
| 2026-12-21 | B3 复审 r1（`072c97c`）：`CHANGES_REQUESTED`。核心状态机成立（复审方自建并发探针：1000 任务 × 8 领取者无重复领取、14 工作者随机交错 25 秒两种方言 0 违例、围栏矩阵全部拒绝且行不变并各留一条 Warn、每日上限精确、禁用后无活动任务；全部门禁首次通过，含 `e2e`、`e2e-ha`）。阻塞项 7 条：(1) PostgreSQL 上历史删除经外键 `SET NULL` 以 `(finished_at, id)` 顺序锁 `issues`，与错误摄入的 `(project_id, fingerprint)` 顺序相反，摄入拿到裸 `40P01`（违反 P09）；(2) 历史删除、禁用并取消与 Issue 删除互相死锁且未类型化；(3) `AppendIssueAIAttemptEvents` 把存储错误报告成 `stale_epoch` 且 `err == nil`（比较在错误检查之前）；(4) 按 Agent 的领取咨询锁与管理员角色锁共用命名空间 7304；(5) 输入校验方言不一致并泄漏驱动错误（孤立代理对、超范围 JSON 数字、32 位列越界、超长幂等键）；(6) 生命周期事件合并进活动手工任务后重投会创建第二个任务；(7) 测试未守住若干保证（去掉 `claim_epoch` 围栏、重放多计 `attempts_used`、取消全部后尝试仍 `running`、去掉 `SKIP LOCKED`、去掉 `lockProjectIssueAIJobsTx` 等变异体存活；`context_cutoff_at` 绑定宿主机时间未被守卫拦截）。90 个变异体杀死 41、存活 49。编排方裁决：历史删除改为绝不等待行锁（任务与 `issues` 均 `SKIP LOCKED`，锁不到的留给下一批）；其余 PostgreSQL 写操作统一把 `40P01` 包成 `ErrIssueAIRetryableDeadlock`；接受两类残余死锁并写入函数注释——成功发布对 Issue 删除（计划已接受）、取消全部活动任务对多 Issue 批量删除（对方事务可能成为牺牲者，两侧均可重试）；合并进无生命周期 ID 的活动任务时在同一事务内补记事件 ID；咨询锁改用 7305；`already_settled` 返回当前状态、成功结算遇全局关闭返回 `ai_disabled` 维持不变。终态原因 `budget_exhausted`、`user_cancelled`、`ai_disabled` 为本任务新增词汇，随最终文档 PR 补入计划与 ADR。已启动全新 `dev` r2（第 2 轮，分支 `slice/b3-issue-ai-job-store-r2`，基于 `072c97c` 修订为单提交）。复审方给后续任务的注意事项已存档供 B6–B11 任务书引用。 |
| 2026-12-21 | B3 `dev` r2（`6fcb2d5`，仍为 `f61e9a4` 上的单提交，分支 `slice/b3-issue-ai-job-store-r2`）完成。编排方核对：恰好一个提交、无 AI 署名；相对 r1 改动 9 个文件，`store.go` 与 r1 相同，未动基线、生成代码、依赖与计划文档；与当前 `main`（`aaf5770`）试合并无冲突。开发方自报（未经复审独立验证）：(1) PostgreSQL 历史删除改为单事务四步且不等待行锁——候选任务 `FOR UPDATE SKIP LOCKED`、无锁读取引用它们的 `issues`、按 `(project_id, fingerprint)` 顺序 `FOR NO KEY UPDATE SKIP LOCKED` 加锁、只删不持有投影或已锁住所属 Issue 的候选；四组各 25 轮无闸压力下两侧牺牲者均为 0；(2) 16 个写操作统一经 `wrapIssueAIDeadlockErr` 把 `40P01` 包成 `ErrIssueAIRetryableDeadlock`，两类残余死锁写入函数注释；(3) 追加事件先判错误再比较，并逐一核对所有查询点；(4) 咨询锁改用 7305；(5) 新增 JSON 安全扫描（孤立代理对、指数或位数超过 1000 的数字）、32 位列上界、超范围 ID 按不存在处理、幂等键与操作者 255 字节上限；(6) 合并进无生命周期 ID 的活动任务时条件补记事件 ID；(7) 新增测试文件 `issue_ai_jobs_r2_test.go`，列出的变异体全部杀死，41 处拒绝 Warn 杀死 39 处（另 2 处称不可达），`context_cutoff_at` 纳入时钟守卫；(8) 设置 `updated_at` 与 CAS 写入方共用 `nextMonotonicAISettingsUpdatedAt`、去掉静默默认值、拒绝空白上下文、开始尝试必须有快照、读接口时间统一为 UTC。门禁自报全部通过，含 `e2e`（未遇端口冲突）、`e2e-ha`、带 PostgreSQL 的 `-race` 20 次与双核 5 次。已启动全新 opus 复审 r2（第 2 轮）：逐条判定 r1 的 7 条阻塞项、逐块审阅增量、重跑死锁配对矩阵与变异体，并在 rebase 到 `aaf5770` 的树上跑门禁。 |
| 2026-12-21 | B3 复审 r2（`6fcb2d5`）：`CHANGES_REQUESTED`，阻塞项 2 条。r1 的 7 条中 1、3、4、5、6 确认修复；2 的生产代码已修复、7 基本修复，二者只剩测试缺口。复审方证据：历史删除在 `lock_timeout = 1ms`、三个并发删除者下对 14 组操作各 40 轮从不等待，与摄入、保留期清理、裸删 Issue、`DeleteProject` 各 25 轮两侧牺牲者均为 0，20 万任务下千行批次 15–27 毫秒；10 次真实死锁全部得到类型化错误且行不变；3,529 次逐语句故障注入无一被报告为类型化结果；状态机回归（单活动任务、每日上限、1000 任务 × 8 领取者、围栏矩阵 9 操作 × 11 条件、14 工作者随机交错）两种方言全部成立；全部门禁在该提交及 rebase 到 `aaf5770` 的树上通过（含 `e2e`、`e2e-ha`、带 PostgreSQL 的 `-race` 20 次共 860 次通过）。179 个变异体杀死 143。阻塞项：(1) `StartIssueAIAttempt` 在已有快照时接受不同的传入快照——存储的快照胜出，但尝试的消息来自调用方的另一份上下文，存储数据不一致；(2) 测试缺口：从除 `CancelIssueAIJob` 外的任一写操作单独移除死锁包装、或让包装把所有 PostgreSQL 错误都当死锁，测试仍通过（生产代码正确）。编排方裁决：(1) 传入快照与已存快照的 `context_text` 或 `digest` 不同则不建尝试、不改任何行、记 Warn 并返回新的 `ErrIssueAIContextSnapshotMismatch`；(2) 新增表驱动 PostgreSQL 测试，用触发器抛 `40P01` 覆盖全部 17 个写操作并加 `55P03`/`57014` 反例。复审方另报一条非阻塞项并请编排方确认：`DeleteExpiredClosedIssues` 与 `DeleteProject` 在本提交上会死锁（100 轮 16/6），`main` 上 400 轮为 0，原因是 `DeleteProject` 新增的任务行锁与先锁 Issue 的删除方顺序相反——裁决为接受并转入 A13（该锁保护 Agent 的成功结算不与 `DeleteProject` 死锁；两侧均为低频可重试操作；彻底消除需要把成功发布改为先锁 Issue 再锁任务）。已启动全新 `dev` r3（末轮，分支 `slice/b3-issue-ai-job-store-r3`，rebase 到 `aaf5770` 后修订为单提交，生产代码只许改 `StartIssueAIAttempt` 的快照分支及一个新错误）。 |
| 2026-12-21 | B3 `dev` r3（末轮，`f4db6e4`，`aaf5770` 上的单提交，分支 `slice/b3-issue-ai-job-store-r3`）完成，rebase 无冲突。编排方核对：恰好一个提交、无 AI 署名；逐文件比对补丁，相对 r2 只有 `issue_ai_jobs.go`（+30/−… 仅 `StartIssueAIAttempt` 快照分支与其文档注释）、`issue_ai_types.go`（+5，新错误 `ErrIssueAIContextSnapshotMismatch`）与三个测试文件不同，其余 6 个文件补丁一致。开发方自报（未经复审独立验证）：已存快照与传入快照的 `context_text` 或 `digest` 不同时不建尝试、行不变、记一条 Warn 并返回新错误；新增 `TestPostgresIssueAIAllWriteOperationsWrapDeadlock`，用触发器抛 `40P01` 覆盖 17 个写操作共 18 行，另有 `55P03`/`57014` 反例 8 个；要求的 24 个变异体全部杀死；门禁全部通过（`fmt-check`、`vet`、`lint`、`ent-generate-check`、`migration-check`、`test`、`test-meta-pg`、`-race -count=5`、带 PostgreSQL 的 `-race` 20 次共 900 次通过、双核 5 次、`e2e`、`e2e-ha`、arm64 构建）。已启动全新 opus 终审（第 3 轮）：只审这两项、相对 r2 的增量与可合并性。 |
| 2026-12-21 | B3 终审（第 3 轮，`f4db6e4`）：`APPROVED`，无阻塞项。r2 两条阻塞项均确认修复：快照不一致的开始请求在两种方言上返回 `ErrIssueAIContextSnapshotMismatch`、行不变、各一条 Warn，其后传 `nil` 或相同快照可成功；逐个移除 16 处包装调用（覆盖 17 个操作）18/18 被对应行杀死，全包、裸错误、丢驱动错误、丢 Warn 的变异体均被杀死。逐文件比对确认生产代码相对 r2 只有 `StartIssueAIAttempt` 快照分支、其文档注释与新错误；rebase 未丢内容。复审方并发探针：16 个调用方混传两份快照各 20 轮始终只有一个尝试、消息与已存快照一致。冒烟回归与 r2 结果一致。全部门禁在最终提交上首次通过（含 `e2e`、`e2e-ha`、带 PostgreSQL 的 `-race` 20 次共 900 次通过、双核 5 次共 225 次通过）。非阻塞遗留：两个检查顺序变异体只被复审方探针杀死；`TestPostgresIssueAIAllWriteOperationsWrapDeadlock` 的语句没有显式超时（当前代码下不会挂起）；文档注释未再说明返回的是已存快照。未验证：`-race -count=5` 门禁未启用 PostgreSQL；未重复 r2 完整矩阵。已开 PR [#484](https://github.com/eimsound/lazy-observe/pull/484)，等待 CI。 |
| 2026-12-21 | PR [#484](https://github.com/eimsound/lazy-observe/pull/484)（B3）CI 通过（13 项成功、7 项按变更面跳过、0 项失败，必过检查 `ci-ok` 通过；含三组网关 E2E、同数据目录重启、HA E2E、PostgreSQL 元数据测试），以 rebase 合入 `main`（`a8fe95b`，树与已复审的 `f4db6e4` 一致）。worktree 与 `slice/b3-*` 本地分支、远端 r3 分支已回收。B3 遗留项：两个检查顺序变异体缺测试用例；死锁包装测试语句无显式超时；`StartIssueAIAttempt` 注释未说明返回的是已存快照；r2 非阻塞清单（补记事件 ID 缺 `status` 条件的变异体、`provider`/`model` 等接受纯空白、预算耗尽路径死锁时双 Warn 等）；`DeleteProject` 任务行锁与先锁 Issue 的删除方死锁转入 A13。已启动 B6 上下文快照 `dev` r1（第 1 轮，分支 `slice/b6-issue-ai-context-snapshot-r1`，基于 `a8fe95b`）：`internal/issueai` 新文件实现固定截止点聚合、按 PRD 优先级确定性裁剪、带版本的省略清单、落库前清理 NUL/非法 UTF-8/孤立代理对、经 `SaveIssueAIContextSnapshot` 带围栏原子落库与重试复用；不接入网关与现有进程内队列。 |
| 2026-12-21 | B6 `dev` r1（`1d795bb`，`a8fe95b` 上的单提交，分支 `slice/b6-issue-ai-context-snapshot-r1`）完成：`internal/issueai` 新增 5 个文件（`snapshot_builder.go`、`snapshot_manifest.go`、`snapshot_sanitize.go` 及两个测试文件），未改任何既有文件。编排方核对：恰好一个提交、无 AI 署名、只有新文件。开发方自报（未经复审独立验证）：入口 `EnsureContextSnapshot(ctx, job, owner, claimEpoch)`，已有快照直接复用，否则聚合、裁剪并经 `SaveIssueAIContextSnapshot` 带围栏落库，返回存储层的那一份；五类证据按 PRD 优先级（Issue 标识与最新错误及堆栈 → 准确 Trace 与 trace-ID 日志 → 较旧 occurrence → 发布/部署/标签分布 → 相关指标）整条纳入或省略，仅最新错误堆栈允许确定性截断；截止点同时用于查询时间范围与取回后过滤，Issue 标识只含不可变键与由截止点内 occurrence 推导的字段；省略清单带版本，逐类给出候选/纳入/省略的条数与字节数及原因（`source_unavailable`、`no_trace`、`not_applicable`、`no_data`、`budget_exhausted`、`none`）；核心证据（项目、Issue、occurrence）读取失败整体失败为「上下文不可用」，Trace、日志、指标失败只把该类标为不可用；落库前清理 NUL、非法 UTF-8、控制字符并转义分隔符与伪造的段落标题。门禁自报全部通过（含 `e2e`、`e2e-ha`、新测试带 PostgreSQL 的 `-race` 20 次）。已启动全新 opus 复审 r1（第 1 轮）：截止点逐来源攻击、确定性（乱序 200 次、两种方言）、预算与清单算术、不可信数据隔离与模糊测试、项目隔离与查询注入、存储围栏与并发、变异体。 |
| 2026-12-21 | B6 复审 r1（`1d795bb`）：`CHANGES_REQUESTED`，阻塞项 9 条。总体设计成立（复审方自建探针：优先级裁剪与单调性在 36 个随机样本 × 8 档预算下成立；8 个并发构建 × 50 轮只落一行且都返回已存快照；项目隔离成立；模糊测试 5 个目标各 60 秒无 panic；并在本地真实 VictoriaLogs、VictoriaTraces、VictoriaMetrics 上验证了截止点）。阻塞项：(1) occurrence 响应解析失败被当成「无数据」并冻结进快照；(2) 真实 VictoriaTraces 对不存在的 Trace 返回 404，被报成 `source_unavailable`；(3) 100 条约 45 KB 的事件超过查询 8 MiB 上限，任务每次重试都失败、永久不可构建；(4) `event_id` 相同而 `raw_event` 不同时结果依赖到达顺序；(5) 清单的 `overhead_bytes` 是差值，掩盖了 `BuildUntrustedSections` 二次裁剪丢掉的字节；(6) 无可用时间的 span 放行（fail-open，且 `startTime == 0` 是魔数哨兵）；(7) 遥测可在块内放入开标签；(8) 「两种方言」的 PostgreSQL 子测试不在任何 mise 任务或 CI 里运行；(9) 15 个阻塞类变异体存活。门禁在该提交上全部通过（含 `e2e`、`e2e-ha`）。复审方提请编排方裁决 4 项，裁决如下：截止点内零 occurrence 不可构建（记准备失败，不再回退到实时行的标题与级别）；围栏拒绝返回类型化结果且 `err == nil`，与 `internal/meta` 一致；统一截止规则为 `observed_at < cutoff`（span 取结束时间）；迟到事件在首次落库前可进入构建，接受并写入注释。另有一项未在本任务内解决：真实 VictoriaTraces 采集后约 20–50 秒 Trace 才可查，而 5 秒可见性等待只轮询 occurrence，自动任务会常规性地在没有 Trace 的情况下冻结快照——PRD 只规定「最多等五秒」，此项拆为后续任务 B6b（证据沉降窗口）在 B8b 自动入口之前处理，并向用户报告。已启动全新 `dev` r2（第 2 轮，分支 `slice/b6-issue-ai-context-snapshot-r2`，基于 `1d795bb` 修订为单提交；`mise.toml` 的 `test-meta-pg` 增加 `./internal/issueai/...`）。 |
| 2026-12-21 | B6 `dev` r2（`69afd3d`，`a8fe95b` 上的单提交，分支 `slice/b6-issue-ai-context-snapshot-r2`，在 r1 `1d795bb` 上 amend）完成。编排方核对：恰好一个提交、无 AI 署名；相对 `main` 只有 `internal/issueai/snapshot_*` 六个新文件（新增 `snapshot_r2_test.go`）与 `mise.toml` 的 3 行改动（`test-meta-pg` 追加 `./internal/issueai/...`）；与 `main` 试合并无冲突。开发方自报（未经复审独立验证）：r1 的 9 条阻塞项全部处理：解析失败计数（核心 → 上下文不可用，富化 → `source_unavailable`）；按 `StorageQuerier` 错误格式精确识别 VictoriaTraces 的 404「trace not found」并视为空结果；LogsQL `| fields` 投影加 `ErrResponseTooLarge` 的确定性降级（先取最新 1 条，再 50 → 25 → 12 → 6 → 3），清单新增 `candidate_limit`；事件排序加入 `raw_event` 与整条记录作末位决胜键，指标 `labelKey` 改为单射；构建器自行拼装文本，`overhead_bytes` 由各片段求和并经 `verifyAssembledSnapshot` 校验；无可用时间的 span 一律丢弃；起始标签也转义（并移除零宽字符 U+200B/U+200C/U+200D/U+FEFF）；裁决 D1（零条有界 occurrence → 上下文不可用）、D2（围栏拒绝返回类型化 `Outcome` 且 `err == nil`）、D3（各来源严格 `< cutoff`）落地；构造函数改为返回 `(*ContextSnapshotBuilder, error)`，预算只校验 `> 0` 且标识须放得下，标识字段改名为 `sampled_occurrences` 并新增 `sampled_occurrences_limit`。开发方自报门禁（均在 `69afd3d` 上）：`fmt-check`、`vet`、`lint`、`ent-generate-check`、`migration-check`、arm64 构建、`mise run test`（38/38）、`mise run test-meta-pg`（`internal/meta` 61 秒、`internal/issueai` 9 秒）、`-race -count=5`（三个包）、`^TestSnapshot` 带 PostgreSQL `-race` 20 次（1149 秒）、双核 5 次、`e2e`（350 秒）、`e2e-ha`（67 秒）全部通过；51 个变异体全部被杀。编排方另查到一处缺口：`scripts/ci-changes.sh` 只对 `internal/db`、`internal/meta`、`internal/embeddedpg`、ent 链路、`go.mod`/`go.sum` 与全量路径置 `meta_pg`，以后只改 `internal/issueai` 的 PR 不会在 CI 跑这些 PostgreSQL 子测试；裁决：单独不阻塞 B6，若进入第 3 轮则一并修，否则写进 B7 简报。已启动全新 opus 复审 r2（第 2 轮，共 3 轮）；复审简报额外要求核查：严格解析是否会让平台自己写入的合法记录使任务永久不可构建、`isTraceNotFoundError` 是否有经真实 `StorageQuerier` 的测试、降级请求序列的时间上界、移除零宽字符对合法文本（表情连接符、波斯语等）的影响。 |
| 2026-12-21 | B6 复审 r2（`69afd3d`）：`CHANGES_REQUESTED`，阻塞项 6 条。r1 的 9 条中 1、2、3、5、6、8 判为已修复，4、7、9 判为部分修复。复审方实测（真实 VictoriaLogs v1.56.0、VictoriaMetrics v1.158.0、VictoriaTraces v0.13.0，SQLite 与内嵌 PostgreSQL 18.6.1）：平台经真实网关写入的 9 种事件形态都能通过严格解析并构建；404「trace not found」与跨租户 Trace 都得到 `no_data`，且改动查询器错误格式会使两个现有测试失败；100 条约 51 KB 的事件降级到上限 50；独立记账核对 40 个样本 × 8 档预算共 320 次构建全部吻合；200 次乱序构建摘要唯一；8 个并发构建 × 50 轮 × 两种方言通过；模糊测试 6 个目标各 60 秒通过；全部门禁通过（含 `e2e`、`e2e-ha`、`-race -count=5`、带 PostgreSQL 的 `-race` 20 次）；73 个变异体中 58 个被杀。阻塞项：(1) 真实 VictoriaMetrics 把 `end` 四舍五入到毫秒，加上浮点时间戳转换误差，恰在截止点的指标样本进入快照；(2) Jaeger 接口把 span 起止截断到微秒，真实结束时间晚于截止点 400 ns 的 span 被纳入；(3) release 决胜键测试的断言匹配到 occurrence 行，形同虚设（变异体 M16 存活）；(4) 围栏拒绝「恰好一条 Warn」没有断言；(5) 零宽字符移除没有测试钉住；(6) 三个未测分支（无时间戳的 trace 日志、指标 `status: error`、404 但 `code` 非 404）。编排方裁决（写入 r3 简报）：R1 span 采用失败关闭的 2 µs 具名余量；R2 指标两处都修（毫秒精度的精确时间戳转换，查询 `end` 取严格早于截止点的最近整毫秒）；R3 B6 不加按来源的富化超时，由调用方上下文约束（写入 B7 备注，无截止时间时最坏约 365 秒）；R4 零宽字符移除保持现状（会影响表情连接符与波斯语等合法文本，已知并接受，只补测试），同形字符、`"root"` 占位、键冲突等非阻塞项不改；R5 `candidate_limit` 各类别语义不变。另把编排方此前查到的 CI 触发缺口并入本轮：`scripts/ci-changes.sh` 为 `internal/issueai/*` 置 `meta_pg`，并在 `scripts/ci-changes-test.sh` 加断言；以及两处小修（`| fields` 投影的注释改为如实描述：真实后端上它不缩小响应；候选上限表达式里的未命名字面量改为具名项，数值不变）。已启动全新 `dev` r3（最后一轮，分支 `slice/b6-issue-ai-context-snapshot-r3`，在 `69afd3d` 上 amend），要求 10 个指定变异体全部被杀，并逐块说明 `snapshot_builder.go` 的每处改动对应哪一项。已回收 r2 的开发与复审 worktree（分支保留）。 |
| 2026-12-21 | B6 `dev` r3（`c502905`，`a8fe95b` 上的单提交，分支 `slice/b6-issue-ai-context-snapshot-r3`，在 r2 `69afd3d` 上 amend）完成。编排方核对：恰好一个提交、无 AI 署名；相对 r2 只改 7 个文件（`snapshot_builder.go` 29 行、`snapshot_manifest.go` 22 行、两个既有测试文件、新增 `snapshot_r3_test.go`、`scripts/ci-changes.sh` 与 `scripts/ci-changes-test.sh` 各 1 行），`snapshot_sanitize.go`、`snapshot_dialect_test.go`、`mise.toml` 与 r2 逐字节相同；与 `main` 试合并无冲突；编排方逐块读过生产代码差异，均对应简报条目：指标查询 `end` 取严格早于截止点的最近整毫秒、`parseMetricTimestamp` 改为 `time.UnixMilli(int64(math.Round(f*1000)))`、span 过滤加具名常量 `snapshotSpanCutoffMargin = 2 µs`、候选上限表达式改用具名常量与 `len(queries)`、`| fields` 注释改为如实描述，查询字符串未变。开发方自报（未经复审独立验证）：6 条阻塞项逐条先在 r2 代码上复现（两处泄漏复现，四个变异体确认存活）再修；10 个指定变异体全部被杀；门禁均在 `c502905` 上通过：`fmt-check`、`vet`、`lint`、`ent-generate-check`、`migration-check`、`ci-changes-test`、arm64 构建、`mise run test`（38/38）、`test-meta-pg`（`internal/meta` 63 秒、`internal/issueai` 9 秒）、`-race -count=5`（三个包）、`^TestSnapshot` 带 PostgreSQL `-race` 20 次（1173 秒）、双核 5 次（315 秒）、`e2e`（350 秒）、`e2e-ha`（67 秒）。已启动全新 opus 最终复审 r3（第 3 轮，共 3 轮；范围限定为 r3 增量、6 条阻塞项在真实 VictoriaMetrics/VictoriaTraces 上的复验、变异体与门禁）；若仍为 `CHANGES_REQUESTED`，B6 按规则暂停并上报用户。 |
| 2026-12-21 | B6 最终复审 r3（`c502905`）：`APPROVED`，无阻塞项。r2 的 6 条阻塞项全部判为已解决。复审方实测（真实 VictoriaMetrics v1.158.0、VictoriaTraces v0.13.0，SQLite 与内嵌 PostgreSQL；VictoriaLogs 本轮未重跑，日志路径与查询串未变）：毫秒对齐的截止点下指标完全闭合（恰在截止点与其后 1 ms 的样本均不出现，150 次对齐探针无越界点）；真实结束时间晚于截止点 400 ns 的 span 被排除，接口截断损失最大 1900 ns，小于 2 µs 余量；生产代码每个差异块都对应到简报条目，`candidate_limit` 在各返回路径与 r2 相同，LogsQL 查询串逐字节相同；CI 触发探针 6 条路径结果正确，撤销脚本改动后测试失败；冒烟回归（确定性、独立记账、恶意标签、围栏、复用、并发）与 r2 结果一致；全部门禁通过（含 `ci-changes-test`、`test-meta-pg` 中 `internal/issueai` 的 14 个 PostgreSQL 子测试运行且 0 跳过、`-race -count=5`、带 PostgreSQL 的 `-race` 20 次 1213 秒、双核 5 次、`e2e` 367 秒、`e2e-ha` 69 秒、arm64 构建）；29 个变异体中 22 个被杀，存活 7 个判为等价或仅影响格式。非阻塞项与编排方裁决：(1) PostgreSQL 的截止点带微秒，VictoriaMetrics 入库时把样本时间戳向下取整到毫秒，真实时间在截止点之后不到 1 ms 的指标样本仍可能进入快照（由 R2 规定的 `end` 导致）；裁决：本 PR 接受，并入 B6b 修（`maxEnd = cutoff.Add(-1ms).Truncate(1ms)`，后置过滤排除 `ts + 1ms > cutoff`）；(2)「时间戳截断而非四舍五入」变异体对 2020–2036 年等价，补两行测试即可杀死，并入 B6b；(3) 指标文本的 `at` 只到秒，记给 B12。已开 PR #489（head `slice/b6-issue-ai-context-snapshot-r3`），等待 CI。 |
| 2026-12-21 | PR [#489](https://github.com/eimsound/lazy-observe/pull/489)（B6）CI 通过（31 项全部成功、0 项失败，必过检查 `ci-ok` 通过；因改动 `mise.toml` 触发全量，含三组网关 E2E、同数据目录重启、HA E2E、PostgreSQL 元数据测试、四端 SDK 与 SDK journeys），以 rebase 合入 `main`（`c4697b2`，树与已复审的 `c502905` 一致）。worktree 与 `slice/b6-*` 本地分支、远端 r3 分支已回收。与新 `main` 试合并：A2 r4、A4 r4、A10 r3、B2 r4 无冲突；A8 r3 仍冲突（两份 baseline 与 `schema_consistency_test.go`）。B6 留给后续任务的事项：B7（调用顺序 `EnsureContextSnapshot` → 检查 `Outcome` → `StartIssueAIAttempt` 传 `Snapshot: nil`；必须传有界上下文，无截止时间时最坏约 365 秒；围栏拒绝会有两条 Warn）；B10（`ParseContextOmissionManifest` 宽松，读取侧需校验版本与枚举；`candidate_limit` 各类别含义不同；清洗计数按操作计）；B12（存储文本含转义后的标签序列；指标 `at` 只到秒；展示降级后的 `candidate_limit` 与 `sampled_occurrences_limit`）；A13（同形字符与其他不可见字符可拼出形似标签的文本、`"root"` span 父占位与恶意 span id 冲突、清洗后 JSON 键冲突的合并未披露、测试辅助函数每次新开连接池）。 |
| 2026-12-21 | B6b 方案定稿并启动 `dev` r1（分支 `slice/b6b-issue-ai-evidence-visibility-r1`，基于 `c4697b2`）。定稿依据新增事实：内嵌 VictoriaTraces 已以 `-search.latencyOffset=0s -insert.indexFlushInterval=1s` 运行（复审实测 Trace 在采集后约 3–8 秒可查），20–50 秒的延迟只出现在使用默认参数的外部 VictoriaTraces 上，而 `docs/deployment.md` 已要求运维调低这两个参数并点明影响 Issue AI。因此放弃此前提出的「未就绪 + RetryAfter、记一次准备失败」方案（偏离 PRD 且消耗准备失败预算），改为不偏离 PRD 的做法：可见性等待在同一个 5 秒上限内分两阶段——先等 occurrence 可见（现状），再在最新 occurrence 带有效 trace id 时轮询该 Trace，直到可见或到达同一截止时间；Trace 来源报错（不可用）立即结束等待并照常标 `source_unavailable`；到期仍无 Trace 则照常构建（`no_data`）；不新增配置、清单字段与错误类型，等待不改变纳入规则与清洗计数。同一任务并入 B6 终审的两项：指标截止点按失败关闭取 1 ms 具名余量（查询 `end` 为满足 `m + 1ms <= cutoff` 的最近整毫秒，后置过滤只保留 `ts + 1ms <= cutoff`；毫秒对齐的截止点行为不变），以及为「时间戳截断而非四舍五入」变异体补两行测试。要求 12 个指定变异体全部被杀。已知残留：SDK 批量导出加索引刷盘超过 5 秒时快照仍可能没有 Trace（PRD 的 5 秒上限所限），在最终汇报中向用户提出是否放宽。 |
| 2026-12-21 | B6b `dev` r1（`bc041e2`，`c4697b2` 上的单提交，分支 `slice/b6b-issue-ai-evidence-visibility-r1`）完成。编排方核对：恰好一个提交、无 AI 署名；只改 5 个文件（`snapshot_builder.go`、`snapshot_manifest.go` 新增一个常量、两个既有测试文件、新增 `snapshot_visibility_test.go`）；与 `main` 试合并无冲突；编排方读过生产代码差异：`waitForVisibleEvidence` 在同一 `deadline` 下增加第二阶段，`fetchBoundedTraceSpans` 拆出 `fetchJaegerTraces`（请求、租户、信封校验、未找到识别只此一处）与 `probeTraceVisibility`，trace id 提取抽成 `extractLatestEventTraceID` 供等待与构建共用；指标 `maxEnd = cutoff.Add(-1ms).Truncate(1ms)`，后置过滤改为排除 `ts + 1ms > cutoff`，常量 `snapshotMetricCutoffMargin`。开发方自报（未经复审独立验证）：12 个指定变异体全部被杀；改动的既有断言只有 `TestSnapshotMetricCutoffMillisecondPrecision` 的微秒截止点用例（`end` 由 `X.123` 变 `X.122`，`X.123` 样本由纳入变排除）；等待期间最多 26 次请求、25 次暂停（5 秒 / 200 毫秒）；门禁均在 `bc041e2` 上通过：`fmt-check`、`vet`、`lint`、`ent-generate-check`、`migration-check`、arm64 构建、`mise run test`（`internal/issueai` 11.6 秒）、`test-meta-pg`、`-race -count=5`、`^TestSnapshot` 带 PostgreSQL `-race` 20 次（1289 秒）、双核 5 次（340 秒）、`e2e`（361 秒）、`e2e-ha`（68 秒）。已启动全新 opus 复审 r1（第 1 轮，共 3 轮）；简报重点：拆分后的构建输出与 `main` 逐字节一致的差分验证、等待上限与分类（真实 VictoriaTraces 的 404 必须判为继续轮询、宕机必须立即结束等待）、真实 VictoriaMetrics 上的 1 ms 余量、`snapshot_r3_test.go` 293 行改动是否削弱既有断言、测试耗时。 |
| 2026-12-21 | B6b 复审 r1（`bc041e2`）：`CHANGES_REQUESTED`，阻塞项 4 条，全部是测试缺口；生产代码判为正确。复审方实测：拆分后的构建输出与 `main` 逐字节一致（54 个 Trace 样本加 20 个指标样本 × 2 档预算 × 两种方言共 296 条记录；`main` 的四个测试文件原样跑在本提交上 156 通过，仅 4 个因 B5 必然失败）；等待上限在 1,192 种组合下成立（总等待不超过上限、末次暂停被截短、截止后不再发 Trace 请求）；分类表全部符合裁决（真实 404、空数据、空 span、他人 trace id → 继续轮询；500、畸形 200、响应过大、连接拒绝、后端超时 → 立即结束等待且不报错）；真实 VictoriaTraces v0.13.0 内嵌参数下 `main` 冻结为 `no_data`，本提交等待约 3–5 秒后纳入 span，Trace 晚 3 秒才发送时到 5 秒上限仍无（按 B4 构建）；默认参数下约 18 秒后才可见；真实 VictoriaMetrics v1.158.0 上 B6 的微秒截止点泄漏已堵住，3000 万个截止点枚举验证表达式；冒烟回归与 B6 一致；全部门禁通过；25 个变异体 21 个被杀。阻塞项（存活且非等价的变异体）：(1) 探测耗时越过截止时间后的退出分支无测试；(2) 探测后的 `ctx.Err()` 检查无测试（取消时错误阶段应为 `visibility_wait`）；(3) 探测里的 trace id 过滤无测试；(4) 第二阶段多发请求不会被发现。测试耗时影响可忽略（包内 6.2 秒 → 6.9 秒）。已启动全新 `dev` r2（分支 `slice/b6b-issue-ai-evidence-visibility-r2`，在 `bc041e2` 上 amend），范围限定为只改测试：补上述 4 处断言，假服务改用真实 404 响应体，截止时间用例改为真正的 `DeadlineExceeded`；生产文件必须与 r1 逐字节相同；要求 10 个变异体全部被杀。记给后续任务：B7（挂起的 Trace 存储现在最多耗 2 × 30 秒；调用方上下文截止时间须短于租约）；B8b（任务创建时已固定截止点，可考虑让任务晚几秒才可领取，给 SDK 批量导出与索引刷盘留时间，需用户决定）；B12（「Trace 未及时可见」与「没有 Trace」目前都显示 `no_data`）。已回收 r1 的开发与复审 worktree（分支保留）。 |
| 2026-12-21 | B6b `dev` r2（`ff132b2`，`c4697b2` 上的单提交，分支 `slice/b6b-issue-ai-evidence-visibility-r2`，在 r1 `bc041e2` 上 amend）完成，只改测试。编排方核对：恰好一个提交、提交信息与 r1 相同、无 AI 署名；相对 r1 只改 `snapshot_visibility_test.go`（398 行）与 `snapshot_builder_test.go`（11 行），生产文件及其余测试文件与 r1 逐字节相同（`git diff --exit-code` 为空）；与 `main` 试合并无冲突。开发方自报（未经复审独立验证）：4 个变异体先在 r1 测试上确认存活，补测后全部被杀——探测越过截止时间的用例（`probe_crosses_shared_deadline`）、取消与截止时间用例断言阶段为 `visibility_wait` 且之后不再有任何请求、他人 trace id 的 span 不算可见、各来源请求次数改为精确断言（occurrence 2、Trace N+2、trace 日志 1、指标 2）；假服务改用真实 VictoriaTraces 的 404 响应体，旧的精简响应体另留一行覆盖；截止时间用例改用可控的 `manualDeadlineContext`，真正返回 `DeadlineExceeded`。10 个变异体全部被杀，但这组运行在修 lint（2 处 `errorlint`）之前的中间提交上，最终提交上只重验了 X3。门禁在 `ff132b2` 上通过：`fmt-check`、`vet`、`lint`、arm64 构建、`mise run test`、`test-meta-pg`、`-race -count=5`（`internal/issueai`）、`^TestSnapshot` 带 PostgreSQL `-race` 20 次（1277 秒）、双核 5 次（343 秒）；`e2e` 与 `e2e-ha` 按简报免跑（生产代码未变）。已启动全新 opus 复审 r2（第 2 轮，共 3 轮）：核对生产代码未变、在最终提交上重跑 r1 的全部变异体并自加至少 5 个、检查新测试是否空转或可能挂起、补跑 `e2e` 与 `e2e-ha`。 |
| 2026-12-21 | 前一 `claudeAgent` B6b `review r2` 因周配额耗尽（`resets 9am (Asia/Shanghai)`）中止于运行中途；已将旧编排者 scratchpad 持久化备份并清理中止的复审 worktree `t3-52c095b4-f30aa5423a4cd399`（保留 `dev r2` worktree `t3-e3bdbbd4-6bf7ed487c620dd1` 待开 PR）。用户切换模型配置为 `dev = antigravity/gemini-pro-orchestrator-neon`（无独立 `thought_level` 选项）、`review = codex/gpt-6.3-astra (reasoningEffort=high)`。已在 Codex Astra 上重开全新 B6b `review r2`（`ff132b2`，taskId `node:delegated-task:command%3Amcp%3A05ee6264-6f14-4ea4-bc74-dbecf5e2b597%3Adelegate-task%3Ab6b-review-r2-codex-1`）。 |
| 2026-12-21 | Codex Astra B6b `review r2`（`ff132b2`）：`CHANGES_REQUESTED`。第 1 轮全部 4 条阻塞项（W7/X3/X6/X9）确认修复，生产代码与 r1 逐字节一致，第 1 轮 25 个变异体全部被杀，真实 VictoriaTraces v0.13.0 验证通过（92 B 404 响应体一致、3.243 s 可见、0.682 ms 离线退出），全部门禁通过（含 `e2e` 309 s、`e2e-ha` 70 s、`test-meta-pg` 23 个 PG 测试 0 跳过、`-race -count=20` PG 1413 s、双核 `-race -count=5` 373 s、arm64 构建）。新增 2 个不等价的测试缺口变异体存活：**Y7**（`snapshot_builder.go:1154` `data: [otherTrace, requestedTrace]` 混合响应）与 **Y8**（`snapshot_builder.go:498` 探测恰在截止点结束 `remaining == 0` 调 waiter(0)）；另非阻塞项 `manualDeadlineContext.Deadline()` 应保持不可变且仅嵌入 `context.Background()`。已归档复审报告并回收 r2 的两个 worktree（保留 `r1`/`r2` 分支）。已启动 B6b `dev r3`（第 3 轮，最后一轮，仅改 `internal/issueai/snapshot_visibility_test.go`，`slice/b6b-issue-ai-evidence-visibility-r3`，`antigravity/gemini-pro-orchestrator-neon`，taskId `node:delegated-task:command%3Amcp%3Ae57b3530-2816-4a44-b3c9-51f18e6d466d%3Adelegate-task%3Ab6b-dev-r3-agy-orch-neon-1`）。 |
| 2026-12-21 | B6b `dev r3`（`cb9bf25`，分支 `slice/b6b-issue-ai-evidence-visibility-r3`，`c4697b2` 上的单提交）完成，仅改测试。编排方已独立核对：`c4697b2` 上恰好 1 个提交、提交信息与 r2 逐字节一致、无 AI 署名、试合并无冲突；受保护的 6 个文件与 r1（`bc041e2`）逐字节一致，`snapshot_builder_test.go` 与 r2（`ff132b2`）逐字节一致，相对 r2 仅修改 `internal/issueai/snapshot_visibility_test.go`（+134/−10）。保留 `dev r3` worktree `t3-4eaf729c-4ebfb2e50ade4acb` 待开 PR。开发方自报（待终审独立验证；平台实际运行模型为 `gemini-flash-worker-agy`）：Y7 与 Y8 先在 `ff132b2` 上确认存活，修复后在 `cb9bf25` 上连同 W7/X3/X6/X9 全部杀死；`manualDeadlineContext` 保持 `Deadline()` 不可变且仅嵌入 `context.Background()`；所列门禁全部通过（含 `test-meta-pg` 23 个 PG 用例 0 跳过、`-shuffle=on -count=3`、`-race -count=5`、PG `-race -count=20` 1411 s、双核 `-race -count=5` 354 s、arm64 构建；`e2e`/`e2e-ha` 按简报免跑）。已启动全新 Codex Astra 终审 `review r3`（第 3 轮，共 3 轮，taskId `node:delegated-task:command%3Amcp%3Aa4ec53b5-fb79-476e-8c3f-c2c43ba20920%3Adelegate-task%3Ab6b-review-r3-codex-1`）；通过则开 PR 走 CI 合入，否则按轮次上限暂停并报告。 |
| 2026-12-21 | Codex Astra B6b 终审 `review r3`（`cb9bf25`）：`APPROVED`，无阻塞项、无非阻塞项。第 2 轮三项（Y7、Y8、`manualDeadlineContext`）全部确认修复，8 个变异体全杀（Y7/Y8/W7/X3/X6/X9 及 2 个新增 sanity 变异体），全部 11 项门禁首次通过（含 `test-meta-pg` `internal/issueai` 219 通过 0 跳过、`-race -count=5` 322 s、PG `-race -count=20` 1360 s、双核 `-race -count=5` 345 s、`e2e` 337 s、`e2e-ha` 68 s、arm64 构建）。已回收终审 worktree `t3-78801fb4-836c14d822b7bc35`（保留 `t3-4eaf729c-4ebfb2e50ade4acb`）；已开 PR [#491](https://github.com/eimsound/lazy-observe/pull/491)（head `slice/b6b-issue-ai-evidence-visibility-r3` @ `cb9bf25`，`main` 基线 `c4697b2` CI run `50725238978` 绿），等待 CI。 |
| 2026-12-21 | PR [#491](https://github.com/eimsound/lazy-observe/pull/491)（B6b）CI 通过（20 项成功/跳过、0 项失败，必过检查 `ci-ok` 通过），以 rebase 合入 `main`（`491a72f`，树与已复审的 `cb9bf25` 一致；合并后 `main` CI run `50799077373` 已确认 `success`，12 成功、8 跳过、0 失败）。worktree `t3-4eaf729c-4ebfb2e50ade4acb` 与本地 `slice/b6b-*` 分支、远端 r3 分支已回收。**B6b 完成。** |
| 2026-12-21 | 用户批准放行 B2 第 5 轮（修 B1 传输错误先脱敏再清洗、B2 Ollama 4096–6400 B 卡住回归、B4 边界与双层转义测试；B3 百分号编码 URL 路径按范围外排除）。已基于 `491a72f` 启动 B2 `dev r5`（`slice/b2-issue-ai-executor-r5`，`antigravity/gemini-pro-orchestrator-neon`，taskId `node:delegated-task:command%3Amcp%3A968e5378-b985-4c88-9db5-031d8e256cba%3Adelegate-task%3Ab2-dev-r5-agy-orch-neon-1`）。 |
| 2026-12-21 | B2 `dev r5`（`8b13d97`，分支 `slice/b2-issue-ai-executor-r5`，`491a72f` 上的单提交）完成；编排方已核对范围与生产代码差异（仅改 `internal/ai/{client,executor,executor_test,redact}.go`，无 AI 署名、无依赖变化；保留 worktree `t3-12106473-a3215fb411da0577` 待开 PR）。开发方自报（平台实际运行 `gemini-flash-worker-agy`，待复审核实）：B1 `sanitizeAndRedactTransportError` 先脱敏再清洗、B2 `readBoundedExcerpt` 不再阻塞等待网络前瞻并裁剪尾部残缺凭据/转义/UTF-8、B4 双层转义与边界测试已补并杀死 3 个目标变异体（运行于修 `errorlint` 前）、`fmt-check`/`vet`/`lint`/`test`/`-race -count=5`/arm64 构建全部通过。已启动全新 Codex Astra `review r5`（taskId `node:delegated-task:command%3Amcp%3A968e5378-b985-4c88-9db5-031d8e256cba%3Adelegate-task%3Ab2-review-r5-codex-1`）。 |
| 2026-12-21 | 前一 B2 `review r5`（`b2-review-r5-codex-1`）在运行中途触发 OpenAI 安全误报中断（提示 `flagged for possible cybersecurity risk`）；已回收中止的复审 worktree `t3-a622c310-12b1de2498ef6e89`，改用中性 Go 单元测试/QA 表述在同一模型 `codex/gpt-6.3-astra (reasoningEffort=high)` 上重开 B2 `review r5`（taskId `node:delegated-task:command%3Amcp%3A968e5378-b985-4c88-9db5-031d8e256cba%3Adelegate-task%3Ab2-review-r5-codex-2`）。 |
| 2026-12-21 | B2 `review r5` 重试（`b2-review-r5-codex-2`，提交 `8b13d97`）再次触发 OpenAI 安全误报中断；已回收失败复审 worktree `t3-7132d5bf-ef460aae62e204db`，保留 dev worktree `t3-12106473-a3215fb411da0577`。中断前 `vet`、整仓 `test`、`lint`、格式化与 `arm64` 构建已通过，6 组停滞长度均 `< 2 ms` 返回 `malformed_stream`；并在 `internal/ai/executor.go` 中复现 2 处真实缺陷与 2 处边界问题：① r5 回归：`readBoundedExcerpt`（`executor.go:2513`）将 `io.ReadFull` 返回的 `io.ErrUnexpectedEOF` 一律当作正常读完，`Content-Length: 6000` 断在 63/64 字节密钥处时返回 `malformed_stream` 并暴露 63 字节（r4 返回 `network` 且摘要为空）；② `sanitizeAndRedactField`（`executor.go:1330`）未调用 `outbound.SanitizeText`，`error.type` 含 `?token=` 时三协议在 `ProviderType`/`Message`/`Error()` 泄漏编码密钥而 `BodyExcerpt` 已脱敏；③ 8,950 个后缀截断中有 452 个保留首字符的部分 JSON 转义前缀（无完整首字符暴露）；④ `sanitizeAndRedactTransportError` 先调用 `errors.Is` 再做 `urlErr` 自环守卫，合成自环/二节点环在到达守卫前超时。**B2 暂停**，等待用户决定复审模型及是否先做极窄 r6 修复。 |
| 2026-12-21 | 用户批准 B2 追加 3 轮额度（上限 r8）。已回收 r5 dev worktree `t3-12106473-a3215fb411da0577`（保留本地分支 `slice/b2-issue-ai-executor-r5`），启动 B2 `dev r6`（基于 `3196ed9`，严格限定 `internal/ai/` 现有文件，一次修完 Codex r5 中止前发现的全部 4 项问题并补回归测试与变异体校验，taskId `node:delegated-task:command%3Amcp%3A968e5378-b985-4c88-9db5-031d8e256cba%3Adelegate-task%3Ab2-dev-r6-agy-orch-neon-1`）。B2 复审模型仍待用户确认（不擅自切换）。 |
| 2026-12-21 | B2 `dev r6`（`7738022`，分支 `slice/b2-issue-ai-executor-r6`，基于 `3196ed9` 单提交，`<rebased-r5>`=`df21c08`）完成。编排方已核对：`3196ed9..HEAD` 恰好 1 个提交、无 AI 署名；仅改 `internal/ai/{client,executor,executor_test,redact}.go` 且 `client.go` 与 r5 逐字节一致；相对 r5 的增量仅 3 个文件（`executor.go`、`executor_test.go`、`redact.go`，`+692/-38`），已审阅 `executor.go`/`redact.go` diff。开发方自报（平台实际运行 `gemini-flash-worker-agy`，待复审核实）：全部 4 项问题已修复（`readBoundedExcerpt` 直接 `r.Read` 循环仅将 `io.EOF` 视作正常结束、`sanitizeAndRedactField` 在 `outbound.SanitizeText` 前后双次脱敏、`trailingPartialSecretStart` 修剪 0 前导字符的残缺 1/2 层 JSON 转义并保留独立 `\\`、`sanitizeAndRedactTransportError` 迭代解包 `*url.Error` 并做指针环检测与 32 层上限）；M1–M4 在 `d90d1ea`（生产代码与 `7738022` 逐字节一致，仅修复 `executor_test.go:8198` 的 `QF1011`）上全部被杀；`golines`、`fmt-check`、`vet`、`lint`（0 issues）、`mise run test`、`-race -count=10 ./internal/ai/...`（`170.598s`）、`arm64` 构建与 `e2e-contract-check` 全部通过。已备齐中性表述的 `review r6` 简报与上下文（保留 dev wt `t3-7d855220-94f7f063cde8786d`），**仍暂停等待用户指定 B2 复审模型**（不擅自切换）。 |
| 2026-12-24 | 负责人经 `$grill-with-docs` 复审拍板调整范围：① 放弃旧 B2 r1–r6 流式分支（约 1.3 万行）与 DB 轮询 SSE，新 B2 改用纯 `net/http` 基于现有 `internal/ai` 重写 ~1,000 行非流式单次调用执行器（不引入官方 Go SDK），支持非流式思考内容提取与完整文本先脱敏再截断（原文 + URL 编码 + 单层 JSON 转义），Anthropic 未填 `max_tokens` 时默认补 `16384`；② 按 P03 新增 B3b 清理 `issue_ai_attempt_events`、`events_incomplete` 与 `AppendIssueAIAttemptEvents`，并给自动任务增加 +10 秒 `eligible_at`/`context_cutoff_at` 沉降窗口（保留 5 秒可见性等待，手工任务 0 延迟）；③ 保留 ADR 0019 单机内嵌 + HA 外置 Agent 全形态（端口缩为 6 接口），保留 B11 完成通知、B10/B12 诊断与 DeepSeek 模块化字段声明；④ 明确 `automatic_daily_limit` API 范围 `1–10000`、`issue_analysis_max_output_tokens` 可空或 `1024–1000000`；⑤ 沉淀 `P15`（`validated`）并升级 `P14`（`validated`，evidence: 2），清理旧 B2 r6 worktree 与 `slice/b2-issue-ai-executor-r1..r6` 本地分支。 |
| 2026-12-24 | Wave 0 文档同步 [#499](https://github.com/eimsound/lazy-observe/pull/499) | `d9ea7f8` 统一为非流式请求，确定自动任务 10 秒沉降窗口。 |
| 2026-12-24 | B2 [#500](https://github.com/eimsound/lazy-observe/pull/500) | `b76b6b0` 实现三协议单次调用、响应解析与完整文本脱敏。 |
| 2026-12-24 | B3b [#501](https://github.com/eimsound/lazy-observe/pull/501) | `fa095ce` 移除流事件存储与接口，固定自动任务的领取与上下文截止时间。 |
| 2026-12-24 | B4 [#502](https://github.com/eimsound/lazy-observe/pull/502) | `217ef03` 扩展全局设置、项目策略存储与网关连接测试。 |
| 2026-12-24 | B5 [#503](https://github.com/eimsound/lazy-observe/pull/503) | `7f13b70` 隔离 Agent 凭据，记录注册与心跳。 |
| 2026-12-24 | B7 [#504](https://github.com/eimsound/lazy-observe/pull/504) | `ff2cfd3` 实现六操作端口、尝试结算与平台清扫指标。 |
| 2026-12-24 | B8a [#505](https://github.com/eimsound/lazy-observe/pull/505) | `1eaaba5` 接入内嵌 Agent，全局关闭与取消活动任务原子提交。 |
| 2026-12-24 | B8b [#506](https://github.com/eimsound/lazy-observe/pull/506) | `10b0995` 新 Issue 进入持久任务，项目自动分析策略持久化。 |
| 2026-12-24 | B8c [#507](https://github.com/eimsound/lazy-observe/pull/507) | `bc88934` 手工请求改为幂等的异步 202，移除同步路径。 |
| 2026-12-25 | B10 [#508](https://github.com/eimsound/lazy-observe/pull/508) | `680dd53` 提供任务、尝试、调用与快照的 REST 读取和等待 Agent 状态。 |
| 2026-12-25 | B9 [#509](https://github.com/eimsound/lazy-observe/pull/509) | `bc8ea33` 接入外置 Agent、HTTP 端口、CLI 与 Helm 部署。 |
| 2026-12-25 | B11 [#510](https://github.com/eimsound/lazy-observe/pull/510) | `4347e9f` 按保留期清理历史，规划自动分析成功通知。 |
| 2026-12-25 | B12 [#511](https://github.com/eimsound/lazy-observe/pull/511) | `2d40287` Issue 页展示已发布结论、运行诊断、思考与等待状态。 |
| 2026-12-25 | B13 [#512](https://github.com/eimsound/lazy-observe/pull/512) | `bdb81f9` 加入类型化 AI 设置、Agent 凭据和项目策略界面。 |
| 2026-12-25 | B14 [#513](https://github.com/eimsound/lazy-observe/pull/513) | `9ce00a7` 已合入 `main`，`#369` 已关闭。核心 `mise run e2e` 全程关闭 AI，`mise run e2e-issue-ai` 和 `mise run e2e-ha` 分别验证内嵌与外置 Agent。完成清单、端口、通知、Web 加固与双语文档。上列门禁、arm64 无 CGO 构建、公开文档零匹配和 `git diff --check` 均通过。 |
