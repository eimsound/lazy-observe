/**
 * Strict wire-contract normalizers for Alerting & Channels endpoints
 * (`internal/gateway/alert_api.go`).
 *
 * Kept free of Vite/React imports so contract tests run directly under Vitest.
 */

export type Severity = "critical" | "warning" | "info";
export const SEVERITIES: Severity[] = ["critical", "warning", "info"];

export type AlertSignal = "metrics" | "logs";
export const ALERT_SIGNALS: AlertSignal[] = ["metrics", "logs"];

export type ChannelType = "webhook" | "feishu" | "dingtalk" | "wecom" | "smtp" | "slack";
export const CHANNEL_TYPES: ChannelType[] = [
  "webhook",
  "feishu",
  "dingtalk",
  "wecom",
  "smtp",
  "slack",
];

const VALID_CHANNEL_TYPES = new Set<string>(CHANNEL_TYPES);
const VALID_SEVERITIES = new Set<string>(SEVERITIES);

export interface AlertRule {
  id: string;
  name: string;
  signal: AlertSignal;
  evaluation_engine: "paused" | "native";
  /** MetricsQL/PromQL or LogsQL expression the alert fires on. */
  expr: string;
  /** Duration the condition must hold before firing, e.g. "5m". */
  for: string;
  /** Per-rule evaluation interval override; "" means the signal default. */
  evaluation_interval: string;
  /** Interval the evaluator actually uses (server-derived, read-only). */
  effective_evaluation_interval: string;
  /** Per-rule repeat-notification interval override; "" inherits the global `alert.repeat_interval`. */
  repeat_interval: string;
  /** Repeat interval the evaluator actually uses (server-derived, read-only). */
  effective_repeat_interval: string;
  severity: Severity;
  labels: Record<string, string>;
  annotations: Record<string, string>;
  enabled: boolean;
  channel_ids: string[];
  created_at: string;
  updated_at: string;
}

/**
 * Payload for create/update (server assigns identity and timestamps).
 * `evaluation_interval: ""` resets the rule to the signal default.
 * `repeat_interval: ""` resets the rule to the global repeat interval.
 */
export type AlertRuleInput = Pick<
  AlertRule,
  | "name"
  | "signal"
  | "expr"
  | "for"
  | "evaluation_interval"
  | "repeat_interval"
  | "severity"
  | "labels"
  | "annotations"
  | "enabled"
  | "channel_ids"
> & { evaluation_engine?: "native" };

/**
 * Mirrors the evaluation interval defaults and bounds in `internal/alert`
 * (`defaultEvaluator*Interval`, `Min*EvaluationInterval`, `MaxEvaluationInterval`,
 * `EvaluationIntervalStep`). The server stays authoritative; these only drive the
 * form placeholder and the localized pre-submit check.
 */
export const DEFAULT_EVALUATION_INTERVAL: Record<AlertSignal, string> = {
  metrics: "5s",
  logs: "1m",
};
export const EVALUATION_INTERVAL_BOUNDS: Record<AlertSignal, { min: string; max: string }> = {
  metrics: { min: "5s", max: "1h" },
  logs: { min: "30s", max: "1h" },
};
const EVALUATION_INTERVAL_STEP_MS = 5_000;

