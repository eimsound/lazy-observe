import { existsSync, readFileSync, statSync } from "node:fs";
import http from "node:http";
import type { AddressInfo } from "node:net";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { expect, test } from "@playwright/test";

const DIST_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../dist");

const MIME: Record<string, string> = {
  ".html": "text/html; charset=utf-8",
  ".js": "application/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".ico": "image/x-icon",
};

function startDistServer(rootDir: string): Promise<{ origin: string; close(): Promise<void> }> {
  const indexHtml = readFileSync(path.join(rootDir, "index.html"));
  const server = http.createServer((req, res) => {
    const pathname = new URL(req.url ?? "/", "http://127.0.0.1").pathname;
    const candidate = path.resolve(rootDir, `.${pathname}`);
    if (candidate.startsWith(rootDir) && existsSync(candidate) && statSync(candidate).isFile()) {
      const ext = path.extname(candidate);
      res.writeHead(200, { "Content-Type": MIME[ext] ?? "application/octet-stream" });
      res.end(readFileSync(candidate));
      return;
    }
    res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
    res.end(indexHtml);
  });
  return new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => {
      const { port } = server.address() as AddressInfo;
      resolve({
        origin: `http://127.0.0.1:${port}`,
        close: () => new Promise<void>((done) => server.close(() => done())),
      });
    });
  });
}

const AUTH_ME = {
  id: 1,
  username: "admin",
  role: "admin",
  display_name: "Administrator",
  email: "admin@example.com",
  last_login_at: "2026-12-20T00:00:00Z",
  must_change_password: false,
};

const PROJECTS = [
  {
    id: "1",
    name: "Default",
    slug: "default",
    created_at: "2026-12-20T00:00:00Z",
    role: "admin",
  },
];

test("抓取目标批量健康接口：10 个目标仅发起 1 次批量请求并按状态展示 last_error 与提示框", async ({ page }) => {
  expect(existsSync(path.join(DIST_DIR, "index.html")), "run pnpm build before pnpm test:e2e").toBe(true);
  const server = await startDistServer(DIST_DIR);
  const batchRequests: string[] = [];
  const perTargetRequests: string[] = [];

  const downReason = "outbound target address is blocked by policy";
  const unknownReason = "scrape egress proxy is not serving";
  const targets = Array.from({ length: 10 }, (_, idx) => {
    const id = String(idx + 1);
    return {
      id,
      name: `exporter-${id}`,
      url: `http://10.0.0.${idx + 1}:9100/metrics`,
      interval: "15s",
      labels: { env: "prod" },
      enabled: id !== "10",
    };
  });
  const healthItems = targets.map((t) => {
    const numId = Number(t.id);
    if (t.id === "8") {
      return {
        target_id: numId,
        status: "down",
        last_scrape_at: "2026-12-20T00:00:00Z",
        scrape_job: `scrape-${t.id}`,
        last_error: downReason,
      };
    }
    if (t.id === "9") {
      return {
        target_id: numId,
        status: "unknown",
        last_scrape_at: null,
        scrape_job: `scrape-${t.id}`,
        last_error: unknownReason,
      };
    }
    if (t.id === "10") {
      return {
        target_id: numId,
        status: "unknown",
        last_scrape_at: null,
        scrape_job: `scrape-${t.id}`,
      };
    }
    return {
      target_id: numId,
      status: "up",
      last_scrape_at: "2026-12-20T00:00:00Z",
      scrape_job: `scrape-${t.id}`,
    };
  });

  try {
    await page.addInitScript(() => {
      window.localStorage.setItem("lo-language", "zh");
    });

    await page.route("**/api/**", async (route) => {
      const pathname = new URL(route.request().url()).pathname;
      if (pathname === "/api/auth/me") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(AUTH_ME) });
        return;
      }
      if (pathname === "/api/projects") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(PROJECTS) });
        return;
      }
      if (pathname === "/api/system/self-monitoring") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ enabled: false }) });
        return;
      }
      if (pathname === "/api/scrape-targets") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(targets) });
        return;
      }
      if (pathname === "/api/scrape-targets/health") {
        batchRequests.push(pathname);
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ items: healthItems }),
        });
        return;
      }
      if (/^\/api\/scrape-targets\/[^/]+\/health$/.test(pathname)) {
        perTargetRequests.push(pathname);
        await route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "unexpected per-target request" }) });
        return;
      }
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({}) });
    });

    await page.goto(`${server.origin}/infrastructure/scrape-targets`);

    for (const target of targets) {
      await expect(page.getByText(target.name, { exact: true })).toBeVisible();
    }

    const downRow = page.getByRole("row", { name: /exporter-8/ });
    const downErrorBtn = downRow.getByRole("button", { name: new RegExp(downReason) });
    await expect(downErrorBtn).toBeVisible();
    await expect(downErrorBtn).not.toHaveAttribute("title");
    await downErrorBtn.hover();
    const downTooltip = page.getByRole("tooltip").first();
    await expect(downTooltip).toContainText("最近抓取错误");
    await expect(downTooltip).toContainText(downReason);
    await page.keyboard.press("Escape");
    await expect(downTooltip).toBeHidden();

    const unknownRow = page.getByRole("row", { name: /exporter-9/ });
    const unknownErrorBtn = unknownRow.getByRole("button", { name: new RegExp(unknownReason) });
    await expect(unknownErrorBtn).toBeVisible();
    await page.mouse.move(0, 0);
    await unknownErrorBtn.focus();
    const unknownTooltip = page.getByRole("tooltip").filter({ hasText: unknownReason });
    await expect(unknownTooltip).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(unknownTooltip).toBeHidden();
    await unknownErrorBtn.hover();
    await expect(unknownTooltip).toBeVisible();

    const upRow = page.getByRole("row", { name: /exporter-1\b/ });
    await expect(upRow).toContainText("在线");
    await expect(upRow.getByRole("button", { name: /最近抓取错误/ })).toHaveCount(0);

    const disabledRow = page.getByRole("row", { name: /exporter-10/ });
    await expect(disabledRow).toContainText("未知");
    await expect(disabledRow.getByRole("button", { name: /最近抓取错误/ })).toHaveCount(0);

    expect(batchRequests).toHaveLength(1);
    expect(perTargetRequests).toHaveLength(0);

    await page.getByRole("button", { name: "刷新" }).click();
    await expect.poll(() => batchRequests.length).toBe(2);
    expect(perTargetRequests).toHaveLength(0);
  } finally {
    await server.close();
  }
});

