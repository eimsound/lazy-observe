# 服务端与客户端 SDK 版本兼容矩阵

本文件是 lazy-observe 服务端与四种客户端 SDK（Go / Node / Browser / Python）之间版本兼容关系的事实来源（source of truth）。服务端发版、SDK 发版、协议变更都以此文档为准，并随发布持续更新。

## 1. 总则：为什么用声明式矩阵，而不是运行时握手

当前处于 GA 前（v0.x）阶段，业务量小、变更频繁，为“服务端与 SDK 协商协议版本”引入运行时握手（例如协议版本请求头加 SDK 上报自身版本再触发服务端行为分支）的成本高于收益：它要求两端同时上线协商逻辑、维护版本映射表、处理未知版本回退，而在 GA 前阶段这些逻辑几乎每次发布都会被重写或删除。

因此现阶段采用声明式矩阵与 CI 强制的组合：

- 统一协议版本号：见“协议锚点”，由矩阵文档承载；
- 声明式矩阵文档：即本文件，服务端协议版本为锚点，`sdk/` 下各语言 README 引用本文件；
- 单仓强制：服务端与四个 SDK 位于同一仓库（`sdk/{go,node,browser,python}`），协议改动与本矩阵在同一个 PR 里修改，同一次 CI 同时覆盖两端（见第 4 节“维护规则”）；
- SDK 降级守则：私有 ingest 端点返回 404/4xx 时静默降级并上报 diagnostics，绝不对应用抛错。

进入正式可用（GA）后，矩阵将升级为强校验：服务端与 SDK 上线 `X-LO-Protocol-Version` 请求头与 SDK diagnostics 版本上报，CI 把“矩阵一致性”从人工维护的文档约定提升为自动化检查。第 6 节给出了完整迁移路径。

## 2. 协议锚点（Protocol Anchor）

当前 v0.x（GA 前）服务端协议基线为 **v0**（尚无握手、尚无版本协商字段）。服务端以二进制编译期注入的 `main.Version`（未发布开发构建为 `dev`，发版时由 `-ldflags` 注入如 `0.1.0` 的语义化版本，即去掉 `v` 前缀的 tag）配合此协议版本对外服务。服务端协议版本由本矩阵文档唯一记录，不写入任何请求字段。

### 2.1 当前受支持的协议面

