import dayjs from "../dayjs.ts";
import { normalizeLine, type LogRow } from "./logs-contract.ts";
import { rangeById, resolveRange } from "./ranges.ts";
import type { PromQueryRangeResponse, TimeSeries } from "./types.ts";

/** Which signal the assistant should target; "auto" lets the model decide. */
export type AiSignal = "metrics" | "logs" | "auto";

export interface AiStatus {
  enabled: boolean;
  /** Provider name (never a key). Empty when disabled/unconfigured. */
  provider: string;
  /** Model id. Empty when disabled/unconfigured. */
  model: string;
}

/** Full admin view of the persisted AI configuration. The key is never
 *  returned; `has_api_key` reports whether one is stored. */
export interface AiSettings {
  enabled: boolean;
  provider: string;
  base_url: string;
  model: string;
  max_tokens: number;
  has_api_key: boolean;
  source: string;
  updated_by: string;
  revision?: number;
}

/** Admin write model. Absent fields keep their stored values; an absent or
 *  empty `api_key` keeps the stored key; `clear_api_key` removes it. */
export interface AiSettingsUpdate {
  enabled?: boolean;
  provider?: string;
  base_url?: string;
  model?: string;
  api_key?: string;
  max_tokens?: number;
  clear_api_key?: boolean;
  expected_revision?: number;
}

export interface AiTestResult {
  latency_ms: number;
  echo: string;
  model?: string;
}

export type AiConfidence = "high" | "medium" | "low";
export const AI_CONFIDENCES: AiConfidence[] = ["high", "medium", "low"];
const VALID_CONFIDENCES = new Set<string>(AI_CONFIDENCES);

export interface ProbableCause {
  cause: string;
  confidence: AiConfidence;
  evidence: string;
}

export interface IssueAiAnalysis {
  summary: string;
  probable_causes: ProbableCause[];
  suggested_actions: string[];
  job_id?: number;
  /** True when newer events arrived after the analysis was produced. */
  stale: boolean;
  /** Epoch ms the analysis was generated at. */
  ai_analysis_at: number;
}

/** On-the-wire time range object expected by POST /api/ai/assistant/query. */
export interface AssistantTimeRange {
  start: string | number;
  end: string | number;
}

/** Caller input accepted by assistantQuery (preset string or explicit range). */
export interface AssistantQueryRequest {
  question: string;
  signal?: AiSignal;
  time_range?: string | AssistantTimeRange;
}

/** Exact JSON payload sent to POST /api/ai/assistant/query. */
export interface AssistantQueryPayload {
  question: string;
  signal?: AiSignal;
  time_range?: AssistantTimeRange;
}

/** Normalized inline result rendered under an assistant answer. */
export type AssistantResult =
  | { kind: "metrics"; series: TimeSeries[] }
  | { kind: "logs"; rows: LogRow[] };

/** A single assistant answer (normalized from the backend response). */
export interface AssistantAnswer {
  /** The concrete signal the model chose (never "auto"). */
  signal: "metrics" | "logs";
  /** Generated PromQL / LogsQL — always shown, always copyable. */
  query: string;
  /** Natural-language explanation of the query. */
  explanation: string;
  /** Inline result; absent when the generated query failed to execute. */
  result?: AssistantResult;
  /** Present when the query was generated but failed to run against the store. */
  executionError?: string;
}

