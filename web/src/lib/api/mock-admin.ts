import { readMockSession, type GlobalRole, type ProjectRole } from "./auth";
import type { IssuedProjectAPIToken, Project, ProjectAPIToken, ProjectMember } from "./projects";
import { pruneDeletedProjectFromMockUserTokens } from "./user-api-tokens";
import type { ManagedUser } from "./users";
import { hexId } from "./mock-random";
import dayjs from "../dayjs.ts";

/**
 * In-memory admin store for VITE_MOCK mode (projects, project members, tokens,
 * users). Mutations persist for the lifetime of the tab so create/revoke/delete
 * and member assignment flows are fully interactive during a demo.
 */

let counter = 1;
let nextProjectNumId = 5;
let nextUserNumId = 6;
const nextTokenId = (prefix: string) => `${prefix}_${hexId(`${prefix}${counter++}`, 10)}`;
const nowIso = () => dayjs().toISOString();
const ago = (mins: number) => dayjs().subtract(mins, "minute").toISOString();

export const mockProjects: Project[] = [
  { id: "1", name: "生产环境", slug: "production", created_at: ago(60 * 24 * 30) },
  { id: "2", name: "预发布", slug: "staging", created_at: ago(60 * 24 * 12) },
  { id: "3", name: "演示项目", slug: "demo", created_at: ago(60 * 24 * 3) },
  { id: "4", name: "lazy-observe", slug: "lazy-observe", created_at: ago(60 * 24 * 45) },
];

export const mockTokens: Record<string, ProjectAPIToken[]> = {
  "1": [
    { id: "tok_a1", name: "ingest-primary", prefix: "lo_prod_9f2a", created_at: ago(60 * 24 * 20), last_used_at: ago(4), revoked: false },
    { id: "tok_a2", name: "ingest-otelcol", prefix: "lo_prod_3b7c", created_at: ago(60 * 24 * 8), last_used_at: ago(120), revoked: false },
  ],
  "2": [
    { id: "tok_b1", name: "ci-pipeline", prefix: "lo_stg_5d1e", created_at: ago(60 * 24 * 6), last_used_at: null, revoked: false },
  ],
  "3": [],
  "4": [
    { id: "tok_self", name: "web-self-monitoring", prefix: "lo_self_01aa", created_at: ago(60 * 24 * 45), last_used_at: ago(1), revoked: false },
  ],
};

export const mockUploadTokens: Record<string, ProjectAPIToken[]> = {
  "1": [
    { id: "ust_a1", name: "github-actions", prefix: "los_a1b2c3d4", created_at: ago(60 * 24 * 5), last_used_at: ago(60 * 3), revoked: false },
  ],
};

export const mockUsers: ManagedUser[] = [
  { id: "1", username: "admin", role: "admin", created_at: ago(60 * 24 * 40) },
  { id: "2", username: "alice", role: "user", display_name: "Alice", created_at: ago(60 * 24 * 18) },
  { id: "3", username: "bob", role: "user", display_name: "Bob", created_at: ago(60 * 24 * 9) },
  { id: "4", username: "viewer", role: "user", created_at: ago(60 * 24 * 2) },
  { id: "5", username: "noproject", role: "user", created_at: ago(60 * 24 * 1) },
];

