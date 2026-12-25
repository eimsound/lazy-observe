---
status: accepted
---

# SQLite 下告警租约与上传保护统一走毫秒时钟入口

> Aligned with [P07](../DECISION-PRINCIPLES.md#p07-共享协调租约与状态时间一律以数据库权威时钟和隔离纪元为准)。

SQLite 的 `CURRENT_TIMESTAMP` 和 `datetime()` 只有整秒精度：`datetime('now', '+1.000000 seconds')` 在 `hh:mm:23.9` 求值得到 `hh:mm:24`，而不是 `hh:mm:24.9`。告警引擎的成员身份和规则租约（[ADR 0001](0001-nightingale-style-alert-engine.md)）、Source Map 在途上传保护表 `source_map_upload_pins` 与清扫租约表 `source_map_sweep_claims`、平台告警跃迁流队首租约表 `platform_alert_transitions`、错误收件箱 `telemetry_inbox` 与 Issue 生命周期事件队列 `issue_lifecycle_events`（[ADR 0006](0006-bound-accepted-asynchronous-telemetry-work.md)），以及 Issue AI 持久分析任务表 `issue_ai_jobs` 与 Agent 注册表 `ai_agents`（[ADR 0019](0019-issue-ai-agent-pulls-work.md)）均用数据库时间判定可领取性、每日上限窗口、租约过期、历史清理或 Agent 存活；若走整秒精度，SQLite 下每个 TTL 实际只有 `TTL - frac(获取时刻)`，短 TTL 的租约可能在一次评估、上传、清扫、排空、错误事件处理或 AI 任务执行中途就过期，提交被隔离纪元或过期检查拒绝（`ErrStaleRuleFence`、`ErrSourceMapUploadPinExpired`、`ErrStalePlatformTransitionClaim`、`ErrClaimLost`）。PostgreSQL 的 `CURRENT_TIMESTAMP` 是微秒精度，没有这个问题。我们决定：凡是读写 `alert_engine_members`、`alert_rule_leases`、`source_map_upload_pins`、`source_map_sweep_claims`、`platform_alert_transitions`、`telemetry_inbox`、`issues`、`issue_lifecycle_events`、`issue_ai_jobs`、`ai_agents` 且涉及数据库当前时间、Issue 回归截断时间（`telemetry_inbox.accepted_at`/`issues.status_changed_at`）、可领取时间（`available_at`/`eligible_at`）、租约到期（`claim_until`/`expires_at`/`lease_until`）、心跳（`last_heartbeat_at`）或 `issue_ai_jobs` 的截止/窗口/清理时间（`context_cutoff_at`/`created_at`/`finished_at`）的查询，都只通过 `internal/meta/alert_engine.go` 里的两个入口取时钟：

- `(*Store).alertLeaseExpiry(ttl)`：生成到期或退避时间表达式和参数。SQLite 用 `strftime('%Y-%m-%d %H:%M:%f', CURRENT_TIMESTAMP, ?)`（经 `alertClockSQL` 展开为毫秒时钟），PostgreSQL 用 `CURRENT_TIMESTAMP + (? * INTERVAL '1 millisecond')`。
- `(*Store).alertClockSQL(query)`：代替 `bind(s.dialect, query)`。查询里照常写 `CURRENT_TIMESTAMP`，SQLite 下它被替换成 `sqliteAlertClock`（`strftime('%Y-%m-%d %H:%M:%f', 'now')`），PostgreSQL 下原样保留。Issue 回归截断的两列统一写 `CURRENT_TIMESTAMP(3)`，由同一入口在 SQLite 下展开为 `sqliteAlertClock`，在 PostgreSQL 下展开为 `date_trunc('milliseconds', CURRENT_TIMESTAMP)`，避免精度转换时四舍五入。测试可通过 `SetDatabaseClockForTest` 在两种方言上统一注入可控数据库时钟。

不要在这些表的查询里手写 `datetime('now', ...)`，不要把宿主机时钟参数绑定到 `accepted_at`/`status_changed_at`/`available_at`/`claim_until`/`expires_at`/`eligible_at`/`lease_until`/`last_heartbeat_at`/`context_cutoff_at`/`created_at`/`finished_at`，也不要把带 `CURRENT_TIMESTAMP` 或 `alertLeaseExpiry` 片段的查询直接交给 `bind`。其它文件里校验或领取租约的查询也在此列，例如 `internal/meta/native_alert.go` 中 `CommitNativeAlertEvaluation` 的租约锁查询、`internal/meta/sourcemaps.go` 中 `source_map_upload_pins` 与 `source_map_sweep_claims` 的上传保护和清扫租约领取、活跃校验与过期清理查询（`PinSourceMapUploads`、`ClaimSourceMapOrphans`、`PruneExpiredSourceMapSweepClaims`、`readActiveSourceMapSweepClaimsTx`、`pruneExpiredSourceMapSweepClaimsForCandidatesTx` 等）、`internal/meta/alert_platform.go` 中 `ClaimPlatformAlertTransitions` 的跃迁队首领取查询、`internal/meta/error_inbox.go` 中错误收件箱与生命周期事件的入队、领取、重试退避与释放查询，以及 `internal/meta/issue_ai_jobs.go` 中 Issue AI 任务创建、领取、续租、完成、清扫、取消与历史清理查询。

静态检查 `mise run alert-lease-clock-check` 守卫以下规则：

- 覆盖范围：`internal/meta` 非测试文件中以字符串字面量或 `+` 拼接构造、命中上述十张表名的 SQL——检查 `CURRENT_TIMESTAMP` 与 `alertLeaseExpiry` 返回片段是否经 `alertClockSQL` 包装、拦截 `datetime('now', ...)`、整秒 `unixepoch('now')` 和常见整秒 `strftime` 写法，拦截对 `accepted_at`/`status_changed_at`/`available_at`/`claim_until`/`expires_at`/`eligible_at`/`lease_until`/`last_heartbeat_at`/`context_cutoff_at`/`created_at`/`finished_at` 绑定 `?`/`$n` 占位符（含正反向比较、常见标量函数如 `COALESCE`/`CAST`、`BETWEEN` 以及 `INSERT ... VALUES`/`SELECT` 列位）；并扫描 `internal/` 与 `cmd/` 的非测试文件，禁止定义处以外对 `SetDatabaseClockForTest` 的任何引用。
- 已知局限：基于字面量与函数内 AST 跟踪，不覆盖运行时动态拼表名（如 `fmt.Sprintf` 注入表名）、跨函数拼装 SQL 或通过动态查询构造器绕过字面量表名的写法；此类变更仍需在代码审查中把关。

## 备选方案

- **SQL 层统一毫秒时钟（采用）**：过期判定仍以数据库时间为准，与 [ADR 0001](0001-nightingale-style-alert-engine.md)「基于数据库时间的过期」一致；不改 schema，两种方言共用同一份查询文本。代价是 SQLite 下这些表的时间列写成带毫秒的文本，与其它表的整秒文本格式不同。
- **由 Go 侧传入 `time.Now()` 作为时钟（拒绝）**：多副本时各进程时钟不一致，会破坏租约互斥；SQLite 虽然只支持单引擎拓扑，但两种方言各走一套时钟来源会让同一份租约逻辑出现两种语义。
- **规定 TTL 不得小于若干秒来掩盖截断（拒绝）**：误差仍在，只是变得更难复现；故障转移时间和测试用的短 TTL 都会被这条隐性下限绑住。

## 后果

- SQLite 里整秒文本和毫秒文本按字符串比较：`hh:mm:24` 排在 `hh:mm:24.000` 之前，所以旧的整秒行只会被判定为不晚于原先的时刻过期，不会被延长。
- 这些表以外的时间列仍是整秒精度，包括 `alert_rules.updated_at`、`alert_events.updated_at`，以及 `notification_outbox` 的 `available_at`/`claim_until`（`internal/meta/notification_outbox.go` 仍用 `datetime('now', ?)`）。发件箱的 claim 时长因此在 SQLite 下最多短一秒；它靠幂等键保证至少一次投递，本 ADR 不改变它。要给别的表引入亚秒 TTL 时，先扩展这里的入口，不要各写各的 `strftime`。
- 对 `telemetry_inbox` 与 `issue_lifecycle_events`，本 ADR 覆盖队列可领取性（`available_at`）与租约到期（`claim_until`）。
- 错误入队时按数据库写入的 `accepted_at` 钳位客户端 `occurred_at`。完成时从已锁定的收件箱记录回读 `accepted_at`，同一 Issue 合并取最晚值。创建、回归、单条和批量状态修改均用数据库时钟写 `status_changed_at`。只有接收时间严格晚于解决时间才重开，同一毫秒接收或更早的积压事件只参与聚合，保留原状态时间。时间按 UTC 读取，已有记录不回填。
- 新增一种基于数据库时间的租约或成员表时，把它纳入同一入口（同步更新 `AGENTS.md` 与检查工具），并在本 ADR 的表清单里补上。
