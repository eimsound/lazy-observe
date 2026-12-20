import { listAlerts } from "@/lib/api/alerts";
import {
  ACTIVE_ALERTS_SUMMARY_PARAMS,
  ACTIVE_ALERTS_SUMMARY_QUERY_KEY,
  summarizeActiveAlerts,
} from "@/lib/alerts/active-alerts-summary";
import { useProjectQuery } from "@/lib/project/use-project-query";

/**
 * Polls the project's bounded firing-alert summary (up to 100+ lookahead).
 * Shared between Overview's Active Alerts card and the Alert Events page badge
 * so both consume one TanStack Query cache entry, independent of table filters
 * and cursor pagination.
 */
export function useActiveAlertsSummary(project?: string) {
  const query = useProjectQuery({
    project,
    queryKey: ACTIVE_ALERTS_SUMMARY_QUERY_KEY,
    queryFn: ({ signal, project: activeProject }) =>
      listAlerts(ACTIVE_ALERTS_SUMMARY_PARAMS, signal, activeProject),
    refetchInterval: 30_000,
    retry: false,
  });
  return {
    query,
    summary: summarizeActiveAlerts(query.data),
  };
}