| 协议面 | 端点 | 说明 |
| --- | --- | --- |
| OTLP / metrics (HTTP) | `POST /v1/metrics` | OpenTelemetry 协议，标准 OTLP/HTTP 载荷；支持可选 `Content-Encoding: gzip`（`x-gzip`），强制 52 MiB 解压体积上限并按解压字节计入 `ingest_rate_limit`，远程 VictoriaMetrics 上游走流式校验透传，本地回环池化解压为明文 |
| OTLP / logs (HTTP) | `POST /v1/logs` | 由网关转发至 VictoriaLogs `insert/opentelemetry/v1/logs`；支持可选 `Content-Encoding: gzip`（`x-gzip`），强制 52 MiB 解压上限并按解压字节限流，远程上游流式校验透传，本地回环池化解压为明文 |
| OTLP / traces (HTTP) | `POST /v1/traces` | 由网关转发至 VictoriaTraces `insert/opentelemetry/v1/traces`；支持可选 `Content-Encoding: gzip`（`x-gzip`），强制 52 MiB 解压上限并按解压字节限流，远程上游流式校验透传，本地回环池化解压为明文 |
| OTLP / traces (gRPC) | `opentelemetry.proto.collector.trace.v1.TraceService/Export` | 原生 OTLP/gRPC 摄入（默认地址 `:4317`，通过 `otlp_grpc.enabled` 启用，支持 gzip 与原生 TLS），转发至 VictoriaTraces `insert/opentelemetry/v1/traces` |
| OTLP / metrics (gRPC) | `opentelemetry.proto.collector.metrics.v1.MetricsService/Export` | 原生 OTLP/gRPC 摄入（默认地址 `:4317`），转发至 VictoriaMetrics `opentelemetry/v1/metrics` 并注入受信任 `extra_label=project_id=<slug>` |
| OTLP / logs (gRPC) | `opentelemetry.proto.collector.logs.v1.LogsService/Export` | 原生 OTLP/gRPC 摄入（默认地址 `:4317`），转发至 VictoriaLogs `insert/opentelemetry/v1/logs` |
| 私有 ingest | `POST /api/events/errors` | 错误事件上报 |
| 私有 ingest | `POST /api/events/vitals` | Web Vitals 上报；未知指标名跳过并计数（第 5 节），响应含 `rejected`；支持可选低基数设备与地理维度字段（见下方说明） |
| 私有查询 | `GET /api/v1/performance/endpoints` | 项目隔离的后端 HTTP 接口延迟、吞吐与错误率聚合查询（源自 `http.server.request.duration`）；每行返回 `route`（`string \| null`）与 `route_unmatched`（布尔值） |
| 私有查询 | `GET /api/v1/performance/vitals` | 项目隔离的 Web Vitals 聚合与维度分解查询（`by_page`、`by_device`、`by_browser`、`by_os`、`by_country`），支持 `page`/`device_type`/`browser_family`/`os_family`/`country` 筛选 |
| 私有 ingest | `POST /api/events/diagnostics` | SDK 诊断信息上报；未知 `signal` / `reason` 跳过并计数（第 5 节），响应含 `rejected` |
| 私有 ingest | `POST /api/replay/segments` | 会话回放分段上报；采用固定路径并通过 `X-LO-Replay-Session` 与 `X-LO-Replay-Seq` 请求头传递元数据（保留 `session_id` / `seq` query 兼容回退，同时存在且不一致时返回 `400`，CORS 放行这两个请求头）；对单层单 member 且无尾随数据的 `Content-Encoding: gzip`（`x-gzip`）负载强制 5 MiB 解压上限并在 `len(rawGzip) < len(decoded)` 且 `<= 5 MiB` 时跳过二次重压缩直接透传保存原始 gzip，同时保留基于解码明文字节的 `sha256` 去重与 `ingest_rate_limit` 计数 |
| 私有 ingest | `POST /api/profiles` | 持续剖析（pprof）上报 |
| 私有上传 | `POST /api/releases/:release/sourcemaps` | Source Map 制品上传；只接受 Source Map 上传 Token（`los_...`，第 2.2 节），项目 API Token 与用户 API Token 返回 `403` `source_map_upload_token_required`。当未配置 Source Map 存储时返回 `503 Service Unavailable`；当上传保护 pin 在提交前过期，或目标摘要正被活跃的孤儿清扫租约隔离（删除失败或清扫器崩溃后最长持续 5 分钟的租约 TTL）时，返回可重试的 `503 Service Unavailable`。对象写入失败返回 `500 Internal Server Error` |
| 自身运维指标 | `GET /metrics` | Prometheus 文本格式 0.0.4（`text/plain; version=0.0.4; charset=utf-8`）；通过 `metrics_endpoint.enabled` 显式开启（默认关闭），默认需管理员鉴权，可选静态 scrape Bearer Token 或显式 `allow_unauthenticated`；启用内嵌 Web UI 时，浏览器对 `/metrics` 的文档导航（`text/html`）返回控制台 SPA 壳页，其余客户端始终遵循指标端点契约（第 2.2 节） |
| 前端自监控配置 | `GET /api/system/self-monitoring` | 会话鉴权只读接口（`authSessionOnly`，`Cache-Control: no-store`；拒绝未认证与 `lou_...` 用户 API Token 并返回 `401`，拒绝处于 `must_change_password` 的会话并返回 `403 password_change_required`）。受 `self_monitoring.enabled`、`self_monitoring.web` 与 `self_monitoring.web_replay` 控制；禁用时返回 `{ enabled: false }`，启用时返回 `{ enabled: true, project_slug, token, service_name, release, replay_enabled? }` 与派生自平台密钥的 `self-monitoring-web` 项目摄取 Token（`lo_...`）（向后兼容新增端点，协议版本仍为 **v0**） |
| 控制台管理 | `GET`/`POST /api/alert-rules`、`PATCH`/`PUT`/`DELETE /api/alert-rules/:id` | 项目隔离的原生告警规则增删改查（需会话 Cookie 或用户 API Token，拒绝项目 API Token）；规则可选携带按规则覆盖的 `evaluation_interval` 与 `repeat_interval`（见下方说明） |
| 控制台查询 | `GET /api/alerts`、`GET /api/v1/alerts` | 项目隔离的告警事件列表，支持可选精确筛选参数 `status`（`firing` 或 `resolved`）、`inhibited`（`true` 或 `false`）、`fingerprint`（最长 128 个 Unicode 字符，不含空白与 Unicode 控制字符）与 `rule`（规则名，最长 256 个 Unicode 字符，不含 Unicode 控制字符，与规则创建/更新共用同一校验规则），按 `starts_at DESC, id DESC` 排序并返回 JSON 数组。默认与上限受 `limit` 约束（默认 `100`，最大 `500`），键集分页使用成对参数 `before_starts_at`（非零 RFC3339/RFC3339Nano；时区偏移中的 `+` 须 URL 编码为 `%2B`）与 `before_id`（正 32 位整数）；`status` 与 `inhibited` 为空时视为未传，其余参数（`fingerprint`、`rule`、`limit` 与游标参数）传入空值，或任意参数缺配、格式错误、非法或越界均返回 `400`（协议 **v0** 下向后兼容扩展） |
| 控制台管理 | `GET`/`PUT /api/projects/:id/alert-config` | 项目隔离的平台告警配置（`new_issue`、`regression`、`error_rate_threshold_per_min`、默认 `channel_ids`）；需项目内 `member` 或全局 `admin` 角色（项目 `viewer` 返回 `403`，未授权用户返回 `403 project_forbidden`，需会话 Cookie 或用户 API Token，拒绝项目 API Token） |
| 控制台管理 | `GET /api/system/info` | 实例只读元信息（`authUser`）；任意已登录 `admin` 或 `user` 在拥有 0 个项目权限时仍可读（拒绝项目 API Token 并返回 `403 ingest_only_token`） |
| 控制台管理 | `GET /api/projects`、`GET /api/projects/:id` | 返回当前凭据有权进入的项目（会话凭据或 `lou_` Token 与 `project_ids` 的交集），每个项目携带当前有效角色 `role`（`admin` / `member` / `viewer`）；项目不存在返回 `404 project_not_found`，无权访问返回 `403 project_forbidden` |
| 控制台管理 | `GET /api/projects/:id/members`、`PUT`/`DELETE /api/projects/:id/members/:userID` | 仅限全局 `admin`（变更需 `X-CSRF-Token`）。管理项目级显式 `member`/`viewer` 成员关系（支持为 `lazy-observe` 授予协作排障权限，禁止把全局 `admin` 加入成员表）；`GET` 返回 `{"members":[...]}`、`PUT` 返回成员对象、`DELETE` 返回 `204`，并写入 `project_member.upsert` / `project_member.delete` 审计记录 |
| 控制台管理 | `GET`/`POST /api/auth/tokens`、`DELETE /api/auth/tokens/:tokenID` | 仅限浏览器会话（`POST` 与 `DELETE` 需 `X-CSRF-Token`）。`POST` 可选传入 `project_scope`（默认 `all_accessible`，可选 `selected_projects`）与 `project_ids`；`selected_projects` 须至少指定 1 个调用者可访问的项目且不可扩容，绑定项目全部删除后降为 0 个项目（fail-closed）；`GET` 返回每个 Token 的 `project_scope` 与 `project_ids` |
| 控制台管理 | `GET`/`POST /api/channels`、`PATCH`/`PUT`/`DELETE /api/channels/:id`、`POST /api/channels/:id/test` | 项目隔离的通知渠道管理：按 `X-LO-Project` 校验并要求项目内 `member` 或全局 `admin` 角色（`viewer` 返回 `403`，未授权返回 `403 project_forbidden`，项目不存在返回 `404 project_not_found`；需会话 Cookie 或用户 API Token，拒绝项目 API Token）。响应中的 `config` 密钥字段始终脱敏（`[REDACTED]`），渠道名称按项目唯一，跨项目 ID 返回 `404`，`alert-rules` / `alert-config` 绑定非本项目渠道返回 `400` |
| 控制台管理 | `GET`/`POST /api/scrape-targets`、`GET /api/scrape-targets/health`、`GET`/`PATCH`/`PUT`/`DELETE /api/scrape-targets/:id`、`GET /api/scrape-targets/:id/health` | 项目隔离的受管 `vmagent` 抓取目标管理：需 `X-LO-Project` 与会话 Cookie 或用户 API Token（`lou_...`；项目 API Token 返回 `403 ingest_only_token`）。读取支持项目 `viewer`/`member` 或全局 `admin`，写入需项目 `member` 或全局 `admin`（`viewer` 返回 `403`，未授权返回 `403 project_forbidden`，项目不存在返回 `404 project_not_found`，会话写入需 `X-CSRF-Token`）；抓取功能关闭或未配置 `storage.metrics.ingest_url` 时返回 `503`。`GET /api/scrape-targets/:id/health` 返回 `{ status, last_scrape_at, scrape_job, last_error? }`，其中可选字段 `last_error`（当 `status` 为 `"up"` 或未记录出站错误时省略）在抓取代理拒绝目标（策略拦截或触发并发上限）或代理未就绪时返回脱敏后的原因。`GET /api/scrape-targets/health` 返回按 `target_id` 升序排列的 `{ items: [{ target_id, status, last_scrape_at, scrape_job, last_error? }] }`：已禁用的目标直接返回 `status: "unknown"`、`last_scrape_at: null` 并省略 `last_error`，不查询指标存储；已启用目标复用与 `GET /api/scrape-targets/:id/health` 相同的序列归约和可选 `last_error` 语义（向后兼容新增端点与可选字段，协议版本仍为 **v0**） |

`POST /api/events/diagnostics` 的枚举值当前为：

- `signal`：`error` / `trace` / `vitals` / `replay` / `diagnostic`；
- `reason`：`queue_full` / `retry_exhausted` / `shutdown_budget` / `server_rejected`。

`POST /api/events/vitals` 每条指标项可选携带以下低基数维度字段（缺省完全向后兼容，协议版本仍为 **v0**）：

- `device_type`：仅限 `desktop` / `mobile` / `tablet` / `unknown`；客户端省略时服务端按 `User-Agent` 低基数回退归一，非白名单值一律归一为 `unknown`；
- `browser_family`：仅限 `chrome` / `edge` / `safari` / `firefox` / `opera` / `other`；客户端省略时服务端按 `User-Agent` 回退归一，非白名单值一律归一为 `other`；
- `os_family`：仅限 `windows` / `macos` / `ios` / `android` / `linux` / `chromeos` / `other`；客户端省略时服务端按 `User-Agent` 回退归一，非白名单值一律归一为 `other`；
- `country`：2 位大写 ASCII ISO 3166-1 alpha-2 国家码（如 `US`/`CN`，排除 `XX`/`T1`/`ZZ`/`A1`/`A2`/`O1` 等未知占位码，非法值归一为 `unknown`）。仅当请求来自 `security.trusted_proxies` 信任的代理时，优先提取标准边缘头（`CF-IPCountry`、`CloudFront-Viewer-Country`、`X-Vercel-IP-Country`、`X-Country-Code`）；无受信任边缘头时才采纳 SDK 显式传入的合法 2 位国家码，否则一律记为 `unknown`。服务端绝不将客户端真实 IP、原始 `User-Agent` 或自由文本写入指标标签。

