import assert from "node:assert/strict";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { test, vi } from "vitest";

import {
  DEFAULT_OVERSCAN,
  DEFAULT_VIRTUALIZE_THRESHOLD,
  MEASURE_TOLERANCE_PX,
  buildVirtualLayout,
  computeClampedScrollOffset,
  computeScrollToIndexOffset,
  computeVirtualItems,
  computeVirtualRange,
  createUserScrollEndController,
  decideScrollCorrectionAction,
  flushPendingVirtualMeasurements,
  pruneMeasuredSizes,
  reconcileScrollTopOnLayoutChange,
  resolveHasNativeScrollAnchoring,
  shouldApplyDeferredScrollCorrection,
  shouldCommitScrollTop,
  shouldResetDomScrollOnNonVirtualized,
  syncMeasureStoreForResetKey,
  useVirtualWindow,
  type MeasurableVirtualElement,
  type UseVirtualWindowResult,
  type VirtualMeasureStore,
} from "./use-virtual-window.ts";

test("buildVirtualLayout uses O(1) fixed-height fast path when estimateSize is constant and unmeasured", () => {
  const layout = buildVirtualLayout(2_000, 30);
  assert.equal(layout.count, 2_000);
  assert.equal(layout.isFixed, true);
  assert.equal(layout.fixedSize, 30);
  assert.equal(layout.offsets, null);
  assert.equal(layout.totalSize, 60_000);
  assert.equal(layout.getOffset(0), 0);
  assert.equal(layout.getOffset(500), 15_000);
  assert.equal(layout.getOffset(2_000), 60_000);
  assert.equal(layout.getSize(0), 30);
  assert.equal(layout.getSize(1_999), 30);
  assert.equal(layout.getSize(-1), 0);
  assert.equal(layout.getSize(2_000), 0);
});

test("buildVirtualLayout handles empty, negative, and invalid sizes safely", () => {
  const empty = buildVirtualLayout(0, 30);
  assert.equal(empty.count, 0);
  assert.equal(empty.totalSize, 0);
  assert.equal(empty.getOffset(0), 0);

  const negative = buildVirtualLayout(-5, 30);
  assert.equal(negative.count, 0);
  assert.equal(negative.totalSize, 0);

  const clamped = buildVirtualLayout(3, Number.NaN);
  assert.equal(clamped.fixedSize, 1);
  assert.equal(clamped.totalSize, 3);

  const variableClamped = buildVirtualLayout(3, () => -10);
  assert.equal(variableClamped.totalSize, 3);
  assert.equal(variableClamped.getSize(1), 1);
});

test("buildVirtualLayout builds prefix sums for variable estimates and measured height overrides", () => {
  const measured = new Map<string | number, number>([
    ["row-1:1", 220],
    ["row-3:0", 26],
  ]);
  const getKey = (i: number) => (i === 1 ? "row-1:1" : `row-${i}:0`);
  const estimate = (i: number) => (i === 1 ? 180 : 24);

  const layout = buildVirtualLayout(5, estimate, measured, getKey);
  assert.equal(layout.isFixed, false);
  assert.ok(layout.offsets instanceof Float64Array);
  assert.equal(layout.getSize(0), 24);
  assert.equal(layout.getSize(1), 220); // measured override wins
  assert.equal(layout.getSize(2), 24);
  assert.equal(layout.getSize(3), 26); // measured override wins
  assert.equal(layout.getSize(4), 24);
  assert.equal(layout.getOffset(0), 0);
  assert.equal(layout.getOffset(1), 24);
  assert.equal(layout.getOffset(2), 244);
  assert.equal(layout.getOffset(3), 268);
  assert.equal(layout.getOffset(4), 294);
  assert.equal(layout.totalSize, 318);
});

test("computeVirtualRange bypasses virtualization at or below threshold and activates above it", () => {
  const smallLayout = buildVirtualLayout(DEFAULT_VIRTUALIZE_THRESHOLD, 30);
  const smallRange = computeVirtualRange({
    layout: smallLayout,
    scrollTop: 500,
    viewportHeight: 640,
  });
  assert.equal(smallRange.isVirtualized, false);
  assert.equal(smallRange.startIndex, 0);
  assert.equal(smallRange.endIndex, DEFAULT_VIRTUALIZE_THRESHOLD);
  assert.equal(smallRange.paddingTop, 0);
  assert.equal(smallRange.paddingBottom, 0);
  assert.equal(smallRange.totalSize, DEFAULT_VIRTUALIZE_THRESHOLD * 30);

  const aboveLayout = buildVirtualLayout(DEFAULT_VIRTUALIZE_THRESHOLD + 1, 30);
  const aboveRange = computeVirtualRange({
    layout: aboveLayout,
    scrollTop: 0,
    viewportHeight: 640,
  });
  assert.equal(aboveRange.isVirtualized, true);
  assert.equal(aboveRange.startIndex, 0);
  assert.equal(aboveRange.endIndex, Math.ceil(640 / 30) + DEFAULT_OVERSCAN);
  assert.equal(aboveRange.paddingTop, 0);
  assert.equal(
    aboveRange.paddingBottom,
    (DEFAULT_VIRTUALIZE_THRESHOLD + 1 - aboveRange.endIndex) * 30,
  );

  const disabledRange = computeVirtualRange({
    layout: aboveLayout,
    scrollTop: 0,
    viewportHeight: 640,
    enabled: false,
  });
  assert.equal(disabledRange.isVirtualized, false);
  assert.equal(disabledRange.endIndex, DEFAULT_VIRTUALIZE_THRESHOLD + 1);
});

test("computeVirtualRange maintains exact total height invariant across top, middle, and bottom scroll positions", () => {
  const layout = buildVirtualLayout(2_000, 30);
  const viewportHeight = 640;
  const overscan = 12;

  for (const scrollTop of [0, 15, 30, 15_000, 30_005, 59_360, 999_999]) {
    const range = computeVirtualRange({
      layout,
      scrollTop,
      viewportHeight,
      overscan,
    });
    assert.equal(range.isVirtualized, true);
    assert.ok(range.endIndex > range.startIndex);
    assert.ok(range.endIndex - range.startIndex <= Math.ceil(viewportHeight / 30) + overscan * 2 + 1);

    const items = computeVirtualItems(layout, range.startIndex, range.endIndex);
    const renderedSize = items.reduce((sum, item) => sum + item.size, 0);
    assert.equal(range.paddingTop + renderedSize + range.paddingBottom, layout.totalSize);
    assert.equal(items[0].start, range.paddingTop);
    assert.equal(items[items.length - 1].end, layout.totalSize - range.paddingBottom);
  }
});

