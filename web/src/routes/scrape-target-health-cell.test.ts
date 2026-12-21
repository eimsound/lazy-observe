import assert from "node:assert/strict";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { test } from "vitest";

import { TooltipProvider } from "@/components/ui/tooltip";
import { en } from "@/lib/i18n/locales/en";
import { zh } from "@/lib/i18n/locales/zh";
import { resolveTargetHealthView } from "./scrape-target-health.ts";
import { ScrapeTargetHealthCell } from "./scrape-target-health-cell.tsx";

function renderCell(
  dict: typeof en | typeof zh,
  target: { enabled: boolean },
  health?: {
    status: "up" | "down" | "unknown";
    last_scrape_at: string | null;
    scrape_job: string;
    last_error?: string;
  },
): string {
  const view = resolveTargetHealthView(target, health);
  return renderToStaticMarkup(
    createElement(
      TooltipProvider,
      null,
      createElement(ScrapeTargetHealthCell, {
        status: view.status,
        statusLabel: dict.scrapeTargets[`status_${view.status}`],
        lastScrapeText: view.lastScrapeAt ?? undefined,
        lastError: view.lastError,
        lastErrorLabel: dict.scrapeTargets.lastErrorLabel,
        lastErrorAria: view.lastError
          ? dict.scrapeTargets.lastErrorAria.replace("{{error}}", view.lastError)
          : undefined,
      }),
    ),
  );
}

test("renders accessible last_error button without title attribute when enabled and down or unknown", () => {
  const reason = "outbound target address is blocked by policy";
  for (const status of ["down", "unknown"] as const) {
    for (const dict of [en, zh]) {
      const html = renderCell(
        dict,
        { enabled: true },
        {
          status,
          last_scrape_at: "2026-12-20T00:00:00Z",
          scrape_job: "scrape-1",
          last_error: reason,
        },
      );
      assert.match(html, /<button[^>]*type="button"/);
      assert.match(html, new RegExp(reason));
      assert.match(
        html,
        new RegExp(`aria-label="${dict.scrapeTargets.lastErrorAria.replace("{{error}}", reason)}"`),
      );
      assert.doesNotMatch(html, /\btitle=/);
      assert.match(html, /truncate optical-center/);
    }
  }
});

test("hides last_error when target is up, disabled, or has no error", () => {
  const reason = "scrape egress proxy is not serving";

  // Enabled + up must hide last_error even if unexpectedly present.
  const upHtml = renderCell(
    en,
    { enabled: true },
    {
      status: "up",
      last_scrape_at: "2026-12-20T00:00:00Z",
      scrape_job: "scrape-1",
      last_error: reason,
    },
  );
  assert.doesNotMatch(upHtml, /<button/);
  assert.doesNotMatch(upHtml, new RegExp(reason));

  // Disabled must always resolve to unknown and hide timestamp + last_error.
  const disabledView = resolveTargetHealthView(
    { enabled: false },
    {
      status: "down",
      last_scrape_at: "2026-12-20T00:00:00Z",
      scrape_job: "scrape-2",
      last_error: reason,
    },
  );
  assert.deepEqual(disabledView, { status: "unknown", lastScrapeAt: null });
  const disabledHtml = renderCell(
    zh,
    { enabled: false },
    {
      status: "down",
      last_scrape_at: "2026-12-20T00:00:00Z",
      scrape_job: "scrape-2",
      last_error: reason,
    },
  );
  assert.match(disabledHtml, /未知/);
  assert.doesNotMatch(disabledHtml, /2026-12-20T00:00:00Z/);
  assert.doesNotMatch(disabledHtml, /<button/);
  assert.doesNotMatch(disabledHtml, new RegExp(reason));

  // Enabled + down with no last_error renders status cleanly without error button.
  const cleanDownHtml = renderCell(
    en,
    { enabled: true },
    {
      status: "down",
      last_scrape_at: "2026-12-20T00:00:00Z",
      scrape_job: "scrape-3",
    },
  );
  assert.match(cleanDownHtml, /Down/);
  assert.doesNotMatch(cleanDownHtml, /<button/);
});
