using System.Diagnostics;
using System.Globalization;
using System.Text.RegularExpressions;

namespace LazyObserve;

internal sealed class OtlpEncoder(LazyObserveOptions options, Func<string, string> redact)
{
    private static readonly string[] Sensitive =
    [
        "authorization", "cookie", "token", "password", "passwd", "secret", "key", "dsn",
        "credential", "header", "query", "url.full", "http.url", "http.target", "connection_string", "db.statement", "body", "auth", "session", "pwd", "email"
    ];

    private string Clean(string value, int limit = 256)
    {
        if (value.Length > 16384) throw new ArgumentException();
        var safe = redact(value);
        return safe.Length <= limit ? safe : safe[..limit];
    }

    private static long Time(DateTime date) => checked((date.Ticks - DateTime.UnixEpoch.Ticks) * 100);

    // Export*ServiceRequest -> Resource* -> Scope* -> one record.
    private byte[] Export(Action<Proto> record)
    {
        var request = new Proto();
        request.Message(1, resource =>
        {
            resource.Message(1, attributes =>
            {
                attributes.Attribute(1, "service.name", Clean(options.ServiceName));
                if (!string.IsNullOrWhiteSpace(options.Release))
                    attributes.Attribute(1, "service.version", Clean(options.Release));
                if (!string.IsNullOrWhiteSpace(options.Environment))
                    attributes.Attribute(1, "deployment.environment.name", Clean(options.Environment));
            });
            resource.Message(2, scope =>
            {
                scope.Message(1, name => name.Text(1, "LazyObserve"));
                scope.Message(2, record);
            });
        });
        return request.Finish();
    }

    private void Tags<T>(Proto record, int field, IEnumerable<KeyValuePair<string, T>> tags)
    {
        var seen = new HashSet<string>();
        foreach (var (key, item) in tags.Take(32))
        {
            if (key == "http.response.status_code" && item is int status && status is >= 100 and <= 599)
            {
                if (seen.Add(key)) WriteStatus(record, field, status);
                continue;
            }
            if (key is not { Length: > 0 and <= 128 } || item is not string value || value.Length > 16384 ||
                Sensitive.Any(s => key.Contains(s, StringComparison.OrdinalIgnoreCase)) ||
                key != Clean(key) || !seen.Add(key)) continue;
            if (key == "http.route")
            {
                if (IsTemplate(value)) record.Attribute(field, key, value);
                continue;
            }
            if (!value.Contains("Bearer ", StringComparison.OrdinalIgnoreCase) &&
                !(value.Contains("://") && value.Contains('@')))
                record.Attribute(field, key, Clean(value));
        }
    }

    private static bool HasIds(Activity? activity) => activity?.IdFormat == ActivityIdFormat.W3C &&
        activity.TraceId != default && activity.SpanId != default;

    internal byte[] Trace(Activity activity) => Export(span =>
    {
        if (!HasIds(activity) || activity.StartTimeUtc <= DateTime.UnixEpoch) throw new ArgumentException();
        span.Bytes(1, Convert.FromHexString(activity.TraceId.ToHexString()));
        span.Bytes(2, Convert.FromHexString(activity.SpanId.ToHexString()));
        if (activity.ParentSpanId != default)
            span.Bytes(4, Convert.FromHexString(activity.ParentSpanId.ToHexString()));
        span.Text(5, Clean(activity.DisplayName));
        span.Integer(6, activity.GetCustomProperty("LazyObserve.Server") is true ? 2 : (int)activity.Kind + 1);
        span.Fixed(7, Time(activity.StartTimeUtc));
        span.Fixed(8, Time(activity.IsStopped ? activity.StartTimeUtc + activity.Duration : DateTime.UtcNow));
        Tags(span, 9, activity.TagObjects);
        span.Message(15, status =>
        {
            if (activity.StatusDescription is { } description) status.Text(2, Clean(description));
            status.Integer(3, (int)activity.Status);
        });
    });

    internal byte[] Log(string message, string level, Activity? activity) => Export(log =>
    {
        var (severity, text) = (level is { Length: <= 16 } ? level.ToUpperInvariant() : "") switch
        {
            "TRACE" => (1, "TRACE"),
            "DEBUG" => (5, "DEBUG"),
            "WARN" or "WARNING" => (13, "WARN"),
            "ERROR" => (17, "ERROR"),
            "FATAL" or "CRITICAL" => (21, "FATAL"),
            _ => (9, "INFO")
        };
        log.Fixed(1, Time(DateTime.UtcNow));
        log.Integer(2, severity);
        log.Text(3, text);
        log.Message(5, body => body.Text(1, Clean(message, 4096)));
        if (HasIds(activity))
        {
            log.Bytes(9, Convert.FromHexString(activity!.TraceId.ToHexString()));
            log.Bytes(10, Convert.FromHexString(activity.SpanId.ToHexString()));
        }
    });

