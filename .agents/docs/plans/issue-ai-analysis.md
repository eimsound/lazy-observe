# Issue AI 持久分析实施计划

> 状态：执行中（2026-12-20 重启，对应 `#369`）。Issue AI 仍是可选后续能力，不进入核心可观测性闭环的验收门禁。

## 目标与来源

- 源规格：[Issue AI 持久分析 PRD](../specs/issue-ai-analysis.md)
- 架构决策：[ADR 0008](../adr/0008-run-issue-ai-as-durable-jobs.md)（持久任务与接管纪元）、[ADR 0019](../adr/0019-issue-ai-agent-pulls-work.md)（Agent 拉取执行与拓扑）
- 领域词汇：[GLOSSARY.md](../GLOSSARY.md)
- 最终状态：自动与手工 Issue AI 意图都进入可恢复的持久任务；HTTP 触发不等待模型；单进程拓扑由内嵌 Agent 执行，`ha` 拓扑由外置 `lazy-observe agent` 执行；固定上下文、准确调用记录、预算、数据库租约、接管纪元、取消、流式历史、权限和分析完成通知都能通过公开接口验证；AI 成败不影响 Issue、告警或错误摄取。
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
| FR4 | Agent 能领取、续租、执行一次已固定的模型请求并结算；单进程拓扑内嵌，`ha` 拓扑外置注册 | DP4 Agent：端口实现、运行循环与两种绑定 |
| FR5 | 自动（`new_issue`）与手工意图、以及全局开关的开与关，经权限、限流、审计后进入同一入口 | DP5 意图入口：生命周期事件消费、`POST /api/issues/:id/ai-analysis` 的 `202` 契约、「关闭并取消」操作 |
| FR6 | 读者能看到最近成功分析、当前运行、流式输出和诊断；管理员能管理设置、策略、Agent | DP6 读取接口与界面：网关读取处理器、SSE 重放、`web/` 的 Issue 卡片与设置页 |
| FR7 | 自动分析成功后可选发送精简通知；运行历史按保留期清理且不丢最近成功投影 | DP7 下游与维护：完成通知记账与入队、历史清理 |

FR4 的二级分解（都只属于 DP4）：

| 子 FR | DP |
| --- | --- |
| FR4.1 执行一次已固定的请求并返回 Provider 事实 | `internal/ai` 的单次调用执行器 |
| FR4.2 平台侧接受领取、开始尝试、流事件、续租、完成、释放 | `internal/issueai` 的端口实现与平台侧清扫 |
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

全部写入双方言基线与 `internal/db/schema`，由任务 B1 一次建齐，使后续任务不再同时改生成代码；后续任务确需调整时，在自己的切片里改基线并重新生成 Ent。

