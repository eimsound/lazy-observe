import { chromium, expect, test, type Page } from "@playwright/test";

const mockAdmin = JSON.stringify({ username: "admin", role: "admin" });

async function openFeature(page: Page, path: string): Promise<void> {
  await page.addInitScript(
    ({ session }) => {
      window.localStorage.setItem("lo-language", "zh");
      window.localStorage.setItem("lo-mock-session", session);
    },
    { session: mockAdmin },
  );
  await page.goto(path);
  await page.locator("main > *").first().waitFor();
  await expect(page.locator("main h1")).toHaveCount(0);
}

test("指标：执行 PromQL 并在图表与表格间切换", async ({ page }) => {
  await openFeature(page, "/metrics?q=up");

  await expect(page.getByLabel("PromQL 表达式")).toContainText("up");
  await page.getByRole("button", { name: "执行查询" }).click();
  await expect(page.getByText(/加载耗时：\d+ ms\u3000结果序列：\d+/)).toBeVisible();

  await page.getByRole("tab", { name: "表格" }).click();
  await expect(page.getByRole("columnheader", { name: "指标" })).toBeVisible();
  await expect(page.getByRole("columnheader", { name: "值" })).toBeVisible();
});

test("指标：可视化构建器与 CodeMirror 双向同步并保护复杂表达式", async ({ page }) => {
  await openFeature(page, "/metrics");

  await page.getByRole("button", { name: "构建器" }).click();
  await page.getByRole("button", { name: "展开指标候选" }).click();
  await page.getByRole("option", { name: "http.server.request.duration_count" }).click();

  const editor = page.getByLabel("PromQL 表达式");
  await expect(editor).toContainText("http.server.request.duration_count");

  await page.getByRole("button", { name: "添加筛选" }).click();
  await page.getByRole("button", { name: "展开标签名…候选" }).click();
  await page.getByRole("option", { name: "http.request.method" }).click();
  await page.getByRole("button", { name: "展开标签值…候选" }).click();
  await page.getByRole("option", { name: "GET" }).click();
  await expect(editor).toContainText(
    'http.server.request.duration_count{http.request.method="GET"}',
  );

  await page.getByRole("button", { name: "执行查询" }).click();
  await expect(page.getByText(/加载耗时：\d+ ms\u3000结果序列：\d+/)).toBeVisible();

  await editor.click();
  await editor.press("Control+A");
  await editor.pressSequentially("rate(a[5m]) / rate(b[5m])");
  await expect(page.getByText("复杂表达式请使用代码模式编辑")).toBeVisible();
  await expect(editor).toContainText("rate(a[5m]) / rate(b[5m])");

  await page.getByRole("button", { name: "切换到代码模式" }).click();
  await expect(editor).toContainText("rate(a[5m]) / rate(b[5m])");
});

test("日志：执行 LogsQL、展示结果并打开详情", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=table");

  await expect(page.getByLabel("LogsQL 表达式")).toContainText("*");
  const detail = page.getByRole("button", { name: "查看日志详情" }).first();
  await expect(detail).toBeVisible();
  await detail.click();
  await expect(page.getByRole("tab", { name: "字段" })).toBeVisible();
  await page.getByRole("tab", { name: "原始 JSON" }).click();
  await expect(page.getByRole("tab", { name: "原始 JSON" })).toHaveAttribute(
    "data-state",
    "active",
  );
});

test("日志工作区：draft、loading 与重置遵循执行快照", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=table");
  const detail = page.getByRole("button", { name: "查看日志详情" }).first();
  await expect(detail).toBeVisible();

  const editor = page.getByLabel("LogsQL 表达式");
  await editor.click();
  await editor.press("Control+A");
  await editor.pressSequentially("error");
  await expect(page).toHaveURL(/q=error/);
  await expect(page).not.toHaveURL(/[?&]run=/);
  await expect(detail).toBeVisible();

  await page.getByRole("button", { name: "查询", exact: true }).click();
  await expect(page.getByRole("status").filter({ hasText: "正在拉取日志" })).toBeVisible();
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  await page.getByRole("button", { name: "重置", exact: true }).click();
  await expect(page).not.toHaveURL(/[?&]q=/);
  await expect(page).not.toHaveURL(/[?&]run=/);
  await expect(page.getByText("等待查询").first()).toBeVisible();
});

test("日志工作区：查询内时间范围解析期间展示 loading", async ({ page }) => {
  await openFeature(page, "/logs?q=_time%3A5m&run=1&view=table");

  await expect(page.getByRole("status").filter({ hasText: "正在拉取日志" })).toBeVisible();
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();
});

test("日志工作区：Live 暂停会关闭流并可从干净窗口恢复", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=live");
  await expect(page.getByText("已连接", { exact: true })).toBeVisible();

  await page.getByRole("button", { name: "暂停", exact: true }).click();
  await expect(page.getByText("已暂停", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "继续", exact: true }).click();
  await expect(page.getByText("已连接", { exact: true })).toBeVisible();
  await expect(page.getByText(/空档/)).toHaveCount(0);
});

test("日志工作区：取消、项目切换与模式切换保持单一执行身份", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=table");
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  const editor = page.getByLabel("LogsQL 表达式");
  await editor.click();
  await editor.press("Control+A");
  await editor.pressSequentially("__empty");
  await page.getByRole("button", { name: "查询", exact: true }).click();
  await expect(page.getByRole("button", { name: "取消查询" })).toBeVisible();
  await page.getByRole("button", { name: "取消查询" }).click();
  await expect(page.getByRole("button", { name: "查询", exact: true })).toBeVisible();

  await editor.click();
  await editor.press("Control+A");
  await editor.pressSequentially("*");
  await page.getByRole("button", { name: "查询", exact: true }).click();
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  await page.getByRole("button", { name: "切换项目" }).click();
  await page.getByRole("menuitem").filter({ hasText: "预发布" }).click();
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  await page.getByRole("tab", { name: "实时" }).click();
  await expect(page).toHaveURL(/view=live/);
  await expect(page.getByText("已连接", { exact: true })).toBeVisible();
  await page.getByRole("tab", { name: "表格" }).click();
  await expect(page).not.toHaveURL(/view=live/);
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();
});

test("日志工作区：Live 有界行集在滚动离底后仍继续接收", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=live&rows_per_page=10");
  await expect(page.getByText("已连接", { exact: true })).toBeVisible();
  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport.getByRole("button")).toHaveCount(10, { timeout: 8_000 });
  await expect(page.getByText(/已丢弃 [1-9]\d* 行旧数据/)).toBeVisible({ timeout: 8_000 });

  const droppedBefore = await page.getByText(/已丢弃 \d+ 行旧数据/).textContent();
  await viewport.evaluate((element) => {
    element.scrollTop = 0;
    element.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  await expect.poll(async () => page.getByText(/已丢弃 \d+ 行旧数据/).textContent())
    .not.toBe(droppedBefore);
  await expect(page.getByText("已连接", { exact: true })).toBeVisible();
});

test("日志工作区：Live 查询错误终止并提供显式重试", async ({ page }) => {
  await openFeature(page, "/logs?q=__error&run=1&view=live");
  await expect(page.getByText(/LogsQL parse error near: __error/)).toBeVisible();
  await page.getByRole("button", { name: "重试", exact: true }).click();
  await expect(page.getByText("正在连接", { exact: true })).toBeVisible();
  await expect(page.getByText(/LogsQL parse error near: __error/)).toBeVisible();
  await expect(page.getByText("正在重连…", { exact: true })).toHaveCount(0);
});

async function openMockLiveTail(
  page: Page,
  path: string,
  config: {
    initialBurst: number;
    batchSize: number;
    intervalMs: number;
    wrappedBefore?: number;
    alternateWrapped?: boolean;
    useStockMessages?: boolean;
  },
): Promise<void> {
  await page.addInitScript(
    ({ session, cfg }) => {
      window.localStorage.setItem("lo-language", "zh");
      window.localStorage.setItem("lo-mock-session", session);
      const control: {
        initialBurst: number;
        batchSize: number;
        intervalMs: number;
        messageFor?: (i: number) => string;
      } = {
        initialBurst: cfg.initialBurst,
        batchSize: cfg.batchSize,
        intervalMs: cfg.intervalMs,
      };
      if (!cfg.useStockMessages) {
        control.messageFor = (i: number) => {
          if (cfg.wrappedBefore !== undefined && i < cfg.wrappedBefore) {
            return `live-wrap-${i} ${"segment ".repeat(45)}`;
          }
          if (cfg.alternateWrapped && i % 2 === 0) {
            return `live-wrap-${i} ${"payload ".repeat(35)}`;
          }
          return `live-short-${i}`;
        };
      }
      (globalThis as { __loMockLiveTail?: typeof control }).__loMockLiveTail = control;
    },
    { session: mockAdmin, cfg: config },
  );
  await page.goto(path);
  await page.locator("main > *").first().waitFor();
}

async function readFirstVisibleLiveRow(
  viewport: ReturnType<Page["getByLabel"]>,
): Promise<{ key: string; y: number } | null> {
  return viewport.evaluate((el) => {
    const cRect = el.getBoundingClientRect();
    for (const button of el.querySelectorAll("button")) {
      const r = button.getBoundingClientRect();
      if (r.bottom > cRect.top + 0.5 && r.top < cRect.bottom) {
        const match = (button.textContent ?? "").match(/live-(?:short|wrap)-\d+/);
        if (!match) continue;
        return { key: match[0], y: r.top - cRect.top };
      }
    }
    return null;
  });
}

async function readLiveRowOffset(
  viewport: ReturnType<Page["getByLabel"]>,
  rowKey: string,
): Promise<number | null> {
  return viewport.evaluate((el, key) => {
    const cRect = el.getBoundingClientRect();
    const pattern = new RegExp(`\\b${key}\\b`);
    for (const button of el.querySelectorAll("button")) {
      if (pattern.test(button.textContent ?? "")) {
        return button.getBoundingClientRect().top - cRect.top;
      }
    }
    return null;
  }, rowKey);
}

test("日志工作区：Live 满缓冲虚拟化保持有界 DOM、滚离后锚定阅读行并支持回底恢复跟随", async ({ page }) => {
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=300", {
    initialBurst: 300,
    batchSize: 5,
    intervalMs: 1_000,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-299\b/ })).toBeVisible();

  const initialMounted = await viewport.getByRole("button").count();
  expect(initialMounted).toBeGreaterThan(0);
  expect(initialMounted).toBeLessThanOrEqual(60);

  await viewport.scrollIntoViewIfNeeded();
  await viewport.evaluate((el) => {
    el.scrollTop = 5_000;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });

  await expect.poll(() => readFirstVisibleLiveRow(viewport)).not.toBeNull();
  const anchor = (await readFirstVisibleLiveRow(viewport))!;

  let lastDropped = await page
    .evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? "");
  for (let tick = 0; tick < 4; tick++) {
    await expect
      .poll(() =>
        page.evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? ""),
      )
      .not.toBe(lastDropped);
    lastDropped = await page
      .evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? "");

    const currentY = await readLiveRowOffset(viewport, anchor.key);
    expect(currentY, `tick ${tick + 1} lost anchor ${anchor.key}`).not.toBeNull();
    expect(Math.abs(currentY! - anchor.y)).toBeLessThanOrEqual(1);

    const mounted = await viewport.getByRole("button").count();
    expect(mounted).toBeLessThanOrEqual(60);
  }

  // Return to bottom and verify follow-tail resumes across the next append tick.
  await viewport.evaluate((el) => {
    el.scrollTop = el.scrollHeight;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  await expect
    .poll(() =>
      viewport.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight),
    )
    .toBeLessThanOrEqual(2);

  const droppedBeforeFollow = lastDropped;
  await expect
    .poll(() =>
      page.evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? ""),
    )
    .not.toBe(droppedBeforeFollow);
  await expect
    .poll(() =>
      viewport.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight),
    )
    .toBeLessThanOrEqual(2);
});

test("日志工作区：Live 低于虚拟化阈值满缓冲滚离后不漂移", async ({ page }) => {
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=60", {
    initialBurst: 60,
    batchSize: 3,
    intervalMs: 1_000,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport.getByRole("button")).toHaveCount(60, { timeout: 10_000 });
  await expect(viewport).toHaveAttribute("data-virtualized", "false");

  await viewport.scrollIntoViewIfNeeded();
  await viewport.evaluate((el) => {
    el.scrollTop = 500;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });

  await expect.poll(() => readFirstVisibleLiveRow(viewport)).not.toBeNull();
  const anchor = (await readFirstVisibleLiveRow(viewport))!;

  let lastDropped = await page
    .evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? "");
  for (let tick = 0; tick < 3; tick++) {
    await expect
      .poll(() =>
        page.evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? ""),
      )
      .not.toBe(lastDropped);
    lastDropped = await page
      .evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? "");

    const currentY = await readLiveRowOffset(viewport, anchor.key);
    expect(currentY, `tick ${tick + 1} lost anchor ${anchor.key}`).not.toBeNull();
    expect(Math.abs(currentY! - anchor.y)).toBeLessThanOrEqual(1);
  }
});

async function waitForScrollSettle(
  locator: ReturnType<Page["getByLabel"]> | ReturnType<Page["locator"]>,
): Promise<{ scrollTop: number; scrollHeight: number; clientHeight: number }> {
  return locator.evaluate(
    (el) =>
      new Promise((resolve) => {
        let lastTop = el.scrollTop;
        let lastHeight = el.scrollHeight;
        let lastChangeAt = performance.now();
        let stableFrames = 0;
        const step = () => {
          const curTop = el.scrollTop;
          const curHeight = el.scrollHeight;
          if (Math.abs(curTop - lastTop) < 0.5 && Math.abs(curHeight - lastHeight) < 0.5) {
            stableFrames += 1;
            if (stableFrames >= 10 && performance.now() - lastChangeAt >= 150) {
              resolve({
                scrollTop: curTop,
                scrollHeight: curHeight,
                clientHeight: el.clientHeight,
              });
              return;
            }
          } else {
            lastTop = curTop;
            lastHeight = curHeight;
            lastChangeAt = performance.now();
            stableFrames = 0;
          }
          requestAnimationFrame(step);
        };
        requestAnimationFrame(step);
      }),
  );
}

