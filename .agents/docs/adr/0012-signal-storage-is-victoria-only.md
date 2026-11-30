---
status: accepted
---

# 信号存储固定为 Victoria 系，不做 Loki / Tempo 适配并移除 `prometheus` 后端双轨

> Aligned with [P02](../DECISION-PRINCIPLES.md#p02-优先固定单一选型与复用外部生态避免重造或维护多套适配器)、[P03](../DECISION-PRINCIPLES.md#p03-发布前预览期不背兼容债废弃路径直接删除)。

## 背景

早期基线曾把 Standalone 模式设想为可外接用户既有的 Prometheus、Mimir、Thanos、Loki 和 Tempo。但这类跨系统兼容存在极高语义翻译与安全隔离成本：Loki 与 VictoriaLogs 查询语法完全不同，会导致日志探索工作区、告警规则与自然语言查询全部双倍研发；而此前在 `storage.metrics.kind` 上保留的通用 `prometheus`（服务端 PromQL AST 注入）模式既不属于官方发布验证范围，又在安全关键的多项目隔离查询边界上维持了一套额外代码与测试双轨，违背「发布前预览期直接删除废弃路径」（[ADR 0002](0002-pre-release-single-database-baseline.md)）的原则。

## 决策

- **信号存储固定 Victoria 三件套**：metrics、logs、traces 存储严格固定为 VictoriaMetrics、VictoriaLogs 和 VictoriaTraces。All-in-One 由进程内监管拉起内嵌官方二进制，Standalone（单机外接）与 HA 集群（通过 `vmauth` / LB 接入集群版组件）共用同一套 `storage.SignalBackend` 接口。
- **Loki / Tempo 按设计不支持**：不提供 Loki/LogQL 与 Tempo/TraceQL 查询适配器，不进入路线图。
- **删除 `storage.metrics.kind` 配置项与 `prometheus` 遗留后端分支**：经架构审查与 Round 1 Q5 拍板，已在首个受支持版本冻结前彻底移除 `storage.metrics.kind`（含 `--metrics-kind`、`LO_STORAGE_METRICS_KIND`、Helm `external.metrics.kind`）、`kind: prometheus` 后端配置分支与服务端 PromQL AST 注入双轨代码，Standalone 外接指标后端必须是 VictoriaMetrics。
- **保留协议层生态兼容**：上述限制只针对存储后端选型；**Prometheus remote-write 1.0 摄入、OTLP 采集及兼容 PromQL/MetricsQL 与 Jaeger 的只读查询接口继续完整保留**，以便零改造迁移既有采集端并与 Grafana / Perses 对接（[ADR 0015](0015-no-built-in-dashboards.md)）。

## 备选方案

- **保留 `kind: prometheus` 作为非官方兜底模式（原临时选择，现已推翻拒绝）**：长期在项目隔离等安全敏感路径维持双轨逻辑并带来冗余 AST 注入测试维护负担，不符合发布前不背兼容债原则。
- **保留 Loki/Tempo 作为远期工作（拒绝）**：研发与运维人力不匹配，且产品本就自携带嵌入式存储。

## 后果

- 全部部署文档、配置校验与隔离边界只须考虑单一 VictoriaMetrics 写入改写与 `extra_filters` / 原生租户头（Logs/Traces）隔离路径。
- 存储层新特性与问题上限直接跟随 Victoria 上游版本（如 VictoriaTraces 本身仍处于早期迭代）。
