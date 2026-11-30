import { apiGet, apiSend, API_ROOT, IS_MOCK } from "./client";
import dayjs from "../dayjs.ts";
import {
  PROJECT_SCOPES,
  buildCreateUserAPITokenPayload,
  normalizeIssuedUserAPIToken,
  normalizeUserAPITokenList,
  resolveUserTokenSnippetSlug,
  type CreateUserAPITokenInput,
  type IssuedUserAPIToken,
  type ProjectScope,
  type UserAPIToken,
} from "./user-api-tokens-contract";

export {
  PROJECT_SCOPES,
  buildCreateUserAPITokenPayload,
  normalizeIssuedUserAPIToken,
  normalizeUserAPITokenList,
  resolveUserTokenSnippetSlug,
};
export type { CreateUserAPITokenInput, IssuedUserAPIToken, ProjectScope, UserAPIToken };

const MOCK_USER_TOKENS_KEY = "lo-mock-user-tokens";

const mockTokens: UserAPIToken[] = [];
let mockSeedLoaded = false;
let nextMockTokenID = 1;

function ensureMockTokensLoaded(): void {
  if (mockSeedLoaded) return;
  mockSeedLoaded = true;
  try {
    const raw = globalThis.localStorage?.getItem(MOCK_USER_TOKENS_KEY);
    if (!raw) return;
    const parsed = normalizeUserAPITokenList(JSON.parse(raw));
    mockTokens.push(...parsed);
    for (const token of parsed) {
      const numeric = Number(token.id);
      if (Number.isSafeInteger(numeric) && numeric >= nextMockTokenID) {
        nextMockTokenID = numeric + 1;
      }
    }
  } catch {
    /* ignore malformed mock seed */
  }
}

function persistMockTokens(): void {
  try {
    if (globalThis.localStorage?.getItem(MOCK_USER_TOKENS_KEY) !== null) {
      globalThis.localStorage.setItem(MOCK_USER_TOKENS_KEY, JSON.stringify(mockTokens));
    }
  } catch {
    /* ignore unavailable storage */
  }
}

/**
 * Mirrors the fail-closed cascade when a project is deleted in mock mode:
 * removes the deleted project ID from every `selected_projects` token.
 */
export function pruneDeletedProjectFromMockUserTokens(projectId: number): void {
  ensureMockTokensLoaded();
  if (!Number.isSafeInteger(projectId) || projectId <= 0) return;
  for (const token of mockTokens) {
    if (token.project_scope === "selected_projects") {
      token.project_ids = token.project_ids.filter((id) => id !== projectId);
    }
  }
  persistMockTokens();
}

export async function listUserAPITokens(signal?: AbortSignal): Promise<UserAPIToken[]> {
  if (IS_MOCK) {
    ensureMockTokensLoaded();
    return mockTokens.map((t) => ({ ...t, project_ids: [...t.project_ids] }));
  }
  return normalizeUserAPITokenList(await apiGet<unknown>("/auth/tokens", { base: API_ROOT, signal }));
}

export async function createUserAPIToken(
  input: CreateUserAPITokenInput,
): Promise<IssuedUserAPIToken> {
  const payload = buildCreateUserAPITokenPayload(input);
  if (IS_MOCK) {
    ensureMockTokensLoaded();
    const value = `lou_mock_${String(nextMockTokenID).padStart(8, "0")}`;
    const token: IssuedUserAPIToken = {
      id: String(nextMockTokenID++),
      name: payload.name,
      prefix: value.slice(0, 12),
      created_at: dayjs().toISOString(),
      last_used_at: null,
      revoked: false,
      project_scope: payload.project_scope,
      project_ids: [...payload.project_ids],
      value,
    };
    mockTokens.push({
      id: token.id,
      name: token.name,
      prefix: token.prefix,
      created_at: token.created_at,
      last_used_at: token.last_used_at,
      revoked: token.revoked,
      project_scope: token.project_scope,
      project_ids: [...token.project_ids],
    });
    persistMockTokens();
    return token;
  }
  return normalizeIssuedUserAPIToken(
    await apiSend<unknown>("POST", "/auth/tokens", payload, { base: API_ROOT }),
  );
}

export async function revokeUserAPIToken(tokenId: string): Promise<void> {
  if (IS_MOCK) {
    ensureMockTokensLoaded();
    const token = mockTokens.find((item) => item.id === tokenId);
    if (token) {
      token.revoked = true;
      persistMockTokens();
    }
    return;
  }
  await apiSend<void>("DELETE", `/auth/tokens/${tokenId}`, undefined, { base: API_ROOT });
}