test("日志工作区：Live 突发流量后向上滚过未测量折行不回弹到底部", async ({ page }) => {
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=600", {
    initialBurst: 600,
    batchSize: 0,
    intervalMs: 60_000,
    wrappedBefore: 567,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();
  await expect
    .poll(() => viewport.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight))
    .toBeLessThanOrEqual(2);

  await viewport.scrollIntoViewIfNeeded();
  const box = await viewport.boundingBox();
  expect(box).not.toBeNull();
  await page.mouse.move(box!.x + box!.width / 2, box!.y + box!.height / 2);

  let prevDist = 0;
  for (let step = 0; step < 10; step++) {
    await page.mouse.wheel(0, -20);
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight))
      .toBeGreaterThanOrEqual(prevDist + 15);
    const settled = await waitForScrollSettle(viewport);
    const dist = settled.scrollHeight - settled.scrollTop - settled.clientHeight;
    expect(
      dist,
      `step ${step + 1} snapped back or stalled (prev=${prevDist}, next=${dist})`,
    ).toBeGreaterThanOrEqual(prevDist + 15);
    prevDist = dist;
  }

  expect(await viewport.getByRole("button").count()).toBeLessThanOrEqual(60);
});

test("日志工作区：Live 滚离后切换原始 JSON 与缩放宽度保持阅读锚点", async ({ page }) => {
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=600", {
    initialBurst: 600,
    batchSize: 0,
    intervalMs: 60_000,
    alternateWrapped: true,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();

  await viewport.scrollIntoViewIfNeeded();
  await viewport.evaluate((el) => {
    el.scrollTop = 9_000;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });

  // Wait until virtual window mounts the target slice and stabilizes.
  await expect
    .poll(async () => {
      const row = await readFirstVisibleLiveRow(viewport);
      return row !== null && !row.key.endsWith("-599");
    })
    .toBe(true);
  await viewport.evaluate(
    () => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))),
  );
  const anchor = (await readFirstVisibleLiveRow(viewport))!;
  expect(anchor).not.toBeNull();

  const rawSwitch = page.getByRole("switch", { name: "原始 JSON" });
  await rawSwitch.click();
  await expect(rawSwitch).toHaveAttribute("aria-checked", "true");
  await expect
    .poll(async () => readLiveRowOffset(viewport, anchor.key))
    .not.toBeNull();
  const yAfterRawOn = (await readLiveRowOffset(viewport, anchor.key))!;
  expect(Math.abs(yAfterRawOn - anchor.y)).toBeLessThanOrEqual(1);

  await rawSwitch.click();
  await expect(rawSwitch).toHaveAttribute("aria-checked", "false");
  await expect
    .poll(async () => readLiveRowOffset(viewport, anchor.key))
    .not.toBeNull();
  const yAfterRawOff = (await readLiveRowOffset(viewport, anchor.key))!;
  expect(Math.abs(yAfterRawOff - anchor.y)).toBeLessThanOrEqual(1);

  await page.setViewportSize({ width: 700, height: 900 });
  await expect
    .poll(() => viewport.evaluate((el) => el.clientWidth))
    .toBeLessThan(700);
  await viewport.evaluate(
    () => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))),
  );
  const yAfterResize = await readLiveRowOffset(viewport, anchor.key);
  expect(yAfterResize).not.toBeNull();
  expect(Math.abs(yAfterResize! - anchor.y)).toBeLessThanOrEqual(1);
});

test("日志工作区：Live 跟随滚动导致聚焦行移出虚拟窗口时焦点回落至滚动容器", async ({ page }) => {
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=300", {
    initialBurst: 90,
    batchSize: 80,
    intervalMs: 1_200,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  const tailButton = viewport.getByRole("button").filter({ hasText: /\blive-short-89\b/ });
  await expect(tailButton).toBeVisible();
  await tailButton.focus();
  await expect(tailButton).toBeFocused();

  await expect(tailButton).toHaveCount(0, { timeout: 10_000 });
  await expect(viewport).toBeFocused();
});

test("日志工作区：Live 满缓冲裁切头部时未变更的已挂载行不重复渲染", async ({ page }) => {
  await page.addInitScript(
    ({ session }) => {
      window.localStorage.setItem("lo-language", "zh");
      window.localStorage.setItem("lo-mock-session", session);
      window.localStorage.setItem("lo-logs-live-raw", "true");
      const counts: Record<number, number> = {};
      (globalThis as { __loLiveRowRenderCounts?: Record<number, number> }).__loLiveRowRenderCounts = counts;
      (
        globalThis as {
          __loMockLiveTail?: {
            initialBurst: number;
            batchSize: number;
            intervalMs: number;
            messageFor: (i: number) => string;
            decorateRaw: (raw: Record<string, unknown>, i: number) => void;
          };
        }
      ).__loMockLiveTail = {
        initialBurst: 300,
        batchSize: 5,
        intervalMs: 1_000,
        messageFor: (i: number) => `live-short-${i}`,
        decorateRaw: (raw, i) => {
          raw.renderProbe = {
            toJSON() {
              counts[i] = (counts[i] ?? 0) + 1;
              return i;
            },
          };
        },
      };
    },
    { session: mockAdmin },
  );
  await page.goto("/logs?q=*&run=1&view=live&rows_per_page=300");
  await page.locator("main > *").first().waitFor();

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-299\b/ })).toBeVisible();

  await viewport.scrollIntoViewIfNeeded();
  await viewport.evaluate((el) => {
    el.scrollTop = 5_000;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  await expect.poll(() => readFirstVisibleLiveRow(viewport)).not.toBeNull();
  await viewport.evaluate(
    () => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))),
  );

  // Snapshot the rows visible inside the viewport and reset their render counters.
  const visibleSeqs = await viewport.evaluate((el) => {
    const cRect = el.getBoundingClientRect();
    const seqs: number[] = [];
    for (const button of el.querySelectorAll("button")) {
      const r = button.getBoundingClientRect();
      if (r.bottom <= cRect.top || r.top >= cRect.bottom) continue;
      const m = (button.textContent ?? "").match(/live-short-(\d+)/);
      if (m) seqs.push(Number(m[1]));
    }
    const counts = (globalThis as { __loLiveRowRenderCounts?: Record<number, number> })
      .__loLiveRowRenderCounts ?? {};
    for (const seq of seqs) counts[seq] = 0;
    return seqs;
  });
  expect(visibleSeqs.length).toBeGreaterThan(5);

  let lastDropped = await page
    .evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? "");
  for (let tick = 0; tick < 2; tick++) {
    await expect
      .poll(() =>
        page.evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? ""),
      )
      .not.toBe(lastDropped);
    lastDropped = await page
      .evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? "");
  }

  const rerendersOnVisible = await page.evaluate((seqs) => {
    const counts = (globalThis as { __loLiveRowRenderCounts?: Record<number, number> })
      .__loLiveRowRenderCounts ?? {};
    return seqs.reduce((sum, seq) => sum + (counts[seq] ?? 0), 0);
  }, visibleSeqs);
  expect(rerendersOnVisible).toBe(0);
});

test("日志工作区：Live 键盘滚动（ArrowUp/PageUp/Home/End）在行聚焦与容器聚焦及尾/中部均生效", async ({
  page,
  browserName,
}) => {
  const [pageUpMin, pageUpMax] = browserName === "webkit" ? [420, 480] : [450, 530];
  const [arrowUpMin, arrowUpMax] = browserName === "webkit" ? [55, 80] : [25, 55];
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=600", {
    initialBurst: 600,
    batchSize: 0,
    intervalMs: 60_000,
    alternateWrapped: true,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();
  expect(await viewport.evaluate((el) => getComputedStyle(el).overflowAnchor)).toBe("none");
  await viewport.scrollIntoViewIfNeeded();
  await waitForScrollSettle(viewport);

  const focusVisibleRow = async (nearTail: boolean) => {
    await viewport.evaluate((el, tail) => {
      const cRect = el.getBoundingClientRect();
      const visible: HTMLButtonElement[] = [];
      for (const b of el.querySelectorAll("button")) {
        const r = b.getBoundingClientRect();
        if (r.top >= cRect.top && r.bottom <= cRect.bottom) visible.push(b);
      }
      const pick = tail
        ? visible[visible.length - 2] ?? visible[visible.length - 1]
        : visible[Math.floor(visible.length / 2)];
      pick?.focus({ preventScroll: true });
    }, nearTail);
  };

  // 1. Tail + region focus: ArrowUp, then 5x PageUp, then Home (0) and End (bottom).
  await viewport.evaluate((el) => el.focus({ preventScroll: true }));
  await expect(viewport).toBeFocused();
  await page.keyboard.press("ArrowUp");
  const afterTailRegionArrowUp = await waitForScrollSettle(viewport);
  const distAfterArrowUp =
    afterTailRegionArrowUp.scrollHeight -
    afterTailRegionArrowUp.scrollTop -
    afterTailRegionArrowUp.clientHeight;
  expect(distAfterArrowUp).toBeGreaterThanOrEqual(arrowUpMin);
  expect(distAfterArrowUp).toBeLessThanOrEqual(arrowUpMax);

  let prevDist = distAfterArrowUp;
  for (let i = 0; i < 5; i++) {
    await page.keyboard.press("PageUp");
    const settled = await waitForScrollSettle(viewport);
    const dist = settled.scrollHeight - settled.scrollTop - settled.clientHeight;
    expect(dist - prevDist, `tail region PageUp #${i + 1}`).toBeGreaterThanOrEqual(pageUpMin);
    expect(dist - prevDist, `tail region PageUp #${i + 1}`).toBeLessThanOrEqual(pageUpMax);
    prevDist = dist;
  }

  await page.keyboard.press("Home");
  await expect.poll(() => viewport.evaluate((el) => el.scrollTop)).toBeLessThanOrEqual(2);
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-wrap-0\b/ })).toBeVisible();

  await page.keyboard.press("End");
  await expect
    .poll(() => viewport.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight))
    .toBeLessThanOrEqual(2);
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();
  await waitForScrollSettle(viewport);

  // 2. Tail + row focus: PageUp, then Home.
  await focusVisibleRow(true);
  await page.keyboard.press("PageUp");
  const afterTailRowPageUp = await waitForScrollSettle(viewport);
  const tailRowDist =
    afterTailRowPageUp.scrollHeight -
    afterTailRowPageUp.scrollTop -
    afterTailRowPageUp.clientHeight;
  expect(tailRowDist).toBeGreaterThanOrEqual(pageUpMin);
  expect(tailRowDist).toBeLessThanOrEqual(pageUpMax);

  await focusVisibleRow(false);
  await page.keyboard.press("Home");
  await expect.poll(() => viewport.evaluate((el) => el.scrollTop)).toBeLessThanOrEqual(2);

  // 3. Mid-list + region focus & row focus: ArrowUp (~40px), PageUp, End (bottom), Home (top).
  for (const mode of ["region", "row"] as const) {
    await viewport.evaluate((el) => {
      el.scrollTop = Math.round(el.scrollHeight / 2);
      el.dispatchEvent(new Event("scroll", { bubbles: true }));
    });
    const midBefore = await waitForScrollSettle(viewport);
    const midDistBefore = midBefore.scrollHeight - midBefore.scrollTop - midBefore.clientHeight;

    if (mode === "region") {
      await viewport.evaluate((el) => el.focus({ preventScroll: true }));
    } else {
      await focusVisibleRow(false);
    }

    await page.keyboard.press("ArrowUp");
    const afterUp = await waitForScrollSettle(viewport);
    const upDelta =
      afterUp.scrollHeight - afterUp.scrollTop - afterUp.clientHeight - midDistBefore;
    expect(upDelta, `mid ${mode} ArrowUp`).toBeGreaterThanOrEqual(arrowUpMin);
    expect(upDelta, `mid ${mode} ArrowUp`).toBeLessThanOrEqual(arrowUpMax);

    const beforePageUpDist = afterUp.scrollHeight - afterUp.scrollTop - afterUp.clientHeight;
    await page.keyboard.press("PageUp");
    const afterPageUp = await waitForScrollSettle(viewport);
    const pageUpDelta =
      afterPageUp.scrollHeight - afterPageUp.scrollTop - afterPageUp.clientHeight - beforePageUpDist;
    expect(pageUpDelta, `mid ${mode} PageUp`).toBeGreaterThanOrEqual(pageUpMin);
    expect(pageUpDelta, `mid ${mode} PageUp`).toBeLessThanOrEqual(pageUpMax);

    await page.keyboard.press("End");
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight))
      .toBeLessThanOrEqual(2);

    // Jump back to mid and test Home.
    await viewport.evaluate((el) => {
      el.scrollTop = Math.round(el.scrollHeight / 2);
      el.dispatchEvent(new Event("scroll", { bubbles: true }));
    });
    await waitForScrollSettle(viewport);
    if (mode === "region") {
      await viewport.evaluate((el) => el.focus({ preventScroll: true }));
    } else {
      await focusVisibleRow(false);
    }
    await page.keyboard.press("Home");
    await expect.poll(() => viewport.evaluate((el) => el.scrollTop)).toBeLessThanOrEqual(2);
  }
});

