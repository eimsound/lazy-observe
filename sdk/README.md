# lazy-observe SDKs

lazy-observe 官方客户端 SDK，包含 Go、Node、Browser、Python 和 C# 预览版，位于本仓库 `sdk/` 目录下。各语言包相互独立，可按需选用。

## 包目录

| 语言 | 目录 | 包名与说明 | 文档 |
| --- | --- | --- | --- |
| Go | `sdk/go` | 嵌套 Go 模块 `github.com/eimsound/lazy-observe/sdk/go`（Fiber v3 中间件、`slog` handler、`database/sql` 包装、LLM 追踪与持续性能剖析） | [中文](../docs/zh/sdk/go.md) / [English](../docs/sdk/go.md) |
| Node | `sdk/node` | `@lazy-observe/node`（pnpm workspace，位于 `packages/node`） | [中文](../docs/zh/sdk/node.md) / [English](../docs/sdk/node.md) |
| Browser | `sdk/browser` | `@lazy-observe/browser`、`@lazy-observe/react`、`@lazy-observe/bundler-plugin`（pnpm workspace，位于 `packages/`） | [中文](../docs/zh/sdk/browser.md) / [English](../docs/sdk/browser.md) |
| Python | `sdk/python` | `lazy-observe`（导入模块 `lazy_observe`，含 Django / DRF 集成） | [中文](../docs/zh/sdk/python.md) / [English](../docs/sdk/python.md) |
| C# | `sdk/dotnet` | `LazyObserve`、`LazyObserve.AspNetCore`（net10.0）、`LazyObserve.Fuju`（net11.0）（0.1.0-preview.2，丢弃计数仅本地可见） | [中文](../docs/zh/sdk/dotnet.md) / [English](../docs/sdk/dotnet.md) |

网关自身通过 `go.mod` 里的 `replace github.com/eimsound/lazy-observe/sdk/go => ./sdk/go` 引用 Go SDK 做自监控，因此 Go SDK 的改动会同时触发服务端 Go 检查。

## 发布

SDK 用带前缀的 tag 从本仓库发布：Go 为 `sdk/go/vX.Y.Z`（Go 嵌套模块约定），Node、Browser、Python 分别为 `sdk-node-vX.Y.Z`、`sdk-browser-vX.Y.Z`、`sdk-python-vX.Y.Z`。

C# 三个包共用 `sdk-dotnet-v0.1.0-preview.2`。发布前可用本地源，发布后可从 nuget.org 安装。参见[发布与演练](../CONTRIBUTING.md#net-preview-release)。

## 版本兼容

服务端与各 SDK 包的版本兼容关系（协议锚点 v0、每个服务端版本对应的推荐 SDK 版本、维护规则与 SDK 降级守则）以版本兼容矩阵为事实来源：[中文](../docs/zh/version-matrix.md) / [English](../docs/version-matrix.md)。

各 SDK 对私有 ingest API 采用静默降级策略：服务端返回 404 或其他 4xx、响应出现未知字段或未知枚举值时，丢弃该次负载或缓存重试，绝不向应用抛错，也不中断业务。在丢弃遥测数据时，后端 SDK（Go、Node、Python）会更新进程本地诊断计数，并在启用指标时导出 `lazy_observe_sdk_dropped_telemetry` 指标；Browser SDK 除本地计数外，还会将诊断数据上报到 `/api/events/diagnostics`。

## 许可

[MIT](../LICENSE)。
