# @lazy-observe/node

Explicit Express middleware, Pino and Winston logging, error events, LLM tracing, continuous profiling, and runtime metrics for lazy-observe. Requires Node.js `>=22.15`. Importing the package has no side effects. Call `init()` and install each integration explicitly.

```sh
pnpm add @lazy-observe/node
```

```ts
import { init } from "@lazy-observe/node";

const lo = init({ dsn: "http://host:3100/p/myapp@token" });
app.use(lo.express());
const logger = lo.pino();
app.use(lo.expressError());
```

Custom errors and profiles use configurable bounded queues. `reportError()` does
not await the network, and `shutdown({timeoutMs})` drains queued telemetry or
rejects with the latest export failure (or an `AggregateError` if multiple
exporters fail) within the caller's budget.

For the full configuration and API reference, see the [Node SDK README](https://github.com/eimsound/lazy-observe/blob/main/sdk/node/README.md), the [Node SDK documentation](https://eimsound.github.io/lazy-observe/sdk/node/), and the [version compatibility matrix](https://github.com/eimsound/lazy-observe/blob/main/docs/version-matrix.md).