test("computeVirtualRange binary search handles variable heights and exact row boundaries", () => {
  const sizes = Array.from({ length: 200 }, (_, i) => {
    if (i === 5) return 320;
    if (i === 50) return 480;
    if (i % 15 === 0) return 96;
    return 24;
  });
  const layout = buildVirtualLayout(sizes.length, (i) => sizes[i]);
  const viewportHeight = 300;
  const overscan = 0;

  // Check exact boundary right before, at, and right after expanded row #50.
  const row50Start = layout.getOffset(50);
  const row50End = row50Start + 480;

  const before = computeVirtualRange({
    layout,
    scrollTop: row50Start - 1,
    viewportHeight,
    overscan,
  });
  assert.equal(before.startIndex, 49);

  const exact = computeVirtualRange({
    layout,
    scrollTop: row50Start,
    viewportHeight,
    overscan,
  });
  assert.equal(exact.startIndex, 50);
  // Row 50 alone (480px) covers the entire 300px viewport.
  assert.equal(exact.endIndex, 51);

  const after = computeVirtualRange({
    layout,
    scrollTop: row50End,
    viewportHeight,
    overscan,
  });
  assert.equal(after.startIndex, 51);

  const items = computeVirtualItems(layout, after.startIndex, after.endIndex);
  const renderedSize = items.reduce((sum, item) => sum + item.size, 0);
  assert.equal(after.paddingTop + renderedSize + after.paddingBottom, layout.totalSize);
});

test("computeVirtualRange clamps scrollTop when dataset shrinks (e.g. collapsing trace subtrees)", () => {
  const shrunkLayout = buildVirtualLayout(120, 30); // totalSize = 3600
  const range = computeVirtualRange({
    layout: shrunkLayout,
    scrollTop: 50_000, // stale scrollTop from when there were 2000 rows
    viewportHeight: 640,
    overscan: 10,
  });

  assert.equal(range.isVirtualized, true);
  assert.equal(range.endIndex, 120);
  assert.ok(range.startIndex < 120);
  assert.equal(range.paddingBottom, 0);
});

test("computeScrollToIndexOffset respects auto, start, center, and end alignment on fixed and variable layouts", () => {
  const fixed = buildVirtualLayout(2_000, 30);
  const viewportHeight = 600; // 20 rows visible

  // Already visible at [300, 900) -> auto returns null.
  assert.equal(
    computeScrollToIndexOffset({
      layout: fixed,
      index: 15, // [450, 480)
      scrollTop: 300,
      viewportHeight,
      align: "auto",
    }),
    null,
  );

  // Above viewport -> auto aligns to itemStart.
  assert.equal(
    computeScrollToIndexOffset({
      layout: fixed,
      index: 5, // [150, 180)
      scrollTop: 300,
      viewportHeight,
      align: "auto",
    }),
    150,
  );

  // Below viewport -> auto aligns bottom of item with bottom of viewport.
  assert.equal(
    computeScrollToIndexOffset({
      layout: fixed,
      index: 100, // [3000, 3030)
      scrollTop: 300,
      viewportHeight,
      align: "auto",
    }),
    3030 - viewportHeight,
  );

  // Explicit alignments.
  assert.equal(
    computeScrollToIndexOffset({
      layout: fixed,
      index: 100,
      scrollTop: 0,
      viewportHeight,
      align: "start",
    }),
    3000,
  );
  assert.equal(
    computeScrollToIndexOffset({
      layout: fixed,
      index: 100,
      scrollTop: 0,
      viewportHeight,
      align: "center",
    }),
    3000 - (viewportHeight - 30) / 2,
  );
  assert.equal(
    computeScrollToIndexOffset({
      layout: fixed,
      index: 100,
      scrollTop: 0,
      viewportHeight,
      align: "end",
    }),
    3030 - viewportHeight,
  );

  // Clamping at boundaries and empty list.
  assert.equal(
    computeScrollToIndexOffset({
      layout: fixed,
      index: 9_999,
      scrollTop: 0,
      viewportHeight,
      align: "start",
    }),
    fixed.totalSize - viewportHeight,
  );
  assert.equal(
    computeScrollToIndexOffset({
      layout: buildVirtualLayout(0, 30),
      index: 0,
      scrollTop: 0,
      viewportHeight,
    }),
    null,
  );

  // Variable-height targeting accounts for preceding expanded rows.
  const variable = buildVirtualLayout(100, (i) => (i === 10 ? 300 : 24));
  const targetOffset = computeScrollToIndexOffset({
    layout: variable,
    index: 50,
    scrollTop: 0,
    viewportHeight: 400,
    align: "start",
  });
  assert.equal(targetOffset, 49 * 24 + 300);
});

test("reconcileScrollTopOnLayoutChange prevents blank screen after scroll-to-bottom -> shrink/empty -> restore", () => {
  const viewportHeight = 640;
  const fullLayout = buildVirtualLayout(2_000, 30); // totalSize = 60,000
  const bottomScrollTop = fullLayout.totalSize - viewportHeight; // 59,360

  // Scenario A: scrolled to bottom -> collapsed to <= 80 rows -> expanded back to 2,000 rows.
  const collapsedLayout = buildVirtualLayout(40, 30);
  const afterCollapseTop = reconcileScrollTopOnLayoutChange({
    isVirtualized: false,
    totalSize: collapsedLayout.totalSize,
    viewportHeight,
    currentScrollTop: bottomScrollTop,
    domScrollTop: 0,
  });
  assert.equal(afterCollapseTop, 0);

  const restoredRangeA = computeVirtualRange({
    layout: fullLayout,
    scrollTop: afterCollapseTop,
    viewportHeight,
  });
  assert.equal(restoredRangeA.isVirtualized, true);
  assert.equal(restoredRangeA.startIndex, 0);
  assert.equal(restoredRangeA.paddingTop, 0);
  assert.ok(restoredRangeA.endIndex > 0);

  // Scenario B: scrolled to bottom -> cleared to 0 rows (container unmounted) -> reloaded to 2,000 rows.
  const emptyTop = reconcileScrollTopOnLayoutChange({
    isVirtualized: false,
    totalSize: 0,
    viewportHeight,
    currentScrollTop: bottomScrollTop,
    domScrollTop: null,
  });
  assert.equal(emptyTop, 0);

  // Scenario C: scrolled to bottom -> shrunk to shorter virtualized list (500 rows) -> expanded back to 2,000 rows.
  const shorterLayout = buildVirtualLayout(500, 30); // totalSize = 15,000; maxScrollTop = 14,360
  const afterShrinkTop = reconcileScrollTopOnLayoutChange({
    isVirtualized: true,
    totalSize: shorterLayout.totalSize,
    viewportHeight,
    currentScrollTop: bottomScrollTop,
    domScrollTop: 14_360,
  });
  assert.equal(afterShrinkTop, 14_360);

  const restoredRangeC = computeVirtualRange({
    layout: fullLayout,
    scrollTop: afterShrinkTop,
    viewportHeight,
  });
  // Visible window at restored scrollTop = 14,360 must cover row floor(14360 / 30) = 478.
  assert.ok(restoredRangeC.startIndex <= 478 && restoredRangeC.endIndex > 478);
});

