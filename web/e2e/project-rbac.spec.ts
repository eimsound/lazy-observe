import { expect, test, type Page } from "@playwright/test";

let openSeedCounter = 0;

async function openMockSession(
  page: Page,
  session: { username: string; role: "admin" | "user" },
  path: string,
  options?: { project?: string; userTokens?: unknown[] },
): Promise<void> {
  const seedKey = `__lo_e2e_seed_${++openSeedCounter}`;
  await page.addInitScript(
    ({ key, rawSession, project, rawTokens }) => {
      if (window.sessionStorage.getItem(key) === "1") return;
      window.sessionStorage.setItem(key, "1");
      window.localStorage.setItem("lo-language", "zh");
      window.localStorage.setItem("lo-mock-session", rawSession);
      if (project !== undefined) {
        window.localStorage.setItem("lo-project", project);
      } else {
        window.localStorage.removeItem("lo-project");
      }
      if (rawTokens !== undefined) {
        window.localStorage.setItem("lo-mock-user-tokens", rawTokens);
      }
    },
    {
      key: seedKey,
      rawSession: JSON.stringify(session),
      project: options?.project,
      rawTokens: options?.userTokens ? JSON.stringify(options.userTokens) : undefined,
    },
  );
  await page.goto(path);
}

test("0 项目空态：普通用户与全局管理员分别引导至账户设置与项目管理", async ({ page }) => {
  await openMockSession(page, { username: "noproject", role: "user" }, "/");

  await expect(page.getByText("暂无可访问的项目")).toBeVisible();
  await expect(page.getByText("你尚未被加入任何项目，请联系管理员授予项目权限。")).toBeVisible();
  await page.getByRole("button", { name: "前往账户设置" }).click();

  await expect(page).toHaveURL(/\/account$/);
  await expect(page.locator("#profile-display-name")).toBeVisible();
  await expect(page.locator("#user-token-name")).toBeVisible();

  // 0-project user token snippet falls back to <project-slug> rather than a misleading project slug.
  await page.locator("#user-token-name").fill("empty-user-cli");
  await page.getByRole("button", { name: "创建 Token" }).click();
  await expect(page.getByText("API Token 已创建")).toBeVisible();
  await expect(page.getByText("/p/<project-slug>@lou_")).toBeVisible();
  await expect(page.getByText("X-LO-Project: <project-slug>")).toBeVisible();

  await page.goto("/settings/users");
  await expect(page.getByText("无访问权限")).toBeVisible();

  // Admin with 0 projects still retains /settings/* access and gets guided to /settings/projects.
  await openMockSession(page, { username: "emptyadmin", role: "admin" }, "/");
  await expect(page.locator("main").getByText("暂无项目", { exact: true })).toBeVisible();
  await expect(
    page.locator("main").getByText("实例中尚未创建任何项目，请前往项目管理页面新建。"),
  ).toBeVisible();
  await page.getByRole("button", { name: "前往项目管理" }).click();
  await expect(page).toHaveURL(/\/settings\/projects$/);
  await expect(page.getByRole("button", { name: "新建项目" })).toBeVisible();

  await page.goto("/settings/users");
  await expect(page.getByRole("cell", { name: "alice" })).toBeVisible();
});

test("按项目角色隔离：同一用户在 member 与 viewer 项目间切换时能力与顶栏全局角色分离", async ({ page }) => {
  await openMockSession(page, { username: "alice", role: "user" }, "/issues", {
    project: "production",
  });

  // Topbar displays global role ("普通用户") rather than per-project role.
  await page.getByRole("button", { name: "用户菜单" }).click();
  await expect(page.getByText("普通用户", { exact: true })).toBeVisible();
  await page.keyboard.press("Escape");

  // In production, alice is a member: can see alert rules & channels nav and write checkboxes on /issues.
  await expect(page.locator("aside").getByRole("link", { name: "告警规则" })).toBeVisible();
  await expect(page.locator("aside").getByRole("link", { name: "通知渠道" })).toBeVisible();
  await expect(page.locator('main input[type="checkbox"]').first()).toBeVisible();

  // Switch to staging where alice is a viewer: alert rules & channels disappear and /issues becomes read-only.
  await page.getByRole("button", { name: "切换项目" }).click();
  await page.getByRole("menuitem", { name: /预发布/ }).click();

  await expect(page.locator("aside").getByRole("link", { name: "告警规则" })).toHaveCount(0);
  await expect(page.locator("aside").getByRole("link", { name: "通知渠道" })).toHaveCount(0);
  await expect(page.locator('main input[type="checkbox"]')).toHaveCount(0);

  await page.goto("/alerts/rules");
  await expect(page.getByText("无访问权限")).toBeVisible();
  await page.goto("/alerts/channels");
  await expect(page.getByText("无访问权限")).toBeVisible();
});

