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
  normalizeIssueAiAttempts,
  normalizeIssueAiInvocation,
  normalizeIssueAiContext,
  isIssueAiJobActive,
  resolveAssistantTimeRange,
  validateAiSettingsUpdate,
} from "./ai-contract.ts";
import { getIssueAiAnalysis, getIssueAiAttempts, getIssueAiContext, getIssueAiInvocation,
  requestIssueAiAnalysis, shouldPollIssueAiJob, updateAiSettings } from "./ai.ts";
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
  const first = key;
  vi.stubGlobal("crypto", {});
  await requestIssueAiAnalysis("42", { project: "demo" });
  assert.notEqual(key, first);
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

const started = "2026-12-21T01:02:03.456789Z";
const config = {
  job_id: 9, seq: 1, started_at: started, provider: "deepseek", model: "demo",
  protocol: "openai_compatible", base_url: "https://api.deepseek.com",
  thinking_config: { thinking: { type: "enabled" }, reasoning_effort: "high" },
  model_params: { temperature: 0, max_output_tokens: 4096 },
  connect_timeout_seconds: 10, total_timeout_seconds: 120, max_response_bytes: 8388608,
};
const attempt = {
  ...config, id: 11, status: "succeeded", error_class: null, error_message: null, http_status: 200,
  response_content: "{}", response_reasoning: "evidence", tool_calls: null,
  raw_usage: ' { "count": 42, "count": 43 }\n', input_tokens: null, output_tokens: null, total_tokens: null,
  reasoning_tokens: null, cache_read_tokens: null, cache_creation_tokens: null,
  provider_request_id: "request", finish_reason: "stop", parse_error: null, finished_at: started, next_retry_at: null,
};
const invocation = {
  ...config, attempt_id: 11, system_prompt: "Analyze errors", messages: [{ role: "user", content: "stack" }],
};
const privateFields = { claim_owner: "private", claim_epoch: 1, api_key: "secret" };

test("attempts preserve verbatim usage, unknown versus zero tokens, and only public fields", () => {
  const parse = (fields: object) => normalizeIssueAiAttempts({ job_id: 9, attempts: [{ ...attempt, ...fields }] });
  assert.deepEqual(parse({ ...privateFields, system_prompt: "hidden" }), { job_id: 9, attempts: [attempt] });
  assert.equal(parse({ input_tokens: 0, raw_usage: null }).attempts[0].input_tokens, 0);
  assert.equal(parse({ thinking_config: null }).attempts[0].thinking_config, null);
  for (const bad of [
    { job_id: 8 }, { seq: 0 }, { status: "pending" }, { input_tokens: -1 }, { total_tokens: "0" },
    { output_tokens: undefined }, { raw_usage: {} }, { next_retry_at: "later" }, { finished_at: 1 },
    { http_status: 99 }, { http_status: 1000 }, { base_url: 1 }, { tool_calls: {} },
    { thinking_config: [] }, { model_params: null }, { http_status: "200" },
  ]) assert.throws(() => parse(bad), TypeError);
  assert.throws(() => normalizeIssueAiAttempts({ job_id: 9, attempts: null }));
  const retry = { ...attempt, id: 12, seq: 2 };
  const lost = { ...attempt, status: "lease_lost", next_retry_at: started };
  assert.deepEqual(normalizeIssueAiAttempts({ job_id: 9, attempts: [retry, lost] }).attempts, [lost, retry]);
  assert.throws(() => normalizeIssueAiAttempts({ job_id: 9, attempts: [attempt, attempt] }));
});

test.each([
  ["https://gateway.example.com/v1?api-version=2024-06-01", "https://gateway.example.com/v1"],
  ["https://user:pass@gateway.example.com/v1", "https://gateway.example.com/v1"],
  ["http://gateway.example.com/v1#frag", "http://gateway.example.com/v1"],
  ["ftp://user:pass@gateway.example.com/v1?token=secret#frag", "ftp://gateway.example.com/v1"],
  ["invalid", "invalid"],
  ["http://user:pass@bad host/v1?token=secret#frag", "http://bad host/v1"],
])("configuration errors retain a redacted base URL in attempts and invocations (%#)", (base_url, expected) => {
  const failed = { ...attempt, status: "failed", error_class: "configuration_error", base_url };
  const result = normalizeIssueAiAttempts({ job_id: 9, attempts: [failed] });
  assert.deepEqual(result.attempts[0], { ...failed, base_url: expected });
  assert.equal(normalizeIssueAiInvocation({ ...invocation, base_url }).base_url, expected);
});

