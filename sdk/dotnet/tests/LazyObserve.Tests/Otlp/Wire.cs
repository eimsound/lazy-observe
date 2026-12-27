using System.Diagnostics;
using System.Text;
using LazyObserve;

partial class Program
{
    static partial void RunOtlpTests()
    {
        var wire = new OtlpEncoder(new LazyObserveOptions
        {
            Dsn = "", ServiceName = "shop", Release = "abc", Environment = "test"
        }, s => s.Replace("privateKey", "***"));
        using var parent = new Activity("parent").SetIdFormat(ActivityIdFormat.W3C).Start();
        using var child = new Activity("child").SetIdFormat(ActivityIdFormat.W3C).Start();
        child.SetStatus(ActivityStatusCode.Error, "failed");
        child.SetTag("tenant", "demo").SetTag("Authorization", "hidden");
        var urls = new Dictionary<string, string>
        {
            ["http.url"] = "https://example.test/?password=hidden",
            ["HTTP.Target"] = "/?token=hidden"
        };
        foreach (var tag in urls) child.SetTag(tag.Key, tag.Value);
        child.SetCustomProperty("LazyObserve.Server", true);
        child.SetTag("http.response.status_code", 503);
        child.Stop();

        var trace = wire.Trace(child);
        var resource = Field(trace, 1, 1);
        CheckWire(Attr(resource, 1, "service.name") == "shop" &&
            Attr(resource, 1, "service.version") == "abc" &&
            Attr(resource, 1, "deployment.environment.name") == "test");
        var span = Field(trace, 1, 2, 2);
        CheckWire(Field(span, 1).SequenceEqual(Convert.FromHexString(child.TraceId.ToString())) &&
            Field(span, 4).SequenceEqual(Convert.FromHexString(parent.SpanId.ToString())) &&
            Field(span, 15, 3)[0] == 2 && BitConverter.ToInt64(Field(span, 8)) > BitConverter.ToInt64(Field(span, 7)));
        CheckWire(Attr(span, 9, "tenant") == "demo" && !Encoding.UTF8.GetString(span).Contains("hidden"));

        CheckWire(Field(span, 6)[0] == 2);
        var statusPair = Fields(span, 9).Single(pair => Text(Field(pair, 1)) == "http.response.status_code");
        CheckWire(BitConverter.ToInt32(Field(statusPair, 2, 3)) == 503);
        CheckWire(!Text(wire.Gauge("load", 1, null, urls)).Contains("hidden"));

        var log = Field(wire.Log("privateKey", "Warning", child), 1, 2, 2);
        CheckWire(Field(log, 2)[0] == 13 && Text(Field(log, 5, 1)) == "***" &&
            Field(log, 9).SequenceEqual(Field(span, 1)) && Field(log, 10).SequenceEqual(Field(span, 2)));

        var tags = Enumerable.Range(0, 100).ToDictionary(i => $"k{i}", _ => new string('x', 512));
        var gauge = Field(wire.Gauge("load", -1.25, "%", tags), 1, 2, 2);
        var point = Field(gauge, 5, 1);
        CheckWire(Text(Field(gauge, 3)) == "%" && BitConverter.ToDouble(Field(point, 4)) == -1.25 &&
            Fields(point, 7).Count() == 32 && Attr(point, 7, "k0")?.Length == 256);

        byte[] Http(string method, string? route, int status, string? error = null)
        {
            var data = Field(wire.Http(method, route, status, TimeSpan.FromMilliseconds(75), "https", error), 1, 2, 2, 9);
            CheckWire(BitConverter.ToInt32(Field(data, 2)) == 2);
            return Field(data, 1);
        }
        var histogram = Http("CUSTOM", "/orders/42", 404);
        CheckWire(Attr(histogram, 9, "http.route") == null && Attr(histogram, 9, "error.type") == null &&
            Attr(histogram, 9, "http.request.method") == "_OTHER" &&
            BitConverter.ToDouble(Field(histogram, 5)) == .075 && BitConverter.ToUInt64(Field(histogram, 4)) == 1);
        var buckets = Field(histogram, 6);
        CheckWire(buckets.Length == Field(histogram, 7).Length + 8 &&
            Enumerable.Range(0, buckets.Length / 8).Sum(i => BitConverter.ToInt64(buckets, i * 8)) == 1);
        CheckWire(Attr(Http("GET", null, 200), 9, "http.route") == null);
        foreach (var route in new[] { "/orders/42", "/orders/{id}?token=x", "/a#fragment", "/a\nb",
            "/privateKey", "/" + new string('a', 512) })
            CheckWire(Attr(Http("GET", route, 200), 9, "http.route") == null);
        foreach (var route in new[] { "/health", "/v1/orders/{id}", "/files/{**path}", "/health.json",
            "/orders/{id:int?}", "/files/{name}.{ext?}", "/items/{id:range(1,99)}", "/" + new string('a', 511) })
        {
            CheckWire(Attr(Http("GET", route, 200), 9, "http.route") == route);
            child.SetTag("http.route", route);
            CheckWire(Attr(Field(wire.Trace(child), 1, 2, 2), 9, "http.route") == route);
        }
        var first = Http("GET", "/parallel", 200);
        var snapshots = new System.Collections.Concurrent.ConcurrentBag<byte[]>();
        Parallel.For(0, 16, _ => snapshots.Add(Http("GET", "/parallel", 200)));
        long end = BitConverter.ToInt64(Field(first, 3));
        int count = 1;
        foreach (var snapshot in snapshots.OrderBy(p => BitConverter.ToInt64(Field(p, 4))))
        {
            count++;
            CheckWire(Field(first, 2).SequenceEqual(Field(snapshot, 2)) &&
                BitConverter.ToInt64(Field(snapshot, 3)) > end &&
                BitConverter.ToInt64(Field(snapshot, 4)) == count &&
                BitConverter.ToInt64(Field(snapshot, 6), 4 * 8) == count &&
                Math.Abs(BitConverter.ToDouble(Field(snapshot, 5)) - .075 * count) < 1e-9);
            end = BitConverter.ToInt64(Field(snapshot, 3));
        }
        var failed = Http("GET", "/orders/{id}", 503);
        CheckWire(Attr(failed, 9, "http.route") == "/orders/{id}" && Attr(failed, 9, "error.type") == "503");
        var closed = Http("GET", "/", 0, "connection_closed");
        CheckWire(Attr(closed, 9, "error.type") == "connection_closed" &&
            !Encoding.UTF8.GetString(closed).Contains("http.response.status_code"));

        var bounded = new OtlpEncoder(new LazyObserveOptions { ServiceName = "test" }, s => s);
        for (int i = 0; i < 1024; i++)
            bounded.Http("GET", $"/v{i}", 200, TimeSpan.Zero, "https", null);
        try
        {
            bounded.Http("GET", "/overflow", 200, TimeSpan.Zero, "https", null);
            CheckWire(false);
        }
        catch (InvalidOperationException) { }
        var retained = bounded.Http("GET", "/v0", 200, TimeSpan.Zero, "https", null);
        CheckWire(BitConverter.ToInt64(Field(retained, 1, 2, 2, 9, 1, 4)) == 2);

        static void CheckWire(bool ok)
        {
            if (!ok) throw new InvalidDataException("OTLP wire mismatch");
        }

        static string Text(byte[] data) => Encoding.UTF8.GetString(data);
        static string? Attr(byte[] data, int field, string key) => Fields(data, field)
            .Where(pair => Text(Field(pair, 1)) == key).Select(pair => Text(Field(pair, 2, 1))).SingleOrDefault();
        static byte[] Field(byte[] data, params int[] path) =>
            path.Aggregate(data, (bytes, number) => Fields(bytes, number).Single());

        static IEnumerable<byte[]> Fields(byte[] data, int number)
        {
            using var reader = new BinaryReader(new MemoryStream(data));
            while (reader.BaseStream.Position < data.Length)
            {
                int tag = reader.Read7BitEncodedInt();
                var value = (tag & 7) switch
                {
                    0 => BitConverter.GetBytes(reader.Read7BitEncodedInt()),
                    1 => reader.ReadBytes(8),
                    2 => reader.ReadBytes(reader.Read7BitEncodedInt()),
                    5 => reader.ReadBytes(4),
                    _ => throw new InvalidDataException()
                };
                if (tag >> 3 == number) yield return value;
            }
        }
    }
}
