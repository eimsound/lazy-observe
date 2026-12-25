import { readFileSync } from "node:fs";
import type { Server } from "node:http";
import net from "node:net";
import type { AddressInfo } from "node:net";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { AsyncLocalStorageContextManager } from "@opentelemetry/context-async-hooks";
import {
  AggregationTemporality,
  DataPointType,
  InMemoryMetricExporter,
  MeterProvider,
  PeriodicExportingMetricReader,
} from "@opentelemetry/sdk-metrics";
import { InMemorySpanExporter, SimpleSpanProcessor, TracerProvider } from "@opentelemetry/sdk-trace";
import express from "express";
import { describe, expect, it } from "vitest";
import {
  createExpressMiddleware,
  installExpressRouteTracking,
  KNOWN_HTTP_METHODS,
  normalizeHTTPMethod,
  resolveExpressRoute,
} from "../src/sdk.js";

interface MountedRouteSpec {
  fiber_prefix: string;
  fiber_path: string;
  express_prefix: string;
  express_path: string;
  django_prefix: string;
  django_path: string;
}

interface RouteContractCase {
  name: string;
  method: string;
  request_path: string;
  matched: boolean;
  mounted?: MountedRouteSpec;
  route: string | null;
  framework_routes: Record<string, string | null>;
  framework_behavior?: Record<string, string>;
  expect: {
    http_method: string;
    http_method_original: string | null;
    has_http_route: boolean;
    http_route: string | null;
    span_name: string;
    gateway_method: string;
    gateway_route: string | null;
    gateway_unmatched: boolean;
  };
}

interface RouteContract {
  version: number;
  known_methods: string[];
  attributes: {
    http_route: string;
    http_method: string;
    http_method_original: string;
    http_status_code: string;
    url_scheme: string;
    error_type: string;
  };
  metrics: {
    duration: string;
    active_requests: string;
    allowed: string[];
  };
  metric_cases: Array<{
    name: string;
    trust_proxy: boolean;
    forwarded_proto: string;
    path: string;
    raise?: boolean;
    status: number;
    url_scheme: string;
    error_type: string | null;
  }>;
  cases: RouteContractCase[];
}

const FIXTURE_PATH = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "../../../../testdata/http/route_contract.json",
);
const CONTRACT = JSON.parse(readFileSync(FIXTURE_PATH, "utf8")) as RouteContract;

async function sendRawHttpRequest(port: number, method: string, requestPath: string): Promise<number> {
  return new Promise((resolve, reject) => {
    const socket = net.connect(port, "127.0.0.1", () => {
      socket.write(`${method} ${requestPath} HTTP/1.1\r\nHost: 127.0.0.1:${port}\r\nConnection: close\r\n\r\n`);
    });
    let raw = "";
    socket.on("data", (chunk) => {
      raw += chunk.toString("utf8");
    });
    socket.on("error", reject);
    socket.on("end", () => {
      const statusLine = raw.split("\r\n")[0] ?? "";
      const match = /^HTTP\/\d\.\d\s+(\d{3})/.exec(statusLine);
      resolve(match ? Number(match[1]) : 0);
    });
  });
}

function createHarness() {
  const spanExporter = new InMemorySpanExporter();
  const tracerProvider = new TracerProvider({
    spanProcessors: [new SimpleSpanProcessor({ exporter: spanExporter })],
  });
  const metricExporter = new InMemoryMetricExporter(AggregationTemporality.CUMULATIVE);
  const metricReader = new PeriodicExportingMetricReader({
    exporter: metricExporter,
    exportIntervalMillis: 60_000,
  });
  const meterProvider = new MeterProvider({ readers: [metricReader] });
  const contextManager = new AsyncLocalStorageContextManager().enable();

  const middleware = createExpressMiddleware({
    tracer: tracerProvider.getTracer("@lazy-observe/node"),
    meter: meterProvider.getMeter("@lazy-observe/node/express"),
    contextManager,
  });

  return {
    spanExporter,
    tracerProvider,
    metricExporter,
    meterProvider,
    contextManager,
    middleware,
    async collectMetrics() {
      await meterProvider.forceFlush();
      return metricExporter.getMetrics()
        .flatMap((resource) => resource.scopeMetrics)
        .flatMap((scope) => scope.metrics);
    },
    async dispose() {
      contextManager.disable();
      await meterProvider.shutdown();
      await tracerProvider.shutdown();
    },
  };
}

