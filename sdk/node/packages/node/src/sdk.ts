import process from "node:process";
import { Writable } from "node:stream";
import { context, ProxyTracerProvider, ROOT_CONTEXT, SeverityNumber, SpanKind, SpanStatusCode, trace, type Attributes, type Context, type Meter, type Span, type SpanContext, type Tracer } from "@opentelemetry/api";
import { AsyncLocalStorageContextManager } from "@opentelemetry/context-async-hooks";
import { W3CTraceContextPropagator } from "@opentelemetry/core";
import { OTLPLogExporter } from "@opentelemetry/exporter-logs-otlp-proto";
import { OTLPMetricExporter } from "@opentelemetry/exporter-metrics-otlp-proto";
import { OTLPTraceExporter } from "@opentelemetry/exporter-trace-otlp-proto";
import { resourceFromAttributes } from "@opentelemetry/resources";
import { BatchLogRecordProcessor, LoggerProvider } from "@opentelemetry/sdk-logs";
import { MeterProvider, PeriodicExportingMetricReader } from "@opentelemetry/sdk-metrics";
import { BatchSpanProcessor, ParentBasedSampler, TracerProvider, TraceIdRatioBasedSampler } from "@opentelemetry/sdk-trace";
import { ATTR_SERVICE_NAME, ATTR_SERVICE_VERSION } from "@opentelemetry/semantic-conventions";
import type { Logger as PinoLogger, LoggerOptions as PinoOptions } from "pino";
import type TransportStream from "winston-transport";
import type { ErrorRequestHandler, NextFunction, Request, RequestHandler, Response } from "express";
import { errorEvent, safeJsonStringify, type ErrorEvent } from "./errors.js";
import { parseDSN } from "./dsn.js";
import { createHTTPServerRequestDurationHistogram } from "./http-metrics.js";
import { startRuntimeMetrics, type Dispose } from "./runtime.js";
import { resolveProfilingConfig, startProfiling } from "./profiling.js";
import { createWrappedLLMFetch } from "./llm.js";
import { DeliveryQueue, parseRetryAfterMs, TransportError, type DeliveryDrop } from "./delivery.js";
import { estimateJsonBytes, MAX_ERROR_EVENT_BYTES, sanitizeErrorEvent, sanitizeUrl } from "./sanitize.js";
import { loadOptionalPeer } from "./optional-peer.js";

const instrumentationName = "@lazy-observe/node";

const OTEL_TRACE_QUEUE_SIZE = 2_048;
const OTEL_TRACE_BATCH_SIZE = 512;
const OTEL_LOG_QUEUE_SIZE = 2_048;
const OTEL_LOG_BATCH_SIZE = 512;
const ERROR_QUEUE_CAPACITY = 100;
const ERROR_BATCH_SIZE = 20;
const ERROR_FLUSH_INTERVAL_MS = 100;
const ERROR_SEND_TIMEOUT_MS = 5_000;
const PROFILE_QUEUE_CAPACITY = 6;
const DELIVERY_MAX_ATTEMPTS = 3;
const DELIVERY_RETRY_INITIAL_MS = 100;
const DELIVERY_RETRY_MAX_MS = 2_000;
const SHUTDOWN_TIMEOUT_MS = 10_000;

interface PinoModule {
  (options?: PinoOptions, destination?: unknown): PinoLogger;
  destination(dest: number): unknown;
}

type WinstonTransportConstructor = typeof TransportStream;

export interface DeliveryConfig {
  errorQueueCapacity?: number;
  profileQueueCapacity?: number;
  maxAttempts?: number;
  retryInitialMs?: number;
  retryMaxMs?: number;
}

export interface ShutdownOptions {
  timeoutMs?: number;
}

export interface SDKDiagnostics {
  droppedTelemetry: number;
}

export type Compression = "none" | "gzip";

type ExporterCompression = NonNullable<ConstructorParameters<typeof OTLPTraceExporter>[0]>["compression"];

function parseCompressionValue(value: unknown, source: string): Compression | undefined {
  if (value === undefined) return undefined;
  if (typeof value !== "string") {
    throw new Error(`${source} must be "none" or "gzip"`);
  }
  const normalized = value.trim().toLowerCase();
  if (normalized === "") return undefined;
  if (normalized === "none" || normalized === "gzip") return normalized;
  throw new Error(`invalid ${source} ${JSON.stringify(value)}: must be "", "none", or "gzip"`);
}

export function resolveCompression(
  config: Pick<Config, "compression">,
  signal: "metrics" | "logs" | "traces",
  env: NodeJS.ProcessEnv = process.env,
): Compression {
  const explicit = parseCompressionValue(config.compression, "compression");
  if (explicit !== undefined) return explicit;
  const signalKey = `OTEL_EXPORTER_OTLP_${signal.toUpperCase()}_COMPRESSION`;
  const signalEnv = parseCompressionValue(env[signalKey], signalKey);
  if (signalEnv !== undefined) return signalEnv;
  const sharedKey = "OTEL_EXPORTER_OTLP_COMPRESSION";
  const sharedEnv = parseCompressionValue(env[sharedKey], sharedKey);
  if (sharedEnv !== undefined) return sharedEnv;
  return "none";
}

