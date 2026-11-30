import type { EffectiveRole, GlobalRole } from "../api/auth-contract.ts";
import type { Project } from "../api/projects-contract.ts";

/**
 * Resolves the signed-in user's effective RBAC role for the active project
 * (ADR 0018):
 *  - Global `admin` always evaluates to `"admin"`, even when `projects.length === 0`.
 *  - Global `user` evaluates to the active project's explicit membership role
 *    (`"member"` | `"viewer"`), or `null` when no project is accessible/selected.
 */
export function resolveEffectiveRole(
  globalRole: GlobalRole | null,
  currentProject: Pick<Project, "role"> | null,
): EffectiveRole | null {
  if (globalRole === "admin") return "admin";
  if (globalRole === "user") return currentProject?.role ?? null;
  return null;
}
