---
status: accepted
---

# 不做内置 dashboard，用户看板交给 Grafana / Perses

> Aligned with [P02](../DECISION-PRINCIPLES.md#p02-优先固定单一选型与复用外部生态避免重造或维护多套适配器)。

早期需求基线曾要求内置开箱即用的多套可编辑 dashboard（SDK 框架模板、主机与中间件内置 dashboard 等）。我们决定不做可编辑的 dashboard 系统，也不内置框架或中间件的 dashboard 模板：旧实现中的内置 dashboard 及主机中间件视图已全部删除（`web/` 内无 dashboard 路由、导航项或编排引擎）；用户要自建看板时，把 lazy-observe 作为 Grafana 或 Perses 的数据源，鉴权使用用户 API Token（`lou_…`）加 `X-LO-Project`（[ADR 0009](0009-three-token-capability-separation.md)）。原因：Grafana / Perses 在看板编辑、变量和面板生态上已经很成熟，自建一套等于重做一个 Grafana，与单人维护的人力不匹配；用户存量的 Grafana dashboard 也可以直接复用。

产品内置的固定诊断页面不属于 dashboard，不受本决策影响：Overview、Application Performance、主机列表与详情、LLM 用量与成本、Metrics/Logs/Traces 查询工作区、Continuous Profiling 等照常由 lazy-observe 提供（术语见 [领域术语表](../GLOSSARY.md) 的「外部仪表盘」）。

## 备选方案

- **自建可编辑的 dashboard 系统（拒绝）**：看板编辑、变量、面板生态都要自己做，等于重做一个 Grafana，与单人维护的人力不匹配。
- **不做编辑器，只内置框架与中间件的 dashboard 模板（拒绝）**：本决策的范围就是连模板一起不内置，用户存量的 Grafana dashboard 可以直接复用，不需要我们另出一套。

## 后果

- 现行 [需求基线](../requirements.md) 已据此修订所有涉及内置 dashboard 的条目。
- Grafana / Perses 对接已交付指标、日志与链路三类信号的集成指南与声明式预置示例（见 `docs/grafana-perses.md`、`docs/zh/grafana-perses.md` 与 `deploy/integrations/{grafana,perses}/datasources.yaml`）：指标数据源直连网关 Prometheus 兼容 `/api/v1/*` API；日志（VictoriaLogs LogsQL）与链路（Jaeger 兼容接口）经轻量路径重写代理透传鉴权头（鉴于 [ADR 0012](0012-signal-storage-is-victoria-only.md) 仅使用 VictoriaTraces 不提供 Tempo TraceQL，Perses 看板可通过面板链接跳转至 lazy-observe Web UI 链路详情，或使用 Grafana `jaeger` 数据源检索）。
