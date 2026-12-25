import assert from "node:assert/strict";
import { defaultParseSearch, defaultStringifySearch } from "@tanstack/react-router";
import { test } from "vitest";

import { searchTraces } from "@/lib/api/traces";
import {
  buildEndpointTraceSearch,
  DEFAULT_TRACE_LIMIT,
  durationMicros,
  parseTraceSearchURL,
  traceSearchFromURL,
  traceSearchToURL,
} from "./traces-search.ts";

test("endpoint row round-trips through an escaped absolute trace search URL", () => {
  const params = buildEndpointTraceSearch(
    {
      service: "checkout api",
      method: "GET",
      route: "/orders/:id & returns",
      route_unmatched: false,
      p95: 12.345,
    },
    { start: 1_787_472_000_000, end: 1_787_475_600_000 },
  );

  assert.deepEqual(params, {
    service: "checkout api",
    operation: "GET /orders/:id & returns",
    start: 1_787_472_000_000_000,
    end: 1_787_475_600_000_000,
    minDuration: "12345us",
    limit: 20,
  });

  const search = traceSearchToURL(params);
  assert.equal(search.start, 1_787_472_000_000_000);
  assert.equal(search.end, 1_787_475_600_000_000);
  assert.equal(search.limit, undefined);
  assert.equal(search.run, 1);

  const encoded = new URLSearchParams(
    Object.entries(search).map(([key, value]) => [key, String(value)]),
  ).toString();
  assert.match(encoded, /service=checkout\+api/);
  assert.match(encoded, /operation=GET\+%2Forders%2F%3Aid\+%26\+returns/);

  const raw = Object.fromEntries(new URLSearchParams(encoded));
  assert.deepEqual(traceSearchFromURL(parseTraceSearchURL(raw)), params);
});

test("trace duration codec accepts microseconds and milliseconds and emits canonical microseconds", () => {
  assert.equal(durationMicros("250us"), 250);
  assert.equal(durationMicros("250µs"), 250);
  assert.equal(durationMicros("0.75ms"), 750);
  assert.equal(durationMicros(" 12.345 ms "), 12_345);
  assert.equal(durationMicros("-1ms"), null);
  assert.equal(durationMicros("1second"), null);
});

test("invalid or incomplete trace URLs fall back without executing a drifting search", () => {
  const valid = traceSearchToURL({
    service: "checkout",
    start: 1_787_472_000_000_000,
    end: 1_787_475_600_000_000,
    minDuration: "1ms",
    limit: 20,
  });

  assert.equal(traceSearchFromURL(parseTraceSearchURL({ ...valid, run: undefined })), null);
  assert.equal(traceSearchFromURL(parseTraceSearchURL({ ...valid, service: " " })), null);
  assert.equal(traceSearchFromURL(parseTraceSearchURL({ ...valid, end: valid.start })), null);
  assert.equal(traceSearchFromURL(parseTraceSearchURL({ ...valid, start: "not-a-time" })), null);
  assert.equal(traceSearchFromURL(parseTraceSearchURL({ ...valid, minDuration: "NaNms" })), null);
  assert.equal(traceSearchFromURL(parseTraceSearchURL({ ...valid, limit: "0" })), null);
  assert.equal(
    traceSearchFromURL(parseTraceSearchURL({ ...valid }))?.limit,
    DEFAULT_TRACE_LIMIT,
  );
});

test("unmatched endpoint row searches by method-only low-cardinality operation name narrowed to server spans", () => {
  const params = buildEndpointTraceSearch(
    {
      service: "checkout",
      method: "GET",
      route: null,
      route_unmatched: true,
      p95: 8.5,
    },
    { start: 1_787_472_000_000, end: 1_787_475_600_000 },
  );

  assert.equal(params.operation, "GET");
  assert.equal(params.tags, '{"span.kind":"server"}');
  const search = traceSearchToURL(params);
  assert.equal(search.operation, "GET");
  assert.equal(search.tags, '{"span.kind":"server"}');
  const encoded = new URLSearchParams(
    Object.entries(search).map(([key, value]) => [key, String(value)]),
  ).toString();
  const raw = Object.fromEntries(new URLSearchParams(encoded));
  assert.deepEqual(traceSearchFromURL(parseTraceSearchURL(raw)), params);
});

test("unknown-method endpoint row searches with HTTP operation name and server span-kind filter", () => {
  const params = buildEndpointTraceSearch(
    {
      service: "checkout",
      method: "_OTHER",
      route: null,
      route_unmatched: true,
      p95: 4,
    },
    { start: 1_787_472_000_000, end: 1_787_475_600_000 },
  );

  assert.equal(params.operation, "HTTP");
  assert.equal(params.tags, '{"span.kind":"server"}');
});

test("unmatched trace search tags survive TanStack Router stringify/parse round-trip and send once-encoded JSON to /api/traces/search", async () => {
  const params = buildEndpointTraceSearch(
    {
      service: "api-gateway",
      method: "GET",
      route: null,
      route_unmatched: true,
      p95: 10,
    },
    { start: 1_787_472_000_000, end: 1_787_475_600_000 },
  );

  // TanStack Router's own codec (single encoding owner) must preserve the exact JSON string across cycles.
  const search1 = traceSearchToURL(params);
  const query1 = defaultStringifySearch(search1);
  const parsed1 = traceSearchFromURL(parseTraceSearchURL(defaultParseSearch(query1)));
  assert.deepEqual(parsed1, params);

  // Re-submitting from parsed form state must produce the identical URL and tags string.
  const query2 = defaultStringifySearch(traceSearchToURL(parsed1!));
  assert.equal(query2, query1);
  const parsed2 = traceSearchFromURL(parseTraceSearchURL(defaultParseSearch(query2)));
  assert.equal(parsed2?.tags, '{"span.kind":"server"}');

  // Unquoted JSON tags pasted into a URL must also parse back to a JSON string (not dropped as an object).
  const unquotedQuery = `?service=api-gateway&operation=GET&start=${params.start}&end=${params.end}&tags=${encodeURIComponent('{"span.kind":"server"}')}&run=1`;
  const parsedUnquoted = traceSearchFromURL(parseTraceSearchURL(defaultParseSearch(unquotedQuery)));
  assert.equal(parsedUnquoted?.tags, '{"span.kind":"server"}');

  // The real API client must send tags={"span.kind":"server"} exactly once-encoded.
  const seenUrls: string[] = [];
  const origFetch = globalThis.fetch;
  const origWindow = (globalThis as { window?: unknown }).window;
  (globalThis as { window?: unknown }).window = { location: { origin: "http://localhost:3100" } };
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    seenUrls.push(String(input));
    return new Response(JSON.stringify({ data: [] }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  }) as typeof fetch;
  try {
    await searchTraces(parsed2!);
  } finally {
    globalThis.fetch = origFetch;
    if (origWindow === undefined) {
      delete (globalThis as { window?: unknown }).window;
    } else {
      (globalThis as { window?: unknown }).window = origWindow;
    }
  }
  assert.equal(seenUrls.length, 1);
  const reqUrl = new URL(seenUrls[0]!, "http://localhost:3100");
  assert.equal(reqUrl.pathname, "/api/traces/search");
  assert.equal(reqUrl.searchParams.get("tags"), '{"span.kind":"server"}');
  assert.match(reqUrl.search, /tags=%7B%22span\.kind%22%3A%22server%22%7D/);
});