describe("Express shared HTTP route contract", () => {
  it("normalizes every fixture known_methods entry verbatim and matches the fixture set exactly", () => {
    expect(CONTRACT.known_methods.length).toBeGreaterThan(0);
    for (const method of CONTRACT.known_methods) {
      const normalized = normalizeHTTPMethod(method);
      expect(normalized.method, method).toBe(method);
      expect(normalized.method, method).not.toBe("_OTHER");
      expect(normalized.spanMethod, method).toBe(method);
      expect(normalized.original, method).toBeUndefined();
    }
    expect([...KNOWN_HTTP_METHODS].sort()).toEqual([...CONTRACT.known_methods].sort());
    for (const unknown of ["PROPFIND", "FOO123"]) {
      expect(normalizeHTTPMethod(unknown)).toEqual({
        method: "_OTHER",
        spanMethod: "HTTP",
        original: unknown,
      });
    }
  });

  it.each(CONTRACT.metric_cases)("HTTP metrics for $name", async (tc) => {
    expect(CONTRACT.version).toBe(3);
    const harness = createHarness();
    const app = express();
    app.set("env", "test");
    app.set("trust proxy", tc.trust_proxy ? "loopback" : false);
    app.use(harness.middleware);
    app.get("/", (_req, res) => {
      if (tc.raise) throw new Error("dynamic failure /orders/42");
      res.sendStatus(tc.status);
    });
    const server = await new Promise<Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    try {
      const { port } = server.address() as AddressInfo;
      const response = await fetch(`http://127.0.0.1:${port}${tc.path}`, {
        headers: { "X-Forwarded-Proto": tc.forwarded_proto },
        redirect: "manual",
      });
      expect(response.status).toBe(tc.status);
      await response.arrayBuffer();
      const metrics = await harness.collectMetrics();
      const keys = CONTRACT.attributes;
      const active = { [keys.http_method]: "GET", [keys.url_scheme]: tc.url_scheme };
      const duration = {
        ...active,
        [keys.http_status_code]: tc.status,
        ...(tc.path === "/" ? { [keys.http_route]: "/" } : {}),
        ...(tc.error_type !== null ? { [keys.error_type]: tc.error_type } : {}),
      };
      const points = (name: string) => metrics.find((m) => m.descriptor.name === name)?.dataPoints;
      const counter = points(CONTRACT.metrics.active_requests);
      const histogram = points(CONTRACT.metrics.duration);
      expect(counter).toHaveLength(1);
      expect(counter?.[0]?.attributes).toEqual(active);
      expect(counter?.[0]?.value).toBe(0);
      expect(histogram).toHaveLength(1);
      expect(histogram?.[0]?.attributes).toEqual(duration);
      expect(histogram?.[0]?.value).toMatchObject({ count: 1 });
      const [span] = harness.spanExporter.getFinishedSpans();
      expect(span?.attributes[keys.url_scheme]).toBe(tc.url_scheme);
      expect(span?.attributes[keys.error_type]).toBe(tc.error_type ?? undefined);
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await harness.dispose();
    }
  });

  it("HTTP metrics omit unsent status when the connection closes before headers", async () => {
    const harness = createHarness();
    const app = express();
    app.use(harness.middleware);
    const closed = new Promise<void>((resolve) => {
      app.get("/", (_req, res) => {
        res.once("close", resolve);
        res.destroy();
      });
    });
    const server = await new Promise<Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    try {
      const { port } = server.address() as AddressInfo;
      expect(await sendRawHttpRequest(port, "GET", "/")).toBe(0);
      await closed;
      const metrics = await harness.collectMetrics();
      const duration = metrics.find((m) => m.descriptor.name === CONTRACT.metrics.duration);
      const active = metrics.find((m) => m.descriptor.name === CONTRACT.metrics.active_requests);
      expect(active?.dataPoints[0]?.value).toBe(0);
      for (const attrs of [duration?.dataPoints[0]?.attributes, harness.spanExporter.getFinishedSpans()[0]?.attributes]) {
        expect(attrs?.["error.type"]).toBe("connection_closed");
        expect(attrs).not.toHaveProperty(["http.response.status_code"]);
      }
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await harness.dispose();
    }
  });

  it("matches sdk/testdata/http/route_contract.json for spans, metrics, mounted routers, and unknown methods", async () => {
    const harness = createHarness();
    const app = express();
    app.use(harness.middleware);

    const registeredDirect = new Set<string>();
    const mountedRouters = new Map<string, { router: express.Router; routes: Set<string> }>();

    for (const tc of CONTRACT.cases) {
      if (!tc.matched) continue;
      const method = tc.method.toLowerCase() as "get" | "post" | "put" | "patch" | "delete";
      if (tc.mounted) {
        const prefix = tc.mounted.express_prefix;
        let entry = mountedRouters.get(prefix);
        if (!entry) {
          entry = { router: express.Router(), routes: new Set() };
          mountedRouters.set(prefix, entry);
        }
        const routeKey = `${method}|${tc.mounted.express_path}`;
        if (!entry.routes.has(routeKey)) {
          entry.routes.add(routeKey);
          entry.router[method](tc.mounted.express_path, (_req, res) => {
            res.status(200).json({ ok: true });
          });
        }
      } else {
        const route = tc.framework_routes.express;
        if (!route) throw new Error(`case ${tc.name} missing express route`);
        const routeKey = `${method}|${route}`;
        if (!registeredDirect.has(routeKey)) {
          registeredDirect.add(routeKey);
          app[method](route, (_req, res) => {
            res.status(200).json({ ok: true });
          });
        }
      }
    }
    for (const [prefix, { router }] of mountedRouters) {
      app.use(prefix, router);
    }

    const server = await new Promise<Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    const { port } = server.address() as AddressInfo;

    try {
      const middlewareCases: RouteContractCase[] = [];
      for (const tc of CONTRACT.cases) {
        const behavior = tc.framework_behavior?.express;
        if (behavior === "rejected_before_middleware") {
          const status = await sendRawHttpRequest(port, tc.method, tc.request_path);
          expect(status).toBe(400);
          continue;
        }
        middlewareCases.push(tc);
        const status = await sendRawHttpRequest(port, tc.method, tc.request_path);
        expect(status).toBe(tc.matched ? 200 : 404);
      }

      // Exercise additional unmatched paths to verify low-cardinality aggregation without http.route.
      const extraUnmatchedPaths = ["/missing/222", "/missing/333"];
      for (const extraPath of extraUnmatchedPaths) {
        const res = await fetch(`http://127.0.0.1:${port}${extraPath}`);
        expect(res.status).toBe(404);
        await res.arrayBuffer();
      }

      await harness.meterProvider.forceFlush();

      const spans = harness.spanExporter.getFinishedSpans();
      expect(spans).toHaveLength(middlewareCases.length + extraUnmatchedPaths.length);

      const routeAttr = CONTRACT.attributes.http_route;
      const methodAttr = CONTRACT.attributes.http_method;
      const methodOrigAttr = CONTRACT.attributes.http_method_original;

      for (let i = 0; i < middlewareCases.length; i++) {
        const tc = middlewareCases[i]!;
        const span = spans[i]!;
        expect(span.name).toBe(tc.expect.span_name);
        expect(span.attributes[methodAttr]).toBe(tc.expect.http_method);
        if (tc.expect.http_method_original !== null) {
          expect(span.attributes[methodOrigAttr]).toBe(tc.expect.http_method_original);
        } else {
          expect(Object.hasOwn(span.attributes, methodOrigAttr)).toBe(false);
        }
        if (tc.expect.has_http_route) {
          expect(Object.hasOwn(span.attributes, routeAttr)).toBe(true);
          expect(span.attributes[routeAttr]).toBe(tc.framework_routes.express);
        } else {
          expect(Object.hasOwn(span.attributes, routeAttr)).toBe(false);
          expect(span.name).not.toContain(tc.request_path);
        }
      }

      const exportedMetrics = harness.metricExporter
        .getMetrics()
        .flatMap((resource) => resource.scopeMetrics)
        .flatMap((scope) => scope.metrics);

      const metricNames = [...new Set(exportedMetrics.map((m) => m.descriptor.name))].sort();
      expect(metricNames).toEqual([...CONTRACT.metrics.allowed].sort());

      const durationMetric = exportedMetrics.find(
        (m) => m.descriptor.name === CONTRACT.metrics.duration,
      );
      expect(durationMetric?.dataPointType).toBe(DataPointType.HISTOGRAM);
      if (!durationMetric || durationMetric.dataPointType !== DataPointType.HISTOGRAM) {
        throw new Error("duration histogram missing");
      }

      const observedCounts = new Map<string, number>();
      for (const dp of durationMetric.dataPoints) {
        expect(Object.hasOwn(dp.attributes, methodOrigAttr)).toBe(false);
        const hasRoute = Object.hasOwn(dp.attributes, routeAttr);
        const route = hasRoute ? String(dp.attributes[routeAttr]) : "<absent>";
        const key = `${String(dp.attributes[methodAttr])}|${route}`;
        observedCounts.set(key, (observedCounts.get(key) ?? 0) + dp.value.count);
      }

      // Derive every expected metric series directly from the shared fixture (no hard-coded routes).
      const expectedCounts = new Map<string, number>();
      for (const tc of middlewareCases) {
        const routeKey = tc.expect.has_http_route ? tc.framework_routes.express! : "<absent>";
        const key = `${tc.expect.http_method}|${routeKey}`;
        expectedCounts.set(key, (expectedCounts.get(key) ?? 0) + 1);
      }
      expectedCounts.set("GET|<absent>", (expectedCounts.get("GET|<absent>") ?? 0) + extraUnmatchedPaths.length);

      expect(Object.fromEntries(observedCounts)).toEqual(Object.fromEntries(expectedCounts));
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await harness.dispose();
    }
  });

  it("uses mount templates (never req.baseUrl) for parameterized, static, nested, case-variant, and throwing mounted routes", async () => {
    const harness = createHarness();
    const app = express();
    app.use(harness.middleware);

    // Parameterized mount with root route and child route
    const tenantRouter = express.Router();
    tenantRouter.get("/", (_req, res) => {
      res.status(200).json({ root: true });
    });
    tenantRouter.get("/users/:id", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    app.use("/tenants/:tenantId", tenantRouter);

    // Static mount with case-variant and throwing handler
    const apiRouter = express.Router();
    apiRouter.get("/users/:id", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    apiRouter.get("/boom/:id", () => {
      throw new Error("mounted handler boom");
    });
    app.use("/api", apiRouter);

    // Nested mounts (parameterized outer + static inner)
    const innerRouter = express.Router();
    innerRouter.get("/items/:itemId", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    innerRouter.get("/fail/:itemId", () => {
      throw new Error("nested boom");
    });
    const outerRouter = express.Router();
    outerRouter.use("/v2", innerRouter);
    app.use("/orgs/:orgId", outerRouter);

    // Mounted sub-app with parameterized mount
    const subApp = express();
    subApp.get("/docs/:docId", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    app.use("/sub/:workspace", subApp);

    // Async throwing handler under a mount (Express 5 rejected promise)
    const asyncRouter = express.Router();
    asyncRouter.get("/async-boom/:id", async () => {
      await Promise.resolve();
      throw new Error("async mounted boom");
    });
    app.use("/async/:scope", asyncRouter);

    // Regex & array routes, regex mount, and array mount: must omit http.route rather than leak request text
    app.get(/^\/re\/(\d+)$/, (_req, res) => {
      res.status(200).json({ regex: true });
    });
    app.get(["/arr-a/:id", "/arr-b/:id"], (_req, res) => {
      res.status(200).json({ array: true });
    });
    const regexMounted = express.Router();
    regexMounted.get("/leaf/:id", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    app.use(/^\/dyn-[a-z]+/, regexMounted);
    const arrayMounted = express.Router();
    arrayMounted.get("/leaf/:id", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    app.use(["/alias-a", "/alias-b"], arrayMounted);

    // Custom error handler so throwing routes return 500 cleanly
    app.use(((err: Error, _req: express.Request, res: express.Response, _next: express.NextFunction) => {
      res.status(500).json({ error: err.message });
    }) as express.ErrorRequestHandler);

    const server = await new Promise<Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    const { port } = server.address() as AddressInfo;

    try {
      const requests: Array<{ path: string; status: number; expectedRoute: string | undefined; expectedSpan: string }> = [
        { path: "/tenants/acct-1/users/7", status: 200, expectedRoute: "/tenants/:tenantId/users/:id", expectedSpan: "GET /tenants/:tenantId/users/:id" },
        { path: "/tenants/acct-2/users/7", status: 200, expectedRoute: "/tenants/:tenantId/users/:id", expectedSpan: "GET /tenants/:tenantId/users/:id" },
        { path: "/tenants/acct-3", status: 200, expectedRoute: "/tenants/:tenantId", expectedSpan: "GET /tenants/:tenantId" },
        { path: "/API/users/1", status: 200, expectedRoute: "/api/users/:id", expectedSpan: "GET /api/users/:id" },
        { path: "/api/boom/1", status: 500, expectedRoute: "/api/boom/:id", expectedSpan: "GET /api/boom/:id" },
        { path: "/orgs/acme/v2/items/9", status: 200, expectedRoute: "/orgs/:orgId/v2/items/:itemId", expectedSpan: "GET /orgs/:orgId/v2/items/:itemId" },
        { path: "/orgs/acme/v2/fail/9", status: 500, expectedRoute: "/orgs/:orgId/v2/fail/:itemId", expectedSpan: "GET /orgs/:orgId/v2/fail/:itemId" },
        { path: "/sub/ws-99/docs/12", status: 200, expectedRoute: "/sub/:workspace/docs/:docId", expectedSpan: "GET /sub/:workspace/docs/:docId" },
        { path: "/async/team-1/async-boom/3", status: 500, expectedRoute: "/async/:scope/async-boom/:id", expectedSpan: "GET /async/:scope/async-boom/:id" },
        { path: "/re/42", status: 200, expectedRoute: undefined, expectedSpan: "GET" },
        { path: "/arr-a/42", status: 200, expectedRoute: undefined, expectedSpan: "GET" },
        { path: "/dyn-abc/leaf/5", status: 200, expectedRoute: undefined, expectedSpan: "GET" },
        { path: "/alias-a/leaf/5", status: 200, expectedRoute: undefined, expectedSpan: "GET" },
      ];

      for (const tc of requests) {
        const res = await fetch(`http://127.0.0.1:${port}${tc.path}`);
        expect(res.status, tc.path).toBe(tc.status);
        await res.arrayBuffer();
      }

      await harness.meterProvider.forceFlush();

      const spans = harness.spanExporter.getFinishedSpans();
      expect(spans).toHaveLength(requests.length);
      for (let i = 0; i < requests.length; i++) {
        const tc = requests[i]!;
        const span = spans[i]!;
        expect(span.name, tc.path).toBe(tc.expectedSpan);
        if (tc.expectedRoute !== undefined) {
          expect(span.attributes["http.route"], tc.path).toBe(tc.expectedRoute);
        } else {
          expect(Object.hasOwn(span.attributes, "http.route"), tc.path).toBe(false);
        }
      }

      const durationMetric = harness.metricExporter
        .getMetrics()
        .flatMap((r) => r.scopeMetrics)
        .flatMap((s) => s.metrics)
        .find((m) => m.descriptor.name === CONTRACT.metrics.duration);
      expect(durationMetric?.dataPointType).toBe(DataPointType.HISTOGRAM);
      if (!durationMetric || durationMetric.dataPointType !== DataPointType.HISTOGRAM) {
        throw new Error("duration histogram missing");
      }

      // Two requests to different tenant IDs must aggregate into a single series under /tenants/:tenantId/users/:id.
      const tenantSeries = durationMetric.dataPoints.filter(
        (dp) => dp.attributes["http.route"] === "/tenants/:tenantId/users/:id",
      );
      expect(tenantSeries).toHaveLength(1);
      expect(tenantSeries[0]!.value.count).toBe(2);

      // No concrete tenant/org IDs or request casing may appear in any http.route metric label.
      for (const dp of durationMetric.dataPoints) {
        const route = dp.attributes["http.route"];
        if (typeof route === "string") {
          expect(route).not.toContain("acct-");
          expect(route).not.toContain("acme");
          expect(route).not.toContain("/API");
        }
      }
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await harness.dispose();
    }
  });

  it("supports Express 4 Router.use shape and omits http.route when req.baseUrl is untracked", async () => {
    // Express 4 exposes `use` directly on the Router function (not Router.prototype).
    const registered: Array<{ mount: string; handler: express.RequestHandler }> = [];
    const FakeExpress4Router = function FakeExpress4Router() {
      const instance = ((req: express.Request, res: express.Response, next: express.NextFunction) => {
        for (const layer of registered) {
          req.baseUrl = "/tenants/acct-99";
          layer.handler(req, res, next);
        }
      }) as unknown as { use: (...args: unknown[]) => unknown };
      Object.setPrototypeOf(instance, FakeExpress4Router);
      return instance;
    } as unknown as { use: (...args: unknown[]) => unknown };
    FakeExpress4Router.use = function use(...args: unknown[]) {
      const [mount, handler] = args as [string, express.RequestHandler];
      registered.push({ mount, handler });
      return this;
    };

    expect(installExpressRouteTracking({ Router: FakeExpress4Router })).toBe(true);
    // Calling a second time must be idempotent.
    expect(installExpressRouteTracking({ Router: FakeExpress4Router })).toBe(true);

    const harness = createHarness();
    const router = (FakeExpress4Router as unknown as () => { use: (p: string, h: express.RequestHandler) => void })();
    router.use("/tenants/:tenantId", (req, res) => {
      req.route = { path: "/users/:id" };
      res.statusCode = 200;
      (res as unknown as import("node:events").EventEmitter).emit("finish");
    });

    const { EventEmitter } = await import("node:events");
    const req1 = {
      method: "GET",
      url: "/tenants/acct-99/users/7",
      path: "/tenants/acct-99/users/7",
      headers: {},
      protocol: "http",
      hostname: "localhost",
      httpVersion: "1.1",
      baseUrl: "",
    } as unknown as express.Request;
    const res1 = Object.assign(new EventEmitter(), { statusCode: 200 }) as unknown as express.Response;
    harness.middleware(req1, res1, () => {
      (router as unknown as express.RequestHandler)(req1, res1, () => {});
    });

    // Untracked mount: req.baseUrl is set without going through wrapped Router.use -> must omit http.route.
    const req2 = {
      method: "GET",
      url: "/tenants/acct-99/users/7",
      path: "/tenants/acct-99/users/7",
      headers: {},
      protocol: "http",
      hostname: "localhost",
      httpVersion: "1.1",
      baseUrl: "",
    } as unknown as express.Request;
    const res2 = Object.assign(new EventEmitter(), { statusCode: 200 }) as unknown as express.Response;
    harness.middleware(req2, res2, () => {
      req2.baseUrl = "/tenants/acct-99";
      req2.route = { path: "/users/:id" };
      expect(resolveExpressRoute(req2)).toBeUndefined();
      (res2 as unknown as import("node:events").EventEmitter).emit("finish");
    });

    const spans = harness.spanExporter.getFinishedSpans();
    expect(spans).toHaveLength(2);
    expect(spans[0]!.name).toBe("GET /tenants/:tenantId/users/:id");
    expect(spans[0]!.attributes["http.route"]).toBe("/tenants/:tenantId/users/:id");
    expect(spans[1]!.name).toBe("GET");
    expect(Object.hasOwn(spans[1]!.attributes, "http.route")).toBe(false);

    await harness.dispose();
  });

  it("never emits a partial template when middleware is on a mounted router, duplicated on a sub-app, or after a variable/stale/untracked mount", async () => {
    const harness = createHarness();
    const app = express();

    // Case 1a: lo.express() installed ONLY on a mounted router (outer /api/:org is untracked).
    const mountedOnlyRouter = express.Router();
    mountedOnlyRouter.use(harness.middleware);
    const v2Router = express.Router();
    v2Router.get("/s/:id", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    mountedOnlyRouter.use("/v2", v2Router);
    app.use("/api/:org", mountedOnlyRouter);

    const server1 = await new Promise<Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    const { port: port1 } = server1.address() as AddressInfo;

    try {
      const res = await fetch(`http://127.0.0.1:${port1}/api/org-1/v2/s/1`);
      expect(res.status).toBe(200);
      await res.arrayBuffer();
      const spans = harness.spanExporter.getFinishedSpans();
      expect(spans).toHaveLength(1);
      expect(spans[0]!.name).toBe("GET");
      expect(Object.hasOwn(spans[0]!.attributes, "http.route")).toBe(false);
    } finally {
      await new Promise<void>((resolve) => server1.close(() => resolve()));
    }

    // Case 1b: lo.express() installed on BOTH the parent app and a mounted sub-app.
    harness.spanExporter.reset();
    const app2 = express();
    app2.use(harness.middleware);
    const subApp = express();
    subApp.use(harness.middleware);
    const kRouter = express.Router();
    kRouter.get("/s/:id", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    subApp.use("/k", kRouter);
    app2.use("/plug/:p", subApp);

    // Variable-segment mount patterns (wildcard and optional group in Express 5) must omit http.route.
    const optionalMountRouter = express.Router();
    optionalMountRouter.get("/leaf/:id", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    app2.use("/opt/{:ver}", optionalMountRouter);

    const wildcardMountRouter = express.Router();
    wildcardMountRouter.get("/", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    app2.use("/wild/*splat", wildcardMountRouter);

    // Stale frame: async mounted handler rejects directly (bypassing wrapped next), then an error
    // handler calls next() to recover so routing continues into a different mount.
    app2.use("/stale/:a", async () => {
      await Promise.resolve();
      throw new Error("async mount failure");
    });
    app2.use(((err: Error, _req: express.Request, _res: express.Response, next: express.NextFunction) => {
      if (err.message === "async mount failure") {
        next();
        return;
      }
      next(err);
    }) as express.ErrorRequestHandler);
    const afterStaleRouter = express.Router();
    afterStaleRouter.get("/end/:id", (_req, res) => {
      res.status(200).json({ recovered: true });
    });
    app2.use("/stale/x/next", afterStaleRouter);

    const server2 = await new Promise<Server>((resolve) => {
      const s = app2.listen(0, "127.0.0.1", () => resolve(s));
    });
    const { port: port2 } = server2.address() as AddressInfo;

    try {
      const rSub = await fetch(`http://127.0.0.1:${port2}/plug/P1/k/s/1`);
      expect(rSub.status).toBe(200);
      await rSub.arrayBuffer();

      const subSpans = harness.spanExporter.getFinishedSpans();
      expect(subSpans).toHaveLength(2);
      for (const span of subSpans) {
        expect(span.name).toBe("GET /plug/:p/k/s/:id");
        expect(span.attributes["http.route"]).toBe("/plug/:p/k/s/:id");
      }

      harness.spanExporter.reset();
      const rOpt = await fetch(`http://127.0.0.1:${port2}/opt/v1/leaf/2`);
      expect(rOpt.status).toBe(200);
      await rOpt.arrayBuffer();
      const rWild = await fetch(`http://127.0.0.1:${port2}/wild/a/b/leaf/3`);
      expect(rWild.status).toBe(200);
      await rWild.arrayBuffer();
      const rStale = await fetch(`http://127.0.0.1:${port2}/stale/x/next/end/4`);
      expect(rStale.status).toBe(200);
      await rStale.arrayBuffer();

      const omittedSpans = harness.spanExporter.getFinishedSpans();
      expect(omittedSpans).toHaveLength(3);
      for (const span of omittedSpans) {
        expect(span.name).toBe("GET");
        expect(Object.hasOwn(span.attributes, "http.route")).toBe(false);
      }
    } finally {
      await new Promise<void>((resolve) => server2.close(() => resolve()));
      await harness.dispose();
    }
  });

  it("omits http.route when a middle mount was registered before tracking was installed", async () => {
    // Simulate a router whose middle mount was registered BEFORE installExpressRouteTracking ran.
    type Layer = { mount: string; handler: express.RequestHandler };
    const FakeRouter = function FakeRouter() {
      const layers: Layer[] = [];
      const instance = ((req: express.Request, res: express.Response, next: express.NextFunction) => {
        const prevBase = req.baseUrl;
        let idx = 0;
        const step: express.NextFunction = () => {
          if (idx >= layers.length) {
            req.baseUrl = prevBase;
            next();
            return;
          }
          const layer = layers[idx++]!;
          const concreteSegment =
            layer.mount === "/"
              ? ""
              : layer.mount === "/premid2/:p"
                ? "/premid2/PP"
                : layer.mount === "/v2/:ver"
                  ? "/v2/77"
                  : layer.mount;
          req.baseUrl = `${prevBase}${concreteSegment}`;
          layer.handler(req, res, step);
        };
        step();
      }) as unknown as { use: (...args: unknown[]) => unknown; _layers: Layer[] };
      instance._layers = layers;
      Object.setPrototypeOf(instance, FakeRouter.prototype);
      return instance;
    } as unknown as {
      new (): { use: (...args: unknown[]) => unknown; _layers: Layer[] };
      prototype: { use: (...args: unknown[]) => unknown; [key: symbol]: unknown };
      [key: symbol]: unknown;
    };
    FakeRouter.prototype.use = function use(this: { _layers: Layer[] }, ...args: unknown[]) {
      const [mount, handler] = args as [string, express.RequestHandler];
      this._layers.push({ mount, handler });
      return this;
    };
    Object.setPrototypeOf(FakeRouter.prototype, Function.prototype);

    const outer = new FakeRouter();
    const mid = new FakeRouter();
    // Middle mount registered BEFORE installExpressRouteTracking (untracked).
    outer.use("/v2/:ver", mid);

    expect(installExpressRouteTracking({ Router: FakeRouter })).toBe(true);

    const inner = new FakeRouter();
    const root = new FakeRouter();
    mid.use("/v3", inner);
    inner.use("/", (req: express.Request, res: express.Response) => {
      req.route = { path: "/s/:id" };
      res.statusCode = 200;
      (res as unknown as import("node:events").EventEmitter).emit("finish");
    });
    root.use("/premid2/:p", outer);

    const harness = createHarness();
    const { EventEmitter } = await import("node:events");
    const req = {
      method: "GET",
      url: "/premid2/PP/v2/77/v3/s/1",
      path: "/premid2/PP/v2/77/v3/s/1",
      headers: {},
      protocol: "http",
      hostname: "localhost",
      httpVersion: "1.1",
      baseUrl: "",
    } as unknown as express.Request;
    const res = Object.assign(new EventEmitter(), { statusCode: 200 }) as unknown as express.Response;
    harness.middleware(req, res, () => {
      (root as unknown as express.RequestHandler)(req, res, () => {});
    });

    const spans = harness.spanExporter.getFinishedSpans();
    expect(spans).toHaveLength(1);
    expect(spans[0]!.name).toBe("GET");
    expect(Object.hasOwn(spans[0]!.attributes, "http.route")).toBe(false);

    await harness.dispose();
  });

  it("keeps the Express Router.use wrapper behaviour-transparent for return values, thenables, rejections, and introspection", async () => {
    const stored: Array<{ mount: string; handler: unknown }> = [];
    const FakeRouter = function FakeRouter() {} as unknown as {
      prototype: { use: (...args: unknown[]) => unknown };
    };
    FakeRouter.prototype.use = function use(...args: unknown[]) {
      const [mount, handler] = args as [string, unknown];
      stored.push({ mount, handler });
      return this;
    };
    expect(installExpressRouteTracking({ Router: FakeRouter })).toBe(true);

    const harness = createHarness();
    const { EventEmitter } = await import("node:events");
    const makeReqRes = () => {
      const req = {
        method: "GET",
        url: "/q/1",
        path: "/q/1",
        headers: {},
        protocol: "http",
        hostname: "localhost",
        httpVersion: "1.1",
        baseUrl: "",
      } as unknown as express.Request;
      const res = Object.assign(new EventEmitter(), { statusCode: 200 }) as unknown as express.Response;
      return { req, res };
    };

    // 1. Returned thenable must be returned verbatim and .then must NEVER be called.
    let thenCalls = 0;
    const lazyQuery = {
      then(onFulfilled?: (v: unknown) => unknown) {
        thenCalls++;
        return Promise.resolve(onFulfilled ? onFulfilled("executed") : "executed");
      },
    };
    function namedLazyHandler(_req: express.Request, _res: express.Response, next: express.NextFunction) {
      next();
      return lazyQuery;
    }
    const fakeStack = [{ route: { path: "/leaf" } }];
    Object.assign(namedLazyHandler, { stack: fakeStack, customMeta: "keep-me" });

    FakeRouter.prototype.use("/q", namedLazyHandler);
    const wrapped = stored[0]!.handler as express.RequestHandler & { stack?: unknown; customMeta?: unknown };

    // Introspection transparency: name, length, own properties (.stack, customMeta).
    expect(typeof wrapped).toBe("function");
    expect(wrapped.name).toBe("namedLazyHandler");
    expect(wrapped.length).toBe(3);
    expect(wrapped.stack).toBe(fakeStack);
    expect(wrapped.customMeta).toBe("keep-me");

    const { req: req1, res: res1 } = makeReqRes();
    let returnedValue: unknown;
    harness.middleware(req1, res1, () => {
      req1.baseUrl = "/q";
      returnedValue = wrapped(req1, res1, () => {
        res1.emit("finish");
      });
    });
    expect(returnedValue).toBe(lazyQuery);
    expect(thenCalls).toBe(0);

    // 2. Native rejected promise must be returned identically without attaching a rejection handler
    // (so unhandledRejection behaviour is identical to without the SDK).
    let spyThenCalls = 0;
    let rejectionObserved = false;
    const rejectingErr = new Error("native unhandled rejection");
    async function rejectingHandler(_req: express.Request, _res: express.Response) {
      throw rejectingErr;
    }
    FakeRouter.prototype.use("/reject", rejectingHandler);
    const wrappedRejecting = stored[1]!.handler as (
      req: express.Request,
      res: express.Response,
      next: express.NextFunction,
    ) => Promise<unknown>;
    expect(wrappedRejecting.name).toBe("rejectingHandler");
    expect(wrappedRejecting.length).toBe(2);

    const onUnhandled = (reason: unknown) => {
      if (reason === rejectingErr) {
        rejectionObserved = true;
      }
    };
    process.on("unhandledRejection", onUnhandled);
    try {
      const { req: req2, res: res2 } = makeReqRes();
      let returnedPromise: Promise<unknown> | undefined;
      harness.middleware(req2, res2, () => {
        req2.baseUrl = "/reject";
        returnedPromise = wrappedRejecting(req2, res2, () => {});
        const origThen = returnedPromise.then.bind(returnedPromise);
        returnedPromise.then = ((...a: Parameters<typeof origThen>) => {
          spyThenCalls++;
          return origThen(...a);
        }) as typeof returnedPromise.then;
      });
      expect(returnedPromise).toBeInstanceOf(Promise);
      expect(spyThenCalls).toBe(0);
      await new Promise((resolve) => setImmediate(resolve));
      expect(rejectionObserved).toBe(true);
      res2.emit("finish");
    } finally {
      process.off("unhandledRejection", onUnhandled);
    }

    // 3. 4-argument error handlers must preserve length === 4, name, own properties, and lazy thenables.
    let errThenCalls = 0;
    const errLazyThenable = {
      then(onFulfilled?: (v: unknown) => unknown) {
        errThenCalls++;
        return Promise.resolve(onFulfilled ? onFulfilled("err-executed") : "err-executed");
      },
    };
    function prefixErrHandler(
      _err: Error,
      _req: express.Request,
      _res: express.Response,
      next: express.NextFunction,
    ) {
      next();
      return errLazyThenable;
    }
    Object.assign(prefixErrHandler, { customErrMeta: "keep-err-meta" });
    FakeRouter.prototype.use("/err", prefixErrHandler);
    const wrappedErr = stored[2]!.handler as express.ErrorRequestHandler & { customErrMeta?: unknown };
    expect(typeof wrappedErr).toBe("function");
    expect(wrappedErr.length).toBe(4);
    expect(wrappedErr.name).toBe("prefixErrHandler");
    expect(wrappedErr.customErrMeta).toBe("keep-err-meta");

    const { req: req3, res: res3 } = makeReqRes();
    let returnedErrValue: unknown;
    harness.middleware(req3, res3, () => {
      req3.baseUrl = "/err";
      returnedErrValue = wrappedErr(new Error("boom"), req3, res3, () => {
        res3.emit("finish");
      });
    });
    expect(returnedErrValue).toBe(errLazyThenable);
    expect(errThenCalls).toBe(0);

    // 4. Native rejected promise from a 4-argument async error handler must also be returned
    // identically without attaching a rejection handler (preserves unhandledRejection & length === 4).
    let spyErrThenCalls = 0;
    let errRejectionObserved = false;
    const rejectingErrHandlerErr = new Error("native unhandled error-handler rejection");
    async function rejectingErrHandler(
      _err: Error,
      _req: express.Request,
      _res: express.Response,
      _next: express.NextFunction,
    ) {
      throw rejectingErrHandlerErr;
    }
    FakeRouter.prototype.use("/err-reject", rejectingErrHandler);
    const wrappedRejectingErr = stored[3]!.handler as (
      err: Error,
      req: express.Request,
      res: express.Response,
      next: express.NextFunction,
    ) => Promise<unknown>;
    expect(wrappedRejectingErr.name).toBe("rejectingErrHandler");
    expect(wrappedRejectingErr.length).toBe(4);

    const onErrUnhandled = (reason: unknown) => {
      if (reason === rejectingErrHandlerErr) {
        errRejectionObserved = true;
      }
    };
    process.on("unhandledRejection", onErrUnhandled);
    try {
      const { req: req4, res: res4 } = makeReqRes();
      let returnedErrPromise: Promise<unknown> | undefined;
      harness.middleware(req4, res4, () => {
        req4.baseUrl = "/err-reject";
        returnedErrPromise = wrappedRejectingErr(new Error("trigger"), req4, res4, () => {});
        const origThen = returnedErrPromise.then.bind(returnedErrPromise);
        returnedErrPromise.then = ((...a: Parameters<typeof origThen>) => {
          spyErrThenCalls++;
          return origThen(...a);
        }) as typeof returnedErrPromise.then;
      });
      expect(returnedErrPromise).toBeInstanceOf(Promise);
      expect(spyErrThenCalls).toBe(0);
      await new Promise((resolve) => setImmediate(resolve));
      expect(errRejectionObserved).toBe(true);
      res4.emit("finish");
    } finally {
      process.off("unhandledRejection", onErrUnhandled);
    }

    await harness.dispose();
  });

  it("does not leak inherited req.route setter onto Object.create(req) derived sub-requests", async () => {
    const harness = createHarness();
    const app = express();
    app.use(harness.middleware);

    const batchInnerRouter = express.Router();
    const usersRouter = express.Router();
    usersRouter.get("/users/:id", (subReq, subRes) => {
      subRes.status(200).json({ userId: subReq.params.id });
    });
    batchInnerRouter.use("/v1/:t", usersRouter);

    let outerRouteAfterDispatch: unknown;
    let derivedRouteAfterDispatch: unknown;
    let derivedRouteDescriptor: PropertyDescriptor | undefined;
    app.post("/batch", (req, res, next) => {
      const derived = Object.create(req) as express.Request;
      derived.method = "GET";
      derived.url = "/v1/acme/users/42";
      derived.originalUrl = "/v1/acme/users/42";
      derived.baseUrl = "";
      let subStatus = 0;
      const subRes = {
        status(code: number) {
          subStatus = code;
          return this;
        },
        json(_body: unknown) {
          outerRouteAfterDispatch = (req.route as { path?: unknown } | undefined)?.path;
          derivedRouteAfterDispatch = (derived.route as { path?: unknown } | undefined)?.path;
          derivedRouteDescriptor = Object.getOwnPropertyDescriptor(derived, "route");
          res.status(200).json({ batchStatus: subStatus });
          return this;
        },
      } as unknown as express.Response;
      batchInnerRouter(derived, subRes, next);
    });

    // Direct dispatch through Object.create(req) without an outer matched route must omit http.route
    // instead of leaking the inner router's partial template onto the outer request.
    const directOuterRouter = express.Router();
    const directLeafRouter = express.Router();
    directLeafRouter.get("/l/:id", (_subReq, subRes) => {
      subRes.status(200).json({ direct: true });
    });
    directOuterRouter.use("/in/:z", directLeafRouter);

    let directOuterRouteAfterDispatch: unknown = "sentinel";
    let directDerivedRouteDescriptor: PropertyDescriptor | undefined;
    app.use((req, res, next) => {
      if (!req.url.startsWith("/in/")) {
        next();
        return;
      }
      const derived = Object.create(req) as express.Request;
      res.once("finish", () => {
        directOuterRouteAfterDispatch = req.route;
        directDerivedRouteDescriptor = Object.getOwnPropertyDescriptor(derived, "route");
      });
      directOuterRouter(derived, res, next);
    });

    // Ordinary (non-derived) mounted route guard.
    const ordinaryRouter = express.Router();
    ordinaryRouter.get("/items/:id", (_req, res) => {
      res.status(200).json({ ordinary: true });
    });
    app.use("/ordinary/:org", ordinaryRouter);

    const server = await new Promise<Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    const { port } = server.address() as AddressInfo;

    try {
      const rBatch = await fetch(`http://127.0.0.1:${port}/batch`, { method: "POST" });
      expect(rBatch.status).toBe(200);
      expect(await rBatch.json()).toEqual({ batchStatus: 200 });
      expect(outerRouteAfterDispatch).toBe("/batch");
      expect(derivedRouteAfterDispatch).toBe("/users/:id");
      expect(derivedRouteDescriptor).toBeDefined();
      expect(derivedRouteDescriptor?.writable).toBe(true);
      expect(derivedRouteDescriptor?.enumerable).toBe(true);
      expect(derivedRouteDescriptor?.configurable).toBe(true);
      expect(derivedRouteDescriptor?.get).toBeUndefined();
      expect(derivedRouteDescriptor?.set).toBeUndefined();
      expect((derivedRouteDescriptor?.value as { path?: unknown } | undefined)?.path).toBe("/users/:id");

      const rDirect = await fetch(`http://127.0.0.1:${port}/in/1/l/2`);
      expect(rDirect.status).toBe(200);
      expect(await rDirect.json()).toEqual({ direct: true });
      expect(directOuterRouteAfterDispatch).toBeUndefined();
      expect(directDerivedRouteDescriptor).toBeDefined();
      expect(directDerivedRouteDescriptor?.writable).toBe(true);
      expect(directDerivedRouteDescriptor?.enumerable).toBe(true);
      expect(directDerivedRouteDescriptor?.configurable).toBe(true);
      expect(directDerivedRouteDescriptor?.get).toBeUndefined();
      expect(directDerivedRouteDescriptor?.set).toBeUndefined();

      const rOrdinary = await fetch(`http://127.0.0.1:${port}/ordinary/acme/items/7`);
      expect(rOrdinary.status).toBe(200);
      expect(await rOrdinary.json()).toEqual({ ordinary: true });

      const spans = harness.spanExporter.getFinishedSpans();
      expect(spans).toHaveLength(3);
      expect(spans[0]!.name).toBe("POST /batch");
      expect(spans[0]!.attributes["http.route"]).toBe("/batch");
      expect(spans[1]!.name).toBe("GET");
      expect(Object.hasOwn(spans[1]!.attributes, "http.route")).toBe(false);
      expect(spans[2]!.name).toBe("GET /ordinary/:org/items/:id");
      expect(spans[2]!.attributes["http.route"]).toBe("/ordinary/:org/items/:id");
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await harness.dispose();
    }
  });

  it("tracks 4-argument mounted error handlers safely across stale frames, delegation, sub-routers, async rejections, and arity preservation", async () => {
    const harness = createHarness();
    const app = express();
    app.use(harness.middleware);

    const leafRouter = express.Router();
    leafRouter.get("/l/:id", (_req, res) => {
      res.status(200).json({ ok: true });
    });

    // 1a. Reviewer reproduction (Express 5 async throw): stale frame on /st/:a + 4-arg delegating
    // error handler on /st/:b MUST omit http.route (never emit wrong /st/:a/l/:id).
    app.use("/st/:a", async () => {
      throw new Error("async stale boom");
    });
    app.use("/st/:b", ((_err: Error, req: express.Request, res: express.Response, next: express.NextFunction) => {
      leafRouter(req, res, next);
    }) as express.ErrorRequestHandler);

    // 1b. Reviewer reproduction (Express 4 & 5 via req.next(err)): stale frame on /st-next/:a +
    // 4-arg delegating error handler on /st-next/:b MUST omit http.route (never /st-next/:a/l/:id).
    app.use("/st-next/:a", (req) => {
      req.next!(new Error("req-next stale boom"));
    });
    app.use("/st-next/:b", ((_err: Error, req: express.Request, res: express.Response, next: express.NextFunction) => {
      leafRouter(req, res, next);
    }) as express.ErrorRequestHandler);

    // 1c. Clean delegation via next(err): /clean/:a pops cleanly, then 4-arg handler on /clean/:b
    // pushes its frame and delegates to leafRouter -> exact template /clean/:b/l/:id.
    app.use("/clean/:a", (_req, _res, next) => {
      next(new Error("clean error"));
    });
    app.use("/clean/:b", ((_err: Error, req: express.Request, res: express.Response, next: express.NextFunction) => {
      leafRouter(req, res, next);
    }) as express.ErrorRequestHandler);

    // 2. Error handler that responds itself (no delegation): matched route preserves its template;
    // middleware-only error without matched route omits http.route.
    const selfRespondRouter = express.Router();
    selfRespondRouter.get("/fail", () => {
      throw new Error("self respond route error");
    });
    app.use("/self-respond/:scope", selfRespondRouter);
    app.use("/self-respond/:scope", ((
      err: Error,
      _req: express.Request,
      res: express.Response,
      _next: express.NextFunction,
    ) => {
      res.status(502).json({ selfHandled: err.message });
    }) as express.ErrorRequestHandler);

    app.use("/self-mid/:scope", (_req, _res, next) => {
      next(new Error("self respond middleware error"));
    });
    app.use("/self-mid/:scope", ((
      err: Error,
      _req: express.Request,
      res: express.Response,
      _next: express.NextFunction,
    ) => {
      res.status(503).json({ selfMidHandled: err.message });
    }) as express.ErrorRequestHandler);

    // 3. Error handler that delegates with a NEW error via next(newErr) (index 3 pops its frame)
    // and an error handler that recovers via next() into a later mounted router.
    let observedRethrownMessage = "";
    app.use("/rethrow/:a", (_req, _res, next) => {
      next(new Error("first-error"));
    });
    app.use("/rethrow/:b", ((
      _err: Error,
      _req: express.Request,
      _res: express.Response,
      next: express.NextFunction,
    ) => {
      next(new Error("second-error"));
    }) as express.ErrorRequestHandler);
    app.use("/rethrow/:c", ((
      err: Error,
      req: express.Request,
      res: express.Response,
      next: express.NextFunction,
    ) => {
      observedRethrownMessage = err.message;
      leafRouter(req, res, next);
    }) as express.ErrorRequestHandler);

    app.use("/recover/:a", (_req, _res, next) => {
      next(new Error("recoverable"));
    });
    app.use("/recover/:b", ((
      _err: Error,
      _req: express.Request,
      _res: express.Response,
      next: express.NextFunction,
    ) => {
      next();
    }) as express.ErrorRequestHandler);
    app.use("/recover/:c", leafRouter);

    // 4. Error handler mounted on a sub-router with params (clean delegation + stale-frame omission).
    const parentRouter = express.Router({ mergeParams: true });
    parentRouter.use("/sub/:s", (_req, _res, next) => {
      next(new Error("sub clean err"));
    });
    parentRouter.use("/sub/:t", ((
      _err: Error,
      req: express.Request,
      res: express.Response,
      next: express.NextFunction,
    ) => {
      leafRouter(req, res, next);
    }) as express.ErrorRequestHandler);
    parentRouter.use("/sub-stale/:s", async () => {
      throw new Error("sub stale err");
    });
    parentRouter.use("/sub-stale/:t", ((
      _err: Error,
      req: express.Request,
      res: express.Response,
      next: express.NextFunction,
    ) => {
      leafRouter(req, res, next);
    }) as express.ErrorRequestHandler);
    app.use("/org/:org", parentRouter);

    // 5. Async 4-argument error handler that rejects: must not emit stale /async-err/:b/l/:id.
    let observedAsyncErr = "";
    app.use("/async-err/:a", (_req, _res, next) => {
      next(new Error("trigger-async-err"));
    });
    app.use("/async-err/:b", (async (
      _err: Error,
      _req: express.Request,
      _res: express.Response,
      _next: express.NextFunction,
    ) => {
      await Promise.resolve();
      throw new Error("async-err-rejected");
    }) as express.ErrorRequestHandler);
    app.use("/async-err/:c", ((
      err: Error,
      req: express.Request,
      res: express.Response,
      next: express.NextFunction,
    ) => {
      observedAsyncErr = err.message;
      leafRouter(req, res, next);
    }) as express.ErrorRequestHandler);

    // 6. Arity preservation: wrapped 4-arg handler mounted BEFORE normal routes must ONLY run on errors.
    let arityErrCalls = 0;
    app.use("/arity/:p", ((
      err: Error,
      _req: express.Request,
      res: express.Response,
      _next: express.NextFunction,
    ) => {
      arityErrCalls++;
      res.status(500).json({ arityErr: err.message });
    }) as express.ErrorRequestHandler);
    const arityRouter = express.Router();
    arityRouter.get("/ok", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    arityRouter.get("/fail", () => {
      throw new Error("arity boom");
    });
    app.use("/arity/:p", arityRouter);
    app.use("/arity/:p", ((
      err: Error,
      _req: express.Request,
      res: express.Response,
      _next: express.NextFunction,
    ) => {
      arityErrCalls++;
      res.status(500).json({ arityErrAfter: err.message });
    }) as express.ErrorRequestHandler);

    const server = await new Promise<Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    const { port } = server.address() as AddressInfo;

    try {
      const rSt = await fetch(`http://127.0.0.1:${port}/st/1/l/2`);
      expect(rSt.status).toBe(200);
      await rSt.arrayBuffer();

      const rStNext = await fetch(`http://127.0.0.1:${port}/st-next/1/l/2`);
      expect(rStNext.status).toBe(200);
      await rStNext.arrayBuffer();

      const rClean = await fetch(`http://127.0.0.1:${port}/clean/1/l/2`);
      expect(rClean.status).toBe(200);
      await rClean.arrayBuffer();

      const rSelfRoute = await fetch(`http://127.0.0.1:${port}/self-respond/s1/fail`);
      expect(rSelfRoute.status).toBe(502);
      expect(await rSelfRoute.json()).toEqual({ selfHandled: "self respond route error" });

      const rSelfMid = await fetch(`http://127.0.0.1:${port}/self-mid/s1/anything`);
      expect(rSelfMid.status).toBe(503);
      expect(await rSelfMid.json()).toEqual({ selfMidHandled: "self respond middleware error" });

      const rRethrow = await fetch(`http://127.0.0.1:${port}/rethrow/1/l/2`);
      expect(rRethrow.status).toBe(200);
      await rRethrow.arrayBuffer();
      expect(observedRethrownMessage).toBe("second-error");

      const rRecover = await fetch(`http://127.0.0.1:${port}/recover/1/l/2`);
      expect(rRecover.status).toBe(200);
      await rRecover.arrayBuffer();

      const rSubClean = await fetch(`http://127.0.0.1:${port}/org/acme/sub/9/l/42`);
      expect(rSubClean.status).toBe(200);
      await rSubClean.arrayBuffer();

      const rSubStale = await fetch(`http://127.0.0.1:${port}/org/acme/sub-stale/9/l/42`);
      expect(rSubStale.status).toBe(200);
      await rSubStale.arrayBuffer();

      const rAsyncErr = await fetch(`http://127.0.0.1:${port}/async-err/1/l/2`);
      expect(rAsyncErr.status).toBe(200);
      await rAsyncErr.arrayBuffer();
      expect(observedAsyncErr).toBe("async-err-rejected");

      const rArityOk = await fetch(`http://127.0.0.1:${port}/arity/1/ok`);
      expect(rArityOk.status).toBe(200);
      await rArityOk.arrayBuffer();
      expect(arityErrCalls).toBe(0);

      const rArityFail = await fetch(`http://127.0.0.1:${port}/arity/1/fail`);
      expect(rArityFail.status).toBe(500);
      expect(await rArityFail.json()).toEqual({ arityErrAfter: "arity boom" });
      expect(arityErrCalls).toBe(1);

      const spans = harness.spanExporter.getFinishedSpans();
      expect(
        spans.map((s) => ({
          name: s.name,
          hasRoute: Object.hasOwn(s.attributes, "http.route"),
          route: s.attributes["http.route"],
        })),
      ).toEqual([
        { name: "GET", hasRoute: false, route: undefined },
        { name: "GET", hasRoute: false, route: undefined },
        { name: "GET /clean/:b/l/:id", hasRoute: true, route: "/clean/:b/l/:id" },
        { name: "GET /self-respond/:scope/fail", hasRoute: true, route: "/self-respond/:scope/fail" },
        { name: "GET", hasRoute: false, route: undefined },
        { name: "GET /rethrow/:c/l/:id", hasRoute: true, route: "/rethrow/:c/l/:id" },
        { name: "GET /recover/:c/l/:id", hasRoute: true, route: "/recover/:c/l/:id" },
        { name: "GET /org/:org/sub/:t/l/:id", hasRoute: true, route: "/org/:org/sub/:t/l/:id" },
        { name: "GET", hasRoute: false, route: undefined },
        { name: "GET", hasRoute: false, route: undefined },
        { name: "GET /arity/:p/ok", hasRoute: true, route: "/arity/:p/ok" },
        { name: "GET /arity/:p/fail", hasRoute: true, route: "/arity/:p/fail" },
      ]);
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await harness.dispose();
    }
  });

  it("handles prefix-mounted error handlers and next() / next('router') fallthrough across mounts", async () => {
    const harness = createHarness();
    const app = express();
    app.use(harness.middleware);

    // Prefix-mounted 4-argument error handler: must not run on normal requests, must run on errors.
    const errScopeRouter = express.Router();
    errScopeRouter.get("/ok", (_req, res) => {
      res.status(200).json({ ok: true });
    });
    errScopeRouter.get("/fail", () => {
      throw new Error("prefix scoped error");
    });
    app.use("/errprefix/:scope", errScopeRouter);
    app.use("/errprefix/:scope", ((
      err: Error,
      _req: express.Request,
      res: express.Response,
      _next: express.NextFunction,
    ) => {
      res.status(502).json({ handledByPrefix: true, message: err.message });
    }) as express.ErrorRequestHandler);

    // next() fallthrough from one mount into a later mount.
    const firstMount = express.Router();
    firstMount.use((_req, _res, next) => {
      next();
    });
    app.use("/fallthrough", firstMount);
    const secondMount = express.Router();
    secondMount.get("/leaf/:id", (_req, res) => {
      res.status(200).json({ fallthrough: true });
    });
    app.use("/fallthrough/sub", secondMount);

    // next("router") fallthrough from one parameterized mount into a later mount.
    const skipFirst = express.Router();
    skipFirst.get("/items/:id", (_req, _res, next) => {
      next("router");
    });
    app.use("/skip/:a", skipFirst);
    const skipSecond = express.Router();
    skipSecond.get("/:b/items/:id", (_req, res) => {
      res.status(200).json({ skippedRouter: true });
    });
    app.use("/skip", skipSecond);

    const server = await new Promise<Server>((resolve) => {
      const s = app.listen(0, "127.0.0.1", () => resolve(s));
    });
    const { port } = server.address() as AddressInfo;

    try {
      const rOk = await fetch(`http://127.0.0.1:${port}/errprefix/s1/ok`);
      expect(rOk.status).toBe(200);
      expect(await rOk.json()).toEqual({ ok: true });

      const rFail = await fetch(`http://127.0.0.1:${port}/errprefix/s1/fail`);
      expect(rFail.status).toBe(502);
      expect(await rFail.json()).toEqual({ handledByPrefix: true, message: "prefix scoped error" });

      const rFall = await fetch(`http://127.0.0.1:${port}/fallthrough/sub/leaf/42`);
      expect(rFall.status).toBe(200);
      expect(await rFall.json()).toEqual({ fallthrough: true });

      const rSkip = await fetch(`http://127.0.0.1:${port}/skip/v1/items/99`);
      expect(rSkip.status).toBe(200);
      expect(await rSkip.json()).toEqual({ skippedRouter: true });

      const spans = harness.spanExporter.getFinishedSpans();
      expect(spans.map((s) => ({ name: s.name, route: s.attributes["http.route"] }))).toEqual([
        { name: "GET /errprefix/:scope/ok", route: "/errprefix/:scope/ok" },
        { name: "GET /errprefix/:scope/fail", route: "/errprefix/:scope/fail" },
        { name: "GET /fallthrough/sub/leaf/:id", route: "/fallthrough/sub/leaf/:id" },
        { name: "GET /skip/:b/items/:id", route: "/skip/:b/items/:id" },
      ]);
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await harness.dispose();
    }
  });
});
