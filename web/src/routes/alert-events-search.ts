import {
  alertEventCursorOf,
  type AlertEvent,
  type AlertEventCursor,
  type AlertEventListQuery,
  type AlertStatus,
} from "../lib/api/alerts-contract.ts";
import {
  initialCursorPagination,
  type CursorPaginationState,
} from "../lib/cursor-pagination.ts";

/**
 * `/alerts` search keys whose URL values must stay raw strings (never JSON-parsed
 * or JSON-quoted by TanStack Router) so arbitrary rule names such as `500`,
 * `true`, `null`, `1e3`, `[1]`, `{"a":1}`, or `"quoted"` round-trip unchanged.
 * Owned here and shared by both the router search serializer pair and
 * `parseAlertEventsSearch`.
 */
export const ALERT_EVENTS_RAW_SEARCH_KEYS = ["fingerprint", "rule"] as const;
export type AlertEventsRawSearchKey = (typeof ALERT_EVENTS_RAW_SEARCH_KEYS)[number];

/**
 * `/alerts` search params. Alert notifications link here with
 * `?fingerprint=<fp>` (one alert instance) or `?rule=<name>` (a grouped
 * notification), and storm summaries with `?status=firing`.
 */
export interface AlertEventsSearch extends Partial<Record<AlertEventsRawSearchKey, string>> {
  status?: AlertStatus;
}

export const ALERT_EVENTS_PAGE_SIZE = 50;

function trimFilterParam(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  const trimmed = value.trim();
  return trimmed || undefined;
}

export function parseAlertEventsSearch(search: Record<string, unknown>): AlertEventsSearch {
  const status = search.status === "firing" || search.status === "resolved" ? search.status : undefined;
  const parsed: AlertEventsSearch = { status };
  for (const key of ALERT_EVENTS_RAW_SEARCH_KEYS) {
    parsed[key] = trimFilterParam(search[key]);
  }
  return parsed;
}

/**
 * Stable key identifying the active project and URL filters (`project`,
 * `status`, `fingerprint`, `rule`). Whenever this key changes — including
 * switching projects or clicking the sidebar "Alerts" link — cursor pagination
 * resets synchronously to page 1 before the next query fires.
 */
export function alertEventsFilterKey(search: AlertEventsSearch, project = ""): string {
  return `${project}\0${search.status ?? ""}\0${search.fingerprint ?? ""}\0${search.rule ?? ""}`;
}

export interface ScopedAlertEventsPagination {
  filterKey: string;
  page: CursorPaginationState<AlertEventCursor>;
}

export function resolveAlertEventsPagination(
  state: ScopedAlertEventsPagination,
  search: AlertEventsSearch,
  project = "",
): CursorPaginationState<AlertEventCursor> {
  return state.filterKey === alertEventsFilterKey(search, project)
    ? state.page
    : initialCursorPagination<AlertEventCursor>();
}

/**
 * Retains previous page data only while paginating within the same project and
 * filter scope (`queryKey[3] === filterKey`). Switching status tabs, deep-link
 * filters, or projects drops placeholder rows immediately so stale rows never
 * render under a different tab.
 */
export function keepSameFilterPlaceholderData<T>(filterKey: string) {
  return (
    previousValue: T | undefined,
    previousQuery: { readonly queryKey: readonly unknown[] } | undefined,
  ): T | undefined => {
    if (!previousQuery || previousQuery.queryKey[3] !== filterKey) {
      return undefined;
    }
    return previousValue;
  };
}

/** Builds the bounded server query for `/alerts` including deep-link filters and cursor. */
export function buildAlertEventsQuery(
  search: AlertEventsSearch,
  before?: AlertEventCursor,
  pageSize = ALERT_EVENTS_PAGE_SIZE,
): AlertEventListQuery {
  return {
    status: search.status,
    fingerprint: search.fingerprint,
    rule: search.rule,
    before_starts_at: before?.before_starts_at,
    before_id: before?.before_id,
    limit: pageSize + 1,
  };
}

export interface AlertEventsPageSlice {
  events: AlertEvent[];
  hasMore: boolean;
  nextCursor: AlertEventCursor | null;
}

/** Slices a `pageSize + 1` lookahead response into the visible page and next-page cursor. */
export function sliceAlertEventsPage(
  raw: readonly AlertEvent[] | undefined,
  pageSize = ALERT_EVENTS_PAGE_SIZE,
): AlertEventsPageSlice {
  if (!raw || raw.length === 0) {
    return { events: [], hasMore: false, nextCursor: null };
  }
  const hasMore = raw.length > pageSize;
  const events = hasMore ? raw.slice(0, pageSize) : [...raw];
  const oldest = events[events.length - 1];
  const nextCursor = hasMore && oldest ? alertEventCursorOf(oldest) : null;
  return { events, hasMore, nextCursor };
}

/**
 * Defensively narrows events to the active filter (`status`, `fingerprint`,
 * and `rule`). The server applies these filters before pagination; keeping this
 * check prevents stale rows from ever rendering under a mismatched filter.
 */
export function filterLinkedEvents(events: readonly AlertEvent[], search: AlertEventsSearch): AlertEvent[] {
  return events.filter((e) => (
    (!search.status || e.status === search.status) &&
    (!search.fingerprint || e.fingerprint === search.fingerprint) &&
    (!search.rule || e.rule === search.rule)
  ));
}

export type AlertEventsChip =
  | { kind: "event"; rule: string }
  | { kind: "fingerprint"; fingerprint: string }
  | { kind: "rule"; rule: string };

/**
 * Label for the removable deep-link chip.
 *
 * Because `/alerts` filters by `status`, `fingerprint`, and `rule` on the
 * server, a fingerprint deep link resolves its rule name from the matching
 * row, an explicit `rule` param, or the rule name remembered before switching
 * status tabs. When no matching event has been loaded (e.g. a purged event or
 * a direct link to an empty status slice), it intentionally falls back to the
 * raw fingerprint so the active filter remains visible and removable.
 */
export function alertEventsChip(
  events: readonly AlertEvent[],
  search: AlertEventsSearch,
  rememberedRule?: string,
): AlertEventsChip | null {
  if (search.fingerprint) {
    const match = events.find((e) => (
      e.fingerprint === search.fingerprint && (!search.rule || e.rule === search.rule)
    ));
    if (match) return { kind: "event", rule: match.rule };
    if (search.rule) return { kind: "event", rule: search.rule };
    if (rememberedRule) return { kind: "event", rule: rememberedRule };
    return { kind: "fingerprint", fingerprint: search.fingerprint };
  }
  if (search.rule) return { kind: "rule", rule: search.rule };
  return null;
}
