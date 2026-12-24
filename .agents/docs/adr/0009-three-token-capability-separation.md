---
status: accepted
---

# 三类项目/用户 Token 物理分表与能力严格隔离

> Aligned with [P03](../DECISION-PRINCIPLES.md#p03-发布前预览期不背兼容债废弃路径直接删除)、[P04](../DECISION-PRINCIPLES.md#p04-凭据按最小能力物理隔离公开凭据与保密凭据永不混用)。  
> 注：本文件由原「项目 API Token 仅摄取」与「Source Map 独立上传 Token」合并而成，后续项目范围控制对 `lou_` 的扩展见 [ADR 0018](0018-project-scoped-access-control.md)。

## 背景

浏览器端接入 SDK 时，项目 API Token 必须嵌入公开页面，任何匿名访客都可直接提取。如果同一枚项目 Token 既能写入遥测又能读取查询或覆盖发布制品的 Source Map，访客就能读取整个项目的日志、链路与会话回放，或向任意 `release` 上传篡改后的 Source Map 伪造堆栈还原并打满存储。同时我们不希望用个人用户 Token 来长期跑 CI 上传流水线。

## 决策：能力矩阵与物理隔离

平台按信任边界严格划分四类 Bearer/会话凭据（所有秘钥均以 SHA-256 摘要入库，明文仅创建时返回一次）：

| 凭据类型 | 前缀 | 存放位置 | 允许能力 | 越权错误码 |
| :--- | :--- | :--- | :--- | :--- |
| **项目 API Token** | `lo_` | 公开网页 / 客户端 DSN | **仅遥测摄取**（OTLP HTTP/gRPC、Private、Replay、Profile、Remote Write） | 访问任何读路由、MCP、系统信息或 Source Map 上传均返回 `403`（`ingest_only_token` / `source_map_upload_token_required`） |
| **Source Map 上传 Token** | `los_` | 接入方 CI Secret（保密） | **仅所属项目 Source Map 上传**（`POST /api/releases/:release/sourcemaps`） | 访问摄取、查询、`/mcp` 或管理 API 返回 `403 upload_only_token` |
| **用户 API Token** | `lou_` | 本地脚本 / MCP / Grafana | **仅关联用户的有权限读取与 MCP**（配合 `X-LO-Project`，受 [ADR 0018](0018-project-scoped-access-control.md) 范围控制） | 访问摄取或 Source Map 上传返回 `403 source_map_upload_token_required` / 鉴权拒绝 |
| **Web 登录会话** | `lss_` | HTTP-only Cookie | Web UI 读写与自观测引导（`authSessionOnly`） | 新签会话前缀故意区别于 `los_`，防混用 |
| **Agent Token** | `loa_` | 外置 Issue AI Agent 所在主机的文件（保密） | **仅 Issue AI 的 Agent 端口**（领取、续租、提交结果；见 [ADR 0019](0019-issue-ai-agent-pulls-work.md)） | 访问摄取、上传、查询或管理 API 返回 `403 agent_only_token`；`lo_`、`los_`、`lou_` 访问 Agent 端口返回 `403 agent_token_required`，仅带会话或未认证返回 `401` |

- **物理分表而不靠单表 `kind` 字段**：`project_api_tokens`、`user_api_tokens`、`source_map_upload_tokens` 与 `ai_agent_tokens` 分别建表并绑定各自独立的认证器（Authenticator）。摄取路径结构上无法识别 `los_` 或 `lou_`，上传路径结构上无法识别 `lo_` 或 `lou_`，杜绝任意新查询漏写 `kind` 条件带来的提权漏洞；代价是接受 `source_map_upload_tokens` 与 `project_api_tokens` 的结构代码重复。
- **DSN 形态兼容但能力分流**：客户端 SDK 与 Source Map 上传工具/插件均保持 `<origin>/p/<slug>@<token>` 形式，但遥测 DSN 只认 `lo_`，`los_` 专供构建期上传工具，`/mcp` 与外部仪表盘数据源只认 `lou_` + `X-LO-Project`。
- **管理与吊销语义**：`lo_` 与 `los_`（受保护自观测项目的特殊引导生命周期见 [ADR 0016](0016-web-self-monitoring.md)）均由 `admin` 通过对应项目管理接口创建与吊销并写审计日志（含 `source_map_upload_token.create` / `revoke`，不含明文密钥）。吊销在当前副本借助存储 revision 缓存立即生效，其余 HA 副本最迟随 30 秒认证缓存过期失效；`last_used_at` 至多每分钟更新一次且更新失败不阻塞业务。`loa_` 由实例管理员创建与吊销，审计记录 `ai_agent_token.create` / `ai_agent_token.revoke`，不含明文。Agent 端口每次请求直接查库，不缓存鉴权结果；吊销提交后所有副本的下一次鉴权立即生效，无需 Redis。

## 已拒绝的方案

- **在 `project_api_tokens` 上增加 `scope` / `kind` 字段（拒绝）**：会把不安全的高权模式（如 `ingest_query`）留在项目 Token 路径中，还要逐条修改所有查询、自观测 Token 引导与双基线唯一约束。
- **用 `lou_` 用户 Token 跑 CI 上传 Source Map（拒绝）**：把 CI 绑定到个人账号会在成员离职时中断发布，且 `lou_` 自带超出上传所需的查询权限。
- **仅禁止覆盖同名 Source Map 文件（拒绝）**：仍无法阻止公开页持 `lo_` 的访客抢注未发布 `release` 名或不断写入垃圾体积打满对象存储。

## 后果

- 依据 [ADR 0002](0002-pre-release-single-database-baseline.md) 预发布不保留旧版本兼容行为，无旧式可查询项目 Token 的回退开关。
- 所有面向用户的 SDK 接入指南、版本兼容矩阵、性能测试脚本与 E2E 旅程（`LO_PERF_TOKEN` / `LO_PERF_QUERY_TOKEN` / 上传 Token）均严格遵守此三类凭据分工。