test("日志工作区：Live 原始 JSON 连续 PageUp 与快速滚轮不截断", async ({
  page,
  browserName,
}) => {
  const [pageUpMin, pageUpMax] = browserName === "webkit" ? [420, 480] : [450, 530];

  // Part A: stock mock (100 rows, default messages), pause, raw JSON ON, 5x PageUp from tail.
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=100", {
    initialBurst: 100,
    batchSize: 0,
    intervalMs: 60_000,
    useStockMessages: true,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.locator('button[data-virtual-key$="-live-100"]')).toBeVisible();
  await page.getByRole("button", { name: "暂停" }).click();

  const rawSwitch = page.getByRole("switch", { name: "原始 JSON" });
  await rawSwitch.click();
  await expect(rawSwitch).toHaveAttribute("aria-checked", "true");
  await viewport.scrollIntoViewIfNeeded();
  await viewport.evaluate((el) => {
    el.scrollTop = el.scrollHeight;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  await waitForScrollSettle(viewport);
  await viewport.evaluate((el) => el.focus({ preventScroll: true }));

  let prevDist = await viewport.evaluate(
    (el) => el.scrollHeight - el.scrollTop - el.clientHeight,
  );
  for (let i = 0; i < 5; i++) {
    await page.keyboard.press("PageUp");
    const settled = await waitForScrollSettle(viewport);
    const dist = settled.scrollHeight - settled.scrollTop - settled.clientHeight;
    expect(dist - prevDist, `stock raw JSON PageUp #${i + 1}`).toBeGreaterThanOrEqual(pageUpMin);
    expect(dist - prevDist, `stock raw JSON PageUp #${i + 1}`).toBeLessThanOrEqual(pageUpMax);
    prevDist = dist;
  }

  // Part B: 600 mixed rows, fast wheel (20 x -100) from tail must not stop short.
  const page2 = await page.context().newPage();
  try {
    await openMockLiveTail(page2, "/logs?q=*&run=1&view=live&rows_per_page=600", {
      initialBurst: 600,
      batchSize: 0,
      intervalMs: 60_000,
      alternateWrapped: true,
    });
    const viewport2 = page2.getByLabel("实时日志结果");
    await expect(viewport2).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
    await expect(viewport2.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();
    await expect(page2.getByRole("switch", { name: "原始 JSON" })).toHaveAttribute("aria-checked", "true");
    await viewport2.scrollIntoViewIfNeeded();
    const start = await waitForScrollSettle(viewport2);
    const box = await viewport2.boundingBox();
    expect(box).not.toBeNull();
    await page2.mouse.move(box!.x + box!.width / 2, box!.y + box!.height / 2);
    for (let i = 0; i < 20; i++) {
      await page2.mouse.wheel(0, -100);
    }
    await expect
      .poll(async () => {
        const cur = await viewport2.evaluate((el) => ({
          st: el.scrollTop,
          sh: el.scrollHeight,
          ch: el.clientHeight,
        }));
        return (cur.sh - cur.st - cur.ch) - (start.scrollHeight - start.scrollTop - start.clientHeight);
      }, { timeout: 5_000 })
      .toBeGreaterThanOrEqual(1_900);
    const end = await waitForScrollSettle(viewport2);
    const distTravel =
      (end.scrollHeight - end.scrollTop - end.clientHeight) -
      (start.scrollHeight - start.scrollTop - start.clientHeight);
    expect(distTravel).toBeGreaterThanOrEqual(1_900);
    expect(distTravel).toBeLessThanOrEqual(2_150);
  } finally {
    await page2.close();
  }
});

test("日志工作区：Live 程序化平滑 scrollBy 完整到达目标位置不被中途取消", async ({ page }) => {
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=600", {
    initialBurst: 600,
    batchSize: 0,
    intervalMs: 60_000,
    alternateWrapped: true,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();
  await viewport.scrollIntoViewIfNeeded();

  await viewport.evaluate((el) => {
    el.scrollTop = Math.round(el.scrollHeight / 2);
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  const startUp = await waitForScrollSettle(viewport);
  await viewport.evaluate((el) => {
    el.scrollBy({ top: -2_000, behavior: "smooth" });
  });
  const endUp = await waitForScrollSettle(viewport);
  const scrollHeightDelta = endUp.scrollHeight - startUp.scrollHeight;
  const upDistDelta =
    (endUp.scrollHeight - endUp.scrollTop - endUp.clientHeight) -
    (startUp.scrollHeight - startUp.scrollTop - startUp.clientHeight);
  const upScrollTopDelta = startUp.scrollTop - endUp.scrollTop;
  // Smooth scroll must complete cleanly without cancellation or large overshoot.
  expect(upDistDelta).toBeGreaterThanOrEqual(1_940);
  expect(upDistDelta).toBeLessThanOrEqual(2_060);
  expect(upScrollTopDelta).toBeGreaterThanOrEqual(2_000 - Math.max(0, scrollHeightDelta) - 60);
  expect(upScrollTopDelta).toBeLessThanOrEqual(2_000 + Math.max(0, -scrollHeightDelta) + 60);

  const startDown = endUp;
  await viewport.evaluate((el) => {
    el.scrollBy({ top: 2_000, behavior: "smooth" });
  });
  const endDown = await waitForScrollSettle(viewport);
  expect(Math.abs(endDown.scrollTop - startDown.scrollTop - 2_000)).toBeLessThanOrEqual(5);

  // Repeating -2,000 over the now-measured band must land within ±5px on scrollTop too.
  await viewport.evaluate((el) => {
    el.scrollBy({ top: -2_000, behavior: "smooth" });
  });
  const endUpMeasured = await waitForScrollSettle(viewport);
  expect(Math.abs(endUpMeasured.scrollTop - endDown.scrollTop + 2_000)).toBeLessThanOrEqual(5);
});

async function readFirstVisibleLiveRowIndex(
  viewport: ReturnType<Page["getByLabel"]>,
): Promise<number | null> {
  return viewport.evaluate((el) => {
    const cRect = el.getBoundingClientRect();
    for (const button of el.querySelectorAll("button[data-virtual-key]")) {
      const r = button.getBoundingClientRect();
      if (r.bottom > cRect.top + 0.5 && r.top < cRect.bottom) {
        const key = (button as HTMLElement).dataset.virtualKey ?? "";
        const match = key.match(/-(\d+)$/);
        if (match) return Number(match[1]);
      }
    }
    return null;
  });
}

async function dragScrollbarThumb(
  page: Page,
  viewport: ReturnType<Page["getByLabel"]>,
  target: "top" | "mid" | "bottom",
  arrowInset: number,
  minThumbHeight = 14,
): Promise<{ scrollTop: number; scrollHeight: number; clientHeight: number }> {
  await viewport.scrollIntoViewIfNeeded();
  const box = await viewport.boundingBox();
  expect(box).not.toBeNull();
  const geom = await viewport.evaluate((el) => ({
    scrollTop: el.scrollTop,
    scrollHeight: el.scrollHeight,
    clientHeight: el.clientHeight,
    sbWidth: el instanceof HTMLElement ? el.offsetWidth - el.clientWidth : 0,
  }));
  expect(geom.sbWidth, "visible vertical scrollbar required for thumb drag").toBeGreaterThan(0);
  const x = box!.x + box!.width - geom.sbWidth / 2;
  const maxScroll = Math.max(0, geom.scrollHeight - geom.clientHeight);
  const trackTop = box!.y + arrowInset;
  const trackHeight = Math.max(1, box!.height - arrowInset * 2);
  const thumbHeight = Math.max(
    minThumbHeight,
    Math.min(trackHeight, (geom.clientHeight / Math.max(1, geom.scrollHeight)) * trackHeight),
  );
  const maxThumbTop = Math.max(0, trackHeight - thumbHeight);
  const thumbTop = maxScroll > 0 ? (geom.scrollTop / maxScroll) * maxThumbTop : 0;
  const startY = trackTop + thumbTop + thumbHeight / 2;
  const targetY =
    target === "top"
      ? box!.y - 10
      : target === "bottom"
        ? box!.y + box!.height + 10
        : box!.y + box!.height / 2;

  await page.mouse.move(x, startY);
  // Let Chromium commit the hover frame on `scrollbar-width: thin` before mousedown
  // so the initial press captures the thumb instead of triggering a track PageUp.
  await viewport.evaluate(
    () => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))),
  );
  await page.mouse.down();
  await page.mouse.move(x, targetY, { steps: 24 });
  await page.mouse.up();
  return waitForScrollSettle(viewport);
}

test("日志工作区：Live 拖拽滚动条滑块在原始 JSON 与混合高度行下一次到达顶底与往返锚位", async ({
  page,
  browserName,
  baseURL,
}) => {
  // Playwright's default Chromium args pass `--hide-scrollbars`, yielding a 0px track even on
  // a plain <div>. Launch a dedicated Chromium instance without that flag so real thumb drags run.
  // globals.css sets `scrollbar-width: thin` (12px arrow buttons, 11px min thumb on Chromium).
  const classicBrowser =
    browserName === "chromium"
      ? await chromium.launch({ ignoreDefaultArgs: ["--hide-scrollbars"] })
      : null;
  const ctx = classicBrowser
    ? await classicBrowser.newContext({
        baseURL,
        viewport: { width: 1280, height: 720 },
        locale: "zh-CN",
      })
    : page.context();
  const stockPage = classicBrowser ? await ctx.newPage() : page;
  if (browserName === "webkit") {
    await stockPage.setViewportSize({ width: 1280, height: 1320 });
  }
  const ensureClassicScrollbar = async (
    targetPage: Page,
    viewport: ReturnType<Page["getByLabel"]>,
  ) => {
    if (browserName !== "webkit") return;
    await targetPage.addStyleTag({
      content:
        '[aria-label="实时日志结果"] { scrollbar-width: auto !important; scrollbar-color: auto !important; } [aria-label="实时日志结果"]::-webkit-scrollbar { width: 14px; } [aria-label="实时日志结果"]::-webkit-scrollbar-thumb { background: #888; }',
    });
    // Force WebKit to recreate the scroll container box so `::-webkit-scrollbar` takes effect.
    await viewport.evaluate((el) => {
      if (!(el instanceof HTMLElement)) return;
      el.style.display = "none";
      void el.offsetHeight;
      el.style.display = "";
    });
    await waitForScrollSettle(viewport);
  };
  const arrowInsetFor = async (viewport: ReturnType<Page["getByLabel"]>) => {
    if (browserName !== "chromium") return 0;
    return viewport.evaluate((el) =>
      Math.max(12, el instanceof HTMLElement ? el.offsetWidth - el.clientWidth : 0),
    );
  };
  const minThumbFor = browserName === "chromium" ? 11 : 14;

  try {
    // 1. Stock mock (100 rows), pause, raw JSON ON, bottom -> top in ONE drag.
    await openMockLiveTail(stockPage, "/logs?q=*&run=1&view=live&rows_per_page=100", {
      initialBurst: 100,
      batchSize: 0,
      intervalMs: 60_000,
      useStockMessages: true,
    });

    const stockViewport = stockPage.getByLabel("实时日志结果");
    await expect(stockViewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
    await expect(stockViewport.locator('button[data-virtual-key$="-live-100"]')).toBeVisible();
    await ensureClassicScrollbar(stockPage, stockViewport);
    await stockPage.getByRole("button", { name: "暂停" }).click();

    const rawSwitch = stockPage.getByRole("switch", { name: "原始 JSON" });
    await rawSwitch.click();
    await expect(rawSwitch).toHaveAttribute("aria-checked", "true");
    await stockViewport.evaluate((el) => {
      el.scrollTop = el.scrollHeight;
      el.dispatchEvent(new Event("scroll", { bubbles: true }));
    });
    await waitForScrollSettle(stockViewport);

    const stockInset = await arrowInsetFor(stockViewport);
    const stockAfterDrag = await dragScrollbarThumb(
      stockPage,
      stockViewport,
      "top",
      stockInset,
      minThumbFor,
    );
    expect(stockAfterDrag.scrollTop, "stock raw JSON drag bottom -> top").toBeLessThanOrEqual(2);
    await expect(stockViewport.locator('button[data-virtual-key$="-live-1"]')).toBeVisible();

    // 2. 600 mixed-height rows: raw JSON ON (tail -> top, unmeasured top -> bottom, mid -> top -> mid) & OFF.
    const page2 = await ctx.newPage();
    try {
      if (browserName === "webkit") {
        await page2.setViewportSize({ width: 1280, height: 1320 });
      }
      await page2.addInitScript(() => {
        window.localStorage.setItem("lo-logs-live-raw", "false");
      });
      await openMockLiveTail(page2, "/logs?q=*&run=1&view=live&rows_per_page=600", {
        initialBurst: 600,
        batchSize: 0,
        intervalMs: 60_000,
        alternateWrapped: true,
      });
      const viewport = page2.getByLabel("实时日志结果");
      await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
      await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();
      const rawSwitch2 = page2.getByRole("switch", { name: "原始 JSON" });
      await expect(rawSwitch2).toHaveAttribute("aria-checked", "false");
      await ensureClassicScrollbar(page2, viewport);
      await viewport.evaluate((el) => {
        el.scrollTop = el.scrollHeight;
        el.dispatchEvent(new Event("scroll", { bubbles: true }));
      });
      await waitForScrollSettle(viewport);
      const mixedInset = await arrowInsetFor(viewport);

      // 2a. Raw JSON OFF: tail -> top and top -> bottom in single drags.
      const offTop = await dragScrollbarThumb(page2, viewport, "top", mixedInset, minThumbFor);
      expect(offTop.scrollTop, "600 mixed raw OFF drag tail -> top").toBeLessThanOrEqual(2);
      await expect(viewport.getByRole("button").filter({ hasText: /\blive-wrap-0\b/ })).toBeVisible();

      const offBottom = await dragScrollbarThumb(page2, viewport, "bottom", mixedInset, minThumbFor);
      expect(
        offBottom.scrollHeight - offBottom.scrollTop - offBottom.clientHeight,
        "600 mixed raw OFF drag top -> bottom",
      ).toBeLessThanOrEqual(2);
      await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();

      // 2b. Raw JSON ON: unmeasured tail -> top in ONE drag.
      await rawSwitch2.click();
      await expect(rawSwitch2).toHaveAttribute("aria-checked", "true");
      await viewport.evaluate((el) => {
        el.scrollTop = el.scrollHeight;
        el.dispatchEvent(new Event("scroll", { bubbles: true }));
      });
      await waitForScrollSettle(viewport);

      const rawTop = await dragScrollbarThumb(page2, viewport, "top", mixedInset, minThumbFor);
      expect(rawTop.scrollTop, "600 mixed raw ON drag tail -> top").toBeLessThanOrEqual(2);
      await expect(viewport.getByRole("button").filter({ hasText: /\blive-wrap-0\b/ })).toBeVisible();

      // 2c. Toggle raw JSON OFF then ON at top so rows below are unmeasured, then top -> bottom in ONE drag.
      await rawSwitch2.click();
      await expect(rawSwitch2).toHaveAttribute("aria-checked", "false");
      await rawSwitch2.click();
      await expect(rawSwitch2).toHaveAttribute("aria-checked", "true");
      await waitForScrollSettle(viewport);

      const rawBottom = await dragScrollbarThumb(page2, viewport, "bottom", mixedInset, minThumbFor);
      expect(
        rawBottom.scrollHeight - rawBottom.scrollTop - rawBottom.clientHeight,
        "600 mixed raw ON drag top -> bottom",
      ).toBeLessThanOrEqual(2);
      await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-599\b/ })).toBeVisible();

      // 2d. Mid -> top -> back to mid.
      await viewport.evaluate((el) => {
        el.scrollTop = Math.round(el.scrollHeight / 2);
        el.dispatchEvent(new Event("scroll", { bubbles: true }));
      });
      await waitForScrollSettle(viewport);
      const originIdx = await readFirstVisibleLiveRowIndex(viewport);
      expect(originIdx).not.toBeNull();

      const midToTop = await dragScrollbarThumb(page2, viewport, "top", mixedInset, minThumbFor);
      expect(midToTop.scrollTop, "600 mixed raw ON drag mid -> top").toBeLessThanOrEqual(2);
      await expect(viewport.getByRole("button").filter({ hasText: /\blive-wrap-0\b/ })).toBeVisible();

      await dragScrollbarThumb(page2, viewport, "mid", mixedInset, minThumbFor);
      const returnedIdx = await readFirstVisibleLiveRowIndex(viewport);
      expect(returnedIdx).not.toBeNull();
      expect(Math.abs(returnedIdx! - originIdx!)).toBeLessThanOrEqual(35);
    } finally {
      await page2.close();
    }
  } finally {
    if (classicBrowser) {
      await classicBrowser.close();
    }
  }
});