`GET /api/v1/performance/vitals`（需会话 Cookie 或用户 API Token，拒绝项目 API Token 并强制项目隔离）返回 `{ start, end, step_seconds, filters, summary, total_samples, by_page, by_device, by_browser, by_os, by_country, truncated }`，历史无维度标签的序列在聚合与筛选时自动归入 `unknown` / `other`。

告警规则的 `evaluation_interval`（可选字段，缺省完全向后兼容，协议版本仍为 **v0**）：

- 请求：Prometheus 时长字符串，如 `30s`、`1m30s`。`PATCH`/`PUT` 省略该键保持原值，传 `""` 或 `null` 恢复为信号默认值；服务端按规范形式存储（`60s` 存为 `1m`）。
- 取值范围：须为 `5s`（评估主循环 tick）的整数倍，`metrics` 规则 `5s`–`1h`，`logs` 规则 `30s`–`1h`；越界值，以及切换信号后已存覆盖值超出新信号范围的更新，返回 `400`。
- 响应：`evaluation_interval` 为已存的覆盖值（`""` 表示信号默认），只读的 `effective_evaluation_interval` 为评估器实际使用的间隔（未覆盖时 `metrics` 为 `5s`，`logs` 为 `1m`）。

告警规则的 `repeat_interval`（可选字段，缺省完全向后兼容，协议版本仍为 **v0**）：

- 请求：整秒的 Prometheus 时长字符串，如 `30m`、`1h`、`1d`。`PATCH`/`PUT` 省略该键保持原值，传 `""` 或 `null` 恢复为全局 `alert.repeat_interval`（默认 `1h`）；服务端按 `d`/`h`/`m`/`s` 单位的规范形式存储（`60m` 存为 `1h`，`168h` 存为 `7d`）。
- 取值范围：`1m`–`7d`；无法解析或越界的值返回 `400`。没有“不再重复”取值，也没有最大发送次数。
- 生效方式：修改不会重置触发状态或告警事件，已在触发中的规则在下一次评估时即按新间隔判断。重复通知在每次评估时判断，实际间隔不会短于规则的 `evaluation_interval`。仅原生规则带此字段，平台告警（`new_issue`、`regression`、`error_rate_spike`）不受影响。
- 响应：`repeat_interval` 为已存的覆盖值（`""` 表示继承全局默认），只读的 `effective_repeat_interval` 为评估器实际使用的间隔。

告警规则的 `name`、`severity` 与 `annotations`（收紧校验，协议版本仍为 **v0**）：

- `name` 去除首尾空白后须为非空合法 UTF-8，最长 256 个 Unicode 字符，不得包含任何 Unicode 控制字符（含制表符、换行与 `U+0085` 等 C1 控制字符）。`POST`/`PATCH`/`PUT /api/alert-rules` 与 `GET /api/alerts?rule=` 共用同一校验器，非法值返回 `400`。
- `severity` 仅允许 `critical`、`warning`、`info`。`POST` 留空默认 `warning`；`PATCH`/`PUT` 留空保持原值；其他取值返回 `400`。校验上线前已存的规则在下次修改级别前保持原值。
- `annotations` 的每个值都是 Go `text/template`，预置 `$labels`（告警标签 map，如 `{{$labels.instance}}`）与 `$value`（样本值，浮点数，如 `{{printf "%.0f" $value}}`），缺失的标签渲染为空串。`POST`/`PATCH`/`PUT` 遇到模板语法错误返回 `400`；不含 `{{` 的值按原文存储与展示。`annotations.summary` 是告警标题模板；`name` 仍是稳定的规则标识，用于 `alertname` 匹配与 `/alerts?rule=<name>`。

服务端不认识的新增枚举值不会导致整批拒绝，详见第 2.3 节与第 5 节。

后端三端 SDK（Go / Node / Python）的 OTLP/HTTP 载荷压缩默认保持 `"none"`，可通过显式 `Compression` / `compression` 配置或标准 `OTEL_EXPORTER_OTLP_COMPRESSION`、`OTEL_EXPORTER_OTLP_<SIGNAL>_COMPRESSION` 环境变量按信号启用 `"gzip"`（优先级：显式配置 > 信号级环境变量 > 全局环境变量 > `"none"`）。网关对未压缩、池化解压与流式透传三种路径统一强制 52 MiB 解压体上限，并统一按解压后的明文字节数计入 `ingest_rate_limit`。

**后端 SDK HTTP 服务端遥测契约。** 三个后端 SDK（Go Fiber、Node Express、Python Django WSGI/ASGI 与 DRF）统一上报 `http.server.request.duration`（秒级直方图）与 `http.server.active_requests`（上下计数器）两项 HTTP 服务端指标；原 Express 独有的请求计数 Counter 已移除，请求数统一从 `http.server.request.duration_count` 推导。遵循 OpenTelemetry HTTP 语义约定：

- **协议与错误类型。** 两项 HTTP 指标沿用服务端 Span 的 `url.scheme`（`http` 或 `https`）。活跃请求计数增减时使用同一组方法和协议属性。对于 5xx 响应，耗时直方图和 Span 将 `error.type` 设为状态码字符串（如 `"503"`），2xx、3xx 和 4xx 响应则省略该属性。映射为 HTTP 500 的异常和 panic 记录 `"500"`。 Express 按应用的 `trust proxy` 设置读取 `req.protocol`。若连接在发送响应头前关闭，SDK 记录 `error.type="connection_closed"` 并省略 `http.response.status_code`。性能接口按服务、方法和路由汇总，合并这两个标签取值不同的序列。
- **路由模板**：命中带字符串模板的路由（含 Go Fiber 路由组、在 `init()` / `lo.express()` 之后注册的 Express 固定段数静态/参数化/嵌套字符串挂载，以及 Django `include` 挂载）时，将 `http.route` 设为低基数路由模板并将服务端 Span 命名为 `<METHOD> <route>`，绝不泄露具体请求路径、`req.baseUrl` 或请求大小写。未匹配路由，或命中无固定段数字符串模板的路由/挂载（如 Express 正则、数组或变长段路由/挂载、在 `init()` / `lo.express()` 之前完成挂载的路由，以及仅挂载在子路由内部的 `lo.express()`）时，不在 Span、指标和错误事件标签上设置 `http.route`，Span 名称仅保留方法段（取代此前各 SDK 各自使用的 `"_unmatched"`、`"/*"` 与 `"unmatched"` 占位符，且不做历史兼容映射；既有 PromQL 查询与告警规则请改用 `http.route=""` 匹配未命中路由的序列）。
- **方法规范化**：标准 HTTP 方法（`CONNECT`、`DELETE`、`GET`、`HEAD`、`OPTIONS`、`PATCH`、`POST`、`PUT`、`TRACE`）按原值记录；其余进入中间件的方法在 Span、指标和错误事件标签中统一记为 `http.request.method="_OTHER"`，仅在 Span 上记录 `http.request.method_original`，并将 Span 名称的方法段设为 `"HTTP"`（`HTTP` 或 `HTTP <route>`）。（默认 Fiber 在进入中间件前对非标准方法直接返回 `501`，除非通过 `RequestMethods` 显式放行；Node HTTP 解析器会在进入 Express 前对 `FOO123` 等非法方法返回 `400`，但会放行 `PROPFIND` 等扩展方法进入中间件。）
- **性能接口与滚动升级提示**：`GET /api/v1/performance/endpoints` 不再丢弃缺失 `http.route` 的序列，也不使用魔数字符串，而是以 `{ route: null, route_unmatched: true }` 显式表示未匹配路由（已匹配路由返回 `{ route: "<模板>", route_unmatched: false }`）。由于 Web 控制台会严格校验该响应结构，在多副本滚动升级期间，若新版前端资源访问到旧版网关（或已打开的旧版标签页收到 `route: null`），「性能 → 后端接口」查询会暂时进入错误态，待全部副本完成升级并刷新页面后恢复正常。