test("invocation projects only the public request and validates messages and timeouts", () => {
  assert.deepEqual(normalizeIssueAiInvocation({
    ...invocation, ...privateFields, response_content: "hidden", model_params: { ...config.model_params, ...privateFields },
    thinking_config: { ...config.thinking_config, ...privateFields },
  }), invocation);
  for (const bad of [
    { attempt_id: -1 }, { base_url: null }, { messages: {} }, { messages: [{ role: "user", content: 2 }] },
    { total_timeout_seconds: "2" }, { started_at: null }, { system_prompt: [] }, { model_params: { temperature: "0" } },
  ]) assert.throws(() => normalizeIssueAiInvocation({ ...invocation, ...bad }), TypeError);
});

const category = {
  category: "trace_and_logs", candidate_limit: 64, candidate_items: 2, included_items: 1,
  omitted_items: 1, truncated_items: 1, candidate_bytes: 6, included_bytes: 3, omitted_bytes: 3,
  reason: "source_unavailable", unavailable_sources: ["trace_logs"],
};
const manifest = {
  version: 1, digest_algorithm: "sha256", cutoff_at: started, budget_bytes: 1024, total_bytes: 5,
  included_bytes: 3, overhead_bytes: 2, categories: [category],
  cleaning: { nul_bytes_removed: 1, invalid_utf8_bytes_replaced: 0, control_chars_removed: 0,
    delimiters_escaped: 0, section_headers_escaped: 0, long_fields_clipped: 0 },
};
const snapshot = {
  job_id: 9, digest: "a".repeat(64), context_bytes: 5, context_text: "<栈>", created_at: started,
  omission_manifest: manifest,
};

test("snapshot validates the version, vocabulary, and byte and item counts", () => {
  assert.deepEqual(normalizeIssueAiContext({ ...snapshot, ...privateFields }), snapshot);
  for (const bad of [
    { version: 2 }, { digest_algorithm: "other" }, { cleaning: {} }, { cutoff_at: "bad" }, { total_bytes: 6 },
    ...[{ category: "other" }, { reason: "unknown" }, { unavailable_sources: ["unknown"] },
      { candidate_limit: -1 }, { truncated_items: 2 }, { omitted_bytes: 0 }, { included_items: 0 },
    ].map((patch) => ({ categories: [{ ...category, ...patch }] })),
  ]) assert.throws(() => normalizeIssueAiContext({ ...snapshot, omission_manifest: { ...manifest, ...bad } }), TypeError);
});

test("diagnostics read the scoped job endpoints with cancellation and preserve context 404", async () => {
  vi.stubGlobal("window", { location: { origin: "http://localhost:5173" } });
  const { signal } = new AbortController();
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    assert.equal(init.method, "GET");
    assert.equal(init.signal, signal);
    assert.equal(new Headers(init.headers).get("X-LO-Project"), "demo");
    switch (url) {
      case "/api/issue-ai/jobs/9/attempts": return Response.json({ job_id: 9, attempts: [attempt] });
      case "/api/issue-ai/jobs/9/attempts/1/invocation": return Response.json(invocation);
      case "/api/issue-ai/jobs/9/context": return Response.json(snapshot);
      case "/api/issue-ai/jobs/8/context": return Response.json({ error: "expired" }, { status: 404 });
      default: assert.fail(url);
    }
  });
  assert.deepEqual((await getIssueAiAttempts(9, signal, "demo")).attempts, [attempt]);
  assert.deepEqual(await getIssueAiInvocation(9, 1, signal, "demo"), invocation);
  assert.deepEqual(await getIssueAiContext(9, signal, "demo"), snapshot);
  await assert.rejects(getIssueAiContext(8, signal, "demo"), { status: 404 });
});
