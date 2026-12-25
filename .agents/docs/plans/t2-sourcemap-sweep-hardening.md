# T2 Source Map 上传和孤儿清扫

范围为构建期工具的 503 重试、S3 分页循环保护、三类孤儿清扫断点、错误采样与领取事务内的过期 pin 清理。不改变协议、表结构或租约时钟。

清扫进度只在当前进程和清扫器实例中保留。整页查询先过滤现有引用，领取时仍须在锁内按批重新核对 Inbox，避免批次之间新提交的快照被忽略。过期 pin 由现有的分批任务清理。Local 仅在断点遍历时按目录排序，内存成本取决于各层目录宽度。

## 执行日志

以下验证对比基线 `ab658dc` 和本文件所在提交。

- 2026-12-26 00:13 `cd sdk/browser && pnpm --filter @lazy-observe/bundler-plugin exec vitest run test/upload.test.ts` → 3 项失败，修复后 31 项通过。
- 2026-12-26 00:14 `CGO_ENABLED=0 go test ./internal/blob/... ./internal/janitor/... ./internal/replay/... -run 'Test(S3Token|SweepResume|SweepErrors|LocalListPagesFrom|SweepConcurrent)' -count=1` → S3 多取一页，3 个任务重复前两项，50 条错误全部返回。修复后通过。
- 2026-12-26 00:17 `CGO_ENABLED=0 go test ./internal/meta -run TestSourceMapUploadPinsLifecycleAndSweepSerialization -count=1` → 独立清理任务原先只剩 1 条待处理，移除锁内全项目清理后按预期清除 3 条，过期提交仍被拒绝。
- 2026-12-26 00:19 `CGO_ENABLED=0 go test ./internal/blob/sweep ./internal/janitor -run TestSweepResume -count=1` → 通过。用 Go overlay 移除游标归零后，3 个清扫器和 Local 列表异常恢复用例均失败。
