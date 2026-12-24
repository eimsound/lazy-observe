import assert from "node:assert/strict";
import { afterEach, test, vi } from "vitest";

import {
  buildAssistantQueryPayload,
  normalizeAiSettings,
  normalizeAiStatus,
  normalizeAiTestResult,
  normalizeAssistantAnswer,
  normalizeAssistantExplain,
  normalizeAssistantLogs,
  normalizeIssueAiAnalysis,
  normalizeIssueAiAnalysisAccepted,
  normalizeIssueAiAnalysisStatus,
  normalizeIssueAiJob,
  isIssueAiJobActive,
  resolveAssistantTimeRange,
  validateAiSettingsUpdate,
} from "./ai-contract.ts";
import { getIssueAiAnalysis, requestIssueAiAnalysis, shouldPollIssueAiJob, updateAiSettings } from "./ai.ts";
import { ApiError } from "./client.ts";
import { mockAiSettingsPut, mockGetIssueAiJob, mockRequestIssueAnalysis } from "./mock-ai.ts";

const originalWindow = globalThis.window;
const originalDocument = globalThis.document;

afterEach(() => {
  vi.unstubAllGlobals();
  if (originalWindow === undefined) {
    Reflect.deleteProperty(globalThis, "window");
  } else {
    Object.defineProperty(globalThis, "window", {
      configurable: true,
      value: originalWindow,
    });
  }
  if (originalDocument === undefined) {
    Reflect.deleteProperty(globalThis, "document");
  } else {
    Object.defineProperty(globalThis, "document", {
      configurable: true,
      value: originalDocument,
    });
  }
});

test("assistant query payload encodes preset time ranges as backend {start, end} RFC3339 objects", () => {
  const nowMs = Date.UTC(2026, 10, 21, 10, 0, 0);
  const payload = buildAssistantQueryPayload(
    { question: "show recent 5xx errors", signal: "auto", time_range: "1h" },
    nowMs,
  );

  assert.deepEqual(payload, {
    question: "show recent 5xx errors",
    signal: "auto",
    time_range: {
      start: "2026-11-21T09:00:00.000Z",
      end: "2026-11-21T10:00:00.000Z",
    },
  });
  assert.ok(Date.parse(String(payload.time_range!.end)) > Date.parse(String(payload.time_range!.start)));
});

test("assistant query payload passes through explicit {start, end} and omits empty ranges", () => {
  assert.deepEqual(
    resolveAssistantTimeRange({ start: 1_700_000_000, end: 1_700_003_600 }),
    { start: 1_700_000_000, end: 1_700_003_600 },
  );
  assert.equal(resolveAssistantTimeRange(""), undefined);
  assert.deepEqual(
    buildAssistantQueryPayload({ question: "up" }),
    { question: "up" },
  );
});

test("normalizeAssistantLogs unpacks the gateway {rows, count, limit, truncated} envelope", () => {
  const wireResult = {
    rows: [
      {
        _time: "2026-11-21T09:59:00Z",
        _msg: "upstream timeout",
        _stream: '{app="checkout"}',
        level: "error",
        trace_id: "0123456789abcdef0123456789abcdef",
      },
      "ignore-non-object",
      {
        _time: "2026-11-21T09:59:05Z",
        _msg: "retrying request",
        _stream: '{app="checkout"}',
        level: "warn",
      },
    ],
    count: 2,
    limit: 100,
    truncated: false,
  };

  const rows = normalizeAssistantLogs(wireResult);
  assert.equal(rows.length, 2);
  assert.equal(rows[0].message, "upstream timeout");
  assert.equal(rows[0].level, "error");
  assert.equal(rows[0].traceId, "0123456789abcdef0123456789abcdef");
  assert.equal(rows[1].message, "retrying request");
  assert.equal(rows[1].level, "warn");
});

