using System.Diagnostics;
using System.Diagnostics.CodeAnalysis;
using System.Globalization;
using System.Reflection;
using System.Text.Json.Serialization;
using System.Runtime.CompilerServices;
using System.Text.Json;
using System.Text.RegularExpressions;

namespace LazyObserve;

public sealed partial class LazyObserveClient
{
    private readonly ConditionalWeakTable<Exception, object> seen = new();

    internal string Redact(string value)
    {
        if (value.Length > 32768) return "[redacted]";
        bool HasCredential(string text) => destination != null &&
            (text.Contains(destination.Token, StringComparison.Ordinal) ||
             text.Contains(destination.RawToken, StringComparison.Ordinal) ||
             (text.Contains("/p/", StringComparison.OrdinalIgnoreCase) && text.Contains('@')));

        if (HasCredential(value)) return "[redacted]";
        if (value.Contains('\\'))
        {
            var probe = CredentialProbe(value);
            if (HasCredential(probe)) return "[redacted]";
            var bearer = Regex.Match(probe, @"bearer[\s\\]", RegexOptions.IgnoreCase | RegexOptions.CultureInvariant);
            if (!bearer.Success) return value;
            return value.AsSpan().StartsWith(probe.AsSpan(0, bearer.Index))
                ? value[..bearer.Index] + "Bearer [redacted]"
                : "[redacted]";
        }
        return Regex.Replace(value, @"bearer\s+[^\s""',}]+", "Bearer [redacted]",
            RegexOptions.IgnoreCase | RegexOptions.CultureInvariant);
    }

    // Inspect marker spellings once, without parsing JSON or emitting transformed text.
    private static string CredentialProbe(string value)
    {
        if (!value.Contains(@"\u", StringComparison.Ordinal)) return value;
        var probe = new System.Text.StringBuilder(value.Length);
        for (int i = 0; i < value.Length; i++)
        {
            if (value[i] == '\\' && i + 6 <= value.Length && value[i + 1] == 'u' &&
                ushort.TryParse(value.AsSpan(i + 2, 4), NumberStyles.AllowHexSpecifier,
                    CultureInfo.InvariantCulture, out var code))
            {
                // Extra backslashes can obscure a marker in an embedded diagnostic.
                while (probe.Length > 0 && probe[probe.Length - 1] == '\\') probe.Length--;
                probe.Append((char)code);
                i += 5;
            }
            else probe.Append(value[i]);
        }
        return probe.ToString();
    }

    public void CaptureException(Exception exception, Activity? activity = null)
    {
        if (!IsEnabled || !Options.Errors || exception == null) return;
        try
        {
            if (!seen.TryAdd(exception, new object())) return;
            activity ??= Activity.Current;
            var frames = new StackTrace(exception, true).GetFrames().Take(64).Reverse().Select(Frame);
            var trace = activity?.IdFormat == ActivityIdFormat.W3C && activity.TraceId != default &&
                activity.SpanId != default
                ? new ErrorContexts(new ErrorTrace(activity.TraceId.ToHexString(), activity.SpanId.ToHexString()))
                : null;
            var error = new ErrorEvent(Guid.NewGuid().ToString("N"), DateTime.UtcNow, "dotnet", "error",
                Options.Release, Options.Environment, new() { ["service.name"] = Options.ServiceName },
                new ErrorException(Redact(exception.GetType().FullName ?? exception.GetType().Name),
                    Redact(exception.Message), new ErrorStack(frames.ToArray())), trace);
            var payload = JsonSerializer.SerializeToUtf8Bytes(new ErrorBatch([error]), ErrorJson.Default.ErrorBatch);
            Submit(new("/api/events/errors", payload, "application/json"));
        }
        catch (Exception) { RecordDrop(); }
    }

    private ErrorFrame Frame(StackFrame frame)
    {
        var (name, inApp) = MethodInfoFor(frame);
        var file = frame.GetFileName()?.Replace('\\', '/');
        return new(Redact(name), Redact(Path.GetFileName(file) ?? ""),
            frame.GetFileLineNumber() is > 0 and var line ? line : null, inApp);
    }

    [UnconditionalSuppressMessage("Trimming", "IL2026",
        Justification = "Method metadata is optional. Missing or incomplete metadata falls back to source location.")]
    private static (string Name, bool InApp) MethodInfoFor(StackFrame frame)
    {
        try
        {
            if (frame.GetMethod() is { } method)
                return ($"{method.DeclaringType?.FullName}.{method.Name}",
                    method.Module.Assembly == Assembly.GetEntryAssembly());
        }
        catch (Exception) { /* Trimmed runtime without reflection metadata. */ }
        return ("<unknown>", false);
    }
}

internal sealed record ErrorBatch(ErrorEvent[] Events);
internal sealed record ErrorEvent(string EventId, DateTime Timestamp, string Platform, string Level,
    string? Release, string? Environment, Dictionary<string, string> Tags, ErrorException Exception,
    ErrorContexts? Contexts);
internal sealed record ErrorException(string Type, string Value, ErrorStack Stacktrace);
internal sealed record ErrorStack(ErrorFrame[] Frames);
internal sealed record ErrorFrame(string Function, string Filename, int? Lineno, bool InApp);
internal sealed record ErrorContexts(ErrorTrace Trace);
internal sealed record ErrorTrace(string TraceId, string SpanId);

[JsonSourceGenerationOptions(PropertyNamingPolicy = JsonKnownNamingPolicy.SnakeCaseLower,
    GenerationMode = JsonSourceGenerationMode.Serialization)]
[JsonSerializable(typeof(ErrorBatch))]
internal partial class ErrorJson : JsonSerializerContext { }
