import assert from "node:assert/strict";
import { test } from "vitest";

import {
  isGlobalProjectRoute,
  routeProjectScopeKey,
  shouldRemountOnProjectChange,
} from "./route-scope.ts";

test("project-scoped business pages remount cleanly when switching projects", () => {
  const projectScopedPaths = [
    "/",
    "/issues",
    "/issues/42",
    "/replays",
    "/replays/sess_1",
    "/performance",
    "/llm",
    "/infrastructure/hosts",
    "/infrastructure/hosts/node-1",
    "/infrastructure/scrape-targets",
    "/alerts/rules",
    "/alerts/silences",
    "/alerts/inhibitions",
    "/alerts/channels",
    "/alerts/notifications",
    "/alerts/settings",
    "/accountx",
    "/traces/0123456789abcdef",
  ];

  for (const path of projectScopedPaths) {
    assert.equal(shouldRemountOnProjectChange(path), true, `${path} should remount on project change`);
    assert.equal(routeProjectScopeKey(path, "prod"), "project:prod");
    assert.equal(routeProjectScopeKey(path, "staging"), "project:staging");
    assert.notEqual(
      routeProjectScopeKey(path, "prod"),
      routeProjectScopeKey(path, "staging"),
    );
  }
});

test("global management pages and URL-synced workspaces keep a stable layout key", () => {
  const stablePaths = [
    "/account",
    "/settings/projects",
    "/settings/users",
    "/settings/audit",
    "/settings/diagnostics",
    "/settings/ai",
    "/alerts",
    "/logs",
    "/metrics",
    "/traces",
    "/profiling",
  ];

  for (const path of stablePaths) {
    assert.equal(shouldRemountOnProjectChange(path), false, `${path} should keep stable layout key`);
    assert.equal(routeProjectScopeKey(path, "prod"), "global");
    assert.equal(routeProjectScopeKey(path, "staging"), "global");
  }
});

test("isGlobalProjectRoute permits account and instance settings without an active project", () => {
  for (const path of [
    "/account",
    "/account/",
    "/settings/projects",
    "/settings/users",
    "/settings/audit",
    "/settings/diagnostics",
    "/settings/ai",
  ]) {
    assert.equal(isGlobalProjectRoute(path), true, `${path} should be accessible with 0 projects`);
  }

  for (const path of [
    "/",
    "/logs",
    "/metrics",
    "/traces",
    "/traces/0123456789abcdef",
    "/profiling",
    "/issues",
    "/replays",
    "/performance",
    "/llm",
    "/infrastructure/hosts",
    "/infrastructure/scrape-targets",
    "/alerts",
    "/alerts/rules",
    "/alerts/silences",
    "/alerts/inhibitions",
    "/alerts/channels",
    "/alerts/notifications",
    "/alerts/settings",
    "/accountx",
  ]) {
    assert.equal(isGlobalProjectRoute(path), false, `${path} requires an accessible project`);
  }
});
