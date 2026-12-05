# 项目化通知渠道与项目内 member 自助管理与测试

## 目标与来源

- **来源**：Issue `#425`（`feat(alert): 将通知渠道改为项目级资源并允许项目内 member 自助管理与测试`），依据 `.agents/docs/adr/0018-project-scoped-access-control.md` 第 4 节拍板决策推进 `#364` 配套切片。
- **目标与最终状态**：
  1. `notification_channels` 表与 Ent 模型归属到具体 `project_id`，同项目内渠道名唯一（不同项目可重名），删除项目时安全清理 `notification_deliveries` 与 `notification_channels`。
  2. `internal/meta` 与 `internal/alert` 对外渠道 CRUD、测试、AlertRule/ProjectAlertConfig 绑定渠道及 Storm 聚合全面实施项目隔离校验；`OutboxWorker.deliver` 增加 `channelRow.ProjectID == item.ProjectID` 防御校验；测试通知深链携带 `?project=<slug>`。
  3. `internal/outbound` 补充 IPv6 AWS IMDS 地址 `fd00:ec2::254/128` 与云元数据主机名校验，确保配置校验期与拨号期均不依赖外网 DNS 即可拒绝元数据目标。
  4. 网关 `/api/channels*` 全量切换为 `routePolicy{auth: authUser, role: roleMember, projectScope: true}`（写/测加 `csrf: true`），移除废弃 `projectScopeIfNonAdmin` 与 `notificationChannelSummaryResponse`，`member` 与 `admin` 统一返回脱敏配置并写入含 `project_id`/`project_slug` 与白名单 `ChangedFields` 的审计记录。
  5. Web 控制台将 `"channels:write"` 调整为 `"member"`、将 `/alerts/channels` 移出 `GLOBAL_ROUTE_PREFIXES`（保留 `data-lo-block` 与 `viewer` 拒绝）、所有渠道查询/变更透传当前项目 `X-LO-Project` 与 `useProjectQuery`；同步更新中英文 `docs/version-matrix.md`、`docs/deployment.md`、`PRODUCT.md` 与 `web/README.md`。
- **In scope**：Ent schema、双 SQL 基线、`internal/meta`、`internal/outbound`、`internal/alert`、`internal/gateway`、`web/`、中英文用户文档与对应全套测试/E2E。
- **Out of scope**：历史非项目渠道在线迁移（预发布期按 ADR 0002 直接改单基线）、修改 `internal/meta/store.go` 用户管理路径（`UpdateUser`/`UpdateManagedUser`/`DeleteUser`，避免与 `#429` 冲突）。

## 仓库证据

- `internal/db/schema/notificationchannel.go:11-27`：`name` 当前带 `.Unique()` 且无 `project_id` 字段与项目边缘；`internal/db/schema/alertrule.go:28-39` 已示范 `field.Int("project_id")`、`index.Fields("project_id", "name").Unique()` 与 `edge.From("project", Project.Type)`。
- `internal/meta/migrations/001_baseline.sql:108-116` & `internal/meta/migrations/postgres/001_baseline.sql:108-116`：`notification_channels` 尚无 `project_id` 列及外键/复合唯一索引；`internal/meta/store.go:762-795` `DeleteProject` 尚未按 `channel_id` 清理 `notification_deliveries` 和 `notification_channels`。
- `internal/meta/alert_catalog.go:24-46,156-249,386-458,513-554` & `internal/meta/alert_persistence.go:197-223,256-377`：渠道 CRUD 当前无 `projectSlug` 过滤，`PutProjectAlertConfig`/`CreateAlertRule`/`UpdateAlertRule` 仅靠外键约束未校验 `channel_id` 归属当前 `project_id`。
- `internal/outbound/outbound.go:48-52,300-314`：`metadataPrefixes` 缺失 `fd00:ec2::254/128`，`checkLiteralHost` 仅拦截 `localhost`、尚未统一拦截云元数据主机名（`internal/scrape/config.go:396-403` 已定义同名主机名列表）。
- `internal/alert/service.go:765-840,993-1014`、`internal/alert/links.go:22-28`、`internal/alert/outbox.go:250-277`：渠道方法签名无 `projectSlug`，`UpdateChannel` 仅在 `in.Config != nil` 时校验配置（未防切换 `type` 绕过），`TestChannel` 固定 `Project: "test"` 且 `NotificationLinks` 硬编码 `base + "/alerts/channels"`。
- `internal/gateway/gateway.go:1171-1206`、`route_policy.go:101,169-180,337-355`、`metrics_endpoint.go:196-204`、`alert_api.go:141-149,277-290,506-629`：`GET /api/channels` 使用 `projectScopeIfNonAdmin` 并在 `alert_api.go` 降级为 summary；写/测仍为 `roleAdmin` 且未取 `sessionProject(c)`、审计未写 `ProjectID`/`ProjectSlug`/`ChangedFields`。
- `web/src/lib/auth/permissions.ts:30,99-103,205-210` & `permissions.test.ts:177-224`：Vitest 静态解析 `internal/gateway/gateway.go` 并 1:1 校验所有路由角色与 `CAPABILITY_MIN_ROLE`，前后端角色契约强耦合。
- `web/src/lib/project/route-scope.ts:9-13`、`web/src/lib/api/alerts.ts:124-175`、`web/src/routes/channels-page.tsx:76-81`、`web/src/routes/alert-rules-page.tsx:352-358`、`web/src/components/settings/alert-config-card.tsx:88-94`：前端目前将 `/alerts/channels` 视作全局页面并使用全局 `["channels"]` 缓存键、未传 `project` 请求头。
- `docs/version-matrix.md:47,94,108`、`docs/zh/version-matrix.md:47,94,108`、`docs/deployment.md:276,347`、`docs/zh/deployment.md:276,347`、`PRODUCT.md:27-28`：仍描述通知渠道为全局/管理员专属或测试链接不含 `?project=<slug>`。

