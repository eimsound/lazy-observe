import type { EffectiveRole } from "@/lib/api/auth";
import { useAuth } from "@/lib/auth/auth-provider";
import { useProject } from "@/lib/project/project-provider";
import { resolveEffectiveRole } from "./effective-role";

/**
 * Returns the effective capability role (`"admin"` | `"member"` | `"viewer"` | `null`)
 * for the active project. Global `admin` stays `"admin"` even with 0 projects;
 * global `user` derives its role from the active project's membership.
 */
export function useEffectiveRole(): EffectiveRole | null {
  const { user } = useAuth();
  const { current } = useProject();
  return resolveEffectiveRole(user?.role ?? null, current);
}
