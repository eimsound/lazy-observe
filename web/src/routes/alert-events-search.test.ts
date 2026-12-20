import assert from "node:assert/strict";
import { test } from "vitest";

import type { AlertEvent, AlertEventCursor } from "@/lib/api/alerts-contract";
import {
  canGoBackCursor,
  initialCursorPagination,
  popCursorPage,
  pushCursorPage,
} from "@/lib/cursor-pagination";
import {
  ALERT_EVENTS_PAGE_SIZE,
  alertEventsChip,
  alertEventsFilterKey,
  buildAlertEventsQuery,
  filterLinkedEvents,
  keepSameFilterPlaceholderData,
  parseAlertEventsSearch,
  resolveAlertEventsPagination,
  sliceAlertEventsPage,
} from "./alert-events-search.ts";
import { parseRouterSearch, stringifyRouterSearch } from "../router-search.ts";
import { queryViewState } from "./query-view-state.ts";

function event(
  id: string,
  rule: string,
  fingerprint: string,
  status: "firing" | "resolved" = "firing",
  startsAt = "2026-11-25T00:00:00Z",
): AlertEvent {
  return {
    id,
    fingerprint,
    rule,
    status,
    labels: {},
    annotations: {},
    starts_at: startsAt,
    inhibited: false,
    updated_at: "2026-11-25T00:00:00Z",
  };
}

const events = [
  event("1", "HighErrorRate", "fp-a"),
  event("2", "HighErrorRate", "fp-b", "resolved"),
  event("3", "DiskFull", "fp-a"),
];

test("parses notification deep-link params: trims strings and drops empty or repeated values", () => {
  assert.deepEqual(parseAlertEventsSearch({ status: "firing", fingerprint: " fp-a ", rule: " DiskFull " }), {
    status: "firing",
    fingerprint: "fp-a",
    rule: "DiskFull",
  });
  assert.deepEqual(parseAlertEventsSearch(parseRouterSearch("?status=all&fingerprint=&rule=")), {
    status: undefined,
    fingerprint: undefined,
    rule: undefined,
  });
  assert.deepEqual(parseAlertEventsSearch(parseRouterSearch("?rule=500&rule=600")), {
    status: undefined,
    fingerprint: undefined,
    rule: undefined,
  });
  assert.deepEqual(parseAlertEventsSearch({ fingerprint: "   ", rule: "\t\n" }), {
    status: undefined,
    fingerprint: undefined,
    rule: undefined,
  });
});

test("JSON-literal, special-character, spaced, and non-ASCII rule and fingerprint links round-trip through router search", () => {
  const ruleNames = [
    "500",
    "true",
    "false",
    "null",
    "0",
    "-1",
    "1e3",
    "[1]",
    '{"a":1}',
    '"quoted"',
    "High Error Rate",
    "a&b=c%20+d#e",
    "高错误率🔥",
    "HighErrorRate",
  ];

  for (const name of ruleNames) {
    const initialUrl = `?${new URLSearchParams({ rule: name }).toString()}`;
    const routerParsed = parseRouterSearch(initialUrl);
    assert.equal(routerParsed.rule, name);

    const validated = parseAlertEventsSearch(routerParsed);
    assert.equal(validated.rule, name);
    assert.equal(buildAlertEventsQuery(validated).rule, name);

    const stringified = stringifyRouterSearch({ ...validated });
    assert.equal(stringified, initialUrl);
    assert.equal(parseAlertEventsSearch(parseRouterSearch(stringified)).rule, name);
  }

  // Percent-encoded spaces (%20) decode identically to '+' spaces.
  const pctEncoded = parseAlertEventsSearch(parseRouterSearch("?rule=High%20Error%20Rate&status=firing"));
  assert.deepEqual(pctEncoded, { status: "firing", fingerprint: undefined, rule: "High Error Rate" });
  assert.equal(
    stringifyRouterSearch({ ...pctEncoded }),
    "?status=firing&rule=High+Error+Rate",
  );

  // Fingerprint deep links also stay raw strings when their value parses as JSON.
  for (const fp of ["500", "true", "null", "1e3", '"quoted"', "deadbeefdeadbeef"]) {
    const initialUrl = `?${new URLSearchParams({ fingerprint: fp }).toString()}`;
    const validated = parseAlertEventsSearch(parseRouterSearch(initialUrl));
    assert.equal(validated.fingerprint, fp);
    assert.equal(stringifyRouterSearch({ ...validated }), initialUrl);
  }
});

