/**
 * Classifies routes into layout-level project remount scopes so switching the
 * active project cleanly resets all local UI state (`page`, `before`,
 * `selected`, `service`, `model`, `draft`, open dialogs) on project-scoped
 * pages without remounting global management pages or URL-synced workspaces
 * that manage their own project-switch transitions.
 */

const GLOBAL_ROUTE_PREFIXES = [
  "/account",
  "/settings",
  "/alerts/channels",
] as const;

const GLOBAL_OR_SELF_MANAGED_PREFIXES = [
  ...GLOBAL_ROUTE_PREFIXES,
  "/logs",
  "/metrics",
  "/traces",
  "/profiling",
] as const;

/**
 * Exact paths whose URL search state is project-specific and cleared by the
 * page itself via `useResetOnProjectChange` (sub-routes still remount).
 */
const SELF_MANAGED_EXACT_PATHS = new Set(["/alerts"]);

function normalizePath(pathname: string): string {
  if (pathname.length > 1 && pathname.endsWith("/")) {
    return pathname.slice(0, -1);
  }
  return pathname || "/";
}

/**
 * True when the route does not require an active project (account settings,
 * instance-wide `/settings/*`, and instance-wide `/alerts/channels`), so it
 * can render normally even when `projects.length === 0`.
 */
export function isGlobalProjectRoute(pathname: string): boolean {
  const path = normalizePath(pathname);
  for (const prefix of GLOBAL_ROUTE_PREFIXES) {
    if (path === prefix || path.startsWith(`${prefix}/`)) {
      return true;
    }
  }
  return false;
}

/**
 * True when switching projects should remount the route subtree at the layout
 * boundary via React `key`.
 *
 * Detail routes under `/traces/$traceID` DO remount on project change so a
 * span drawer or selection never leaks across projects, while `/traces` itself
 * clears URL search params via `useResetOnProjectChange`; `/alerts` (event list)
 * does the same for its notification deep-link filters.
 */
export function shouldRemountOnProjectChange(pathname: string): boolean {
  const path = normalizePath(pathname);
  if (SELF_MANAGED_EXACT_PATHS.has(path)) {
    return false;
  }
  if (path.startsWith("/traces/") && path.length > "/traces/".length) {
    return true;
  }
  for (const prefix of GLOBAL_OR_SELF_MANAGED_PREFIXES) {
    if (path === prefix || path.startsWith(`${prefix}/`)) {
      return false;
    }
  }
  return true;
}

/**
 * Returns the React `key` applied to the authenticated layout's `<Outlet />`
 * wrapper. Changing `currentSlug` changes the key for project-scoped pages so
 * all page-local state resets atomically.
 */
export function routeProjectScopeKey(pathname: string, currentSlug: string): string {
  return shouldRemountOnProjectChange(pathname) ? `project:${currentSlug}` : "global";
}
