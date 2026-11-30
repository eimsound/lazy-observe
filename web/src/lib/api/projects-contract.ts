import { PROJECT_ROLES, type EffectiveRole, type ProjectRole } from "./auth-contract.ts";
import type { ManagedUser } from "./users-contract.ts";

/**
 * Strict wire-contract normalizers for Project & Project Member endpoints
 * (`internal/gateway/api.go`, `internal/gateway/project_member_api.go`).
 *
 * Kept free of Vite/React imports so contract tests run directly under Vitest.
 */

export interface Project {
  id: string;
  name: string;
  slug: string;
  created_at: string;
  /** Effective role resolved for the signed-in credential on this project. */
  role?: EffectiveRole;
}

export interface ProjectMember {
  user_id: string;
  username: string;
  display_name?: string;
  email?: string;
  role: ProjectRole;
  created_at: string;
  updated_at: string;
}

const VALID_EFFECTIVE_ROLES = new Set<string>(["admin", ...PROJECT_ROLES]);
const VALID_PROJECT_ROLES = new Set<string>(PROJECT_ROLES);

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function assertRecord(value: unknown, label: string): Record<string, unknown> {
  if (!isRecord(value)) {
    throw new TypeError(`${label} must be an object`);
  }
  return value;
}

function normalizePositiveId(value: unknown, field: string): string {
  if (typeof value === "string" && value.trim() !== "") return value;
  if (typeof value === "number" && Number.isSafeInteger(value) && value > 0) {
    return String(value);
  }
  throw new TypeError(`${field} must be a positive integer or non-empty string`);
}

function assertNonEmptyString(value: unknown, field: string): string {
  if (typeof value !== "string" || value.trim() === "") {
    throw new TypeError(`${field} must be a non-empty string`);
  }
  return value;
}

export function normalizeProject(value: unknown): Project {
  const raw = assertRecord(value, "project response");
  const id = normalizePositiveId(raw.id, "project.id");
  const name = assertNonEmptyString(raw.name, "project.name");
  const slug = assertNonEmptyString(raw.slug, "project.slug");
  if (raw.created_at !== undefined && raw.created_at !== null && typeof raw.created_at !== "string") {
    throw new TypeError("project.created_at must be a string");
  }
  let role: EffectiveRole | undefined;
  if (raw.role !== undefined && raw.role !== null && raw.role !== "") {
    if (typeof raw.role !== "string" || !VALID_EFFECTIVE_ROLES.has(raw.role)) {
      throw new TypeError("project.role must be one of admin, member, viewer");
    }
    role = raw.role as EffectiveRole;
  }

  return {
    id,
    name,
    slug,
    created_at: typeof raw.created_at === "string" ? raw.created_at : "",
    ...(role !== undefined ? { role } : {}),
  };
}

export function normalizeProjectList(value: unknown): Project[] {
  if (value === null || value === undefined) return [];
  if (!Array.isArray(value)) {
    throw new TypeError("projects response must be an array");
  }
  return value.map(normalizeProject);
}

export function normalizeProjectMember(value: unknown): ProjectMember {
  const raw = assertRecord(value, "project member response");
  const userId = normalizePositiveId(raw.user_id, "projectMember.user_id");
  const username = assertNonEmptyString(raw.username, "projectMember.username");
  if (typeof raw.role !== "string" || !VALID_PROJECT_ROLES.has(raw.role)) {
    throw new TypeError(`projectMember.role must be one of ${PROJECT_ROLES.join(", ")}`);
  }
  if (raw.display_name !== undefined && raw.display_name !== null && typeof raw.display_name !== "string") {
    throw new TypeError("projectMember.display_name must be a string");
  }
  if (raw.email !== undefined && raw.email !== null && typeof raw.email !== "string") {
    throw new TypeError("projectMember.email must be a string");
  }
  if (raw.created_at !== undefined && raw.created_at !== null && typeof raw.created_at !== "string") {
    throw new TypeError("projectMember.created_at must be a string");
  }
  if (raw.updated_at !== undefined && raw.updated_at !== null && typeof raw.updated_at !== "string") {
    throw new TypeError("projectMember.updated_at must be a string");
  }

  return {
    user_id: userId,
    username,
    ...(typeof raw.display_name === "string" && raw.display_name !== ""
      ? { display_name: raw.display_name }
      : {}),
    ...(typeof raw.email === "string" && raw.email !== "" ? { email: raw.email } : {}),
    role: raw.role as ProjectRole,
    created_at: typeof raw.created_at === "string" ? raw.created_at : "",
    updated_at: typeof raw.updated_at === "string" ? raw.updated_at : "",
  };
}

export function normalizeProjectMemberList(value: unknown): ProjectMember[] {
  const raw = assertRecord(value, "project members response");
  if (raw.members === null || raw.members === undefined) return [];
  if (!Array.isArray(raw.members)) {
    throw new TypeError("project members.members must be an array");
  }
  return raw.members.map(normalizeProjectMember);
}

export function buildUpsertProjectMemberPayload(role: ProjectRole): { role: ProjectRole } {
  if (!VALID_PROJECT_ROLES.has(role)) {
    throw new TypeError(`project member role must be one of ${PROJECT_ROLES.join(", ")}`);
  }
  return { role };
}

/**
 * Non-admin users eligible to be explicitly added to a project (`role === "user"`
 * and not already listed in `members`). Global `admin` users have implicit access
 * to every project and cannot be inserted into `project_members`.
 */
export function filterAddableProjectUsers(
  users: readonly ManagedUser[],
  members: readonly ProjectMember[],
): ManagedUser[] {
  const memberIds = new Set(members.map((m) => m.user_id));
  return users.filter((u) => u.role === "user" && !memberIds.has(u.id));
}