#### Issue AI 设置与连接测试

已登录用户可通过 `GET /api/ai/status` 读取 `enabled`、`provider` 和 `model`。设置响应使用 `has_api_key` 表示是否已保存密钥。管理员可写入 `api_key`，或用 `clear_api_key: true` 清除密钥。更新时可将读取到的 `revision` 作为 `expected_revision` 发送，版本冲突返回 `409`。

管理员通过 `GET /api/ai/settings` 读取设置，通过 `PUT /api/ai/settings` 更新设置。PUT 省略字段时保留原值，两个可空字段可用 `null` 清除。共享的 `max_tokens` 与 Issue AI 输出上限分别配置。

| 字段 | 默认值 | 允许值 |
| --- | --- | --- |
| `issue_analysis_retry_count` | 1 | 重试 0–5 次 |
| `issue_analysis_context_budget_bytes` | 24576 | 4096–1048576 字节 |
| `issue_analysis_history_retention_days` | `null` | 1–365 天，`null` 表示继承 `retention.logs` |
| `issue_analysis_inherited_history_retention_seconds` | `1209600` | GET 与 PUT 响应中的只读字段，表示全局日志保留秒数 |
| `issue_analysis_max_output_tokens` | `null` | 1024–1000000 个 token 或 `null` |
| `issue_analysis_connect_timeout_seconds` | 3 | 1–60 秒，涵盖 DNS、TCP 与 TLS |
| `issue_analysis_total_timeout_seconds` | 300 | 30–3600 秒，计至读完 HTTP 响应体 |

`provider_settings` 是对象。省略时，同一供应商保留原设置，切换供应商则恢复新供应商的默认值。显式提交对象时整体替换，缺失的键使用默认值。DeepSeek 支持两个独立的字符串键，`thinking.type` 可选 `enabled`（默认）或 `disabled`，`reasoning_effort` 可选 `low`、`high`（默认）或 `max`。关闭思考仍保留已配置的强度。OpenAI、Anthropic 和 Ollama 仅接受 `{}`。即使 AI 已关闭，未知键、无效值或将对象设为 `null` 都会返回 HTTP 400。响应中的 `provider_field_specs` 按供应商列出字段名、类型、选项、默认值和说明。

`POST /api/ai/test` 由网关使用已保存并启用的 Issue AI 思考、输出上限和超时设置，同步发起一次非流式请求。输出上限为空时，Anthropic 使用 `max_tokens: 16384`，OpenAI、DeepSeek 和 Ollama 省略输出上限。成功响应含 `executed_from: "gateway"`、`latency_ms`、`model`、`echo` 和 `finish_reason`，有请求 ID 时还会返回 `provider_request_id`。AI 关闭时返回 HTTP 409。供应商调用失败时返回 HTTP 502、诊断类别 `kind` 和 `executed_from`，不回显供应商错误原文或凭据，不回滚设置或禁用 AI。

#### Issue AI 分析与任务状态

成员和管理员通过 `POST /api/issues/:id/ai-analysis` 生成或刷新分析。每次操作须提供新的 `Idempotency-Key`，重试同一操作时复用原键。缺失、空白或非法的键返回 `400`。键去除首尾空白后最多 255 个 UTF-8 字节，不能含控制字符。

- `202 Accepted` 返回 `{job_id, status, coalesced}` 和 `Location: /api/issue-ai/jobs/:job_id`。同一 Issue 已有活动任务时，请求合并到该任务。同一操作者在同一项目对同一 Issue 重放原键会得到原任务 ID，即使 AI 随后被禁用。
- AI 禁用时新请求返回 `409 ai_disabled`。同一操作者在同一项目为其他 Issue 复用原键返回 `409 idempotency_key_conflict`。
- 每个网关进程独立限流，每名操作者跨项目每分钟 6 次，每个项目跨操作者每分钟 10 次。超限返回 `429 rate_limited`，`Retry-After` 给出等待秒数。

有项目读取权限的用户（含查看者）可以使用以下接口。

- `GET /api/issues/:id/ai-analysis` 返回 `200 OK` 和 `{analysis, active_job}`，两项都可为 `null`。最近成功的分析含 `summary`、`probable_causes`、`suggested_actions`、`ai_analysis_at`、可选的 `job_id` 和 `stale`（分析后是否有新事件）。刷新期间、失败或取消后仍可读取上次成功结果。
- `GET /api/issue-ai/jobs/:job_id` 在任务不存在或属于其他项目时返回 `404`。`status` 为 `pending` 或 `running` 时可轮询，进入 `succeeded`、`failed` 或 `cancelled` 后停止。可读字段包括任务、项目与 Issue ID、触发方式、请求者、状态、终止原因、时间戳、尝试次数与上限、准备失败次数和上下文预算。不返回所有者、纪元、租约或凭据。
- `GET /api/issues/:id` 和 `GET /api/v1/issues/:id` 在任务活动期间可通过可选字段 `active_ai_job` 返回相同的任务对象。
- `GET /api/issue-ai/jobs/:job_id/attempts` 返回 `{job_id, attempts}`，按尝试序号排列，首次尝试前返回空数组。每条记录包含模型配置、响应正文、供应商提供的非流式思考内容 `response_reasoning`、时间和诊断信息。`raw_usage` 以字符串保留供应商的原始 JSON，未知的 token 计数为 `null`。
- `GET /api/issue-ai/jobs/:job_id/attempts/:seq/invocation` 返回指定尝试的系统提示词、消息、公开模型参数、端点和请求限制。序号不存在时返回 `404`。
- `GET /api/issue-ai/jobs/:job_id/context` 返回不可变快照的 `context_text`、`context_bytes`、SHA-256 摘要 `digest`、创建时间和带版本号的省略清单 `omission_manifest`。清单按证据类别列出条目数、字节数和省略原因。快照尚未保存时返回 `404`。

上述读取均使用非流式 REST 响应，不消耗 AI 容量。Issue AI 不提供 SSE 端点。任务不存在或属于其他项目时，所有子资源均返回 `404`。

只有任务处于 `pending`、已到 `eligible_at` 且按数据库时钟计算最近 90 秒内没有任何 Agent 心跳时，任务字段 `waiting_for_agent` 才为真。恰好 90 秒前的心跳仍算存活。

网关无法创建任务、读取任务数据或校验已保存的省略清单时，相应接口返回 `503 service_unavailable`。活动任务查询失败时，Issue 详情仍可读取，响应中省略 `active_ai_job`。仅 Agent 存活检查失败时，详情保留活动任务并返回 `waiting_for_agent: false`。

#### 项目自动 Issue AI 分析

有项目访问权限的查看者、成员和管理员可通过 `GET /api/projects/:id/ai-config` 读取配置。响应包含 `project_id`、`automatic_issue_analysis_enabled`（默认 `false`）、`automatic_daily_limit`（整数 1–10000，默认 `20`）、`notify_on_automatic_analysis`（布尔值，默认 `false`），有更新记录时还会返回 `updated_at` 和 `updated_by`。

仅管理员可通过 `PUT /api/projects/:id/ai-config` 更新配置。JSON 请求体可包含 `automatic_issue_analysis_enabled`、`automatic_daily_limit` 和 `notify_on_automatic_analysis` 的任意组合。省略的字段保留原值。未知字段、空值、类型错误或超出范围的上限返回 HTTP 400。响应返回保存后的配置。元数据数据库持久保存配置，重启后仍生效，并按最近 24 小时统计自动任务数。仅当全局 AI 和 `automatic_issue_analysis_enabled` 均开启时，新 Issue 才会触发自动分析。

