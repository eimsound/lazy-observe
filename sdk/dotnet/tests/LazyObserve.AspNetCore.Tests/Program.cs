using System.Collections.Concurrent;
using System.Diagnostics;
using System.Text;
using LazyObserve;
using Microsoft.AspNetCore.Builder;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Http;
using Microsoft.Extensions.Logging;

static WebApplicationBuilder Builder()
{
    var builder = WebApplication.CreateBuilder();
    builder.Logging.ClearProviders();
    builder.WebHost.UseUrls("http://127.0.0.1:0");
    return builder;
}

static void Check(bool condition, string reason)
{
    if (!condition) throw new Exception(reason);
}

const string trace = "0123456789abcdef0123456789abcdef";
var events = new ConcurrentQueue<(string Path, byte[] Body)>();
await using var receiver = Builder().Build();
receiver.MapPost("/{**path}", async context =>
{
    using var body = new MemoryStream();
    await context.Request.Body.CopyToAsync(body);
    events.Enqueue((context.Request.Path.Value!, body.ToArray()));
});
await receiver.StartAsync();

foreach (var (errors, traces, metrics) in new[]
{
    (true, true, true), (false, false, false), (true, false, false), (false, true, false), (false, false, true)
})
{
    events.Clear();
    var builder = Builder();
    builder.Services.AddLazyObserve(new LazyObserveOptions
    {
        ServiceName = "test",
        Dsn = receiver.Urls.Single() + "/p/test@lo_synthetic",
        Errors = errors, Metrics = metrics, Traces = traces
    });
    await using var app = builder.Build();
    var failure = new InvalidOperationException("synthetic");
    var reportFailure = new InvalidOperationException("report failed");
    string? span = null;
    Activity? failedRequest = null;
    app.UsePathBase("/mounted");
    app.UseRouting();
    app.Use(async (context, next) =>
    {
        try { await next(context); }
        catch (Exception ex) when (ReferenceEquals(ex, failure) || ReferenceEquals(ex, reportFailure))
        {
            context.Response.StatusCode = 503;
        }
    });
    app.UseLazyObserve();
    app.MapGet("/items/{id}", () => Results.NoContent());
    app.MapGet("/fail/{id}", (HttpContext _) =>
    {
        failedRequest = Activity.Current;
        span = Activity.Current?.SpanId.ToString();
        throw failure;
    });
    app.MapPost("/reports/v1/metrics", (HttpContext _) => throw reportFailure);
    app.MapPost("/v1/logs", () => Results.NoContent());
    await app.StartAsync();
    using var http = new HttpClient { BaseAddress = new Uri(app.Urls.Single()) };
    http.DefaultRequestHeaders.Add("traceparent", $"00-{trace}-1111111111111111-01");
    http.DefaultRequestHeaders.Add("Authorization", "Bearer secret-header");
    Check((int)(await http.GetAsync("/items/private-id?q=private-query")).StatusCode == 204, "success");
    Check((int)(await http.GetAsync("/fail/private-id")).StatusCode == 503, "exception identity");
    using var ignored = await http.PostAsync("/v1/traces", null);
    using var trailing = await http.PostAsync("/v1/metrics/", null);
    using var mounted = await http.PostAsync("/mounted/v1/logs", null);
    using var report = await http.PostAsync("/reports/v1/metrics", null);
    Check((int)report.StatusCode == 503, "report exception identity");
    await app.StopAsync();
    Check(events.Count == (errors ? 2 : 0) + (metrics ? 4 : 0) + (traces ? 4 : 0), $"shutdown delivery or signal switches, got {events.Count}");
    foreach (var (_, bytes) in events)
    {
        var body = Encoding.UTF8.GetString(bytes);
        Check(!body.Contains("private-") && !body.Contains("secret-header"), "request privacy");
    }
    foreach (var path in new[] { "/v1/traces", "/v1/metrics" })
    {
        if (path == "/v1/traces" ? !traces : !metrics) continue;
        var bodies = events.Where(e => e.Path == path).Select(e => Encoding.UTF8.GetString(e.Body)).ToArray();
        foreach (var route in new[] { "/items/{id}", "/fail/{id}", "/reports/v1/metrics", "/v1/logs" })
            Check(bodies.Count(body => body.Contains(route)) == 1, "route template");
    }
    if (metrics)
    {
        foreach (var entry in events.Where(e => e.Path == "/v1/metrics"))
        {
            var body = Encoding.UTF8.GetString(entry.Body);
            CheckStatus(entry.Body, body.Contains("/fail/{id}") || body.Contains("/reports/") ? 503 : 204);
        }
    }
    if (traces)
    {
        Check(failedRequest?.GetCustomProperty("LazyObserve.Server") is true, "server marker");
        Check(failedRequest?.GetTagItem("http.response.status_code") is 503, "integer response status");
    }
    if (!errors) continue;
    var failures = events.Where(e => e.Path == "/api/events/errors").Select(e => Encoding.UTF8.GetString(e.Body));
    Check(failures.Count(body => body.Contains("report failed")) == 1, "report exception capture");
    var error = failures.Single(body => body.Contains("synthetic"));
    Check(error.Contains(trace) && span != null && error.Contains(span), "error correlation");
}
await receiver.StopAsync();
Console.WriteLine("Kestrel telemetry tests passed");

// OTLP KeyValue with AnyValue.int_value (field 3), encoded as a two-byte varint.
static void CheckStatus(byte[] body, int status)
{
    byte[] expected = [0x0a, 25, .. "http.response.status_code"u8, 0x12, 3, 0x18,
        (byte)(status | 128), (byte)(status >> 7)];
    Check(body.AsSpan().IndexOf(expected) >= 0, $"missing numeric status {status}");
}
