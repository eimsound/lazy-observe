import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "vitest";

import type { AlertEvent } from "../api/alerts-contract.ts";
import {
  ACTIVE_ALERTS_SUMMARY_LIMIT,
  ACTIVE_ALERTS_SUMMARY_PARAMS,
  formatActiveAlertsCount,
  summarizeActiveAlerts,
} from "./active-alerts-summary.ts";

const SRC_ROOT = resolve(fileURLToPath(new URL("../..", import.meta.url)));

function firingEvent(id: number, severity: "critical" | "warning" | "info"): AlertEvent {
  return {
    id: String(id),
    fingerprint: `fp-${id}`,
    rule: "Rule",
    status: "firing",
    labels: { severity },
    annotations: {},
    starts_at: "2026-11-25T00:00:00Z",
    inhibited: false,
    updated_at: "2026-11-25T00:00:00Z",
  };
}

test("shared active alerts summary request is bounded with lookahead limit", () => {
  assert.equal(ACTIVE_ALERTS_SUMMARY_PARAMS.status, "firing");
  assert.equal(ACTIVE_ALERTS_SUMMARY_PARAMS.limit, ACTIVE_ALERTS_SUMMARY_LIMIT + 1);
  assert.equal(ACTIVE_ALERTS_SUMMARY_LIMIT, 100);
});

test("summarizeActiveAlerts and formatActiveAlertsCount handle exact cap and 100+ overflow", () => {
  const empty = summarizeActiveAlerts(undefined);
  assert.deepEqual(empty, { count: 0, hasMore: false, critical: 0, warning: 0 });
  assert.equal(formatActiveAlertsCount(empty), "0");

  const exact = summarizeActiveAlerts(
    [firingEvent(1, "critical"), firingEvent(2, "warning"), firingEvent(3, "info")],
    3,
  );
  assert.deepEqual(exact, { count: 3, hasMore: false, critical: 1, warning: 1 });
  assert.equal(formatActiveAlertsCount(exact), "3");

  // 101 rows returned for limit=100 (e.g. 300 firing alerts in project) => "100+" with
  // severity counts covering only the first 100 rows.
  const overflowRows = Array.from({ length: 101 }, (_, i) =>
    firingEvent(i + 1, i < 12 ? "critical" : i < 40 ? "warning" : "info"),
  );
  const overflow = summarizeActiveAlerts(overflowRows);
  assert.deepEqual(overflow, { count: 100, hasMore: true, critical: 12, warning: 28 });
  assert.equal(formatActiveAlertsCount(overflow), "100+");
});

test("Overview card and Alert Events firing badge share useActiveAlertsSummary", () => {
  const overview = readFileSync(resolve(SRC_ROOT, "routes/overview-page.tsx"), "utf8");
  const alertEvents = readFileSync(resolve(SRC_ROOT, "routes/alert-events-page.tsx"), "utf8");
  assert.match(overview, /useActiveAlertsSummary/);
  assert.match(alertEvents, /useActiveAlertsSummary/);
  assert.match(overview, /activeAlertsPartialScope/);
});