export const mockProjectMembers: Record<string, ProjectMember[]> = {
  "1": [
    {
      user_id: "2",
      username: "alice",
      display_name: "Alice",
      role: "member",
      created_at: ago(60 * 24 * 15),
      updated_at: ago(60 * 24 * 15),
    },
    {
      user_id: "3",
      username: "bob",
      display_name: "Bob",
      role: "member",
      created_at: ago(60 * 24 * 8),
      updated_at: ago(60 * 24 * 8),
    },
    {
      user_id: "4",
      username: "viewer",
      role: "viewer",
      created_at: ago(60 * 24 * 2),
      updated_at: ago(60 * 24 * 2),
    },
  ],
  "2": [
    {
      user_id: "2",
      username: "alice",
      display_name: "Alice",
      role: "viewer",
      created_at: ago(60 * 24 * 10),
      updated_at: ago(60 * 24 * 10),
    },
    {
      user_id: "3",
      username: "bob",
      display_name: "Bob",
      role: "member",
      created_at: ago(60 * 24 * 8),
      updated_at: ago(60 * 24 * 8),
    },
    {
      user_id: "4",
      username: "viewer",
      role: "viewer",
      created_at: ago(60 * 24 * 2),
      updated_at: ago(60 * 24 * 2),
    },
  ],
  "3": [
    {
      user_id: "2",
      username: "alice",
      display_name: "Alice",
      role: "member",
      created_at: ago(60 * 24 * 3),
      updated_at: ago(60 * 24 * 3),
    },
  ],
  "4": [],
};

// ── project ops ──────────────────────────────────────────────────────────────

export function listMockProjectsForSession(): Project[] {
  const session = readMockSession();
  if (!session) return [];
  const lowerUsername = session.username.trim().toLowerCase();

  if (session.role === "admin") {
    if (lowerUsername === "emptyadmin") return [];
    return mockProjects.map((p) => ({ ...p, role: "admin" }));
  }

  if (lowerUsername.includes("noproject")) return [];

  const knownUser = mockUsers.find((u) => u.username.toLowerCase() === lowerUsername);
  if (knownUser) {
    const accessible: Project[] = [];
    for (const project of mockProjects) {
      const membership = (mockProjectMembers[project.id] ?? []).find(
        (m) => m.user_id === knownUser.id,
      );
      if (membership) {
        accessible.push({ ...project, role: membership.role });
      }
    }
    return accessible;
  }

  if (lowerUsername.includes("viewer") || lowerUsername.includes("readonly")) {
    return mockProjects
      .filter((p) => p.slug === "production" || p.slug === "staging")
      .map((p) => ({ ...p, role: "viewer" }));
  }

  return mockProjects
    .filter((p) => p.slug !== "lazy-observe")
    .map((p) => ({ ...p, role: "member" }));
}

export function createMockProject(name: string, slug: string): Project {
  const p: Project = {
    id: String(nextProjectNumId++),
    name,
    slug,
    created_at: nowIso(),
    role: "admin",
  };
  mockProjects.push(p);
  mockTokens[p.id] = [];
  mockUploadTokens[p.id] = [];
  mockProjectMembers[p.id] = [];
  return p;
}

export function updateMockProject(id: string, name: string, slug: string): Project {
  const project = mockProjects.find((item) => item.id === id);
  if (!project) throw new Error("project not found");
  if (project.slug === "lazy-observe") throw new Error("self-monitoring project cannot be edited");
  if (name) project.name = name;
  if (slug) project.slug = slug;
  return { ...project, role: "admin" };
}

export function deleteMockProject(id: string): void {
  const index = mockProjects.findIndex((project) => project.id === id);
  if (index >= 0) {
    if (mockProjects[index].slug === "lazy-observe") {
      throw new Error("self-monitoring project cannot be deleted");
    }
    mockProjects.splice(index, 1);
  }
  delete mockTokens[id];
  delete mockUploadTokens[id];
  delete mockProjectMembers[id];
  pruneDeletedProjectFromMockUserTokens(Number(id));
}

// ── project member ops ───────────────────────────────────────────────────────

export function listMockProjectMembers(projectId: string): ProjectMember[] {
  if (!mockProjects.some((p) => p.id === projectId)) {
    throw new Error("project not found");
  }
  return (mockProjectMembers[projectId] ?? []).map((m) => ({ ...m }));
}