| 表 | 关键列与约束 |
| --- | --- |
| `issue_ai_jobs` | `project_id`、`issue_id`、`trigger`（`automatic`/`manual`）、`requested_by`（可空，自动为系统）、`lifecycle_event_id`（可空，唯一，不建外键：生命周期行另行清理）、`status`（`pending`/`running`/`succeeded`/`failed`/`cancelled`）、`terminal_reason`（可空）、`context_cutoff_at`、`max_attempts` 与 `context_budget_bytes`（创建时快照）、`attempts_used`、`prepare_failures`、`eligible_at`、`claim_owner`、`claim_epoch`、`lease_until`（可空）、`completion_notice_state`（可空：`pending`/`enqueued`/`skipped`）、`created_at`/`started_at`/`finished_at`/`updated_at`。部分唯一索引保证同一 `issue_id` 至多一个 `pending`/`running`；索引 `(status, eligible_at, created_at, id)`、`(status, lease_until)`、`(project_id, trigger, created_at)` |
| `issue_ai_job_requests` | 幂等键：`(project_id, actor, idempotency_key)` 唯一，记录 `issue_id`、`job_id`、`coalesced`。同一键用于另一个 Issue 时返回 `409` |
| `issue_ai_context_snapshots` | `job_id` 唯一、完整上下文、`digest`、`omission_manifest`（JSON）、字节数；只能整份存在或不存在 |
| `issue_ai_attempts` | `job_id`、`seq`（任务内唯一）、`claim_epoch`（`(job_id, claim_epoch)` 唯一）、`status`（`running`/`succeeded`/`failed`/`lease_lost`/`cancelled`）、`error_class`（可空）、`error_message`（可空，已脱敏且有长度上限）、`http_status`（可空）、调用记录（系统提示词、消息、公开模型参数、Provider、模型、思考配置、规范化的端点 `base_url`、协议、连接与总超时、响应上限；不含凭据）、响应正文与思考、Provider 原始 `usage`（按原文保存为文本，不用 `JSONB`）、可空的规范化 token 维度、`provider_request_id`、`finish_reason`、解析错误、`events_incomplete`、`started_at`/`finished_at`、`next_retry_at`（可空） |
| `issue_ai_attempt_events` | `(attempt_id, seq)` 唯一、`kind`（`reasoning`/`content`）、数据、`created_at` |
| `issues` | 保留 `ai_analysis`、`ai_analysis_at` 作为最近成功投影，新增可空 `ai_analysis_job_id` |
| `project_ai_configs` | `project_id` 唯一、`automatic_issue_analysis_enabled`（默认关）、`automatic_daily_limit`（默认 20）、`notify_on_automatic_analysis`（默认关）、`updated_at`、`updated_by` |
| `ai_settings` | 新增 `issue_analysis_retry_count`（默认 1）、`issue_analysis_context_budget_bytes`（默认 24 KiB）、`issue_analysis_history_retention_days`（可空）、`issue_analysis_max_output_tokens`（可空）、`issue_analysis_connect_timeout_seconds`（默认 3）、`issue_analysis_total_timeout_seconds`（默认 300）、`provider_settings`（内部 JSON） |
| `ai_agent_tokens` | 名称、摘要（唯一）、展示前缀、`created_by`、`created_at`、`revoked_at`、`last_used_at` |
| `ai_agents` | `instance_id` 唯一、`token_id`（内嵌为空）、名称、`mode`（`embedded`/`external`）、版本、协议版本、并发度、`registered_at`、`last_heartbeat_at` |

删除语义（两种方言行为必须一致）：

- 删除 Issue 时其任务随之删除；删除任务时其幂等键、快照、尝试与流事件随之删除。
- `issues.ai_analysis_job_id` 在任务被删除时置空，投影本身保留。
- 删除项目时清除 `project_ai_configs` 与该项目的全部任务。
- 实现方式（数据库级联或显式删除）由 B1 按仓库既有约定选择，但必须让 `DeleteProject`、已关闭 Issue 的保留期清理和 Issue AI 历史清理在表里有数据时都能成功。

时间与文本：

- `eligible_at`、`lease_until`、`last_heartbeat_at`，以及用于每日上限统计的 `issue_ai_jobs.created_at` 等参与跨副本判定的时间只由数据库时钟计算，经 `alertLeaseExpiry` 一类的方言助手写入，不接受 Go 传入的当前时间；`issue_ai_jobs` 与 `ai_agents` 加入数据库时钟守卫，并同步 ADR 0010 与 `AGENTS.md` 里的表清单。
- 端口边界统一清理 NUL 字符与非法 UTF-8，保证 SQLite 与 PostgreSQL 接受同样的数据。

## Agent 端口

所有写操作的隔离条件见 ADR 0019 第 4 条：`status = 'running' AND claim_epoch = ? AND claim_owner = ?`，涉及尝试的写入还要求尝试属于该纪元且未结算。每次调用都校验协议版本。