test("抓取目标批量健康接口：无启用目标时不发起任何健康查询请求", async ({ page }) => {
  expect(existsSync(path.join(DIST_DIR, "index.html")), "run pnpm build before pnpm test:e2e").toBe(true);
  const server = await startDistServer(DIST_DIR);
  const batchRequests: string[] = [];
  const perTargetRequests: string[] = [];

  const disabledTargets = [
    {
      id: "1",
      name: "disabled-a",
      url: "http://10.0.0.1:9100/metrics",
      interval: "15s",
      labels: {},
      enabled: false,
    },
    {
      id: "2",
      name: "disabled-b",
      url: "http://10.0.0.2:9100/metrics",
      interval: "15s",
      labels: {},
      enabled: false,
    },
  ];

  try {
    await page.addInitScript(() => {
      window.localStorage.setItem("lo-language", "zh");
    });

    await page.route("**/api/**", async (route) => {
      const pathname = new URL(route.request().url()).pathname;
      if (pathname === "/api/auth/me") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(AUTH_ME) });
        return;
      }
      if (pathname === "/api/projects") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(PROJECTS) });
        return;
      }
      if (pathname === "/api/system/self-monitoring") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ enabled: false }) });
        return;
      }
      if (pathname === "/api/scrape-targets") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(disabledTargets) });
        return;
      }
      if (pathname === "/api/scrape-targets/health") {
        batchRequests.push(pathname);
        await route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "unexpected batch request" }) });
        return;
      }
      if (/^\/api\/scrape-targets\/[^/]+\/health$/.test(pathname)) {
        perTargetRequests.push(pathname);
        await route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "unexpected per-target request" }) });
        return;
      }
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({}) });
    });

    await page.goto(`${server.origin}/infrastructure/scrape-targets`);
    await expect(page.getByText("disabled-a", { exact: true })).toBeVisible();
    await expect(page.getByText("disabled-b", { exact: true })).toBeVisible();
    await page.waitForLoadState("networkidle");

    expect(batchRequests).toHaveLength(0);
    expect(perTargetRequests).toHaveLength(0);
  } finally {
    await server.close();
  }
});

