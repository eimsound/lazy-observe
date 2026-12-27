# C# SDK 0.1.0-preview.1 · 单个 feature PR

## 范围与证据

按 requirements.md §4.1 的显式接入、默认采集、独立开关与统一传输原则，在 sdk/dotnet 增加 net8.0 核心与 ASP.NET Core 包，以及独立的 net11.0 LazyObserve.Fuju 包。预览只覆盖请求耗时、链路、异常与手动日志，另提供手动 gauge。暂缺自动日志、活跃请求、剖析、回放和远程诊断。无服务端协议、tag 或发布改动。

ADR 0011 支持单仓独立包。docs/version-matrix.md §2 和 sdk/python/tests/test_error_event.py 给出 OTLP 路径、错误 JSON 与 Bearer 鉴权，sdk/python/tests/test_logging.py 验证 trace ID。沿用 scripts/sdk-journeys.sh 的临时平台及 mise.toml 的分语言任务模式。

- 选用 BCL 客户端与独立框架适配包，显式注册，仅 LazyObserve.Fuju 依赖 Fuju 0.1.0-preview.32（Apache-2.0），无迁移。手写 protobuf 有字段漂移风险，用真实平台回读验证。
- 备选为封装 OpenTelemetry .NET provider 与 exporter，减少编码工作，但需引入外部包并协调宿主 provider 生命周期。两种方案均无需预重构服务端。

## 数据保护验收

SDK 保护自身 DSN 和项目令牌，拒绝重定向。中间件记录方法、协议、路由模板、状态、耗时和链路标识，不自动采集 Authorization、Cookie 或查询串。应用负责在上报前清理自由文本、日志、标签、属性及异常消息，包括中间件和 Fuju 自动捕获的异常。常见凭据尽力遮蔽，不递归解码 JSON，不以任意层嵌套 JSON 或任意凭据识别作为发布门禁。本次不新增 BeforeSend。

## Tracer Bullet 与 TDD

各行先写行为断言，红绿同命令，绿后再跑相关回归。A 先建立可执行测试入口，使用 SDK 11.0.100，测试目标 net11.0。仅合成数据和隔离本地服务。

- [x] A 核心。用 `dotnet run --project sdk/dotnet/tests/LazyObserve.Tests` 从接收端收不到异常到 CaptureException 发送正确 JSON。逐项验证禁用、自身 DSN 和令牌保护、拒绝重定向、负载与队列上限、丢弃计数、FlushAsync 与异步退出有界且不影响宿主。
- [x] B 依赖 A。同跑 `dotnet run --project sdk/dotnet/tests/LazyObserve.Tests`，从缺失 OTLP 到解码出同 trace 的日志与 Activity、gauge 与秒直方图，逐信号关闭仅抑制对应请求。
- [x] C 依赖 B。先接入 `mise run sdk-dotnet` 执行核心和框架测试，再以此命令验证从请求无信号到路由模板、耗时、链路和异常可见，原异常仍抛出，无全局 hook。验证 Fuju 按需捕获、保留默认重抛及独立包 Native AOT 消费。
- [x] D 依赖 C。接入脚本后用 `LO_SDK_JOURNEYS_ONLY=dotnet mise run sdk-journeys` 从查不到探针到同项目错误、日志和链路 ID 相符且可查路由耗时的 HTTP bucket 和 count。
- [x] E 依赖 D。`mise run ci-changes-test` 从分组遗漏到仅该包改动选中 dotnet 与对应 journey，共享改动仍全跑。用 `mise run workflow-check` 校验工作流。
- [x] F 文档。独立执行 `test -s docs/sdk/dotnet.md && test -s docs/zh/sdk/dotnet.md` 从缺页到双语可读，跑 `mise run docs-build`。依赖 C 后按指南本地打包并验证两个示例。

## 收尾

- [x] 检查敏感信息和宿主行为，重构后重跑上述门禁，独立审查对照计划，按 do 条件决定是否复盘。无待定设计决策。

