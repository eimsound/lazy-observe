using System.Text.RegularExpressions;

namespace LazyObserve;

public sealed class LazyObserveOptions
{
    public string Dsn { get; init; } = "";
    public string ServiceName { get; init; } = "";
    public string? Release { get; init; }
    public string? Environment { get; init; }
    public bool Errors { get; init; } = true;
    public bool Logs { get; init; } = true;
    public bool Traces { get; init; } = true;
    public bool Metrics { get; init; } = true;
}

internal sealed class Destination(string endpoint, string project, string token, string rawToken)
{
    internal string Endpoint { get; } = endpoint;
    internal string Project { get; } = project;
    internal string RawToken { get; } = rawToken;
    internal string Token { get; } = token;

    internal static Destination? Parse(string? input)
    {
        if (input is not { Length: > 0 and <= 4096 }) return null;
        var match = Regex.Match(input, @"\A(https?://[^/@?#\\\s]+)/p/([^/@?#\\\s]+)@([^/@?#\\\s]+)/?\z");
        if (!match.Success || !Uri.TryCreate(match.Groups[1].Value, UriKind.Absolute, out var uri)
            || uri.Port == 0 || uri.Host.Length == 0) return null;
        var slug = Uri.UnescapeDataString(match.Groups[2].Value);
        var key = Uri.UnescapeDataString(match.Groups[3].Value);
        if (!Regex.IsMatch(slug, @"\A[A-Za-z0-9_.-]+\z") ||
            !Regex.IsMatch(key, @"\A[A-Za-z0-9_.+~-]+=*\z")) return null;
        return new Destination(uri.GetLeftPart(UriPartial.Authority), slug, key, match.Groups[3].Value);
    }
}