test("long multi-byte and non-BMP rule names survive URL parsing and query building unchanged", () => {
  const cn91 = "告".repeat(91); // 273 UTF-8 bytes, 91 Unicode code points
  const cn256 = "警".repeat(256); // 768 UTF-8 bytes, 256 code points
  const emoji256 = "🔥".repeat(256); // 512 UTF-16 units, 256 code points

  for (const name of [cn91, cn256, emoji256]) {
    const encoded = new URLSearchParams({ rule: name }).toString();
    const parsed = parseAlertEventsSearch({ rule: new URLSearchParams(encoded).get("rule") });
    assert.equal(parsed.rule, name);
    const query = buildAlertEventsQuery(parsed);
    assert.equal(query.rule, name);
    const matching = event("99", name, "fp-mb", "firing");
    assert.deepEqual(filterLinkedEvents([matching, ...events], parsed).map((e) => e.id), ["99"]);
  }
});

test("passes over-long, control-character, and whitespace filters through to the server query", () => {
  const unfilteredKey = alertEventsFilterKey({}, "prod");
  const prevUnfilteredQuery = { queryKey: ["alerts", "prod", "events", unfilteredKey, { limit: 51 }] as const };

  const ruleCases = ["a".repeat(257), "警".repeat(257), "bad\tname", "bad\u0085name"];
  for (const rawRule of ruleCases) {
    const rawSearch = `?${new URLSearchParams({ rule: rawRule }).toString()}`;
    const parsed = parseAlertEventsSearch(parseRouterSearch(rawSearch));
    assert.equal(parsed.rule, rawRule);
    assert.equal(buildAlertEventsQuery(parsed).rule, rawRule);
    assert.deepEqual(alertEventsChip([], parsed), { kind: "rule", rule: rawRule });

    const invalidKey = alertEventsFilterKey(parsed, "prod");
    assert.equal(keepSameFilterPlaceholderData<AlertEvent[]>(invalidKey)(events, prevUnfilteredQuery), undefined);
    assert.equal(
      queryViewState({ hasData: false, isLoading: false, isError: true, isEmpty: true }),
      "error",
    );
  }

  const fingerprintCases = ["x".repeat(129), "fp with space", "fp\u0085ctrl"];
  for (const rawFp of fingerprintCases) {
    const rawSearch = `?${new URLSearchParams({ fingerprint: rawFp }).toString()}`;
    const parsed = parseAlertEventsSearch(parseRouterSearch(rawSearch));
    assert.equal(parsed.fingerprint, rawFp);
    assert.equal(buildAlertEventsQuery(parsed).fingerprint, rawFp);
    assert.deepEqual(alertEventsChip([], parsed), { kind: "fingerprint", fingerprint: rawFp });

    const invalidKey = alertEventsFilterKey(parsed, "prod");
    assert.equal(keepSameFilterPlaceholderData<AlertEvent[]>(invalidKey)(events, prevUnfilteredQuery), undefined);
    assert.equal(
      queryViewState({ hasData: false, isLoading: false, isError: true, isEmpty: true }),
      "error",
    );
  }
});

