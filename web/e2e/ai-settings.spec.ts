import { expect, test, type Page } from "@playwright/test";

async function open(page: Page, username = "admin") {
  await page.addInitScript((name) => {
    localStorage.setItem("lo-language", "en");
    localStorage.setItem("lo-project", "production");
    localStorage.setItem("lo-mock-session", JSON.stringify({ username: name, role: name === "admin" ? "admin" : "user" }));
  }, username);
  await page.goto("/settings/ai");
}

async function select(page: Page, id: string, name: string) {
  await page.locator(id).click();
  await page.getByRole("option", { name, exact: true }).click();
}

test("admin configures Issue AI and tests the saved model from the gateway", async ({ page }) => {
  await open(page);
  await page.locator("#ai-enabled").click();
  await select(page, "#ai-provider", "DeepSeek");
  await expect(page.locator("textarea, .cm-editor")).toHaveCount(0);
  await page.locator("#ai-model").fill("deepseek-chat");
  await page.locator("#ai-key").fill("mock-key");
  await select(page, "#ai-reasoning_effort", "max");
  await select(page, '[id="ai-thinking.type"]', "disabled");
  await expect(page.locator("#ai-reasoning_effort")).toHaveText("max");
  await page.locator("#issue_analysis_retry_count").fill("0");
  await page.locator("#issue_analysis_context_budget_bytes").fill("8192");
  await expect(page.getByText("8 KiB", { exact: true })).toBeVisible();
  await page.locator("#issue_analysis_connect_timeout_seconds").fill("5");
  await page.locator("#issue_analysis_total_timeout_seconds").fill("120");
  const retention = page.locator("#issue_analysis_history_retention_days");
  const output = page.locator("#issue_analysis_max_output_tokens");
  const warning = page.getByText(/Cleanup will delete older/);
  await expect(page.getByText("Inherited from logs · 14 days")).toBeVisible();
  await retention.fill("7");
  await expect(warning).toBeVisible();
  await retention.fill("30");
  await expect(warning).toHaveCount(0);
  await output.fill("2048");
  const save = page.getByRole("button", { name: "Save configuration" });
  await save.click();
  await expect(page.getByText("Configuration saved and applied")).toBeVisible();
  await page.reload();
  await expect(output).toHaveValue("2048");
  await expect(page.locator("#ai-reasoning_effort")).toHaveText("max");
  await expect(page.locator('[id="ai-thinking.type"]')).toHaveText("disabled");
  await expect(page.locator("#issue_analysis_retry_count")).toHaveValue("0");
  await expect(page.locator("#issue_analysis_context_budget_bytes")).toHaveValue("8192");
  await expect(page.locator("#issue_analysis_connect_timeout_seconds")).toHaveValue("5");
  await expect(page.locator("#issue_analysis_total_timeout_seconds")).toHaveValue("120");
  await retention.clear();
  await output.clear();
  await expect(warning).toBeVisible();
  await save.click();
  await expect(warning).toHaveCount(0);
  await page.getByRole("button", { name: "Test from gateway" }).click();
  const result = page.getByRole("status").filter({ hasText: "Connection OK" });
  for (const value of ["gateway", "342 ms", "deepseek-chat", "pong", "stop", "req-mock-001"]) {
    await expect(result).toContainText(value);
  }
  await page.reload();
  await expect(retention).toHaveValue("");
  await expect(output).toHaveValue("");
  await page.locator("#ai-enabled").click();
  await expect(page.getByText(/cancel all pending and running/)).toBeVisible();
  await select(page, "#ai-provider", "Anthropic");
  await expect(output).toHaveAttribute("placeholder", /16384/);
});

test("agent token is shown once, then only its prefix can be viewed and revoked", async ({ page }) => {
  await open(page);
  await page.getByRole("button", { name: "Create agent token" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Token name").fill("west runner");
  await dialog.getByRole("button", { name: "Create", exact: true }).click();
  const plaintext = dialog.locator("code");
  await expect(plaintext).toHaveText(/^loa_[a-f0-9]{48}$/);
  const secret = await plaintext.innerText();
  await expect(dialog.getByRole("button", { name: "Copy" })).toBeVisible();
  await dialog.getByRole("button", { name: "Close" }).click();
  await expect(dialog).toHaveCount(0);
  await expect(page.locator("body")).not.toContainText(secret);
  const row = page.getByRole("row").filter({ hasText: "west runner" });
  await expect(row).toContainText(secret.slice(0, 12));
  await expect(row).toContainText("Active");
  await row.getByRole("button", { name: "Revoke" }).click();
  await dialog.getByRole("button", { name: "Revoke" }).click();
  await expect(row).toContainText("Revoked");
  await expect(row.getByRole("button")).toHaveCount(0);
  await page.getByRole("button", { name: "Create agent token" }).click();
  await expect(dialog.getByLabel("Token name")).toHaveValue("");
  await expect(page.locator("body")).not.toContainText(secret);
});

test("registered agents show instance, version, concurrency, heartbeat and availability", async ({ page }) => {
  await open(page);
  const local = page.getByRole("row").filter({ hasText: "Local worker" });
  for (const value of ["gateway-01", "embedded", "v1.2.0", "2026-12-21", "Online"]) {
    await expect(local).toContainText(value);
  }
  await expect(local.getByRole("cell", { name: "2", exact: true })).toBeVisible();
  const external = page.getByRole("row").filter({ hasText: "EU worker" });
  await expect(external).toContainText("external");
  await expect(external).toContainText("Offline");
});

test("project switches isolate automatic analysis, limits and notifications", async ({ page }) => {
  await open(page);
  const project = page.locator("#ai-project");
  await expect(project).toHaveText("生产环境");
  const enabled = page.getByRole("switch", { name: "Automatic Issue analysis" });
  const notify = page.getByRole("switch", { name: "Notify on completion" });
  const limit = page.getByLabel("Daily limit");
  await enabled.click();
  await notify.click();
  await limit.fill("123");
  await page.getByRole("button", { name: "Save project policy" }).click();
  await expect(page.getByText("Project policy saved")).toBeVisible();
  await select(page, "#ai-project", "预发布");
  await expect(enabled).not.toBeChecked();
  await expect(limit).toHaveValue("20");
  await select(page, "#ai-project", "生产环境");
  await expect(enabled).toBeChecked();
  await expect(notify).toBeChecked();
  await expect(limit).toHaveValue("123");
});

for (const username of ["viewer", "alice"]) {
  test(username + " cannot manage AI", async ({ page }) => {
    await open(page, username);
    await expect(page.getByText("AI settings are available to admins only.")).toBeVisible();
    await expect(page.locator("#ai-key")).toHaveCount(0);
  });
}
