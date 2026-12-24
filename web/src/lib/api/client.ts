import { getProjectSlug, IS_MOCK } from "@/lib/settings";

/**
 * Thin API abstraction. All backend access funnels through here so that:
 *  - project scope is attached in exactly one place;
 *  - VITE_MOCK swaps the transport without any caller change;
 *  - the base path (`/api/v1` for data, `/api` for platform) is defined once.
 *
 * Identity (see web/README.md §API): every request rides the httpOnly session
 * cookie (`credentials: include`). Data reads are additionally scoped by the
 * selected project via `X-LO-Project`.
 */

export const API_BASE = "/api/v1";
/** Platform/management + auth endpoints live under /api (not /api/v1). */
export const API_ROOT = "/api";

/** Error carrying the backend's structured message + HTTP status when present. */
export class ApiError extends Error {
  status: number;
  /** Stable machine-readable error code from the backend, when present. */
  code?: string;
  kind?: string;
  executed_from?: "gateway";
  constructor(message: string, status = 0, code?: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
  }
}

export interface RequestOptions {
  headers?: Record<string, string>;
  params?: Record<string, string | number | undefined>;
  signal?: AbortSignal;
  /** Override the base path (defaults to /api/v1). */
  base?: string;
  /** Explicit project slug override for `X-LO-Project` (prevents project-switch races). */
  project?: string;
  /** Skip the global 401 session-expiry hook (used by auth endpoints themselves). */
  skipSessionExpiry?: boolean;
}

export type FormFieldValue = string | number | boolean;
export type FormFields = Record<
  string,
  FormFieldValue | readonly FormFieldValue[] | null | undefined
>;

export interface FormRequestOptions
  extends Pick<RequestOptions, "base" | "signal" | "project" | "skipSessionExpiry"> {
  /** Value for the Accept header. It is intentionally optional for raw streams. */
  accept?: string;
}

type SessionExpiryHandler = (error: ApiError) => void;
let sessionExpiryHandler: SessionExpiryHandler | null = null;

/**
 * Register a global handler notified whenever any transport call fails with an
 * HTTP error. Ensures direct (non-React-Query) calls such as Live Tail, log
 * exports, PromQL prettify, and AI assistant queries still trigger session
 * expiry handling on 401.
 */
export function registerSessionExpiryHandler(handler: SessionExpiryHandler | null): void {
  sessionExpiryHandler = handler;
}

function handleTransportError(error: ApiError, skipSessionExpiry?: boolean): never {
  if (!skipSessionExpiry) {
    sessionExpiryHandler?.(error);
  }
  throw error;
}

/** Attach the selected project scope in one place. */
function identityHeaders(projectOverride?: string): Record<string, string> {
  const headers: Record<string, string> = {};
  const project = projectOverride !== undefined ? projectOverride : getProjectSlug();
  if (project) headers["X-LO-Project"] = project;
  return headers;
}

/**
 * Echo the double-submit CSRF cookie back through the X-CSRF-Token header on
 * JSON requests. The cookie is set at login when the backend enables CSRF;
 * when it is absent the header is simply omitted (compatible with both modes).
 */
function csrfHeaders(): Record<string, string> {
  if (typeof document === "undefined") return {};
  const match = document.cookie.match(/(?:^|;\s*)lo_csrf=([^;]+)/);
  if (!match) return {};
  try {
    return { "X-CSRF-Token": decodeURIComponent(match[1]) };
  } catch {
    return { "X-CSRF-Token": match[1] };
  }
}

function buildUrl(base: string, path: string, params?: RequestOptions["params"]): string {
  const url = new URL(base + path, window.location.origin);
  if (params) {
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined) url.searchParams.set(k, String(v));
    }
  }
  return url.pathname + url.search;
}

async function parse(res: Response): Promise<unknown> {
  const text = await res.text();
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

async function parseStrictJson<T>(res: Response): Promise<T> {
  if (res.status === 204) {
    return undefined as T;
  }
  const text = await res.text();
  if (!text.trim()) {
    return undefined as T;
  }
  try {
    return JSON.parse(text) as T;
  } catch {
    throw new ApiError("Invalid JSON response from server", res.status);
  }
}

function toError(body: unknown, status: number): ApiError {
  const msg =
    (body as { error?: string; message?: string })?.error ??
    (body as { message?: string })?.message ??
    (typeof body === "string" && body ? body : `HTTP ${status}`);
  const code = (body as { code?: unknown })?.code;
  return new ApiError(msg, status, typeof code === "string" ? code : undefined);
}

// Fetch merges duplicate header names case-insensitively. Reserve identity headers
// even when no project or CSRF cookie is present.
function jsonHeaders(opts: RequestOptions): Record<string, string> {
  const custom = Object.entries(opts.headers ?? {}).filter(
    ([key]) => !["x-lo-project", "x-csrf-token"].includes(key.toLowerCase()),
  );
  return {
    Accept: "application/json",
    ...Object.fromEntries(custom),
    ...identityHeaders(opts.project),
  };
}

export async function apiGet<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const headers = jsonHeaders(opts);

  let res: Response;
  try {
    res = await fetch(buildUrl(opts.base ?? API_BASE, path, opts.params), {
      method: "GET",
      headers,
      credentials: "include",
      signal: opts.signal,
    });
  } catch (e) {
    if (e instanceof DOMException && e.name === "AbortError") throw e;
    throw new ApiError((e as Error).message || "network error", 0);
  }

  if (!res.ok) {
    handleTransportError(toError(await parse(res), res.status), opts.skipSessionExpiry);
  }
  return parseStrictJson<T>(res);
}

