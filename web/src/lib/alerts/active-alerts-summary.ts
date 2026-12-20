import {
  eventSeverity,
  type AlertEvent,
  type AlertEventListQuery,
} from "../api/alerts-contract.ts";

/**
 * Shared bounded firing-alert summary used by both the Overview Active Alerts
 * card and the Alert Events page firing badge. Caps the 30s poll at 100 rows
 * (+1 lookahead to distinguish an exact 100 from "100+").
 */
export const ACTIVE_ALERTS_SUMMARY_LIMIT = 100;

export const ACTIVE_ALERTS_SUMMARY_PARAMS = {
  status: "firing",
  limit: ACTIVE_ALERTS_SUMMARY_LIMIT + 1,
} as const satisfies AlertEventListQuery;

export const ACTIVE_ALERTS_SUMMARY_QUERY_KEY = [
  "alerts",
  "active-summary",
  ACTIVE_ALERTS_SUMMARY_PARAMS,
] as const;

export interface ActiveAlertsSummary {
  count: number;
  hasMore: boolean;
  critical: number;
  warning: number;
}

export function summarizeActiveAlerts(
  events: readonly AlertEvent[] | undefined,
  limit = ACTIVE_ALERTS_SUMMARY_LIMIT,
): ActiveAlertsSummary {
  if (!events || events.length === 0) {
    return { count: 0, hasMore: false, critical: 0, warning: 0 };
  }
  const hasMore = events.length > limit;
  const bounded = hasMore ? events.slice(0, limit) : events;
  let critical = 0;
  let warning = 0;
  for (const event of bounded) {
    const severity = eventSeverity(event);
    if (severity === "critical") critical += 1;
    else if (severity === "warning") warning += 1;
  }
  return { count: bounded.length, hasMore, critical, warning };
}

export function formatActiveAlertsCount(summary: ActiveAlertsSummary): string {
  return summary.hasMore ? `${summary.count}+` : String(summary.count);
}
