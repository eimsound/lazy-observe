using LazyObserve;
using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Text.Json;

partial class Program
{
    static partial void RunOtlpTests();

    static void RequireCore(bool ok, string label)
    {
        if (!ok) throw new Exception(label);
    }

    static async Task Main()
    {
        RunOtlpTests();
        using var cases = JsonDocument.Parse(File.ReadAllText(Path.Combine(AppContext.BaseDirectory, "cases.json")));
        foreach (var group in cases.RootElement.EnumerateObject())
        foreach (var item in group.Value.EnumerateArray())
        {
            string Field(string key) => item.GetProperty(key).GetString()!;
            var parsed = Destination.Parse(Field("dsn"));
            RequireCore(group.Name == "invalid" ? parsed == null :
                parsed?.Endpoint == Field("endpoint") && parsed.Project == Field("project") &&
                parsed.Token == Field("token"), Field("name"));
        }

        await using var disabled = new LazyObserveClient(new());
        RequireCore(!disabled.IsEnabled, "disabled");
        using var socket = new TcpListener(IPAddress.Loopback, 0);
        socket.Start();
        var origin = $"http://{socket.LocalEndpoint}";
        socket.Stop();
        using var server = new HttpListener();
        server.Prefixes.Add(origin + "/");
        server.Start();
        var dsn = origin + "/p/store@lo%5Fsynthetic";
        var options = new LazyObserveOptions { Dsn = dsn, ServiceName = "checkout", Environment = dsn, Release = "Bearer hidden" };
        await using var client = new LazyObserveClient(options);
        using var activity = new Activity("checkout").SetIdFormat(ActivityIdFormat.W3C).Start();
        const string message = """{"auth":"Bearer \u002BsyntheticSuffix","other":"Bearer secret"}""";
        try { throw new InvalidOperationException(message); }
        catch (Exception e) { client.CaptureException(e); client.CaptureException(e); }

        async Task<string> Reply(int status, bool log = false)
        {
            var context = await server.GetContextAsync().WaitAsync(TimeSpan.FromSeconds(5));
            var request = context.Request;
            RequireCore(request.RawUrl == (log ? "/v1/logs" : "/api/events/errors") && request.HttpMethod == "POST" &&
                request.Headers["Authorization"] == "Bearer lo_synthetic" &&
                request.ContentType == (log ? "application/x-protobuf" : "application/json"), "request");
            using var reader = new StreamReader(request.InputStream);
            var body = await reader.ReadToEndAsync();
            context.Response.StatusCode = status;
            if (status == 307) context.Response.RedirectLocation = origin + "/redirect";
            context.Response.Close();
            return body;
        }

        var json = await Reply(503);
        RequireCore(await Reply(200) == json, "stable retry");
        await client.FlushAsync();
        client.Log(message);
        var log = await Reply(200, log: true);
        RequireCore(log.Contains("auth") && !log.Contains("syntheticSuffix") && !log.Contains("secret") &&
            !json.Contains("syntheticSuffix"), "escaped bearer on log and exception wire");
        RequireCore(!json.Contains("synthetic") && !json.Contains("secret") && !json.Contains("hidden"), "credentials");
        using var doc = JsonDocument.Parse(json);
        var ev = doc.RootElement.GetProperty("events")[0];
        RequireCore(ev.GetProperty("tags").GetProperty("service.name").GetString() == "checkout" &&
            ev.GetProperty("contexts").GetProperty("trace").GetProperty("trace_id").GetString() == activity.TraceId.ToString() &&
            ev.GetProperty("exception").GetProperty("stacktrace").GetProperty("frames")[0].GetProperty("in_app").GetBoolean(), "wire");
        foreach (var sensitive in new[]
        {
            """{"other":"Bearer\u0020secret"}""",
            """{"other":"Bearer \t\u0020  \u002Bsecret"}""",
            """{"other":"Be\u0061rer\tsecret"}""",
            """{"other":"lo\u005Fsynthetic"}""",
            """{"nested":"{\"auth\":\"Be\\u0061rer\\u0020secret\"}"}""",
            @"broken \q Be\u0061rer\usecret",
            "lo%5Fsynthetic",
            dsn,
            """{"other":"lo_synthetic"}"""
        })
        {
            client.CaptureException(new Exception(sensitive));
            client.Log(sensitive);
            var errorBody = await Reply(200);
            var logBody = await Reply(200, log: true);
            foreach (var body in new[] { errorBody, logBody })
                RequireCore(!body.Contains("secret") && !body.Contains("synthetic") && body.Contains("[redacted]"),
                    "escaped credential on exception or log wire");
        }
        const string diagnostic = """{"service":"BearerService","path":"C:\\logs\\today","detail":"请求失败 🌊 \u0041"}""";
        client.CaptureException(new Exception(diagnostic));
        using var diagnosticError = JsonDocument.Parse(await Reply(200));
        RequireCore(diagnosticError.RootElement.GetProperty("events")[0].GetProperty("exception")
            .GetProperty("value").GetString() == diagnostic, "ordinary exception diagnostics");
        client.Log(diagnostic);
        var diagnosticLog = await Reply(200, log: true);
        RequireCore(diagnosticLog.Contains(diagnostic) && diagnosticLog.Contains("checkout"), "ordinary diagnostics");
        RequireCore(client.Redact("BearerService") == "BearerService", "ordinary service name");
        foreach (var status in new[] { 403, 307 })
        {
            client.CaptureException(new Exception("test"));
            await Reply(status);
            await client.FlushAsync().WaitAsync(TimeSpan.FromSeconds(3));
        }
        RequireCore(client.DroppedCount == 2, "permanent drops");
        client.CaptureException(new Exception("retry limit"));
        for (int i = 0; i < 3; i++) await Reply(429);
        await client.FlushAsync().WaitAsync(TimeSpan.FromSeconds(2));
        RequireCore(client.DroppedCount == 3, "retry exhaustion");
        Parallel.For(0, 500, i => client.CaptureException(new Exception("blocked")));
        RequireCore(client.DroppedCount > 250, "bounded");
        await Task.WhenAll(client.DisposeAsync().AsTask(), client.DisposeAsync().AsTask()).WaitAsync(TimeSpan.FromSeconds(6));
        RequireCore(!client.IsEnabled && client.DroppedCount == 503, "shutdown");
        Console.WriteLine("Core tests passed");
    }
}