export interface Config {
  dsn: string;
  serviceName?: string;
  serviceVersion?: string;
  metrics?: boolean;
  logs?: boolean;
  traces?: boolean;
  sampleRate?: number;
  compression?: Compression | "";
  teeToStdout?: boolean;
  exportIntervalMs?: number;
  runtimeMetricsIntervalMs?: number;
  captureUnhandledErrors?: boolean;
  profiling?: boolean;
  profilingInterval?: number;
  release?: string;
  environment?: string;
  tags?: Record<string, string>;
  /** Capture prompt/completion content up to 4 KiB. Disabled by default; callers must redact sensitive data. */
  captureLLMContent?: boolean;
  delivery?: DeliveryConfig;
  shutdownTimeoutMs?: number;
}

export interface LazyObserve {
  express(): RequestHandler;
  expressError(): ErrorRequestHandler;
  pino(options?: PinoOptions): PinoLogger;
  winston(): TransportStream;
  reportError(error: unknown, options?: { url?: string; spanContext?: SpanContext }): Promise<void>;
  wrapLLMFetch(baseFetch?: typeof fetch): typeof fetch;
  diagnostics(): SDKDiagnostics;
  shutdown(options?: ShutdownOptions): Promise<void>;
  readonly signals: Readonly<{ metrics: boolean; logs: boolean; traces: boolean }>;
}

export function resolveSignals(config: Pick<Config, "metrics" | "logs" | "traces">): Readonly<{ metrics: boolean; logs: boolean; traces: boolean }> {
  return Object.freeze({ metrics: config.metrics ?? true, logs: config.logs ?? true, traces: config.traces ?? true });
}

export function extractTraceparent(headers: Record<string, string | string[] | undefined>): SpanContext | undefined {
  const extracted = new W3CTraceContextPropagator().extract(ROOT_CONTEXT, headers, {
    keys: (carrier) => Object.keys(carrier),
    get: (carrier, key) => carrier[key.toLowerCase()],
  });
  const value = trace.getSpanContext(extracted);
  return value && trace.isSpanContextValid(value) ? value : undefined;
}

interface RequestState { span: Span; context: Context; start: bigint; method: string; path: string }

function severity(level: number): { number: SeverityNumber; text: string } {
  if (level >= 60) return { number: SeverityNumber.FATAL, text: "fatal" };
  if (level >= 50) return { number: SeverityNumber.ERROR, text: "error" };
  if (level >= 40) return { number: SeverityNumber.WARN, text: "warn" };
  if (level >= 30) return { number: SeverityNumber.INFO, text: "info" };
  if (level >= 20) return { number: SeverityNumber.DEBUG, text: "debug" };
  return { number: SeverityNumber.TRACE, text: "trace" };
}

function attributeValue(value: unknown): string | number | boolean | undefined {
  if (typeof value === "string" || typeof value === "number" || typeof value === "boolean") return value;
  if (value instanceof Error) return value.stack ?? value.message;
  if (value == null) return undefined;
  return safeJsonStringify(value);
}

