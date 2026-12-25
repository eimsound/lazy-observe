# 后端 SDK HTTP 指标属性

按 OTel HTTP 指标与 Span 规范补齐三个后端 SDK 的 scheme 和 5xx 分类。保留框架自己的代理信任边界、异常传递和网关 API。需求 §3.7 和 ADR 0004 要求从直方图派生端点统计。

## 方案与验收

- Fiber、Express、Django 已为 Span 提取 scheme，活跃计数器只有方法。选择在入口保存两个属性，结束时按最终状态扩展耗时和 Span。若改在导出器补齐，无法恢复请求的 TLS 和可信代理信息。
- [x] 单切片，无前置依赖。用 route_contract.json v3 驱动真实中间件与内存导出器，先复现缺失属性，再验证 HTTP/HTTPS、未匹配、成功、重定向、4xx、5xx、异常以及活跃计数归零。同步更新双语文档。
- [x] 复核 performance_api.go 的 rate 求和与分桶，确保端点不按新增属性拆分，检查 Web 消费方。
- 红绿命令见执行日志。提交后按任务要求运行三个 SDK、服务端 Go、文档、e2e 契约和 arm64 构建门禁。

## 执行日志

- 2026-12-26 00:04 基线 ab658dc 上 mise run sdk-go、mise run sdk-node、mise run sdk-python 均通过。
- 2026-12-26 00:06 `cd sdk/go && CGO_ENABLED=0 go test -run TestFiberSharedHTTPMetrics .` → 基线缺少 scheme 和 5xx 分类，本切片通过。
- 2026-12-26 00:08 `cd sdk/node/packages/node && pnpm exec vitest run test/http-route-conformance.test.ts -t "HTTP metrics"` → 基线缺少 scheme，响应头发送前断连被记为默认 200。本切片改用固定分类 connection_closed，通过。
- 2026-12-26 00:09 `cd sdk/python && .venv/bin/python -m pytest -q tests/test_http_route_conformance.py -k shared_http_metrics` → 基线 12 例缺少 scheme，本切片通过。
- 2026-12-26 00:09 `cd web && CI=true pnpm install --frozen-lockfile && pnpm exec vitest run src/lib/api/performance-contract.test.ts src/routes/trace-evidence-links.test.ts` → 10 例通过。
- 2026-12-26 00:10 `CGO_ENABLED=0 go test ./internal/gateway -run TestPerformanceEndpoints` → 通过。另用临时 Go overlay 连接真实 VictoriaMetrics，注入同一路由 HTTP 200、HTTPS 200、HTTP 500、HTTPS 503 四组序列（每秒 3、4、1、2 次）。端点唯一，汇总及趋势均为每秒 10 次，错误率 30%，P50/P95/P99 为 50/95/99 ms。
- 2026-12-26 00:11 增加非法转发协议值后重跑以上三个 SDK 聚焦命令 → Go 7、Node 8、Django 14 个场景通过。