test("shouldCommitScrollTop commits when exiting virtualization or scrolling upward from clamped tail", () => {
  const layout = buildVirtualLayout(200, 30); // totalSize = 6,000
  const viewportHeight = 640;

  // Scrolling a few pixels inside the same middle slice skips commit.
  const midPrev = computeVirtualRange({ layout, scrollTop: 1_500, viewportHeight });
  const midNext = computeVirtualRange({ layout, scrollTop: 1_505, viewportHeight });
  assert.equal(
    shouldCommitScrollTop({
      prevRange: midPrev,
      nextRange: midNext,
      prevScrollTop: 1_500,
      nextScrollTop: 1_505,
      count: layout.count,
    }),
    false,
  );

  // Scrolling upward while endIndex === count commits so state never lags above DOM scrollTop.
  const tailPrev = computeVirtualRange({ layout, scrollTop: 5_360, viewportHeight });
  const tailNext = computeVirtualRange({ layout, scrollTop: 5_350, viewportHeight });
  assert.equal(tailPrev.endIndex, 200);
  assert.equal(
    shouldCommitScrollTop({
      prevRange: tailPrev,
      nextRange: tailNext,
      prevScrollTop: 5_360,
      nextScrollTop: 5_350,
      count: layout.count,
    }),
    true,
  );

  // Exiting virtualization with non-zero prevScrollTop commits reset.
  const smallLayout = buildVirtualLayout(20, 30);
  const smallRange = computeVirtualRange({ layout: smallLayout, scrollTop: 0, viewportHeight });
  assert.equal(
    shouldCommitScrollTop({
      prevRange: smallRange,
      nextRange: smallRange,
      prevScrollTop: 1_200,
      nextScrollTop: 0,
      count: smallLayout.count,
    }),
    true,
  );
});

test("pruneMeasuredSizes evicts stale numeric indices on shrink and clears on empty list", () => {
  const numericCache = new Map<string | number, number>([
    [0, 24],
    [10, 80],
    [50, 120],
    [99, 200],
  ]);

  assert.equal(pruneMeasuredSizes(numericCache, 100), false);
  assert.equal(numericCache.size, 4);

  assert.equal(pruneMeasuredSizes(numericCache, 50), true);
  assert.deepEqual([...numericCache.keys()], [0, 10]);

  assert.equal(pruneMeasuredSizes(numericCache, 0), true);
  assert.equal(numericCache.size, 0);

  // Custom keyed cache evicts inactive keys when exceeding size threshold.
  const keyedCache = new Map<string | number, number>();
  for (let i = 0; i < 300; i++) {
    keyedCache.set(`row-${i}:0`, 24);
  }
  assert.equal(
    pruneMeasuredSizes(keyedCache, 10, (i) => `row-${i}:0`),
    true,
  );
  assert.equal(keyedCache.size, 10);
  assert.equal(keyedCache.has("row-0:0"), true);
  assert.equal(keyedCache.has("row-299:0"), false);
});

test("reconcileScrollTopOnLayoutChange tracks real domScrollTop when collapsing a tall expanded row and preserves py-2 bottom scroll", () => {
  const viewportHeight = 640;

  // Regression: 500 rows (24px each, totalSize = 12,000). Row 100 was expanded to 2,246px,
  // user scrolled down inside row 100 (committedScrollTop = 4,500) and then scrolled back up
  // to row 100's top (domScrollTop = 2,400) without crossing a slice boundary, then collapsed it.
  // Even though 4,500 <= maxScrollTop (11,360), layout reconciliation MUST converge to domScrollTop (2,400).
  const collapsedLayout = buildVirtualLayout(500, 24);
  const reconciled = reconcileScrollTopOnLayoutChange({
    isVirtualized: true,
    totalSize: collapsedLayout.totalSize,
    viewportHeight,
    currentScrollTop: 4_500,
    domScrollTop: 2_400,
    domScrollHeight: collapsedLayout.totalSize + 16,
  });
  assert.equal(reconciled, 2_400);

  const range = computeVirtualRange({
    layout: collapsedLayout,
    scrollTop: reconciled,
    viewportHeight,
  });
  // Row 100 sits at offset 2,400px and MUST remain mounted inside the visible window (no blank screen).
  assert.ok(range.startIndex <= 100 && range.endIndex > 100);

  // Regression: container has py-2 (16px vertical padding), so el.scrollHeight = totalSize + 16.
  // Scrolling all the way to the bottom (scrollTop = totalSize + 16 - viewportHeight) must NOT
  // be pulled upward by 16px on layout updates.
  const paddedLayout = buildVirtualLayout(200, 24); // totalSize = 4,800
  const paddedScrollHeight = paddedLayout.totalSize + 16; // 4,816
  const atTrueBottom = paddedScrollHeight - viewportHeight; // 4,176
  assert.equal(
    reconcileScrollTopOnLayoutChange({
      isVirtualized: true,
      totalSize: paddedLayout.totalSize,
      viewportHeight,
      currentScrollTop: atTrueBottom,
      domScrollTop: atTrueBottom,
      domScrollHeight: paddedScrollHeight,
    }),
    atTrueBottom,
  );
});

test("syncMeasureStoreForResetKey isolates measured heights synchronously in render before child commit measurements", () => {
  const store: VirtualMeasureStore = {
    resetKey: "trace-a",
    sizes: new Map<string | number, number>([
      [0, 120],
      [1, 240],
    ]),
  };

  // Same resetKey -> no-op, existing measurements preserved.
  assert.equal(syncMeasureStoreForResetKey(store, "trace-a"), false);
  assert.equal(store.sizes.get(0), 120);

  // Switching resetKey synchronously swaps in a fresh Map during render.
  assert.equal(syncMeasureStoreForResetKey(store, "trace-b"), true);
  assert.equal(store.sizes.size, 0);

  // Child measureElement callbacks during the same commit record new heights for trace-b.
  store.sizes.set(0, 88);
  store.sizes.set(1, 144);

  // Subsequent render with the same resetKey keeps trace-b's first-frame measurements intact.
  assert.equal(syncMeasureStoreForResetKey(store, "trace-b"), false);
  assert.equal(store.sizes.get(0), 88);
  assert.equal(store.sizes.get(1), 144);

  // Measurement deadband absorbs 0.5px subpixel differences (e.g. 24px vs 23.5px).
  assert.ok(MEASURE_TOLERANCE_PX >= 1);
});

function makeFakeRowElement(index: number, height: number): MeasurableVirtualElement {
  return {
    dataset: { virtualIndex: String(index) },
    getBoundingClientRect: () => ({ height }),
  };
}