const ANSI_ESCAPE = /[\u001b\u009b][[()#;?]*(?:[0-9]{1,4}(?:;[0-9]{0,4})*)?[0-9A-ORZcf-nqry=><]/g;
const WINSTON_LEVEL_SYMBOL = Symbol.for("level");

export function parseWinstonLevel(info: Record<string, unknown>): number {
  const symbolLevel = (info as Record<PropertyKey, unknown>)[WINSTON_LEVEL_SYMBOL];
  const raw = typeof symbolLevel === "string" ? symbolLevel : String(info.level ?? "info");
  const normalized = raw.replace(ANSI_ESCAPE, "").trim().toLowerCase();
  if (normalized === "fatal" || normalized === "crit" || normalized === "alert" || normalized === "emerg") return 60;
  if (normalized === "error") return 50;
  if (normalized === "warn" || normalized === "warning") return 40;
  if (normalized === "debug" || normalized === "verbose") return 20;
  if (normalized === "trace" || normalized === "silly") return 10;
  return 30;
}

export const KNOWN_HTTP_METHODS: ReadonlySet<string> = new Set([
  "CONNECT",
  "DELETE",
  "GET",
  "HEAD",
  "OPTIONS",
  "PATCH",
  "POST",
  "PUT",
  "TRACE",
]);

export interface NormalizedHTTPMethod {
  method: string;
  spanMethod: string;
  original?: string;
}

export function normalizeHTTPMethod(rawMethod: unknown): NormalizedHTTPMethod {
  const raw = typeof rawMethod === "string" ? rawMethod : "";
  if (KNOWN_HTTP_METHODS.has(raw)) {
    return { method: raw, spanMethod: raw };
  }
  return {
    method: "_OTHER",
    spanMethod: "HTTP",
    ...(raw !== "" ? { original: raw } : {}),
  };
}

interface ExpressMountFrame {
  /** Pattern passed to Router.use / app.use, or null for non-string mounts (RegExp/array). */
  pattern: string | null;
  /** Statically fixed path segment count of pattern, or null if non-string or variable-segment. */
  segmentCount: number | null;
  /** Concrete req.baseUrl observed upon entering this mount layer. */
  baseUrl: string;
  /** Whether the baseUrl segment delta matched segmentCount when this frame was pushed. */
  validTransition: boolean;
}

type ExpressRouteMatchState =
  | { state: "none" }
  | { state: "resolved"; route: string }
  | { state: "unrepresentable" };

interface ExpressRouteTracker {
  mounts: ExpressMountFrame[];
  matched: ExpressRouteMatchState;
  /** True when the tracker first attached with a non-empty req.baseUrl (outer mount untracked). */
  unrepresentable: boolean;
}

interface ExpressRouterTarget {
  use?: (...args: unknown[]) => unknown;
  [key: symbol]: unknown;
}

export interface ExpressModuleLike {
  Router?: ExpressRouterTarget & { prototype?: ExpressRouterTarget };
}

const EXPRESS_USE_WRAPPED = Symbol.for("@lazy-observe/node.expressRouterUseWrapped");
const expressRouteTrackers = new WeakMap<object, ExpressRouteTracker>();
const VARIABLE_MOUNT_SEGMENT_META = /[*?+(){}[\]\\|^$"]/;
const INVALID_PARAM_COLON = /:(?![A-Za-z0-9_])/;

function tryLoadExpress(): ExpressModuleLike | undefined {
  try {
    return loadOptionalPeer<ExpressModuleLike>("express", "lo.express()");
  } catch {
    return undefined;
  }
}

function analyzeExpressMountPattern(pattern: string): number | null {
  if (!pattern.startsWith("/")) return null;
  const trimmed = pattern.replace(/\/+$/, "");
  if (trimmed === "") return null;
  const segments = trimmed.slice(1).split("/");
  for (const segment of segments) {
    if (segment === "" || segment === "." || segment === "..") return null;
    if (VARIABLE_MOUNT_SEGMENT_META.test(segment)) return null;
    if (segment.includes(":") && INVALID_PARAM_COLON.test(segment)) return null;
  }
  return segments.length;
}

function splitBaseUrlSegments(baseUrl: string): string[] | null {
  if (baseUrl === "") return [];
  if (!baseUrl.startsWith("/")) return null;
  const trimmed = baseUrl.replace(/\/+$/, "");
  if (trimmed === "") return null;
  const segments = trimmed.slice(1).split("/");
  for (const segment of segments) {
    if (segment === "") return null;
  }
  return segments;
}

function deltaSegmentCount(prevSegs: readonly string[], nextSegs: readonly string[]): number | null {
  if (nextSegs.length <= prevSegs.length) return null;
  for (let i = 0; i < prevSegs.length; i++) {
    if (nextSegs[i] !== prevSegs[i]) return null;
  }
  return nextSegs.length - prevSegs.length;
}

function validateExpressMountChain(
  mounts: readonly ExpressMountFrame[],
  actualBaseUrl: string,
): string[] | null {
  const actualSegs = splitBaseUrlSegments(actualBaseUrl);
  if (actualSegs === null) return null;
  if (mounts.length === 0) {
    return actualSegs.length === 0 ? [] : null;
  }
  let prevSegs: string[] = [];
  const patterns: string[] = [];
  for (const frame of mounts) {
    if (!frame.validTransition || frame.pattern === null || frame.segmentCount === null) {
      return null;
    }
    const frameSegs = splitBaseUrlSegments(frame.baseUrl);
    if (frameSegs === null) return null;
    const delta = deltaSegmentCount(prevSegs, frameSegs);
    if (delta === null || delta !== frame.segmentCount) {
      return null;
    }
    patterns.push(frame.pattern);
    prevSegs = frameSegs;
  }
  if (prevSegs.length !== actualSegs.length) return null;
  for (let i = 0; i < actualSegs.length; i++) {
    if (prevSegs[i] !== actualSegs[i]) return null;
  }
  return patterns;
}

function joinExpressRoutePatterns(mountPatterns: readonly string[], routePath: string): string {
  let prefix = "";
  for (const rawMount of mountPatterns) {
    const trimmed = rawMount.replace(/\/+$/, "");
    if (trimmed === "" || trimmed === "/") continue;
    const segment = trimmed.startsWith("/") ? trimmed : `/${trimmed}`;
    prefix = prefix ? `${prefix}${segment}` : segment;
  }
  if (!prefix) {
    return routePath || "/";
  }
  if (routePath === "" || routePath === "/") {
    return prefix;
  }
  const suffix = routePath.replace(/^\/+/, "");
  return suffix ? `${prefix}/${suffix}` : prefix;
}

function evaluateExpressRoute(
  tracker: ExpressRouteTracker,
  req: Request,
  routeObj: unknown,
): ExpressRouteMatchState {
  if (tracker.unrepresentable) {
    return { state: "unrepresentable" };
  }
  if (!routeObj || typeof routeObj !== "object") {
    return { state: "none" };
  }
  const routePath = (routeObj as { path?: unknown }).path;
  if (typeof routePath !== "string") {
    return { state: "unrepresentable" };
  }
  const actualBaseUrl = typeof req.baseUrl === "string" ? req.baseUrl : "";
  const patterns = validateExpressMountChain(tracker.mounts, actualBaseUrl);
  if (patterns === null) {
    // Tracked mount frames do not account for the full req.baseUrl (for example an
    // untracked outer/middle mount, a variable-segment mount pattern, or a stale frame);
    // omit http.route rather than emitting a partial template or request text.
    return { state: "unrepresentable" };
  }
  return { state: "resolved", route: joinExpressRoutePatterns(patterns, routePath) };
}

function wrapMountedHandler(
  fn: RequestHandler | ErrorRequestHandler,
  pattern: string | null,
  segmentCount: number | null,
  isErrorHandler: boolean,
): RequestHandler | ErrorRequestHandler {
  const reqIndex = isErrorHandler ? 1 : 0;
  const nextIndex = isErrorHandler ? 3 : 2;
  return new Proxy(fn, {
    apply(target, thisArg, argArray) {
      const req = argArray[reqIndex] as Request | undefined;
      const tracker = req && typeof req === "object" ? expressRouteTrackers.get(req) : undefined;
      if (!req || !tracker) {
        return Reflect.apply(target, thisArg, argArray);
      }
      const baseUrl = typeof req.baseUrl === "string" ? req.baseUrl : "";
      const prevBaseUrl = tracker.mounts.length > 0 ? tracker.mounts[tracker.mounts.length - 1]!.baseUrl : "";
      const prevSegs = splitBaseUrlSegments(prevBaseUrl);
      const nextSegs = splitBaseUrlSegments(baseUrl);
      const delta = prevSegs !== null && nextSegs !== null ? deltaSegmentCount(prevSegs, nextSegs) : null;
      const validTransition =
        !tracker.unrepresentable &&
        pattern !== null &&
        segmentCount !== null &&
        delta !== null &&
        delta === segmentCount;
      const frame: ExpressMountFrame = {
        pattern,
        segmentCount,
        baseUrl,
        validTransition,
      };
      tracker.mounts.push(frame);
      let popped = false;
      const pop = () => {
        if (popped) return;
        popped = true;
        const idx = tracker.mounts.lastIndexOf(frame);
        if (idx !== -1) tracker.mounts.splice(idx, 1);
      };
      const originalNext = argArray[nextIndex];
      const nextArgs = argArray.slice();
      if (typeof originalNext === "function") {
        nextArgs[nextIndex] = function lazyObserveMountedNext(this: unknown, ...callArgs: unknown[]) {
          pop();
          return Reflect.apply(originalNext as (...a: unknown[]) => unknown, this, callArgs);
        };
      }
      try {
        // Return the handler's result unchanged without inspecting or chaining `.then`,
        // preserving thenable laziness and native unhandled-rejection semantics.
        return Reflect.apply(target, thisArg, nextArgs);
      } catch (err) {
        pop();
        throw err;
      }
    },
  });
}

function wrapHandlerArg(arg: unknown, pattern: string | null, segmentCount: number | null): unknown {
  if (Array.isArray(arg)) {
    return arg.map((item) => wrapHandlerArg(item, pattern, segmentCount));
  }
  // Wrap both standard middleware (arity <= 3: (req, res, next)) and 4-argument Express
  // error handlers (arity === 4: (err, req, res, next)) in a Proxy that preserves fn.length.
  if (typeof arg === "function" && arg.length <= 4) {
    return wrapMountedHandler(
      arg as RequestHandler | ErrorRequestHandler,
      pattern,
      segmentCount,
      arg.length === 4,
    );
  }
  return arg;
}

function wrapUseArguments(args: unknown[]): unknown[] {
  if (args.length === 0) return args;
  let offset = 0;
  let mountPath: unknown = "/";
  if (typeof args[0] !== "function") {
    let first: unknown = args[0];
    while (Array.isArray(first) && first.length !== 0) {
      first = first[0];
    }
    if (typeof first !== "function") {
      offset = 1;
      mountPath = args[0];
    }
  }
  if (offset === 0 || mountPath === "/" || mountPath === "") {
    return args;
  }
  const pattern = typeof mountPath === "string" ? mountPath : null;
  const segmentCount = pattern !== null ? analyzeExpressMountPattern(pattern) : null;
  const wrapped = args.slice();
  for (let i = offset; i < wrapped.length; i++) {
    wrapped[i] = wrapHandlerArg(wrapped[i], pattern, segmentCount);
  }
  return wrapped;
}

/**
 * Wrap Express's public Router `.use` method (Express 5 `Router.prototype.use`
 * and Express 4 `Router.use`) so mount-path templates are recorded without
 * reading private Express internals (`_router` / `Layer`).
 */
export function installExpressRouteTracking(expressModule?: ExpressModuleLike): boolean {
  const mod = expressModule ?? tryLoadExpress();
  const router = mod?.Router;
  if (!router) return false;
  const target: ExpressRouterTarget | undefined =
    typeof router.prototype?.use === "function"
      ? router.prototype
      : typeof router.use === "function"
        ? router
        : undefined;
  if (!target || typeof target.use !== "function") return false;
  if (target[EXPRESS_USE_WRAPPED]) return true;
  const originalUse = target.use;
  target.use = function wrappedExpressUse(this: unknown, ...args: unknown[]) {
    return originalUse.apply(this, wrapUseArguments(args));
  };
  target[EXPRESS_USE_WRAPPED] = true;
  return true;
}

function attachExpressRouteTracker(req: Request): ExpressRouteTracker {
  const existing = expressRouteTrackers.get(req);
  if (existing) {
    return existing;
  }
  const initialBaseUrl = typeof req.baseUrl === "string" ? req.baseUrl : "";
  const unrepresentable = initialBaseUrl !== "";
  const tracker: ExpressRouteTracker = {
    mounts: [],
    matched: unrepresentable ? { state: "unrepresentable" } : { state: "none" },
    unrepresentable,
  };
  expressRouteTrackers.set(req, tracker);
  let currentRoute: unknown = req.route;
  if (!unrepresentable && currentRoute !== undefined) {
    tracker.matched = evaluateExpressRoute(tracker, req, currentRoute);
  }
  const desc = Object.getOwnPropertyDescriptor(req, "route");
  if ((!desc && Object.isExtensible(req)) || (desc && desc.configurable)) {
    Object.defineProperty(req, "route", {
      configurable: true,
      enumerable: true,
      get() {
        return currentRoute;
      },
      set(this: unknown, value: unknown) {
        if (
          this !== req &&
          Object.getOwnPropertyDescriptor(this as object, "route")?.set !==
            Object.getOwnPropertyDescriptor(req, "route")?.set
        ) {
          Object.defineProperty(this as object, "route", {
            value,
            writable: true,
            enumerable: true,
            configurable: true,
          });
          return;
        }
        currentRoute = value;
        if (value !== undefined && value !== null) {
          tracker.matched = evaluateExpressRoute(tracker, req, value);
        }
      },
    });
  }
  return tracker;
}

export function resolveExpressRoute(req: Request): string | undefined {
  const tracker = expressRouteTrackers.get(req);
  if (tracker) {
    if (tracker.matched.state === "resolved") return tracker.matched.route;
    if (tracker.matched.state === "unrepresentable") return undefined;
    if (req.route !== undefined) {
      const evaluated = evaluateExpressRoute(tracker, req, req.route);
      tracker.matched = evaluated;
      return evaluated.state === "resolved" ? evaluated.route : undefined;
    }
    return undefined;
  }
  // Without active mount tracking, never emit req.baseUrl (concrete request text).
  const base = typeof req.baseUrl === "string" ? req.baseUrl : "";
  if (base !== "") return undefined;
  const routePath = (req.route as { path?: unknown } | undefined)?.path;
  if (typeof routePath !== "string") return undefined;
  return routePath || "/";
}

export interface ExpressMiddlewareDeps {
  tracer: Tracer;
  meter?: Meter;
  propagator?: W3CTraceContextPropagator;
  contextManager?: AsyncLocalStorageContextManager;
  requestStates?: WeakMap<Response, RequestState>;
}

export function createExpressMiddleware(deps: ExpressMiddlewareDeps): RequestHandler {
  installExpressRouteTracking();
  const propagator = deps.propagator ?? new W3CTraceContextPropagator();
  const requestDuration = createHTTPServerRequestDurationHistogram(deps.meter);
  const activeRequests = deps.meter?.createUpDownCounter("http.server.active_requests", { unit: "{request}" });

  return (req, res, next) => {
    const start = process.hrtime.bigint();
    attachExpressRouteTracker(req);
    const parent = propagator.extract(ROOT_CONTEXT, req.headers, {
      keys: (carrier) => Object.keys(carrier),
      get: (carrier, key) => {
        const value = carrier[key.toLowerCase()];
        return Array.isArray(value) ? value : value === undefined ? undefined : String(value);
      },
    });
    const normalizedMethod = normalizeHTTPMethod(req.method);
    const method = normalizedMethod.method;
    const spanMethod = normalizedMethod.spanMethod;
    const path = req.path || req.url.split("?")[0] || "/";
    // Express applies trust proxy before reading X-Forwarded-Proto. Bound the
    // resulting label even when a trusted proxy passes through arbitrary text.
    const activeAttrs = {
      "http.request.method": method,
      "url.scheme": req.protocol === "https" ? "https" : "http",
    };
    const span = deps.tracer.startSpan(spanMethod, {
      kind: SpanKind.SERVER,
      attributes: {
        ...activeAttrs,
        ...(normalizedMethod.original !== undefined
          ? { "http.request.method_original": normalizedMethod.original }
          : {}),
        "url.path": path,
        "server.address": req.hostname,
        "network.protocol.version": req.httpVersion,
      },
    }, parent);
    const ctx = trace.setSpan(parent, span);
    deps.requestStates?.set(res, { span, context: ctx, start, method, path });
    activeRequests?.add(1, activeAttrs);
    let ended = false;
    const finish = () => {
      if (ended) return;
      ended = true;
      const route = resolveExpressRoute(req);
      const status = res.headersSent ? res.statusCode : undefined;
      const attrs: Attributes = {
        ...activeAttrs,
        ...(status !== undefined ? { "http.response.status_code": status } : {}),
        ...(route !== undefined ? { "http.route": route } : {}),
      };
      if (status === undefined) {
        attrs["error.type"] = "connection_closed";
      } else if (Number.isInteger(status) && status >= 500 && status < 600) {
        attrs["error.type"] = String(status);
      }
      span.updateName(route !== undefined ? `${spanMethod} ${route}` : spanMethod);
      span.setAttributes(attrs);
      if (status === undefined || status >= 500) span.setStatus({ code: SpanStatusCode.ERROR });
      const duration = Number(process.hrtime.bigint() - start) / 1e9;
      requestDuration?.record(duration, attrs);
      activeRequests?.add(-1, activeAttrs);
      span.end();
    };
    res.once("finish", finish);
    res.once("close", finish);
    if (deps.contextManager) {
      deps.contextManager.with(ctx, next);
    } else {
      context.with(ctx, next);
    }
  };
}

function createSilentWritable(): Writable {
  return new Writable({
    write(_chunk, _encoding, callback) {
      callback();
    },
  });
}

function attributes(record: Record<string, unknown>): Attributes {
  const result: Attributes = {};
  for (const [key, value] of Object.entries(record)) {
    const converted = attributeValue(value);
    if (converted !== undefined) result[key] = converted;
  }
  return result;
}

/**
 * Install an `uncaughtExceptionMonitor` listener and return an idempotent `Dispose` callback.
 * Node >= 15 routes both `uncaughtException` and `unhandledRejection` (default throw mode)
 * through `uncaughtExceptionMonitor` without suppressing Node's fatal crash semantics.
 */
export function startUnhandledErrorCapture(onError: (error: unknown) => void): Dispose {
  let disposed = false;
  process.on("uncaughtExceptionMonitor", onError);
  return () => {
    if (disposed) return;
    disposed = true;
    process.off("uncaughtExceptionMonitor", onError);
  };
}

export function init(config: Config): LazyObserve {
  const dsn = parseDSN(config.dsn);
  installExpressRouteTracking();
  const sampleRate = config.sampleRate ?? 1;
  if (sampleRate < 0 || sampleRate > 1) throw new Error("sampleRate must be between 0 and 1");
  const serviceName = config.serviceName ?? process.title ?? "unknown_service";
  const exportInterval = config.exportIntervalMs ?? 5_000;
  const signals = resolveSignals(config);
  parseCompressionValue(config.compression, "compression");
  const tracesCompression = signals.traces ? resolveCompression(config, "traces") : "none";
  const metricsCompression = signals.metrics ? resolveCompression(config, "metrics") : "none";
  const logsCompression = signals.logs ? resolveCompression(config, "logs") : "none";
  const profiling = resolveProfilingConfig(config);
  const resource = resourceFromAttributes({
    [ATTR_SERVICE_NAME]: serviceName,
    ...(config.serviceVersion ? { [ATTR_SERVICE_VERSION]: config.serviceVersion } : {}),
    "lazy_observe.project": dsn.project,
  });
  const exporterOptions = { headers: { Authorization: `Bearer ${dsn.token}` } };
  const contextManager = new AsyncLocalStorageContextManager().enable();
  const propagator = new W3CTraceContextPropagator();
  const disposers: Dispose[] = [];

  try {
    let traceProvider: TracerProvider | undefined;
    if (signals.traces) {
      traceProvider = new TracerProvider({
        resource,
        sampler: new ParentBasedSampler({ root: new TraceIdRatioBasedSampler(sampleRate) }),
        spanProcessors: [new BatchSpanProcessor({
          exporter: new OTLPTraceExporter({
            ...exporterOptions,
            url: `${dsn.endpoint}/v1/traces`,
            compression: tracesCompression as unknown as ExporterCompression,
          }),
          maxQueueSize: OTEL_TRACE_QUEUE_SIZE,
          maxExportBatchSize: OTEL_TRACE_BATCH_SIZE,
        })],
      });
    }
    const tracer = traceProvider?.getTracer(instrumentationName) ?? new ProxyTracerProvider().getTracer(instrumentationName);

    let meterProvider: MeterProvider | undefined;
    if (signals.metrics) {
      meterProvider = new MeterProvider({
        resource,
        readers: [new PeriodicExportingMetricReader({
          exporter: new OTLPMetricExporter({
            ...exporterOptions,
            url: `${dsn.endpoint}/v1/metrics`,
            compression: metricsCompression as unknown as ExporterCompression,
          }),
          exportIntervalMillis: exportInterval,
        })],
      });
      disposers.push(startRuntimeMetrics(meterProvider.getMeter(`${instrumentationName}/runtime`), config.runtimeMetricsIntervalMs ?? 1_000));
    }
    const meter = meterProvider?.getMeter(`${instrumentationName}/express`);

    let loggerProvider: LoggerProvider | undefined;
    if (signals.logs) {
      loggerProvider = new LoggerProvider({
        resource,
        processors: [new BatchLogRecordProcessor({
          exporter: new OTLPLogExporter({
            ...exporterOptions,
            url: `${dsn.endpoint}/v1/logs`,
            compression: logsCompression as unknown as ExporterCompression,
          }),
          scheduledDelayMillis: exportInterval,
          maxQueueSize: OTEL_LOG_QUEUE_SIZE,
          maxExportBatchSize: OTEL_LOG_BATCH_SIZE,
        })],
      });
    }
    const otelLogger = loggerProvider?.getLogger(instrumentationName);
    const requestStates = new WeakMap<Response, RequestState>();
    let closed = false;
    let shutdownPromise: Promise<void> | undefined;
    let droppedTelemetry = 0;
    const droppedCounter = meterProvider
      ?.getMeter(`${instrumentationName}/delivery`)
      .createCounter("lazy_observe_sdk_dropped_telemetry", {
        description: "Telemetry items dropped by bounded SDK delivery.",
        unit: "{item}",
      });
    const recordTelemetryDrop = (signal: "error" | "profile", drop: DeliveryDrop) => {
      droppedTelemetry += drop.count;
      droppedCounter?.add(drop.count, { signal, reason: drop.reason });
      console.warn(`lazy-observe ${signal} telemetry dropped`, {
        reason: drop.reason,
        count: drop.count,
        error: drop.error,
      });
    };
    const delivery = config.delivery ?? {};
    const maxAttempts = delivery.maxAttempts ?? DELIVERY_MAX_ATTEMPTS;
    const retryInitialMs = delivery.retryInitialMs ?? DELIVERY_RETRY_INITIAL_MS;
    const retryMaxMs = delivery.retryMaxMs ?? DELIVERY_RETRY_MAX_MS;
    const stopProfiling = profiling.enabled ? startProfiling({
      endpoint: dsn.endpoint,
      token: dsn.token,
      service: serviceName,
      intervalMs: profiling.intervalMs,
      warn: (message, error) => console.warn(message, error),
      queueCapacity: delivery.profileQueueCapacity ?? PROFILE_QUEUE_CAPACITY,
      maxAttempts,
      retryInitialMs,
      retryMaxMs,
      onDrop: (drop) => recordTelemetryDrop("profile", drop),
    }) : async () => {};

    const current = () => trace.getSpan(contextManager.active())?.spanContext();
    const emitLog = (level: number, body: string, fields: Record<string, unknown>, ctx = contextManager.active()) => {
      if (!otelLogger) return;
      const value = severity(level);
      otelLogger.emit({ severityNumber: value.number, severityText: value.text, body, attributes: attributes({ "service.name": serviceName, ...fields }), context: ctx });
    };
    const sendErrors = async (events: ErrorEvent[], signal: AbortSignal) => {
      const response = await fetch(`${dsn.endpoint}/api/events/errors`, {
        method: "POST",
        headers: { "Content-Type": "application/json", Authorization: `Bearer ${dsn.token}` },
        body: JSON.stringify({ events }),
        signal,
      });
      await response.body?.cancel().catch(() => undefined);
      if (!response.ok) {
        throw new TransportError(
          response.status,
          `error event export failed: HTTP ${response.status}`,
          parseRetryAfterMs(response.headers.get("retry-after")),
        );
      }
    };
    const errorDelivery = new DeliveryQueue<ErrorEvent>({
      capacity: delivery.errorQueueCapacity ?? ERROR_QUEUE_CAPACITY,
      batchSize: ERROR_BATCH_SIZE,
      flushIntervalMs: ERROR_FLUSH_INTERVAL_MS,
      maxAttempts,
      retryInitialMs,
      retryMaxMs,
      requestTimeoutMs: ERROR_SEND_TIMEOUT_MS,
      maxBatchBytes: MAX_ERROR_EVENT_BYTES,
      batchOverheadBytes: 16,
      estimateItemBytes: estimateJsonBytes,
      send: sendErrors,
      onDrop: (drop) => recordTelemetryDrop("error", drop),
    });
    const enqueueError = (
      error: unknown,
      options?: { url?: string; spanContext?: SpanContext },
      immediate = false,
    ) => {
      if (closed) return;
      try {
        const event = errorEvent(error, {
          spanContext: options?.spanContext ?? current(),
          release: config.release,
          environment: config.environment,
          tags: config.tags,
          url: options?.url,
        });
        const sanitized = sanitizeErrorEvent(event, MAX_ERROR_EVENT_BYTES);
        if (!sanitized) {
          recordTelemetryDrop("error", { reason: "server_rejected", count: 1 });
          return;
        }
        errorDelivery.enqueue(sanitized, { immediate });
      } catch {
        /* SDK error capture must degrade silently and never disrupt host execution */
      }
    };
    const reportError = (error: unknown, options?: { url?: string; spanContext?: SpanContext }) => {
      enqueueError(error, options, false);
      return Promise.resolve();
    };

    const express = (): RequestHandler =>
      createExpressMiddleware({ tracer, meter, propagator, contextManager, requestStates });

    const expressError = (): ErrorRequestHandler => (error, req, res, next) => {
      try {
        const state = requestStates.get(res);
        state?.span.recordException(error instanceof Error ? error : new Error(String(error)));
        state?.span.setStatus({ code: SpanStatusCode.ERROR, message: error instanceof Error ? error.message : String(error) });
        const host = req.get("host") ?? req.hostname;
        const rawPath = req.originalUrl || req.url || "/";
        const url = sanitizeUrl(`${req.protocol}://${host}${rawPath.startsWith("/") ? rawPath : `/${rawPath}`}`);
        enqueueError(error, { url, spanContext: state?.span.spanContext() }, false);
      } catch {
        /* never swallow the original business error */
      }
      next(error);
    };

    const makePino = (options: PinoOptions = {}): PinoLogger => {
      const pinoFactory = loadOptionalPeer<PinoModule>("pino", "lo.pino()");
      const userHook = options.hooks?.logMethod;
      const hooks = {
        ...options.hooks,
        logMethod(this: PinoLogger, args: unknown[], method: (...args: unknown[]) => void, level: number) {
          let enriched: unknown[] = args;
          try {
            const sc = current();
            const correlation = { "service.name": serviceName, ...(sc && trace.isSpanContextValid(sc) ? { trace_id: sc.traceId, span_id: sc.spanId } : {}) };
            let fields: Record<string, unknown>;
            let message: string;
            if (args[0] instanceof Error) {
              const err = args[0];
              fields = { err, ...correlation };
              message = typeof args[1] === "string" ? args[1] : err.message;
              enriched = [{ err, ...correlation }, ...args.slice(1)];
            } else if (typeof args[0] === "object" && args[0] !== null) {
              const first = args[0] as Record<string, unknown>;
              fields = { ...first, ...correlation };
              message = typeof args[1] === "string" ? args[1] : "";
              enriched = [fields, ...args.slice(1)];
            } else {
              fields = correlation;
              message = typeof args[0] === "string" ? args[0] : "";
              enriched = [correlation, ...args];
            }
            emitLog(level, message, fields);
          } catch {
            /* SDK log bridge must degrade silently without disrupting host logging */
          }
          if (userHook) (userHook as (...values: unknown[]) => void).call(this, enriched, method, level);
          else method.apply(this, enriched);
        },
      };
      const destination = (config.teeToStdout ?? true) ? pinoFactory.destination(1) : createSilentWritable();
      return pinoFactory({ ...options, hooks }, destination);
    };

    const makeWinston = (): TransportStream => {
      const TransportBase = loadOptionalPeer<WinstonTransportConstructor>("winston-transport", "lo.winston()");
      class LazyObserveTransport extends TransportBase {
        override log(info: Record<string, unknown>, callback: () => void): void {
          try {
            setImmediate(() => this.emit("logged", info));
            const sc = current();
            // logger.error(err) passes the Error itself, whose message and stack are not enumerable.
            const payload: Record<string, unknown> = info instanceof Error
              ? { ...info, message: info.message, stack: info.stack }
              : { ...info };
            if (sc && trace.isSpanContextValid(sc)) { payload.trace_id = sc.traceId; payload.span_id = sc.spanId; }
            payload["service.name"] = serviceName;
            const numeric = parseWinstonLevel(payload);
            emitLog(numeric, String(payload.message ?? ""), payload);
            if (config.teeToStdout ?? true) process.stdout.write(`${safeJsonStringify(payload)}\n`);
          } catch {
            /* SDK log transport must degrade silently and never throw into host logger */
          } finally {
            callback();
          }
        }
      }
      return new LazyObserveTransport();
    };

    if (config.captureUnhandledErrors) {
      disposers.push(startUnhandledErrorCapture((error: unknown) => {
        enqueueError(error, undefined, true);
      }));
    }

    return {
      express, expressError, pino: makePino, winston: makeWinston, reportError,
      wrapLLMFetch: (baseFetch) => createWrappedLLMFetch(traceProvider?.getTracer(`${instrumentationName}/llm`) ?? new ProxyTracerProvider().getTracer(`${instrumentationName}/llm`), config.captureLLMContent ?? false, baseFetch, contextManager),
      signals,
      diagnostics: () => ({ droppedTelemetry }),
      shutdown(options: ShutdownOptions = {}) {
        if (shutdownPromise) return shutdownPromise;
        closed = true;
        for (const dispose of disposers.splice(0).reverse()) dispose();
        const timeoutMs = options.timeoutMs ?? config.shutdownTimeoutMs ?? SHUTDOWN_TIMEOUT_MS;
        shutdownPromise = shutdownWithin(timeoutMs, async () => {
          const deliveryResults = await Promise.allSettled([
            errorDelivery.close({ timeoutMs }),
            stopProfiling({ timeoutMs }),
          ]);
          const providerResults = await Promise.allSettled(
            [loggerProvider?.shutdown(), meterProvider?.shutdown(), traceProvider?.shutdown()].filter(
              (promise): promise is Promise<void> => promise !== undefined,
            ),
          );
          const errors = [...deliveryResults, ...providerResults]
            .filter((result): result is PromiseRejectedResult => result.status === "rejected")
            .map((result) => result.reason);
          if (errors.length === 1) throw errors[0];
          if (errors.length > 1) throw new AggregateError(errors, "lazy-observe shutdown failed");
        }).finally(() => contextManager.disable());
        return shutdownPromise;
      },
    };
  } catch (error) {
    for (const dispose of disposers.splice(0).reverse()) dispose();
    contextManager.disable();
    throw error;
  }
}

function shutdownWithin(timeoutMs: number, shutdown: () => Promise<void>): Promise<void> {
  if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) {
    return Promise.reject(new Error("shutdown timeout must be positive"));
  }
  let timer: ReturnType<typeof setTimeout> | undefined;
  const work = shutdown();
  const timeout = new Promise<never>((_resolve, reject) => {
    timer = setTimeout(() => reject(new Error(`lazy-observe shutdown timed out after ${timeoutMs}ms`)), timeoutMs);
    timer.unref();
  });
  return Promise.race([work, timeout]).finally(() => {
    if (timer) clearTimeout(timer);
  });
}
