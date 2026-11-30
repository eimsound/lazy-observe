---
status: accepted
---

# 项目级显式访问控制、角色下沉与项目化通知渠道（#364）

> Aligned with [P03](../DECISION-PRINCIPLES.md#p03-发布前预览期不背兼容债废弃路径直接删除)、[P04](../DECISION-PRINCIPLES.md#p04-凭据按能力最小化物理隔离公开凭据与保密凭据永不混用)、[P05](../DECISION-PRINCIPLES.md#p05-项目访问默认显式授权无全局暗默可见项目内成员自助闭环)、[P06](../DECISION-PRINCIPLES.md#p06-用行为级深模块接缝隔离底层实现拒绝浅层逐表仓储)。

## 背景

此前网关只在用户表维护全局三档角色（`admin`/`member`/`viewer`），所有已登录用户均可见并查询实例内的全部项目——包括承载平台自身错误与回放的自观测项目 `lazy-observe`（[ADR 0016](0016-web-self-monitoring.md)）；`lou_` 用户 API Token 也能查询用户可及的全部项目，而通知渠道则全实例共享。随着 #364 推进项目级可见性隔离与权限控制，我们需要确定账号全局角色、项目可见性与角色粒度、`lou_` Token 作用域、通知渠道归属及错误契约。

## 决策

### 1. 全局两档（`admin` / `user`）+ 所有项目强制显式成员表及每项目角色

- **简化全局账号角色**：依据预发布期不背兼容债原则，用户全局角色收口为两档——**`admin`**（系统管理员，隐式拥有实例全部项目管理、用户、AI 全局配置、审计与诊断能力，且默认有权进入任意项目、不写入成员表）与 **`user`**（普通用户，本身不含项目内读写权力）；直接移除原有多余的全局 `member` / `viewer` 概念。
- **取消「全员可见」，强制显式项目授权**：不设 `all_users` 开关。任何新建或内置项目（含 `default` 与受保护的 `lazy-observe`）初始都只有全局 `admin` 可见；普通 `user` 必须由 `admin` 显式加入 `project_members(project_id, user_id, role)`，并按项目分配 **`member`**（可写告警规则、通知渠道、Issue、抓取目标、人工分析触发）或 **`viewer`**（项目内只读）。
- **内置自观测项目特殊约束**：`lazy-observe` 作为受保护项目仍不可被删改名或手动吊销自观测 Token，且永不开放全员访问；但 **`admin` 可以显式把个别 `user` 加入 `lazy-observe` 的成员表**（授予 `viewer` 或 `member`）以便协同排查平台自身报错，所有成员增删改均写入审计日志。
- **成员管理与状态码契约**：项目成员列表的读取与变更均仅限 `admin`；`GET /api/system/info` 维持登录后可读实例只读元信息。请求中项目不存在时返回 **`404 project_not_found`**；项目存在但当前用户无权访问时统一返回 **`403 project_forbidden`**（绝不返回 `401`）；`GET /api/projects` 只返回当前用户及持有的凭据有权进入的项目。

### 2. `lou_` 用户 API Token 项目子集与 fail-closed 语义

- **`project_scope` 显式列防止删项目提权**：`user_api_tokens` 表增加 `project_scope` 枚举列（默认 `all_accessible` / 可选 `selected_projects`）及 `user_api_token_projects(token_id, project_id)` 关联表。严禁用「关联表无行」代表全权限：当模式为 `selected_projects` 且所绑项目全被删除后，该 Token 只能访问 **0 个项目**（严格 fail-closed）。
- **生效规则与不可变性**：`selected_projects` 创建时必须至少传入 1 个合法且调用者本人当前有权访问的项目；实际生效永远取 **用户当前有权访问项目 ∩ Token 绑定项目子集**（并在进入项目后使用该用户在该项目的有效角色）；创建后范围不可原地修改（调整范围请新建并吊销旧 Token）；持范围限定 Token 请求 `GET /api/projects` 时仅返回交集项目。

### 3. 接缝归属、前后端权责与自观测隐私延续

- **访问判定收口至 `internal/account`**：项目访问权限与项目内有效角色判定集中放入 `internal/account`，明确作为 [ADR 0005](0005-centralize-current-user-access-behavior.md) 当前用户访问接缝的延伸；项目与成员管理业务规则校验（包含参数合法性、`lazy-observe` 保护及审计事实生成）归入 `internal/management`；网关中间件与前端 `permissions.ts` 改为依据当前活动项目的有效角色计算能力与可见路由。
- **继续保留管理页 `data-lo-block`**：鉴于 `admin` 可将个别普通 `user` 加入 `lazy-observe` 成员表，在开启 `web_replay` 时，控制台继续长期保留非 `viewer` 管理路由（用户管理、全局 AI 配置、审计日志、诊断等）与一次性明文 Token/会话/回放播放器卡片的 `data-lo-block` 遮罩，防止协同排查时通过录屏旁路看到管理员页 DOM。

### 4. 通知渠道项目化、项目内 `member` 自助与 `#370` 冲突校准

- **通知渠道改为项目级资源**：否决历史 `#370` 讨论中将通知渠道视为实例级移入「系统」组的假设；通知渠道归属到具体项目（`notification_channels` 归属 `project_id`）并**留在项目级「告警」导航分组中**。
- **开放项目内 `member` 渠道管理与测试**：渠道完成项目化后，有权访问该项目的 **`member`（及全局 `admin`）均可创建、编辑、删除与测试本项目的通知渠道**（刻意调整早先因全局共享而由 PR #229 确立的仅 `admin` 写/测限制，使项目团队成员可自主闭环配置告警）。实施时必须同步落地出站目标地址 SSRF 防护校验、脱敏返回密钥字段及完整审计留痕。
- **交付切片拆分**：通知渠道项目化拆为紧邻独立配套 Issue 推进；`#364` 主干按三段垂直切片依次落地：① **`364-A`**（数据库基线更新、`internal/meta`、`internal/account` 与 `internal/management` 核心不变量与单测）；② **`364-B`**（网关全量项目路由拦截、`lou_` Token 范围接口与权限矩阵/版本矩阵同步）；③ **`364-C`**（Web 控制台 0 项目空态、无权 403 引导、项目成员角色配制界面与 Token 范围选择）。

## 后果

- 全局 `member`/`viewer` 字段及其旧式接口契约在 `364-A`/`364-B` 直接移除更新 `001_baseline.sql` 与协议矩阵文档，开发数据库与预览实例在升级后需按 [ADR 0002](0002-pre-release-single-database-baseline.md) 重建。
- 在紧邻的通知渠道项目化配套 Issue 落地前，通知渠道暂维持既有全局共享与仅 `admin` 写限制；合并上线后随即按本决策切换至项目隔离及项目内 `member` 自助模式。