test("flushPendingVirtualMeasurements binds expanded height to the updated getItemKey and never pollutes the collapsed key", () => {
  const store: VirtualMeasureStore = { resetKey: undefined, sizes: new Map() };
  const pending = new Set<MeasurableVirtualElement>();

  // Row 5 expands: React unmounts key `row-5:0`, mounts `row-5:1` into `pending`,
  // then parent layout effect flushes with the updated `getItemKey` and `layout`.
  const expanded = new Set<number>([5]);
  const getItemKey = (i: number) => `row-${i}:${expanded.has(i) ? 1 : 0}`;
  const expandedEstimate = (i: number) => (expanded.has(i) ? 180 : 24);
  const expandedLayout = buildVirtualLayout(200, expandedEstimate, undefined, getItemKey);

  pending.add(makeFakeRowElement(5, 600));
  const expandResult = flushPendingVirtualMeasurements({
    pendingElements: pending,
    store,
    resetKey: undefined,
    layout: expandedLayout,
    scrollTop: 0,
    getItemKey,
  });

  assert.equal(expandResult.changed, true);
  assert.equal(expandResult.scrollCorrection, 0);
  assert.equal(pending.size, 0);
  assert.equal(store.sizes.get("row-5:1"), 600);
  assert.equal(store.sizes.has("row-5:0"), false);

  // Row 5 collapses: React unmounts `row-5:1`, mounts compact 24px `row-5:0`.
  // `row-5:0` must remain unpolluted and match the 24px compact height cleanly.
  expanded.delete(5);
  const collapsedLayout = buildVirtualLayout(200, 24, store.sizes, getItemKey);
  assert.equal(collapsedLayout.getSize(5), 24);

  pending.add(makeFakeRowElement(5, 24));
  const collapseResult = flushPendingVirtualMeasurements({
    pendingElements: pending,
    store,
    resetKey: undefined,
    layout: collapsedLayout,
    scrollTop: 0,
    getItemKey,
  });

  assert.equal(collapseResult.changed, false);
  assert.equal(collapseResult.scrollCorrection, 0);
  assert.equal(store.sizes.get("row-5:0"), 24);
  assert.notEqual(store.sizes.get("row-5:0"), 600);
});

test("flushPendingVirtualMeasurements captures first-frame heights when count transitions 0 -> 200", () => {
  const store: VirtualMeasureStore = { resetKey: undefined, sizes: new Map() };
  const pending = new Set<MeasurableVirtualElement>();

  // Child refs mount for rows 0..2 while previous render had count=0.
  pending.add(makeFakeRowElement(0, 72));
  pending.add(makeFakeRowElement(1, 96));
  pending.add(makeFakeRowElement(2, 24));

  // Parent layout effect syncs `layout` (count=200) before draining `pending`.
  const nextLayout = buildVirtualLayout(200, 24);
  const result = flushPendingVirtualMeasurements({
    pendingElements: pending,
    store,
    resetKey: undefined,
    layout: nextLayout,
    scrollTop: 0,
  });

  assert.equal(result.changed, true);
  assert.equal(pending.size, 0);
  assert.equal(store.sizes.get(0), 72);
  assert.equal(store.sizes.get(1), 96);
  // Row 2 matched the 24px fixed estimate within deadband, keeping it out of the override map.
  assert.equal(store.sizes.has(2), false);

  const measuredLayout = buildVirtualLayout(200, 24, store.sizes);
  assert.equal(measuredLayout.getSize(0), 72);
  assert.equal(measuredLayout.getSize(1), 96);
  assert.equal(measuredLayout.getSize(2), 24);
});

test("flushPendingVirtualMeasurements isolates heights and scroll correction across resetKey switches", () => {
  const store: VirtualMeasureStore = {
    resetKey: "trace-a",
    sizes: new Map<string | number, number>([
      [0, 320],
      [1, 480],
    ]),
  };
  const pending = new Set<MeasurableVirtualElement>([
    makeFakeRowElement(0, 64),
    makeFakeRowElement(1, 30),
  ]);

  // Parent layout effect swaps store and resets scrollTop=0 before flushing trace-b elements.
  assert.equal(syncMeasureStoreForResetKey(store, "trace-b"), true);
  const traceBLayout = buildVirtualLayout(150, 30);
  const result = flushPendingVirtualMeasurements({
    pendingElements: pending,
    store,
    resetKey: "trace-b",
    layout: traceBLayout,
    scrollTop: 0,
  });

  assert.equal(result.changed, true);
  // scrollTop was reset to 0 before flush, so trace-a's prior scroll offset cannot trigger scrollCorrection.
  assert.equal(result.scrollCorrection, 0);
  assert.equal(store.resetKey, "trace-b");
  assert.equal(store.sizes.get(0), 64);
  assert.equal(store.sizes.has(1), false);
});

test("shouldResetDomScrollOnNonVirtualized preserves scroll while staying non-virtualized and resets on exit or clear", () => {
  // Growing small live tail (e.g. 25 -> 40 rows, both <= 80) must NOT reset DOM scrollTop to 0.
  assert.equal(
    shouldResetDomScrollOnNonVirtualized({ wasVirtualized: false, count: 40 }),
    false,
  );
  // Below-threshold layout updates in other callers (LogsJsonView expanding a row among 60 rows,
  // TraceWaterfall collapsing spans within 80 rows) also preserve DOM scrollTop instead of jumping to 0.
  assert.equal(
    shouldResetDomScrollOnNonVirtualized({ wasVirtualized: false, count: 60 }),
    false,
  );
  assert.equal(
    shouldResetDomScrollOnNonVirtualized({ wasVirtualized: false, count: 80 }),
    false,
  );
  // Transitioning out of virtualization (e.g. 2000 -> 40 collapsed trace rows) resets DOM scrollTop.
  assert.equal(
    shouldResetDomScrollOnNonVirtualized({ wasVirtualized: true, count: 40 }),
    true,
  );
  // Clearing to empty list always resets DOM scrollTop.
  assert.equal(
    shouldResetDomScrollOnNonVirtualized({ wasVirtualized: false, count: 0 }),
    true,
  );
  assert.equal(
    shouldResetDomScrollOnNonVirtualized({ wasVirtualized: true, count: 0 }),
    true,
  );
});

