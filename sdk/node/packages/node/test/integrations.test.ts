import { EventEmitter } from "node:events";
import type { Server } from "node:http";
import type { AddressInfo } from "node:net";
import { AsyncLocalStorageContextManager } from "@opentelemetry/context-async-hooks";
import { InMemorySpanExporter, SimpleSpanProcessor, TracerProvider } from "@opentelemetry/sdk-trace";
import express from "express";
import { afterEach, describe, expect, it, vi } from "vitest";
import winston from "winston";
import { createExpressMiddleware, init, parseWinstonLevel, resolveExpressRoute } from "../src/sdk.js";

function createExpressSpanHarness() {
  const spanExporter = new InMemorySpanExporter();
  const tracerProvider = new TracerProvider({
    spanProcessors: [new SimpleSpanProcessor({ exporter: spanExporter })],
  });
  const contextManager = new AsyncLocalStorageContextManager().enable();
  const middleware = createExpressMiddleware({
    tracer: tracerProvider.getTracer("@lazy-observe/node"),
    contextManager,
  });
  return {
    spanExporter,
    middleware,
    async dispose() {
      await tracerProvider.shutdown();
      contextManager.disable();
    },
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("Node SDK integrations & unhandled errors", () => {
  it("captureUnhandledErrors does not suppress Node unhandledRejection semantics and flushes uncaughtExceptionMonitor immediately", async () => {
    const beforeReject = process.listenerCount("unhandledRejection");
    const beforeMonitor = process.listenerCount("uncaughtExceptionMonitor");

    const fetcher = vi.fn(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetcher);

    const sdk = init({
      dsn: "https://observe.example/p/unhandled@lo_tok",
      metrics: false,
      logs: false,
      traces: false,
      profiling: false,
      captureUnhandledErrors: true,
    });

    expect(process.listenerCount("unhandledRejection")).toBe(beforeReject);
    expect(process.listenerCount("uncaughtExceptionMonitor")).toBe(beforeMonitor + 1);

    const listeners = process.listeners("uncaughtExceptionMonitor");
    const installed = listeners[listeners.length - 1] as (err: Error, origin: string) => void;
    installed(new Error("fatal crash"), "uncaughtException");

    // Must invoke fetch synchronously/immediately without waiting for the 100ms flush timer.
    expect(fetcher).toHaveBeenCalledTimes(1);

    await sdk.shutdown({ timeoutMs: 500 });
    expect(process.listenerCount("uncaughtExceptionMonitor")).toBe(beforeMonitor);
  });

  it("expressError strips query string from URL and always calls next(error) even with malformed file:// stack", async () => {
    const fetcher = vi.fn(async (_input: string | URL | Request, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetcher);

    const sdk = init({
      dsn: "https://observe.example/p/express-err@lo_tok",
      metrics: false,
      logs: false,
      traces: false,
      profiling: false,
    });

    const err = new Error("business failure");
    err.stack = "Error: business failure\n    at broken (file:///srv/app/%ZZ/bad.js:12:3)";

    const req = {
      protocol: "https",
      hostname: "api.example",
      originalUrl: "/checkout/pay?token=secret_query_val&card=4111",
      url: "/checkout/pay?token=secret_query_val",
      get: (header: string) => (header.toLowerCase() === "host" ? "api.example" : undefined),
    } as unknown as express.Request;
    const res = new EventEmitter() as unknown as express.Response;
    const next = vi.fn();

    sdk.expressError()(err, req, res, next);
    expect(next).toHaveBeenCalledTimes(1);
    expect(next).toHaveBeenCalledWith(err);

    await sdk.shutdown({ timeoutMs: 500 });
    expect(fetcher).toHaveBeenCalledTimes(1);
    const body = JSON.parse(String((fetcher.mock.calls[0]?.[1] as RequestInit | undefined)?.body)) as {
      events: Array<{ url?: string }>;
    };
    expect(body.events[0]?.url).toBe("https://api.example/checkout/pay");
    expect(body.events[0]?.url).not.toContain("secret_query_val");
  });

  it("express combines req.baseUrl + req.route.path and returns undefined for unmatched 404 routes", async () => {
    const sdk = init({
      dsn: "https://observe.example/p/express-routes@lo_tok",
      metrics: false,
      logs: false,
      traces: false,
      profiling: false,
    });
    const app = express();
    app.use(sdk.express());

    const router = express.Router();
    const observedRoutes: Array<string | undefined> = [];
    router.get("/users/:id", (req, res) => {
      observedRoutes.push(resolveExpressRoute(req));
      res.json({ id: req.params.id });
    });
    app.use("/api/v1", router);
    app.use((req, res) => {
      observedRoutes.push(resolveExpressRoute(req));
      res.status(404).end();
    });

    const server = await new Promise<import("node:http").Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    const port = (server.address() as import("node:net").AddressInfo).port;
    try {
      const okRes = await fetch(`http://127.0.0.1:${port}/api/v1/users/42`);
      expect(okRes.status).toBe(200);

      const notFoundRes = await fetch(`http://127.0.0.1:${port}/unmatched/secret-id-999`);
      expect(notFoundRes.status).toBe(404);
      expect(observedRoutes).toEqual(["/api/v1/users/:id", undefined]);
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await sdk.shutdown({ timeoutMs: 500 });
    }
  });

  it("pino preserves Error objects and works with teeToStdout: false; winston handles ANSI colorized levels, circular objects and BigInt", async () => {
    const stdoutSpy = vi.spyOn(process.stdout, "write").mockImplementation(() => true);
    const sdk = init({
      dsn: "https://observe.example/p/loggers@lo_tok",
      metrics: false,
      logs: false,
      traces: false,
      profiling: false,
      teeToStdout: false,
    });

    // Pino with teeToStdout: false (must not open /dev/null) and direct Error logging
    const capturedPinoArgs: unknown[][] = [];
    const logger = sdk.pino({
      level: "info",
      hooks: {
        logMethod(args, method) {
          capturedPinoArgs.push(args);
          method.apply(this, args);
        },
      },
    });
    const boom = new Error("pino boom");
    expect(() => logger.error(boom, "request failed")).not.toThrow();
    expect(capturedPinoArgs).toHaveLength(1);
    const firstArg = capturedPinoArgs[0]?.[0] as { err?: Error } | undefined;
    expect(firstArg?.err).toBe(boom);
    expect(firstArg?.err?.message).toBe("pino boom");

    // Winston colorized level parsing
    expect(parseWinstonLevel({ level: "\u001b[31merror\u001b[39m" })).toBe(50);
    expect(parseWinstonLevel({ level: "\u001b[33mwarn\u001b[39m" })).toBe(40);
    expect(parseWinstonLevel({ [Symbol.for("level")]: "error", level: "\u001b[31merror\u001b[39m" })).toBe(50);

    // Winston with teeToStdout: true, ANSI colorized level, circular object, and BigInt
    const sdkStdout = init({
      dsn: "https://observe.example/p/loggers-winston@lo_tok",
      metrics: false,
      logs: false,
      traces: false,
      profiling: false,
      teeToStdout: true,
    });
    const transport = sdkStdout.winston();
    const circular: Record<string, unknown> = {
      level: "\u001b[31merror\u001b[39m",
      message: "winston boom",
      big: 42n,
    };
    circular.self = circular;

    let done = false;
    expect(() => transport.log!(circular, () => { done = true; })).not.toThrow();
    expect(done).toBe(true);
    const written = stdoutSpy.mock.calls.map(([chunk]) => String(chunk)).join("");
    expect(written).toContain("winston boom");
    expect(written).toContain("[Circular]");
    expect(written).toContain("42");

    await sdk.shutdown({ timeoutMs: 500 });
    await sdkStdout.shutdown({ timeoutMs: 500 });
  });

  it("winston does not mutate frozen or shared caller info objects and degrades silently on stdout errors; error export drains response body", async () => {
    let bodyCanceled = false;
    const fetcher = vi.fn(async () => {
      const stream = new ReadableStream<Uint8Array>({
        start(controller) {
          controller.enqueue(new TextEncoder().encode('{"accepted":1}'));
        },
        cancel() {
          bodyCanceled = true;
        },
      });
      return new Response(stream, { status: 200 });
    });
    vi.stubGlobal("fetch", fetcher);

    const sdk = init({
      dsn: "https://observe.example/p/winston-safe@lo_tok",
      serviceName: "checkout-svc",
      metrics: false,
      logs: false,
      traces: false,
      profiling: false,
      teeToStdout: true,
    });

    const stdoutSpy = vi.spyOn(process.stdout, "write").mockImplementation(() => {
      throw new Error("EPIPE broken pipe");
    });

    const transport = sdk.winston();
    const frozenInfo = Object.freeze({
      level: "info",
      message: "immutable log entry",
    });

    let callbackCalled = false;
    expect(() =>
      transport.log!(frozenInfo as unknown as Record<string, unknown>, () => {
        callbackCalled = true;
      }),
    ).not.toThrow();
    expect(callbackCalled).toBe(true);
    expect("service.name" in frozenInfo).toBe(false);
    expect("trace_id" in frozenInfo).toBe(false);
    stdoutSpy.mockRestore();

    await sdk.reportError(new Error("drain body check"));
    await sdk.shutdown({ timeoutMs: 500 });
    expect(fetcher).toHaveBeenCalledTimes(1);
    expect(bodyCanceled).toBe(true);
  });

  it("winston keeps the message of a bare Error and overrides correlation fields", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(null, { status: 204 })));
    const sdk = init({
      dsn: "https://observe.example/p/winston-error@lo_tok",
      serviceName: "checkout-svc",
      metrics: false,
      logs: false,
      traces: false,
      profiling: false,
      teeToStdout: true,
    });
    const lines: string[] = [];
    const stdoutSpy = vi.spyOn(process.stdout, "write").mockImplementation((chunk) => {
      lines.push(String(chunk));
      return true;
    });
    const logger = winston.createLogger({ transports: [sdk.winston()] });
    logger.error(new Error("payment declined"));
    logger.info("plain", { "service.name": "spoofed" });
    stdoutSpy.mockRestore();

    const records = lines.map((line) => JSON.parse(line) as Record<string, unknown>);
    expect(records).toHaveLength(2);
    expect(records[0]).toMatchObject({ level: "error", message: "payment declined", "service.name": "checkout-svc" });
    expect(String(records[0]!.stack)).toContain("payment declined");
    expect(records[1]).toMatchObject({ message: "plain", "service.name": "checkout-svc" });
    await sdk.shutdown({ timeoutMs: 500 });
  });

  it("preserves final app route when an inner router runs with new Proxy(req, {})", async () => {
    const harness1 = createExpressSpanHarness();
    const app1 = express();
    app1.use(harness1.middleware);
    app1.get("/:first/:x", (_req, _res, next) => next());
    const inner1 = express.Router();
    inner1.get("/r/:mid", (_req, _res, next) => next());
    app1.use((req, res, next) => {
      inner1(new Proxy(req, {}), res, next);
    });
    app1.get("/r/:real", (req, res) => {
      res.json({ routePath: (req.route as { path?: unknown } | undefined)?.path });
    });

    const server1 = await new Promise<Server>((resolve) => {
      const s = app1.listen(0, "127.0.0.1", () => resolve(s));
    });
    const port1 = (server1.address() as AddressInfo).port;
    try {
      const res1 = await fetch(`http://127.0.0.1:${port1}/r/2`);
      expect(res1.status).toBe(200);
      expect(await res1.json()).toEqual({ routePath: "/r/:real" });

      const spans1 = harness1.spanExporter.getFinishedSpans();
      expect(spans1).toHaveLength(1);
      expect(spans1[0]!.name).toBe("GET /r/:real");
      expect(spans1[0]!.attributes["http.route"]).toBe("/r/:real");
    } finally {
      await new Promise<void>((resolve) => server1.close(() => resolve()));
      await harness1.dispose();
    }
  });

  it("preserves final mounted router route when an inner router runs with new Proxy(req, {})", async () => {
    const harness2 = createExpressSpanHarness();
    const app2 = express();
    app2.use(harness2.middleware);
    app2.get("/:first/:x/:y", (_req, _res, next) => next());
    const inner2 = express.Router();
    inner2.get("/r/:mid/:z", (_req, _res, next) => next());
    app2.use((req, res, next) => {
      inner2(new Proxy(req, {}), res, next);
    });
    const finalRouter = express.Router();
    finalRouter.get("/:real", (req, res) => {
      res.json({ routePath: (req.route as { path?: unknown } | undefined)?.path });
    });
    app2.use("/r/:m", finalRouter);

    const server2 = await new Promise<Server>((resolve) => {
      const s = app2.listen(0, "127.0.0.1", () => resolve(s));
    });
    const port2 = (server2.address() as AddressInfo).port;
    try {
      const res2 = await fetch(`http://127.0.0.1:${port2}/r/2/leaf`);
      expect(res2.status).toBe(200);
      expect(await res2.json()).toEqual({ routePath: "/:real" });

      const spans2 = harness2.spanExporter.getFinishedSpans();
      expect(spans2).toHaveLength(1);
      expect(spans2[0]!.name).toBe("GET /r/:m/:real");
      expect(spans2[0]!.attributes["http.route"]).toBe("/r/:m/:real");
    } finally {
      await new Promise<void>((resolve) => server2.close(() => resolve()));
      await harness2.dispose();
    }
  });

  it("omits http.route when a proxied router calls next(err) after matching /l/:id under /in/:z", async () => {
    const harness3a = createExpressSpanHarness();
    const app3a = express();
    app3a.use(harness3a.middleware);
    const proxied3a = express.Router();
    const leaf3a = express.Router();
    leaf3a.get("/l/:id", (_req, _res, next) => {
      next(new Error("proxied boom"));
    });
    proxied3a.use("/in/:z", leaf3a);
    app3a.use((req, res, next) => {
      proxied3a(new Proxy(req, {}), res, next);
    });
    app3a.use(((
      err: Error,
      _req: express.Request,
      res: express.Response,
      _next: express.NextFunction,
    ) => {
      res.status(500).json({ error: err.message });
    }) as express.ErrorRequestHandler);

    const server3a = await new Promise<Server>((resolve) => {
      const s = app3a.listen(0, "127.0.0.1", () => resolve(s));
    });
    const port3a = (server3a.address() as AddressInfo).port;
    try {
      const res3a = await fetch(`http://127.0.0.1:${port3a}/in/1/l/2`);
      expect(res3a.status).toBe(500);
      expect(await res3a.json()).toEqual({ error: "proxied boom" });

      const spans3a = harness3a.spanExporter.getFinishedSpans();
      expect(spans3a).toHaveLength(1);
      expect(spans3a[0]!.name).toBe("GET");
      expect(Object.hasOwn(spans3a[0]!.attributes, "http.route")).toBe(false);
    } finally {
      await new Promise<void>((resolve) => server3a.close(() => resolve()));
      await harness3a.dispose();
    }
  });

  it("omits http.route when a proxied router falls through to 404 after matching /l/:id under /in/:z", async () => {
    const harness3b = createExpressSpanHarness();
    const app3b = express();
    app3b.use(harness3b.middleware);
    const proxied3b = express.Router();
    const leaf3b = express.Router();
    leaf3b.get("/l/:id", (_req, _res, next) => {
      next();
    });
    proxied3b.use("/in/:z", leaf3b);
    app3b.use((req, res, next) => {
      proxied3b(new Proxy(req, {}), res, next);
    });

    const server3b = await new Promise<Server>((resolve) => {
      const s = app3b.listen(0, "127.0.0.1", () => resolve(s));
    });
    const port3b = (server3b.address() as AddressInfo).port;
    try {
      const res3b = await fetch(`http://127.0.0.1:${port3b}/in/1/l/2`);
      expect(res3b.status).toBe(404);
      await res3b.text();

      const spans3b = harness3b.spanExporter.getFinishedSpans();
      expect(spans3b).toHaveLength(1);
      expect(spans3b[0]!.name).toBe("GET");
      expect(Object.hasOwn(spans3b[0]!.attributes, "http.route")).toBe(false);
    } finally {
      await new Promise<void>((resolve) => server3b.close(() => resolve()));
      await harness3b.dispose();
    }
  });
});