test("日志工作区：Live 隐藏容器（display:none）不触发无限更新崩溃", async ({ page }) => {
  const errors: string[] = [];
  page.on("pageerror", (err) => errors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(msg.text());
  });

  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=300", {
    initialBurst: 300,
    batchSize: 5,
    intervalMs: 500,
    alternateWrapped: true,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-299\b/ })).toBeVisible();

  await viewport.evaluate((el) => {
    el.scrollTop = 4_013;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  await waitForScrollSettle(viewport);

  const droppedBefore = await page
    .evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? "");

  await viewport.evaluate((el) => {
    el.style.display = "none";
  });

  await expect
    .poll(() =>
      page.evaluate(() => document.body.innerText.match(/已丢弃 \d+ 行旧数据/)?.[0] ?? ""),
    )
    .not.toBe(droppedBefore);

  await viewport.evaluate((el) => {
    el.style.display = "";
  });

  await expect(viewport).toBeVisible();
  expect(await viewport.getByRole("button").count()).toBeGreaterThan(0);
  expect(errors).toEqual([]);
});

test("日志工作区：Live 锚点行被上限裁切后回落至剩余行顶部而非底部", async ({ page }) => {
  await openMockLiveTail(page, "/logs?q=*&run=1&view=live&rows_per_page=300", {
    initialBurst: 300,
    batchSize: 0,
    intervalMs: 60_000,
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", "true", { timeout: 10_000 });
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-299\b/ })).toBeVisible();

  // Scroll near row #30 so our anchored row will be evicted when limit drops 300 -> 100.
  await viewport.evaluate((el) => {
    el.scrollTop = 900;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  await waitForScrollSettle(viewport);
  await expect
    .poll(async () => (await readFirstVisibleLiveRow(viewport))?.key ?? "")
    .toMatch(/^live-short-(?:2[0-9]|3[0-9])$/);

  const limitInput = page.getByRole("spinbutton", { name: "内存上限" });
  await limitInput.fill("100");

  await expect.poll(() => viewport.evaluate((el) => el.scrollTop)).toBeLessThanOrEqual(2);
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-200\b/ })).toBeVisible();
  await expect(viewport.getByRole("button").filter({ hasText: /\blive-short-299\b/ })).toHaveCount(0);
});

interface LiveEvictionControl {
  flushNow: () => void;
  releaseBatch: () => void;
  getBatchReadyCount: () => number;
  setHoldConfirmTimers: (hold: boolean) => void;
  getHeldTimerCount: () => number;
  scheduleRawTimeout: (cb: () => void, ms: number) => number;
  clearRawTimeout: (id: number) => void;
}

interface LiveEvictionOverlapResult {
  anchor: { key: string; y: number } | null;
  afterY: number | null;
  heldTimerCount: number;
  moved: boolean;
  droppedVisible: boolean;
}

interface LiveEvictionMotionResult {
  flushed: boolean;
  flushAtScrollTop: number | null;
  droppedVisible: boolean;
  committedBeforeScrollEnd: boolean;
  committedAtScrollTop: number | null;
  scrollEndFired: boolean;
  scrollEndScrollTop: number | null;
}

interface LiveEvictionGlobals {
  __loMockLiveTail?: {
    initialBurst: number;
    batchSize: number;
    intervalMs: number;
    messageFor: (i: number) => string;
    waitForNextBatch: (signal?: AbortSignal) => Promise<boolean>;
  };
  __loLiveEvictionControl?: LiveEvictionControl;
  __loEvictionOverlapPromise?: Promise<LiveEvictionOverlapResult>;
  __loEvictionMotionPromise?: Promise<LiveEvictionMotionResult>;
}

