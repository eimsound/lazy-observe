# React example

Build the `sdk/browser` workspace first (see [sdk/browser/README.md](../../README.md) or run `mise run sdk-browser` from the repository root). Start the Go Fiber example on `http://127.0.0.1:3320`, then run the React development server with its journey target:

```sh
LO_E2E_JOURNEY_TARGET=http://127.0.0.1:3320 mise exec -- pnpm dev
```

Add `?dsn=http://127.0.0.1:3100/p/default@YOUR_TOKEN` to the React URL. The page exposes these controls:

- **Payment secret** input demonstrates `rrweb` input masking and URL query stripping when passed to `/journey-api/performance/error`.
- **Run error journey** crosses the `/journey-api` development proxy to the Go Fiber `/performance/error` route inside `client.startSpan()`, producing linked browser and server traces.
- **Capture outside scope** captures an error outside any active span to verify that completed trace context is not reused.
- **Crash render** triggers an unhandled render error caught by `ErrorBoundary`. `useRouteTracking` records the normalized route for Web Vitals and replay metadata.
