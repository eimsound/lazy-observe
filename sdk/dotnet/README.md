# LazyObserve for .NET

Preview **0.1.0-preview.2**. Use `LazyObserve` for explicit errors, logs, activities and metrics. Add `LazyObserve.AspNetCore` for request duration, traces and unhandled exceptions. Call `Log` explicitly.

For trusted deployments, see [opt-in Fuju exception capture](../../docs/sdk/dotnet.md#fuju-opt-in) with `LazyObserve.Fuju` (net11.0). Both the adapter and core support Native AOT.

Once nuget.org lists this version, run the relevant commands in your project directory. Until then, use the local feed in the quickstart guide. Use the core package alone for manual capture, add ASP.NET Core for web apps (both net10.0), or add Fuju for net11.0 desktop apps.

```bash
dotnet add package LazyObserve --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
dotnet add package LazyObserve.AspNetCore --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
dotnet add package LazyObserve.Fuju --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
```

Follow the [local packaging and quickstart guide](../../docs/sdk/dotnet.md) or [中文指南](../../docs/zh/sdk/dotnet.md) to install the packages from a local feed and verify linked signals.

## Sensitive data

The SDK protects its configured DSN and project token and refuses HTTP redirects. ASP.NET Core middleware records the method, scheme, route template, status, duration and trace identifiers. It does not automatically collect Authorization headers, cookies or query strings.

**Your application must sanitize** free text, logs, tags, attributes and exception messages before capture. ASP.NET Core middleware and the Fuju adapter can report exception messages automatically, so keep secrets out of exceptions when creating them. Masking common secrets is best effort. The SDK does not recursively decode nested JSON or guarantee detection of arbitrary credentials.

Use fixed messages such as `client.Log("checkout failed");` and allowlisted attributes. Omit raw request data and serialized payloads.

## 敏感数据

SDK 保护配置的 DSN 和项目令牌，并拒绝 HTTP 重定向。ASP.NET Core 中间件记录请求方法、协议、路由模板、状态码、耗时和链路标识，不自动采集 Authorization 请求头、Cookie 或查询字符串。

**应用须在上报前脱敏**，范围包括自由文本、日志、标签、属性和异常消息。ASP.NET Core 中间件和 Fuju 适配器可能自动上报异常消息，创建异常时就应避免写入敏感信息。SDK 仅尽力遮蔽常见密钥，不递归解码嵌套 JSON，也无法保证识别任意凭据。

使用固定消息（如 `client.Log("checkout failed");`），只传入白名单内的属性，省略原始请求数据和序列化载荷。

## Local checks

Run these commands from the repository root with SDK 11.0.100. The SDK task tests core and ASP.NET Core on .NET 10 and 11, and Fuju on .NET 11.

```bash
mise run sdk-dotnet
LO_SDK_JOURNEYS_ONLY=dotnet mise run sdk-journeys
```