async function openControlledLiveEviction(
  page: Page,
  config: {
    rowCount: number;
    expectedVirtualized: "true" | "false";
    batchSize: number;
    initialScrollTop: number;
    alternateWrapped?: boolean;
  },
): Promise<{
  viewport: ReturnType<Page["getByLabel"]>;
  initialSettled: { scrollTop: number; scrollHeight: number; clientHeight: number };
}> {
  await page.addInitScript(
    ({ session, rowCount, size, alternateWrapped }) => {
      window.localStorage.setItem("lo-language", "zh");
      window.localStorage.setItem("lo-mock-session", session);

      const flushCallbacks = new Map<number, () => void>();
      let nextFlushId = 900_000_000;
      const origSetInterval = window.setInterval.bind(window);
      const origClearInterval = window.clearInterval.bind(window);
      window.setInterval = ((handler: TimerHandler, timeout?: number, ...args: unknown[]) => {
        if (typeof handler === "function" && timeout === 1_000 && args.length === 0) {
          const id = nextFlushId++;
          flushCallbacks.set(id, () => {
            handler();
          });
          return id;
        }
        return origSetInterval(handler, timeout, ...args);
      }) as typeof window.setInterval;
      window.clearInterval = ((id?: number) => {
        if (typeof id === "number" && flushCallbacks.delete(id)) {
          return;
        }
        origClearInterval(id);
      }) as typeof window.clearInterval;

      let holdConfirmTimers = false;
      const heldTimers = new Map<number, () => void>();
      let nextHeldTimeoutId = 800_000_000;
      const origSetTimeout = window.setTimeout.bind(window);
      const origClearTimeout = window.clearTimeout.bind(window);
      window.setTimeout = ((handler: TimerHandler, timeout?: number, ...args: unknown[]) => {
        const delay = typeof timeout === "number" ? timeout : Number(timeout ?? 0);
        if (holdConfirmTimers && typeof handler === "function" && Number.isFinite(delay) && delay > 0) {
          const id = nextHeldTimeoutId++;
          heldTimers.set(id, () => {
            handler(...args);
          });
          return id;
        }
        return origSetTimeout(handler, timeout, ...args);
      }) as typeof window.setTimeout;
      window.clearTimeout = ((id?: number) => {
        if (typeof id === "number" && heldTimers.delete(id)) {
          return;
        }
        origClearTimeout(id);
      }) as typeof window.clearTimeout;

      let batchReadyCount = 0;
      let pendingBatchResolver: ((proceed: boolean) => void) | null = null;
      let queuedBatchReleases = 0;

      const globals = globalThis as LiveEvictionGlobals;
      globals.__loMockLiveTail = {
        initialBurst: rowCount,
        batchSize: size,
        intervalMs: 60_000,
        messageFor: (i: number) =>
          alternateWrapped && i % 2 === 0
            ? `live-wrap-${i} ${"payload ".repeat(35)}`
            : `live-short-${i}`,
        waitForNextBatch: (signal?: AbortSignal) => {
          batchReadyCount += 1;
          if (signal?.aborted) return Promise.resolve(false);
          if (queuedBatchReleases > 0) {
            queuedBatchReleases -= 1;
            return Promise.resolve(true);
          }
          return new Promise<boolean>((resolve) => {
            const onAbort = () => {
              pendingBatchResolver = null;
              resolve(false);
            };
            signal?.addEventListener("abort", onAbort, { once: true });
            pendingBatchResolver = (proceed: boolean) => {
              signal?.removeEventListener("abort", onAbort);
              pendingBatchResolver = null;
              resolve(proceed);
            };
          });
        },
      };
      globals.__loLiveEvictionControl = {
        flushNow: () => {
          for (const cb of flushCallbacks.values()) cb();
        },
        releaseBatch: () => {
          if (pendingBatchResolver) {
            pendingBatchResolver(true);
          } else {
            queuedBatchReleases += 1;
          }
        },
        getBatchReadyCount: () => batchReadyCount,
        setHoldConfirmTimers: (hold: boolean) => {
          holdConfirmTimers = hold;
          if (!hold && heldTimers.size > 0) {
            const pending = Array.from(heldTimers.values());
            heldTimers.clear();
            for (const cb of pending) {
              origSetTimeout(cb, 0);
            }
          }
        },
        getHeldTimerCount: () => heldTimers.size,
        scheduleRawTimeout: (cb: () => void, ms: number) => origSetTimeout(cb, ms),
        clearRawTimeout: (id: number) => origClearTimeout(id),
      };
    },
    {
      session: mockAdmin,
      rowCount: config.rowCount,
      size: config.batchSize,
      alternateWrapped: Boolean(config.alternateWrapped),
    },
  );

  await page.goto(`/logs?q=*&run=1&view=live&rows_per_page=${config.rowCount}`);
  await page.locator("main > *").first().waitFor();

  await expect
    .poll(() =>
      page.evaluate(() => (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.getBatchReadyCount() ?? 0),
    )
    .toBe(1);
  await page.evaluate(() => {
    (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.flushNow();
  });

  const viewport = page.getByLabel("实时日志结果");
  await expect(viewport).toHaveAttribute("data-virtualized", config.expectedVirtualized, { timeout: 10_000 });
  if (config.expectedVirtualized === "false") {
    await expect(viewport.getByRole("button")).toHaveCount(config.rowCount, { timeout: 10_000 });
  }
  await expect(
    viewport.getByRole("button").filter({ hasText: new RegExp(`\\blive-short-${config.rowCount - 1}\\b`) }),
  ).toBeVisible();

  await viewport.scrollIntoViewIfNeeded();
  await viewport.evaluate((el, top) => {
    el.scrollTop = top;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  }, config.initialScrollTop);
  const initialSettled = await waitForScrollSettle(viewport);
  return { viewport, initialSettled };
}

async function verifyLiveEvictionDuringScroll(
  page: Page,
  config: {
    rowCount: number;
    expectedVirtualized: "true" | "false";
    initialScrollTop: number;
    wheelDeltas: number[];
  },
): Promise<void> {
  const batchSize = 4;
  const { viewport, initialSettled } = await openControlledLiveEviction(page, {
    rowCount: config.rowCount,
    expectedVirtualized: config.expectedVirtualized,
    batchSize,
    initialScrollTop: config.initialScrollTop,
  });
  expect(
    initialSettled.scrollHeight - initialSettled.scrollTop - initialSettled.clientHeight,
  ).toBeGreaterThan(96);

  const box = await viewport.boundingBox();
  expect(box).not.toBeNull();
  await page.mouse.move(box!.x + box!.width / 2, box!.y + box!.height / 2);

  for (let i = 0; i < config.wheelDeltas.length; i++) {
    const cycle = i + 1;
    const expectedDropped = cycle * batchSize;
    await page.evaluate(() => {
      (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.releaseBatch();
    });
    await expect
      .poll(() =>
        page.evaluate(() => (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.getBatchReadyCount() ?? 0),
      )
      .toBe(cycle + 1);

    try {
      await viewport.evaluate((el, droppedCount) => {
        const readFirstVisible = (): { key: string; y: number } | null => {
          const cRect = el.getBoundingClientRect();
          for (const button of el.querySelectorAll("button")) {
            const r = button.getBoundingClientRect();
            if (r.bottom > cRect.top + 0.5 && r.top < cRect.bottom) {
              const match = (button.textContent ?? "").match(/live-(?:short|wrap)-\d+/);
              if (!match) continue;
              return { key: match[0], y: r.top - cRect.top };
            }
          }
          return null;
        };
        const readOffsetByKey = (rowKey: string): number | null => {
          const cRect = el.getBoundingClientRect();
          const pattern = new RegExp(`\\b${rowKey}\\b`);
          for (const button of el.querySelectorAll("button")) {
            if (pattern.test(button.textContent ?? "")) {
              return button.getBoundingClientRect().top - cRect.top;
            }
          }
          return null;
        };

        const globals = globalThis as LiveEvictionGlobals;
        const control = globals.__loLiveEvictionControl;
        if (!control) {
          globals.__loEvictionOverlapPromise = Promise.resolve({
            anchor: null,
            afterY: null,
            heldTimerCount: 0,
            moved: false,
            droppedVisible: false,
          });
          return;
        }
        const startTop = el.scrollTop;
        const droppedText = `已丢弃 ${droppedCount} 行旧数据`;
        control.setHoldConfirmTimers(true);

        globals.__loEvictionOverlapPromise = new Promise<LiveEvictionOverlapResult>((resolve) => {
          let finished = false;
          let observer: MutationObserver | null = null;
          let timeoutId = 0;
          const finish = (result: LiveEvictionOverlapResult) => {
            if (finished) return;
            finished = true;
            observer?.disconnect();
            observer = null;
            control.clearRawTimeout(timeoutId);
            el.removeEventListener("scrollend", onScrollEnd);
            resolve(result);
          };

          const onScrollEnd = () => {
            const moved = Math.abs(el.scrollTop - startTop) >= 1;
            const heldTimerCount = control.getHeldTimerCount();
            const anchor = readFirstVisible();
            control.flushNow();

            const checkDropped = (): boolean => {
              if (!document.body.innerText.includes(droppedText)) return false;
              observer?.disconnect();
              observer = null;
              requestAnimationFrame(() => {
                finish({
                  anchor,
                  afterY: anchor ? readOffsetByKey(anchor.key) : null,
                  heldTimerCount,
                  moved,
                  droppedVisible: true,
                });
              });
              return true;
            };

            if (!checkDropped()) {
              observer = new MutationObserver(() => {
                checkDropped();
              });
              observer.observe(document.body, {
                childList: true,
                subtree: true,
                characterData: true,
              });
            }
          };

          timeoutId = control.scheduleRawTimeout(() => {
            finish({
              anchor: readFirstVisible(),
              afterY: null,
              heldTimerCount: control.getHeldTimerCount(),
              moved: Math.abs(el.scrollTop - startTop) >= 1,
              droppedVisible: false,
            });
          }, 5_000);

          el.addEventListener("scrollend", onScrollEnd, { once: true });
        });
      }, expectedDropped);

      await page.mouse.wheel(0, config.wheelDeltas[i]);
      const result = await page.evaluate(
        async () => (await (globalThis as LiveEvictionGlobals).__loEvictionOverlapPromise)!,
      );
      expect(result.moved, `cycle ${cycle} wheel did not move viewport`).toBe(true);
      expect(
        result.heldTimerCount,
        `cycle ${cycle} expected active scrollend confirmation timer to be held`,
      ).toBeGreaterThanOrEqual(1);
      expect(result.anchor, `cycle ${cycle} missing anchor before flush`).not.toBeNull();
      expect(result.droppedVisible, `cycle ${cycle} dropped count ${expectedDropped} not visible`).toBe(true);
      expect(result.afterY, `cycle ${cycle} lost anchor ${result.anchor!.key}`).not.toBeNull();
      expect(
        Math.abs(result.afterY! - result.anchor!.y),
        `cycle ${cycle} drift during scroll (${result.anchor!.key}: ${result.anchor!.y} -> ${result.afterY})`,
      ).toBeLessThanOrEqual(1);

      await page.evaluate(() => {
        (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.setHoldConfirmTimers(false);
      });
      await waitForScrollSettle(viewport);
      const settledY = await readLiveRowOffset(viewport, result.anchor!.key);
      expect(settledY, `cycle ${cycle} settled lost anchor ${result.anchor!.key}`).not.toBeNull();
      expect(Math.abs(settledY! - result.anchor!.y)).toBeLessThanOrEqual(1);
    } finally {
      await page.evaluate(() => {
        (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.setHoldConfirmTimers(false);
      });
    }
  }
}

test("日志工作区：Live 低于虚拟化阈值滚轮防抖窗口内头部裁切不漂移", async ({ page }) => {
  await verifyLiveEvictionDuringScroll(page, {
    rowCount: 60,
    expectedVirtualized: "false",
    initialScrollTop: 850,
    wheelDeltas: [-100, -100, 100],
  });
});

test("日志工作区：Live 虚拟化滚轮防抖窗口内头部裁切不漂移", async ({ page }) => {
  await verifyLiveEvictionDuringScroll(page, {
    rowCount: 120,
    expectedVirtualized: "true",
    initialScrollTop: 1_600,
    wheelDeltas: [-120, -120, 120],
  });
});

async function observeLiveEvictionDuringMotion(
  page: Page,
  viewport: ReturnType<Page["getByLabel"]>,
  droppedCount: number,
  triggerGesture: () => Promise<void>,
): Promise<LiveEvictionMotionResult> {
  await viewport.evaluate((el, expectedDropped) => {
    const globals = globalThis as LiveEvictionGlobals;
    const control = globals.__loLiveEvictionControl;
    if (!control) {
      globals.__loEvictionMotionPromise = Promise.resolve({
        flushed: false,
        flushAtScrollTop: null,
        droppedVisible: false,
        committedBeforeScrollEnd: false,
        committedAtScrollTop: null,
        scrollEndFired: false,
        scrollEndScrollTop: null,
      });
      return;
    }
    const beginTop = el.scrollTop;
    const droppedText = `已丢弃 ${expectedDropped} 行旧数据`;

    globals.__loEvictionMotionPromise = new Promise<LiveEvictionMotionResult>((resolve) => {
      let finished = false;
      let flushed = false;
      let flushAtScrollTop: number | null = null;
      let droppedVisible = false;
      let committedBeforeScrollEnd = false;
      let committedAtScrollTop: number | null = null;
      let scrollEndFired = false;
      let scrollEndScrollTop: number | null = null;
      let observer: MutationObserver | null = null;
      let timeoutId = 0;

      const finish = () => {
        if (finished) return;
        finished = true;
        observer?.disconnect();
        observer = null;
        control.clearRawTimeout(timeoutId);
        el.removeEventListener("scroll", onScroll);
        el.removeEventListener("scrollend", onScrollEnd);
        resolve({
          flushed,
          flushAtScrollTop,
          droppedVisible,
          committedBeforeScrollEnd,
          committedAtScrollTop,
          scrollEndFired,
          scrollEndScrollTop,
        });
      };

      const checkDropped = () => {
        if (droppedVisible) return;
        if (!document.body.innerText.includes(droppedText)) return;
        droppedVisible = true;
        committedBeforeScrollEnd = !scrollEndFired;
        committedAtScrollTop = el.scrollTop;
        observer?.disconnect();
        observer = null;
        if (scrollEndFired) finish();
      };

      observer = new MutationObserver(checkDropped);
      observer.observe(document.body, {
        childList: true,
        subtree: true,
        characterData: true,
      });

      const onScroll = () => {
        if (!flushed && Math.abs(el.scrollTop - beginTop) >= 1) {
          flushed = true;
          flushAtScrollTop = el.scrollTop;
          control.flushNow();
          checkDropped();
        }
      };

      const onScrollEnd = () => {
        scrollEndFired = true;
        scrollEndScrollTop = el.scrollTop;
        el.removeEventListener("scroll", onScroll);
        checkDropped();
        if (!flushed || droppedVisible) finish();
      };

      timeoutId = control.scheduleRawTimeout(finish, 5_000);
      el.addEventListener("scroll", onScroll, { passive: true });
      el.addEventListener("scrollend", onScrollEnd, { once: true });
    });
  }, droppedCount);

  await triggerGesture();
  return page.evaluate(
    async () => (await (globalThis as LiveEvictionGlobals).__loEvictionMotionPromise)!,
  );
}

async function enterHeldConfirmWindow(
  page: Page,
  viewport: ReturnType<Page["getByLabel"]>,
  wheelDelta: number,
): Promise<{ anchor: { key: string; y: number }; heldTimerCount: number }> {
  const box = await viewport.boundingBox();
  expect(box).not.toBeNull();
  await page.mouse.move(box!.x + box!.width / 2, box!.y + box!.height / 2);

  await viewport.evaluate((el) => {
    const globals = globalThis as LiveEvictionGlobals;
    const control = globals.__loLiveEvictionControl;
    if (!control) {
      globals.__loEvictionOverlapPromise = Promise.resolve({
        anchor: null,
        afterY: null,
        heldTimerCount: 0,
        moved: false,
        droppedVisible: false,
      });
      return;
    }
    const readFirstVisible = (): { key: string; y: number } | null => {
      const cRect = el.getBoundingClientRect();
      for (const button of el.querySelectorAll("button")) {
        const r = button.getBoundingClientRect();
        if (r.bottom > cRect.top + 0.5 && r.top < cRect.bottom) {
          const match = (button.textContent ?? "").match(/live-(?:short|wrap)-\d+/);
          if (!match) continue;
          return { key: match[0], y: r.top - cRect.top };
        }
      }
      return null;
    };
    const startTop = el.scrollTop;
    control.setHoldConfirmTimers(true);
    globals.__loEvictionOverlapPromise = new Promise<LiveEvictionOverlapResult>((resolve) => {
      let finished = false;
      let timeoutId = 0;
      const finish = (result: LiveEvictionOverlapResult) => {
        if (finished) return;
        finished = true;
        control.clearRawTimeout(timeoutId);
        el.removeEventListener("scrollend", onScrollEnd);
        resolve(result);
      };
      const onScrollEnd = () => {
        finish({
          anchor: readFirstVisible(),
          afterY: null,
          heldTimerCount: control.getHeldTimerCount(),
          moved: Math.abs(el.scrollTop - startTop) >= 1,
          droppedVisible: false,
        });
      };
      timeoutId = control.scheduleRawTimeout(() => {
        finish({
          anchor: readFirstVisible(),
          afterY: null,
          heldTimerCount: control.getHeldTimerCount(),
          moved: Math.abs(el.scrollTop - startTop) >= 1,
          droppedVisible: false,
        });
      }, 5_000);
      el.addEventListener("scrollend", onScrollEnd, { once: true });
    });
  });

  await page.mouse.wheel(0, wheelDelta);
  const entered = await page.evaluate(
    async () => (await (globalThis as LiveEvictionGlobals).__loEvictionOverlapPromise)!,
  );
  expect(entered.moved, "wheel did not move viewport before confirmation window").toBe(true);
  expect(entered.heldTimerCount, "expected held scrollend confirmation timer").toBeGreaterThanOrEqual(1);
  expect(entered.anchor, "missing anchor inside held confirmation window").not.toBeNull();
  return { anchor: entered.anchor!, heldTimerCount: entered.heldTimerCount };
}

test("日志工作区：Live 平滑 scrollBy 期间头部裁切不中断动画并准确收口至目标阅读行", async ({ page }) => {
  const batchSize = 4;
  const { viewport, initialSettled } = await openControlledLiveEviction(page, {
    rowCount: 120,
    expectedVirtualized: "true",
    batchSize,
    initialScrollTop: 2_500,
  });

  const rowHeight = await viewport.evaluate(
    (el) => el.querySelector("button")?.getBoundingClientRect().height ?? 0,
  );
  expect(Math.abs(rowHeight - 29)).toBeLessThanOrEqual(1);

  const startTop = initialSettled.scrollTop;
  const rawTargetTop = startTop - 2_000;
  const targetRowIndex = Math.floor(rawTargetTop / rowHeight);
  const targetRowKey = `live-short-${targetRowIndex}`;
  const expectedTargetY = targetRowIndex * rowHeight - rawTargetTop;
  const expectedSettledTop = rawTargetTop - batchSize * rowHeight;

  await page.evaluate(() => {
    (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.releaseBatch();
  });
  await expect
    .poll(() =>
      page.evaluate(() => (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.getBatchReadyCount() ?? 0),
    )
    .toBe(2);

  const flight = await observeLiveEvictionDuringMotion(page, viewport, batchSize, async () => {
    await viewport.evaluate((el) => {
      el.scrollBy({ top: -2_000, behavior: "smooth" });
    });
  });

  const settled = await waitForScrollSettle(viewport);
  expect(flight.scrollEndFired).toBe(true);
  expect(flight.flushed).toBe(true);
  expect(flight.droppedVisible).toBe(true);
  expect(flight.committedBeforeScrollEnd).toBe(true);
  expect(flight.committedAtScrollTop).not.toBeNull();
  expect(flight.committedAtScrollTop!).toBeGreaterThan(1_500);
  expect(
    Math.abs(settled.scrollTop - expectedSettledTop),
    `smooth scrollBy settled at ${settled.scrollTop}, expected ~${expectedSettledTop}`,
  ).toBeLessThanOrEqual(2);

  const targetRowY = await readLiveRowOffset(viewport, targetRowKey);
  expect(targetRowY, `lost target row ${targetRowKey}`).not.toBeNull();
  expect(Math.abs(targetRowY! - expectedTargetY)).toBeLessThanOrEqual(2);
});

test("日志工作区：Live 键盘 PageUp 期间头部裁切不中断动画并准确收口至目标阅读行", async ({
  page,
  browserName,
}) => {
  const [pageUpMin, pageUpMax] = browserName === "webkit" ? [420, 480] : [450, 530];
  const batchSize = 4;
  const { viewport, initialSettled } = await openControlledLiveEviction(page, {
    rowCount: 120,
    expectedVirtualized: "true",
    batchSize,
    initialScrollTop: 2_500,
  });

  const rowHeight = await viewport.evaluate(
    (el) => el.querySelector("button")?.getBoundingClientRect().height ?? 0,
  );
  expect(Math.abs(rowHeight - 29)).toBeLessThanOrEqual(1);

  // Step A: measure baseline no-eviction PageUp from the same starting scrollTop.
  await viewport.evaluate((el) => el.focus({ preventScroll: true }));
  const baselineStartTop = initialSettled.scrollTop;
  await page.keyboard.press("PageUp");
  const baselineAfter = await waitForScrollSettle(viewport);
  const baselineDelta = baselineStartTop - baselineAfter.scrollTop;
  expect(baselineDelta).toBeGreaterThanOrEqual(pageUpMin);
  expect(baselineDelta).toBeLessThanOrEqual(pageUpMax);
  const baselineTarget = await readFirstVisibleLiveRow(viewport);
  expect(baselineTarget).not.toBeNull();

  // Step B: reset to 2500 and overlap PageUp with a 4-row leading eviction.
  await viewport.evaluate((el) => {
    el.scrollTop = 2_500;
    el.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  await waitForScrollSettle(viewport);
  await viewport.evaluate((el) => el.focus({ preventScroll: true }));

  await page.evaluate(() => {
    (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.releaseBatch();
  });
  await expect
    .poll(() =>
      page.evaluate(() => (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.getBatchReadyCount() ?? 0),
    )
    .toBe(2);

  const flight = await observeLiveEvictionDuringMotion(page, viewport, batchSize, async () => {
    await page.keyboard.press("PageUp");
  });
  const settled = await waitForScrollSettle(viewport);
  const expectedSettledTop = baselineAfter.scrollTop - batchSize * rowHeight;

  expect(flight.scrollEndFired).toBe(true);
  expect(flight.flushed).toBe(true);
  expect(flight.droppedVisible).toBe(true);
  expect(flight.committedBeforeScrollEnd).toBe(true);
  expect(
    Math.abs(settled.scrollTop - expectedSettledTop),
    `PageUp settled at ${settled.scrollTop}, expected ~${expectedSettledTop}`,
  ).toBeLessThanOrEqual(2);

  const settledY = await readLiveRowOffset(viewport, baselineTarget!.key);
  expect(settledY, `lost target row ${baselineTarget!.key}`).not.toBeNull();
  expect(Math.abs(settledY! - baselineTarget!.y)).toBeLessThanOrEqual(2);
});

test("日志工作区：Live 平滑滚动中缩放视口宽度保持重排前的阅读锚点", async ({ page }) => {
  const { viewport, initialSettled } = await openControlledLiveEviction(page, {
    rowCount: 600,
    expectedVirtualized: "true",
    batchSize: 0,
    initialScrollTop: 9_000,
    alternateWrapped: true,
  });

  const flight = await viewport.evaluate(async (el) => {
    // Sample the last frame at the original width. Resize in capture phase on
    // the next native scroll so React sees reflowed rows before ResizeObserver.
    const start = el.scrollTop;
    el.scrollBy({ top: -2_000, behavior: "smooth" });
    do {
      await new Promise<void>((resolve) => {
        el.addEventListener("scroll", () => resolve(), { once: true });
      });
    } while (start - el.scrollTop < 80);
    const previousScrollTop = el.scrollTop;
    const anchor = await new Promise<{ key: string; y: number; reflow: number }>((resolve) => {
      el.addEventListener("scroll", () => {
        // The previous slice may have measured more rows between events. Use
        // its final geometry at the last scrollTop seen by the application.
        const top = el.getBoundingClientRect().top + previousScrollTop - el.scrollTop;
        const row = Array.from(el.querySelectorAll("button")).find(
          (button) => button.getBoundingClientRect().bottom > top + 0.5,
        )!;
        const key = row.textContent!.match(/live-(?:short|wrap)-\d+/)![0];
        const oldTop = row.getBoundingClientRect().top;
        el.style.width = "600px";
        resolve({ key, y: oldTop - top, reflow: row.getBoundingClientRect().top - oldTop });
      }, { capture: true, once: true });
    });
    await new Promise<void>((resolve) => {
      el.addEventListener("scrollend", () => resolve(), { once: true });
    });
    return { ...anchor, end: el.scrollTop };
  });

  expect(flight.reflow).toBeGreaterThan(100);
  expect(Math.abs(flight.end - (initialSettled.scrollTop - 2_000))).toBeLessThanOrEqual(2);
  await waitForScrollSettle(viewport);
  const settledY = await readLiveRowOffset(viewport, flight.key);
  expect(settledY, `lost anchor ${flight.key} after resize`).not.toBeNull();
  expect(Math.abs(settledY! - flight.y)).toBeLessThanOrEqual(1);
});

test("日志工作区：Live 滚动确认窗口内切换原始 JSON 保持阅读锚点", async ({ page }) => {
  const { viewport } = await openControlledLiveEviction(page, {
    rowCount: 600,
    expectedVirtualized: "true",
    batchSize: 0,
    initialScrollTop: 9_000,
    alternateWrapped: true,
  });
  const rawSwitch = page.getByRole("switch", { name: "原始 JSON" });
  await expect(rawSwitch).toHaveAttribute("aria-checked", "false");

  for (const nextChecked of ["true", "false"] as const) {
    try {
      const { anchor } = await enterHeldConfirmWindow(page, viewport, -120);
      await rawSwitch.click();
      await expect(rawSwitch).toHaveAttribute("aria-checked", nextChecked);
      await viewport.evaluate(
        () => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))),
      );
      const heldCount = await page.evaluate(
        () => (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.getHeldTimerCount() ?? 0,
      );
      expect(heldCount, `confirm timer should stay held during rawJson=${nextChecked}`).toBeGreaterThanOrEqual(1);

      const immediateY = await readLiveRowOffset(viewport, anchor.key);
      expect(immediateY, `lost anchor ${anchor.key} during confirm rawJson=${nextChecked}`).not.toBeNull();
      expect(Math.abs(immediateY! - anchor.y)).toBeLessThanOrEqual(1);

      await page.evaluate(() => {
        (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.setHoldConfirmTimers(false);
      });
      await waitForScrollSettle(viewport);
      const settledY = await readLiveRowOffset(viewport, anchor.key);
      expect(settledY, `settled lost anchor ${anchor.key} for rawJson=${nextChecked}`).not.toBeNull();
      expect(Math.abs(settledY! - anchor.y)).toBeLessThanOrEqual(1);
    } finally {
      await page.evaluate(() => {
        (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.setHoldConfirmTimers(false);
      });
    }
  }
});

test("日志工作区：Live 滚动确认窗口内缩放视口宽度保持阅读锚点", async ({ page }) => {
  const { viewport } = await openControlledLiveEviction(page, {
    rowCount: 600,
    expectedVirtualized: "true",
    batchSize: 0,
    initialScrollTop: 9_000,
    alternateWrapped: true,
  });

  try {
    const { anchor } = await enterHeldConfirmWindow(page, viewport, -120);
    await page.setViewportSize({ width: 700, height: 900 });
    await expect
      .poll(() => viewport.evaluate((el) => el.clientWidth))
      .toBeLessThan(700);
    await viewport.evaluate(
      () => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))),
    );
    const heldCount = await page.evaluate(
      () => (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.getHeldTimerCount() ?? 0,
    );
    expect(heldCount, "confirm timer should stay held during resize").toBeGreaterThanOrEqual(1);

    const immediateY = await readLiveRowOffset(viewport, anchor.key);
    expect(immediateY, `lost anchor ${anchor.key} during confirm resize`).not.toBeNull();
    expect(Math.abs(immediateY! - anchor.y)).toBeLessThanOrEqual(1);

    await page.evaluate(() => {
      (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.setHoldConfirmTimers(false);
    });
    await waitForScrollSettle(viewport);
    const settledY = await readLiveRowOffset(viewport, anchor.key);
    expect(settledY, `settled lost anchor ${anchor.key} after confirm resize`).not.toBeNull();
    expect(Math.abs(settledY! - anchor.y)).toBeLessThanOrEqual(1);
  } finally {
    await page.evaluate(() => {
      (globalThis as LiveEvictionGlobals).__loLiveEvictionControl?.setHoldConfirmTimers(false);
    });
  }
});

test("日志工作区：辅助查询失败不遮蔽主结果", async ({ page }) => {
  await openFeature(page, "/logs?q=__chart_error&run=1&view=table");
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();
  await expect(page.getByText("暂时无法加载数据，请重试。")).toBeVisible();
  await expect(page.getByText(/LogsQL chart error near: __chart_error/)).toHaveCount(0);
  await expect(page.getByRole("button", { name: "重试", exact: true })).toBeVisible();
});

test("日志工作区：外部导航和自动刷新不会形成 URL 循环", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=table&refresh=5");
  const firstRow = page.getByRole("button", { name: "查看日志详情" }).first();
  await expect(firstRow).toBeVisible();
  const refreshingURL = page.url();
  await page.waitForTimeout(5_200);
  await expect(firstRow).toBeVisible();
  expect(page.url()).toBe(refreshingURL);

  await page.goto("/logs?q=error&run=0&view=table");
  await expect(page.getByLabel("LogsQL 表达式")).toContainText("error");
  await expect(page.getByText("等待查询").first()).toBeVisible();
  await page.goBack();
  await expect(page).not.toHaveURL(/[?&]q=/);
  await expect(page).toHaveURL(/run=1/);
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();
});

test("日志工作区：自动刷新 loading 时跳过重叠 tick", async ({ page }) => {
  await openFeature(page, "/logs?q=__slow&run=1&view=table&refresh=1&hide_chart=1");
  const detail = page.getByRole("button", { name: "查看日志详情" }).first();
  await expect(detail).toBeVisible({ timeout: 4_000 });
  await expect(page.getByRole("status").filter({ hasText: "正在拉取日志" }))
    .toBeVisible({ timeout: 2_000 });
  await page.waitForTimeout(1_100);
  await expect(detail).toBeVisible({ timeout: 1_000 });
});

test("日志工作区：下载使用 executed snapshot 而不是未运行 draft", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=table&hide_chart=1");
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  const editor = page.getByLabel("LogsQL 表达式");
  await editor.click();
  await editor.press("Control+A");
  await editor.pressSequentially("__empty");
  await expect(page).not.toHaveURL(/[?&]run=/);

  await page.evaluate(() => {
    const downloadTarget = window as unknown as {
      capturedDownload: number[];
      showSaveFilePicker: () => Promise<{
        createWritable: () => Promise<WritableStream<Uint8Array>>;
      }>;
    };
    downloadTarget.capturedDownload = [];
    downloadTarget.showSaveFilePicker = async () => ({
      createWritable: async () => new WritableStream<Uint8Array>({
        write(chunk) {
          downloadTarget.capturedDownload.push(...chunk);
        },
      }),
    });
  });
  await page.getByRole("button", { name: "下载", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: "下载", exact: true }).click();
  await expect.poll(() => page.evaluate(() => {
    const bytes = (window as unknown as { capturedDownload: number[] }).capturedDownload;
    return new TextDecoder().decode(new Uint8Array(bytes)).trim();
  })).not.toBe("");
});

test("链路：检索 trace 并进入瀑布详情", async ({ page }) => {
  await openFeature(page, "/traces");

  const search = page.getByRole("button", { name: "检索" });
  await expect(search).toBeEnabled();
  await search.click();
  await expect(page.getByText(/\d+ 条链路/)).toBeVisible();

  await page.locator('main [role="button"][tabindex="0"]').first().click();
  await expect(page).toHaveURL(/\/traces\/[a-f0-9]{32}$/);
  await expect(page.locator("main")).toContainText(/Trace ID:[a-f0-9]{32}/);
  await expect(page.getByText("根操作", { exact: true })).toBeVisible();

  // 验证瀑布图折叠/展开与点击选中 Span 详情抽屉联动正常
  const waterfallRows = page.locator('[data-virtualized] [role="button"][tabindex="0"]');
  const initialCount = await waterfallRows.count();
  expect(initialCount).toBeGreaterThan(1);

  const rootToggle = page.locator('[data-virtualized] button[aria-expanded]').first();
  await expect(rootToggle).toHaveAttribute("aria-expanded", "true");
  await rootToggle.click();
  await expect(rootToggle).toHaveAttribute("aria-expanded", "false");
  expect(await waterfallRows.count()).toBeLessThan(initialCount);

  await rootToggle.click();
  await expect(rootToggle).toHaveAttribute("aria-expanded", "true");
  await expect(waterfallRows).toHaveCount(initialCount);

  await waterfallRows.first().click();
  await expect(page.getByRole("button", { name: "查看 Trace 精确日志" })).toBeVisible();
});

test("日志 JSON 视图：支持虚拟滚动、单行展开/收起与复制", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=json&limit=200");

  const list = page.locator('section[aria-label="JSON Lines"] [role="list"]');
  await expect(list).toBeVisible();
  await expect(list).toHaveAttribute("data-virtualized", "true");

  // 200 行仅挂载可见窗口 + overscan，远少于总行数
  const initialMounted = await list.getByRole("listitem").count();
  expect(initialMounted).toBeGreaterThan(0);
  expect(initialMounted).toBeLessThan(80);

  // 展开与收起第一条 JSON 日志（多行 pretty-print 切换）
  const firstExpand = list.getByRole("button", { name: "展开日志行" }).first();
  await firstExpand.click();
  const firstCollapse = list.getByRole("button", { name: "收起日志行" }).first();
  await expect(firstCollapse).toHaveAttribute("aria-expanded", "true");
  await expect(list.locator("pre").first()).toBeVisible();
  await firstCollapse.click();
  await expect(list.getByRole("button", { name: "展开日志行" }).first()).toHaveAttribute(
    "aria-expanded",
    "false",
  );

  // 滚动到底部后挂载后续日志行，DOM 节点仍维持有界窗口
  await list.evaluate((el) => {
    el.scrollTop = el.scrollHeight;
    el.dispatchEvent(new Event("scroll"));
  });
  await expect.poll(async () => {
    const indices = await list
      .getByRole("listitem")
      .evaluateAll((els) => els.map((el) => Number(el.getAttribute("data-virtual-index"))));
    return Math.max(...indices);
  }).toBeGreaterThanOrEqual(150);
  const scrolledMounted = await list.getByRole("listitem").count();
  expect(scrolledMounted).toBeLessThan(80);

  // 清空结果（卸载滚动容器）后重新拉取大结果集，滚动位置应复位到顶部且不出现白屏
  const editor = page.getByLabel("LogsQL 表达式");
  await editor.click();
  await editor.press("Control+A");
  await editor.pressSequentially("__empty");
  await page.getByRole("button", { name: "查询", exact: true }).click();
  await expect(page.getByText("无数据").first()).toBeVisible();

  await editor.click();
  await editor.press("Control+A");
  await editor.pressSequentially("*");
  await page.getByRole("button", { name: "查询", exact: true }).click();
  await expect(list).toBeVisible();
  await expect(list.getByRole("listitem").first()).toHaveAttribute("data-virtual-index", "0");
});

test("日志 JSON 视图：展开高行后滚回行顶收起不出现视口白屏", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=json&limit=500");

  const list = page.locator('section[aria-label="JSON Lines"] [role="list"]');
  await expect(list).toBeVisible();
  await expect(list).toHaveAttribute("data-virtualized", "true");

  // 滚到中间第 150 行附近并展开该行
  const targetIndex = 150;
  await list.evaluate((el, idx) => {
    el.scrollTop = idx * 24;
    el.dispatchEvent(new Event("scroll"));
  }, targetIndex);

  const targetRow = list.locator(`[role="listitem"][data-virtual-index="${targetIndex}"]`);
  await expect(targetRow).toBeVisible();
  await targetRow.getByRole("button", { name: "展开日志行" }).click();
  await expect(targetRow.getByRole("button", { name: "收起日志行" })).toHaveAttribute(
    "aria-expanded",
    "true",
  );

  // 模拟超大 JSON 载荷（~2,246px 高）触发 ResizeObserver 更新行高
  await targetRow.locator("pre").evaluate((pre) => {
    pre.style.minHeight = "2246px";
  });
  await expect
    .poll(() => targetRow.evaluate((el) => el.getBoundingClientRect().height))
    .toBeGreaterThan(2_200);

  // 在高行内部向下滚动至行底，再滚回该行顶部
  const rowTop = await list.evaluate((container, idx) => {
    const row = container.querySelector(`[role="listitem"][data-virtual-index="${idx}"]`);
    if (!row) return -1;
    const top =
      row.getBoundingClientRect().top -
      container.getBoundingClientRect().top +
      container.scrollTop;
    container.scrollTop = top + 1_600;
    container.dispatchEvent(new Event("scroll"));
    return top;
  }, targetIndex);
  expect(rowTop).toBeGreaterThan(0);

  await page.waitForTimeout(80);

  await list.evaluate((container, top) => {
    container.scrollTop = top;
    container.dispatchEvent(new Event("scroll"));
  }, rowTop);
  await page.waitForTimeout(80);

  // 点击收起高行：视口内必须保留可见日志行且当前行仍在视口内（绝不白屏）
  await targetRow.getByRole("button", { name: "收起日志行" }).click();
  await expect(targetRow.getByRole("button", { name: "展开日志行" })).toHaveAttribute(
    "aria-expanded",
    "false",
  );

  await expect
    .poll(() =>
      list.evaluate((container) => {
        const cRect = container.getBoundingClientRect();
        const items = Array.from(container.querySelectorAll('[role="listitem"]'));
        return items.filter((el) => {
          const r = el.getBoundingClientRect();
          return r.bottom > cRect.top && r.top < cRect.bottom;
        }).length;
      }),
    )
    .toBeGreaterThan(0);

  const targetInViewport = await list.evaluate((container, idx) => {
    const cRect = container.getBoundingClientRect();
    const row = container.querySelector(`[role="listitem"][data-virtual-index="${idx}"]`);
    if (!row) return false;
    const r = row.getBoundingClientRect();
    return r.bottom > cRect.top && r.top < cRect.bottom;
  }, targetIndex);
  expect(targetInViewport).toBe(true);
});

test("日志 JSON 视图：展开视口上方行保持阅读位置且 20px 字号向上滚轮不畸变", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=json&limit=1000");

  const list = page.locator('section[aria-label="JSON Lines"] [role="list"]');
  await expect(list).toBeVisible();
  await expect(list).toHaveAttribute("data-virtualized", "true");
  expect(await list.evaluate((el) => getComputedStyle(el).overflowAnchor)).not.toBe("none");
  await list.scrollIntoViewIfNeeded();

  // Focus row 8's expand button, wheel down 300px so row 8 is above the viewport, then expand it.
  const row8Btn = list.locator('[data-virtual-index="8"] button[aria-expanded]');
  await row8Btn.focus();
  const box = await list.boundingBox();
  expect(box).not.toBeNull();
  await page.mouse.move(box!.x + box!.width / 2, box!.y + box!.height / 2);
  await page.mouse.wheel(0, 300);
  await waitForScrollSettle(list);

  const before = await list.evaluate((el) => {
    const cRect = el.getBoundingClientRect();
    for (const item of el.querySelectorAll('[role="listitem"]')) {
      const r = item.getBoundingClientRect();
      if (r.bottom > cRect.top + 0.5 && r.top < cRect.bottom) {
        return { idx: Number(item.getAttribute("data-virtual-index")), y: r.top - cRect.top };
      }
    }
    return null;
  });
  expect(before).not.toBeNull();
  expect(before!.idx).toBeGreaterThan(8);

  await page.keyboard.press("Enter");
  await expect(list.locator('[data-virtual-index="8"] button[aria-expanded="true"]')).toBeVisible();

  const afterY = await list.evaluate((el, idx) => {
    const cRect = el.getBoundingClientRect();
    const item = el.querySelector(`[data-virtual-index="${idx}"]`);
    return item ? item.getBoundingClientRect().top - cRect.top : null;
  }, before!.idx);
  expect(afterY).not.toBeNull();
  expect(Math.abs(afterY! - before!.y)).toBeLessThanOrEqual(2);

  // At 20px root font size, 25 wheel-up steps of -100px must move smoothly without double-anchoring distortion.
  await page.evaluate(() => {
    document.documentElement.style.fontSize = "20px";
  });
  await list.evaluate((el) => {
    el.scrollTop = 10_000;
    el.dispatchEvent(new Event("scroll"));
  });
  await waitForScrollSettle(list);

  const updatedBox = await list.boundingBox();
  expect(updatedBox).not.toBeNull();
  await page.mouse.move(updatedBox!.x + updatedBox!.width / 2, updatedBox!.y + updatedBox!.height / 2);

  let badSteps = 0;
  for (let s = 0; s < 25; s++) {
    const topBefore = await list.evaluate((el) => el.scrollTop);
    await page.mouse.wheel(0, -100);
    const settled = await waitForScrollSettle(list);
    const delta = settled.scrollTop - topBefore;
    if (delta > -70 || delta < -130) badSteps += 1;
  }
  expect(badSteps).toBe(0);
});

test("问题：打开 Issue 并检查堆栈与关联入口", async ({ page }) => {
  await openFeature(page, "/issues");

  const issue = page.locator("main ul li button").first();
  await expect(issue).toBeVisible();
  await issue.click();
  await expect(page).toHaveURL(/\/issues\/[^/?]+/);
  await expect(page.getByText("堆栈跟踪", { exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "原始 JSON" })).toBeVisible();
});

test("问题：首次生成分析遇到客户端错误时提示失败并允许重试", async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem("lo-mock-ai-settings", JSON.stringify({ enabled: true, provider: "ollama", model: "demo" }));
  });
  await openFeature(page, "/issues");
  await page.locator("main ul li button").first().click();
  const generate = page.getByRole("button", { name: "AI 分析", exact: true });
  await expect(generate).toBeEnabled();
  await page.evaluate(() => {
    crypto.randomUUID = () => { throw new TypeError("private client detail"); };
  });
  await generate.click();
  await expect(page.getByText("生成分析失败", { exact: true })).toBeVisible();
  await expect(generate).toBeEnabled();
});

test("问题：异步生成 AI 分析，刷新时保留现有结论", async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem("lo-mock-ai-settings", JSON.stringify({ enabled: true, provider: "ollama", model: "demo" }));
  });
  await openFeature(page, "/issues");
  await page.locator("main ul li button").first().click();
  await page.getByRole("button", { name: "AI 分析", exact: true }).click();
  await expect(page.getByText("正在分析…", { exact: true })).toBeVisible();
  const summary = page.getByText("概述", { exact: true }).locator("..").locator("p");
  await expect(summary).toBeVisible();
  const previous = await summary.innerText();
  const refresh = page.getByRole("button", { name: "刷新", exact: true });
  await refresh.click();
  await expect(page.getByText("正在分析…", { exact: true })).toBeVisible();
  await expect(refresh).toBeDisabled();
  await expect(summary).toHaveText(previous);
  await expect(refresh).toBeEnabled();
  await expect(summary).toBeVisible();
  await page.evaluate(() => {
    crypto.randomUUID = () => { throw new TypeError("private client detail"); };
  });
  await refresh.click();
  await expect(page.getByRole("alert").filter({ hasText: "生成分析失败" })).toBeVisible();
  await expect(summary).toHaveText(previous);
});

