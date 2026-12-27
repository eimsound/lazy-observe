using System.Diagnostics;

namespace LazyObserve;

public sealed partial class LazyObserveClient
{
    public void Log(string message, string level = "Information", Activity? activity = null) =>
        SendSignal(Options.Logs, "/v1/logs", e => e.Log(message, level, activity));

    public void RecordActivity(Activity activity) =>
        SendSignal(Options.Traces, "/v1/traces", e => e.Trace(activity));

    public void RecordMetric(string name, double value, string? unit = null,
        IReadOnlyDictionary<string, string>? attributes = null) =>
        SendSignal(Options.Metrics, "/v1/metrics", e => e.Gauge(name, value, unit, attributes));

    private readonly object httpGate = new();
    private OtlpEncoder? httpEncoder;

    /// <param name="route">Registered route template only. Pass null for unmatched requests.</param>
    public void RecordHttpRequest(string method, string? route, int statusCode, TimeSpan duration,
        string scheme, string? errorType = null)
    {
        if (!Options.Metrics || !IsEnabled) return;
        try
        {
            // Publish each cumulative snapshot before another request can advance it.
            lock (httpGate)
            {
                httpEncoder ??= new OtlpEncoder(Options, Redact);
                EnqueueOtlp("/v1/metrics", httpEncoder.Http(method, route, statusCode, duration, scheme, errorType));
            }
        }
        catch (Exception)
        {
            RecordDrop();
        }
    }

    private void SendSignal(bool enabled, string path, Func<OtlpEncoder, byte[]> encode)
    {
        if (!enabled || !IsEnabled) return;
        try
        {
            EnqueueOtlp(path, encode(new OtlpEncoder(Options, Redact)));
        }
        catch (Exception)
        {
            // Caller-owned collections can throw during enumeration.
            RecordDrop();
        }
    }
}