test("通知渠道按项目隔离：切换项目仅展示目标项目的通知渠道", async ({ page }) => {
  await openMockSession(page, { username: "admin", role: "admin" }, "/alerts/channels", {
    project: "production",
  });
  await expect(page.getByText("Ops Webhook")).toBeVisible();
  await expect(page.getByText("Staging Webhook")).toHaveCount(0);

  await page.getByRole("button", { name: "切换项目" }).click();
  await page.getByRole("menuitem", { name: /预发布/ }).click();

  await expect(page.getByText("Staging Webhook")).toBeVisible();
  await expect(page.getByText("Ops Webhook")).toHaveCount(0);
});

test("项目成员管理：管理员可为 lazy-observe 增删改成员且保留自观测保护", async ({ page }) => {
  await openMockSession(page, { username: "admin", role: "admin" }, "/settings/projects", {
    project: "production",
  });

  const selfRow = page.locator("tbody tr").filter({ hasText: "lazy-observe" }).first();
  await expect(selfRow).toBeVisible();
  await expect(selfRow.getByRole("button", { name: "编辑项目" })).toHaveCount(0);
  await expect(selfRow.getByRole("button", { name: "删除项目" })).toHaveCount(0);

  await selfRow.getByRole("button", { name: "成员" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("lazy-observe 的项目成员")).toBeVisible();
  await expect(dialog.getByText(/该项目暂无显式授权成员/)).toBeVisible();

  // Select alice and add as member.
  await dialog.locator("#pm-user").click();
  await expect(page.getByRole("option", { name: "admin" })).toHaveCount(0);
  await page.getByRole("option", { name: /alice/ }).click();
  await dialog.locator("#pm-role").click();
  await page.getByRole("option", { name: "成员" }).click();
  await dialog.getByRole("button", { name: "添加成员" }).click();

  const aliceRow = dialog.locator("tbody tr").filter({ hasText: "alice" });
  await expect(aliceRow).toBeVisible();

  // Change role to viewer.
  await aliceRow.getByRole("combobox", { name: "项目角色" }).click();
  await page.getByRole("option", { name: "只读" }).click();
  await expect(aliceRow.getByRole("combobox", { name: "项目角色" })).toContainText("只读");

  // Remove member.
  await aliceRow.getByRole("button", { name: "移除成员" }).click();
  await page.getByRole("button", { name: "移除成员" }).last().click();
  await expect(dialog.getByText(/该项目暂无显式授权成员/)).toBeVisible();
});

test("个人 API Token 项目范围选择：支持指定项目、0 项目 fail-closed 展示与 data-lo-block 遮罩", async ({ page }) => {
  const orphanedToken = {
    id: "99",
    name: "deleted-project-token",
    prefix: "lou_orphaned",
    created_at: "2026-11-21T00:00:00Z",
    last_used_at: null,
    revoked: false,
    project_scope: "selected_projects",
    project_ids: [],
  };

  await openMockSession(page, { username: "admin", role: "admin" }, "/account", {
    project: "production",
    userTokens: [orphanedToken],
  });

  // Card and fail-closed 0-project badge render with data-lo-block intact.
  const tokenCard = page.locator("[data-lo-block]").filter({ hasText: "个人 API Token" }).first();
  await expect(tokenCard).toBeVisible();
  await expect(tokenCard.getByText("0 个项目（无权限）")).toBeVisible();

  await page.locator("#user-token-name").fill("staging-scoped");
  await page.locator("#user-token-scope").click();
  await page.getByRole("option", { name: "指定项目" }).click();

  const createBtn = page.getByRole("button", { name: "创建 Token" });
  await expect(createBtn).toBeDisabled();

  await tokenCard.locator("label").filter({ hasText: "预发布" }).locator('input[type="checkbox"]').check();
  await expect(createBtn).toBeEnabled();
  await createBtn.click();

  const banner = tokenCard.locator("[data-lo-block]").filter({ hasText: "API Token 已创建" });
  await expect(banner).toBeVisible();
  await expect(banner.getByText("/p/staging@lou_")).toBeVisible();
  await expect(tokenCard.getByRole("row", { name: /staging-scoped/ })).toContainText("预发布");
});
