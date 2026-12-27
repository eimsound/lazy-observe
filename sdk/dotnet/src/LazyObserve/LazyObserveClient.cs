using System.Net.Http.Headers;
using System.Threading.Channels;

namespace LazyObserve;

public sealed partial class LazyObserveClient : IAsyncDisposable
{
    private sealed record Delivery(string Path, byte[] Body, string Mime)
    {
        public TaskCompletionSource Done { get; } = new(TaskCreationOptions.RunContinuationsAsynchronously);
    }

    private readonly Channel<Delivery> queue = Channel.CreateBounded<Delivery>(128);
    private readonly CancellationTokenSource shutdown = new();
    private readonly object gate = new();
    private readonly Destination? destination;
    private readonly Task worker = Task.CompletedTask;
    private Task tail = Task.CompletedTask;
    private volatile bool enabled;
    private long dropped;
    public bool IsEnabled => enabled;
    public long DroppedCount => Interlocked.Read(ref dropped);
    internal void RecordDrop() => Interlocked.Increment(ref dropped);
    internal LazyObserveOptions Options { get; }

    public LazyObserveClient(LazyObserveOptions options)
    {
        options ??= new();
        destination = Destination.Parse(options.Dsn);
        string? Clean(string? text) => string.IsNullOrWhiteSpace(text) || text.Length > 128
            ? null : Redact(text.Trim());
        Options = new()
        {
            Dsn = destination == null ? "" : options.Dsn,
            ServiceName = Clean(options.ServiceName) ?? Clean(destination?.Project) ?? "unknown_service",
            Release = Clean(options.Release),
            Environment = Clean(options.Environment),
            Errors = options.Errors,
            Logs = options.Logs,
            Metrics = options.Metrics,
            Traces = options.Traces
        };
        if (destination == null) return;
        enabled = true;
        if (ExecutionContext.IsFlowSuppressed()) worker = Task.Run(RunAsync);
        else using (ExecutionContext.SuppressFlow()) worker = Task.Run(RunAsync);
    }

    internal void EnqueueOtlp(string path, byte[] payload)
    {
        if (path is "/v1/logs" or "/v1/metrics" or "/v1/traces")
            Submit(new(path, payload, "application/x-protobuf"));
        else RecordDrop();
    }

    private void Submit(Delivery item)
    {
        lock (gate)
        {
            if (enabled && item.Body.Length is > 0 and <= 200_000 && queue.Writer.TryWrite(item))
                tail = item.Done.Task;
            else RecordDrop();
        }
    }

    public Task FlushAsync(CancellationToken cancellationToken = default)
    {
        lock (gate) return tail.WaitAsync(cancellationToken);
    }

    public ValueTask DisposeAsync()
    {
        lock (gate)
        {
            if (enabled)
            {
                enabled = false;
                shutdown.CancelAfter(TimeSpan.FromSeconds(3));
                queue.Writer.TryComplete();
            }
            return new(worker);
        }
    }

    private async Task RunAsync()
    {
        try
        {
            using var http = new HttpClient(new SocketsHttpHandler
            {
                AllowAutoRedirect = false,
                UseCookies = false,
                ActivityHeadersPropagator = null
            })
            {
                BaseAddress = new Uri(destination!.Endpoint),
                Timeout = TimeSpan.FromSeconds(3)
            };
            http.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Bearer", destination.Token);
            await foreach (var item in queue.Reader.ReadAllAsync())
            {
                try
                {
                    if (!await DeliverAsync(http, item, shutdown.Token)) RecordDrop();
                }
                catch (Exception) { RecordDrop(); }
                finally { item.Done.TrySetResult(); }
            }
        }
        catch (Exception)
        {
            lock (gate)
            {
                enabled = false;
                queue.Writer.TryComplete();
            }
            while (queue.Reader.TryRead(out var item))
            {
                RecordDrop();
                item.Done.TrySetResult();
            }
        }
        finally { shutdown.Dispose(); }
    }

    private static async Task<bool> DeliverAsync(HttpClient http, Delivery item, CancellationToken stop)
    {
        for (int attempt = 0; attempt < 3 && !stop.IsCancellationRequested; attempt++)
        {
            var delay = Random.Shared.Next(50, 101) << attempt;
            try
            {
                using var request = new HttpRequestMessage(HttpMethod.Post, item.Path)
                {
                    Content = new ByteArrayContent(item.Body)
                };
                request.Content.Headers.ContentType = new(item.Mime);
                using var response = await http.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, stop);
                if (response.IsSuccessStatusCode) return true;
                if ((int)response.StatusCode is not (408 or 429 or >= 500 and < 600)) return false;
                var hint = response.Headers.RetryAfter;
                var wait = hint?.Delta ?? hint?.Date - DateTimeOffset.UtcNow;
                if (wait.HasValue) delay = (int)Math.Clamp(wait.Value.TotalMilliseconds, delay, 30000);
            }
            catch (HttpRequestException) { }
            catch (OperationCanceledException) when (!stop.IsCancellationRequested) { }
            if (attempt < 2) await Task.Delay(delay, stop);
        }
        return false;
    }
}
