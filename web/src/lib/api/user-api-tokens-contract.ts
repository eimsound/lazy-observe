import type { Project } from "./projects-contract.ts";

/**
 * Strict wire-contract normalizers for Personal API Token (`lou_`) endpoints
 * (`internal/gateway/api.go`: `userAPITokenResponse`, `issuedUserAPITokenResponse`,
 * `createCurrentUserToken`).
 *
 * Kept free of Vite/React imports so contract tests run directly under Vitest.
 */

export type ProjectScope = "all_accessible" | "selected_projects";

export const PROJECT_SCOPES: ProjectScope[] = ["all_accessible", "selected_projects"];

export interface UserAPIToken {
  id: string;
  name: string;
  prefix: string;
  created_at: string;
  last_used_at: string | null;
  revoked: boolean;
  project_scope: ProjectScope;
  project_ids: number[];
}

export interface IssuedUserAPIToken extends UserAPIToken {
  value: string;
}

export interface CreateUserAPITokenInput {
  name: string;
  project_scope?: ProjectScope;
  project_ids?: number[];
}

export interface CreateUserAPITokenPayload {
  name: string;
  project_scope: ProjectScope;
  project_ids: number[];
}

const VALID_SCOPES = new Set<string>(PROJECT_SCOPES);

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function assertRecord(value: unknown, label: string): Record<string, unknown> {
  if (!isRecord(value)) {
    throw new TypeError(`${label} must be an object`);
  }
  return value;
}

function assertNonEmptyString(value: unknown, field: string): string {
  if (typeof value !== "string" || value.trim() === "") {
    throw new TypeError(`${field} must be a non-empty string`);
  }
  return value;
}

function normalizeTokenId(value: unknown): string {
  if (typeof value === "string" && value.trim() !== "") return value;
  if (typeof value === "number" && Number.isSafeInteger(value) && value > 0) {
    return String(value);
  }
  throw new TypeError("userToken.id must be a positive integer or non-empty string");
}

function normalizeProjectIDs(value: unknown, field: string): number[] {
  if (value === null || value === undefined) return [];
  if (!Array.isArray(value)) {
    throw new TypeError(`${field} must be an array`);
  }
  const seen = new Set<number>();
  const out: number[] = [];
  for (let i = 0; i < value.length; i += 1) {
    const item = value[i];
    if (typeof item !== "number" || !Number.isSafeInteger(item) || item <= 0) {
      throw new TypeError(`${field}[${i}] must be a positive integer`);
    }
    if (!seen.has(item)) {
      seen.add(item);
      out.push(item);
    }
  }
  return out;
}

export function buildCreateUserAPITokenPayload(
  input: CreateUserAPITokenInput,
): CreateUserAPITokenPayload {
  const name = input.name.trim();
  if (!name) {
    throw new TypeError("userToken.name must be a non-empty string");
  }
  const projectScope: ProjectScope = input.project_scope ?? "all_accessible";
  if (!VALID_SCOPES.has(projectScope)) {
    throw new TypeError(`project_scope must be one of ${PROJECT_SCOPES.join(", ")}`);
  }
  const projectIds = normalizeProjectIDs(input.project_ids, "project_ids");
  if (projectScope === "all_accessible") {
    if (projectIds.length > 0) {
      throw new TypeError("all_accessible token cannot specify project_ids");
    }
    return { name, project_scope: projectScope, project_ids: [] };
  }
  if (projectIds.length === 0) {
    throw new TypeError("selected_projects token requires at least 1 project_id");
  }
  return { name, project_scope: projectScope, project_ids: projectIds };
}

export function normalizeUserAPIToken(value: unknown): UserAPIToken {
  const raw = assertRecord(value, "user token response");
  const id = normalizeTokenId(raw.id);
  const name = assertNonEmptyString(raw.name, "userToken.name");
  const prefix = assertNonEmptyString(raw.prefix, "userToken.prefix");
  const createdAt = assertNonEmptyString(raw.created_at, "userToken.created_at");
  if (raw.last_used_at !== undefined && raw.last_used_at !== null && typeof raw.last_used_at !== "string") {
    throw new TypeError("userToken.last_used_at must be a string or null");
  }
  if (typeof raw.revoked !== "boolean") {
    throw new TypeError("userToken.revoked must be a boolean");
  }
  const scopeRaw = raw.project_scope === undefined || raw.project_scope === "" ? "all_accessible" : raw.project_scope;
  if (typeof scopeRaw !== "string" || !VALID_SCOPES.has(scopeRaw)) {
    throw new TypeError(`userToken.project_scope must be one of ${PROJECT_SCOPES.join(", ")}`);
  }
  const projectIds = normalizeProjectIDs(raw.project_ids, "userToken.project_ids");

  return {
    id,
    name,
    prefix,
    created_at: createdAt,
    last_used_at: (raw.last_used_at as string | null | undefined) ?? null,
    revoked: raw.revoked,
    project_scope: scopeRaw as ProjectScope,
    project_ids: projectIds,
  };
}

export function normalizeIssuedUserAPIToken(value: unknown): IssuedUserAPIToken {
  const base = normalizeUserAPIToken(value);
  const raw = assertRecord(value, "issued user token response");
  const secret = assertNonEmptyString(raw.value, "userToken.value");
  return { ...base, value: secret };
}

export function normalizeUserAPITokenList(value: unknown): UserAPIToken[] {
  if (value === null || value === undefined) return [];
  if (!Array.isArray(value)) {
    throw new TypeError("user tokens response must be an array");
  }
  return value.map(normalizeUserAPIToken);
}

/**
 * Picks the snippet project slug for an issued `lou_` token:
 *  - If `selected_projects` matches the active `currentSlug`, keeps `currentSlug`.
 *  - Otherwise picks the first matching accessible selected project slug.
 *  - Falls back to `currentSlug` or `<project-slug>` when no project is active.
 */
export function resolveUserTokenSnippetSlug(
  token: Pick<UserAPIToken, "project_scope" | "project_ids">,
  projects: ReadonlyArray<Pick<Project, "id" | "slug">>,
  currentSlug: string,
): string {
  const trimmedCurrent = currentSlug.trim();
  if (token.project_scope === "selected_projects") {
    const selectedSet = new Set(token.project_ids);
    const matching = projects.filter((project) => {
      const numericId = Number(project.id);
      return Number.isSafeInteger(numericId) && selectedSet.has(numericId);
    });
    if (trimmedCurrent && matching.some((project) => project.slug === trimmedCurrent)) {
      return trimmedCurrent;
    }
    if (matching.length > 0) {
      return matching[0].slug;
    }
  }
  return trimmedCurrent || "<project-slug>";
}