test("抓取目标批量健康接口：首次 502 保留目标列表并展示错误提示，重试后恢复", async ({ page }) => {
  expect(existsSync(path.join(DIST_DIR, "index.html")), "run pnpm build before pnpm test:e2e").toBe(true);
  const server = await startDistServer(DIST_DIR);
  const batchRequests: string[] = [];
  const perTargetRequests: string[] = [];
  let healthAttempt = 0;

  const targets = [
    {
      id: "1",
      name: "exporter-1",
      url: "http://10.0.0.1:9100/metrics",
      interval: "15s",
      labels: {},
      enabled: true,
    },
    {
      id: "2",
      name: "exporter-2",
      url: "http://10.0.0.2:9100/metrics",
      interval: "15s",
      labels: {},
      enabled: true,
    },
  ];

  try {
    await page.addInitScript(() => {
      window.localStorage.setItem("lo-language", "zh");
    });

    await page.route("**/api/**", async (route) => {
      const pathname = new URL(route.request().url()).pathname;
      if (pathname === "/api/auth/me") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(AUTH_ME) });
        return;
      }
      if (pathname === "/api/projects") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(PROJECTS) });
        return;
      }
      if (pathname === "/api/system/self-monitoring") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ enabled: false }) });
        return;
      }
      if (pathname === "/api/scrape-targets") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(targets) });
        return;
      }
      if (pathname === "/api/scrape-targets/health") {
        batchRequests.push(pathname);
        healthAttempt += 1;
        if (healthAttempt === 1) {
          await route.fulfill({
            status: 502,
            contentType: "application/json",
            body: JSON.stringify({ error: "scrape target health query failed" }),
          });
          return;
        }
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            items: targets.map((t) => ({
              target_id: Number(t.id),
              status: "up",
              last_scrape_at: "2026-12-20T00:00:00Z",
              scrape_job: `scrape-${t.id}`,
            })),
          }),
        });
        return;
      }
      if (/^\/api\/scrape-targets\/[^/]+\/health$/.test(pathname)) {
        perTargetRequests.push(pathname);
        await route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "unexpected per-target request" }) });
        return;
      }
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({}) });
    });

    await page.goto(`${server.origin}/infrastructure/scrape-targets`);

    const row1 = page.getByRole("row", { name: /exporter-1/ });
    const row2 = page.getByRole("row", { name: /exporter-2/ });
    await expect(row1).toBeVisible();
    await expect(row2).toBeVisible();
    await expect(row1).toContainText("未知");
    await expect(row2).toContainText("未知");
    await expect(row1.getByRole("switch")).toBeEnabled();

    const notice = page.getByTestId("scrape-targets-health-notice");
    await expect(notice).toBeVisible();
    await expect(notice).toHaveAttribute("role", "alert");
    await expect(notice).toContainText("抓取目标健康状态加载失败");

    await notice.getByRole("button", { name: "重试" }).click();
    await expect(notice).toBeHidden();
    await expect(row1).toContainText("在线");
    await expect(row2).toContainText("在线");
    expect(batchRequests).toHaveLength(2);
    expect(perTargetRequests).toHaveLength(0);
  } finally {
    await server.close();
  }
});

test("抓取目标批量健康接口：刷新 502 保留上次状态与错误并展示过期警告，重试后恢复", async ({ page }) => {
  expect(existsSync(path.join(DIST_DIR, "index.html")), "run pnpm build before pnpm test:e2e").toBe(true);
  const server = await startDistServer(DIST_DIR);
  const batchRequests: string[] = [];
  const perTargetRequests: string[] = [];
  const downReason = "outbound target address is blocked by policy";
  let healthAttempt = 0;

  const targets = [
    {
      id: "1",
      name: "exporter-1",
      url: "http://10.0.0.1:9100/metrics",
      interval: "15s",
      labels: {},
      enabled: true,
    },
    {
      id: "2",
      name: "exporter-2",
      url: "http://10.0.0.2:9100/metrics",
      interval: "15s",
      labels: {},
      enabled: true,
    },
  ];

  try {
    await page.addInitScript(() => {
      window.localStorage.setItem("lo-language", "zh");
    });

    await page.route("**/api/**", async (route) => {
      const pathname = new URL(route.request().url()).pathname;
      if (pathname === "/api/auth/me") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(AUTH_ME) });
        return;
      }
      if (pathname === "/api/projects") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(PROJECTS) });
        return;
      }
      if (pathname === "/api/system/self-monitoring") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ enabled: false }) });
        return;
      }
      if (pathname === "/api/scrape-targets") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(targets) });
        return;
      }
      if (pathname === "/api/scrape-targets/health") {
        batchRequests.push(pathname);
        healthAttempt += 1;
        if (healthAttempt === 1) {
          await route.fulfill({
            status: 200,
            contentType: "application/json",
            body: JSON.stringify({
              items: [
                {
                  target_id: 1,
                  status: "up",
                  last_scrape_at: "2026-12-20T00:00:00Z",
                  scrape_job: "scrape-1",
                },
                {
                  target_id: 2,
                  status: "down",
                  last_scrape_at: "2026-12-20T00:00:00Z",
                  scrape_job: "scrape-2",
                  last_error: downReason,
                },
              ],
            }),
          });
          return;
        }
        if (healthAttempt === 2) {
          await route.fulfill({
            status: 502,
            contentType: "application/json",
            body: JSON.stringify({ error: "scrape target health query failed" }),
          });
          return;
        }
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            items: targets.map((t) => ({
              target_id: Number(t.id),
              status: "up",
              last_scrape_at: "2026-12-20T00:01:00Z",
              scrape_job: `scrape-${t.id}`,
            })),
          }),
        });
        return;
      }
      if (/^\/api\/scrape-targets\/[^/]+\/health$/.test(pathname)) {
        perTargetRequests.push(pathname);
        await route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "unexpected per-target request" }) });
        return;
      }
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({}) });
    });

    await page.goto(`${server.origin}/infrastructure/scrape-targets`);

    const row1 = page.getByRole("row", { name: /exporter-1/ });
    const row2 = page.getByRole("row", { name: /exporter-2/ });
    await expect(row1).toContainText("在线");
    await expect(row2).toContainText("离线");
    await expect(row2.getByRole("button", { name: new RegExp(downReason) })).toBeVisible();

    await page.getByRole("button", { name: "刷新" }).click();

    const notice = page.getByTestId("scrape-targets-health-notice");
    await expect(notice).toBeVisible();
    await expect(notice).toHaveAttribute("role", "status");
    await expect(notice).toContainText("正在显示上次成功获取的健康状态");
    await expect(row1).toContainText("在线");
    await expect(row2).toContainText("离线");
    await expect(row2.getByRole("button", { name: new RegExp(downReason) })).toBeVisible();

    await notice.getByRole("button", { name: "重试" }).click();
    await expect(notice).toBeHidden();
    await expect(row1).toContainText("在线");
    await expect(row2).toContainText("在线");
    await expect(row2.getByRole("button", { name: /最近抓取错误/ })).toHaveCount(0);
    expect(batchRequests).toHaveLength(3);
    expect(perTargetRequests).toHaveLength(0);
  } finally {
    await server.close();
  }
});

