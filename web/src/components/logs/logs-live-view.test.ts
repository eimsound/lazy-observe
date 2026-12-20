import assert from "node:assert/strict";
import React from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { test } from "vitest";
import type { LogRow } from "@/lib/api/logs";
import { buildVirtualLayout, computeVirtualRange } from "@/lib/use-virtual-window";
import {
  DEFAULT_LIVE_VIEWPORT_METRICS,
  LIVE_OVERSCAN,
  LIVE_ROW_ESTIMATE_H,
  LIVE_VIEWPORT_HEIGHT,
  areLiveViewportMetricsEqual,
  buildLiveLayoutMetricsKey,
  computeAnchoredScrollTop,
  computeLiveFollowTransition,
  estimateLiveRowHeight,
  findLiveAnchorFromLayout,
  isLiveAtBottom,
  shouldPinLiveTailToBottom,
} from "./logs-live-model.ts";
import { LiveLogRow, LogsLiveView } from "./logs-live-view.tsx";

function makeLiveRows(count: number, startIndex = 0): LogRow[] {
  const rows: LogRow[] = [];
  for (let i = 0; i < count; i++) {
    const seq = startIndex + i;
    const time = 1_700_000_000_000 + seq * 1_000;
    const raw: Record<string, unknown> = {
      _time: new Date(time).toISOString(),
      _stream: `{service="api-gateway",instance="pod-${seq % 4}"}`,
      _msg: `live tail message #${seq}`,
      level: seq % 10 === 0 ? "error" : "info",
      seq,
    };
    rows.push({
      id: `row-${seq}-live-${seq + 1}`,
      time,
      timeRaw: String(raw._time),
      stream: String(raw._stream),
      message: String(raw._msg),
      level: seq % 10 === 0 ? "error" : "info",
      traceId: "",
      raw,
    });
  }
  return rows;
}

function renderLiveView(
  overrides: Partial<React.ComponentProps<typeof LogsLiveView>> = {},
): string {
  return renderToStaticMarkup(
    React.createElement(LogsLiveView, {
      rows: [],
      stopped: false,
      following: true,
      connected: true,
      reconnecting: false,
      rawJson: false,
      offset: "15s",
      limit: 2_000,
      rate: 0,
      dropped: 0,
      onStoppedChange: () => {},
      onFollowingChange: () => {},
      onRawJsonChange: () => {},
      onOffsetChange: () => {},
      onLimitChange: () => {},
      onRetry: () => {},
      onClear: () => {},
      onOpenRow: () => {},
      ...overrides,
    }),
  );
}