test("flushPendingVirtualMeasurements resolves indices via data-virtual-key and getIndexByKey across leading trims", () => {
  const store: VirtualMeasureStore = { resetKey: undefined, sizes: new Map() };
  // Simulate a live buffer after 5 leading rows were trimmed: row-10 moved from index 10 to index 5,
  // while its DOM element still only carries its stable `data-virtual-key="row-10"`.
  const rowIds = Array.from({ length: 120 }, (_, i) => `row-${i + 5}`);
  const indexByKey = new Map(rowIds.map((id, i) => [id, i]));
  const getItemKey = (i: number) => `${rowIds[i]}:0`;
  const getIndexByKey = (key: string) => indexByKey.get(key) ?? -1;
  const layout = buildVirtualLayout(rowIds.length, 29, undefined, getItemKey);

  const el: MeasurableVirtualElement = {
    dataset: { virtualKey: "row-10" },
    getBoundingClientRect: () => ({ height: 87 }),
  };
  const staleEl: MeasurableVirtualElement = {
    dataset: { virtualKey: "row-0" }, // already trimmed out
    getBoundingClientRect: () => ({ height: 99 }),
  };
  const pending = new Set<MeasurableVirtualElement>([el, staleEl]);

  const result = flushPendingVirtualMeasurements({
    pendingElements: pending,
    store,
    resetKey: undefined,
    layout,
    scrollTop: 500,
    getItemKey,
    getIndexByKey,
  });

  assert.equal(result.changed, true);
  // row-10 is at index 5 -> offset 5*29=145, end=174 <= scrollTop 500 -> scrollCorrection = 87 - 29 = 58.
  assert.equal(result.scrollCorrection, 58);
  assert.equal(store.sizes.get("row-10:0"), 87);
  assert.equal(store.sizes.has("row-0:0"), false);
});

test("computeClampedScrollOffset clamps target scroll offset within layout and DOM scroll bounds", () => {
  assert.equal(
    computeClampedScrollOffset({
      offset: 14_210,
      totalSize: 58_000,
      viewportHeight: 560,
      domScrollHeight: 58_000,
    }),
    14_210,
  );
  assert.equal(
    computeClampedScrollOffset({
      offset: -50,
      totalSize: 58_000,
      viewportHeight: 560,
      domScrollHeight: 58_000,
    }),
    0,
  );
  assert.equal(
    computeClampedScrollOffset({
      offset: 999_999,
      totalSize: 58_000,
      viewportHeight: 560,
      domScrollHeight: 58_016,
    }),
    58_016 - 560,
  );
  assert.equal(
    computeClampedScrollOffset({
      offset: Number.NaN,
      totalSize: 58_000,
      viewportHeight: 560,
      domScrollHeight: null,
    }),
    0,
  );
});

test("decideScrollCorrectionAction skips with native scroll anchoring or hidden container and defers during user scroll without native anchoring", () => {
  // Zero/non-finite delta or hidden container (height <= 0): never touch scrollTop.
  assert.equal(
    decideScrollCorrectionAction({
      delta: 0,
      viewportHeight: 560,
      hasNativeScrollAnchoring: false,
      isUserScrolling: false,
    }),
    "skip",
  );
  assert.equal(
    decideScrollCorrectionAction({
      delta: 48,
      viewportHeight: 0,
      hasNativeScrollAnchoring: false,
      isUserScrolling: false,
    }),
    "skip",
  );

  // Native CSS scroll anchoring active: skip JS scrollTop writes so animations are never cancelled or double-adjusted.
  assert.equal(
    decideScrollCorrectionAction({
      delta: 48,
      viewportHeight: 560,
      hasNativeScrollAnchoring: true,
      isUserScrolling: true,
    }),
    "skip",
  );
  assert.equal(
    decideScrollCorrectionAction({
      delta: 48,
      viewportHeight: 560,
      hasNativeScrollAnchoring: true,
      isUserScrolling: false,
    }),
    "skip",
  );

  // Engines without native scroll anchoring (or overflow-anchor: none): defer while scrolling, apply when idle.
  assert.equal(
    decideScrollCorrectionAction({
      delta: 48,
      viewportHeight: 560,
      hasNativeScrollAnchoring: false,
      isUserScrolling: true,
    }),
    "defer",
  );
  assert.equal(
    decideScrollCorrectionAction({
      delta: 48,
      viewportHeight: 560,
      hasNativeScrollAnchoring: false,
      isUserScrolling: false,
    }),
    "apply",
  );

  // Active scrollbar thumb drag always skips JS compensation so the thumb stays locked to the cursor.
  assert.equal(
    decideScrollCorrectionAction({
      delta: 48,
      viewportHeight: 560,
      hasNativeScrollAnchoring: false,
      isUserScrolling: true,
      isScrollbarDragging: true,
    }),
    "skip",
  );
  assert.equal(
    decideScrollCorrectionAction({
      delta: 48,
      viewportHeight: 560,
      hasNativeScrollAnchoring: false,
      isUserScrolling: false,
      isScrollbarDragging: true,
    }),
    "skip",
  );
});

test("resolveHasNativeScrollAnchoring forces deferred mode to bypass CSS.supports", () => {
  assert.equal(
    resolveHasNativeScrollAnchoring({
      mode: "deferred",
      supportsOverflowAnchor: true,
      computedOverflowAnchor: "auto",
    }),
    false,
  );
  assert.equal(
    resolveHasNativeScrollAnchoring({
      mode: "auto",
      supportsOverflowAnchor: true,
      computedOverflowAnchor: "auto",
    }),
    true,
  );
  assert.equal(
    resolveHasNativeScrollAnchoring({
      mode: "auto",
      supportsOverflowAnchor: true,
      computedOverflowAnchor: "none",
    }),
    false,
  );
  assert.equal(
    resolveHasNativeScrollAnchoring({
      mode: "auto",
      supportsOverflowAnchor: false,
      computedOverflowAnchor: "auto",
    }),
    false,
  );
});

test("shouldApplyDeferredScrollCorrection respects scrollbar drag, top edge, and bottom edge clamps", () => {
  // Mid-list with active delta applies cleanly.
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: 42,
      scrollTop: 1_200,
      scrollHeight: 10_000,
      clientHeight: 560,
      isScrollbarDragging: false,
    }),
    true,
  );
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: -42,
      scrollTop: 1_200,
      scrollHeight: 10_000,
      clientHeight: 560,
      isScrollbarDragging: false,
    }),
    true,
  );

  // Blocked while dragging scrollbar, zero/non-finite delta, or hidden container.
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: 42,
      scrollTop: 1_200,
      scrollHeight: 10_000,
      clientHeight: 560,
      isScrollbarDragging: true,
    }),
    false,
  );
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: 0,
      scrollTop: 1_200,
      scrollHeight: 10_000,
      clientHeight: 560,
      isScrollbarDragging: false,
    }),
    false,
  );
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: Number.NaN,
      scrollTop: 1_200,
      scrollHeight: 10_000,
      clientHeight: 560,
      isScrollbarDragging: false,
    }),
    false,
  );
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: 42,
      scrollTop: 1_200,
      scrollHeight: 10_000,
      clientHeight: 0,
      isScrollbarDragging: false,
    }),
    false,
  );

  // Never pull viewport off the top edge.
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: 42,
      scrollTop: 1,
      scrollHeight: 10_000,
      clientHeight: 560,
      isScrollbarDragging: false,
    }),
    false,
  );

  // Never pull viewport off the bottom edge with a negative delta; positive delta stays clamped at bottom.
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: -42,
      scrollTop: 9_440,
      scrollHeight: 10_000,
      clientHeight: 560,
      isScrollbarDragging: false,
    }),
    false,
  );
  assert.equal(
    shouldApplyDeferredScrollCorrection({
      deferred: 42,
      scrollTop: 9_440,
      scrollHeight: 10_000,
      clientHeight: 560,
      isScrollbarDragging: false,
    }),
    true,
  );
});