| 操作 | 语义 |
| --- | --- |
| 注册 / 心跳 | 上报实例、版本、协议版本、并发度。只更新注册表 |
| 领取 | 同一事务先按清扫规则结算撞见的租约过期任务，再取至多 N 个 `eligible_at` 到期的 `pending` 任务，按 `(eligible_at, created_at, id)`；刚结算回 `pending` 的任务要等退避到期。`eligible_at` 早于数据库当前时间 24 小时以上的 `pending` 任务不可领取，在同一事务终止为 `cancelled/agent_unavailable`。事务内读取全局开关、写租约、递增 `claim_epoch`，响应带上平台配置的租约时长；平台按元数据库方言限制每个 Agent 同时持有的任务数（SQLite 为 8）。Agent 领取后立即开始续租 |
| 开始尝试 | 平台确保上下文快照存在（首次在此构建并原子落库，最多等五秒索引可见）、读取一次最新设置、预算足够时创建尝试并保存准确调用记录，返回本次调用（端点、协议、模型、参数、凭据、提示词、消息、超时、响应上限）。同一纪元重复调用返回同一尝试与同一调用；凭据不落库，重放时取自当前设置，若当前 Provider 或规范化 `base_url` 与尝试记录不一致，则不返回凭据并把该尝试结算为 `failed/configuration_changed`，回到 `pending` 时不加退避（见 ADR 0019 第 4 条）。预算耗尽或已取消则返回终态；上下文准备失败按 `prepare_failures` 处理（上限 10 次） |
| 追加流事件 | 追加一批，`seq` 幂等 |
| 续租 | 延长租约；返回租约时长与剩余时长，或「已取消」「纪元陈旧」 |
| 完成尝试 | 提交 Provider 事实（正文、思考、`finish_reason`、原始 `usage`、请求 ID、HTTP 状态或错误事实）以及 `events_incomplete`，提交前先刷出缓冲的流事件；任务已不存在时返回「纪元陈旧」；平台校验输出契约、分类错误，条件事务里记为成功并发布、按退避回到 `pending`，或终止。幂等：重复提交返回首次结算结果，已取消的尝试返回「已取消」。响应区分「可重试的失败」与「明确拒绝」；协议版本不匹配属于可重试 |
| 释放 | Agent 关闭时归还尚未开始尝试的任务，不计 `prepare_failures`，不改变 `eligible_at` |

平台侧清扫（每个网关副本，每 30 秒，数据库时钟）：结算租约过期的 `running` 任务（`lease_lost` 用一秒初始、30 秒上限的基础设施退避）；把 `pending` 且 `eligible_at` 早于数据库当前时间 24 小时以上的任务终止为 `cancelled/agent_unavailable`，不论是否已有尝试；运行其他模块注册进来的同周期工作（完成通知的规划由 DP7 注册）。

## 公开接口（协议面，随实现写入版本矩阵）

- `POST /api/issues/:id/ai-analysis`：必须带 `Idempotency-Key`；统一 `202`，返回 `job_id`、`status`、`coalesced` 与指向任务状态资源的 `Location`。
- `GET /api/issues/:id/ai-analysis`：最近成功分析与当前运行状态。当前运行带布尔字段 `waiting_for_agent`：任务为 `pending`、`eligible_at` 已到期，且没有任何 Agent 的最近心跳在 90 秒内（数据库时钟）时为真。
- `GET /api/issue-ai/jobs/:job_id`（及其尝试、上下文、调用记录子资源）。
- `GET /api/issue-ai/jobs/:job_id/attempts/:attempt_seq/events`（SSE）：按尝试读取，`after_seq` 是该尝试内的事件序号；尝试进入终态后流结束。
- `GET/PUT /api/projects/:id/ai-config`：项目自动分析策略（仅管理员可写）。
- AI 设置 API 增加 Issue AI 字段与 Provider 强类型字段；连接测试按 Issue AI 的思考、最大输出与超时策略执行，并标明测试从哪一侧发出。
- Agent Token 与 Agent 注册表的管理 API；Agent 端口的 HTTP 绑定（仅 `loa_` Token 可访问）。
- 配置：`ai.agent.mode`、`ai.agent.concurrency`（1–64，默认 1；元数据库为 SQLite 时上限 8）、`ai.agent.lease_duration`（平台侧，默认 30 秒，随领取与续租响应返回）、`ai.agent.lease_renew_interval`（Agent 侧，默认 10 秒；实际间隔不超过平台返回的租约时长的三分之一）。

路径与字段名以实现时仓库既有约定为准，偏离本表时在 PR 里说明。

## 关键行为规则

以下各条是多个任务共同遵守的规则，任务书直接引用。