async function generateIssueAnalysis(page: Page, scenario: string) {
  await page.addInitScript((value) => {
    localStorage.setItem("lo-mock-ai-settings", JSON.stringify({ enabled: true, provider: "deepseek", model: "deepseek-chat" }));
    localStorage.setItem("lo-mock-issue-ai-scenario", value);
  }, scenario);
  await openFeature(page, "/issues");
  await page.locator("main ul li button").first().click();
  await page.getByRole("button", { name: "AI 分析", exact: true }).click();
}

test("问题：按需查看已发布分析的思考、用量、调用记录与上下文", async ({ page }) => {
  await generateIssueAnalysis(page, "");
  const diagnostics = page.getByRole("button", { name: "分析诊断" });
  await expect(diagnostics).toHaveAttribute("aria-expanded", "false");
  await expect(page.getByRole("tablist", { includeHidden: true })).toHaveCount(0);
  await diagnostics.click();
  const attempts = page.getByRole("tabpanel", { name: "尝试与诊断" });
  await expect(attempts).toContainText("deepseek-chat");
  await expect(attempts).toContainText("openai_compatible");
  await expect(attempts).toContainText("reasoning_effort");
  await expect(attempts).toContainText("high");
  await expect(attempts.getByText("缓存创建").locator("..").locator("dd")).toHaveText("—");
  await expect(attempts.getByText("缓存读取").locator("..").locator("dd")).toHaveText("0");
  await expect(attempts).not.toContainText(/\$|claim_epoch|claim_owner/);
  const reasoning = attempts.getByText(/The renderRow stack frame/);
  await expect(reasoning).toBeHidden();
  await attempts.getByText("思考过程", { exact: true }).click();
  await expect(reasoning).toBeVisible();
  await attempts.getByText("原始用量").click();
  await expect(attempts).toContainText('{ "prompt_tokens": 128, "completion_tokens": 64 }');
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await attempts.getByRole("button", { name: "查看调用记录" }).click();
  const sheet = page.getByRole("dialog");
  await expect(sheet).toContainText("You are an SRE investigating application errors");
  await expect(sheet).toContainText("CheckoutForm.tsx: renderRow failed to read map");
  await expect(sheet).toContainText("https://api.deepseek.com");
  await expect(sheet).toContainText("max_output_tokens");
  await page.keyboard.press("Escape");
  await expect(sheet).toHaveCount(0);
  await expect(attempts.getByRole("button", { name: "查看调用记录" })).toBeFocused();
  await page.getByRole("tab", { name: "上下文与省略清单" }).click();
  const context = page.getByRole("tabpanel", { name: "上下文与省略清单" });
  await expect(context.getByRole("table")).toContainText("older_occurrences");
  await expect(context.getByRole("table")).toContainText("budget_exhausted");
  await expect(context.getByRole("table")).toContainText("trace_and_logs");
  await expect(context).toContainText("nul_bytes_removed");
  await context.getByText("上下文原文").click();
  await expect(context.getByText(/<untrusted_telemetry>/)).toBeVisible();
});

