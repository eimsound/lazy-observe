import { ApiError, apiGet, apiSend, IS_MOCK, API_ROOT } from "./client";
import {
  normalizeAiAgentTokens, normalizeCreatedAiAgentToken, normalizeAiAgents, normalizeProjectAiConfig,
  type ProjectAiConfig, type ProjectAiConfigUpdate, type AiAgentToken, type CreatedAiAgentToken, type AiAgent,
  AI_CONFIDENCES,
  buildAssistantQueryPayload,
  normalizeAiSettings,
  normalizeAiStatus,
  normalizeAiTestResult,
  normalizeAssistantAnswer,
  normalizeAssistantExplain,
  normalizeIssueAiAnalysisStatus,
  normalizeIssueAiAnalysisAccepted,
  normalizeIssueAiJob,
  normalizeIssueAiAttempts,
  normalizeIssueAiInvocation,
  normalizeIssueAiContext,
  isIssueAiJobActive,
  validateAiSettingsUpdate,
  type AiConfidence,
  type AiSettings,
  type AiSettingsUpdate,
  type AiSignal,
  type AiStatus,
  type AiTestResult,
  type AssistantAnswer,
  type AssistantQueryRequest,
  type AssistantResult,
  type AssistantTimeRange,
  type IssueAiAnalysis,
  type IssueAiAnalysisStatus,
  type IssueAiAnalysisAccepted,
  type IssueAiJob,
  type ProbableCause,
} from "./ai-contract";

// Mock data is only for VITE_MOCK builds; load it lazily so it never ships with real chunks.
const loadMockAi = () => import("./mock-ai");

export type {
  ProviderFieldSpec, ProjectAiConfig, ProjectAiConfigUpdate, AiAgentToken, CreatedAiAgentToken, AiAgent,
  IssueAiAttempt, IssueAiAttemptsResponse, IssueAiAttemptInvocation, IssueAiContextSnapshot,
  IssueAiContextOmissionManifest, IssueAiContextCategoryManifest, IssueAiContextCleaningSummary,
} from "./ai-contract";
export { AI_CONFIDENCES, isIssueAiJobActive };
export type {
  AiConfidence,
  AiSettings,
  AiSettingsUpdate,
  AiSignal,
  AiStatus,
  AiTestResult,
  AssistantAnswer,
  AssistantQueryRequest,
  AssistantResult,
  AssistantTimeRange,
  IssueAiAnalysis,
  IssueAiAnalysisStatus,
  IssueAiAnalysisAccepted,
  IssueAiJob,
  ProbableCause,
};

/**
 * AI features API. All endpoints live under /api (platform scope, not /api/v1):
 *   GET  /api/ai/status                       -> { enabled, provider, model }
 *   POST /api/ai/test           (admin)       -> AiTestResult (409 when disabled)
 *   POST /api/ai/assistant/query              -> generated query + explanation + inline result
 *   POST /api/ai/assistant/explain            -> { explanation }
 *   GET  /api/issues/:id/ai-analysis          -> latest analysis and active job
 *   POST /api/issues/:id/ai-analysis          -> accepted job
 *   GET  /api/issue-ai/jobs/:job_id           -> job status
 */

/** Providers the admin UI offers; each has a default base URL. */
export const AI_PROVIDERS: { id: string; label: string; defaultBaseUrl: string }[] = [
  { id: "openai", label: "OpenAI", defaultBaseUrl: "https://api.openai.com" },
  { id: "deepseek", label: "DeepSeek", defaultBaseUrl: "https://api.deepseek.com" },
  { id: "anthropic", label: "Anthropic", defaultBaseUrl: "https://api.anthropic.com" },
  { id: "ollama", label: "Ollama", defaultBaseUrl: "http://127.0.0.1:11434" },
];

export function providerDefaultBaseUrl(provider: string): string {
  return AI_PROVIDERS.find((p) => p.id === provider)?.defaultBaseUrl ?? "";
}

export async function getAiStatus(signal?: AbortSignal): Promise<AiStatus> {
  if (IS_MOCK) return (await loadMockAi()).mockAiStatus();
  return normalizeAiStatus(await apiGet<unknown>("/ai/status", { base: API_ROOT, signal }));
}