- **自动任务去重与每日上限**：自动任务以 `lifecycle_event_id` 唯一去重，生命周期事件重投不会产生第二次运行。创建自动任务的事务锁定所属项目行，按数据库时钟统计该项目近 24 小时的自动任务数，超过 `automatic_daily_limit` 则不创建。
- **加锁顺序**：设置行、项目行、任务行。创建任务对 `ai_settings` 行加共享锁（PostgreSQL `FOR SHARE`），「关闭并取消」加排他锁；统计每日上限时锁项目行用 `FOR NO KEY UPDATE`，不与错误摄取的外键锁冲突。领取、开始尝试与成功发布不锁设置行，先以条件写锁住任务行，再读开关、写其他行。多行任务更新按 `id` 升序加锁；领取与清扫用 `FOR UPDATE SKIP LOCKED`；取消时先更新任务，再用单独一条语句更新尝试；`DeleteProject` 先锁项目行；成功发布与删除 Issue 之间的死锁按可重试错误处理。
- **取消**：任何取消路径都在同一事务把任务未结算的尝试置为 `cancelled` 并写入 `finished_at`。
- **自动入口的错误处理**：先走告警路径，再创建任务。策略拒绝（全局关闭、项目未开启、超过上限、已有活动任务）不是错误。创建任务遇到瞬时存储错误时先在进程内短重试 3 次，仍失败才把错误返回给生命周期分发以触发重投。普通告警通知的幂等键钉在生命周期事件 ID 上，重投不得重复通知；风暴汇总沿用现有的按时间桶去重，重投跨桶时多一条汇总可以接受。
- **手工限流**：按操作者与项目两级限流，沿用网关的单副本本地限流。现有每分钟 2 次的自动限流由每日上限取代。
- **`max_tokens`**：未设置时，OpenAI 兼容与 Ollama 协议省略该字段；Anthropic 协议要求必填，由 Provider 声明默认值并写入调用记录。
- **分析完成通知**：只有 `trigger = 'automatic'` 的任务可能通知（手工意图合并进自动任务时仍算自动）。成功发布的事务读取项目的 `notify_on_automatic_analysis`，开启则写 `completion_notice_state = 'pending'`。清扫把它规划成平台事件 `issue_ai_analysis`，走与 `new_issue` 相同的渠道解析、静默、抑制与渠道限流，不参与风暴合并；写入发件箱后置为 `enqueued`，没有可用渠道或被静默则置为 `skipped`。通知只含 `ai_summary` 与控制台链接；`ai_summary` 取自该任务成功尝试的结果，不读 `issues` 投影。`regression` 告警不附带旧分析。
- **内部指标**：平台侧记录领取冲突、接管、`lease_lost`、结算结果与完成通知结果；Agent 侧记录续租失败与结算重试。低基数标签，不含任务或所有者标识。
- **同波任务的合入顺序**：数据库基线与生成的 Ent 默认只由 B1 改动，且 B1 排在体检计划的 A1 合入之后；后续切片确需调整时在 PR 里说明，并与同波任务串行合入。同一波里先通过 review 的先合入，后合入的由编排者 rebase；出现非平凡冲突（或需要重新生成 Ent）时开修复轮。

## Wave/Task DAG

每个任务一条分支、一个提交、一个 PR；`dev` 与 `review` 的协议同 [体检报告遗留项修复计划](audit-followups.md)「执行协议」。合入 `main` 的每一步都必须保持现有行为可用，直到 B8b、B8c 两步切换。

