import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "vitest";

import { normalizeEndpointStatsResponse } from "./performance-contract.ts";

const ROUTE_CONTRACT_PATH = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "../../../../sdk/testdata/http/route_contract.json",
);

test("normalizes matched and unmatched endpoints from shared route contract", () => {
  const contract = JSON.parse(readFileSync(ROUTE_CONTRACT_PATH, "utf8")) as {
    cases: Array<{
      name: string;
      method: string;
      expect: { gateway_method: string; gateway_route: string | null; gateway_unmatched: boolean };
    }>;
  };
  const response = normalizeEndpointStatsResponse({
    start: 1784368800000,
    end: 1784368920000,
    step_seconds: 60,
    endpoints: contract.cases.map((tc) => ({
      service: "checkout",
      method: tc.expect.gateway_method,
      route: tc.expect.gateway_route,
      route_unmatched: tc.expect.gateway_unmatched,
      throughput: 0.025,
      p50: 30,
      p95: 48,
      p99: 49.6,
      error_rate: 0.3333333333333333,
      series: [{
        time: 1784368800000,
        throughput: 0.03333333333333333,
        p50: 20,
        p95: 29,
        p99: 29.8,
        error_rate: 0.5,
      }],
    })),
    truncated: false,
  });

  assert.equal(response.endpoints.length, contract.cases.length);
  for (let i = 0; i < contract.cases.length; i++) {
    const tc = contract.cases[i]!;
    const ep = response.endpoints[i]!;
    assert.equal(ep.service, "checkout");
    assert.equal(ep.method, tc.expect.gateway_method);
    assert.equal(ep.route, tc.expect.gateway_route);
    assert.equal(ep.route_unmatched, tc.expect.gateway_unmatched);
  }
});

test("rejects inconsistent route and route_unmatched combinations", () => {
  const base = {
    start: 1,
    end: 2,
    step_seconds: 1,
    truncated: false,
  };
  const baseEndpoint = {
    service: "api",
    method: "GET",
    throughput: 1,
    p50: 1,
    p95: 2,
    p99: 3,
    error_rate: 0,
    series: [],
  };
  assert.throws(
    () => normalizeEndpointStatsResponse({ ...base, endpoints: [{ ...baseEndpoint, route: "/ok" }] }),
    /route_unmatched must be boolean/,
  );
  assert.throws(
    () =>
      normalizeEndpointStatsResponse({
        ...base,
        endpoints: [{ ...baseEndpoint, route: null, route_unmatched: false }],
      }),
    /must be a non-empty string/,
  );
  assert.throws(
    () =>
      normalizeEndpointStatsResponse({
        ...base,
        endpoints: [{ ...baseEndpoint, route: "", route_unmatched: false }],
      }),
    /must be a non-empty string/,
  );
  assert.throws(
    () =>
      normalizeEndpointStatsResponse({
        ...base,
        endpoints: [{ ...baseEndpoint, route: "/unexpected", route_unmatched: true }],
      }),
    /route must be null when route_unmatched is true/,
  );
});

test("normalizes the trace-derived endpoint envelope and time series", () => {
  const response = normalizeEndpointStatsResponse(JSON.parse(`{
    "start": 1784368800000,
    "end": 1784368920000,
    "step_seconds": 60,
    "endpoints": [{
      "service": "checkout",
      "method": "POST",
      "route": "/orders/:id",
      "route_unmatched": false,
      "throughput": 0.025,
      "p50": 30,
      "p95": 48,
      "p99": 49.6,
      "error_rate": 0.3333333333333333,
      "series": [{
        "time": 1784368800000,
        "throughput": 0.03333333333333333,
        "p50": 20,
        "p95": 29,
        "p99": 29.8,
        "error_rate": 0.5
      }]
    }],
    "truncated": false
  }`));

  assert.equal(response.endpoints[0]?.service, "checkout");
  assert.equal(response.endpoints[0]?.p99, 49.6);
  assert.equal(response.endpoints[0]?.series[0]?.p95, 29);
});

test("rejects legacy arrays and incomplete endpoint statistics", () => {
  assert.throws(() => normalizeEndpointStatsResponse([]), /must be an object/);
  assert.throws(
    () =>
      normalizeEndpointStatsResponse({
        start: 1,
        end: 2,
        step_seconds: 1,
        endpoints: [
          {
            service: "api",
            method: "GET",
            route: "/healthz",
            route_unmatched: false,
            throughput: 1,
            p50: 1,
            p95: 2,
            p99: 3,
            error_rate: 0,
          },
        ],
        truncated: false,
      }),
    /series must be an array/,
  );
});

test("clamps extrapolated error_rate above 1 while rejecting negative or non-finite values", () => {
  const valid = {
    start: 1,
    end: 2,
    step_seconds: 1,
    endpoints: [
      {
        service: "api",
        method: "GET",
        route: "/healthz",
        route_unmatched: false,
        throughput: 1,
        p50: 1,
        p95: 2,
        p99: 3,
        error_rate: 0,
        series: [],
      },
    ],
    truncated: false,
  };
  const clamped = normalizeEndpointStatsResponse({
    ...valid,
    endpoints: [{ ...valid.endpoints[0], error_rate: 1.1 }],
  });
  assert.equal(clamped.endpoints[0]?.error_rate, 1);
  assert.throws(
    () => normalizeEndpointStatsResponse({ ...valid, endpoints: [{ ...valid.endpoints[0], error_rate: -0.1 }] }),
    /non-negative finite number/,
  );
  assert.throws(
    () => normalizeEndpointStatsResponse({ ...valid, endpoints: [{ ...valid.endpoints[0], p95: Number.NaN }] }),
    /non-negative finite number/,
  );
});