// Only stable gateway categories are safe to display. Never propagate an upstream error body.
function connectivityError(body: unknown, status: number) {
  const error = new ApiError("AI connectivity test failed", status);
  const raw = body as { executed_from?: unknown; kind?: unknown } | null;
  if (raw?.executed_from === "gateway") {
    error.executed_from = raw.executed_from;
    if (typeof raw.kind === "string" && [
      "invalid_invocation", "outbound_blocked", "connect_timeout", "total_timeout", "canceled",
      "network", "http_error", "response_too_large", "malformed_response", "timeout",
      "unauthorized", "rate_limited", "context_too_long", "provider", "protocol",
    ].includes(raw.kind)) error.kind = raw.kind;
  }
  return error;
}

export async function testAi(): Promise<AiTestResult> {
  if (IS_MOCK) return (await loadMockAi()).mockAiTest();
  return normalizeAiTestResult(
    await apiSend<unknown>("POST", "/ai/test", undefined, { base: API_ROOT, parseError: connectivityError }),
  );
}

/** Admin: read the persisted AI configuration (never includes the key). */
export async function getAiSettings(signal?: AbortSignal): Promise<AiSettings> {
  if (IS_MOCK) return (await loadMockAi()).mockAiSettingsGet();
  return normalizeAiSettings(await apiGet<unknown>("/ai/settings", { base: API_ROOT, signal }));
}

/** Admin: save the AI configuration; the provider client hot-swaps server-side. */
export async function updateAiSettings(req: AiSettingsUpdate): Promise<AiSettings> {
  validateAiSettingsUpdate(req);
  if (IS_MOCK) return (await loadMockAi()).mockAiSettingsPut(req);
  return normalizeAiSettings(await apiSend<unknown>("PUT", "/ai/settings", req, { base: API_ROOT }));
}

export async function getProjectAiConfig(projectId: string, signal?: AbortSignal): Promise<ProjectAiConfig> {
  const result = IS_MOCK
    ? await (await loadMockAi()).mockProjectAiConfig(projectId)
    : await apiGet(`/projects/${encodeURIComponent(projectId)}/ai-config`, { base: API_ROOT, signal });
  return normalizeProjectAiConfig(result);
}

export async function updateProjectAiConfig(projectId: string, req: ProjectAiConfigUpdate): Promise<ProjectAiConfig> {
  const limit = req.automatic_daily_limit;
  if (limit !== undefined && (!Number.isSafeInteger(limit) || limit < 1 || limit > 10000)) {
    throw new TypeError("Invalid automatic_daily_limit");
  }
  const result = IS_MOCK
    ? await (await loadMockAi()).mockProjectAiConfig(projectId, req)
    : await apiSend("PUT", `/projects/${encodeURIComponent(projectId)}/ai-config`, req);
  return normalizeProjectAiConfig(result);
}

export async function listAiAgentTokens(signal?: AbortSignal): Promise<AiAgentToken[]> {
  const tokens = IS_MOCK ? await (await loadMockAi()).mockAiAgentTokens()
    : await apiGet("/ai/agent-tokens", { base: API_ROOT, signal });
  return normalizeAiAgentTokens(tokens);
}

export async function createAiAgentToken(name: string): Promise<CreatedAiAgentToken> {
  const token = IS_MOCK ? await (await loadMockAi()).mockCreateAiAgentToken(name)
    : await apiSend("POST", "/ai/agent-tokens", { name });
  return normalizeCreatedAiAgentToken(token);
}

export async function revokeAiAgentToken(tokenId: number): Promise<void> {
  if (!Number.isSafeInteger(tokenId) || tokenId <= 0) throw new TypeError("Invalid token ID");
  if (IS_MOCK) return (await loadMockAi()).mockRevokeAiAgentToken(tokenId);
  return apiSend("DELETE", `/ai/agent-tokens/${tokenId}`);
}

export async function listAiAgents(signal?: AbortSignal): Promise<AiAgent[]> {
  const agents = IS_MOCK ? await (await loadMockAi()).mockAiAgents()
    : await apiGet("/ai/agents", { base: API_ROOT, signal });
  return normalizeAiAgents(agents);
}

export async function assistantQuery(
  req: AssistantQueryRequest,
  signal?: AbortSignal,
  project?: string,
): Promise<AssistantAnswer> {
  if (IS_MOCK) return (await loadMockAi()).mockAssistantQuery(req);
  const payload = buildAssistantQueryPayload(req);
  const wire = await apiSend<unknown>(
    "POST",
    "/ai/assistant/query",
    payload,
    { base: API_ROOT, signal, project },
  );
  return normalizeAssistantAnswer(wire);
}

