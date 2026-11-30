---
status: accepted
---

# 使用 Nightingale 风格的单所有者（single-owner）告警引擎

> Aligned with [P01](../DECISION-PRINCIPLES.md#p01-核心正确性与高频热路径不依赖共享缓存)、[P07](../DECISION-PRINCIPLES.md#p07-共享协调租约与状态时间一律以数据库权威时钟和隔离纪元为准)。

已接受的目标是由 lazy-observe 自身拥有告警引擎：每条规则只选择一个所有者，并且只有持有当前隔离纪元（fencing epoch）的所有者才能持久化告警状态或创建持久通知工作。本方案以 Nightingale 的规则分片模型作为架构参考，同时补足其进程内状态和队列的缺口；不会把 Nightingale 作为服务或代码依赖引入。

该迁移已全部完成：当前主分支在进程内评估全部定时与平台告警规则，通过元数据数据库协调所有权、状态跃迁与通知发件箱，不再启动或嵌入 `vmalert`（对应依赖产物、`vmalert-prod` 及仅为重复评估服务的 Redis 键均已移除）。现行 [需求基线](../requirements.md) 已据此修订，本 ADR 只记录告警引擎所有权与投递架构，不改变告警分组、静默、抑制或高可用目标。

## 决策

- **单二进制与双重防脑裂（一致性哈希 + 带隔离令牌的数据库租约）**：All-in-One 和单节点 Standalone 在进程内运行一个引擎候选者；HA 部署中的每个应用副本均运行候选者。系统在元数据中发布活跃成员身份并对 `(project_id, signal, rule_id)` 做确定性 Rendezvous 一致性哈希以均衡工作；候选者必须获取并续租规则的数据库租约、推动单调递增的隔离纪元，只有携带当前未过期纪元的写入才能推进状态或写入通知发件箱。一致性哈希负责均衡与减少重平衡迁移量，带隔离令牌的租约保证副作用不会发生脑裂（SQLite 仅支持单引擎拓扑；多副本告警要求共享 PostgreSQL；数据库时间约束见 [ADR 0010](0010-sqlite-alert-lease-millisecond-clock.md)）。
- **状态与通知发件箱（Notification Outbox）事务推进及因果 FIFO 保序**：pending、firing、recovered、repeat、分组和抑制状态全部保存在元数据数据库中，故障转移从持久状态接续。评估事务在推进状态的同时写入带有稳定幂等键的 `notification_outbox` 记录；投递 Worker 使用数据库锁领取到期记录，按退避策略重试（HTTP 渠道携带 `Idempotency-Key`），对外提供持久的至少一次（at-least-once）投递。`notification_outbox` 按 `ordering_key` 区分因果流（原生规则 `rule:<id>`、平台状态 `platform-state:<project>:<kind>`；风暴汇总与 Issue 生命周期事件不设流序），同 `(ordering_key, channel_id)` 下在前驱行处于 `pending`/`processing` 时绝不并发领取后继行，确保同一告警流的触发、重复与恢复通知严格按因果顺序到达。
- **平台告警统一入持久管道并持久化跃迁日志（移除内存 `alert.Engine`）**：错误率突增（`error_rate_spike`）与新 Issue / 回归等平台告警统一通过 `platform_alert_states` 与 `notification_outbox` 管道进入分组、静默、抑制与投递历史，已删除原有进程内异步聚合 `alert.Engine`。对于 `error_rate_spike`，状态改写（含批内跨越周期的跃迁与配置重置）在同一数据库事务中写入 `platform_alert_transitions` 跃迁日志；后台与恢复流程按 `(project_id, kind)` 独占领取（fenced claim）顺序排空跃迁日志入 `notification_outbox` 后再确认删除，并按确定性幂等键重放未完整入队的活跃/近十分钟恢复态，彻底消除「状态已提交但入队前进程崩溃」导致的丢通知窗口，且在静默/抑制解除后自动补发。
- **Redis 不进入告警正确性边界**：Redis 可选用于跨副本发件箱渠道限流加速或缓存，但 Redis 丢失或抖动后，引擎成员身份、规则所有权、平台告警状态及未投递通知必须保持完整正确。
- **不依赖外置 `vmalert` / Alertmanager**：引擎通过现有的项目隔离存储边界评估 MetricsQL/PromQL（VictoriaMetrics）和 LogsQL（VictoriaLogs `stats_query`），并在项目内自主实现分组、静默与抑制语义。

## 后果

- 故障转移切换窗口受成员心跳与租约 TTL 上限约束；切换瞬间允许只读存储查询短暂重叠，但隔离纪元保证状态提交与入队严格互斥。
- 新引入或扩展基于数据库时间的告警租约/跃迁表时，必须同步纳入 [ADR 0010](0010-sqlite-alert-lease-millisecond-clock.md) 统一时钟入口，并在测试中覆盖并发竞争、崩溃重放、因果保序与隔离拒绝（被拒时显式记录警告日志，严禁静默吞错）。

## 参考资料

- Nightingale [官方架构指南](https://n9e.github.io/zh/docs/prologue/architecture/)、[`alert/naming/hashring.go`](https://github.com/ccfos/nightingale/blob/6bc533764a7a0f85d85b324790c1c78224f7acde/alert/naming/hashring.go#L12-L62)、[`alert/naming/heartbeat.go`](https://github.com/ccfos/nightingale/blob/6bc533764a7a0f85d85b324790c1c78224f7acde/alert/naming/heartbeat.go#L70-L191) 及 [`alert/process/process.go`](https://github.com/ccfos/nightingale/blob/6bc533764a7a0f85d85b324790c1c78224f7acde/alert/process/process.go#L560-L604)（仅作分片参考，未引入任何源码或服务依赖；lazy-observe 通过持久化状态与发件箱补足了原参考实现的进程内队列缺口）。
- 仓内关键实现入口：`internal/alert/ownership`、[`AlertRule`](../../../internal/db/schema/alertrule.go)、`internal/meta/alert_platform.go`、`internal/meta/notification_outbox.go` 与 `internal/alert/service.go`。