| Wave | 任务 | 交付 | 依赖 |
| --- | --- | --- | --- |
| 1 | B1 数据模型 | 上表全部表、列、索引与删除语义进入 Ent schema 和双方言基线，重新生成 Ent；schema 一致性测试扩展到比较部分索引的 `WHERE` 条件 | 体检计划 A1 已合入 |
| 1 | B2 单次调用执行器 | `internal/ai` 的 `Execute(ctx, invocation)`：思考与正文分流的流回调、`finish_reason`、原始 `usage`（OpenAI 兼容流要求流式 `usage` 并读到 `[DONE]`）、请求 ID、连接/总超时、8 MiB 响应上限、跨分块的密钥脱敏、`max_tokens` 规则 | 无 |
| 2 | B3 任务存储与状态机 | 创建或合并、幂等键、单活动约束、`lifecycle_event_id` 去重、每日上限、数据库时钟领取与续租、隔离条件写、每纪元一个尝试、幂等结算、`lease_lost`、`prepare_failures`、过期清扫的存储操作、取消、成功发布（含 `completion_notice_state`）、历史删除；事务内读取全局开关；纳入数据库时钟守卫 | B1 |
| 2 | B4 设置与策略存储 | `ai_settings` 新字段与 Provider 强类型字段（首个为 DeepSeek 的 `thinking.type` 与 `reasoning_effort`）的存储、校验与管理 API；连接测试改用 Issue AI 策略；`project_ai_configs` 的存储操作与双方言测试。**不改** `/api/projects/:id/ai-config` 路由与现有内存策略 | B1、B2 |
| 3 | B5 Agent 凭据与注册表 | `loa_` Token 的存储、认证器、创建/吊销 API 与审计；`ai_agents` 注册与心跳存储、列表 API；ADR 0009 凭据表加一行 | B1、B4（同改路由表与权限表，串行合入） |
| 3 | B6 上下文快照 | 固定截止点的聚合、确定性裁剪、省略清单、原子落库；重试复用快照 | B3 |
| 4 | B7 Agent 端口实现 | 平台侧端口：领取、开始尝试、追加流事件、续租、完成尝试（输出契约、错误分类、退避、预算、发布、拒绝分类）、释放；平台侧清扫；平台侧内部指标；NUL 与非法 UTF-8 清理 | B2、B3、B4、B6 |
| 5 | B8a 内嵌 Agent 与关闭取消 | 进程内 Agent 循环（启动、提交后唤醒、30 秒兜底、并发上限、领取即续租、关闭即取消在途请求、结算背压）；装配进服务端并启动平台侧清扫；引入 `ai.agent.concurrency` 与租约配置；「关闭全局 AI 并取消活动任务」同事务操作。B9 之前所有拓扑都内嵌。此时没有入口创建任务，对外行为不变 | B5、B7 |
| 6 | B8b 自动入口切换 | `new_issue` 改为创建持久任务（去重、每日上限、错误处理规则）；`/api/projects/:id/ai-config` 改为读写 `project_ai_configs`、仅管理员可写、默认关闭；删除进程内队列与内存策略（修复体检报告 2.1）。`notify_on_automatic_analysis` 在 B11 之前不对外暴露。旧的同步手工路径暂留，写投影时把 `ai_analysis_job_id` 置空 | B8a |
| 7 | B8c 手工入口切换 | 手工 `POST` 统一 `202`（幂等键、两级限流、审计）；`GET /api/issue-ai/jobs/:job_id` 与 Issue GET 上的当前运行字段；现有 Issue 卡片、API 客户端与 mock 改到新契约；删除同步路径 | B8b |
| 8 | B9 外置 Agent | 端口的 HTTP 绑定与客户端、`lazy-observe agent` 子命令、`ai.agent.mode` 与拓扑推导、HTTPS 与 Token 文件要求、轮询间隔与退避、Agent 侧指标、Helm 可选 Deployment 与 `NOTES.txt`、部署文档、连接测试的发起侧标注、`mise run e2e-ha` 覆盖；端口路由的越权矩阵测试 | B8c |
| 8 | B10 读取接口与 SSE | 尝试、上下文、调用记录的读取 API；按尝试的 SSE 先重放后追尾（轮询间隔与连接数上限）；当前运行的 `waiting_for_agent`；秘密排除 | B8c |
| 8 | B11 历史清理与完成通知 | 历史保留期清理（保留最近成功投影，跳过完成通知仍为 `pending` 的任务）；完成通知的规划（注册进平台侧清扫）与入队；对外暴露 `notify_on_automatic_analysis` | B8c |
| 9 | B12 Issue 页界面 | 最近成功分析与当前运行分开展示、流式输出、终态诊断、上下文与调用记录查看、无 Agent 时的说明；`agent_unavailable` 的文案为「24 小时内未被执行（没有可用 Agent 或排队过长）」 | B10 |
| 9 | B13 设置界面 | AI 设置页的 Issue AI 字段与 Provider 强类型控件、Agent Token 与 Agent 列表、项目自动分析策略与通知开关 | B4、B5、B9、B11 |
| 10 | B14 独立门禁与文档 | Issue AI 独立 E2E mise 任务（内嵌路径，假 Provider）、用户文档与版本矩阵收尾、逐条核对规格 | 全部 |

Wave 8 的三个任务都会动路由表与版本矩阵，按上面的合入顺序规则处理；Wave 9 的两个界面任务共用 i18n 与 API 客户端文件，同样处理。