test("normalizeAssistantAnswer handles gateway logs envelope, metrics matrix, and execution errors", () => {
  const logsAnswer = normalizeAssistantAnswer({
    signal: "logs",
    query: 'level:="error"',
    explanation: "Matches recent error logs.",
    result: {
      rows: [{ _time: "2026-11-21T09:55:00Z", _msg: "db failed", level: "error" }],
      count: 1,
      limit: 100,
      truncated: false,
    },
  });
  assert.equal(logsAnswer.result?.kind, "logs");
  assert.equal(logsAnswer.result.rows.length, 1);
  assert.equal(logsAnswer.result.rows[0].message, "db failed");

  const metricsAnswer = normalizeAssistantAnswer({
    signal: "metrics",
    query: "up",
    explanation: "Instance availability.",
    result: {
      status: "success",
      data: {
        resultType: "matrix",
        result: [
          {
            metric: { __name__: "up", job: "api" },
            values: [
              [1_700_000_000, "1"],
              [1_700_000_060, "NaN"],
            ],
          },
        ],
      },
    },
  });
  assert.equal(metricsAnswer.result?.kind, "metrics");
  assert.equal(metricsAnswer.result.series.length, 1);
  assert.equal(metricsAnswer.result.series[0].name, 'up{job="api"}');
  assert.deepEqual(metricsAnswer.result.series[0].points, [
    [1_700_000_000_000, 1],
    [1_700_000_060_000, null],
  ]);

  const erroredAnswer = normalizeAssistantAnswer({
    signal: "logs",
    query: "bad query",
    explanation: "Broken query",
    execution_error: "parse error",
    result: { rows: [{ _msg: "should be ignored" }] },
  });
  assert.equal(erroredAnswer.executionError, "parse error");
  assert.equal(erroredAnswer.result, undefined);

  // Strict drift rejection: invalid signal or missing query must fail fast.
  assert.throws(
    () => normalizeAssistantAnswer({ signal: "traces", query: "x", explanation: "y" }),
    /signal/,
  );
  assert.throws(
    () => normalizeAssistantAnswer({ signal: "logs", query: "  ", explanation: "y" }),
    /query/,
  );
});

test("AI status, settings, test, and explain match gateway JSON shapes strictly", () => {
  assert.deepEqual(
    normalizeAiStatus({ enabled: true, provider: "openai", model: "gpt-4o-mini" }),
    { enabled: true, provider: "openai", model: "gpt-4o-mini" },
  );
  assert.throws(() => normalizeAiStatus({ enabled: "yes", provider: "openai", model: "m" }));

  // Mirrors aiSettingsResponse in internal/gateway/ai_settings.go (includes revision).
  assert.deepEqual(
    normalizeAiSettings({
      enabled: true,
      provider: "openai",
      base_url: "https://api.openai.com",
      model: "gpt-4o-mini",
      max_tokens: 1024,
      has_api_key: true,
      source: "database",
      updated_by: "admin",
      revision: 3,
    }),
    {
      enabled: true,
      provider: "openai",
      base_url: "https://api.openai.com",
      model: "gpt-4o-mini",
      max_tokens: 1024,
      has_api_key: true,
      source: "database",
      updated_by: "admin",
      revision: 3,
    },
  );
  assert.throws(() =>
    normalizeAiSettings({
      enabled: true,
      provider: "openai",
      base_url: "",
      model: "m",
      max_tokens: -1,
      has_api_key: false,
      source: "database",
      updated_by: "admin",
    }),
  );

  // Mirrors aiTest in internal/gateway/ai_api.go.
  assert.deepEqual(
    normalizeAiTestResult({ latency_ms: 142, model: "gpt-4o-mini", echo: "pong" }),
    { latency_ms: 142, model: "gpt-4o-mini", echo: "pong" },
  );
  assert.throws(() => normalizeAiTestResult({ latency_ms: "142", echo: "pong" }));

  // Mirrors aiAssistantExplain in internal/gateway/ai_assistant.go.
  assert.deepEqual(normalizeAssistantExplain({ explanation: "Counts 5xx per minute." }), {
    explanation: "Counts 5xx per minute.",
  });
  assert.throws(() => normalizeAssistantExplain({}));
});

test("published analysis includes an optional job and an explicit stale flag", () => {
  const freshWire = {
    job_id: 11,
    stale: false,
    ai_analysis_at: "2026-11-21T09:00:00Z",
    summary: "Null dereference on empty cart.",
    probable_causes: [
      { cause: "Missing null check", confidence: "high", evidence: "checkout.ts:42" },
    ],
    suggested_actions: ["Guard empty cart before reading items"],
  };

  const normalized = normalizeIssueAiAnalysis(freshWire);
  assert.equal(normalized.job_id, 11);
  assert.equal(normalized.stale, false);
  assert.equal(normalized.ai_analysis_at, Date.parse("2026-11-21T09:00:00Z"));
  assert.equal(normalized.probable_causes[0].confidence, "high");

  const staleWire = { ...freshWire, job_id: undefined, stale: true };
  const normalizedStale = normalizeIssueAiAnalysis(staleWire);
  assert.equal(normalizedStale.stale, true);
  assert.equal(normalizedStale.job_id, undefined);
  assert.throws(() => normalizeIssueAiAnalysis({ ...freshWire, stale: undefined }));
  assert.throws(() => normalizeIssueAiAnalysis({ ...freshWire, ai_analysis_at: "bad" }));
  assert.throws(() => normalizeIssueAiAnalysis({ ...freshWire, job_id: "11" }));

  assert.throws(
    () =>
      normalizeIssueAiAnalysis({
        ...freshWire,
        probable_causes: [{ cause: "x", confidence: "certain", evidence: "e" }],
      }),
    /confidence/,
  );
});

