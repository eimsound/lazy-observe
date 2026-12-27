# sdk/ — worker 约定

本目录是 lazy-observe 官方客户端 SDK，五个 SDK（Go / Node / Browser / Python / C#）位于
`sdk/{go,node,browser,python,dotnet}`。仓库根 `AGENTS.md` 的全部约定同样适用；本文件只补充
SDK 特有的规则。服务端 ↔ SDK 的版本兼容关系以 `docs/version-matrix.md` 为事实来源。

## 版本兼容与降级守则

SDK 面向 lazy-observe 服务端上报遥测时必须遵守以下守则（与 `docs/version-matrix.md`
第 5 节保持一致，修改任一处须在同一个 PR 里同步另一处）：

1. **静默降级，严禁抛错**：当私有 ingest API（`/api/events/errors`、
   `/api/events/vitals`、`/api/events/diagnostics`、`/api/replay/segments`、
   `/api/profiles`）返回 404/4xx、或请求/
   响应中出现未知字段 / 未知枚举值时，SDK 一律静默降级：丢弃该次负载，可重试
   场景（如回放分段、profile 分片）缓存后退避重试，并叠加 diagnostics 上报。
   **绝不向应用抛错、绝不中断业务线程、绝不改变上层业务行为。**
   `POST /api/releases/:release/sourcemaps` 不适用本条：它是私有上传端点，调用方是
   构建期工具（`@lazy-observe/bundler-plugin` 的 Vite 插件与 `lazy-observe-sourcemaps`
   CLI），不在应用运行时里。配置了 DSN 而上传失败（含 4xx，例如项目 API Token 被拒的
   `403 source_map_upload_token_required`）时必须让失败可见：Vite 构建失败、CLI 非零退出；
   只有未配置 DSN 时才警告并跳过（ADR 0009）。
   服务端一侧的现状见 `docs/version-matrix.md` §5：`/api/events/vitals` 的指标名与
   `/api/events/diagnostics` 的 `signal` / `reason` 都已实现跳过未知值并在响应的
   `rejected` 里计数（同批的已知值照常写入，所以那里的 `rejected > 0` 不是降级原因）；
   其它私有 ingest 端点遇到未知枚举值仍整批 `422`，仍按本条静默降级并上报
   diagnostics。被整批 `422` 拒绝的若是 diagnostics 批次本身，因 `422` 属于不可重试的
   4xx 服务端拒绝，SDK 会立即丢弃整批数据而不再重试，丢弃时按批次条数累加本地计数并记为
   `diagnostic` / `server_rejected`（不递归上报），所以同批里服务端认识的诊断也会一起丢
   ——新 SDK 枚举值配旧服务端时就是这个后果。
2. **向前兼容**：响应必须忽略一切未知字段，只解析自身认识的结构；新增服务端
   特性不得导致旧 SDK 报错。
3. **协议/端点变更同 PR**：改动任何 protocol 面（端点路径、字段、DSN、鉴权方式）
   时，`docs/version-matrix.md`（协议面清单 + 兼容矩阵）、服务端与 SDK 在同一个 PR
   里修改。向后不兼容变更视为服务端协议版本升级（当前基线 v0）。
4. **发布**：SDK 用带前缀的 tag 发布——`sdk/go/vX.Y.Z`、`sdk-node-vX.Y.Z`、
   `sdk-browser-vX.Y.Z`、`sdk-python-vX.Y.Z`、`sdk-dotnet-vX.Y.Z`（预览版保留后缀）。打 tag 的提交上服务端构建、e2e 与该
   SDK 的测试必须为绿。

## 目录约定

- `sdk/dotnet` 三个包使用同一版本，预览版 tag 为 `sdk-dotnet-v0.1.0-preview.2`。本地和手动触发只验证，只有推送 tag 后才能由 sdk-release.yml 发布到 NuGet。核心库和 ASP.NET Core 适配器为 net10.0，`LazyObserve.Fuju` 为 net11.0，使用 SDK 11.0.100 运行测试，核心库与 ASP.NET Core 覆盖 .NET 10 和 11，Fuju 仅跑 .NET 11。丢弃仅累加本地 DroppedCount。单跑旅程用 `LO_SDK_JOURNEYS_ONLY=dotnet mise run sdk-journeys`。

- .NET SDK 须保护自身 DSN 和令牌、拒绝重定向，不自动采集 Authorization、Cookie 或查询串。应用负责文本、属性及自动捕获的异常消息脱敏。常见凭据遮蔽尽力而为，不要求递归解析 JSON。

- 语言包各自独立：`sdk/go`（嵌套模块 `github.com/eimsound/lazy-observe/sdk/go`，
  网关经根 `go.mod` 的 `replace => ./sdk/go` 引用）、`sdk/node`（pnpm workspace，包在
  `packages/`）、`sdk/browser`（pnpm workspace，含 browser/react/bundler-plugin）、
  `sdk/python`（PyPI 包 `lazy-observe`，导入模块 `lazy_observe`，含 Django/DRF 适配）。
- 本地入口：`mise run sdk-go`、`mise run sdk-node`、`mise run sdk-browser`、
  `mise run sdk-python`、`mise run sdk-dotnet`；五个语言的 journey（对着真实平台的端到端）由 `mise run sdk-journeys`
  起临时平台后依次跑。CI 由根 `.github/workflows/ci.yml` 的 `changes` 作业按目录
  只跑改动到的语言包，`sdk-journeys` job 在 SDK、服务端或前端改动时跑：只改单个 SDK 或 `web/` 时只跑相关语言，服务端与平台改动跑五个 journey（范围见 `scripts/ci-changes.sh` 的 `sdk_journeys_only`）。
- 所有脚本用 `bash`，命名小写连字符；新增脚本需 `sh -n` 通过。