/**
 * GET an endpoint and leave a successful response untouched (e.g. binary blob
 * downloads such as raw pprof profiles that still require `X-LO-Project`).
 */
export async function apiGetResponse(
  path: string,
  opts: RequestOptions & { accept?: string } = {},
): Promise<Response> {
  const headers: Record<string, string> = {
    ...identityHeaders(opts.project),
  };
  if (opts.accept) headers.Accept = opts.accept;

  let res: Response;
  try {
    res = await fetch(buildUrl(opts.base ?? API_BASE, path, opts.params), {
      method: "GET",
      headers,
      credentials: "include",
      signal: opts.signal,
    });
  } catch (e) {
    if (e instanceof DOMException && e.name === "AbortError") throw e;
    throw new ApiError((e as Error).message || "network error", 0);
  }

  if (!res.ok) {
    handleTransportError(toError(await parse(res), res.status), opts.skipSessionExpiry);
  }
  return res;
}

/** Send a JSON body with an arbitrary method (POST/PATCH/PUT/DELETE). */
export async function apiSend<T>(
  method: "POST" | "PATCH" | "PUT" | "DELETE",
  path: string,
  body?: unknown,
  opts: RequestOptions & { parseError?: (body: unknown, status: number) => ApiError } = {},
): Promise<T> {
  const headers: Record<string, string> = { ...jsonHeaders(opts), ...csrfHeaders() };
  if (body !== undefined) headers["Content-Type"] = "application/json";

  let res: Response;
  try {
    res = await fetch(buildUrl(opts.base ?? API_ROOT, path, opts.params), {
      method,
      headers,
      credentials: "include",
      body: body !== undefined ? JSON.stringify(body) : undefined,
      signal: opts.signal,
    });
  } catch (e) {
    if (e instanceof DOMException && e.name === "AbortError") throw e;
    throw new ApiError((e as Error).message || "network error", 0);
  }

  if (!res.ok) {
    handleTransportError((opts.parseError ?? toError)(await parse(res), res.status), opts.skipSessionExpiry);
  }
  return parseStrictJson<T>(res);
}

function encodeFormFields(fields: FormFields | URLSearchParams): URLSearchParams {
  if (fields instanceof URLSearchParams) return new URLSearchParams(fields);

  const form = new URLSearchParams();
  for (const [key, value] of Object.entries(fields)) {
    if (value === undefined || value === null) continue;
    const values = Array.isArray(value) ? value : [value];
    for (const item of values) form.append(key, String(item));
  }
  return form;
}

/**
 * POST an `application/x-www-form-urlencoded` body and leave a successful
 * response untouched. This is the transport for streaming and downloadable
 * endpoints: callers retain ownership of `response.body`.
 *
 * Error responses are consumed here so every caller receives the same
 * structured ApiError behavior as apiGet/apiSend.
 */
export async function apiPostFormResponse(
  path: string,
  fields: FormFields | URLSearchParams,
  opts: FormRequestOptions = {},
): Promise<Response> {
  const headers: Record<string, string> = {
    "Content-Type": "application/x-www-form-urlencoded",
    ...identityHeaders(opts.project),
  };
  if (opts.accept) headers.Accept = opts.accept;

  let res: Response;
  try {
    res = await fetch(buildUrl(opts.base ?? API_BASE, path), {
      method: "POST",
      headers,
      credentials: "include",
      body: encodeFormFields(fields).toString(),
      signal: opts.signal,
    });
  } catch (e) {
    if (e instanceof DOMException && e.name === "AbortError") throw e;
    throw new ApiError((e as Error).message || "network error", 0);
  }

  if (!res.ok) {
    handleTransportError(toError(await parse(res), res.status), opts.skipSessionExpiry);
  }
  return res;
}

/**
 * POST an `application/x-www-form-urlencoded` body and return the RAW response
 * text. Needed for the logs query endpoint, which streams JSON-lines (one JSON
 * object per line) rather than a single JSON document — the caller parses it.
 * Shares the single identity-header + error-handling path with apiGet.
 */
export async function apiPostForm(
  path: string,
  fields: FormFields | URLSearchParams,
  opts: FormRequestOptions = {},
): Promise<string> {
  const res = await apiPostFormResponse(path, fields, opts);
  return res.text();
}

/** Re-exported for callers that need to branch on mock mode (e.g. metrics API). */
export { IS_MOCK };
