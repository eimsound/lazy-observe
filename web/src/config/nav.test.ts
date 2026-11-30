import assert from "node:assert/strict";
import { test } from "vitest";

import { canAccessNavItem, NAV_GROUPS, NAV_ITEMS, resolveNavItem, SECONDARY_NAV_ITEMS } from "./nav.ts";

test("resolveNavItem matches on path boundaries only", () => {
  assert.equal(resolveNavItem("/")?.to, "/");
  assert.equal(resolveNavItem("/account")?.to, "/account");
  assert.equal(resolveNavItem("/account/")?.to, "/account");
  assert.equal(resolveNavItem("/accountx"), undefined);

  assert.equal(resolveNavItem("/settings"), undefined);
  assert.equal(resolveNavItem("/settingsx"), undefined);
  assert.equal(resolveNavItem("/settings/projects")?.to, "/settings/projects");
  assert.equal(resolveNavItem("/settings/projectsx"), undefined);

  assert.equal(resolveNavItem("/alerts/settings")?.to, "/alerts/settings");
  assert.equal(resolveNavItem("/alerts/settings/")?.to, "/alerts/settings");
  // Must fall back to /alerts rather than falsely prefix-matching /alerts/settings.
  assert.equal(resolveNavItem("/alerts/settingsx")?.to, "/alerts");
});

test("sidebar groups separate alerts, system admin routes, and account route", () => {
  const groupKeys = NAV_GROUPS.map((g) => g.labelKey);
  assert.equal(groupKeys.includes("nav.groupSystem"), true);
  assert.equal(groupKeys.includes("nav.groupManage"), false);

  const systemGroup = NAV_GROUPS.find((g) => g.labelKey === "nav.groupSystem");
  assert.deepEqual(
    systemGroup?.items.map((item) => item.to),
    [
      "/settings/projects",
      "/settings/users",
      "/settings/audit",
      "/settings/diagnostics",
      "/settings/ai",
    ],
  );

  const alertsGroup = NAV_GROUPS.find((g) => g.labelKey === "nav.groupAlerts");
  assert.deepEqual(
    alertsGroup?.items.map((item) => item.to),
    [
      "/alerts",
      "/alerts/rules",
      "/alerts/silences",
      "/alerts/inhibitions",
      "/alerts/channels",
      "/alerts/notifications",
      "/alerts/settings",
    ],
  );

  const accountItem = SECONDARY_NAV_ITEMS.find((item) => item.to === "/account");
  assert.ok(accountItem, "/account must exist in SECONDARY_NAV_ITEMS");
  assert.ok(
    NAV_ITEMS.some((item) => item.to === "/account"),
    "/account must exist in NAV_ITEMS",
  );
  assert.equal(canAccessNavItem(accountItem, "viewer"), true);
  assert.equal(canAccessNavItem(accountItem, "member"), true);
  assert.equal(canAccessNavItem(accountItem, "admin"), true);
});