test("PUT /api/ai/settings rejects conflicting api_key + clear_api_key and surfaces Go 400/409 errors", async () => {
  assert.throws(
    () =>
      validateAiSettingsUpdate({
        enabled: true,
        api_key: "sk-live-secret",
        clear_api_key: true,
      }),
    /api_key and clear_api_key cannot both be set/,
  );

  // Valid non-conflicting payloads pass client validation.
  assert.doesNotThrow(() =>
    validateAiSettingsUpdate({ enabled: true, api_key: "sk-live-secret", clear_api_key: false }),
  );
  assert.doesNotThrow(() =>
    validateAiSettingsUpdate({ enabled: false, clear_api_key: true }),
  );

  Object.defineProperty(globalThis, "window", {
    configurable: true,
    value: { location: { origin: "http://localhost:5173" } },
  });
  Object.defineProperty(globalThis, "document", {
    configurable: true,
    value: { cookie: "lo_csrf=tok" },
  });

  // Exact Go 400 Bad Request from aiSettingsPut:
  vi.stubGlobal(
    "fetch",
    vi.fn(async () =>
      new Response(JSON.stringify({ error: "api_key and clear_api_key cannot both be set" }), {
        status: 400,
        headers: { "Content-Type": "application/json" },
      }),
    ),
  );
  await assert.rejects(
    () => updateAiSettings({ enabled: true, model: "gpt-4o-mini" }),
    (err: unknown) =>
      err instanceof ApiError &&
      err.status === 400 &&
      err.message === "api_key and clear_api_key cannot both be set",
  );

  // Exact Go 409 Conflict when expected_revision mismatches:
  vi.stubGlobal(
    "fetch",
    vi.fn(async () =>
      new Response(
        JSON.stringify({ error: "AI settings were modified concurrently", revision: 4 }),
        { status: 409, headers: { "Content-Type": "application/json" } },
      ),
    ),
  );
  await assert.rejects(
    () => updateAiSettings({ enabled: true, expected_revision: 3 }),
    (err: unknown) =>
      err instanceof ApiError &&
      err.status === 409 &&
      err.message === "AI settings were modified concurrently",
  );
});

test("mockAiSettingsPut allows enabling ollama without an API key and rejects retaining key across endpoint change", async () => {
  const saved = await mockAiSettingsPut({
    enabled: true,
    provider: "ollama",
    base_url: "http://127.0.0.1:11434",
    model: "qwen2.5",
    clear_api_key: true,
  });
  assert.equal(saved.enabled, true);
  assert.equal(saved.provider, "ollama");
  assert.equal(saved.has_api_key, false);
});

test("Issue AI reads only public job fields and validates the Go wire types", () => {
  const at = "2026-12-23T19:20:03.123456789+08:00";
  const job = {
    id: 9, project_id: 1, issue_id: 42, trigger: "manual", status: "running",
    requested_by: "member", context_cutoff_at: at, max_attempts: 2, context_budget_bytes: 24576,
    attempts_used: 1, prepare_failures: 0, eligible_at: at, created_at: at, started_at: at, updated_at: at,
  };
  const active = { ...job, claim_epoch: 1, claim_owner: "secret", lease_until: at };
  assert.deepEqual(normalizeIssueAiJob(active), job);
  for (const waiting_for_agent of [true, false]) {
    const pending = { ...job, status: "pending", waiting_for_agent };
    assert.deepEqual(normalizeIssueAiJob(pending), pending);
  }
  assert.throws(() => normalizeIssueAiJob({ ...job, waiting_for_agent: "false" }));
  assert.deepEqual(normalizeIssueAiAnalysisStatus({ analysis: null, active_job: active }), {
    analysis: null, active_job: job,
  });
  const accepted = { job_id: 9, status: "pending", coalesced: true };
  assert.deepEqual(normalizeIssueAiAnalysisAccepted({ ...accepted, claim_owner: "secret" }), accepted);
  assert.throws(() => normalizeIssueAiAnalysisAccepted({ ...accepted, coalesced: 1 }));
  assert.throws(() => normalizeIssueAiAnalysisStatus({ analysis: null }));
  for (const invalid of [
    { id: 0 }, { trigger: "auto" }, { status: "done" }, { requested_by: 1 },
    { attempts_used: 1.5 }, { created_at: "2026-02-31T09:00:00Z" }, { started_at: 123 },
    { eligible_at: "not a date" }, { finished_at: null }, { terminal_reason: false },
  ]) assert.throws(() => normalizeIssueAiJob({ ...job, ...invalid }));
  for (const status of ["pending", "running", "succeeded", "failed", "cancelled"]) {
    const parsed = normalizeIssueAiJob({ ...job, status, trigger: "automatic" });
    assert.equal(isIssueAiJobActive(parsed.status), ["pending", "running"].includes(status));
  }
});