自动任务的 `eligible_at` 与 `context_cutoff_at` 均为 `created_at` 后 10 秒，手工任务的两个时间点均等于 `created_at`。首次调用前，平台最多等待 5 秒让索引可见。重试复用同一份上下文。关闭项目开关只阻止未来的自动任务，重新开启不会补跑。关闭全局 AI 会取消待处理和运行中的任务，重新启用不会恢复这些任务。

#### Issue AI Agent 凭据与注册表

以下端点仅限实例管理员。启用 CSRF 防护时，使用会话创建或吊销令牌还需通过 CSRF 校验。

| 端点 | 结果 |
| --- | --- |
| `POST /api/ai/agent-tokens` | 发送 `{"name":"runner"}`，名称非空且最多 128 个字符。`201` 响应在元数据之外仅此一次通过 `value` 返回明文。 |
| `GET /api/ai/agent-tokens` | 列出令牌前缀、创建者、最近使用和吊销时间等元数据。 |
| `DELETE /api/ai/agent-tokens/:tokenID` | 按数字 ID 吊销，返回 `204`。重复吊销保留首次吊销时间。 |
| `GET /api/ai/agents` | 按最近心跳从新到旧列出已注册的 Agent。按数据库时钟计算，最近一次心跳距今不超过 90 秒时 `alive` 为真。 |

除这六个端点外，受保护的 HTTP 路由对 `loa_` 返回 `403 agent_only_token`，OTLP/gRPC 返回 `Unauthenticated`。Agent 端口对 `lo_`、`los_`、`lou_` 返回 `403 agent_token_required`，对缺失、无效、已吊销的凭据或仅带会话的请求返回 `401`。每次鉴权直接查库，吊销提交后各副本立即生效。

#### Issue AI Agent HTTP 端口

每次请求使用 `Authorization: Bearer loa_…` 和 JSON 字段 `protocol_version: "issue-ai-agent/v1"`。正文上限 20 MiB，拒绝未知字段。所有响应带 `Cache-Control: no-store`。最后四项都需要 `job_id`、`owner` 和 `claim_epoch`。

| 端点 | 行为 |
| --- | --- |
| `POST /api/ai/agent-port/register` | 注册或心跳。平台从凭据确定 Token ID，强制使用 `external`。 |
| `POST /api/ai/agent-port/claim` | 用 `owner` 和 `limit` 领取任务，返回接管纪元及 `lease_duration_ms`。 |
| `POST /api/ai/agent-port/start-attempt` | 返回固定的模型请求、凭据与 `attempt_id`。同纪元重放不会新增尝试。 |
| `POST /api/ai/agent-port/renew-lease` | 续租并返回剩余时间，或报告取消、纪元陈旧。 |
| `POST /api/ai/agent-port/complete-attempt` | 提交一次 Provider 结果或错误。重复提交返回原结算结果。 |
| `POST /api/ai/agent-port/release` | 关闭时归还尚未开始尝试的任务。 |

操作返回 HTTP 200 时仍需检查业务结果。版本不匹配返回 `409 protocol_mismatch`、`retryable: true` 与 `expected_protocol_version`。遇到版本不匹配、网络故障、响应体读取失败、HTTP 408、429 或 5xx（含 `503 transient`）时，Agent 在租约内保留同一模型响应，暂停领取并重试结算。`400 invalid_request`、`422 rejected`、401、403 或陈旧纪元会终止该次提交。

`ai.agent.mode` 默认 `auto`，在 HA 下解析为 `external`，其他拓扑解析为 `embedded`。`ai.agent.concurrency` 默认 1（1–64，SQLite 每个实例最多持有 8 个任务），`ai.agent.lease_duration` 默认 30s，`ai.agent.lease_renew_interval` 默认 10s。外置进程使用 `lazy-observe agent --platform-url https://observe.example.com --token-file /run/secrets/agent`。Token 仅从文件读取，非回环地址默认要求 HTTPS。连接测试由网关发起，另见[部署指南](deployment.md)。

#### 告警通知载荷

当服务端配置了 `external_url`（`LO_EXTERNAL_URL`）时，出站告警通知会在发送阶段派生绝对控制台链接（未配置 `external_url` 时省略所有链接字段，载荷与既有 **v0** 完全一致；新增可选字段向后兼容，协议版本保持 **v0**）：

- **Webhook JSON**：顶层可选字符串字段 `url` 与每条告警可选字符串字段 `alerts[].url`（未配置 `external_url` 时省略；风暴与渠道测试通知不填 `alerts[].url`）。Issue 告警既有的相对路径字段 `annotations.link` 与 `annotations.issue` 保持不变。
- **Email（`smtp`）**：`issue_ai_analysis` 的正文仅含一行 `AI analysis: <ai_summary>`，可在上方附控制台链接。其他通知的正文为缩进 JSON 载荷，编码时不做 HTML 转义（`&`、`<`、`>` 保持原样）。存在顶层 `url` 时，正文首行为 `View in lazy-observe: <url>`，随后接 `\r\n\r\n` 与 JSON。
- **渲染后的注解**：原生规则告警携带评估期渲染后的注解（渲染失败时为模板原文），Webhook `alerts[].annotations`、SMTP JSON 正文、IM 渠道与控制台告警事件看到的是同一份结果。`resolved` 告警复用最后一次 firing 评估时渲染的注解。
- **Issue AI 分析**：若发布时 `notify_on_automatic_analysis` 为 `true`，自动任务成功后会触发 `issue_ai_analysis` 通知，携带该任务的 `annotations.ai_summary` 和已配置的控制台链接。手工任务不触发此通知。自动 Issue AI 分析已完成时，`new_issue` 告警可携带 `annotations.ai_summary`（单行，最多 500 字符）。不再输出 `ai_probable_causes` 与 `ai_suggested_actions`，`regression` 告警不带任何 AI 注解；完整分析仍在控制台的 Issue 详情中展示。
- **邮件主题**：`Subject` 与 IM 渠道使用同一标题（如 `[FIRING][CRITICAL] <project> / <summary> (+2 more)`），含非 ASCII 字符时按 RFC 2047 编码。
- **控制台深链查询参数**：控制台链接基于 `<external_url>` 构造，任意控制台路由均支持 `project=<slug>`，`/alerts` 页面还支持 `fingerprint`、`rule` 与 `status` 查询参数（例如 `/alerts?fingerprint=<fp>&project=<slug>`、`/alerts?project=<slug>&rule=<rule>`、`/alerts?project=<slug>&status=firing`、`/issues/<id>?project=<slug>`、`/issues?project=<slug>` 与 `/alerts/channels?project=<slug>`）。当前登录用户无法打开链接中的 `project`（已删除、已改名或无权限）时，控制台显示错误页，不会回落到其他项目。

### 2.2 DSN 格式

用户 DSN 格式为：

```
http(s)://<host>/p/<project-slug>@<token>[/]
```

所有 SDK、`@lazy-observe/bundler-plugin` 与 `lazy-observe mcp` 均接受至多一个可选末尾 `/`，解析出的端点、项目标识与 Token 与不带末尾 `/` 的形式完全一致；多个末尾斜杠、额外路径段、userinfo、查询参数与片段均会被拒绝。

其中 `<token>` 是 `lo_...` 前缀的项目 API Token，SDK 将其解析为项目标识与鉴权凭据，但只通过 `Authorization: Bearer <token>` 请求头发送，不得把完整 DSN 作为请求明文。使用原生 OTLP/gRPC（默认 `:4317`）时，同样通过 gRPC incoming metadata `authorization: Bearer <token>`（scheme 大小写无关）携带项目 API Token：缺失、格式错误或无效/已吊销 Token 返回 `Unauthenticated`；用户 API Token（`lou_...`）与 Source Map 上传 Token（`los_...`）返回 `PermissionDenied`；认证存储或上游存储故障返回 `Unavailable`（错误信息脱敏）。

