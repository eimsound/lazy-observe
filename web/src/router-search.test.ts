import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { defaultParseSearch, defaultStringifySearch } from "@tanstack/react-router";
import { test } from "vitest";

import { parseRouterSearch, stringifyRouterSearch } from "./router-search.ts";
import { ALERT_EVENTS_RAW_SEARCH_KEYS } from "./routes/alert-events-search.ts";

test("parseRouterSearch and stringifyRouterSearch match TanStack defaults for all non-raw keys", () => {
  const objects: Array<Record<string, unknown>> = [
    {},
    { q: "level:error", run: 1, limit: 100, start: 1700000000000, end: 1700003600000 },
    { flagTrue: true, flagFalse: false, zero: 0, negative: -42, float: 3.14 },
    { empty: "", whitespace: "   ", omitted: undefined, nil: null },
    {
      numStr: "500",
      sciStr: "1e3",
      boolStr: "true",
      nullStr: "null",
      quotedStr: '"quoted"',
      arrayStr: "[1]",
      objectStr: '{"a":1}',
    },
    {
      filters: [
        { field: "service", op: "=", value: "api" },
        { field: "status", op: "!=", value: "200" },
      ],
      nested: { a: 1, b: { c: [true, false, null, "x"] } },
      tags: ["prod", "canary", 500],
    },
    {
      redirect: "/alerts?project=staging&rule=HighErrorRate#events",
      q: "a&b=c%20+d#e",
      service: "订单服务",
      status: "firing",
    },
  ];

  for (const obj of objects) {
    const gotString = stringifyRouterSearch(obj);
    const wantString = defaultStringifySearch(obj);
    assert.equal(gotString, wantString, `stringify mismatch for ${JSON.stringify(obj)}`);

    const gotParsed = parseRouterSearch(gotString);
    const wantParsed = defaultParseSearch(wantString);
    assert.deepEqual(gotParsed, wantParsed, `parse mismatch for ${gotString}`);
  }

  const rawSearchStrings = [
    "",
    "?",
    "?run=1&start=1700000000000&end=1700003600000&limit=50",
    "run=1&flag=true&off=false&nothing=null",
    "?q=%22500%22&n=500&sci=1e3&arr=%5B1%2C2%5D&obj=%7B%22a%22%3A1%7D",
    "?empty=&dup=1&dup=2&dup=true",
    "?q=a%26b%3Dc%2520%2Bd%23e&service=%E8%AE%A2%E5%8D%95",
  ];

  for (const searchStr of rawSearchStrings) {
    assert.deepEqual(
      parseRouterSearch(searchStr),
      defaultParseSearch(searchStr),
      `parse mismatch for raw string ${searchStr}`,
    );
  }
});

test("mixed search objects preserve default serialization for non-raw keys and raw strings for alert-events keys", () => {
  const search: Record<string, unknown> = {
    status: "firing",
    rule: "500",
    fingerprint: "1e3",
    run: 1,
    flag: true,
    q: "500",
    filters: [{ field: "level", op: "=", value: "error" }],
    empty: "",
    omitted: undefined,
  };

  const serialized = stringifyRouterSearch(search);
  const params = new URLSearchParams(serialized.slice(1));
  assert.equal(params.get("rule"), "500");
  assert.equal(params.get("fingerprint"), "1e3");
  assert.equal(params.get("status"), "firing");
  assert.equal(params.get("run"), "1");
  assert.equal(params.get("flag"), "true");
  assert.equal(params.get("q"), '"500"');
  assert.equal(params.get("empty"), "");
  assert.equal(params.has("omitted"), false);

  const reparsed = parseRouterSearch(serialized);
  assert.equal(reparsed.rule, "500");
  assert.equal(reparsed.fingerprint, "1e3");
  assert.equal(reparsed.status, "firing");
  assert.equal(reparsed.run, 1);
  assert.equal(reparsed.flag, true);
  assert.equal(reparsed.q, "500");
  assert.deepEqual(reparsed.filters, [{ field: "level", op: "=", value: "error" }]);
  assert.equal(reparsed.empty, "");
});

test("router.tsx wires parseRouterSearch and stringifyRouterSearch and shares ALERT_EVENTS_RAW_SEARCH_KEYS", () => {
  assert.deepEqual([...ALERT_EVENTS_RAW_SEARCH_KEYS], ["fingerprint", "rule"]);
  const routerSource = readFileSync(new URL("./router.tsx", import.meta.url), "utf8");
  assert.match(routerSource, /parseSearch:\s*parseRouterSearch/);
  assert.match(routerSource, /stringifySearch:\s*stringifyRouterSearch/);
});