## 备选路线对比

| 路线 | 方案描述 | 取舍与结论 |
| --- | --- | --- |
| **路线 A：单垂直切片原子落地（采用）** | 在同一分支/PR 内完成 Schema + SQL 基线 → `meta` → `outbound` → `alert` → `gateway` → `web` → 文档与全量测试/E2E。 | `web/src/lib/auth/permissions.test.ts` 直接解析 `internal/gateway/gateway.go` 校验 1:1 角色契约，且 `scripts/e2e-multi-replica.sh`、`web` 契约和路由作用域与后端耦合；单切片一次交付可保证任意提交节点 CI 全绿且零兼容债（符合 P03）。 |
| **路线 B：拆后端 PR 与前端 PR 分步合入（否决）** | PR 1 先改后端 `gateway.go` 与数据库，PR 2 再改前端 `permissions.ts` 与页面缓存。 | PR 1 修改 `gateway.go` 后 `permissions.test.ts` 必定红；或被迫在后端暂时保留双轨权限/旧 summary DTO 迁就前端，违反 P03 原则且增加无谓合并协调风险。 |

## 已确认测试接缝

- `internal/meta`（SQLite + `LO_TEST_PG=1` PostgreSQL）：`schema_consistency_test.go`、`store_test.go`（`DeleteProject` 清理 `notification_channels` 与 `notification_deliveries`）、`alert_persistence_test.go`（同项目同名拒绝/跨项目同名允许、跨项目改删返回 not found、`CreateAlertRule`/`UpdateAlertRule`/`PutProjectAlertConfig` 绑定跨项目或不存在渠道失败）、`platform_alert_transitions_test.go`、`native_alert_test.go`、`notification_outbox*_test.go`。
- `internal/outbound`：`outbound_test.go`（`fd00:ec2::254` 被 `metadataPrefixes` 拦截且不受 `AllowedHosts` 放行；云元数据主机名在 `ValidateURL`/`ValidateHostPort`/`SafeDialer.DialContext` 无需 DNS 直接拒绝）；同步跑 `internal/scrape` 回归。
- `internal/alert`：`links_test.go`、`outbox_test.go`、`planner_test.go`、`rule_evaluator_test.go`、`repeat_interval_test.go`、`platform_state_test.go`（项目隔离渠道 CRUD、跨项目 test/update 返回 not found、切换 `type` 无 `config` 重跑校验、`OutboxWorker.deliver` 跨项目防护、测试链接携带 `?project=<slug>`）。
- `internal/gateway`：`route_policy_matrix_test.go`、`project_rbac_test.go`、`alert_api_test.go`、`security_hardening_test.go`、`scrape_alert_config_contract_test.go`、`e2e_test.go`、`logs_alert_e2e_test.go`、`platform_alert_e2e_test.go`、`error_rate_batch_test.go`、`inhibition_e2e_test.go`、`p1_features_test.go`（`member` CRUD+test、跨项目 404、`viewer` 403、`selected_projects` `lou_` Token 交集验证、SSRF 元数据域名 400、脱敏与留空保留凭据、审计带 `project_id`/`project_slug`/`changed_fields`）。
- `web/`：`permissions.test.ts`、`route-scope.test.ts`、`alerts-contract.test.ts`、`architecture-guards.test.ts`、Playwright `e2e/issue-183.spec.ts` & `e2e/project-rbac.spec.ts`。

## 检查清单

