import { expect, test, type Page } from "@playwright/test";

// Console links from alert notifications: `?project=` selects the project,
// `/alerts?fingerprint=|rule=` narrows the event list.

async function open(page: Page, path: string): Promise<void> {
  await page.addInitScript(() => {
    window.localStorage.setItem("lo-language", "zh");
    window.localStorage.setItem("lo-mock-session", JSON.stringify({ username: "member", role: "user" }));
    window.localStorage.setItem("lo-project", "production");
  });
  await page.goto(path);
}

test("告警链接：?project= 切换到链接项目并从 URL 移除，规则筛选可清除", async ({ page }) => {
  await open(page, "/alerts?project=staging&rule=HighErrorRate");

  const chip = page.getByText("规则：HighErrorRate");
  await expect(chip).toBeVisible();
  await expect(page).toHaveURL(/\/alerts\?rule=HighErrorRate$/);
  await expect.poll(() => page.evaluate(() => window.localStorage.getItem("lo-project"))).toBe("staging");

  const rows = page.locator("tbody tr");
  await expect(rows.first()).toBeVisible();
  for (const text of await rows.allInnerTexts()) {
    expect(text).toContain("HighErrorRate");
  }

  await page.getByRole("button", { name: "清除筛选" }).click();
  await expect(chip).toBeHidden();
  await expect(page).toHaveURL(/\/alerts$/);
});

test("告警链接：已清理的事件指纹显示指纹筛选与清除动作", async ({ page }) => {
  await open(page, "/alerts?fingerprint=deadbeefdeadbeef");

  await expect(page.getByText("指纹：deadbeefdeadbeef")).toBeVisible();
  await expect(page.getByText("暂无告警事件")).toBeVisible();
  await page.getByRole("button", { name: "清除筛选" }).last().click();
  await expect(page.getByText("指纹：deadbeefdeadbeef")).toBeHidden();
  await expect(page.locator("tbody tr").first()).toBeVisible();
});

test("告警链接：不可访问的项目不回落到其他项目", async ({ page }) => {
  await open(page, "/issues/42?project=gone");

  await expect(page.getByText("无法打开项目 gone")).toBeVisible();
  await page.getByRole("button", { name: "打开 生产环境" }).click();
  await expect(page).toHaveURL(/\/$/);
  await expect(page.getByText("无法打开项目 gone")).toBeHidden();
});

test("告警链接：手动切换项目后清除上一个项目的事件筛选", async ({ page }) => {
  await open(page, "/alerts?rule=HighErrorRate&status=resolved");
  await expect(page.getByText("规则：HighErrorRate")).toBeVisible();

  await page.getByRole("button", { name: "切换项目" }).click();
  await page.getByRole("menuitem", { name: /预发布/ }).click();

  await expect(page).toHaveURL(/\/alerts$/);
  await expect(page.getByText("规则：HighErrorRate")).toBeHidden();
});

test("告警事件页：触发中计数徽章不随已恢复筛选消失", async ({ page }) => {
  await open(page, "/alerts");

  const firingBadge = page.getByText(/\d+\+? 条触发中/);
  await expect(firingBadge).toBeVisible();
  const initialText = await firingBadge.textContent();

  await page.getByRole("button", { name: "已恢复" }).click();
  await expect(page).toHaveURL(/\/alerts\?status=resolved$/);
  await expect(firingBadge).toBeVisible();
  await expect(firingBadge).toHaveText(initialText ?? "");
});

test("告警链接：长多字节中文规则名（91 字符 / 273 字节）完整保留在 URL 与筛选标签中", async ({ page }) => {
  const longChineseRule = "告".repeat(91);
  await open(page, `/alerts?rule=${encodeURIComponent(longChineseRule)}`);

  const chip = page.getByText(`规则：${longChineseRule}`);
  await expect(chip).toBeVisible();
  await expect(page.getByText("暂无告警事件")).toBeVisible();
  await page.getByRole("button", { name: "清除筛选" }).first().click();
  await expect(chip).toBeHidden();
  await expect(page).toHaveURL(/\/alerts$/);
});

const ruleNames = [
  { name: "500", reloadBeforeStatus: true },
  { name: "true", reloadBeforeStatus: true },
  { name: "1e3", reloadBeforeStatus: false },
  { name: '"quoted"', reloadBeforeStatus: false },
];

for (const { name, reloadBeforeStatus } of ruleNames) {
  test(`告警链接：规则名 ${name} 在深链、刷新和页内筛选导航后均原样保留`, async ({ page }) => {
    await page.addInitScript(() => {
      window.localStorage.setItem("lo-language", "zh");
      window.localStorage.setItem("lo-mock-session", JSON.stringify({ username: "member", role: "user" }));
      if (!window.localStorage.getItem("lo-project")) {
        window.localStorage.setItem("lo-project", "production");
      }
    });

    await page.goto(`/alerts?project=staging&rule=${encodeURIComponent(name)}`);

    const chip = page.getByText(`规则：${name}`, { exact: true });
    await expect(chip).toBeVisible();
    await expect(page.getByText("暂无告警事件")).toBeVisible();
    await expect(page.locator("tbody tr")).toHaveCount(0);
    await expect.poll(() => new URL(page.url()).searchParams.get("project")).toBeNull();
    await expect.poll(() => new URL(page.url()).searchParams.get("rule")).toBe(name);

    if (reloadBeforeStatus) {
      await page.reload();
      await expect(chip).toBeVisible();
      await expect(page.getByText("暂无告警事件")).toBeVisible();
      await expect(page.locator("tbody tr")).toHaveCount(0);
      await expect.poll(() => new URL(page.url()).searchParams.get("rule")).toBe(name);
    }

    // Exercise in-app TanStack Router navigation (`stringifySearch`) while the rule filter is active.
    await page.getByRole("button", { name: "触发中" }).click();
    await expect.poll(() => new URL(page.url()).searchParams.get("status")).toBe("firing");
    await expect.poll(() => new URL(page.url()).searchParams.get("rule")).toBe(name);
    await expect(chip).toBeVisible();

    await page.reload();
    await expect(chip).toBeVisible();
    await expect(page.getByText("暂无告警事件")).toBeVisible();
    await expect(page.locator("tbody tr")).toHaveCount(0);
    await expect.poll(() => new URL(page.url()).searchParams.get("status")).toBe("firing");
    await expect.poll(() => new URL(page.url()).searchParams.get("rule")).toBe(name);

    // Clearing the rule filter recovers the unfiltered firing events.
    await page.getByRole("button", { name: "清除筛选" }).first().click();
    await expect(page.locator("tbody tr").first()).toBeVisible();
    await expect.poll(() => new URL(page.url()).searchParams.get("rule")).toBeNull();
    await expect.poll(() => new URL(page.url()).searchParams.get("status")).toBe("firing");
  });
}