项目 API Token 只能摄取：SDK DSN 里的 Token 只用于第 2.1 节列出的摄取端点。所有读路由（含 `/mcp`、`/api/system/info`）收到项目 Token 时返回 `403`，响应体 `code` 为 `ingest_only_token`；读操作只接受会话 Cookie（新签发会话令牌使用 `lss_...` 前缀，与 `los_...` 上传令牌隔离，存量会话按摘要平滑兼容），或用户 API Token（`lou_...`）加 `X-LO-Project` 请求头（以及 `/api/projects/:id*` 路径参数）。

全局账号角色收口为 `admin` 与 `user` 两档。所有项目（包括 `default` 与受保护的自观测项目 `lazy-observe`）对 `user` 均采用显式授权：须由管理员通过 `/api/projects/:id/members/:userID` 分配项目级 `member` 或 `viewer`。请求目标项目不存在返回 `404 project_not_found`，无权限访问返回 `403 project_forbidden`（绝不返回 `401`）；`GET /api/system/info` 在已登录且无项目权限时仍可读。用户 API Token（`lou_...`）默认 `project_scope: "all_accessible"`，创建时（`POST /api/auth/tokens`）可选设置为 `project_scope: "selected_projects"` 与 `project_ids`；实际生效始终取用户当前可访问项目与 `project_ids` 的交集（含全局 `admin` 持有的范围限定 Token），当绑定项目全部被删除时严格降为 0 个可访问项目（fail-closed）。此外，`selected_projects` 作用域的 `lou_` Token 即使归属全局 `admin`，在全局管理员端点（包括 `/api/users*`、`/api/audit`、`/api/ai/settings`、`/api/ai/agent-tokens*`、`/api/ai/agents`、`POST /api/ai/test`、`POST /api/projects`、`/api/system/error-inbox` 以及 `/metrics`）上也会被拒绝（返回 `403` 与 `code: project_forbidden`）。

Source Map 上传使用独立的项目级保密凭据 Source Map 上传 Token（`los_...`）。DSN 形状不变（`http(s)://<host>/p/<project-slug>@<los_...>[/]`），bundler-plugin 与 `lazy-observe-sourcemaps` CLI 照常解析 DSN，只是其中放的是上传 Token；它只放进 CI secret，不下发给浏览器。admin（全局角色，与项目 API Token 的管理权限相同）在 Web UI“系统 → 项目 → 管理令牌”创建与吊销（`GET|POST /api/projects/:id/source-map-upload-tokens`、`DELETE /api/projects/:id/source-map-upload-tokens/:tokenID`，均需 admin；值只在创建响应里返回一次，创建与吊销写审计 `source_map_upload_token.create` / `source_map_upload_token.revoke`）。鉴权规则如下：

- `POST /api/releases/:release/sourcemaps` 只接受 `los_` Token，且只能写入它所属的项目。项目 API Token（`lo_`）与用户 API Token（`lou_`）返回 `403`，`code` 为 `source_map_upload_token_required`；缺失、未知或已吊销的 Token 返回 `401`。
- `los_` Token 用于其他任何路由（摄取、查询、`/mcp`、管理 API）一律返回 `403`，`code` 为 `upload_only_token`。
- 吊销后该 Token 在本副本立即失效。在启用 Redis 或 Valkey 的 HA 部署中，网关会立即发布跨副本认证缓存失效通知；未启用或发布失败时，其他副本最迟在 30 秒认证缓存 TTL 过期后失效（与项目 API Token 相同）。

MCP（`lazy-observe mcp`）使用相同的 DSN 形状，推荐通过环境变量 `LO_MCP_DSN` 或 `--dsn-file` 传入（使用 `--dsn` 会向 stderr 输出警告，因为命令行参数会在进程列表中暴露 `lou_` Token）。其中 `<token>` 必须是 `lou_...` 前缀的用户 API Token（在 Web UI 右上角用户菜单“账户设置”（`/account`）→ 个人 API Token 创建），`<project-slug>` 通过 `X-LO-Project` 请求头发送。`lazy-observe mcp` 在启动时拒绝非 `lou_` 的 Token，不会等到第一次工具调用才收到 `403`。

#### 统一摄入限速与背压契约

网关支持通过 `ingest_rate_limit` 配置按项目（`project.ID`）执行统一的令牌桶限速（覆盖全部 HTTP 摄入端点与原生 OTLP/gRPC 服务，默认关闭，开启后按 `requests_per_second`、`burst` 及可选 `bytes_per_second` 约束，并在 `max_tracked_projects` 内有界回收）：

- **HTTP 摄入路由**：超限时在转发至上游存储前拒绝，返回 `429 Too Many Requests`、`Retry-After: <正整数秒>`（下限 `1` 秒、上限 `300` 秒）与脱敏 JSON 响应体 `{"code":"ingest_rate_limited","error":"project ingest rate limit exceeded"}`。
- **OTLP/gRPC 摄入服务**：复用同一限流器实例，超限时返回 gRPC `codes.ResourceExhausted` 并附带 `google.rpc.RetryInfo`（`retry_delay` 为正整数秒）。
- 不同项目的令牌桶严格隔离，单个项目触发限速不影响其他项目。
- **单副本语义**：阈值由每个应用副本各自独立执行，不访问 Redis。多副本 HA 下单个项目的有效上限约为 `单副本阈值 × 应用副本数`；如需跨副本的严格全局配额，请在网关前端的反向代理、Ingress 或负载均衡器上实施。

#### 端点级反滥用配额

在 `ingest_rate_limit` 之外，网关对公开或大载荷摄入端点始终开启内置反滥用配额。每项配额都是单个应用副本进程内、按分钟固定窗口计数、键集合有界的本地限流，从不访问 Redis，Redis 故障不会使摄入返回 `503`：

| 端点 | 请求体上限 | 单副本配额 |
|---|---|---|
| `POST /api/replay/segments` | 单段 5 MiB | 每项目 600/min、每客户端 IP 300/min、每 session 120/min |
| `POST /api/profiles` | 剖析文件 10 MiB，另加 1 MiB multipart 余量 | 每项目 120/min、每客户端 IP 240/min |
| `POST /api/v1/write`（Prometheus Remote Write） | 解压后 8 MiB | 并发 16、每项目 600/min |

被拒请求返回 `429 Too Many Requests`、`Retry-After: <正整数秒>`（距当前窗口重置的秒数，下限 `1` 秒；Remote Write 并发超限固定为 `1`）与 JSON 响应体 `{"error":"<原因>"}`。客户端 IP 按 `security.trusted_proxies` 解析。

Replay 与 Profile 在请求体上限之后按从细到粗的顺序检查配额：先每客户端 IP，再每 session（仅 Replay，先校验 `session_id` 与 `seq` 元数据），最后每项目。被更细维度拒绝、或 Replay 元数据无效的请求不计入项目共享配额，单个洪泛的客户端 IP 或 session 无法耗尽同项目其他客户端的配额。

#### 自身 `/metrics` 端点鉴权与低基数契约

`GET /metrics` 通过 `metrics_endpoint.enabled` 控制（默认 `false`），在启用内嵌 Web UI（`serve_web_ui: true`）时与控制台 Metrics 页面通过保守的内容协商共享精确路径 `/metrics`：