const DURATION_UNITS: Array<[string, number]> = [
  ["y", 365 * 24 * 3_600_000],
  ["w", 7 * 24 * 3_600_000],
  ["d", 24 * 3_600_000],
  ["h", 3_600_000],
  ["m", 60_000],
  ["s", 1_000],
  ["ms", 1],
];
const DURATION_PATTERN =
  /^(?:(\d+)y)?(?:(\d+)w)?(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?(?:(\d+)ms)?$/;

/** Parses a Prometheus duration such as "1m30s" into milliseconds; null when malformed. */
export function parsePromDurationMs(raw: string): number | null {
  const trimmed = raw.trim();
  const match = trimmed === "" ? null : DURATION_PATTERN.exec(trimmed);
  if (!match) return null;
  return DURATION_UNITS.reduce(
    (total, [, unitMs], idx) => total + (match[idx + 1] === undefined ? 0 : Number(match[idx + 1]) * unitMs),
    0,
  );
}

/**
 * Pre-submit check for an evaluation interval override. Empty means the signal
 * default. Returns "format" for an unparsable duration, "range" when it is not a
 * multiple of 5s or falls outside the signal's bounds, otherwise null.
 */
export function evaluationIntervalProblem(
  signal: AlertSignal,
  raw: string,
): "format" | "range" | null {
  if (raw.trim() === "") return null;
  const ms = parsePromDurationMs(raw);
  if (ms === null) return "format";
  const { min, max } = EVALUATION_INTERVAL_BOUNDS[signal];
  const inBounds = ms >= (parsePromDurationMs(min) ?? 0) && ms <= (parsePromDurationMs(max) ?? Infinity);
  return ms > 0 && ms % EVALUATION_INTERVAL_STEP_MS === 0 && inBounds ? null : "range";
}

/**
 * Mirrors `DefaultRepeatInterval` / `MinRepeatInterval` / `MaxRepeatInterval` in
 * `internal/alert`. New rules prefill `DEFAULT_REPEAT_INTERVAL`; clearing the field
 * inherits the server's configured `alert.repeat_interval` instead.
 */
export const DEFAULT_REPEAT_INTERVAL = "1h";
export const REPEAT_INTERVAL_BOUNDS = { min: "1m", max: "7d" } as const;

/**
 * Pre-submit check for a repeat interval override. Empty inherits the global
 * default. Returns "format" for an unparsable duration, "range" when it is not a
 * whole number of seconds or falls outside 1m–7d, otherwise null.
 */
export function repeatIntervalProblem(raw: string): "format" | "range" | null {
  if (raw.trim() === "") return null;
  const ms = parsePromDurationMs(raw);
  if (ms === null) return "format";
  const min = parsePromDurationMs(REPEAT_INTERVAL_BOUNDS.min) ?? 0;
  const max = parsePromDurationMs(REPEAT_INTERVAL_BOUNDS.max) ?? Infinity;
  return ms % 1_000 === 0 && ms >= min && ms <= max ? null : "range";
}

export interface NotificationChannel {
  id: string;
  type: ChannelType;
  name: string;
  /**
   * Channel configuration with secret values redacted (`[REDACTED]`).
   */
  config: Record<string, string>;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export type ChannelInput = Pick<NotificationChannel, "type" | "name" | "config" | "enabled">;

export interface ChannelTestResult {
  ok: boolean;
  message: string;
}

export interface Matcher {
  name: string;
  op: "=" | "=~";
  value: string;
}

export interface Silence {
  id: string;
  matchers: Matcher[];
  starts_at: string;
  ends_at: string;
  /** May legitimately be `""` when no comment was provided. */
  comment: string;
  creator: string;
  created_at: string;
}

export type SilenceInput = Pick<Silence, "matchers" | "starts_at" | "ends_at" | "comment">;

export interface InhibitionRule {
  id: string;
  project_id?: string;
  source_matchers: Matcher[];
  target_matchers: Matcher[];
  equal_labels: string[];
  enabled: boolean;
  comment: string;
  created_at: string;
  updated_at: string;
}

export type InhibitionRuleInput = Pick<
  InhibitionRule,
  "source_matchers" | "target_matchers" | "equal_labels" | "enabled" | "comment"
>;

export type InhibitionRulePatch = Partial<InhibitionRuleInput>;

export type AlertStatus = "firing" | "resolved";

/** Client-side default page size when callers omit `limit`. */
export const DEFAULT_ALERT_EVENT_LIMIT = 100;

export interface AlertEventCursor {
  before_starts_at: string;
  before_id: string;
}

export interface AlertEventListQuery {
  status?: AlertStatus;
  inhibited?: boolean;
  fingerprint?: string;
  rule?: string;
  before_starts_at?: string;
  before_id?: string;
  limit?: number;
}

export interface AlertEvent {
  id: string;
  fingerprint: string;
  rule: string;
  status: AlertStatus;
  labels: Record<string, string>;
  annotations: Record<string, string>;
  starts_at: string;
  ends_at?: string;
  inhibited: boolean;
  updated_at: string;
}

/** Severity of an event, derived from its `severity` label (defaults to info). */
export function eventSeverity(e: AlertEvent): Severity {
  const s = e.labels.severity;
  return s === "critical" || s === "warning" || s === "info" ? s : "info";
}

/** Extracts the keyset cursor `(starts_at, id)` for requesting the next older page. */
export function alertEventCursorOf(event: AlertEvent): AlertEventCursor | null {
  if (!event.starts_at.trim() || !event.id.trim()) return null;
  return {
    before_starts_at: event.starts_at,
    before_id: event.id,
  };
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

function normalizeId(value: unknown, label: string): string {
  if (typeof value === "string" && value.trim() !== "") return value;
  if (typeof value === "number" && Number.isSafeInteger(value) && value > 0) {
    return String(value);
  }
  throw new TypeError(`${label} must be a non-empty string or positive integer`);
}

function assertString(value: unknown, label: string, allowEmpty = false): string {
  if (typeof value !== "string" || (!allowEmpty && value.trim() === "")) {
    throw new TypeError(`${label} must be a${allowEmpty ? "" : " non-empty"} string`);
  }
  return value;
}

function optionalString(value: unknown, label: string): string {
  if (value === undefined || value === null) return "";
  if (typeof value !== "string") {
    throw new TypeError(`${label} must be a string`);
  }
  return value;
}

function assertBoolean(value: unknown, label: string): boolean {
  if (typeof value !== "boolean") {
    throw new TypeError(`${label} must be a boolean`);
  }
  return value;
}

function normalizeStringRecord(value: unknown, label: string): Record<string, string> {
  if (value === undefined || value === null) return {};
  if (!isRecord(value)) {
    throw new TypeError(`${label} must be an object`);
  }
  return Object.fromEntries(
    Object.entries(value).map(([key, item]) => [
      key,
      typeof item === "string" ? item : Array.isArray(item) ? item.join(",") : String(item ?? ""),
    ]),
  );
}

function normalizeChannelType(value: unknown, label: string): ChannelType {
  const raw = assertString(value, label).trim().toLowerCase();
  const mapped = raw === "email" ? "smtp" : raw;
  if (!VALID_CHANNEL_TYPES.has(mapped)) {
    throw new TypeError(`${label} must be one of ${CHANNEL_TYPES.join(", ")}`);
  }
  return mapped as ChannelType;
}

/**
 * Validates and normalizes `GET /api/channels`, `POST /api/channels`, and
 * `PATCH /api/channels/:id` responses (`internal/gateway/alert_api.go`),
 * all returning redacted `config` for project members and admins.
 */
export function normalizeChannel(value: unknown): NotificationChannel {
  const raw = assertRecord(value, "notification channel");
  return {
    id: normalizeId(raw.id, "channel.id"),
    type: normalizeChannelType(raw.type, "channel.type"),
    name: assertString(raw.name, "channel.name"),
    config: normalizeStringRecord(raw.config, "channel.config"),
    enabled: assertBoolean(raw.enabled, "channel.enabled"),
    created_at: optionalString(raw.created_at, "channel.created_at"),
    updated_at: optionalString(raw.updated_at, "channel.updated_at"),
  };
}

export function normalizeChannelList(value: unknown): NotificationChannel[] {
  if (value === null || value === undefined) return [];
  if (!Array.isArray(value)) {
    throw new TypeError("channels response must be an array");
  }
  return value.map(normalizeChannel);
}

/** Validates `POST /api/channels/:id/test` HTTP 200 JSON (`channelTestResponse`). */
export function normalizeChannelTestResult(value: unknown): ChannelTestResult {
  const raw = assertRecord(value, "channel test response");
  return {
    ok: assertBoolean(raw.ok, "channel test.ok"),
    message: assertString(raw.message, "channel test.message", true),
  };
}

/** Validates `GET`/`POST`/`PATCH /api/alert-rules` (`alertRuleResponse`). */
export function normalizeAlertRule(value: unknown): AlertRule {
  const raw = assertRecord(value, "alert rule");
  const severityRaw = assertString(raw.severity, "alert rule.severity").trim().toLowerCase();
  if (!VALID_SEVERITIES.has(severityRaw)) {
    throw new TypeError(`alert rule.severity must be one of ${SEVERITIES.join(", ")}`);
  }
  const channelIDs = raw.channel_ids === undefined || raw.channel_ids === null
    ? []
    : Array.isArray(raw.channel_ids)
      ? raw.channel_ids.map((item, idx) => normalizeId(item, `alert rule.channel_ids[${idx}]`))
      : (() => {
        throw new TypeError("alert rule.channel_ids must be an array");
      })();
  const signal: AlertSignal = raw.signal === "logs" ? "logs" : "metrics";
  const evaluationInterval = optionalString(raw.evaluation_interval, "alert rule.evaluation_interval");
  const repeatInterval = optionalString(raw.repeat_interval, "alert rule.repeat_interval");

  return {
    id: normalizeId(raw.id, "alert rule.id"),
    name: assertString(raw.name, "alert rule.name"),
    signal,
    evaluation_engine: raw.evaluation_engine === "paused" ? "paused" : "native",
    expr: assertString(raw.expr, "alert rule.expr"),
    for: optionalString(raw.for, "alert rule.for"),
    evaluation_interval: evaluationInterval,
    effective_evaluation_interval:
      optionalString(raw.effective_evaluation_interval, "alert rule.effective_evaluation_interval") ||
      evaluationInterval ||
      DEFAULT_EVALUATION_INTERVAL[signal],
    repeat_interval: repeatInterval,
    effective_repeat_interval:
      optionalString(raw.effective_repeat_interval, "alert rule.effective_repeat_interval") ||
      repeatInterval ||
      DEFAULT_REPEAT_INTERVAL,
    severity: severityRaw as Severity,
    labels: normalizeStringRecord(raw.labels, "alert rule.labels"),
    annotations: normalizeStringRecord(raw.annotations, "alert rule.annotations"),
    enabled: assertBoolean(raw.enabled, "alert rule.enabled"),
    channel_ids: channelIDs,
    created_at: optionalString(raw.created_at, "alert rule.created_at"),
    updated_at: optionalString(raw.updated_at, "alert rule.updated_at"),
  };
}

export function normalizeAlertRuleList(value: unknown): AlertRule[] {
  if (value === null || value === undefined) return [];
  if (!Array.isArray(value)) {
    throw new TypeError("alert rules response must be an array");
  }
  return value.map(normalizeAlertRule);
}

function normalizeMatcherList(value: unknown, label: string): Matcher[] {
  if (!Array.isArray(value)) {
    throw new TypeError(`${label} must be an array`);
  }
  return value.map((entry, idx) => {
    const matcher = assertRecord(entry, `${label}[${idx}]`);
    const op = matcher.op;
    if (op !== "=" && op !== "=~") {
      throw new TypeError(`${label}[${idx}].op must be "=" or "=~"`);
    }
    return {
      name: assertString(matcher.name, `${label}[${idx}].name`),
      op,
      value: assertString(matcher.value, `${label}[${idx}].value`, true),
    };
  });
}

function normalizeOptionalStringArray(value: unknown, label: string): string[] {
  if (value === undefined || value === null) return [];
  if (!Array.isArray(value)) {
    throw new TypeError(`${label} must be an array`);
  }
  return value.map((item, idx) => assertString(item, `${label}[${idx}]`));
}

/**
 * Validates `GET`/`POST`/`PATCH /api/silences` (`silenceResponse`).
 * Explicitly permits empty `comment: ""` (and omitted `comment` -> `""`),
 * matching `alert.SilenceInput` where comment is optional.
 */
export function normalizeSilence(value: unknown): Silence {
  const raw = assertRecord(value, "silence");
  const matchers = normalizeMatcherList(raw.matchers, "silence.matchers");

  const creator = raw.creator !== undefined
    ? optionalString(raw.creator, "silence.creator")
    : optionalString(raw.created_by, "silence.created_by");

  return {
    id: normalizeId(raw.id, "silence.id"),
    matchers,
    starts_at: assertString(raw.starts_at, "silence.starts_at"),
    ends_at: assertString(raw.ends_at, "silence.ends_at"),
    comment: optionalString(raw.comment, "silence.comment"),
    creator,
    created_at: optionalString(raw.created_at, "silence.created_at"),
  };
}

export function normalizeSilenceList(value: unknown): Silence[] {
  if (value === null || value === undefined) return [];
  if (!Array.isArray(value)) {
    throw new TypeError("silences response must be an array");
  }
  return value.map(normalizeSilence);
}

/**
 * Validates `GET`/`POST`/`PATCH /api/inhibition-rules` (`meta.InhibitionRuleView`).
 *
 * Go serializes `meta.InhibitionRuleView` with `omitempty` on `enabled`,
 * `equal_labels`, `comment`, `created_at`, and `updated_at`, so a disabled
 * rule omits `"enabled"` (`undefined` -> `false`) and a rule with no equal
 * labels omits `"equal_labels"` (`undefined` -> `[]`).
 */
export function normalizeInhibitionRule(value: unknown): InhibitionRule {
  const raw = assertRecord(value, "inhibition rule");
  const enabled = raw.enabled === undefined
    ? false
    : assertBoolean(raw.enabled, "inhibition rule.enabled");
  const projectId = raw.project_id !== undefined && raw.project_id !== null
    ? normalizeId(raw.project_id, "inhibition rule.project_id")
    : undefined;

  return {
    id: normalizeId(raw.id, "inhibition rule.id"),
    ...(projectId !== undefined ? { project_id: projectId } : {}),
    source_matchers: normalizeMatcherList(raw.source_matchers, "inhibition rule.source_matchers"),
    target_matchers: normalizeMatcherList(raw.target_matchers, "inhibition rule.target_matchers"),
    equal_labels: normalizeOptionalStringArray(raw.equal_labels, "inhibition rule.equal_labels"),
    enabled,
    comment: optionalString(raw.comment, "inhibition rule.comment"),
    created_at: optionalString(raw.created_at, "inhibition rule.created_at"),
    updated_at: optionalString(raw.updated_at, "inhibition rule.updated_at"),
  };
}

export function normalizeInhibitionRuleList(value: unknown): InhibitionRule[] {
  if (value === null || value === undefined) return [];
  if (!Array.isArray(value)) {
    throw new TypeError("inhibition rules response must be an array");
  }
  return value.map(normalizeInhibitionRule);
}

/** Validates `GET /api/alerts` (`alertEventResponse`). */
export function normalizeAlertEvent(value: unknown): AlertEvent {
  const raw = assertRecord(value, "alert event");
  const status = raw.status;
  if (status !== "firing" && status !== "resolved") {
    throw new TypeError('alert event.status must be "firing" or "resolved"');
  }
  const labels = normalizeStringRecord(raw.labels, "alert event.labels");
  const annotations = normalizeStringRecord(raw.annotations, "alert event.annotations");
  const ruleField = raw.rule;
  const rule = typeof ruleField === "string"
    ? ruleField
    : isRecord(ruleField) && typeof ruleField.name === "string"
      ? ruleField.name
      : (labels.alertname ?? "");
  const fingerprint = assertString(raw.fingerprint, "alert event.fingerprint");
  const endsAt = raw.ends_at === undefined || raw.ends_at === null
    ? undefined
    : assertString(raw.ends_at, "alert event.ends_at", true);

  return {
    id: raw.id !== undefined && raw.id !== null ? normalizeId(raw.id, "alert event.id") : fingerprint,
    fingerprint,
    rule,
    status,
    labels,
    annotations,
    starts_at: assertString(raw.starts_at, "alert event.starts_at"),
    ...(endsAt ? { ends_at: endsAt } : {}),
    inhibited: raw.inhibited === true,
    updated_at: optionalString(raw.updated_at, "alert event.updated_at"),
  };
}

export function normalizeAlertEventList(value: unknown): AlertEvent[] {
  if (value === null || value === undefined) return [];
  if (!Array.isArray(value)) {
    throw new TypeError("alert events response must be an array");
  }
  return value.map(normalizeAlertEvent);
}