test("抓取目标批量健康接口：启用首个禁用目标时不会在 PATCH 完成前抢跑健康请求", async ({ page }) => {
  expect(existsSync(path.join(DIST_DIR, "index.html")), "run pnpm build before pnpm test:e2e").toBe(true);
  const server = await startDistServer(DIST_DIR);
  const perTargetRequests: string[] = [];
  let serverEnabled = false;
  let patchSettled = false;
  let preMutationHealthCount = 0;
  let postMutationHealthCount = 0;

  const baseTarget = {
    id: "1",
    name: "toggle-target",
    url: "http://10.0.0.1:9100/metrics",
    interval: "15s",
    labels: {},
  };

  try {
    await page.addInitScript(() => {
      window.localStorage.setItem("lo-language", "zh");
    });

    await page.route("**/api/**", async (route) => {
      const req = route.request();
      const pathname = new URL(req.url()).pathname;
      if (pathname === "/api/auth/me") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(AUTH_ME) });
        return;
      }
      if (pathname === "/api/projects") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(PROJECTS) });
        return;
      }
      if (pathname === "/api/system/self-monitoring") {
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ enabled: false }) });
        return;
      }
      if (pathname === "/api/scrape-targets" && req.method() === "GET") {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify([{ ...baseTarget, enabled: serverEnabled }]),
        });
        return;
      }
      if (pathname === "/api/scrape-targets/1" && req.method() === "PATCH") {
        await new Promise((resolve) => setTimeout(resolve, 150));
        serverEnabled = true;
        patchSettled = true;
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ ...baseTarget, enabled: true }),
        });
        return;
      }
      if (pathname === "/api/scrape-targets/health") {
        if (!patchSettled) {
          preMutationHealthCount += 1;
          await new Promise((resolve) => setTimeout(resolve, 300));
          await route.fulfill({
            status: 200,
            contentType: "application/json",
            body: JSON.stringify({
              items: [
                {
                  target_id: 1,
                  status: "unknown",
                  last_scrape_at: null,
                  scrape_job: "scrape-1",
                },
              ],
            }),
          });
          return;
        }
        postMutationHealthCount += 1;
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            items: [
              {
                target_id: 1,
                status: "up",
                last_scrape_at: "2026-12-20T00:00:00Z",
                scrape_job: "scrape-1",
              },
            ],
          }),
        });
        return;
      }
      if (/^\/api\/scrape-targets\/[^/]+\/health$/.test(pathname)) {
        perTargetRequests.push(pathname);
        await route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "unexpected per-target request" }) });
        return;
      }
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({}) });
    });

    await page.goto(`${server.origin}/infrastructure/scrape-targets`);

    const row = page.getByRole("row", { name: /toggle-target/ });
    await expect(row).toBeVisible();
    await expect(row).toContainText("未知");
    expect(preMutationHealthCount).toBe(0);
    expect(postMutationHealthCount).toBe(0);

    await row.getByRole("switch").click();
    await expect(row).toContainText("在线");
    expect(preMutationHealthCount).toBe(0);
    expect(postMutationHealthCount).toBeGreaterThanOrEqual(1);
    expect(perTargetRequests).toHaveLength(0);
  } finally {
    await server.close();
  }
});
