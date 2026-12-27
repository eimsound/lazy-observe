# C# / .NET — 0.1.0-preview.2

## nuget.org

此版本在 nuget.org 上架后，在项目目录按需执行。上架前可使用下方的本地源。手动采集只需核心包，Web 项目可加装 ASP.NET Core 适配器（均为 net10.0），net11.0 桌面项目可加装 Fuju 适配器。

```bash
dotnet add package LazyObserve --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
dotnet add package LazyObserve.AspNetCore --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
dotnet add package LazyObserve.Fuju --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
```

## 本地源示例

使用 SDK 11.0.100，测试所需的 .NET 10 目标包和运行时包由 NuGet 还原。在仓库根目录打包 net10.0 核心库和 ASP.NET Core 库到本地源，并在仓库外创建示例。

```bash
mise run sdk-dotnet
feed="$PWD/dist/dotnet/package/release"
cd "$(mktemp -d)"
dotnet new web -n Probe
cd Probe
dotnet add package LazyObserve --version 0.1.0-preview.2 --source "$feed"
dotnet add package LazyObserve.AspNetCore --version 0.1.0-preview.2 --source "$feed"
read -rs -p 'Local project DSN: ' LAZY_OBSERVE_DSN
export LAZY_OBSERVE_DSN
```

## 敏感数据

SDK 保护配置的 DSN 和项目令牌，并拒绝 HTTP 重定向。ASP.NET Core 中间件记录请求方法、协议、路由模板、状态码、耗时和链路标识，不自动采集 Authorization 请求头、Cookie 或查询字符串。

**应用须在上报前脱敏**，范围包括自由文本、日志、标签、属性和异常消息。ASP.NET Core 中间件和 Fuju 适配器可能自动上报异常消息，创建异常时就应避免写入敏感信息。SDK 仅尽力遮蔽常见密钥，不递归解码嵌套 JSON，也无法保证识别任意凭据。

使用固定消息（如 `client.Log("checkout failed");`），只传入白名单内的属性，省略原始请求数据和序列化载荷。

## ASP.NET Core

使用临时本地项目，妥善保管 DSN。用以下代码替换 Program.cs。

```csharp
using LazyObserve;
using System.Diagnostics;

var builder = WebApplication.CreateBuilder(args);
builder.Services.AddLazyObserve(new LazyObserveOptions
{
    Dsn = Environment.GetEnvironmentVariable("LAZY_OBSERVE_DSN") ?? "",
    ServiceName = "checkout-demo"
});
var app = builder.Build();
app.UseRouting();
app.UseLazyObserve();
app.MapGet("/probe/{id:int}", (int id, LazyObserveClient client) =>
{
    client.Log("checkout probe", activity: Activity.Current);
    if (id == 1) throw new InvalidOperationException("probe failure");
    return Results.Ok();
});
app.Run();
```

运行 `dotnet run --no-launch-profile --urls http://127.0.0.1:5078`。在另一终端执行三次（每次间隔两秒，HTTP 速率需要同一路由、同一状态码相隔超过一秒的多个样本） `curl -i http://127.0.0.1:5078/probe/1`，预期 HTTP 500。中间件自动记录请求耗时、链路和冒泡的异常，再原样抛出。日志由代码显式写入。此测试路由仅供本地使用。

在同一项目和时间窗口的日志中搜索 `checkout probe`，复制 trace ID 查询链路，并与 Issues 中最新的 `probe failure` 事件核对。再到端点性能查看 `checkout-demo` 的路由模板。耗时按路由聚合，核对时使用相同时间窗口。

## 手动上报

独立运行时只需核心包。再次替换 Program.cs，执行 `dotnet run`。

```csharp
using LazyObserve;
using System.Diagnostics;

await using var client = new LazyObserveClient(new LazyObserveOptions
{
    Dsn = Environment.GetEnvironmentVariable("LAZY_OBSERVE_DSN") ?? "",
    ServiceName = "worker-demo"
});
using var work = new Activity("process").SetIdFormat(ActivityIdFormat.W3C).Start();
client.Log("processing", activity: work);
try { throw new InvalidOperationException("worker probe"); }
catch (InvalidOperationException ex) { client.CaptureException(ex, work); }
client.RecordMetric("queue.depth", 2);
work.Stop();
client.RecordActivity(work);
await client.FlushAsync();
```

复用客户端。`RecordMetric` 写入瞬时值。自定义服务器可向 `RecordHttpRequest` 传入路由模板和耗时，避免重复上报中间件信号。可选填 `Release` 和 `Environment`。`Errors`、`Logs`、`Traces`、`Metrics` 默认开启，可分别关闭。缺数据时检查 `IsEnabled` 与本地 `DroppedCount`。队列有界，投递可能丢失，退出时等待异步释放。

不安装全局钩子，不自动采集 ILogger，不含活跃请求计数、性能剖析、回放或远程丢弃诊断。

## Fuju（按需接入）

仅在可信部署中配置遥测。通过环境变量提供 DSN，切勿将项目令牌嵌入分发给用户的程序。核心库和 `LazyObserve.Fuju` 均支持 Native AOT，裁剪可能减少堆栈细节。

在仓库根目录运行以下命令，将项目路径换成现有的 net11.0 桌面项目。还原时保留已配置的 NuGet 源（包括提供 Apache-2.0 依赖 `Fuju` 0.1.0-preview.32 的 nuget.org），仅为本次还原添加本地源。

```bash
mise run sdk-dotnet
feed="$PWD/dist/dotnet/package/release"
project=/path/to/MyApp.csproj
dotnet add "$project" package LazyObserve.Fuju --version 0.1.0-preview.2 --no-restore
dotnet restore "$project" -p:RestoreAdditionalProjectSources="$feed"
```

Fuju 的 `[Main]` 生成入口不会等待异步释放。移除该特性，改用自定义入口。以下 Windows 示例假设项目已引用 `Fuju.Windows`，请保留原有的 `MainWindow` 实现。首次等待前在原 UI 线程同步调用 `App.Run`，退出时先在同一线程释放平台，再由 `await using` 等待应用释放其客户端。

```csharp
using System;
using System.Threading.Tasks;
using LazyObserve;

sealed class MyApp : LazyObserveApp
{
    public MyApp(LazyObserveOptions options) : base(options) { }

    // Keep your existing MainWindow override here.
    public void ReportHandledFailure(Exception error) => Observe.CaptureException(error);
}

static class Program
{
    [STAThread]
    static async Task<int> Main()
    {
        await using var app = new MyApp(new LazyObserveOptions
        {
            Dsn = Environment.GetEnvironmentVariable("LAZY_OBSERVE_DSN") ?? "",
            ServiceName = "fuju-demo"
        });
        using (var platform = new Fuju.Windows.WindowsPlatform())
        {
            return Fuju.App.Run(app, platform);
        }
    }
}
```

适配器仅自动捕获 Fuju 转交给 `OnUnhandledException` 的异常，随后调用基类方法保留默认重抛行为。处理 Command 或 Resource 错误时可调用 `ReportHandledFailure`，通过受保护的 `Observe` 显式上报。进程突然退出时可能丢失数据。