## 0.1.0-preview.2 · 提高最低运行时版本

.NET 8 和 9 均已于 2026-11-10 结束支持。按负责人要求，核心与 ASP.NET Core 使用当前 LTS 的 net10.0，Fuju 依赖仅提供 net11.0，适配包保留该目标。三个包共用 0.1.0-preview.2，服务端和已发布的 preview.1 均不变。

## 执行日志

- 2026-12-27 18:56 +0800 `git status --short` → 干净。仅本地任务，跳过远程鉴权与 CI 查询。
- 2026-12-27 18:56 +0800 `test -s docs/sdk/dotnet.md && test -s docs/zh/sdk/dotnet.md` → 缺页。
- 2026-12-27 18:59 +0800 `test -s docs/sdk/dotnet.md && test -s docs/zh/sdk/dotnet.md`、`mise run docs-build` → 双语构建成功，生成页包含两个示例，首页可达。示例运行待集成。

- 2026-12-27 前轮本地验证（725b64c5）→ 16 个补丁已成功组装，.NET SDK 测试与三个包打包通过。对本地 v0.2.0 服务端的旅程通过，已验证 HTTP bucket 和 count。Linux x64 Native AOT 消费独立 LazyObserve.Fuju 包通过。尚未运行 Windows 运行时测试或 PR CI，修订后代码待审查并补记最终验证。
- 2026-12-27 19:53 +0800 `mise run docs-build` → 修订前后双语站均构建成功。本轮仅验证文档，未运行示例。
- 2026-12-27 19:50 +0800 `gh auth status`、`git status --short`、`gh run list` → 登录有效，基线无本地改动，main 在 0e776bb7 的 CI 52078116265 成功。
- 2026-12-27 19:51 +0800 `mise run workflow-check`、`mise run ci-changes-test`、`mise run license-check`、`mise run mod-tidy-check` → 通过。另查 Fuju 0.1.0-preview.32 的 nuspec，Apache-2.0，无传递依赖。
- 2026-12-27 19:55 +0800 `mise run sdk-dotnet` → 新增异常与日志的接收端断言先失败，96de7b80 修正后通过。使用 `dotnet publish -r linux-x64 -c Release` 构建独立 Fuju 包的 Native AOT 消费应用，四类信号送达，原异常保持不变。
- 2026-12-27 19:56 +0800 `mise run e2e-contract-check`、`mise run e2e` → 网关与恢复门禁通过。对本地 v0.2.0 单跑 dotnet journey 通过。
- 2026-12-27 20:00 +0800 `mise run docs-build` → 双语站通过。945d5148 修正本地包源路径，按文档安装后 `dotnet build` 与两个示例运行成功。接收端不可用时请求仍按预期返回 200 或 500。
- 2026-12-27 20:01 +0800 `mise run sdk-dotnet`、`LO_SDK_JOURNEYS_ONLY=dotnet mise run sdk-journeys` → 7102d809 收窄对上报路径的排除，Kestrel 测试由 5/10 次上报恢复为 10/10。三包构建与真实平台回读均通过。另验证 .NET 8 自包含应用运行成功。
- 2026-12-27 20:03 +0800 独立规范与规格审查 → 凭据保护、业务路径、安装指南与贡献说明修正已复核通过。未修改服务端或发版流程。

### 0.1.0-preview.2 验证