test("createUserScrollEndController defers finishUserScroll after scrollend so subsequent activity cancels premature flush", () => {
  vi.useFakeTimers();
  try {
    let userScrolling = false;
    let scrollbarDragging = false;
    let pendingCorrection = 0;
    const flushed: number[] = [];
    const inMotionDuringFinish: boolean[] = [];

    const controller = createUserScrollEndController({
      isUserScrolling: () => userScrolling,
      isScrollbarDragging: () => scrollbarDragging,
      hasPendingCorrection: () => pendingCorrection !== 0,
      clearPendingCorrection: () => {
        pendingCorrection = 0;
      },
      onFinishUserScroll: () => {
        inMotionDuringFinish.push(controller.isInMotion());
        userScrolling = false;
        const delta = pendingCorrection;
        pendingCorrection = 0;
        if (delta !== 0) flushed.push(delta);
      },
      timers: {
        setTimeout: (cb, ms) => Number(setTimeout(cb, ms)),
        clearTimeout: (id) => clearTimeout(id),
      },
    });

    // Initially idle, and scrollend with no active scroll/correction stays idle.
    assert.equal(controller.isInMotion(), false);
    controller.onScrollEnd();
    assert.equal(controller.isInMotion(), false);

    // 1. Stale/inter-wheel scrollend moves active -> confirming and waits SCROLL_END_CONFIRM_MS (100ms).
    userScrolling = true;
    pendingCorrection = 48;
    controller.markUserActivity();
    assert.equal(controller.isInMotion(), true);
    assert.equal(controller.isSamePositionConfirmScroll(2010), false);
    controller.onScrollEnd(2010);
    assert.equal(controller.isInMotion(), false);
    assert.equal(controller.isSamePositionConfirmScroll(2010), true);
    assert.equal(controller.isSamePositionConfirmScroll(2010.4), true);
    assert.equal(controller.isSamePositionConfirmScroll(2009), false);

    vi.advanceTimersByTime(50);
    assert.equal(controller.isInMotion(), false);
    assert.equal(userScrolling, true);
    assert.deepEqual(flushed, []);

    // 2. Subsequent wheel/scroll inside the confirm window moves confirming -> active and cancels premature flush.
    controller.markUserActivity();
    assert.equal(controller.isInMotion(), true);
    assert.equal(controller.isSamePositionConfirmScroll(2010), false);
    vi.advanceTimersByTime(100);
    assert.equal(controller.isInMotion(), true);
    assert.equal(userScrolling, true);
    assert.deepEqual(flushed, []);

    // 3. Fresh scrollend with no further activity moves active -> confirming -> idle after the full 100ms window.
    controller.onScrollEnd(2010);
    assert.equal(controller.isInMotion(), false);
    assert.equal(controller.isSamePositionConfirmScroll(2010), true);
    vi.advanceTimersByTime(50);
    assert.equal(controller.isInMotion(), false);
    assert.equal(userScrolling, true);
    assert.deepEqual(flushed, []);

    vi.advanceTimersByTime(50);
    assert.equal(controller.isInMotion(), false);
    assert.equal(controller.isSamePositionConfirmScroll(2010), false);
    assert.equal(userScrolling, false);
    assert.equal(pendingCorrection, 0);
    assert.deepEqual(flushed, [48]);
    assert.deepEqual(inMotionDuringFinish, [false]);

    // 4. Fallback timeout moves active -> idle at 400ms when no scrollend fires.
    userScrolling = true;
    pendingCorrection = 24;
    controller.markUserActivity();
    assert.equal(controller.isInMotion(), true);
    vi.advanceTimersByTime(399);
    assert.equal(controller.isInMotion(), true);
    assert.equal(userScrolling, true);
    assert.deepEqual(flushed, [48]);

    vi.advanceTimersByTime(1);
    assert.equal(controller.isInMotion(), false);
    assert.equal(userScrolling, false);
    assert.equal(pendingCorrection, 0);
    assert.deepEqual(flushed, [48, 24]);
    assert.deepEqual(inMotionDuringFinish, [false, false]);

    // 5. Scrollbar drag keeps isInMotion() true, suppresses scrollend/finishNow, and clears pending correction; release enters confirming for 50ms.
    userScrolling = true;
    scrollbarDragging = true;
    pendingCorrection = 36;
    assert.equal(controller.isInMotion(), true);
    controller.markUserActivity();
    controller.onScrollEnd(2010);
    controller.finishNow();
    assert.equal(controller.isInMotion(), true);
    assert.equal(controller.isSamePositionConfirmScroll(2010), false);
    assert.equal(userScrolling, true);
    assert.equal(pendingCorrection, 0);

    scrollbarDragging = false;
    controller.scheduleScrollbarDragEnd();
    assert.equal(controller.isInMotion(), false);
    assert.equal(controller.isSamePositionConfirmScroll(2010), false);
    vi.advanceTimersByTime(49);
    assert.equal(controller.isInMotion(), false);
    assert.equal(userScrolling, true);
    vi.advanceTimersByTime(1);
    assert.equal(controller.isInMotion(), false);
    assert.equal(userScrolling, false);

    // 6. dispose() cancels any pending timer and resets phase to idle.
    userScrolling = true;
    pendingCorrection = 12;
    controller.markUserActivity();
    assert.equal(controller.isInMotion(), true);
    controller.dispose();
    assert.equal(controller.isInMotion(), false);
    vi.advanceTimersByTime(500);
    assert.equal(userScrolling, true);
    assert.equal(pendingCorrection, 12);

    controller.onScrollEnd(2010);
    assert.equal(controller.isSamePositionConfirmScroll(2010), true);
    controller.dispose();
    assert.equal(controller.isInMotion(), false);
    assert.equal(controller.isSamePositionConfirmScroll(2010), false);
    vi.advanceTimersByTime(500);
    assert.equal(userScrolling, true);
    assert.equal(pendingCorrection, 12);
  } finally {
    vi.useRealTimers();
  }
});

