namespace LazyObserve;

public abstract class LazyObserveApp : global::Fuju.App, IAsyncDisposable
{
    protected LazyObserveApp(LazyObserveOptions options) => Observe = new(options);

    protected LazyObserveClient Observe { get; }

    protected override void OnUnhandledException(Exception exception)
    {
        Observe.CaptureException(exception);
        base.OnUnhandledException(exception);
    }

    public ValueTask DisposeAsync() => Observe.DisposeAsync();
}