export function upsertMockProjectMember(
  projectId: string,
  userId: string,
  role: ProjectRole,
): ProjectMember {
  if (!mockProjects.some((p) => p.id === projectId)) {
    throw new Error("project not found");
  }
  const user = mockUsers.find((u) => u.id === userId);
  if (!user) throw new Error("user not found");
  if (user.role === "admin") {
    throw new Error("global admin users already have access to every project");
  }
  const list = (mockProjectMembers[projectId] ??= []);
  const now = nowIso();
  const existing = list.find((m) => m.user_id === userId);
  if (existing) {
    existing.role = role;
    existing.updated_at = now;
    return { ...existing };
  }
  const created: ProjectMember = {
    user_id: user.id,
    username: user.username,
    ...(user.display_name ? { display_name: user.display_name } : {}),
    ...(user.email ? { email: user.email } : {}),
    role,
    created_at: now,
    updated_at: now,
  };
  list.push(created);
  return { ...created };
}

export function removeMockProjectMember(projectId: string, userId: string): void {
  const list = mockProjectMembers[projectId];
  if (!list) return;
  const idx = list.findIndex((m) => m.user_id === userId);
  if (idx >= 0) list.splice(idx, 1);
}

// ── token ops ────────────────────────────────────────────────────────────────

export function createMockProjectAPIToken(projectId: string, name: string): IssuedProjectAPIToken {
  const slug = mockProjects.find((p) => p.id === projectId)?.slug ?? "lo";
  const prefix = `lo_${slug.slice(0, 4)}_${hexId(`${projectId}${name}${counter}`, 4)}`;
  const secret = `${prefix}_${hexId(`secret${projectId}${name}${counter++}`, 32)}`;
  const tok: ProjectAPIToken = {
    id: nextTokenId("tok"),
    name,
    prefix,
    created_at: nowIso(),
    last_used_at: null,
    revoked: false,
  };
  (mockTokens[projectId] ??= []).push(tok);
  return { ...tok, value: secret };
}

export function revokeMockProjectAPIToken(projectId: string, tokenId: string): void {
  const list = mockTokens[projectId];
  if (!list) return;
  const token = list.find((item) => item.id === tokenId);
  if (token) token.revoked = true;
}

export function createMockUploadToken(projectId: string, name: string): IssuedProjectAPIToken {
  const prefix = `los_${hexId(`${projectId}${name}${counter}`, 8)}`;
  const secret = `${prefix}${hexId(`secret${projectId}${name}${counter++}`, 40)}`;
  const tok: ProjectAPIToken = {
    id: nextTokenId("ust"),
    name,
    prefix,
    created_at: nowIso(),
    last_used_at: null,
    revoked: false,
  };
  (mockUploadTokens[projectId] ??= []).push(tok);
  return { ...tok, value: secret };
}

export function revokeMockUploadToken(projectId: string, tokenId: string): void {
  const token = mockUploadTokens[projectId]?.find((item) => item.id === tokenId);
  if (token) token.revoked = true;
}

// ── user ops ─────────────────────────────────────────────────────────────────

export function createMockUser(
  username: string,
  role: GlobalRole,
  displayName?: string,
): ManagedUser {
  const u: ManagedUser = {
    id: String(nextUserNumId++),
    username,
    role,
    ...(displayName ? { display_name: displayName } : {}),
    created_at: nowIso(),
  };
  mockUsers.push(u);
  return u;
}

export function updateMockUserRole(id: string, role: GlobalRole): ManagedUser {
  const u = mockUsers.find((x) => x.id === id);
  if (!u) throw new Error("user not found");
  u.role = role;
  if (role === "admin") {
    for (const members of Object.values(mockProjectMembers)) {
      const idx = members.findIndex((m) => m.user_id === id);
      if (idx >= 0) members.splice(idx, 1);
    }
  }
  return u;
}

export function resetMockUserPassword(id: string): ManagedUser {
  const u = mockUsers.find((x) => x.id === id);
  if (!u) throw new Error("user not found");
  return { ...u };
}

export function deleteMockUser(id: string): void {
  const idx = mockUsers.findIndex((x) => x.id === id);
  if (idx >= 0) mockUsers.splice(idx, 1);
  for (const members of Object.values(mockProjectMembers)) {
    const memberIdx = members.findIndex((m) => m.user_id === id);
    if (memberIdx >= 0) members.splice(memberIdx, 1);
  }
}