test("问题：排队等待 Agent 时上下文尚不可用", async ({ page }) => {
  await generateIssueAnalysis(page, "waiting_for_agent");
  await expect(page.getByText("等待 Agent（最近 90 秒未收到 Agent 心跳）")).toBeVisible();
  await page.getByRole("button", { name: "本次运行诊断" }).click();
  await page.getByRole("tab", { name: "上下文与省略清单" }).click();
  await expect(page.getByText("上下文快照尚未生成或已过期")).toBeVisible();
});

test("问题：Agent 不可用时显示 24 小时取消原因", async ({ page }) => {
  await generateIssueAnalysis(page, "agent_unavailable");
  await expect(page.getByText("24 小时内未被执行（没有可用 Agent 或排队过长）", { exact: true })).toBeVisible();
});

test("问题：接管重试失败后保留已发布结论，两次运行可分别诊断", async ({ page }) => {
  await generateIssueAnalysis(page, "failed_refresh");
  const summary = page.getByText("概述", { exact: true }).locator("..").locator("p");
  const previous = await summary.innerText();
  await page.getByRole("button", { name: "刷新", exact: true }).click();
  await expect(page.getByText("输出不符合分析格式", { exact: true })).toBeVisible();
  await expect(summary).toHaveText(previous);
  await page.getByRole("button", { name: "本次运行诊断" }).click();
  await expect(page.getByText("租约丢失（已接管）")).toBeVisible();
  await expect(page.getByText("下次重试")).toBeVisible();
  await expect(page.getByText("Missing summary")).toBeVisible();
  await page.getByRole("button", { name: "分析诊断" }).click();
  await expect(page.getByText("思考过程")).toBeVisible();
  await expect(summary).toHaveText(previous);
});

test("回放：筛选错误会话并加载播放器与时间轴标记", async ({ page }) => {
  await openFeature(page, "/replays");

  await page.getByLabel("仅含错误").click();
  await expect(page.getByText(/\d+ 个会话/)).toBeVisible();
  await page.locator('main [role="button"][tabindex="0"]').first().click();
  await expect(page).toHaveURL(/\/replays\/[^/?]+/);
  await expect(page.locator("main")).toContainText(/会话 ID:sess_/);
  await expect(page.getByText("时间轴标记", { exact: true })).toBeVisible();
});