function createDragReleaseHarness() {
  const savedWindow = globalThis.window;
  const savedDocument = globalThis.document;
  const savedHTMLElement = globalThis.HTMLElement;
  const savedElement = globalThis.Element;
  const savedNode = globalThis.Node;
  const savedResizeObserver = globalThis.ResizeObserver;
  const savedActEnv = (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean })
    .IS_REACT_ACT_ENVIRONMENT;

  class FakeNode extends EventTarget {
    nodeType = 1;
    parentNode: FakeNode | null = null;
    childNodes: FakeNode[] = [];
    ownerDocument: unknown = null;
    appendChild<T extends FakeNode>(child: T): T {
      child.parentNode = this;
      this.childNodes.push(child);
      return child;
    }
    insertBefore<T extends FakeNode>(child: T, ref: FakeNode | null): T {
      child.parentNode = this;
      if (!ref) {
        this.childNodes.push(child);
        return child;
      }
      const idx = this.childNodes.indexOf(ref);
      if (idx === -1) this.childNodes.push(child);
      else this.childNodes.splice(idx, 0, child);
      return child;
    }
    removeChild<T extends FakeNode>(child: T): T {
      const idx = this.childNodes.indexOf(child);
      if (idx !== -1) this.childNodes.splice(idx, 1);
      child.parentNode = null;
      return child;
    }
    get firstChild(): FakeNode | null {
      return this.childNodes[0] ?? null;
    }
    get nextSibling(): FakeNode | null {
      if (!this.parentNode) return null;
      const idx = this.parentNode.childNodes.indexOf(this);
      return idx === -1 ? null : (this.parentNode.childNodes[idx + 1] ?? null);
    }
  }

  class FakeHTMLElement extends FakeNode {
    tagName = "DIV";
    style: { height: string } = { height: "" };
    dataset: { virtualIndex?: string; virtualKey?: string } = {};
    clientHeight = 0;
    clientWidth = 0;
    offsetWidth = 0;
    clientLeft = 0;
    private _scrollTop = 0;
    getScrollHeight: () => number = () => 0;
    getRect: () => {
      left: number;
      right: number;
      top: number;
      bottom: number;
      width: number;
      height: number;
    } = () => ({ left: 0, right: 0, top: 0, bottom: 0, width: 0, height: 0 });
    get scrollHeight(): number {
      return this.getScrollHeight();
    }
    get scrollTop(): number {
      return this._scrollTop;
    }
    set scrollTop(value: number) {
      const max = Math.max(0, this.scrollHeight - this.clientHeight);
      this._scrollTop = Math.max(0, Math.min(max, value));
    }
    getBoundingClientRect() {
      return this.getRect();
    }
  }

  const observers: Array<{
    callback: (entries: Array<{ target: unknown }>) => void;
    observed: Set<unknown>;
  }> = [];
  class FakeResizeObserver {
    record: { callback: (entries: Array<{ target: unknown }>) => void; observed: Set<unknown> };
    constructor(callback: (entries: Array<{ target: unknown }>) => void) {
      this.record = { callback, observed: new Set() };
      observers.push(this.record);
    }
    observe(target: unknown) {
      this.record.observed.add(target);
    }
    unobserve(target: unknown) {
      this.record.observed.delete(target);
    }
    disconnect() {
      this.record.observed.clear();
    }
  }

  class FakeHTMLIFrameElement extends FakeHTMLElement {}
  const fakeWindowTarget = new EventTarget();
  const fakeDocument: EventTarget & {
    nodeType: number;
    documentElement: FakeHTMLElement;
    body: FakeHTMLElement | null;
    defaultView: unknown;
    activeElement: unknown;
    createElement: (tag: string) => FakeHTMLElement;
    createTextNode: () => FakeNode;
  } = Object.assign(new EventTarget(), {
    nodeType: 9,
    documentElement: new FakeHTMLElement(),
    body: null,
    defaultView: null,
    activeElement: null,
    createElement: (tag: string) => {
      const el = new FakeHTMLElement();
      el.tagName = tag.toUpperCase();
      el.ownerDocument = fakeDocument;
      return el;
    },
    createTextNode: () => new FakeNode(),
  });
  const fakeWindow = Object.assign(fakeWindowTarget, {
    document: fakeDocument,
    HTMLIFrameElement: FakeHTMLIFrameElement,
    setTimeout: (cb: () => void, ms: number) => Number(setTimeout(cb, ms)),
    clearTimeout: (id: number) => clearTimeout(id),
    getComputedStyle: () => ({ direction: "ltr", overflowAnchor: "none" }),
  });
  const rootHost = new FakeHTMLElement();
  rootHost.ownerDocument = fakeDocument;
  fakeDocument.body = rootHost;
  fakeDocument.defaultView = fakeWindow;

  (globalThis as Record<string, unknown>).Node = FakeNode;
  (globalThis as Record<string, unknown>).Element = FakeHTMLElement;
  (globalThis as Record<string, unknown>).HTMLElement = FakeHTMLElement;
  (globalThis as Record<string, unknown>).window = fakeWindow;
  (globalThis as Record<string, unknown>).document = fakeDocument;
  (globalThis as Record<string, unknown>).ResizeObserver = FakeResizeObserver;
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

  let latest: UseVirtualWindowResult | null = null;
  const scrollEndCalls: number[] = [];
  const scrollEl = new FakeHTMLElement();
  const contentEl = new FakeHTMLElement();
  scrollEl.clientHeight = 560;
  scrollEl.clientWidth = 980;
  scrollEl.offsetWidth = 990;
  scrollEl.clientLeft = 0;
  scrollEl.getRect = () => ({
    left: 0,
    right: 990,
    top: 0,
    bottom: 560,
    width: 990,
    height: 560,
  });
  scrollEl.getScrollHeight = () => {
    const frozen = Number.parseFloat(contentEl.style.height);
    if (contentEl.style.height !== "" && Number.isFinite(frozen)) {
      return frozen;
    }
    return latest?.totalSize ?? 0;
  };

  const estimateSize = (i: number) => (i < 360 ? 75 : 74);
  const getItemKey = (i: number) => `row-${i}`;
  function Harness() {
    const result = useVirtualWindow({
      count: 600,
      estimateSize,
      defaultViewportHeight: 560,
      scrollAnchoring: "deferred",
      getItemKey,
      onUserScrollEnd: (delta) => scrollEndCalls.push(delta),
    });
    latest = result;
    return null;
  }

  const root = createRoot(rootHost as unknown as Element);
  act(() => {
    root.render(createElement(Harness));
  });
  act(() => {
    latest!.scrollRef(scrollEl as unknown as HTMLElement);
    latest!.scrollContentRef(contentEl as unknown as HTMLElement);
  });

  const dispatchMouseDownOnScrollbar = () => {
    const event = new Event("mousedown", { bubbles: true }) as Event & {
      button: number;
      clientX: number;
    };
    event.button = 0;
    event.clientX = 985;
    scrollEl.dispatchEvent(event);
  };

  const triggerRowResize = (rowEl: FakeHTMLElement) => {
    for (const obs of observers) {
      if (obs.observed.has(rowEl)) {
        obs.callback([{ target: rowEl }]);
      }
    }
  };

  const cleanup = () => {
    act(() => {
      root.unmount();
    });
    (globalThis as Record<string, unknown>).window = savedWindow;
    (globalThis as Record<string, unknown>).document = savedDocument;
    (globalThis as Record<string, unknown>).HTMLElement = savedHTMLElement;
    (globalThis as Record<string, unknown>).Element = savedElement;
    (globalThis as Record<string, unknown>).Node = savedNode;
    (globalThis as Record<string, unknown>).ResizeObserver = savedResizeObserver;
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT =
      savedActEnv;
  };

  return {
    FakeHTMLElement,
    fakeWindow,
    scrollEl,
    contentEl,
    scrollEndCalls,
    getLatest: () => latest!,
    dispatchMouseDownOnScrollbar,
    triggerRowResize,
    cleanup,
  };
}

