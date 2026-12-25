# Issue 回归截断统一数据库时钟

范围为错误接管、发生时间钳位、积压年龄、Issue 状态写入和 ADR 0010 静态检查。沿用严格晚于解决时间的判定，不回填旧数据，不改表结构、协议或租约精度。

## 执行日志

- 2026-12-26 00:05 +08:00 `LO_TEST_PG=1 CGO_ENABLED=0 go test ./internal/meta -run '^TestIssueRegressionDatabaseClockSkew$' -count=2` → 基线 ab658dc 加测试后，双库均将解决前及同毫秒接管的事件误判为回归，漏掉解决后 1 毫秒接管的事件。
- 2026-12-26 00:08 +08:00 同一命令 → 本切片改用数据库毫秒时钟后双库通过。
- 2026-12-26 00:09 +08:00 `CGO_ENABLED=0 go test ./scripts/check-alert-lease-clock` → 新增的 7 个违规样例先全部漏报，扩展守卫后全部通过。
- 2026-12-26 00:10 +08:00 `CGO_ENABLED=0 go test ./internal/errortrack -run 'TestInbox(Metrics|Clamps)' -count=5` → 积压年龄及客户端时间钳位在宿主机偏移一小时时通过。
