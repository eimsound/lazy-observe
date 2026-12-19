# Express example

From `sdk/node`, install dependencies and build `@lazy-observe/node` and the example first, then start the server:

```sh
mise exec -- pnpm install
mise exec -- pnpm build
LO_DSN=http://127.0.0.1:3100/p/default@TOKEN mise exec -- pnpm --filter lazy-observe-express-example start
```

The server listens on `127.0.0.1:3420` by default. Set `PORT` to override the port.

```sh
curl http://127.0.0.1:3420/
curl http://127.0.0.1:3420/error
```

Available routes:

- `/` returns `{ "ok": true }` and logs an info record.
- `/hello/:name` returns `{ "hello": "<name>" }`.
- `/error` throws an unhandled route error captured by `lo.expressError()`.
- `/performance/fast`, `/performance/slow`, and `/performance/error` simulate fast, slow, and 503 workloads (override latency with `?delay_ms=<1-1000>`).
- `/llm` calls `${LO_LLM_URL:-http://127.0.0.1:3430}/v1/chat/completions` through `lo.wrapLLMFetch()` (pass `?stream=1` for streaming).