export async function assistantExplain(
  req: { signal: "metrics" | "logs"; query: string; stats?: Record<string, unknown> },
  project?: string,
): Promise<{ explanation: string }> {
  if (IS_MOCK) return (await loadMockAi()).mockAssistantExplain(req);
  return normalizeAssistantExplain(
    await apiSend<unknown>("POST", "/ai/assistant/explain", req, {
      base: API_ROOT,
      project,
    }),
  );
}

export async function getIssueAiAnalysis(
  id: string,
  signal?: AbortSignal,
  project?: string,
): Promise<IssueAiAnalysisStatus> {
  if (IS_MOCK) return (await loadMockAi()).mockGetIssueAnalysis(id, project);
  const raw = await apiGet<unknown>(`/issues/${encodeURIComponent(id)}/ai-analysis`, {
    base: API_ROOT, signal, project,
  });
  return normalizeIssueAiAnalysisStatus(raw);
}

function issueAiIdempotencyKey(): string {
  const crypto = globalThis.crypto;
  if (crypto?.randomUUID) return crypto.randomUUID();
  // Plain HTTP origins still expose getRandomValues. The legacy fallback is
  // only for deduplicating actions in runtimes without Web Crypto.
  const bytes = new Uint8Array(16);
  if (typeof crypto?.getRandomValues === "function") {
    crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) bytes[i] = Math.floor(Math.random() * 256);
  }

  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join("-");
}

export async function requestIssueAiAnalysis(
  id: string,
  opts: { idempotencyKey?: string; project?: string } = {},
): Promise<IssueAiAnalysisAccepted> {
  const key = opts.idempotencyKey ?? issueAiIdempotencyKey();
  if (IS_MOCK) return (await loadMockAi()).mockRequestIssueAnalysis(id, key, opts.project);
  const raw = await apiSend<unknown>(
    "POST",
    `/issues/${encodeURIComponent(id)}/ai-analysis`,
    undefined,
    { base: API_ROOT, headers: { "Idempotency-Key": key }, project: opts.project },
  );
  return normalizeIssueAiAnalysisAccepted(raw);
}

export function shouldPollIssueAiJob(status: IssueAiJob["status"] | undefined, error: unknown): boolean {
  if (error instanceof ApiError && [401, 403, 404].includes(error.status)) return false;
  return status === undefined || isIssueAiJobActive(status);
}

export async function getIssueAiJob(
  jobId: number | string,
  signal?: AbortSignal,
  project?: string,
): Promise<IssueAiJob> {
  if (IS_MOCK) return (await loadMockAi()).mockGetIssueAiJob(jobId, project);
  const raw = await apiGet<unknown>(`/issue-ai/jobs/${encodeURIComponent(jobId)}`, {
    base: API_ROOT, signal, project,
  });
  return normalizeIssueAiJob(raw);
}

export async function getIssueAiAttempts(jobId: number | string, signal?: AbortSignal, project?: string) {
  const raw = IS_MOCK
    ? await (await loadMockAi()).mockGetIssueAiAttempts(jobId, project)
    : await apiGet<unknown>(`/issue-ai/jobs/${encodeURIComponent(jobId)}/attempts`, { base: API_ROOT, signal, project });
  return normalizeIssueAiAttempts(raw);
}

export async function getIssueAiInvocation(jobId: number | string, seq: number, signal?: AbortSignal, project?: string) {
  const raw = IS_MOCK
    ? await (await loadMockAi()).mockGetIssueAiInvocation(jobId, seq, project)
    : await apiGet<unknown>(`/issue-ai/jobs/${encodeURIComponent(jobId)}/attempts/${seq}/invocation`, {
      base: API_ROOT, signal, project,
    });
  return normalizeIssueAiInvocation(raw);
}

export async function getIssueAiContext(jobId: number | string, signal?: AbortSignal, project?: string) {
  const raw = IS_MOCK
    ? await (await loadMockAi()).mockGetIssueAiContext(jobId, project)
    : await apiGet<unknown>(`/issue-ai/jobs/${encodeURIComponent(jobId)}/context`, { base: API_ROOT, signal, project });
  return normalizeIssueAiContext(raw);
}