test("status, fingerprint, and rule filters combine with AND", () => {
  assert.deepEqual(filterLinkedEvents(events, { status: "resolved" }).map((e) => e.id), ["2"]);
  assert.deepEqual(filterLinkedEvents(events, { status: "firing" }).map((e) => e.id), ["1", "3"]);
  assert.deepEqual(filterLinkedEvents(events, { fingerprint: "fp-a" }).map((e) => e.id), ["1", "3"]);
  assert.deepEqual(filterLinkedEvents(events, { fingerprint: "fp-a", rule: "DiskFull" }).map((e) => e.id), ["3"]);
  assert.deepEqual(filterLinkedEvents(events, { rule: "HighErrorRate" }).map((e) => e.id), ["1", "2"]);
  assert.deepEqual(filterLinkedEvents(events, {}).map((e) => e.id), ["1", "2", "3"]);
});

test("chip names matched, explicit, or remembered rule and falls back to raw fingerprint when unmatched", () => {
  assert.deepEqual(alertEventsChip(events, { fingerprint: "fp-b" }), { kind: "event", rule: "HighErrorRate" });
  // Switching to a status slice that empties the table keeps the remembered rule name.
  assert.deepEqual(
    alertEventsChip([], { status: "resolved", fingerprint: "fp-a" }, "HighErrorRate"),
    { kind: "event", rule: "HighErrorRate" },
  );
  // Explicit rule alongside fingerprint also resolves without waiting for rows.
  assert.deepEqual(
    alertEventsChip([], { fingerprint: "fp-a", rule: "DiskFull" }),
    { kind: "event", rule: "DiskFull" },
  );
  // Purged or directly-linked unmatched fingerprint deliberately shows the raw fingerprint.
  assert.deepEqual(alertEventsChip(events, { fingerprint: "gone" }), { kind: "fingerprint", fingerprint: "gone" });
  assert.deepEqual(alertEventsChip(events, { rule: "DiskFull" }), { kind: "rule", rule: "DiskFull" });
  assert.equal(alertEventsChip(events, {}), null);
});

test("buildAlertEventsQuery forwards deep-link filters and starts_at cursor with lookahead limit", () => {
  const search = { status: "firing" as const, fingerprint: "fp-old", rule: "DiskFull" };
  assert.deepEqual(buildAlertEventsQuery(search), {
    status: "firing",
    fingerprint: "fp-old",
    rule: "DiskFull",
    before_starts_at: undefined,
    before_id: undefined,
    limit: ALERT_EVENTS_PAGE_SIZE + 1,
  });

  const cursor: AlertEventCursor = { before_starts_at: "2026-11-25T00:00:00.123456Z", before_id: "50" };
  assert.deepEqual(buildAlertEventsQuery(search, cursor), {
    status: "firing",
    fingerprint: "fp-old",
    rule: "DiskFull",
    before_starts_at: "2026-11-25T00:00:00.123456Z",
    before_id: "50",
    limit: ALERT_EVENTS_PAGE_SIZE + 1,
  });
});

test("Older/Newer pagination slices 50-row pages and walks forward and back cleanly", () => {
  const dataset = Array.from({ length: 120 }, (_, i) =>
    event(
      String(120 - i),
      "HighErrorRate",
      `fp-${120 - i}`,
      "firing",
      new Date(Date.UTC(2026, 10, 25, 12, 0, 0) - i * 1000).toISOString(),
    ),
  );
  const fetchPage = (before?: AlertEventCursor) => {
    const query = buildAlertEventsQuery({ status: "firing" }, before, ALERT_EVENTS_PAGE_SIZE);
    const filtered = before
      ? dataset.filter((e) => (
        e.starts_at < before.before_starts_at ||
        (e.starts_at === before.before_starts_at && Number(e.id) < Number(before.before_id))
      ))
      : dataset;
    return sliceAlertEventsPage(filtered.slice(0, query.limit), ALERT_EVENTS_PAGE_SIZE);
  };

  let nav = initialCursorPagination<AlertEventCursor>();
  const p1 = fetchPage(nav.before);
  assert.equal(p1.events.length, 50);
  assert.equal(p1.hasMore, true);
  assert.equal(canGoBackCursor(nav), false);
  assert.ok(p1.nextCursor);

  // Older -> page 2
  nav = pushCursorPage(nav, p1.nextCursor);
  const p2 = fetchPage(nav.before);
  assert.equal(p2.events.length, 50);
  assert.equal(p2.hasMore, true);
  assert.equal(canGoBackCursor(nav), true);
  assert.equal(p2.events[0].id, "70");
  assert.ok(p2.nextCursor);

  // Older -> page 3 (final page)
  nav = pushCursorPage(nav, p2.nextCursor);
  const p3 = fetchPage(nav.before);
  assert.equal(p3.events.length, 20);
  assert.equal(p3.hasMore, false);
  assert.equal(p3.nextCursor, null);
  assert.equal(p3.events[0].id, "20");

  // Newer -> back to page 2 -> back to page 1
  nav = popCursorPage(nav);
  assert.equal(fetchPage(nav.before).events[0].id, "70");
  nav = popCursorPage(nav);
  assert.equal(nav.before, undefined);
  assert.equal(canGoBackCursor(nav), false);
  assert.equal(fetchPage(nav.before).events[0].id, "120");
});