/** Raw on-the-wire response from POST /api/ai/assistant/query. */
export interface AssistantQueryWire {
  signal: "metrics" | "logs";
  query: string;
  explanation: string;
  result?: unknown;
  execution_error?: string;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function assertRecord(value: unknown, label: string): Record<string, unknown> {
  if (!isRecord(value)) {
    throw new TypeError(`${label} must be an object`);
  }
  return value;
}

function formatSeriesLabel(metric: Record<string, string>): string {
  const name = metric.__name__ ?? "";
  const rest = Object.entries(metric)
    .filter(([k]) => k !== "__name__")
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}="${v}"`)
    .join(", ");
  if (!rest) return name || "{}";
  return name ? `${name}{${rest}}` : `{${rest}}`;
}

/** Validate `GET /api/ai/status` (`internal/gateway/ai_api.go`). */
export function normalizeAiStatus(value: unknown): AiStatus {
  const raw = assertRecord(value, "ai status response");
  if (typeof raw.enabled !== "boolean") {
    throw new TypeError("ai status.enabled must be a boolean");
  }
  if (typeof raw.provider !== "string") {
    throw new TypeError("ai status.provider must be a string");
  }
  if (typeof raw.model !== "string") {
    throw new TypeError("ai status.model must be a string");
  }
  return {
    enabled: raw.enabled,
    provider: raw.provider,
    model: raw.model,
  };
}

/**
 * Validates `PUT /api/ai/settings` client payload against the Go gateway rule
 * (`internal/gateway/ai_settings.go`): setting both a non-empty `api_key` and
 * `clear_api_key: true` is rejected with HTTP 400.
 */
export function validateAiSettingsUpdate(req: AiSettingsUpdate): AiSettingsUpdate {
  const trimmedKey = typeof req.api_key === "string" ? req.api_key.trim() : "";
  if (req.clear_api_key && trimmedKey !== "") {
    throw new TypeError("api_key and clear_api_key cannot both be set");
  }
  return req;
}

/** Validate `GET`/`PUT /api/ai/settings` (`internal/gateway/ai_settings.go`). */
export function normalizeAiSettings(value: unknown): AiSettings {
  const raw = assertRecord(value, "ai settings response");
  if (typeof raw.enabled !== "boolean") {
    throw new TypeError("ai settings.enabled must be a boolean");
  }
  if (typeof raw.provider !== "string") {
    throw new TypeError("ai settings.provider must be a string");
  }
  if (typeof raw.base_url !== "string") {
    throw new TypeError("ai settings.base_url must be a string");
  }
  if (typeof raw.model !== "string") {
    throw new TypeError("ai settings.model must be a string");
  }
  if (typeof raw.max_tokens !== "number" || !Number.isFinite(raw.max_tokens) || raw.max_tokens < 0) {
    throw new TypeError("ai settings.max_tokens must be a non-negative number");
  }
  if (typeof raw.has_api_key !== "boolean") {
    throw new TypeError("ai settings.has_api_key must be a boolean");
  }
  if (typeof raw.source !== "string") {
    throw new TypeError("ai settings.source must be a string");
  }
  if (typeof raw.updated_by !== "string") {
    throw new TypeError("ai settings.updated_by must be a string");
  }
  let revision: number | undefined;
  if (raw.revision !== undefined) {
    if (typeof raw.revision !== "number" || !Number.isSafeInteger(raw.revision) || raw.revision < 0) {
      throw new TypeError("ai settings.revision must be a non-negative integer");
    }
    revision = raw.revision;
  }
  return {
    enabled: raw.enabled,
    provider: raw.provider,
    base_url: raw.base_url,
    model: raw.model,
    max_tokens: raw.max_tokens,
    has_api_key: raw.has_api_key,
    source: raw.source,
    updated_by: raw.updated_by,
    ...(revision !== undefined ? { revision } : {}),
  };
}

/** Validate `POST /api/ai/test` (`internal/gateway/ai_api.go`). */
export function normalizeAiTestResult(value: unknown): AiTestResult {
  const raw = assertRecord(value, "ai test response");
  if (typeof raw.latency_ms !== "number" || !Number.isFinite(raw.latency_ms) || raw.latency_ms < 0) {
    throw new TypeError("ai test.latency_ms must be a non-negative number");
  }
  if (typeof raw.echo !== "string") {
    throw new TypeError("ai test.echo must be a string");
  }
  if (raw.model !== undefined && typeof raw.model !== "string") {
    throw new TypeError("ai test.model must be a string");
  }
  return {
    latency_ms: raw.latency_ms,
    echo: raw.echo,
    ...(typeof raw.model === "string" ? { model: raw.model } : {}),
  };
}

/** Validate `POST /api/ai/assistant/explain` (`internal/gateway/ai_assistant.go`). */
export function normalizeAssistantExplain(value: unknown): { explanation: string } {
  const raw = assertRecord(value, "ai assistant explain response");
  if (typeof raw.explanation !== "string") {
    throw new TypeError("ai assistant explain.explanation must be a string");
  }
  return { explanation: raw.explanation };
}

export type IssueAiJobTrigger = "automatic" | "manual";
export type IssueAiJobStatus = "pending" | "running" | "succeeded" | "failed" | "cancelled";

export interface IssueAiJob {
  id: number;
  project_id: number;
  issue_id: number;
  trigger: IssueAiJobTrigger;
  requested_by?: string;
  status: IssueAiJobStatus;
  waiting_for_agent?: boolean;
  terminal_reason?: string;
  context_cutoff_at: string;
  max_attempts: number;
  context_budget_bytes: number;
  attempts_used: number;
  prepare_failures: number;
  eligible_at: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
  updated_at: string;
}

export interface IssueAiAnalysisStatus {
  analysis: IssueAiAnalysis | null;
  active_job: IssueAiJob | null;
}

export interface IssueAiAnalysisAccepted {
  job_id: number;
  status: IssueAiJobStatus;
  coalesced: boolean;
}

export function isIssueAiJobActive(status: IssueAiJobStatus): boolean {
  return status === "pending" || status === "running";
}

function jobStatus(value: unknown): IssueAiJobStatus {
  switch (value) {
    case "pending":
    case "running":
    case "succeeded":
    case "failed":
    case "cancelled":
      return value;
    default:
      throw new TypeError("Invalid Issue AI job status");
  }
}

function jobInteger(value: unknown, min = 1): number {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < min) {
    throw new TypeError("Invalid Issue AI integer");
  }
  return value;
}

function jobTime(value: unknown): string {
  const rfc3339 = /^\d{4}-\d{2}-\d{2}T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d{1,9})?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$/;
  if (typeof value !== "string" || !rfc3339.test(value) || !dayjs(value).isValid() ||
      dayjs(value.slice(0, 10)).format("YYYY-MM-DD") !== value.slice(0, 10)) {
    throw new TypeError("Invalid Issue AI timestamp");
  }
  return value;
}

export function normalizeIssueAiJob(value: unknown): IssueAiJob {
  const raw = assertRecord(value, "issue ai job");
  if (raw.trigger !== "automatic" && raw.trigger !== "manual") {
    throw new TypeError("Invalid Issue AI trigger");
  }
  const job: IssueAiJob = {
    id: jobInteger(raw.id),
    project_id: jobInteger(raw.project_id),
    issue_id: jobInteger(raw.issue_id),
    trigger: raw.trigger,
    status: jobStatus(raw.status),
    context_cutoff_at: jobTime(raw.context_cutoff_at),
    max_attempts: jobInteger(raw.max_attempts),
    context_budget_bytes: jobInteger(raw.context_budget_bytes),
    attempts_used: jobInteger(raw.attempts_used, 0),
    prepare_failures: jobInteger(raw.prepare_failures, 0),
    eligible_at: jobTime(raw.eligible_at),
    created_at: jobTime(raw.created_at),
    updated_at: jobTime(raw.updated_at),
  };
  if (raw.waiting_for_agent !== undefined) {
    if (typeof raw.waiting_for_agent !== "boolean") throw new TypeError("Invalid Issue AI waiting_for_agent");
    job.waiting_for_agent = raw.waiting_for_agent;
  }
  for (const key of ["requested_by", "terminal_reason"] as const) {
    if (raw[key] === undefined) continue;
    if (typeof raw[key] !== "string") throw new TypeError("Invalid Issue AI " + key);
    job[key] = raw[key];
  }
  for (const key of ["started_at", "finished_at"] as const) {
    if (raw[key] !== undefined) job[key] = jobTime(raw[key]);
  }
  return job;
}

export function normalizeIssueAiAnalysisStatus(value: unknown): IssueAiAnalysisStatus {
  const raw = assertRecord(value, "issue ai analysis status");
  const active = raw.active_job === null ? null : normalizeIssueAiJob(raw.active_job);
  if (active && !isIssueAiJobActive(active.status)) throw new TypeError("Expected an active job");
  return {
    analysis: raw.analysis === null ? null : normalizeIssueAiAnalysis(raw.analysis),
    active_job: active,
  };
}

export function normalizeIssueAiAnalysisAccepted(value: unknown): IssueAiAnalysisAccepted {
  const raw = assertRecord(value, "issue ai analysis request");
  if (typeof raw.coalesced !== "boolean") throw new TypeError("Invalid coalesced flag");
  return { job_id: jobInteger(raw.job_id), status: jobStatus(raw.status), coalesced: raw.coalesced };
}

export function normalizeIssueAiAnalysis(value: unknown): IssueAiAnalysis {
  const raw = assertRecord(value, "issue ai analysis response");
  if (typeof raw.summary !== "string") {
    throw new TypeError("issue ai analysis.summary must be a string");
  }
  if (!Array.isArray(raw.probable_causes)) {
    throw new TypeError("issue ai analysis.probable_causes must be an array");
  }
  const probableCauses: ProbableCause[] = raw.probable_causes.map((item, idx) => {
    const entry = assertRecord(item, `issue ai analysis.probable_causes[${idx}]`);
    if (typeof entry.cause !== "string") {
      throw new TypeError(`probable_causes[${idx}].cause must be a string`);
    }
    if (typeof entry.confidence !== "string" || !VALID_CONFIDENCES.has(entry.confidence)) {
      throw new TypeError(`probable_causes[${idx}].confidence must be high, medium, or low`);
    }
    if (typeof entry.evidence !== "string") {
      throw new TypeError(`probable_causes[${idx}].evidence must be a string`);
    }
    return {
      cause: entry.cause,
      confidence: entry.confidence as AiConfidence,
      evidence: entry.evidence,
    };
  });
  if (!Array.isArray(raw.suggested_actions)) {
    throw new TypeError("issue ai analysis.suggested_actions must be an array");
  }
  const suggestedActions = raw.suggested_actions.map((action, idx) => {
    if (typeof action !== "string") {
      throw new TypeError(`suggested_actions[${idx}] must be a string`);
    }
    return action;
  });
  if (typeof raw.stale !== "boolean") {
    throw new TypeError("issue ai analysis.stale must be a boolean");
  }
  return {
    summary: raw.summary,
    probable_causes: probableCauses,
    suggested_actions: suggestedActions,
    ...(raw.job_id === undefined ? {} : { job_id: jobInteger(raw.job_id) }),
    stale: raw.stale,
    ai_analysis_at: dayjs(jobTime(raw.ai_analysis_at)).valueOf(),
  };
}

/**
 * Convert a UI preset id (e.g. "1h") or explicit {start, end} into the
 * structured `time_range` object required by `assistantQueryInput.TimeRange`
 * in `internal/gateway/ai_assistant.go`.
 */
export function resolveAssistantTimeRange(
  timeRange: string | AssistantTimeRange | undefined,
  nowMs = dayjs().valueOf(),
): AssistantTimeRange | undefined {
  if (timeRange === undefined) return undefined;
  if (typeof timeRange === "string") {
    const trimmed = timeRange.trim();
    if (!trimmed) return undefined;
    const { start, end } = resolveRange(rangeById(trimmed), nowMs);
    return {
      start: dayjs(start * 1_000).toISOString(),
      end: dayjs(end * 1_000).toISOString(),
    };
  }
  return { start: timeRange.start, end: timeRange.end };
}

export function buildAssistantQueryPayload(
  req: AssistantQueryRequest,
  nowMs = dayjs().valueOf(),
): AssistantQueryPayload {
  const timeRange = resolveAssistantTimeRange(req.time_range, nowMs);
  return {
    question: req.question,
    ...(req.signal !== undefined ? { signal: req.signal } : {}),
    ...(timeRange !== undefined ? { time_range: timeRange } : {}),
  };
}

/** Normalize a Prometheus matrix response into chart-ready TimeSeries. */
export function normalizeAssistantMetrics(raw: unknown): TimeSeries[] {
  const resp = raw as PromQueryRangeResponse | null | undefined;
  if (!resp || resp.status !== "success" || !Array.isArray(resp.data?.result)) {
    return [];
  }
  return resp.data.result.map((r) => ({
    name: formatSeriesLabel(r.metric ?? {}),
    labels: r.metric ?? {},
    points: (Array.isArray(r.values) ? r.values : []).map(([t, v]) => {
      const n = Number(v);
      return [t * 1000, Number.isFinite(n) ? n : null] as [number, number | null];
    }),
  }));
}

/**
 * Normalize a logs result into LogRows.
 *
 * The backend returns `{ rows, count, limit, truncated }` for `signal: "logs"`
 * (see `executeAssistantQuery` in `internal/gateway/ai_assistant.go`); bare
 * arrays are also accepted for backward compatibility.
 */
export function normalizeAssistantLogs(raw: unknown): LogRow[] {
  const items = Array.isArray(raw)
    ? raw
    : isRecord(raw) && Array.isArray(raw.rows)
      ? raw.rows
      : null;
  if (!items) return [];
  const rows: LogRow[] = [];
  for (let i = 0; i < items.length; i++) {
    const item = items[i];
    if (isRecord(item)) rows.push(normalizeLine(item, i));
  }
  return rows;
}

export function normalizeAssistantAnswer(value: unknown): AssistantAnswer {
  const wire = assertRecord(value, "ai assistant query response");
  if (wire.signal !== "metrics" && wire.signal !== "logs") {
    throw new TypeError(`ai assistant query.signal must be "metrics" or "logs"`);
  }
  if (typeof wire.query !== "string" || wire.query.trim() === "") {
    throw new TypeError("ai assistant query.query must be a non-empty string");
  }
  if (typeof wire.explanation !== "string") {
    throw new TypeError("ai assistant query.explanation must be a string");
  }
  if (wire.execution_error !== undefined && typeof wire.execution_error !== "string") {
    throw new TypeError("ai assistant query.execution_error must be a string");
  }

  const base: AssistantAnswer = {
    signal: wire.signal,
    query: wire.query,
    explanation: wire.explanation,
    executionError: wire.execution_error,
  };
  if (wire.execution_error || wire.result === undefined) return base;
  base.result =
    wire.signal === "metrics"
      ? { kind: "metrics", series: normalizeAssistantMetrics(wire.result) }
      : { kind: "logs", rows: normalizeAssistantLogs(wire.result) };
  return base;
}

interface IssueAiAttemptConfig {
  job_id: number;
  seq: number;
  started_at: string;
  provider: string;
  model: string;
  protocol: string;
  base_url: string;
  thinking_config: { thinking?: { type: string }; reasoning_effort?: string } | null;
  model_params: { temperature?: number; top_p?: number; max_output_tokens?: number };
  connect_timeout_seconds: number;
  total_timeout_seconds: number;
  max_response_bytes: number;
}

export interface IssueAiAttempt extends IssueAiAttemptConfig {
  id: number;
  status: "running" | "succeeded" | "failed" | "lease_lost" | "cancelled";
  error_class: string | null;
  error_message: string | null;
  http_status: number | null;
  response_content: string | null;
  response_reasoning: string | null;
  tool_calls: { id: string; type: string; name: string; arguments: string }[] | null;
  raw_usage: string | null;
  input_tokens: number | null;
  output_tokens: number | null;
  total_tokens: number | null;
  reasoning_tokens: number | null;
  cache_read_tokens: number | null;
  cache_creation_tokens: number | null;
  provider_request_id: string | null;
  finish_reason: string | null;
  parse_error: string | null;
  finished_at: string | null;
  next_retry_at: string | null;
}

export interface IssueAiAttemptsResponse {
  job_id: number;
  attempts: IssueAiAttempt[];
}

export interface IssueAiAttemptInvocation extends IssueAiAttemptConfig {
  attempt_id: number;
  system_prompt: string;
  messages: { role: string; content: string }[];
}

function jobString(value: unknown): string {
  if (typeof value !== "string") throw new TypeError("Invalid Issue AI string");
  return value;
}

function jobChoice<const T extends string>(value: unknown, choices: readonly T[]): T {
  const match = choices.find((choice) => choice === value);
  if (!match) throw new TypeError("Invalid Issue AI enum");
  return match;
}

function jobArray<T>(value: unknown, parse: (item: unknown) => T): T[] {
  if (!Array.isArray(value)) throw new TypeError("Invalid Issue AI list");
  return value.map(parse);
}

function nullable<T>(value: unknown, parse: (item: unknown) => T): T | null {
  return value === null ? null : parse(value);
}

function count(value: unknown): number {
  return jobInteger(value, 0);
}

// Failed attempts can retain an invalid endpoint. Keep diagnostics readable without exposing credentials.
function diagnosticBaseUrl(base: string): string {
  try {
    const url = new URL(base);
    if (url.protocol === "http:" || url.protocol === "https:") {
      return base === url.origin ? url.origin : url.origin + url.pathname;
    }
  } catch {
    // Redact malformed endpoints the same way as unsupported schemes.
  }
  return base.split(/[?#]/, 1)[0].replace(/:\/\/[^/]+@/, "://");
}

// Only expose the public request fields emitted by the Issue AI prompt builder.
function attemptConfig(raw: Record<string, unknown>): IssueAiAttemptConfig {
  const base_url = diagnosticBaseUrl(jobString(raw.base_url));
  const params = assertRecord(raw.model_params, "model_params");
  const model_params: IssueAiAttemptConfig["model_params"] = {};
  for (const key of ["temperature", "top_p", "max_output_tokens"] as const) {
    const value = params[key];
    if (value === undefined) continue;
    if (typeof value !== "number" || !Number.isFinite(value)) throw new TypeError("Invalid model parameter");
    model_params[key] = key === "max_output_tokens" ? jobInteger(value) : value;
  }
  const thinking_config = nullable(raw.thinking_config, (value) => {
    const config = assertRecord(value, "thinking_config");
    const result: NonNullable<IssueAiAttemptConfig["thinking_config"]> = {};
    if (config.thinking !== undefined) {
      result.thinking = { type: jobString(assertRecord(config.thinking, "thinking").type) };
    }
    if (config.reasoning_effort !== undefined) result.reasoning_effort = jobString(config.reasoning_effort);
    return result;
  });
  return {
    job_id: jobInteger(raw.job_id), seq: jobInteger(raw.seq), started_at: jobTime(raw.started_at),
    provider: jobString(raw.provider), model: jobString(raw.model), protocol: jobString(raw.protocol),
    base_url, thinking_config, model_params,
    connect_timeout_seconds: jobInteger(raw.connect_timeout_seconds),
    total_timeout_seconds: jobInteger(raw.total_timeout_seconds),
    max_response_bytes: jobInteger(raw.max_response_bytes),
  };
}

export function normalizeIssueAiAttempt(value: unknown): IssueAiAttempt {
  const raw = assertRecord(value, "issue ai attempt");
  return {
    ...attemptConfig(raw),
    id: jobInteger(raw.id),
    status: jobChoice(raw.status, ["running", "succeeded", "failed", "lease_lost", "cancelled"]),
    error_class: nullable(raw.error_class, jobString),
    error_message: nullable(raw.error_message, jobString),
    http_status: nullable(raw.http_status, (value) => {
      const status = jobInteger(value, 100);
      if (status > 999) throw new TypeError("Invalid Issue AI HTTP status");
      return status;
    }),
    response_content: nullable(raw.response_content, jobString),
    response_reasoning: nullable(raw.response_reasoning, jobString),
    tool_calls: nullable(raw.tool_calls, (calls) => jobArray(calls, (item) => {
      const call = assertRecord(item, "tool_call");
      return {
        id: jobString(call.id), type: jobString(call.type),
        name: jobString(call.name), arguments: jobString(call.arguments),
      };
    })),
    raw_usage: nullable(raw.raw_usage, jobString),
    input_tokens: nullable(raw.input_tokens, count),
    output_tokens: nullable(raw.output_tokens, count),
    total_tokens: nullable(raw.total_tokens, count),
    reasoning_tokens: nullable(raw.reasoning_tokens, count),
    cache_read_tokens: nullable(raw.cache_read_tokens, count),
    cache_creation_tokens: nullable(raw.cache_creation_tokens, count),
    provider_request_id: nullable(raw.provider_request_id, jobString),
    finish_reason: nullable(raw.finish_reason, jobString),
    parse_error: nullable(raw.parse_error, jobString),
    finished_at: nullable(raw.finished_at, jobTime),
    next_retry_at: nullable(raw.next_retry_at, jobTime),
  };
}

export function normalizeIssueAiAttempts(value: unknown): IssueAiAttemptsResponse {
  const raw = assertRecord(value, "issue ai attempts");
  const job_id = jobInteger(raw.job_id);
  const attempts = jobArray(raw.attempts, normalizeIssueAiAttempt).sort((a, b) => a.seq - b.seq);
  if (attempts.some((a, i) => a.job_id !== job_id || a.seq === attempts[i - 1]?.seq)) {
    throw new TypeError("Invalid Issue AI attempt identity");
  }
  return { job_id, attempts };
}

export function normalizeIssueAiInvocation(value: unknown): IssueAiAttemptInvocation {
  const raw = assertRecord(value, "issue ai invocation");
  return {
    ...attemptConfig(raw),
    attempt_id: jobInteger(raw.attempt_id),
    system_prompt: jobString(raw.system_prompt),
    messages: jobArray(raw.messages, (item) => {
      const message = assertRecord(item, "message");
      return { role: jobString(message.role), content: jobString(message.content) };
    }),
  };
}

const categories = [
  "issue_and_latest_error", "trace_and_logs", "older_occurrences", "distributions", "related_metrics",
] as const;
const omissionReasons = [
  "none", "budget_exhausted", "source_unavailable", "no_trace", "no_data", "not_applicable",
] as const;
const sources = ["trace", "trace_logs", "metrics_error_rate", "metrics_request_rate"] as const;

export interface IssueAiContextCategoryManifest {
  category: typeof categories[number];
  candidate_limit: number;
  candidate_items: number;
  included_items: number;
  omitted_items: number;
  truncated_items: number;
  candidate_bytes: number;
  included_bytes: number;
  omitted_bytes: number;
  reason: typeof omissionReasons[number];
  unavailable_sources?: (typeof sources[number])[];
}

export interface IssueAiContextCleaningSummary {
  nul_bytes_removed: number;
  invalid_utf8_bytes_replaced: number;
  control_chars_removed: number;
  delimiters_escaped: number;
  section_headers_escaped: number;
  long_fields_clipped: number;
}

export interface IssueAiContextOmissionManifest {
  version: 1;
  digest_algorithm: "sha256";
  cutoff_at: string;
  budget_bytes: number;
  total_bytes: number;
  included_bytes: number;
  overhead_bytes: number;
  categories: IssueAiContextCategoryManifest[];
  cleaning: IssueAiContextCleaningSummary;
}

export interface IssueAiContextSnapshot {
  job_id: number;
  digest: string;
  context_bytes: number;
  context_text: string;
  omission_manifest: IssueAiContextOmissionManifest;
  created_at: string;
}

function normalizeCategory(value: unknown): IssueAiContextCategoryManifest {
  const raw = assertRecord(value, "context category");
  const result: IssueAiContextCategoryManifest = {
    category: jobChoice(raw.category, categories),
    candidate_limit: count(raw.candidate_limit),
    candidate_items: count(raw.candidate_items),
    included_items: count(raw.included_items),
    omitted_items: count(raw.omitted_items),
    truncated_items: count(raw.truncated_items),
    candidate_bytes: count(raw.candidate_bytes),
    included_bytes: count(raw.included_bytes),
    omitted_bytes: count(raw.omitted_bytes),
    reason: jobChoice(raw.reason, omissionReasons),
  };
  if (raw.unavailable_sources !== undefined) {
    result.unavailable_sources = jobArray(raw.unavailable_sources, (source) => jobChoice(source, sources));
  }
  if (result.candidate_items - result.included_items !== result.omitted_items ||
      result.candidate_bytes - result.included_bytes !== result.omitted_bytes ||
      result.truncated_items > result.included_items) {
    throw new TypeError("Inconsistent Issue AI category counts");
  }
  return result;
}

function normalizeManifest(value: unknown): IssueAiContextOmissionManifest {
  const raw = assertRecord(value, "omission manifest");
  const clean = assertRecord(raw.cleaning, "cleaning");
  if (raw.version !== 1 || raw.digest_algorithm !== "sha256") throw new TypeError("Unsupported Issue AI manifest");
  return {
    version: raw.version, digest_algorithm: raw.digest_algorithm, cutoff_at: jobTime(raw.cutoff_at),
    budget_bytes: count(raw.budget_bytes), total_bytes: count(raw.total_bytes),
    included_bytes: count(raw.included_bytes), overhead_bytes: count(raw.overhead_bytes),
    categories: jobArray(raw.categories, normalizeCategory),
    cleaning: {
      nul_bytes_removed: count(clean.nul_bytes_removed),
      invalid_utf8_bytes_replaced: count(clean.invalid_utf8_bytes_replaced),
      control_chars_removed: count(clean.control_chars_removed),
      delimiters_escaped: count(clean.delimiters_escaped),
      section_headers_escaped: count(clean.section_headers_escaped),
      long_fields_clipped: count(clean.long_fields_clipped),
    },
  };
}

export function normalizeIssueAiContext(value: unknown): IssueAiContextSnapshot {
  const raw = assertRecord(value, "issue ai snapshot");
  const manifest = normalizeManifest(raw.omission_manifest);
  const context_bytes = count(raw.context_bytes);
  const context_text = jobString(raw.context_text);
  if (manifest.total_bytes !== context_bytes || context_bytes > manifest.budget_bytes ||
      context_bytes !== new TextEncoder().encode(context_text).length ||
      manifest.included_bytes + manifest.overhead_bytes !== context_bytes ||
      manifest.categories.reduce((sum, c) => sum + c.included_bytes, 0) !== manifest.included_bytes) {
    throw new TypeError("Inconsistent Issue AI context size");
  }
  return {
    job_id: jobInteger(raw.job_id), digest: jobString(raw.digest), context_bytes, context_text,
    omission_manifest: manifest, created_at: jobTime(raw.created_at),
  };
}