    internal byte[] Gauge(string name, double value, string? unit,
        IReadOnlyDictionary<string, string>? attributes) => Export(metric =>
    {
        if (!double.IsFinite(value) || name is not { Length: > 0 and <= 255 } ||
            !Regex.IsMatch(name, @"\A[A-Za-z][A-Za-z0-9_.\-/]*\z") || name != Clean(name) ||
            unit?.Length > 63) throw new ArgumentException();
        metric.Text(1, name);
        if (!string.IsNullOrEmpty(unit)) metric.Text(3, Clean(unit));
        metric.Message(5, gauge => gauge.Message(1, point =>
        {
            point.Fixed(3, Time(DateTime.UtcNow));
            point.Fixed(4, BitConverter.DoubleToInt64Bits(value));
            if (attributes != null) Tags(point, 7, attributes);
        }));
    });

    private static readonly double[] Bounds = [.005, .01, .025, .05, .075, .1, .25, .5, .75, 1, 2.5, 5, 7.5, 10];

    private static void WriteStatus(Proto record, int field, int status) => record.Message(field, pair =>
    {
        pair.Text(1, "http.response.status_code");
        pair.Message(2, any => any.Integer(3, status));
    });

    private sealed class Series(long start)
    {
        internal readonly long Start = start;
        internal long End = start;
        internal long Count;
        internal double Sum;
        internal readonly long[] Buckets = new long[Bounds.Length + 1];
    }

    private readonly Dictionary<(string Method, string? Route, int Status, string Scheme), Series> series = new();

    internal byte[] Http(string method, string? route, int statusCode, TimeSpan duration,
        string scheme, string? errorType)
    {
        bool closed = errorType == "connection_closed";
        if ((!closed && statusCode is < 100 or > 599) || duration < TimeSpan.Zero)
            throw new ArgumentException();
        if (closed) statusCode = 0;
        method = method is "GET" or "POST" or "PUT" or "PATCH" or "DELETE" or "HEAD" or "OPTIONS"
            or "CONNECT" or "TRACE" ? method : "_OTHER";
        scheme = string.Equals(scheme, "https", StringComparison.OrdinalIgnoreCase) ? "https" : "http";
        if (route == null || !IsTemplate(route)) route = null;
        var key = (method, route, statusCode, scheme);
        lock (series)
        {
            var now = DateTime.UtcNow;
            if (duration >= now - DateTime.UnixEpoch) throw new ArgumentException();
            if (!series.TryGetValue(key, out var current))
            {
                if (series.Count >= 1024) throw new InvalidOperationException();
                series.Add(key, current = new Series(Time(now - duration)));
            }
            current.End = Math.Max(Time(now), current.End + 1);
            current.Count++;
            current.Sum += duration.TotalSeconds;
            int bucket = Array.FindIndex(Bounds, upper => duration.TotalSeconds <= upper);
            current.Buckets[bucket < 0 ? Bounds.Length : bucket]++;
            return Export(metric => WriteHistogram(metric, current, method, route, statusCode, scheme));
        }
    }

    private static void WriteHistogram(Proto metric, Series current, string method, string? route,
        int statusCode, string scheme)
    {
        bool closed = statusCode == 0;
        metric.Text(1, "http.server.request.duration");
        metric.Text(3, "s");
        metric.Message(9, histogram =>
        {
            histogram.Integer(2, 2); // CUMULATIVE
            histogram.Message(1, point =>
            {
                point.Fixed(2, current.Start);
                point.Fixed(3, current.End);
                point.Fixed(4, current.Count);
                point.Fixed(5, BitConverter.DoubleToInt64Bits(current.Sum));
                point.Message(6, counts =>
                {
                    foreach (long count in current.Buckets) counts.Raw(count);
                });
                point.Message(7, bounds =>
                {
                    foreach (double bound in Bounds) bounds.Raw(BitConverter.DoubleToInt64Bits(bound));
                });
                point.Attribute(9, "http.request.method", method);
                point.Attribute(9, "url.scheme", scheme);
                if (route != null) point.Attribute(9, "http.route", route);
                if (!closed) WriteStatus(point, 9, statusCode);
                if (closed || statusCode >= 500)
                    point.Attribute(9, "error.type", closed ? "connection_closed" : statusCode.ToString(CultureInfo.InvariantCulture));
            });
        });
    }

    // Callers supply registered templates. Reject numeric path segments and query strings.
    // Callers supply registered templates. Guard against common raw paths without parsing route syntax.
    private bool IsTemplate(string route)
    {
        if (route.Length is 0 or > 512 || route[0] != '/' || route.Contains("//") ||
            route.Any(c => char.IsControl(c) || char.IsWhiteSpace(c) || c is '#' or '@' or '%') ||
            route != Clean(route, 512)) return false;

        foreach (var segment in route.Split('/'))
        {
            if (segment is "." or ".." || (segment.Length > 0 && segment.All(char.IsDigit)) ||
                Guid.TryParse(segment, out _)) return false;
            var depth = 0;
            for (var i = 0; i < segment.Length; i++)
            {
                if (segment[i] == '{') depth++;
                if (segment[i] == '}' && --depth < 0) return false;
                if (depth == 0 && segment[i] is '?' or '\\') return false;
            }
            if (depth != 0) return false;
        }
        return true;
    }
}