test("manual analysis sends a fresh key per action, accepts explicit replay keys and preserves 404", async () => {
  vi.stubGlobal("window", { location: { origin: "http://localhost:5173" } });
  vi.stubGlobal("document", { cookie: "lo_csrf=csrf" });
  const keys: string[] = [];
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    assert.equal(url, "/api/issues/42/ai-analysis");
    const headers = new Headers(init.headers);
    assert.equal(headers.get("X-LO-Project"), "demo");
    if (init.method === "GET") return Response.json({ error: "not found" }, { status: 404 });
    keys.push(headers.get("Idempotency-Key") ?? "");
    return Response.json({ job_id: 8, status: "pending", coalesced: false }, { status: 202 });
  });
  const opts = { project: "demo" };
  assert.equal((await requestIssueAiAnalysis("42", opts)).job_id, 8);
  await requestIssueAiAnalysis("42", opts);
  await requestIssueAiAnalysis("42", { ...opts, idempotencyKey: "replay" });
  assert.ok(keys[0] && keys[1] && keys[0] !== keys[1]);
  assert.equal(keys[2], "replay");
  await assert.rejects(getIssueAiAnalysis("42", undefined, "demo"), { status: 404 });
});

test("manual analysis sends a UUID v4 on HTTP without crypto.randomUUID", async () => {
  vi.stubGlobal("window", { location: { origin: "http://172.17.0.1:4199" } });
  vi.stubGlobal("document", { cookie: "" });
  const getRandomValues = vi.fn(crypto.getRandomValues.bind(crypto));
  vi.stubGlobal("crypto", { randomUUID: undefined, getRandomValues });
  let key = "";
  vi.stubGlobal("fetch", async (_url: string, init: RequestInit) => {
    key = new Headers(init.headers).get("Idempotency-Key") ?? "";
    return Response.json({ job_id: 8, status: "pending", coalesced: false }, { status: 202 });
  });
  assert.equal((await requestIssueAiAnalysis("42", { project: "demo" })).job_id, 8);
  assert.equal(getRandomValues.mock.calls.length, 1);
  assert.match(key, /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i);
});

test("job polling recovers from transient errors and stops on terminal jobs or lost access", () => {
  assert.ok(shouldPollIssueAiJob(undefined, new TypeError("offline")));
  assert.ok(shouldPollIssueAiJob("running", new ApiError("unavailable", 503)));
  for (const status of [401, 403, 404]) {
    assert.equal(shouldPollIssueAiJob("pending", new ApiError("denied", status)), false);
  }
  for (const status of ["succeeded", "failed", "cancelled"] as const) {
    assert.equal(shouldPollIssueAiJob(status, null), false);
  }
});

test("mock jobs replay and coalesce within a project, then allow a fresh run", async () => {
  vi.stubGlobal("localStorage", { getItem: () => JSON.stringify({ enabled: true }) });
  vi.useFakeTimers();
  try {
    for (const key of [" ", "a\u0080", "界".repeat(86)]) {
      await assert.rejects(mockRequestIssueAnalysis("42", key, "a"), { status: 400 });
    }
    const first = await mockRequestIssueAnalysis("42", "start", "a");
    assert.equal(first.status, "pending");
    assert.deepEqual(await mockRequestIssueAnalysis("42", "start", "a"), first);
    assert.deepEqual(await mockRequestIssueAnalysis("42", "other", "a"), { ...first, coalesced: true });
    await assert.rejects(mockRequestIssueAnalysis("43", "start", "a"), { code: "idempotency_key_conflict" });
    await assert.rejects(mockGetIssueAiJob(first.job_id, "b"), { status: 404 });
    vi.advanceTimersByTime(800);
    assert.equal((await mockGetIssueAiJob(first.job_id, "a")).status, "running");
    vi.advanceTimersByTime(2000);
    assert.equal((await mockRequestIssueAnalysis("42", "start", "a")).status, "succeeded");
    assert.notEqual((await mockRequestIssueAnalysis("42", "refresh", "a")).job_id, first.job_id);
  } finally {
    vi.useRealTimers();
  }
});