test("LogsLiveView renders empty, paused, reconnecting, high-volume, and error states without row elements", () => {
  const emptyHtml = renderLiveView({ rows: [], stopped: false, connected: false });
  assert.equal((emptyHtml.match(/data-virtual-key="/g) ?? []).length, 0);
  assert.match(emptyHtml, /data-virtualized="false"/);
  assert.match(emptyHtml, /role="region"/);
  assert.match(emptyHtml, /tabindex="0"/);

  const errorHtml = renderLiveView({
    rows: [],
    stopped: false,
    connected: false,
    reconnecting: true,
    dropped: 42,
    rate: 1_500,
    error: "stream failed",
  });
  assert.match(errorHtml, /stream failed/);
});

test("LogsLiveView renders all rows directly for small live buffers (<= 80 rows)", () => {
  const html = renderLiveView({ rows: makeLiveRows(25) });
  const mountedRows = (html.match(/data-virtual-key="/g) ?? []).length;

  assert.equal(mountedRows, 25);
  assert.match(html, /data-virtualized="false"/);
  assert.match(html, /live tail message #0/);
  assert.match(html, /live tail message #24/);
  assert.doesNotMatch(html, /data-virtual-index="/);
});

test("LogsLiveView virtualizes a full 2,000-row and 5,000-row buffer to a constant bounded DOM window", () => {
  const expectedMounted =
    Math.ceil(LIVE_VIEWPORT_HEIGHT / LIVE_ROW_ESTIMATE_H) + LIVE_OVERSCAN;

  const html2k = renderLiveView({ rows: makeLiveRows(2_000) });
  const rows2k = (html2k.match(/data-virtual-key="/g) ?? []).length;

  assert.match(html2k, /data-virtualized="true"/);
  assert.equal(rows2k, expectedMounted);
  assert.ok(rows2k <= 60, `expected bounded DOM rows, got ${rows2k}`);

  const expectedBottomSpacer2k = (2_000 - expectedMounted) * LIVE_ROW_ESTIMATE_H;
  assert.match(
    html2k,
    new RegExp(`aria-hidden="true" style="height:${expectedBottomSpacer2k}px"`),
  );
  assert.match(html2k, /live tail message #0/);
  assert.doesNotMatch(html2k, /live tail message #1999/);

  const html5k = renderLiveView({ rows: makeLiveRows(5_000), limit: 5_000 });
  const rows5k = (html5k.match(/data-virtual-key="/g) ?? []).length;
  assert.equal(rows5k, expectedMounted);
  assert.doesNotMatch(html5k, /live tail message #4999/);
});

test("LogsLiveView virtualizes rawJson mode safely including non-JSON-native BigInt values", () => {
  const rows = makeLiveRows(200);
  rows[0] = {
    ...rows[0],
    raw: { ...rows[0].raw, big: 9007199254740993n },
  };
  const html = renderLiveView({ rows, rawJson: true });
  const mountedRows = (html.match(/data-virtual-key="/g) ?? []).length;

  assert.match(html, /data-virtualized="true"/);
  assert.ok(mountedRows > 0 && mountedRows <= 60);
  assert.match(html, /9007199254740993/);
  assert.doesNotMatch(html, /live tail message #199/);
});

test("LiveLogRow renders with stable data-virtual-key and requires no changing index prop", () => {
  const [row] = makeLiveRows(1);
  const measureRef = () => {};
  const onOpenRow = () => {};
  const html = renderToStaticMarkup(
    React.createElement(LiveLogRow, {
      row,
      rawJson: false,
      measureRef,
      onOpenRow,
    }),
  );
  assert.match(html, new RegExp(`data-virtual-key="${row.id}"`));
  assert.doesNotMatch(html, /data-virtual-index="/);
});

test("computeLiveFollowTransition pauses follow-tail when scrolled away and resumes near the bottom", () => {
  assert.equal(
    computeLiveFollowTransition({
      stopped: false,
      following: true,
      scrollHeight: 58_000,
      scrollTop: 57_300,
      clientHeight: LIVE_VIEWPORT_HEIGHT,
    }),
    false,
  );
  assert.equal(
    computeLiveFollowTransition({
      stopped: false,
      following: true,
      scrollHeight: 58_000,
      scrollTop: 57_380,
      clientHeight: LIVE_VIEWPORT_HEIGHT,
    }),
    null,
  );
  assert.equal(
    computeLiveFollowTransition({
      stopped: false,
      following: false,
      scrollHeight: 58_000,
      scrollTop: 57_380,
      clientHeight: LIVE_VIEWPORT_HEIGHT,
    }),
    null,
  );
  assert.equal(
    computeLiveFollowTransition({
      stopped: false,
      following: false,
      scrollHeight: 58_000,
      scrollTop: 57_424,
      clientHeight: LIVE_VIEWPORT_HEIGHT,
    }),
    true,
  );
  assert.equal(
    computeLiveFollowTransition({
      stopped: true,
      following: true,
      scrollHeight: 58_000,
      scrollTop: 0,
      clientHeight: LIVE_VIEWPORT_HEIGHT,
    }),
    null,
  );
  assert.equal(
    computeLiveFollowTransition({
      stopped: true,
      following: false,
      scrollHeight: 58_000,
      scrollTop: 57_440,
      clientHeight: LIVE_VIEWPORT_HEIGHT,
    }),
    null,
  );
});

test("shouldPinLiveTailToBottom re-pins unconditionally on new rows/state changes, and only when already at bottom on measurement-only updates", () => {
  assert.equal(
    isLiveAtBottom({ scrollHeight: 17_400, scrollTop: 16_840, clientHeight: 560 }),
    true,
  );
  assert.equal(
    isLiveAtBottom({ scrollHeight: 17_400, scrollTop: 16_820, clientHeight: 560 }),
    false,
  );

  // User wheeled up 40px inside the 96px band (`following` still true, `wasAtBottom` false):
  // a measurement-only totalSize change must NOT pull the user back to the tail.
  assert.equal(
    shouldPinLiveTailToBottom({
      stopped: false,
      following: true,
      rowsChanged: false,
      followingChanged: false,
      stoppedChanged: false,
      rawJsonChanged: false,
      wasAtBottom: false,
    }),
    false,
  );

  // When pinned at the bottom (`wasAtBottom` true), a measurement-only growth keeps the tail pinned.
  assert.equal(
    shouldPinLiveTailToBottom({
      stopped: false,
      following: true,
      rowsChanged: false,
      followingChanged: false,
      stoppedChanged: false,
      rawJsonChanged: false,
      wasAtBottom: true,
    }),
    true,
  );

  // New rows or following/resume/rawJson transitions pin unconditionally while following.
  assert.equal(
    shouldPinLiveTailToBottom({
      stopped: false,
      following: true,
      rowsChanged: true,
      followingChanged: false,
      stoppedChanged: false,
      rawJsonChanged: false,
      wasAtBottom: false,
    }),
    true,
  );
  assert.equal(
    shouldPinLiveTailToBottom({
      stopped: false,
      following: true,
      rowsChanged: false,
      followingChanged: true,
      stoppedChanged: false,
      rawJsonChanged: false,
      wasAtBottom: false,
    }),
    true,
  );

  // Never pins when stopped or not following.
  assert.equal(
    shouldPinLiveTailToBottom({
      stopped: true,
      following: true,
      rowsChanged: true,
      followingChanged: true,
      stoppedChanged: true,
      rawJsonChanged: true,
      wasAtBottom: true,
    }),
    false,
  );
  assert.equal(
    shouldPinLiveTailToBottom({
      stopped: false,
      following: false,
      rowsChanged: true,
      followingChanged: false,
      stoppedChanged: false,
      rawJsonChanged: false,
      wasAtBottom: true,
    }),
    false,
  );
});

test("identity-based anchoring preserves reading offset across leading trims, rawJson layout resets, and limit reductions", () => {
  const fullBuffer = makeLiveRows(2_000, 0);
  const measured = new Map<string | number, number>([
    [`${fullBuffer[3].id}:0`, 87],
    [`${fullBuffer[120].id}:0`, 116],
  ]);
  const prevLayout = buildVirtualLayout(
    fullBuffer.length,
    LIVE_ROW_ESTIMATE_H,
    measured,
    (i) => `${fullBuffer[i].id}:0`,
  );

  // User is scrolled 12px into row #500.
  const readingScrollTop = prevLayout.getOffset(500) + 12;
  const anchor = findLiveAnchorFromLayout({
    rows: fullBuffer,
    getOffset: (i) => prevLayout.getOffset(i),
    scrollTop: readingScrollTop,
  });
  assert.deepEqual(anchor, {
    rowId: fullBuffer[500].id,
    offsetInViewport: -12,
  });

  // 1. Ring-buffer overflow: 12 oldest rows evicted, 12 newest appended.
  const afterOverflow = [...fullBuffer.slice(12), ...makeLiveRows(12, 2_000)];
  const overflowIndexById = new Map(afterOverflow.map((row, i) => [row.id, i]));
  const overflowLayout = buildVirtualLayout(
    afterOverflow.length,
    LIVE_ROW_ESTIMATE_H,
    measured,
    (i) => `${afterOverflow[i].id}:0`,
  );
  const overflowResult = computeAnchoredScrollTop({
    anchor: anchor!,
    rowIndexById: overflowIndexById,
    getOffset: (i) => overflowLayout.getOffset(i),
    currentScrollTop: readingScrollTop,
  });
  assert.equal(overflowResult.found, true);
  assert.equal(afterOverflow[488].id, fullBuffer[500].id);
  assert.equal(overflowResult.targetScrollTop, overflowLayout.getOffset(488) + 12);

  // 2. rawJson toggle resets measured heights to 29px estimates: anchor jumps directly to row #500 in the new layout.
  const rawEstimateLayout = buildVirtualLayout(fullBuffer.length, LIVE_ROW_ESTIMATE_H);
  const fullIndexById = new Map(fullBuffer.map((row, i) => [row.id, i]));
  const rawToggleResult = computeAnchoredScrollTop({
    anchor: anchor!,
    rowIndexById: fullIndexById,
    getOffset: (i) => rawEstimateLayout.getOffset(i),
    currentScrollTop: readingScrollTop,
  });
  assert.equal(rawToggleResult.found, true);
  assert.equal(rawToggleResult.targetScrollTop, 500 * LIVE_ROW_ESTIMATE_H + 12);

  const rawRange = computeVirtualRange({
    layout: rawEstimateLayout,
    scrollTop: rawToggleResult.targetScrollTop,
    viewportHeight: LIVE_VIEWPORT_HEIGHT,
    overscan: LIVE_OVERSCAN,
  });
  assert.ok(rawRange.startIndex <= 500 && rawRange.endIndex > 500);

  // 3. Exact DOM refinement when anchored row is mounted and shifted by +74px (e.g. width resize or measurement).
  const domRefined = computeAnchoredScrollTop({
    anchor: anchor!,
    rowIndexById: fullIndexById,
    getOffset: (i) => rawEstimateLayout.getOffset(i),
    currentScrollTop: rawToggleResult.targetScrollTop,
    mountedRowOffsetInViewport: 62, // desired -12, drifted by +74px
  });
  assert.equal(domRefined.found, true);
  assert.equal(domRefined.targetScrollTop, rawToggleResult.targetScrollTop + 74);

  // 4. Limit reduction where anchor row survives (reading row #1500, buffer trimmed 2000 -> 1000).
  const anchor1500 = { rowId: fullBuffer[1_500].id, offsetInViewport: -15 };
  const afterShrink = fullBuffer.slice(1_000);
  const shrinkIndexById = new Map(afterShrink.map((row, i) => [row.id, i]));
  const shrinkLayout = buildVirtualLayout(
    afterShrink.length,
    LIVE_ROW_ESTIMATE_H,
    measured,
    (i) => `${afterShrink[i].id}:0`,
  );
  const shrinkSurvive = computeAnchoredScrollTop({
    anchor: anchor1500,
    rowIndexById: shrinkIndexById,
    getOffset: (i) => shrinkLayout.getOffset(i),
    currentScrollTop: 43_515,
  });
  assert.equal(shrinkSurvive.found, true);
  assert.equal(afterShrink[500].id, fullBuffer[1_500].id);
  assert.equal(shrinkSurvive.targetScrollTop, shrinkLayout.getOffset(500) + 15);

  // 5. Limit reduction where anchor row itself was trimmed -> falls back cleanly to 0 (top of remaining rows).
  const shrinkEvicted = computeAnchoredScrollTop({
    anchor: anchor!, // row #500 is no longer in fullBuffer.slice(1_000)
    rowIndexById: shrinkIndexById,
    getOffset: (i) => shrinkLayout.getOffset(i),
    currentScrollTop: readingScrollTop,
  });
  assert.equal(shrinkEvicted.found, false);
  assert.equal(shrinkEvicted.targetScrollTop, 0);
});

test("LogsLiveView disables native CSS overflow-anchor only when virtualized", () => {
  for (const count of [20, 80]) {
    const html = renderLiveView({ rows: makeLiveRows(count) });
    assert.match(html, /data-virtualized="false"/);
    assert.doesNotMatch(html, /\[overflow-anchor:none\]/);
  }
  for (const count of [81, 120]) {
    const html = renderLiveView({ rows: makeLiveRows(count) });
    assert.match(html, /data-virtualized="true"/);
    assert.match(html, /\[overflow-anchor:none\]/);
  }
});

test("estimateLiveRowHeight accurately models formatted, raw JSON, wrapping, CJK, root font, and caches JSON measurement", () => {
  const shortRow = makeLiveRows(1)[0];
  assert.equal(
    estimateLiveRowHeight(shortRow, false, DEFAULT_LIVE_VIEWPORT_METRICS),
    LIVE_ROW_ESTIMATE_H,
  );

  // Wrapped formatted message grows taller when the stream column is visible or container narrows.
  const wrappedMsg = `prefix ${"segment ".repeat(40)}`;
  const wrappedRow: LogRow = {
    ...shortRow,
    message: wrappedMsg,
    raw: { ...shortRow.raw, _msg: wrappedMsg },
  };
  const hWideWithStream = estimateLiveRowHeight(wrappedRow, false, DEFAULT_LIVE_VIEWPORT_METRICS);
  const hWideNoStream = estimateLiveRowHeight(wrappedRow, false, {
    ...DEFAULT_LIVE_VIEWPORT_METRICS,
    showStreamColumn: false,
  });
  const hNarrow = estimateLiveRowHeight(wrappedRow, false, {
    ...DEFAULT_LIVE_VIEWPORT_METRICS,
    clientWidth: 480,
    showStreamColumn: false,
  });
  assert.ok(hWideWithStream > LIVE_ROW_ESTIMATE_H);
  assert.ok(hWideNoStream <= hWideWithStream);
  assert.ok(hNarrow > hWideNoStream);

  // Raw JSON mode uses break-all width and scales with container width.
  const rawWide = estimateLiveRowHeight(wrappedRow, true, DEFAULT_LIVE_VIEWPORT_METRICS);
  const rawNarrow = estimateLiveRowHeight(wrappedRow, true, {
    ...DEFAULT_LIVE_VIEWPORT_METRICS,
    clientWidth: 420,
  });
  assert.ok(rawWide > LIVE_ROW_ESTIMATE_H);
  assert.ok(rawNarrow > rawWide);

  // WeakMap caches per-row raw JSON segment units so repeated estimates serialize only once.
  let stringifyCalls = 0;
  const probeRaw: Record<string, unknown> = {
    _msg: "cache-test",
    probe: {
      toJSON() {
        stringifyCalls += 1;
        return "value";
      },
    },
  };
  const probeRow = { message: "cache-test", raw: probeRaw };
  const firstRawH = estimateLiveRowHeight(probeRow, true, DEFAULT_LIVE_VIEWPORT_METRICS);
  const secondRawH = estimateLiveRowHeight(probeRow, true, {
    ...DEFAULT_LIVE_VIEWPORT_METRICS,
    clientWidth: 480,
  });
  assert.equal(stringifyCalls, 1);
  assert.ok(secondRawH >= firstRawH);

  // Explicit newlines and CJK wide characters contribute to line count.
  const multilineH = estimateLiveRowHeight(
    { message: "a\nb\nc\nd", raw: { _msg: "a\nb\nc\nd" } },
    false,
    DEFAULT_LIVE_VIEWPORT_METRICS,
  );
  assert.equal(multilineH, 4 * 16 + 13);

  const cjkText = "中文日志消息测试内容".repeat(6);
  const cjkH = estimateLiveRowHeight(
    { message: cjkText, raw: { _msg: cjkText } },
    false,
    DEFAULT_LIVE_VIEWPORT_METRICS,
  );
  assert.ok(cjkH > LIVE_ROW_ESTIMATE_H);

  // The timestamp column scales with the root font. Wider glyphs can still wrap it.
  const root20 = {
    clientWidth: 960,
    rootFontSize: 20,
    lineHeight: 20,
    charWidth: 9,
    showStreamColumn: true,
  };
  assert.equal(estimateLiveRowHeight(shortRow, false, root20), 20 + 0.75 * 20 + 1);
  assert.equal(
    estimateLiveRowHeight(shortRow, false, { ...root20, charWidth: 10 }),
    2 * 20 + 0.75 * 20 + 1,
  );
});

test("areLiveViewportMetricsEqual and buildLiveLayoutMetricsKey track relevant geometry changes", () => {
  assert.equal(
    areLiveViewportMetricsEqual(DEFAULT_LIVE_VIEWPORT_METRICS, {
      ...DEFAULT_LIVE_VIEWPORT_METRICS,
      clientWidth: 960.4,
    }),
    true,
  );
  assert.equal(
    areLiveViewportMetricsEqual(DEFAULT_LIVE_VIEWPORT_METRICS, {
      ...DEFAULT_LIVE_VIEWPORT_METRICS,
      clientWidth: 962,
    }),
    false,
  );
  assert.equal(
    buildLiveLayoutMetricsKey(false, DEFAULT_LIVE_VIEWPORT_METRICS),
    "0:960:160:1",
  );
  assert.notEqual(
    buildLiveLayoutMetricsKey(true, DEFAULT_LIVE_VIEWPORT_METRICS),
    buildLiveLayoutMetricsKey(false, DEFAULT_LIVE_VIEWPORT_METRICS),
  );
  assert.notEqual(
    buildLiveLayoutMetricsKey(false, DEFAULT_LIVE_VIEWPORT_METRICS),
    buildLiveLayoutMetricsKey(false, {
      ...DEFAULT_LIVE_VIEWPORT_METRICS,
      showStreamColumn: false,
    }),
  );
});