## 各任务的验收要点

- **B1**：`mise run migration-check`、`mise run ent-generate-check`、`mise run test-meta-pg` 通过；部分唯一索引在两种方言下都拒绝第二个活动任务；表里有数据时，删除项目、已关闭 Issue 的保留期清理和按任务删除历史在两种方言下都成功，且投影保留、`ai_analysis_job_id` 置空。
- **B2**：表格测试覆盖三种协议的请求映射、`max_tokens` 规则（含 Anthropic 默认值）、流分流、`finish_reason`、原始 `usage` 保真、请求 ID、超时与 8 MiB 上限；被拆到两个分块里的密钥仍被脱敏；执行器不重试、不读任务。
- **B3**：双方言测试覆盖并发创建只产生一个活动任务、相同与不同幂等键及跨 Issue 复用返回冲突、同一 `lifecycle_event_id` 在首个任务终态后重投不再创建、两个并发创建不会同时越过每日上限、领取顺序、未到期重试不阻塞就绪任务、数据库时钟偏移下不提前接管、取消后同纪元的完成被拒、重复完成返回首次结果且不二次结算、同纪元重复开始尝试返回同一尝试、被拒的写入留有警告日志、`lease_lost` 消耗预算、`prepare_failures` 推迟并在第 10 次后终止、全局关闭与创建的竞态不留下活动任务、取消运行中的任务后没有遗留的 `running` 尝试且对它的提交返回「已取消」、释放不改变 `eligible_at`、已超过 24 小时期限的 `pending` 任务不会被领取而是被终止、失败刷新不清空最近成功投影。
- **B4**：全部数值边界与默认值；Provider 未声明的字段被拒绝；连接测试使用 Issue AI 策略；项目策略存储默认关闭、可持久化；现有 `/api/projects/:id/ai-config` 行为与 RBAC 测试不变。
- **B5**：`loa_` 认证器只认 `loa_`；吊销立即生效；明文只返回一次且不进日志与审计。
- **B6**：超预算的混合证据按固定优先级裁剪，省略清单逐类给出候选、纳入、省略的条目数与字节数；截止点之后的事件不进入快照；提交失败不留下半份快照。
- **B7**：每个真实模型请求有且只有一个持久尝试，丢失「开始尝试」的响应后重试不多消耗预算；错误分类与规格逐项一致；结构化输出修复经新纪元消耗预算；陈旧纪元、已取消、已结算的完成被正确处理；含 NUL 的 Provider 输出在两种方言下结果一致；清扫在没有任何 Agent 时也能把过期的 `running` 任务结算掉；连续准备失败的任务不会饿死其他任务；「开始尝试」的响应丢失后管理员切换 Provider，重放不会把新密钥与旧端点一起返回；尝试 1 因 `lease_lost` 回到 `pending` 后长期没有 Agent，任务会终止，之后的手工刷新能创建新任务；遥测内容只出现在带分隔的数据消息里、不进入系统提示词，含指令的遥测不改变输出契约校验。
- **B8a**：内嵌 Agent 用假 Provider 跑通领取到发布；进程重启后任务恢复执行；平台明确拒绝时 Agent 退出背压并继续领取，协议版本不匹配时保留响应继续重试，续租遇到版本不匹配不算续租失败（用假端口验证，内嵌 Agent 自身不会版本不匹配）；「开始尝试」连续失败达到上限后 Agent 放弃该任务并由租约过期计入 `prepare_failures`；`ha` 拓扑在 B9 之前同样由内嵌 Agent 执行；两个副本下「关闭」与「创建」竞态后没有活动任务，重新开启不复活；此切片合入后对外行为与现有测试不变。
- **B8b**：项目未开启时没有自动任务；瞬时存储错误在进程内重试耗尽后触发生命周期重投，普通通知不重复（风暴汇总按时间桶去重）；策略接口不含 `notify_on_automatic_analysis`；`member` 写策略得到 `403`；仓库里不再有进程内队列和内存策略；重启后策略保留。
- **B8c**：阻塞的假 Provider 返回前手工请求已得到 `202` 且 `Location` 可读；缺少幂等键被拒绝；仓库里不再有同步模型调用路径；关闭 AI 模块不影响 Issue 摄取与告警测试。
- **B9**：`ha` 拓扑下网关不调模型；外置 Agent 经 HTTP 完成一次完整分析；Agent 中途被杀后另一个 Agent 接管且旧 Agent 的迟到提交被拒；协议版本不匹配的调用被拒并给出明确错误；`loa_` 不能访问 Agent 端口以外的任何路由，其他三类 Token 与会话不能访问 Agent 端口；非回环的明文平台地址默认被拒；经 HTTP 复测版本不匹配下的结算背压；显式 `external` 且元数据库为 SQLite 时，单个 Agent 同时持有的任务数受平台限制。
- **B10**：查看者可读、不消耗 AI 容量；同一尝试内 `after_seq` 重放无缺口无重复，尝试终态（含 `cancelled`）后流结束，且末尾一批事件不丢（每轮先读状态、再读事件）；没有存活 Agent 且任务就绪时 `waiting_for_agent` 为真；任何读取结果都不含凭据、纪元或所有者标识。
- **B11**：缩短保留期会清理已有历史但保留最近成功投影，完成通知仍为 `pending` 的任务不被清理；通知发出前又有一次手工刷新成功时，通知里的摘要仍是该自动任务自己的结果；完成通知默认关闭、幂等、在「发布成功后、入队前」崩溃仍会补发，失败不影响任务终态；`regression` 不带旧分析。
- **B12、B13**：按 `DESIGN.md`；`mise run web` 通过；设置页不提供 JSON 编辑器。
- **B14**：新门禁可独立运行与失败；`mise run e2e` 在全局 AI 关闭时仍通过。