test("useVirtualWindow keeps content height frozen and defers measurement flush until trailing post-release scroll settles", () => {
  vi.useFakeTimers();
  const harness = createDragReleaseHarness();
  try {
    const {
      FakeHTMLElement,
      fakeWindow,
      scrollEl,
      contentEl,
      scrollEndCalls,
      getLatest,
      dispatchMouseDownOnScrollbar,
      triggerRowResize,
    } = harness;

    // 360 * 75 + 240 * 74 = 44,760.
    assert.equal(getLatest().totalSize, 44_760);
    assert.equal(scrollEl.scrollHeight, 44_760);

    act(() => {
      dispatchMouseDownOnScrollbar();
    });
    assert.equal(getLatest().isScrollbarDragging(), true);
    assert.equal(getLatest().isScrollInMotion(), true);

    act(() => {
      scrollEl.scrollTop = 42_600;
      scrollEl.dispatchEvent(new Event("scroll"));
    });
    assert.equal(contentEl.style.height, "44760px");

    // Row 590 expands from 74px -> 106px (+32px), taking total height to 44,792px.
    const rowEl = new FakeHTMLElement();
    rowEl.dataset = { virtualIndex: "590" };
    rowEl.getRect = () => ({
      left: 0,
      right: 980,
      top: 0,
      bottom: 106,
      width: 980,
      height: 106,
    });
    act(() => {
      getLatest().measureElement(rowEl as unknown as HTMLElement);
      triggerRowResize(rowEl);
    });
    assert.equal(contentEl.style.height, "44760px");
    assert.equal(getLatest().totalSize, 44_760);

    // Release while scrollTop is still 42,600 (before trailing native scroll reaches 44,200).
    act(() => {
      fakeWindow.dispatchEvent(new Event("mouseup"));
    });
    assert.equal(contentEl.style.height, "44760px");
    assert.equal(getLatest().totalSize, 44_760);
    assert.equal(getLatest().isScrollbarDragging(), true);
    assert.equal(getLatest().isScrollInMotion(), true);

    // Trailing native scroll arrives 10ms after release at the frozen bottom (44,760 - 560 = 44,200).
    act(() => {
      vi.advanceTimersByTime(10);
      scrollEl.scrollTop = 44_200;
      scrollEl.dispatchEvent(new Event("scroll"));
    });
    assert.equal(contentEl.style.height, "44760px");
    assert.equal(scrollEl.scrollTop, 44_200);

    // Pass 1 (50ms after trailing scroll): unfreeze, evaluate wasAtBottom against frozen height, flush measurement, snap to 44,232.
    act(() => {
      vi.advanceTimersByTime(50);
    });
    assert.equal(contentEl.style.height, "");
    assert.equal(getLatest().totalSize, 44_792);
    assert.equal(scrollEl.scrollHeight, 44_792);
    assert.equal(scrollEl.scrollTop, 44_232);
    assert.equal(scrollEl.scrollHeight - scrollEl.scrollTop - scrollEl.clientHeight, 0);

    // Pass 2 (50ms later): finish user scroll and invoke callback.
    act(() => {
      vi.advanceTimersByTime(50);
    });
    assert.equal(getLatest().isScrollbarDragging(), false);
    assert.equal(getLatest().isUserScrolling(), false);
    assert.deepEqual(scrollEndCalls, [0]);
  } finally {
    harness.cleanup();
    vi.useRealTimers();
  }
});

test("useVirtualWindow immediately unfreezes and flushes deferred measurements when a new gesture starts during drag release", () => {
  vi.useFakeTimers();
  const harness = createDragReleaseHarness();
  try {
    const {
      FakeHTMLElement,
      fakeWindow,
      scrollEl,
      contentEl,
      getLatest,
      dispatchMouseDownOnScrollbar,
      triggerRowResize,
    } = harness;

    act(() => {
      dispatchMouseDownOnScrollbar();
      scrollEl.scrollTop = 42_600;
      scrollEl.dispatchEvent(new Event("scroll"));
    });
    const rowEl = new FakeHTMLElement();
    rowEl.dataset = { virtualIndex: "590" };
    rowEl.getRect = () => ({
      left: 0,
      right: 980,
      top: 0,
      bottom: 106,
      width: 980,
      height: 106,
    });
    act(() => {
      getLatest().measureElement(rowEl as unknown as HTMLElement);
      triggerRowResize(rowEl);
      fakeWindow.dispatchEvent(new Event("mouseup"));
    });
    assert.equal(contentEl.style.height, "44760px");
    assert.equal(getLatest().totalSize, 44_760);

    // A wheel gesture arriving inside the 50ms post-release window immediately unfreezes and flushes.
    act(() => {
      scrollEl.dispatchEvent(new Event("wheel"));
    });
    assert.equal(contentEl.style.height, "");
    assert.equal(getLatest().totalSize, 44_792);
    assert.equal(getLatest().isScrollbarDragging(), false);
    assert.equal(getLatest().isUserScrolling(), true);

    // Repeat the same check with mousedown arriving during drag release.
    act(() => {
      dispatchMouseDownOnScrollbar();
      scrollEl.dispatchEvent(new Event("scroll"));
    });
    const rowEl2 = new FakeHTMLElement();
    rowEl2.dataset = { virtualIndex: "591" };
    rowEl2.getRect = () => ({
      left: 0,
      right: 980,
      top: 0,
      bottom: 94,
      width: 980,
      height: 94,
    });
    act(() => {
      getLatest().measureElement(rowEl2 as unknown as HTMLElement);
      triggerRowResize(rowEl2);
      fakeWindow.dispatchEvent(new Event("mouseup"));
    });
    assert.equal(contentEl.style.height, "44792px");
    assert.equal(getLatest().totalSize, 44_792);

    const insideClick = new Event("mousedown", { bubbles: true }) as Event & {
      button: number;
      clientX: number;
    };
    insideClick.button = 0;
    insideClick.clientX = 200;
    act(() => {
      scrollEl.dispatchEvent(insideClick);
    });
    assert.equal(contentEl.style.height, "");
    assert.equal(getLatest().totalSize, 44_812);
    assert.equal(getLatest().isScrollbarDragging(), false);
  } finally {
    harness.cleanup();
    vi.useRealTimers();
  }
});