- **浏览器文档导航（`serve_web_ui: true`）**：对精确路径 `/metrics` 发起 `GET` 或 `HEAD`，只要同时满足以下条件，无论 `metrics_endpoint.enabled` 为 `true` 还是 `false`，均返回公开的控制台 SPA 壳页（`index.html`，`200`，附带 `Vary: Accept, Sec-Fetch-Dest, Sec-Fetch-Mode`）：（1）若存在 `Sec-Fetch-Dest` 与 `Sec-Fetch-Mode`，其值分别为 `document` 与 `navigate`（不区分大小写）；（2）`Accept` 显式列出 `text/html`（不区分大小写）；（3）在服务端提供的两个候选类型——优先 `text/plain; version=0.0.4; charset=utf-8`，其次 `text/html; charset=utf-8`——之间进行内容协商时，以非零权重选中 `text/html; charset=utf-8`。每个候选类型取与其匹配且最具体范围的权重（`q`，默认为 `1`；匹配更多媒体类型参数的 `type/subtype` 优先于无参 `type/subtype`，再依次优先于 `type/*` 与 `*/*`；具体度相同时，`q=0` 拒绝该候选，否则取最高权重）。`q` 之前的媒体类型参数与候选不匹配的范围（参数名与值不区分大小写，例如 `text/html;level=1`、`text/html;charset=iso-8859-1` 或 `text/plain;version=1.0.0`）对该候选被忽略；而 `text/*` 与 `*/*` 同时匹配两个候选，因此也会计入 `text/plain; version=0.0.4; charset=utf-8`。非零权重更高者胜出；非零权重相同时，按客户端偏好顺序（先 `q` 权重、再具体度、再请求头出现顺序）更早被匹配到的候选胜出，仍平手时归服务端首选项 `text/plain; version=0.0.4; charset=utf-8`。例如，`text/html, text/plain`、Java 遗留默认头 `text/html, image/gif, image/jpeg, *; q=.2, */*; q=.2` 以及 `text/plain;version=1.0.0, text/html;q=0.1` 会返回 HTML；而 `text/plain, text/html`、`text/html;q=0.1, */*;q=0.9`、`text/html;q=0.1, text/*;q=0.9`、`text/plain;version=1.0.0, text/html;q=0.1, */*;q=0.2`、`text/plain;version=0.0.4, text/html;q=0.9` 与 `text/html;level=1, */*;q=0.1` 不会返回 HTML。未显式列出 `text/html` 的客户端绝不会收到 HTML；抓取器不得在 `Accept` 中列出 `text/html`。
- **尾部斜杠（`/metrics/`）与子路径（`/metrics/<anything>`）**：内容协商仅作用于精确路径 `/metrics`。单独的 `/metrics/` 即使携带浏览器 `Accept` 与 `Sec-Fetch-*` 请求头也不会返回控制台 SPA，而是直接按指标端点语义处理：`metrics_endpoint.enabled` 关闭时返回 `404`（所有模式下的 `HEAD /metrics/` 同样返回 `404`）；开启时 `GET /metrics/` 按当前鉴权模式执行（默认管理员模式下匿名返 `401`、已认证管理员返指标文本，Bearer Token 模式缺少合法令牌返 `401`，`allow_unauthenticated` 模式直接返指标文本）。任何更深子路径 `/metrics/<anything>` 一律返回 `404`。
- **其他所有客户端（抓取器、API 客户端、`curl`、`fetch()`）**：未带 `Accept`、`Accept: */*`、`Accept: text/*`、`text/html;q=0`、Prometheus/OpenMetrics/vmagent/Alloy 抓取头、非文档 `Sec-Fetch-*` 请求头或非 `GET`/`HEAD` 方法（如 `POST /metrics`）均绝不返回 HTML。当 `serve_web_ui` 为 `true` 时，精确路径 `/metrics` 上的所有 `GET` / `HEAD` 响应均附带 `Vary: Accept, Sec-Fetch-Dest, Sec-Fetch-Mode`；当 `serve_web_ui` 为 `false` 时，仅 `200` 的 `GET /metrics` 指标文本响应附带该头（`401`、`403` 与 `404` 响应不附带）。`metrics_endpoint.enabled` 关闭时返回 `404`（非浏览器 `HEAD /metrics` 以及 `POST /metrics` 等非 `GET`/`HEAD` 请求在开关两种状态下均返回 `404`）；启用时 `GET /metrics` 返回 Prometheus 文本指标（`Cache-Control: no-store`）并按 fail-closed 策略鉴权：

- 配置了 `metrics_endpoint.bearer_token`：只接受匹配的 `Authorization: Bearer <token>`（常数时间校验），且禁止与 `allow_unauthenticated: true` 同时配置；其余请求返回 `401`。
- 未配置 `bearer_token` 且 `allow_unauthenticated: false`（启用后的默认策略）：要求已认证的 `admin` 会话或 `all_accessible` 作用域的 `admin` 用户 API Token（`lou_...`）；匿名返回 `401`，项目 API Token 返回 `403` `ingest_only_token`，上传 Token 返回 `403` `upload_only_token`，`selected_projects` `lou_` Token（即使归属全局 `admin`）返回 `403` `project_forbidden`，非管理员角色返回 `403`。
- 未配置 `bearer_token` 且显式设置 `allow_unauthenticated: true`：允许无鉴权抓取（适用于内网或 Pod 采集场景）。
- 指标标签仅使用有限静态枚举（如 `surface`、`status_class`、`protocol`、`signal`、`outcome`），绝不暴露 `project_id`、`trace_id`、动态 URL 或凭据文本。

### 2.3 协议版本变更规则

- 向后不兼容的变更（端点路径或语义变更、请求或响应字段删除或语义变化、鉴权方式变化、DSN 格式变化）视为升级服务端协议版本（例如 v0 升级至 v1）。
- 每一次协议版本升级必须先更新本矩阵文档（协议面清单、矩阵表、受影响 SDK 版本），随后才能发版。
- 新增端点或新增可选响应字段视为向后兼容，在协议面清单中追加说明，不提升协议版本。
- 新增请求侧枚举值属向后兼容：服务端跳过未知值并计数，同批的已知值照常写入，不整批拒绝。`POST /api/events/vitals` 的指标名与 `POST /api/events/diagnostics` 的 `signal` / `reason` 都已实现这一点，响应用 `accepted` / `rejected` 计数。结构性错误（缺字段、空 `signal` / `reason`、非法时间戳、计数非正、`service` 超长等）仍整批返回 `422`，不做部分写入。

## 3. 兼容矩阵

| 服务端版本 | Go SDK | Node SDK | Browser SDK | Python SDK | 兼容状态 |
| --- | --- | --- | --- | --- | --- |
| `dev`（`main` 开发基线） | 0.1.0 | 0.1.0 | 0.1.0 | 0.1.0 | 已验证 |
| `v0.2.0` | 0.1.0 | 0.1.0 | 0.1.0 | 0.1.0 | 已验证 |
| `v0.1.0` | 0.1.0 | 0.1.0 | 0.1.0 | 0.1.0 | 已验证 |

说明：

- `v0.1.0` 是协议 **v0** 下的首个预览发布版本，配套本仓库 `sdk/{go,node,browser,python}` 中全部四个 `0.1.0` 版本 SDK；`dev` 对应协议 **v0** 下尚未发布的 `main` 分支开发基线（`main.Version=dev`）。
- “已验证”代表该组合已在同一仓库提交上通过服务端构建、e2e 与对应 SDK 的测试（验证步骤见第 4 节）。
- 本矩阵以本文档为准，随每次服务端或 SDK 发版持续更新；矩阵中未列出的组合（例如某个 SDK 发版后、服务端尚未重验证的中间态）在验证完成前一律视为未承诺。

### 从服务端 `v0.1.0` 升级到 `v0.2.0`