test("性能：展示 Web Vitals 并切换后端端点统计", async ({ page }) => {
  await openFeature(page, "/performance");

  await expect(page.getByRole("button", { name: /最大内容绘制/ })).toBeVisible();
  await expect(page.getByText("按页面聚合", { exact: true })).toBeVisible();

  await page.getByRole("tab", { name: "后端接口" }).click();
  await expect(page.getByRole("columnheader", { name: "P95" })).toBeVisible();
  await expect(page.getByText("req/s").first()).toBeVisible();
  await expect(page.getByText("未匹配路由", { exact: true })).toBeVisible();
});

test("性能到链路：未匹配路由跳转、重复检索、后退与刷新保持单层 JSON tags 且提示可访问", async ({ page }) => {
  await openFeature(page, "/performance");

  await page.getByRole("tab", { name: "后端接口" }).click();
  const unmatchedRow = page.getByRole("link", { name: /未匹配路由.*api-gateway|api-gateway.*未匹配路由/ });
  await expect(unmatchedRow).toBeVisible();

  // HelpTip button exposes accessible explanation (including Express pre-init mount cause) without title-only span.
  const helpButton = unmatchedRow.getByRole("button", { name: /Express/ });
  await expect(helpButton).toBeVisible();
  await expect(unmatchedRow.locator("[title]")).toHaveCount(0);

  await unmatchedRow.click();
  await expect(page).toHaveURL(/\/traces\?/);
  const tagsInput = page.locator("#trace-tags");
  await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
  await expect(tagsInput).toHaveAttribute(
    "placeholder",
    '例如：{"error":"true","http.response.status_code":"500"}',
  );
  await expect(page.getByText(/\d+ 条链路/)).toBeVisible();

  // Re-submitting search must keep tags unchanged (not double-encoded) and succeed.
  const searchButton = page.getByRole("button", { name: "检索" });
  await searchButton.click();
  await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
  await expect(page.getByText(/\d+ 条链路/)).toBeVisible();

  // Second search press still preserves exact JSON string.
  await searchButton.click();
  await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
  await expect(page.getByText(/\d+ 条链路/)).toBeVisible();

  // Browser Back and reload both preserve the exact JSON tags string.
  await page.goBack();
  await expect(page).toHaveURL(/\/traces\?/);
  await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
  await expect(page.getByText(/\d+ 条链路/)).toBeVisible();

  await page.reload();
  await expect(tagsInput).toHaveValue('{"span.kind":"server"}');
  await expect(page.getByText(/\d+ 条链路/)).toBeVisible();
});

test("持续剖析：渲染火焰图、搜索函数并打开剖析记录", async ({ page }) => {
  await openFeature(page, "/profiling");

  await expect(page.getByText(/样本合计 \d+/)).toBeVisible();
  await page.getByPlaceholder("搜索函数名…").fill("collectFlameSamples");
  await expect(page.getByText("1 处匹配")).toBeVisible();

  await page.getByRole("button", { name: "剖析记录" }).click();
  await expect(page.getByRole("dialog").getByRole("heading", { name: "剖析记录" })).toBeVisible();
  await expect(page.getByRole("link", { name: "下载" }).first()).toBeVisible();
});

test("日志：刷新控件显示间隔并可切换", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=table");

  const refresh = page.getByRole("button", { name: "立即刷新" });
  await expect(refresh).toContainText("刷新");

  const interval = page.getByRole("button", { name: "自动刷新" });
  await expect(interval).toContainText("关");

  await interval.click();
  await expect(page.getByRole("menuitem")).toHaveText([
    "关",
    "15s",
    "30s",
    "1m",
    "5m",
    "15m",
    "30m",
  ]);
  await page.getByRole("menuitem", { name: "15s" }).click();
  await expect(interval).toContainText("15s");
  await expect(page).toHaveURL(/[?&]refresh=15/);
});

test("告警规则：表达式按信号使用 PromQL / LogsQL 代码编辑器", async ({ page }) => {
  await openFeature(page, "/alerts/rules");
  await page.getByRole("button", { name: "新建规则" }).click();
  const dialog = page.getByRole("dialog");
  const promql = dialog.getByLabel("PromQL 表达式");
  await expect(promql).toBeVisible();
  await expect(dialog.locator(".cm-editor")).toHaveCount(1);
  await promql.click();
  await promql.pressSequentially("up == 0");
  await expect(promql).toContainText("up == 0");

  await dialog.getByRole("combobox").filter({ hasText: "指标" }).click();
  await page.getByRole("option", { name: "日志" }).click();
  await expect(dialog.getByLabel("LogsQL 表达式")).toBeVisible();
  await expect(dialog.locator(".cm-editor")).toHaveCount(1);
});

test("告警规则：评估间隔留空用信号默认值，越界值本地拦截", async ({ page }) => {
  await openFeature(page, "/alerts/rules");
  await expect(page.getByRole("columnheader", { name: "间隔" })).toBeVisible();
  await page.getByRole("button", { name: "新建规则" }).click();
  const dialog = page.getByRole("dialog");
  const interval = dialog.getByLabel("评估间隔");
  await expect(interval).toHaveAttribute("placeholder", "默认 5s");

  await dialog.getByRole("combobox").filter({ hasText: "指标" }).click();
  await page.getByRole("option", { name: "日志" }).click();
  await expect(interval).toHaveAttribute("placeholder", "默认 1m");

  await dialog.getByLabel("规则名称").fill("ErrorLogs");
  const logsql = dialog.getByLabel("LogsQL 表达式");
  await logsql.click();
  await logsql.pressSequentially("error | stats count() as n | filter n:>0");
  await interval.fill("10s");
  await dialog.getByRole("button", { name: "创建" }).click();
  await expect(dialog.getByRole("alert")).toHaveText("评估间隔须在 30s–1h 之间，且为 5s 的整数倍");
  await interval.fill("60");
  await dialog.getByRole("button", { name: "创建" }).click();
  await expect(dialog.getByRole("alert")).toHaveText("评估间隔格式无效，例如 30s、1m");
});

test("日志筛选：双栏弹层支持字段搜索、排序、包含/排除、任意非空与清空", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=table&hide_chart=1");
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  await expect(page.getByRole("button", { name: "流字段" })).toHaveCount(0);
  await expect(page.locator('aside[aria-label="流字段"]')).toHaveCount(0);

  const trigger = page.getByRole("button", { name: /^筛选/ });
  await expect(trigger).toBeVisible();
  await trigger.click();

  const popover = page.getByRole("dialog", { name: "筛选" });
  await expect(popover).toBeVisible();
  await expect(popover.getByRole("option", { name: /^app\b/ })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  await expect(popover.getByRole("button", { name: "包含 api-gateway" })).toBeVisible();

  await popover.getByLabel("搜索字段").fill("env");
  await expect(popover.getByRole("option", { name: /^env\b/ })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  const envValues = popover.getByRole("list", { name: "字段 env 的可选值" });
  await expect(envValues.getByRole("listitem").first()).toContainText("prod");

  await popover.getByRole("button", { name: "按命中数升序" }).click();
  await expect(envValues.getByRole("listitem").first()).toContainText("staging");
  await popover.getByRole("option", { name: /^env\b/ }).click();
  await popover.getByRole("button", { name: "清除字段搜索" }).click();
  await expect(popover.getByRole("option", { name: /^env\b/ })).toHaveAttribute(
    "aria-selected",
    "true",
  );

  const activeFilters = page.getByLabel("当前附加过滤条件");
  const anyButton = popover.getByRole("button", { name: "任意", exact: true });
  await anyButton.click();
  await expect(anyButton).toHaveAttribute("aria-pressed", "true");
  await expect(activeFilters).toContainText('{env!=""}');
  await expect(trigger).toContainText("1");

  await popover.getByRole("option", { name: /^app\b/ }).click();
  await popover.getByRole("button", { name: "包含 api-gateway" }).click();
  await popover.getByRole("button", { name: "排除 worker" }).click();
  await expect(popover.getByRole("button", { name: "包含 api-gateway" })).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  await expect(popover.getByRole("button", { name: "排除 worker" })).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  await expect(activeFilters).toContainText('{app="api-gateway"}');
  await expect(activeFilters).toContainText('{app!="worker"}');
  await expect(trigger).toContainText("3");

  await popover.getByRole("option", { name: /^env\b/ }).click();
  await popover.getByRole("button", { name: "清除字段 env 的过滤条件" }).click();
  await expect(activeFilters).not.toContainText('{env!=""}');
  await expect(trigger).toContainText("2");

  await popover.getByRole("button", { name: "清空过滤条件" }).click();
  await expect(activeFilters).toHaveCount(0);
  await expect(trigger).toHaveText("筛选");

  await page.keyboard.press("Escape");
  await expect(popover).toHaveCount(0);

  await trigger.click();
  await expect(popover).toBeVisible();
  await page.locator("main").click({ position: { x: 10, y: 10 } });
  await expect(popover).toHaveCount(0);
});

test("日志筛选：移动端 390px 视口双栏弹层无横向溢出", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await openFeature(page, "/logs?q=*&run=1&view=table&hide_chart=1");
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  const trigger = page.getByRole("button", { name: /^筛选/ });
  await trigger.click();

  const popover = page.getByRole("dialog", { name: "筛选" });
  await expect(popover).toBeVisible();
  await expect(popover.getByRole("option", { name: /^app\b/ })).toBeVisible();
  await expect(popover.getByRole("button", { name: "包含 api-gateway" })).toBeVisible();

  const layout = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }));
  expect(layout.scrollWidth).toBeLessThanOrEqual(layout.innerWidth);

  const box = await popover.boundingBox();
  expect(box).not.toBeNull();
  expect(box!.x).toBeGreaterThanOrEqual(0);
  expect(box!.x + box!.width).toBeLessThanOrEqual(390);

  await popover.getByRole("button", { name: "关闭筛选" }).click();
  await expect(popover).toHaveCount(0);
});

test("日志筛选：字段列表支持独立无障碍名称与键盘导航", async ({ page }) => {
  await openFeature(page, "/logs?q=*&run=1&view=table&hide_chart=1");
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  await page.getByRole("button", { name: /^筛选/ }).click();
  const popover = page.getByRole("dialog", { name: "筛选" });
  await expect(popover).toBeVisible();

  const fieldListbox = popover.getByRole("listbox", { name: "筛选字段" });
  await expect(fieldListbox).toBeVisible();

  const appOption = fieldListbox.getByRole("option", { name: /^app\b/ });
  const envOption = fieldListbox.getByRole("option", { name: /^env\b/ });
  const podOption = fieldListbox.getByRole("option", { name: /^pod\b/ });

  const searchInput = popover.getByLabel("搜索字段");
  await searchInput.focus();
  await searchInput.press("ArrowDown");
  await expect(appOption).toBeFocused();
  await expect(appOption).toHaveAttribute("aria-selected", "true");
  await expect(popover.getByRole("list", { name: "字段 app 的可选值" })).toBeVisible();

  await appOption.press("ArrowDown");
  await expect(envOption).toBeFocused();
  await expect(envOption).toHaveAttribute("aria-selected", "true");
  await expect(popover.getByRole("list", { name: "字段 env 的可选值" })).toBeVisible();

  await envOption.press("End");
  await expect(podOption).toBeFocused();
  await expect(podOption).toHaveAttribute("aria-selected", "true");
  await expect(popover.getByRole("list", { name: "字段 pod 的可选值" })).toBeVisible();

  await podOption.press("ArrowDown");
  await expect(podOption).toBeFocused();
  await expect(podOption).toHaveAttribute("aria-selected", "true");

  await podOption.press("ArrowUp");
  await expect(envOption).toBeFocused();
  await expect(envOption).toHaveAttribute("aria-selected", "true");

  await envOption.press("Home");
  await expect(appOption).toBeFocused();
  await expect(appOption).toHaveAttribute("aria-selected", "true");

  await appOption.press("ArrowUp");
  await expect(appOption).toBeFocused();
  await expect(appOption).toHaveAttribute("aria-selected", "true");

  await appOption.press("ArrowDown");
  await expect(envOption).toHaveAttribute("aria-selected", "true");
  await searchInput.focus();
  await searchInput.press("ArrowDown");
  await expect(envOption).toBeFocused();

  await popover.getByRole("button", { name: "包含 prod" }).click();
  await expect(page.getByLabel("当前附加过滤条件")).toContainText('{env="prod"}');
});

test("日志筛选：字段列表与字段值加载失败后支持点击重试恢复", async ({ page }) => {
  await openFeature(
    page,
    "/logs?q=__stream_fields_error_once%20__field_values_error_once&run=1&view=table&hide_chart=1",
  );
  await expect(page.getByRole("button", { name: "查看日志详情" }).first()).toBeVisible();

  await page.getByRole("button", { name: /^筛选/ }).click();
  const popover = page.getByRole("dialog", { name: "筛选" });
  await expect(popover).toBeVisible();

  const fieldsAlert = popover.getByRole("alert").filter({ hasText: "筛选字段加载失败" });
  await expect(fieldsAlert).toBeVisible();
  await fieldsAlert.getByRole("button", { name: "重试" }).click();

  await expect(fieldsAlert).toHaveCount(0);
  const fieldListbox = popover.getByRole("listbox", { name: "筛选字段" });
  await expect(fieldListbox.getByRole("option", { name: /^app\b/ })).toHaveAttribute(
    "aria-selected",
    "true",
  );

  const valuesAlert = popover.getByRole("alert").filter({ hasText: "字段值加载失败" });
  await expect(valuesAlert).toBeVisible();
  await valuesAlert.getByRole("button", { name: "重试" }).click();

  await expect(valuesAlert).toHaveCount(0);
  const includeApiGateway = popover.getByRole("button", { name: "包含 api-gateway" });
  await expect(includeApiGateway).toBeVisible();
  await includeApiGateway.click();
  await expect(page.getByLabel("当前附加过滤条件")).toContainText('{app="api-gateway"}');
});