- 2026-12-27 22:47 +0800 `dotnet run --file sdk/scripts/verify-dotnet.cs -- dist/dotnet/package/release 0.1.0-preview.1` → 新校验拦下 fecc4f2b 旧包的 lib/net8.0/LazyObserve.dll。
- 2026-12-27 22:48 +0800 `mise run --skip-tools sdk-dotnet-release-test` → fecc4f2b 旧项目与 preview.2 标签不符。调整后通过，错误标签、版本不符与本地上传均被拒绝。
- 2026-12-27 22:48 +0800 `BINARY=$PWD/poc/release-v0.2.0/lazy-observe-amd64 STORAGE_BIN_DIR=$PWD/.cache/storage-bin LO_SDK_JOURNEYS_ONLY=dotnet bash scripts/sdk-journeys.sh` → v0.2.0 五项回读通过。
- 2026-12-27 22:49 +0800 `mise run workflow-check && mise run ci-changes-test && mise run release-prerequisites-test && mise run release-snapshot-check` → 工作流和发布配置检查通过。
- 2026-12-27 22:50 +0800 `UV_OFFLINE=1 mise run docs-build` → 双语文档通过。
- 2026-12-27 22:50 +0800 `SDK_TAG=sdk-dotnet-v0.1.0-preview.2 mise run --skip-tools sdk-dotnet-release` → 118116a8 五组测试与三包校验通过，核心和 ASP.NET Core 测试分别使用 .NET 10 自包含模式和 .NET 11，Fuju 使用 .NET 11。
- 2026-12-27 22:51 +0800 `bash poc/nuget-preview2/packjourney/scripts/sdk-journeys.sh` → 保留上面的服务端、存储和语言参数，用隔离缓存和本地包替换项目引用，118116a8 三类 OTLP 信号、异常和 HTTP 直方图回读通过。cmp 确认还原的核心包与本地产物一致。
- 2026-12-27 22:52 +0800 `dotnet run --file poc/nuget-preview2/verify-target.cs -- dist/dotnet/package/release` → 118116a8 三个程序集的 TargetFrameworkAttribute 分别为 10、10、11。临时反射检查器提示 IL2026，未做裁剪。

## 后续切片 · NuGet 首次发布

#529 已在 d9e3a3b0 合并。负责人确认在试跑与 CI 通过后发布三个 0.1.0-preview.1 包。复用 sdk-release.yml 与 nuget 环境，通过 GitHub OIDC 获取短期凭据。服务端继续使用独立版本号。

1. 用 sdk-dotnet-v0.1.0-preview.1 校验三个项目和包清单，检查两个适配包对核心包的依赖。错误标签、错误版本和本地上传请求都应失败。
2. 合并后在 main 手动试跑，检查 NUGET_USER 已设置、三个包都能构建且跳过登录和上传。确认同一提交的 main push CI 通过。
3. 仅推 SDK 标签，依次发布核心、ASP.NET Core 和 Fuju。若部分成功，复核已发布包的来源后重跑同一标签的任务。NuGet 同版本不可覆盖。
4. 用公共源核对三个包的版本、所有者和依赖，再通过独立应用验证安装。

### 执行记录

- 2026-12-27 21:46 +0800 复核 d9e3a3b0 的 main CI 52106986346 成功，nuget 环境允许 main 分支和 sdk-dotnet-v* 标签。原有 sdk-publish.sh 拒绝该 SDK 标签。服务端 release-publish-check 需 GITHUB_TOKEN 和 v* 标签，本切片走独立 SDK 流程。
- 2026-12-27 21:47 +0800 对 v0.2.0 运行 dotnet 旅程，链路、日志、指标、HTTP 直方图和异常均回读成功。
- 2026-12-27 21:50 +0800 `mise run --skip-tools sdk-dotnet-release-test` 通过，错误 SDK、非法标签、版本不符和本地 --publish 均被拒绝。`SDK_TAG=sdk-dotnet-v0.1.0-preview.1 mise run --skip-tools sdk-dotnet-release` 通过，三个包的文件名、清单、依赖、MIT 声明和程序集目标框架均已核对。CI 改动面测试、发版前置条件测试和快照配置检查均通过。
- 2026-12-27 21:56 +0800 `mise run workflow-check` 与 `mise run ci-changes-test` 通过。补齐通用 SDK 标签列表后，`mise run docs-build` 双语站均无问题。
