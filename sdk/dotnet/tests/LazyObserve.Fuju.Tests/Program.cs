using LazyObserve;
using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Text;

using var socket = new TcpListener(IPAddress.Loopback, 0);
socket.Start();
var origin = $"http://{socket.LocalEndpoint}";
socket.Stop();
using var server = new HttpListener();
server.Prefixes.Add(origin + "/");
server.Start();

var received = new List<(string Path, byte[] Body)>();
async Task Receive()
{
    while (true)
    {
        HttpListenerContext context;
        try { context = await server.GetContextAsync(); }
        catch (HttpListenerException) when (!server.IsListening) { return; }
        catch (ObjectDisposedException) when (!server.IsListening) { return; }
        using var body = new MemoryStream();
        await context.Request.InputStream.CopyToAsync(body);
        received.Add((context.Request.Url!.AbsolutePath, body.ToArray()));
        context.Response.Close();
    }
}

var receiving = Receive();
var dsn = origin + "/p/store@lo_synthetic";
await using (var disabled = new TestApp(new()))
    disabled.CheckRethrow(new Exception("disabled"));
await using (var muted = new TestApp(new() { Dsn = dsn, ServiceName = "desktop", Errors = false }))
    muted.CheckRethrow(new Exception("muted"));

using var activity = new Activity("desktop").SetIdFormat(ActivityIdFormat.W3C).Start();
await using (var app = new TestApp(new() { Dsn = dsn, ServiceName = "desktop" }))
{
    var failure = new InvalidOperationException("synthetic failure");
    app.CheckRethrow(failure);
    app.CheckRethrow(failure);
    app.Log();
    activity.Stop();
    app.Record(activity);
}
server.Stop();
await receiving;
var requests = received.ToDictionary(item => item.Path, item => item.Body);

var error = Encoding.UTF8.GetString(requests["/api/events/errors"]);
if (requests.Count != 3 || !error.Contains("synthetic failure") || !error.Contains(activity.TraceId.ToHexString()))
    throw new Exception("Expected one correlated error, one log and one trace on disposal");
var traceId = Convert.FromHexString(activity.TraceId.ToHexString());
if (requests["/v1/logs"].AsSpan().IndexOf("explicit log"u8) < 0 ||
    requests["/v1/logs"].AsSpan().IndexOf(traceId) < 0 ||
    requests["/v1/traces"].AsSpan().IndexOf(traceId) < 0)
    throw new Exception("Missing log or mismatched OTLP trace IDs");

sealed class TestApp(LazyObserveOptions options) : LazyObserveApp(options)
{
    protected override global::Fuju.Window MainWindow() => throw new NotSupportedException();
    public void Log() => Observe.Log("explicit log", activity: Activity.Current);
    public void Record(Activity activity) => Observe.RecordActivity(activity);

    public void CheckRethrow(Exception failure)
    {
        try { OnUnhandledException(failure); }
        catch (Exception thrown) when (ReferenceEquals(thrown, failure)) { return; }
        throw new Exception("Fuju exception was swallowed");
    }
}
