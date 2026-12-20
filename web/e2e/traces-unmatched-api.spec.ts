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

test("未匹配路由跳转到链路检索：重复检索、后退与刷新向 /api/traces/search 发送单层编码 JSON tags", async ({ page }) => {
  expect(existsSync(path.join(DIST_DIR, "index.html")), "run pnpm build before pnpm test:e2e").toBe(true);
  const server = await startDistServer(DIST_DIR);
  const traceSearchRequests: URL[] = [];

  try {
    await page.addInitScript(() => {
      window.localStorage.setItem("lo-language", "zh");
    });

    await page.route("**/api/**", async (route) => {
      const url = new URL(route.request().url());
      if (url.pathname === "/api/auth/me") {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            id: 1,
            username: "admin",
            role: "admin",
            display_name: "Administrator",
            email: "admin@example.com",
            last_login_at: "2026-12-20T00:00:00Z",
            must_change_password: false,
          }),
        });
        return;
      }
      if (url.pathname === "/api/projects") {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify([
            {
              id: "1",
              name: "Default",
              slug: "default",
              created_at: "2026-12-20T00:00:00Z",
              role: "member",
            },
          ]),
        });
        return;
      }
      if (url.pathname === "/api/system/self-monitoring") {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ enabled: false }),
        });
        return;
      }
      if (url.pathname === "/api/v1/performance/endpoints") {
        const end = 1_787_475_600_000;
        const start = end - 3_600_000;
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            start,
            end,
            step_seconds: 60,
            truncated: false,
            endpoints: [
              {
                service: "api-gateway",
                method: "GET",
                route: null,
                route_unmatched: true,
                throughput: 4.2,
                p50: 5,
                p95: 12,
                p99: 20,
                error_rate: 0.5,
                series: [{ time: end, throughput: 4.2, p50: 5, p95: 12, p99: 20, error_rate: 0.5 }],
              },
            ],
          }),
        });
        return;
      }
      if (url.pathname === "/api/traces/services") {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ data: ["api-gateway"] }),
        });
        return;
      }
      if (url.pathname.startsWith("/api/traces/services/") && url.pathname.endsWith("/operations")) {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ data: ["GET"] }),
        });
        return;
      }
      if (url.pathname === "/api/traces/search") {
        traceSearchRequests.push(url);
        const rawTags = url.searchParams.get("tags");
        // Reject double-encoded strings the exact way victoria-traces-prod does.
        if (rawTags !== null) {
          let parsed: unknown;
          try {
            parsed = JSON.parse(rawTags);
          } catch {
            await route.fulfill({ status: 400, contentType: "text/plain", body: "invalid json tags" });
            return;
          }
          if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
            await route.fulfill({
              status: 400,
              contentType: "text/plain",
              body: "cannot unmarshal string into Go value of type map[string]string",
            });
            return;
          }
        }
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            data: [
              {
                traceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                spans: [
                  {
                    traceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                    spanID: "bbbbbbbbbbbbbbbb",
                    operationName: "GET",
                    startTime: 1_787_475_000_000_000,
                    duration: 15_000,
                    references: [],
                    tags: [{ key: "span.kind", type: "string", value: "server" }],
                    processID: "p1",
                    warnings: null,
                  },
                ],
                processes: { p1: { serviceName: "api-gateway", tags: [] } },
                warnings: null,
              },
            ],
          }),
        });
        return;
      }
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({}) });
    });

    await page.goto(`${server.origin}/performance`);
    await page.getByRole("tab", { name: "后端接口" }).click();

    const unmatchedRow = page.getByRole("link", { name: /未匹配路由.*api-gateway|api-gateway.*未匹配路由/ });
    await expect(unmatchedRow).toBeVisible();
    await unmatchedRow.click();

    await expect(page).toHaveURL(/\/traces\?/);
    const tagsInput = page.locator("#trace-tags");
    await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
    await expect(page.getByText("1 条链路")).toBeVisible();

    expect(traceSearchRequests.length).toBeGreaterThanOrEqual(1);
    const firstReq = traceSearchRequests[traceSearchRequests.length - 1]!;
    expect(firstReq.searchParams.get("tags")).toBe('{"span.kind":"server"}');
    expect(firstReq.search).toContain("tags=%7B%22span.kind%22%3A%22server%22%7D");

    const countBeforeSearch = traceSearchRequests.length;
    await page.getByRole("button", { name: "检索" }).click();
    await expect.poll(() => traceSearchRequests.length).toBeGreaterThan(countBeforeSearch);
    await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
    await expect(page.getByText("1 条链路")).toBeVisible();

    const afterSearchReq = traceSearchRequests[traceSearchRequests.length - 1]!;
    expect(afterSearchReq.searchParams.get("tags")).toBe('{"span.kind":"server"}');
    expect(afterSearchReq.search).toContain("tags=%7B%22span.kind%22%3A%22server%22%7D");

    await page.goBack();
    await expect(page).toHaveURL(/\/traces\?/);
    await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
    await expect(page.getByText("1 条链路")).toBeVisible();

    const countBeforeReload = traceSearchRequests.length;
    await page.reload();
    await expect.poll(() => traceSearchRequests.length).toBeGreaterThan(countBeforeReload);
    await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
    await expect(page.getByText("1 条链路")).toBeVisible();

    const reloadReq = traceSearchRequests[traceSearchRequests.length - 1]!;
    expect(reloadReq.searchParams.get("tags")).toBe('{"span.kind":"server"}');
    expect(reloadReq.search).toContain("tags=%7B%22span.kind%22%3A%22server%22%7D");
  } finally {
    await server.close();
  }
});
