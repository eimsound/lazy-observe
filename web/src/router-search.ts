import { defaultParseSearch, defaultStringifySearch } from "@tanstack/react-router";
import { ALERT_EVENTS_RAW_SEARCH_KEYS } from "./routes/alert-events-search.ts";

const RAW_STRING_SEARCH_KEYS: ReadonlySet<string> = new Set(ALERT_EVENTS_RAW_SEARCH_KEYS);

/**
 * Router-level `parseSearch` that preserves TanStack Router's default
 * JSON-aware parsing for every key outside `ALERT_EVENTS_RAW_SEARCH_KEYS`,
 * while keeping those keys as raw URL-decoded strings so JSON-literal rule
 * names (e.g. `500`, `true`, `null`, `1e3`, `[1]`, `{"a":1}`, `"quoted"`)
 * survive deep links unchanged.
 */
export function parseRouterSearch(searchStr: string): Record<string, unknown> {
  const parsed = defaultParseSearch(searchStr) as Record<string, unknown>;
  const raw = searchStr.startsWith("?") ? searchStr.slice(1) : searchStr;
  if (!raw) return parsed;

  const params = new URLSearchParams(raw);
  for (const key of ALERT_EVENTS_RAW_SEARCH_KEYS) {
    const values = params.getAll(key);
    if (values.length === 1) {
      parsed[key] = values[0];
    } else if (values.length > 1) {
      parsed[key] = values;
    }
  }
  return parsed;
}

/**
 * Router-level `stringifySearch` paired with `parseRouterSearch`. Keys outside
 * `ALERT_EVENTS_RAW_SEARCH_KEYS` delegate directly to `defaultStringifySearch`;
 * string values for raw keys are URL-encoded verbatim without JSON-quoting so
 * links round-trip identically through `parseRouterSearch`.
 */
export function stringifyRouterSearch(search: Record<string, unknown>): string {
  const hasRawStringKey = ALERT_EVENTS_RAW_SEARCH_KEYS.some(
    (key) => Object.hasOwn(search, key) && typeof search[key] === "string",
  );
  if (!hasRawStringKey) {
    return defaultStringifySearch(search);
  }

  const parts: string[] = [];
  for (const [key, value] of Object.entries(search)) {
    if (value === undefined) continue;
    if (RAW_STRING_SEARCH_KEYS.has(key) && typeof value === "string") {
      parts.push(new URLSearchParams([[key, value]]).toString());
    } else {
      const encoded = defaultStringifySearch({ [key]: value });
      if (encoded) {
        parts.push(encoded.startsWith("?") ? encoded.slice(1) : encoded);
      }
    }
  }
  return parts.length > 0 ? `?${parts.join("&")}` : "";
}