**必须新建元数据数据库。** SQLite 和 PostgreSQL 的 `001_baseline.sql` 均已变更。新服务端连接旧库会因 `metadata migration 1 checksum mismatch` 拒绝启动。不能直接替换二进制或让新旧副本共用同一个元数据库滚动升级。

1. 按[运维手册](operations.md)备份数据、配置和平台密钥，保留旧版本二进制或镜像摘要以及对应的备份以便回滚。
2. All-in-One 使用新的空数据目录。HA 使用独立的空 PostgreSQL 数据库，先运行 `lazy-observe doctor --ha` 检查新配置。
3. 新库不会自动继承旧项目、令牌或告警规则。重新配置后验证数据写入和查询，再切换流量。

四端 SDK 的摄取协议仍为 **v0**。直接调用 Issue AI 接口的客户端需要适配异步分析。每次新请求向 `POST /api/issues/:id/ai-analysis` 提供新的 `Idempotency-Key`，重试时复用原键。收到 `202 Accepted` 后轮询 `Location` 指向的任务，成功后通过 `GET /api/issues/:id/ai-analysis` 读取结果。

### 3.1 SDK 运行时要求

SDK 运行时下限属于对外兼容面，变更需与 SDK 代码在同一个 PR 里修改本节。

| SDK | 运行时要求 | 依据 |
| --- | --- | --- |
| Go SDK（`github.com/eimsound/lazy-observe/sdk/go`） | Go `>=1.26.0`（`sdk/go/go.mod` 中的 `go` 指令） | 与 Go 模块声明及 OpenTelemetry Go / Fiber v3 依赖一致；仓库开发与 CI 工具链为 Go 1.27.5 |
| Node SDK（`@lazy-observe/node`） | Node.js `>=22.15`（`package.json` 的 `engines.node`） | OpenTelemetry JS 3.x / OTLP exporter 0.302.x 的 `engines.node` 均为 `>=22.15.0`；仓库开发与 CI 工具链为 Node 26.15.1 |
| 浏览器打包插件（`@lazy-observe/bundler-plugin`） | Node.js `>=22.15`（`package.json` 的 `engines.node`） | 构建期 Vite 插件与 `lazy-observe-sourcemaps` CLI 对齐仓库 Node.js 运行时基线（`>=22.15`） |
| Python SDK（`lazy-observe`） | Python `>=3.9`（`pyproject.toml` 的 `requires-python`） | 与包声明及 OpenTelemetry Python / `httpx` 依赖一致（实验性持续剖析需 Linux 无 GIL 的 free-threaded CPython `>=3.15t`） |

## 4. 维护规则（谁在什么时候改什么）

### 4.1 服务端发版

服务端 release 流程（`.github/workflows/release.yml`，`v*` tag 触发）构建的是同一提交上 `sdk/go` 的源码：主模块通过 `go.mod` 的 `replace github.com/eimsound/lazy-observe/sdk/go => ./sdk/go` 引用 Go SDK，不再需要单独固定 SDK 版本。

1. 发布前该提交的 CI（含 e2e）必须为绿。
2. 发布版本号确定后，更新本矩阵表中对应服务端版本行（新增一行并标注同期 SDK 版本），先更新矩阵，再发布。

### 4.2 SDK 发版

SDK 以带前缀的 tag 从本仓库发布：Go 用 `sdk/go/vX.Y.Z`（Go 嵌套模块约定），Node / Browser / Python 分别用 `sdk-node-vX.Y.Z`、`sdk-browser-vX.Y.Z`、`sdk-python-vX.Y.Z`。

1. 打 tag 的提交上，服务端构建、e2e 与该 SDK 的测试必须为绿（同一次 CI 覆盖）。
2. 更新本矩阵表中对应 SDK 列。
3. 再打 tag 并对外发布。

### 4.3 协议变更

协议面（端点、字段、DSN、鉴权）发生任何变化，必须先更新本矩阵文档（第 2 节协议面清单与第 3 节矩阵），再发版；如属向后不兼容变更，同步升级协议版本号。

## 5. SDK 降级守则

当 SDK 向服务端上报数据、而服务端出现以下任一情况时：

- 私有 ingest 端点返回 404 / 4xx（端点不存在、被移除、鉴权被拒等）；
- 响应中出现未知字段（SDK 不认识的字段）；
- 请求中出现服务端无法识别的字段或枚举值（向 SDK 回吐错误）；

SDK 必须遵守以下四条：

1. **静默降级**：丢弃该次负载；对可重试场景（例如回放分段、profile 分片）可缓存后退避重试；
2. **diagnostics 上报**：把降级原因（HTTP 状态码、端点、SDK 版本）写入自身 diagnostics 缓冲，随下一次 diagnostics 上报一并发出（若 diagnostics 端点同样不可用，则只保留进程内计数，绝不阻塞）；
3. **绝不抛错**：降级不得向应用代码抛出异常、不得中断业务线程、不得改变上层业务行为；
4. **向后兼容新服务端**：SDK 必须忽略响应中一切未知字段（向前兼容），仅解析自己认识的结构。

本守则只针对应用运行时里的 SDK。`POST /api/releases/:release/sourcemaps` 是私有上传端点（第 2.1 节），调用方是构建期工具（bundler-plugin 的 Vite 插件与 `lazy-observe-sourcemaps` CLI），不适用静默降级：配置了 DSN 而上传失败（含 4xx）时 Vite 构建失败、CLI 非零退出；未配置 DSN 时警告并跳过。

服务端侧的现状：`POST /api/events/vitals`（指标名）与 `POST /api/events/diagnostics`（`signal` / `reason`）都实现了对未知枚举值的宽容。它们遇到本服务端不认识的值时不整批拒绝，而是跳过该条、在响应的 `rejected` 字段里计数，并写入同批的已知值（`accepted` 计数）；实现了部分接受的服务端不会因为某个新枚举值就连带丢掉同一批里的已知值。

**新 SDK 配旧服务端的代价**：以包含较新枚举值（例如 `vitals` signal 或 `server_rejected` reason）的 diagnostics 批次为例。尚未实现部分接受的旧服务端会将整批请求返回 HTTP `422`，导致同批里原本受支持的诊断（例如 `error` signal 或 `queue_full` reason）一并被拒。Browser SDK 将 HTTP `422` 视为不可重试的 `server_rejected`，立即丢弃该批而不再重试：它会按该批条数累加 `droppedTelemetry`，以 `console.warn` 记录这次本地 `diagnostic` 丢弃（不再递归上报到 `/api/events/diagnostics`），绝不抛错，也不影响业务代码。面对支持部分接受的服务端时，未知值只会被跳过并计数，同批已知诊断照常写入，`rejected > 0` 不会触发降级。

无论哪个端点，结构性错误（缺 `page`、空指标名、非法时间戳、空 `signal` / `reason`、`service` 超长、`dropped` 非正）都按整批 `422` 处理，不做部分写入。

## 6. GA 前路线图

进入 GA 前，将“声明式矩阵”升级为运行时强校验：

1. **协议版本头**：服务端与 SDK 上线 `X-LO-Protocol-Version` 请求头，SDK 上报其实现的协议版本，服务端据此决定是否继续接受该 SDK 的数据（未知或不兼容版本走降级守则，不拒绝服务、不改写业务）。
2. **diagnostics 版本上报**：SDK diagnostics 负载携带 runtime 与 SDK 版本信息，服务端侧可观测各版本 SDK 的分布与降级率。
3. **矩阵 CI 强校验**：发布 CI 增加脚本检查“矩阵中的 SDK 版本与实际发布版本一致”，把矩阵一致性升级为自动化门禁（当前为文档约定）。可先在服务端 CI 加一条只读的“矩阵一致性预演”检查任务验证可行性。
4. 强校验上线并运行平稳后，再评估是否移除声明式矩阵，或仅保留其作为历史版本参考表。