- [x] 1. Ent Schema（`notificationchannel.go`、`project.go`）、`mise run ent-generate` 与双 SQL `001_baseline.sql`
- [x] 2. `internal/meta/`：`alert_catalog.go`、`alert_persistence.go`、`store.go`（仅 `DeleteProject`）及双库单测
- [x] 3. `internal/outbound/`：补充 `fd00:ec2::254/128` 与 `checkLiteralHost`/`DialContext` 云元数据主机名拦截及单测
- [x] 4. `internal/alert/`：`service.go`（项目化方法、切 type 重校验、错误映射）、`links.go`、`outbox.go` 及单测
- [x] 5. `internal/gateway/`：`gateway.go`、`route_policy.go`（删 `projectScopeIfNonAdmin`）、`metrics_endpoint.go`、`alert_api.go`（删 summary、透传 `sessionProject`、补全审计）及网关全套测试
- [x] 6. `web/`：`permissions.ts`、`route-scope.ts`、`api/alerts.ts`、`alerts-contract.ts`、`mock-alerts.ts`、`channels-page.tsx`、`alert-rules-page.tsx`、`alert-config-card.tsx`、中英 i18n、unit & Playwright E2E、`web/README.md`
- [x] 7. 用户文档：`docs/version-matrix.md`、`docs/zh/version-matrix.md`、`docs/deployment.md`、`docs/zh/deployment.md`、`PRODUCT.md`（零 `.agents/` / `ADR` 引用）
- [x] 8. 全套本地门禁串行通过并更新本计划执行日志

## 执行日志

- 2026-12-05 `gh auth status` → 已登录 `ClanEver`，退出码 0
- 2026-12-05 `git switch -c slice/feat-425-project-channels-1 6e347110b0fdde60dc92d543a51068bd7389f489` → 基于 `origin/main`（CI run `47516994233` 绿）切出工作分支
- 2026-12-05 `mise run ent-generate` + `mise run ent-generate-check` → 退出码 0，生成代码与索引一致
- 2026-12-05 `mise run web` → 退出码 0（`oxlint` 0 issues；`vitest` 69 files / 346 tests passed；`tsc` + `vite build`；`playwright` 61 passed；JS 许可证检查通过）
- 2026-12-05 `mise run ent-generate-check`（终版复核）→ 退出码 0
- 2026-12-05 `mise run migration-check` → 退出码 0（`pre-release single-baseline migration check passed`，`ok internal/meta 0.005s`）
- 2026-12-05 `mise run design-lint` → 退出码 0（0 errors，1 pre-existing warning on `components.tabs-list`）
- 2026-12-05 `mise run fmt-check` → 退出码 0
- 2026-12-05 `mise run vet` → 退出码 0
- 2026-12-05 `mise run lint` → 退出码 0（`alert-lease-clock-check` 通过；`golangci-lint` `0 issues.`，初次命中 `alert_persistence.go` `sqlclosecheck` 已抽离 `loadChannelProjectsBatchTx` 修复并通过）
- 2026-12-05 `mise run test` → 退出码 0（`CGO_ENABLED=0 go test ./...` 全包通过，含 `internal/meta` `7.596s`、`internal/alert` `7.637s`、`internal/gateway` `29.853s`）
- 2026-12-05 `mise run test-meta-pg` → 退出码 0（`ok internal/meta 25.027s`）
- 2026-12-05 `mise run e2e-contract-check` → 退出码 0
- 2026-12-05 `mise run e2e` → 退出码 0（`PASS e2e: consolidated functional and recovery evidence complete`，353.77s）
- 2026-12-05 `mise run e2e-ha` → 退出码 0（`PASS: cluster and S3 multi-replica e2e`，101.22s）
- 2026-12-05 Review 修复与 `git rebase origin/main`（`06c79f9`）→ 零冲突合入；落地 `DeleteChannel`/`UpdateChannel` 失效 `cfgCache`、Outbox 跨项目错配 `maxAttempts=1` 直接标 `dead`、导出 `outbound.IsCloudMetadataHostname` 供 `internal/scrape/config.go` 复用、`alerts-contract.test.ts` 与现行统一脱敏契约对齐、`channels-page.tsx` 收拢 `invalidateChannelQueries` 与 `alert_api_test.go` 抽离 `sendProjectChannelJSON`
- 2026-12-05 本机受影响范围轻量单测复核（按指示本机跳过重型 `e2e`/`e2e-ha`/`test-meta-pg`/Playwright，改由取代 PR CI 全量验证）：
  - `mise run fmt-check` → 退出码 0
  - `CGO_ENABLED=0 mise exec -- go vet ./internal/outbound/... ./internal/scrape/... ./internal/alert/... ./internal/gateway/...` → 退出码 0
  - `CGO_ENABLED=0 mise exec -- go test -count=1 ./internal/outbound ./internal/scrape ./internal/alert` → 退出码 0（`outbound 0.003s`、`scrape 1.125s`、`alert 5.784s`）
  - `CGO_ENABLED=0 mise exec -- go test -count=1 ./internal/gateway -run 'TestChannel|TestChannels|TestAlertAPI|TestProjectRBAC|TestRoutePolicy'` → 退出码 0（`0.583s`）
  - `mise exec -- pnpm --dir web exec vitest run src/lib/api/alerts-contract.test.ts src/lib/auth/permissions.test.ts src/lib/project/route-scope.test.ts` → 退出码 0（`3 files / 17 tests passed`）
  - `mise exec -- pnpm --dir web exec tsc --noEmit` → 退出码 0
