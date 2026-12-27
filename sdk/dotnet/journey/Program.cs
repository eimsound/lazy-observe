using System.Diagnostics;
using System.Net.Http.Json;
using System.Text.Json.Nodes;
using LazyObserve;

const string service = "dotnet-journey";
const string route = "/checkout/{id}";
const string operation = "dotnet.checkout";
const string failure = "synthetic dotnet checkout failure";
string stage = "configuration";
using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(75));
var ct = deadline.Token;
try
{
    await RunAsync().WaitAsync(ct);
    Console.WriteLine("PASS .NET trace, log, metric, HTTP histogram and exception");
    return 0;
}
catch
{
    // Never print response bodies, URLs or exception messages.
    Console.Error.WriteLine($"FAIL .NET journey during {stage}");
    return 1;
}

static string Required(string name) =>
    Environment.GetEnvironmentVariable(name) is { Length: > 0 } value
        ? value : throw new InvalidOperationException();

async Task RunAsync()
{
    var origin = new Uri(Required("LO_E2E_PLATFORM_URL"));
    if (!origin.IsLoopback || origin.Scheme is not ("http" or "https") ||
        origin.UserInfo != "" || origin.PathAndQuery != "/" || origin.Fragment != "")
        throw new InvalidOperationException();

    var dsn = $"{origin}p/default@{Required("LO_E2E_TOKEN")}";
    var password = Required("LO_E2E_ADMIN_PASSWORD");
    using var api = new HttpClient(new HttpClientHandler { AllowAutoRedirect = false, UseProxy = false })
    {
        BaseAddress = origin,
        Timeout = TimeSpan.FromSeconds(5),
        MaxResponseContentBufferSize = 2 * 1024 * 1024
    };
    stage = "admin login";
    using var body = JsonContent.Create(new { username = "admin", password });
    await body.LoadIntoBufferAsync(ct);
    using var login = await api.PostAsync("api/auth/login", body, ct);
    login.EnsureSuccessStatusCode();
    api.DefaultRequestHeaders.Add("X-LO-Project", "default");

    stage = "SDK export";
    var start = DateTimeOffset.UtcNow.ToUnixTimeSeconds() - 5;
    using var activity = new Activity(operation).SetIdFormat(ActivityIdFormat.W3C).Start();
    var trace = activity.TraceId.ToHexString();
    var span = activity.SpanId.ToHexString();
    var message = $"checkout {span}";
    await using (var client = new LazyObserveClient(new LazyObserveOptions { Dsn = dsn, ServiceName = service }))
    {
        if (!client.IsEnabled) throw new InvalidOperationException();
        client.Log(message, activity: activity);
        client.RecordMetric("dotnet_checkout_items", 7, attributes: new Dictionary<string, string> { ["run"] = span });
        try
        {
            throw new InvalidOperationException(failure);
        }
        catch (InvalidOperationException error)
        {
            client.CaptureException(error, activity);
        }
        activity.Stop();
        client.RecordActivity(activity);
        // Separate cumulative snapshots so rate() sees two distinct sample timestamps.
        client.RecordHttpRequest("GET", route, 200, TimeSpan.FromMilliseconds(40), "https");
        await client.FlushAsync(ct);
        await Task.Delay(TimeSpan.FromSeconds(1), ct);
        client.RecordHttpRequest("GET", route, 200, TimeSpan.FromMilliseconds(80), "https");
        await client.FlushAsync(ct);
        if (client.DroppedCount != 0) throw new InvalidOperationException();
    }

    async Task<JsonNode?> Read(string path) => JsonNode.Parse(await api.GetStringAsync(path, ct));

    await Eventually("trace", async () =>
        (await Read($"api/traces/{trace}"))?["data"]?.AsArray().Any(t =>
            (string?)t?["traceID"] == trace && t?["spans"]?.AsArray().Any(s =>
                (string?)s?["spanID"] == span && (string?)s?["operationName"] == operation) == true) == true);

    await Eventually("log", async () =>
    {
        var query = Uri.EscapeDataString($"_msg:=\"{message}\"");
        var lines = await api.GetStringAsync($"api/v1/logs/query?query={query}", ct);
        return lines.Split('\n', StringSplitOptions.RemoveEmptyEntries).Select(line => JsonNode.Parse(line))
            .Any(row => (string?)row?["_msg"] == message && (string?)row?["trace_id"] == trace);
    });

    var selector = Uri.EscapeDataString($"dotnet_checkout_items{{run=\"{span}\"}}");
    await Eventually("metric", async () =>
        (await Read($"api/v1/query_range?query={selector}&start={start}&end={start + 600}&step=1s"))
            ?["data"]?["result"]?.AsArray().Any(series =>
                (string?)series?["metric"]?["service.name"] == service &&
                series?["values"]?.AsArray().Any(pair => pair?[1]?.ToString() == "7") == true) == true);

    async Task<bool> PositiveRate(string suffix)
    {
        var query = Uri.EscapeDataString($"rate({{__name__=\"http.server.request.duration_{suffix}\"}}[1m])");
        var result = await Read($"api/v1/query_range?query={query}&start={start}&end={start + 90}&step=1s");
        return result?["data"]?["result"]?.AsArray().Any(series =>
            (string?)series?["metric"]?["service.name"] == service &&
            (string?)series?["metric"]?["http.route"] == route &&
            (string?)series?["metric"]?["http.request.method"] == "GET" &&
            (suffix != "bucket" || (string?)series?["metric"]?["le"] == "0.1") &&
            series?["values"]?.AsArray().Any(pair =>
                double.TryParse(pair?[1]?.ToString(), System.Globalization.CultureInfo.InvariantCulture, out var rate)
                && double.IsFinite(rate) && rate > 0) == true) == true;
    }

    await Eventually("HTTP count", () => PositiveRate("count"));
    await Eventually("HTTP bucket", () => PositiveRate("bucket"));

    await Eventually("exception", async () =>
    {
        var list = await Read($"api/issues?status=open&query={Uri.EscapeDataString(failure)}");
        var issue = list?["issues"]?.AsArray().FirstOrDefault(i =>
            ((string?)i?["title"])?.EndsWith($"InvalidOperationException: {failure}", StringComparison.Ordinal) == true);
        if (issue?["id"] is not JsonNode id) return false;
        var detail = await Read($"api/issues/{id.GetValue<int>()}");
        return detail?["events"]?.AsArray().Any(e => (string?)e?["trace_id"] == trace) == true;
    });
}

async Task Eventually(string signal, Func<Task<bool>> check)
{
    stage = signal;
    while (true)
    {
        try
        {
            if (await check()) return;
        }
        catch (HttpRequestException ex) when (ex.StatusCode is null or System.Net.HttpStatusCode.NotFound
            or System.Net.HttpStatusCode.TooManyRequests || (int)ex.StatusCode >= 500) { }
        catch (OperationCanceledException) when (!ct.IsCancellationRequested) { }
        await Task.Delay(1000, ct);
    }
}
