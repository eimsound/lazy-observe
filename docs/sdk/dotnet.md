# C# / .NET — 0.1.0-preview.2

## nuget.org

Once nuget.org lists this version, run the relevant commands in your project directory. Until then, use the local feed below. Use the core package alone for manual capture, add ASP.NET Core for web apps (both net10.0), or add Fuju for net11.0 desktop apps.

```bash
dotnet add package LazyObserve --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
dotnet add package LazyObserve.AspNetCore --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
dotnet add package LazyObserve.Fuju --version 0.1.0-preview.2 --source https://api.nuget.org/v3/index.json
```

## Local feed example

From the repository root, pack the net10.0 core and ASP.NET Core libraries into a local feed and create a sample outside the checkout. Use SDK 11.0.100. NuGet restores the .NET 10 targeting and runtime packs for the tests.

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

## Sensitive data

The SDK protects its configured DSN and project token and refuses HTTP redirects. ASP.NET Core middleware records the method, scheme, route template, status, duration and trace identifiers. It does not automatically collect Authorization headers, cookies or query strings.

**Your application must sanitize** free text, logs, tags, attributes and exception messages before capture. ASP.NET Core middleware and the Fuju adapter can report exception messages automatically, so keep secrets out of exceptions when creating them. Masking common secrets is best effort. The SDK does not recursively decode nested JSON or guarantee detection of arbitrary credentials.

Use fixed messages such as `client.Log("checkout failed");` and allowlisted attributes. Omit raw request data and serialized payloads.

## ASP.NET Core

Use a disposable local project. Keep its DSN secret. Replace Program.cs with the following code.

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

Run `dotnet run --no-launch-profile --urls http://127.0.0.1:5078`. In another terminal run `curl -i http://127.0.0.1:5078/probe/1` three times, two seconds apart. HTTP rates need multiple samples with the same route and status more than one second apart. Expect HTTP 500. Middleware records request duration, a trace and the escaping exception automatically, then rethrows. The log is explicit. Keep this test route local.

In the same project and time window, find `checkout probe` in Logs. Copy its trace ID into Traces and compare it with the latest `probe failure` event in Issues. In endpoint performance, look for the route template under `checkout-demo`. Duration is aggregated by route, so use the time window for that comparison.

## Manual capture

For a standalone run, replace Program.cs again and run `dotnet run`. Only the core package is needed.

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

Reuse one client. `RecordMetric` emits a gauge. For custom servers call `RecordHttpRequest` with a route template and duration. Avoid duplicating middleware signals. Set `Release` and `Environment` as needed. Disable any of `Errors`, `Logs`, `Traces`, `Metrics` independently (all default on). Check `IsEnabled` and local `DroppedCount` if data is missing. Delivery is bounded and best effort. Await disposal at shutdown.

No global hooks, automatic ILogger capture, active request counter, profiling, replay or remote drop diagnostics.

## Fuju (opt-in)

Configure telemetry only on trusted deployments. Supply the DSN through the environment. Never embed a project token in a distributed binary. The core and `LazyObserve.Fuju` support Native AOT. Trimming can reduce stack detail.

From the repository root, substitute your existing net11.0 desktop project path below. Keep configured NuGet sources including nuget.org for the Apache-2.0 dependency `Fuju` 0.1.0-preview.32. The local feed is added only for this restore.

```bash
mise run sdk-dotnet
feed="$PWD/dist/dotnet/package/release"
project=/path/to/MyApp.csproj
dotnet add "$project" package LazyObserve.Fuju --version 0.1.0-preview.2 --no-restore
dotnet restore "$project" -p:RestoreAdditionalProjectSources="$feed"
```

Fuju’s generated `[Main]` entry point does not await disposal. Remove that attribute and supply a custom entry point. This Windows example assumes an existing `Fuju.Windows` reference. Keep your existing `MainWindow` implementation. Run `App.Run` synchronously on the original UI thread before any await. The inner scope disposes the platform on that thread before `await using` awaits shutdown of the app’s client.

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

The adapter captures only exceptions Fuju routes to `OnUnhandledException`, then calls the base implementation to preserve the default rethrow. Call `ReportHandledFailure` where you handle Command or Resource failures to report them through the protected `Observe` client. Abrupt exits can lose queued data.
