import { apiGet, apiSend, IS_MOCK, API_ROOT } from "./client";
import type { ProjectRole } from "./auth";
import {
  buildUpsertProjectMemberPayload,
  filterAddableProjectUsers,
  normalizeProject,
  normalizeProjectList,
  normalizeProjectMember,
  normalizeProjectMemberList,
  type Project,
  type ProjectMember,
} from "./projects-contract";

// Mock data is only for VITE_MOCK builds; load it lazily so it never ships with real chunks.
const loadMockAdmin = () => import("./mock-admin");

export { filterAddableProjectUsers };
export type { Project, ProjectMember };

/**
 * Project & API-token management API (B1). Endpoints live under /api (not
 * /api/v1). A token's secret value is returned exactly once, on creation.
 */

export interface ProjectAPIToken {
  id: string;
  name: string;
  /** Non-secret display prefix, safe to show in the list. */
  prefix: string;
  created_at: string;
  last_used_at: string | null;
  revoked: boolean;
}

/** Returned only from the create call — carries the full secret once. */
export interface IssuedProjectAPIToken extends ProjectAPIToken {
  value: string;
}

/** ADR 0009: confidential, upload-only credential (`los_…`); same non-secret shape. */
export type SourceMapUploadToken = ProjectAPIToken;
export type IssuedSourceMapUploadToken = IssuedProjectAPIToken;

function delay<T>(value: T, ms = 200): Promise<T> {
  return new Promise((resolve) => setTimeout(() => resolve(value), ms));
}

export async function listProjects(signal?: AbortSignal): Promise<Project[]> {
  if (IS_MOCK) return delay((await loadMockAdmin()).listMockProjectsForSession());
  return normalizeProjectList(await apiGet<unknown>("/projects", { base: API_ROOT, signal }));
}

export async function createProject(name: string, slug: string): Promise<Project> {
  if (IS_MOCK) return delay((await loadMockAdmin()).createMockProject(name, slug), 250);
  return normalizeProject(
    await apiSend<unknown>("POST", "/projects", { name, slug }, { base: API_ROOT }),
  );
}

export async function updateProject(
  projectId: string,
  name: string,
  slug: string,
): Promise<Project> {
  if (IS_MOCK) return delay((await loadMockAdmin()).updateMockProject(projectId, name, slug), 250);
  return normalizeProject(
    await apiSend<unknown>("PATCH", `/projects/${projectId}`, { name, slug }, { base: API_ROOT }),
  );
}

export async function deleteProject(projectId: string): Promise<void> {
  if (IS_MOCK) {
    (await loadMockAdmin()).deleteMockProject(projectId);
    return delay(undefined, 200);
  }
  await apiSend<void>("DELETE", `/projects/${projectId}`, undefined, { base: API_ROOT });
}

export async function listProjectMembers(
  projectId: string,
  signal?: AbortSignal,
): Promise<ProjectMember[]> {
  if (IS_MOCK) return delay((await loadMockAdmin()).listMockProjectMembers(projectId));
  return normalizeProjectMemberList(
    await apiGet<unknown>(`/projects/${projectId}/members`, { base: API_ROOT, signal }),
  );
}

export async function upsertProjectMember(
  projectId: string,
  userId: string,
  role: ProjectRole,
): Promise<ProjectMember> {
  const payload = buildUpsertProjectMemberPayload(role);
  if (IS_MOCK) {
    return delay((await loadMockAdmin()).upsertMockProjectMember(projectId, userId, payload.role), 200);
  }
  return normalizeProjectMember(
    await apiSend<unknown>(
      "PUT",
      `/projects/${projectId}/members/${encodeURIComponent(userId)}`,
      payload,
      { base: API_ROOT },
    ),
  );
}

export async function removeProjectMember(projectId: string, userId: string): Promise<void> {
  if (IS_MOCK) {
    (await loadMockAdmin()).removeMockProjectMember(projectId, userId);
    return delay(undefined, 200);
  }
  await apiSend<void>(
    "DELETE",
    `/projects/${projectId}/members/${encodeURIComponent(userId)}`,
    undefined,
    { base: API_ROOT },
  );
}

export async function listProjectAPITokens(
  projectId: string,
  signal?: AbortSignal,
): Promise<ProjectAPIToken[]> {
  if (IS_MOCK) return delay([...((await loadMockAdmin()).mockTokens[projectId] ?? [])]);
  return apiGet<ProjectAPIToken[]>(`/projects/${projectId}/tokens`, {
    base: API_ROOT,
    signal,
  });
}

export async function createProjectAPIToken(
  projectId: string,
  name: string,
): Promise<IssuedProjectAPIToken> {
  if (IS_MOCK) return delay((await loadMockAdmin()).createMockProjectAPIToken(projectId, name), 250);
  return apiSend<IssuedProjectAPIToken>(
    "POST",
    `/projects/${projectId}/tokens`,
    { name },
    { base: API_ROOT },
  );
}

export async function revokeProjectAPIToken(projectId: string, tokenId: string): Promise<void> {
  if (IS_MOCK) {
    (await loadMockAdmin()).revokeMockProjectAPIToken(projectId, tokenId);
    return delay(undefined, 200);
  }
  await apiSend<void>("DELETE", `/projects/${projectId}/tokens/${tokenId}`, undefined, {
    base: API_ROOT,
  });
}

export async function listSourceMapUploadTokens(
  projectId: string,
  signal?: AbortSignal,
): Promise<SourceMapUploadToken[]> {
  if (IS_MOCK) return delay([...((await loadMockAdmin()).mockUploadTokens[projectId] ?? [])]);
  return apiGet<SourceMapUploadToken[]>(`/projects/${projectId}/source-map-upload-tokens`, {
    base: API_ROOT,
    signal,
  });
}

export async function createSourceMapUploadToken(
  projectId: string,
  name: string,
): Promise<IssuedSourceMapUploadToken> {
  if (IS_MOCK) return delay((await loadMockAdmin()).createMockUploadToken(projectId, name), 250);
  return apiSend<IssuedSourceMapUploadToken>(
    "POST",
    `/projects/${projectId}/source-map-upload-tokens`,
    { name },
    { base: API_ROOT },
  );
}

export async function revokeSourceMapUploadToken(projectId: string, tokenId: string): Promise<void> {
  if (IS_MOCK) {
    (await loadMockAdmin()).revokeMockUploadToken(projectId, tokenId);
    return delay(undefined, 200);
  }
  await apiSend<void>("DELETE", `/projects/${projectId}/source-map-upload-tokens/${tokenId}`, undefined, {
    base: API_ROOT,
  });
}