## 最终验证

- [ ] `mise run fmt-check`、`mise run vet`、`mise run test`、`mise run lint`
- [ ] `mise run migration-check`、`mise run ent-generate-check`、`mise run test-meta-pg`
- [ ] `mise run web`、`mise run docs-build`
- [ ] `mise run e2e`、`mise run e2e-restart`、`mise run e2e-ha`（含外置 Agent）
- [ ] Issue AI 独立 E2E mise 任务
- [ ] `mise run helm-lint`、`mise run helm-template-test`、`mise run workflow-check`
- [ ] 逐条核对规格的用户故事、设置、上下文、持久执行、界面与范围外决策，每条至少有一个公开契约或真实产品断言覆盖
- [ ] 未修改 `.agents/docs/requirements.md`；没有发布前旧 schema 或旧 API 的兼容层

## 执行日志

| 时间 | 动作 | 结论 |
| --- | --- | --- |
| 2026-12-20 | 负责人确认重启 `#369`：单进程拓扑内嵌 Agent、`ha` 拓扑外置 Agent；每个任务走 PR 和 CI | 写入 ADR 0019 与本计划 |
| 2026-12-20 | 设计独立审查第 1 轮：`CHANGES_REQUESTED`，11 条阻塞（隔离条件、开始尝试幂等、无 Agent 时的恢复、背压退出、全局开关一致性、自动入口去重、完成通知记账、删除语义、Anthropic `max_tokens`、B4 与 B8 的拆分） | 全部采纳并改写 ADR 0019、规格与本计划 |
| 2026-12-20 | 设计独立审查第 2 轮：`CHANGES_REQUESTED`，第 1 轮 11 条中 9 条已解决；3 条阻塞（重放「开始尝试」缺字段且可能把新密钥发往旧端点、首次尝试后 Agent 消失的任务永久 `pending`、取消后尝试仍为 `running`），另有 13 条非阻塞 | 全部采纳：尝试记录补端点等字段并加 `configuration_changed`、24 小时期限改按 `eligible_at`、尝试增加 `cancelled` 状态；同时落定加锁顺序、准备失败上限、按尝试的 SSE、`waiting_for_agent` 与清扫注册点 |
| 2026-12-20 | 设计独立审查第 3 轮：`APPROVED`，无阻塞项；11 条非阻塞建议各自指定了承接任务 | 逐条写入本计划与 ADR 0019：领取时终止超期任务、续租遇版本不匹配可重试、多行更新的加锁细则、尝试表补 `error_message`/`http_status`、「开始尝试」重试出口、提交携带 `events_incomplete`、SSE 末批不丢、通知摘要取自任务自身、平台侧执行 SQLite 并发上限 |
