using System.Diagnostics;
using Microsoft.AspNetCore.Builder;
using Microsoft.AspNetCore.Http;
using Microsoft.AspNetCore.Routing;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.Hosting;

namespace LazyObserve;

public static class LazyObserveExtensions
{
    public static IServiceCollection AddLazyObserve(this IServiceCollection services, LazyObserveOptions options)
    {
        services.AddSingleton(options);
        services.AddSingleton(_ => new LazyObserveClient(options));
        services.AddHostedService<Shutdown>();
        return services;
    }

    private sealed class Shutdown(LazyObserveClient client) : IHostedService
    {
        public Task StartAsync(CancellationToken cancellationToken) => Task.CompletedTask;

        public async Task StopAsync(CancellationToken cancellationToken)
        {
            try { await client.FlushAsync(cancellationToken).ConfigureAwait(false); }
            catch (Exception) { /* Delivery is best effort during host shutdown. */ }
        }
    }

    /// <summary>Install after routing and inside the application's exception handler.</summary>
    public static IApplicationBuilder UseLazyObserve(this IApplicationBuilder app)
    {
        var client = app.ApplicationServices.GetRequiredService<LazyObserveClient>();
        var options = app.ApplicationServices.GetRequiredService<LazyObserveOptions>();
        if (!client.IsEnabled || !(options.Errors || options.Metrics || options.Traces)) return app;

        return app.Use(next => async context =>
        {
            // A collector served by this pipeline must never generate more exports.
            if (HttpMethods.IsPost(context.Request.Method) &&
                IsExport(context.Request.PathBase.Add(context.Request.Path)))
            {
                await next(context);
                return;
            }

            var start = Stopwatch.GetTimestamp();
            var activity = options.Traces || options.Errors ? StartRequest(context) : null;
            string? error = null;
            try
            {
                await next(context);
            }
            catch (Exception ex)
            {
                error = ex.GetType().FullName;
                if (options.Errors)
                {
                    try { client.CaptureException(ex, activity); }
                    catch (Exception) { /* Preserve the original exception. */ }
                }
                throw;
            }
            finally
            {
                activity?.Stop();
                try { ScheduleCompletion(context, client, options, activity, error, start); }
                catch (Exception) { /* Telemetry must not change the request outcome. */ }
            }
        });
    }

    private static bool IsExport(PathString path)
    {
        var value = path.Value.AsSpan().TrimEnd('/');
        return value.Equals("/api/events/errors", StringComparison.OrdinalIgnoreCase)
            || value.Equals("/v1/traces", StringComparison.OrdinalIgnoreCase)
            || value.Equals("/v1/logs", StringComparison.OrdinalIgnoreCase)
            || value.Equals("/v1/metrics", StringComparison.OrdinalIgnoreCase);
    }

    private static Activity StartRequest(HttpContext context)
    {
        // Own the span so we never stop or export tags from the host activity.
        var activity = new Activity("HTTP").SetIdFormat(ActivityIdFormat.W3C);
        if (Activity.Current?.IdFormat != ActivityIdFormat.W3C &&
            context.Request.Headers.TraceParent is { Count: 1 } values &&
            values[0] is { Length: 55 } parent && ActivityContext.TryParse(parent, null, out var parsed))
            activity.SetParentId(parsed.TraceId, parsed.SpanId, parsed.TraceFlags);
        activity.SetCustomProperty("LazyObserve.Server", true);
        return activity.Start();
    }

    private static void ScheduleCompletion(HttpContext context, LazyObserveClient client, LazyObserveOptions options,
        Activity? activity, string? error, long start)
    {
        var method = context.Request.Method switch
        {
            "GET" or "POST" or "PUT" or "DELETE" or "PATCH" or "OPTIONS" or "HEAD" or "TRACE" or "CONNECT"
                => context.Request.Method,
            _ => "_OTHER"
        };
        var template = (context.GetEndpoint() as RouteEndpoint)?.RoutePattern.RawText;
        var route = template is { Length: <= 511 } ? "/" + template.TrimStart('/') : null;
        var scheme = context.Request.IsHttps ? "https" : "http";
        // Snapshot routing before an outer exception handler can replace the endpoint.
        // Abort callbacks may run concurrently and must never touch HttpContext.
        int finished = 0;
        var abort = context.RequestAborted.Register(() => Finish(0));
        context.Response.OnCompleted(() =>
        {
            abort.Dispose();
            Finish(context.Response.StatusCode);
            return Task.CompletedTask;
        });

        void Finish(int status)
        {
            if (Interlocked.Exchange(ref finished, 1) != 0) return;
            try
            {
                var elapsed = Stopwatch.GetElapsedTime(start);
                if (options.Traces && activity != null)
                {
                    activity.SetEndTime(activity.StartTimeUtc + elapsed);
                    activity.DisplayName = route == null ? method : $"{method} {route}";
                    activity.SetTag("http.request.method", method);
                    if (status != 0) activity.SetTag("http.response.status_code", status);
                    activity.SetTag("url.scheme", scheme);
                    if (route != null) activity.SetTag("http.route", route);
                    if (error != null) activity.SetTag("error.type", error);
                    if (error != null || status == 0 || status >= 500) activity.SetStatus(ActivityStatusCode.Error);
                    client.RecordActivity(activity);
                }
                if (options.Metrics)
                    client.RecordHttpRequest(method, route, status, elapsed, scheme, status == 0 ? "connection_closed" : error);
            }
            catch (Exception) { /* Best effort, including during cancellation. */ }
        }
    }
}
