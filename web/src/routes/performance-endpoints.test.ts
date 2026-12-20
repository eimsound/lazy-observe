import assert from "node:assert/strict";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { test } from "vitest";

import { TooltipProvider } from "@/components/ui/tooltip";
import { en } from "@/lib/i18n/locales/en";
import { zh } from "@/lib/i18n/locales/zh";
import { EndpointRouteCell } from "./performance-endpoint-cell.tsx";
import {
  compareEndpointRoutes,
  endpointRowKey,
  formatEndpointRoute,
} from "./performance-endpoints.ts";

function makeTranslator(dict: { performance: Record<string, string> }) {
  return (key: string): string => {
    const [, field] = key.split(".");
    const value = field ? dict.performance[field] : undefined;
    if (!value) throw new Error(`missing i18n key: ${key}`);
    return value;
  };
}

test("renders localized unmatched route label in English and Chinese without empty strings", () => {
  const unmatched = {
    service: "checkout",
    method: "GET",
    route: null,
    route_unmatched: true,
  };

  for (const [lang, dict] of [
    ["en", en],
    ["zh", zh],
  ] as const) {
    const t = makeTranslator(dict);
    const label = formatEndpointRoute(unmatched, t);
    assert.equal(label, dict.performance.unmatchedRoute);
    assert.ok(label.trim().length > 0, `${lang} unmatched label must be non-empty`);
    assert.notEqual(label, "null");

    const html = renderToStaticMarkup(
      createElement(
        TooltipProvider,
        null,
        createElement(EndpointRouteCell, {
          endpoint: unmatched,
          routeLabel: label,
          routeHint: dict.performance.unmatchedRouteHint,
        }),
      ),
    );
    assert.match(html, new RegExp(label.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")));
    assert.match(html, /italic text-muted-foreground/);
    assert.doesNotMatch(html, />null</);
    assert.doesNotMatch(html, /\btitle=/);
    assert.match(html, /aria-label="[^"]*Express[^"]*"/);
    assert.match(html, />GET</);
    assert.match(html, />checkout</);
  }
});

test("renders matched routes verbatim in monospace and sorts unmatched routes deterministically", () => {
  const t = makeTranslator(en);
  const matched = {
    service: "checkout",
    method: "POST",
    route: "/orders/:id",
    route_unmatched: false,
  };
  const root = {
    service: "checkout",
    method: "GET",
    route: "/",
    route_unmatched: false,
  };
  const unmatched = {
    service: "checkout",
    method: "GET",
    route: null,
    route_unmatched: true,
  };

  const label = formatEndpointRoute(matched, t);
  assert.equal(label, "/orders/:id");
  const html = renderToStaticMarkup(
    createElement(EndpointRouteCell, { endpoint: matched, routeLabel: label }),
  );
  assert.match(html, /font-mono/);
  assert.match(html, /\/orders\/:id/);

  const sorted = [unmatched, matched, root].sort(compareEndpointRoutes);
  assert.deepEqual(
    sorted.map((item) => item.route),
    ["/", "/orders/:id", null],
  );
  assert.notEqual(
    endpointRowKey(unmatched),
    endpointRowKey({ service: "checkout", method: "GET", route: "unmatched", route_unmatched: false }),
  );
});
