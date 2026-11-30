---
status: accepted
---

# 应用性能聚合使用指标，链路（Trace）作为调查证据

> Aligned with [P08](../DECISION-PRINCIPLES.md#p08-不输出存在已知系统性失真的遥测精度宁可显式收窄支持面)。

早期需求基线曾把后端端点性能描述为从链路中派生，但当前实现使用 OpenTelemetry HTTP 指标直方图计算延迟分位数、吞吐量和错误率。我们决定继续以指标作为聚合来源，因为它能提供有界且稳定的时序查询，无须扫描经过采样的链路记录。链路作为支撑证据，由用户从服务、路由和时间范围下钻进入。这样既能保持应用性能（Application Performance）与外部仪表盘（[ADR 0015](0015-no-built-in-dashboards.md)）的界面及职责独立，也避免再维护一套从链路计算的长期聚合结果。现行 [需求基线](../requirements.md) 已同步修订。