test("external URL filter or project changes synchronously reset pagination cursor to page 1", () => {
  const initialSearch = { status: "firing" as const, rule: "HighErrorRate" };
  const page2State = {
    filterKey: alertEventsFilterKey(initialSearch, "prod"),
    page: pushCursorPage(initialCursorPagination<AlertEventCursor>(), {
      before_starts_at: "2026-11-25T00:00:00Z",
      before_id: "71",
    }),
  };

  // Same project + filters keep page 2 cursor.
  assert.equal(resolveAlertEventsPagination(page2State, initialSearch, "prod").before?.before_id, "71");

  // Switching project synchronously drops page 2 cursor on the very first render.
  const afterProjectSwitch = resolveAlertEventsPagination(page2State, initialSearch, "staging");
  assert.equal(afterProjectSwitch.before, undefined);
  assert.equal(canGoBackCursor(afterProjectSwitch), false);

  // Clicking sidebar "Alerts" link clears search to {} -> cursor immediately resets to undefined.
  const afterSidebarClick = resolveAlertEventsPagination(page2State, {}, "prod");
  assert.equal(afterSidebarClick.before, undefined);
  assert.equal(canGoBackCursor(afterSidebarClick), false);

  // External change to status, fingerprint, or rule also resets cursor.
  assert.equal(
    resolveAlertEventsPagination(page2State, { status: "resolved", rule: "HighErrorRate" }, "prod").before,
    undefined,
  );
  assert.equal(
    resolveAlertEventsPagination(page2State, { status: "firing", fingerprint: "fp-1" }, "prod").before,
    undefined,
  );
  assert.equal(
    resolveAlertEventsPagination(page2State, { status: "firing", rule: "DiskFull" }, "prod").before,
    undefined,
  );
});

test("keepSameFilterPlaceholderData retains rows within one filter and drops them across filter/project switches", () => {
  const firingKey = alertEventsFilterKey({ status: "firing" }, "prod");
  const resolvedKey = alertEventsFilterKey({ status: "resolved" }, "prod");
  const stagingFiringKey = alertEventsFilterKey({ status: "firing" }, "staging");

  const prevQuery = { queryKey: ["alerts", "prod", "events", firingKey, { limit: 51 }] as const };
  // Same filter + project (next/previous cursor page) keeps placeholder data smoothly.
  assert.deepEqual(keepSameFilterPlaceholderData<AlertEvent[]>(firingKey)(events, prevQuery), events);
  // Switching status tab or project drops stale rows immediately so firing rows never flash under resolved.
  assert.equal(keepSameFilterPlaceholderData<AlertEvent[]>(resolvedKey)(events, prevQuery), undefined);
  assert.equal(keepSameFilterPlaceholderData<AlertEvent[]>(stagingFiringKey)(events, prevQuery), undefined);
});
