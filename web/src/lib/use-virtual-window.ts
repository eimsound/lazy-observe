import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type RefCallback,
} from "react";

/**
 * Lightweight, zero-dependency virtual windowing engine + React hook.
 *
 * Design highlights:
 * - Pure, DOM-free layout and range calculators (`buildVirtualLayout`,
 *   `computeVirtualRange`, `computeVirtualItems`, `computeScrollToIndexOffset`)
 *   so every boundary condition is deterministically unit-tested.
 * - O(1) fast path for fixed-height lists (e.g. TraceWaterfall); O(log N)
 *   binary search over a Float64Array prefix-sum for variable/measured heights
 *   (e.g. LogsJsonView with expandable multi-line rows).
 * - Small-dataset bypass (`count <= virtualizeThreshold`, default 80) renders
 *   all items directly with zero spacer overhead.
 * - Single shared ResizeObserver measures mounted variable-height rows and
 *   corrects scrollTop when an above-viewport overscan row changes height.
 */

export const DEFAULT_VIRTUALIZE_THRESHOLD = 80;
export const DEFAULT_OVERSCAN = 12;
export const DEFAULT_VIEWPORT_HEIGHT = 640;
/**
 * Deadband (px) when comparing measured DOM height against estimated/cached height.
 * Absorbs sub-pixel / 0.5px line-height rounding (e.g. 24px estimate vs 23.5px actual)
 * so unexpanded fixed-height lists remain on the O(1) allocation-free fast path.
 */
export const MEASURE_TOLERANCE_PX = 1;

export type VirtualScrollAlign = "auto" | "start" | "center" | "end";

export interface VirtualItem {
  index: number;
  start: number;
  size: number;
  end: number;
}

export interface VirtualRange {
  startIndex: number;
  endIndex: number;
  paddingTop: number;
  paddingBottom: number;
  totalSize: number;
  isVirtualized: boolean;
}

export interface VirtualWindowLayout {
  readonly count: number;
  readonly totalSize: number;
  readonly isFixed: boolean;
  readonly fixedSize: number;
  readonly offsets: Float64Array | null;
  getOffset(index: number): number;
  getSize(index: number): number;
}

function sanitizeSize(size: number): number {
  if (!Number.isFinite(size) || size < 1) return 1;
  return size;
}

function sanitizeCount(count: number): number {
  if (!Number.isFinite(count) || count <= 0) return 0;
  return Math.floor(count);
}

/**
 * Builds the vertical geometry model for `count` items.
 *
 * Uses an allocation-free O(1) layout when `estimateSize` is a constant number
 * and no measured overrides exist; otherwise builds a Float64Array prefix sum.
 */
export function buildVirtualLayout(
  rawCount: number,
  estimateSize: number | ((index: number) => number),
  measuredSizes?: ReadonlyMap<string | number, number>,
  getItemKey?: (index: number) => string | number,
): VirtualWindowLayout {
  const count = sanitizeCount(rawCount);
  const hasMeasured = measuredSizes !== undefined && measuredSizes.size > 0;

  if (typeof estimateSize === "number" && !hasMeasured) {
    const fixedSize = sanitizeSize(estimateSize);
    const totalSize = count * fixedSize;
    return {
      count,
      totalSize,
      isFixed: true,
      fixedSize,
      offsets: null,
      getOffset(index: number): number {
        const clamped = Math.max(0, Math.min(count, index));
        return clamped * fixedSize;
      },
      getSize(index: number): number {
        if (index < 0 || index >= count) return 0;
        return fixedSize;
      },
    };
  }

  const offsets = new Float64Array(count + 1);
  let cursor = 0;
  for (let i = 0; i < count; i++) {
    const key = getItemKey ? getItemKey(i) : i;
    const measured = hasMeasured ? measuredSizes.get(key) : undefined;
    const rawSize =
      measured !== undefined
        ? measured
        : typeof estimateSize === "function"
          ? estimateSize(i)
          : estimateSize;
    cursor += sanitizeSize(rawSize);
    offsets[i + 1] = cursor;
  }

  return {
    count,
    totalSize: cursor,
    isFixed: false,
    fixedSize: 0,
    offsets,
    getOffset(index: number): number {
      const clamped = Math.max(0, Math.min(count, index));
      return offsets[clamped];
    },
    getSize(index: number): number {
      if (index < 0 || index >= count) return 0;
      return offsets[index + 1] - offsets[index];
    },
  };
}

/** Finds the first item index whose bottom edge (`offsets[i + 1]`) is strictly greater than `target`. */
function findStartIndex(offsets: Float64Array, count: number, target: number): number {
  let lo = 0;
  let hi = count - 1;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (offsets[mid + 1] <= target) {
      lo = mid + 1;
    } else {
      hi = mid;
    }
  }
  return lo;
}

/** Finds the exclusive end index: first `i` where `offsets[i] >= targetEnd`. */
function findEndIndex(
  offsets: Float64Array,
  count: number,
  fromIndex: number,
  targetEnd: number,
): number {
  if (targetEnd >= offsets[count]) return count;
  let lo = fromIndex;
  let hi = count;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (offsets[mid] < targetEnd) {
      lo = mid + 1;
    } else {
      hi = mid;
    }
  }
  return Math.max(fromIndex + 1, lo);
}

/** Computes the visible `[startIndex, endIndex)` slice plus top/bottom spacer heights. */
export function computeVirtualRange(params: {
  layout: VirtualWindowLayout;
  scrollTop: number;
  viewportHeight: number;
  overscan?: number;
  virtualizeThreshold?: number;
  enabled?: boolean;
}): VirtualRange {
  const {
    layout,
    scrollTop,
    viewportHeight,
    overscan = DEFAULT_OVERSCAN,
    virtualizeThreshold = DEFAULT_VIRTUALIZE_THRESHOLD,
    enabled = true,
  } = params;
  const { count, totalSize } = layout;

  if (count === 0) {
    return {
      startIndex: 0,
      endIndex: 0,
      paddingTop: 0,
      paddingBottom: 0,
      totalSize: 0,
      isVirtualized: false,
    };
  }

  const safeViewport = sanitizeSize(viewportHeight);
  const threshold = Math.max(0, Math.floor(virtualizeThreshold));
  const shouldVirtualize = enabled && count > threshold;

  if (!shouldVirtualize) {
    return {
      startIndex: 0,
      endIndex: count,
      paddingTop: 0,
      paddingBottom: 0,
      totalSize,
      isVirtualized: false,
    };
  }

  const safeOverscan = Math.max(0, Math.floor(overscan));
  const maxScrollTop = Math.max(0, totalSize - safeViewport);
  const clampedScrollTop = Math.max(
    0,
    Math.min(Number.isFinite(scrollTop) ? scrollTop : 0, maxScrollTop),
  );
  const viewportEnd = clampedScrollTop + safeViewport;

  let visibleStart: number;
  let visibleEnd: number;

  if (layout.isFixed) {
    visibleStart = Math.min(
      count - 1,
      Math.floor(clampedScrollTop / layout.fixedSize),
    );
    visibleEnd = Math.min(count, Math.ceil(viewportEnd / layout.fixedSize));
  } else {
    const offsets = layout.offsets!;
    visibleStart = findStartIndex(offsets, count, clampedScrollTop);
    visibleEnd = findEndIndex(offsets, count, visibleStart, viewportEnd);
  }

  const startIndex = Math.max(0, visibleStart - safeOverscan);
  const endIndex = Math.min(count, visibleEnd + safeOverscan);
  const paddingTop = layout.getOffset(startIndex);
  const paddingBottom = Math.max(0, totalSize - layout.getOffset(endIndex));

  return {
    startIndex,
    endIndex,
    paddingTop,
    paddingBottom,
    totalSize,
    isVirtualized: true,
  };
}

/** Materializes positioned descriptors for the active `[startIndex, endIndex)` slice. */
export function computeVirtualItems(
  layout: VirtualWindowLayout,
  startIndex: number,
  endIndex: number,
): VirtualItem[] {
  const safeStart = Math.max(0, Math.min(layout.count, startIndex));
  const safeEnd = Math.max(safeStart, Math.min(layout.count, endIndex));
  const items: VirtualItem[] = new Array(safeEnd - safeStart);
  for (let i = safeStart; i < safeEnd; i++) {
    const start = layout.getOffset(i);
    const size = layout.getSize(i);
    items[i - safeStart] = {
      index: i,
      start,
      size,
      end: start + size,
    };
  }
  return items;
}

/**
 * Computes the target `scrollTop` to bring `index` into view, or `null` when
 * `align === "auto"` and the item is already completely visible.
 */
export function computeScrollToIndexOffset(params: {
  layout: VirtualWindowLayout;
  index: number;
  scrollTop: number;
  viewportHeight: number;
  align?: VirtualScrollAlign;
}): number | null {
  const { layout, scrollTop, viewportHeight, align = "auto" } = params;
  if (layout.count === 0) return null;

  const clampedIndex = Math.max(0, Math.min(layout.count - 1, Math.floor(params.index)));
  const safeViewport = sanitizeSize(viewportHeight);
  const currentScrollTop = Math.max(0, Number.isFinite(scrollTop) ? scrollTop : 0);
  const itemStart = layout.getOffset(clampedIndex);
  const itemSize = layout.getSize(clampedIndex);
  const itemEnd = itemStart + itemSize;
  const maxScrollTop = Math.max(0, layout.totalSize - safeViewport);

  let target: number;
  switch (align) {
    case "start":
      target = itemStart;
      break;
    case "end":
      target = itemEnd - safeViewport;
      break;
    case "center":
      target = itemStart - (safeViewport - itemSize) / 2;
      break;
    case "auto": {
      if (itemStart >= currentScrollTop && itemEnd <= currentScrollTop + safeViewport) {
        return null;
      }
      if (itemStart < currentScrollTop) {
        target = itemStart;
      } else {
        target = itemEnd - safeViewport;
      }
      break;
    }
  }

  return Math.max(0, Math.min(maxScrollTop, target));
}

/**
 * Computes the next committed `scrollTop` after a layout/threshold change so
 * React state always converges with the real DOM `scrollTop` (even when scrolling
 * inside a tall expanded row skipped intermediate commits) and respects container
 * vertical padding via `domScrollHeight` so the bottom edge is never clipped.
 */
export function reconcileScrollTopOnLayoutChange(params: {
  isVirtualized: boolean;
  totalSize: number;
  viewportHeight: number;
  currentScrollTop: number;
  domScrollTop: number | null;
  domScrollHeight?: number | null;
}): number {
  const {
    isVirtualized,
    totalSize,
    viewportHeight,
    currentScrollTop,
    domScrollTop,
    domScrollHeight = null,
  } = params;
  if (!isVirtualized) return 0;

  const safeViewport = sanitizeSize(viewportHeight);
  const layoutMaxScrollTop = Math.max(0, totalSize - safeViewport);
  const domMaxScrollTop =
    domScrollHeight !== null && Number.isFinite(domScrollHeight)
      ? Math.max(layoutMaxScrollTop, domScrollHeight - safeViewport)
      : layoutMaxScrollTop;

  if (domScrollTop !== null && Number.isFinite(domScrollTop)) {
    return Math.max(0, Math.min(domScrollTop, domMaxScrollTop));
  }

  const safeCurrent = Math.max(0, Number.isFinite(currentScrollTop) ? currentScrollTop : 0);
  return Math.min(safeCurrent, domMaxScrollTop);
}

/**
 * Decides whether entering or staying in the non-virtualized bypass path should
 * reset the container's DOM `scrollTop` to `0`. Resets when exiting
 * virtualization or clearing to an empty list, while preserving scroll position
 * for scrollable small lists (e.g. a growing Live Tail buffer under threshold).
 */
export function shouldResetDomScrollOnNonVirtualized(params: {
  wasVirtualized: boolean;
  count: number;
}): boolean {
  return params.wasVirtualized || sanitizeCount(params.count) === 0;
}

/**
 * Clamps an absolute vertical scroll offset against both the virtual layout
 * extent and the live DOM `scrollHeight`.
 */
export function computeClampedScrollOffset(params: {
  offset: number;
  totalSize: number;
  viewportHeight: number;
  domScrollHeight?: number | null;
}): number {
  const { offset, totalSize, viewportHeight, domScrollHeight = null } = params;
  const safeViewport = sanitizeSize(viewportHeight);
  const layoutMax = Math.max(0, totalSize - safeViewport);
  const domMax =
    domScrollHeight !== null && Number.isFinite(domScrollHeight)
      ? Math.max(layoutMax, domScrollHeight - safeViewport)
      : layoutMax;
  const safeOffset = Number.isFinite(offset) ? offset : 0;
  return Math.max(0, Math.min(safeOffset, domMax));
}

/**
 * Isolated per-`resetKey` measurement store synced synchronously in render so
 * newly mounted children of the next entity can record heights during commit
 * without being wiped by a later layout effect.
 */
export interface VirtualMeasureStore {
  resetKey: string | number | undefined;
  sizes: Map<string | number, number>;
}

export function syncMeasureStoreForResetKey(
  store: VirtualMeasureStore,
  nextResetKey: string | number | undefined,
): boolean {
  if (Object.is(store.resetKey, nextResetKey)) return false;
  store.resetKey = nextResetKey;
  store.sizes = new Map();
  return true;
}

/**
 * Decides whether a DOM scroll update should commit to React state.
 * Commits when the visible slice changes, when exiting virtualization with a
 * non-zero scrollTop, or when scrolling upward from the clamped list tail so
 * state never stays pinned at a stale high offset.
 */
export function shouldCommitScrollTop(params: {
  prevRange: VirtualRange;
  nextRange: VirtualRange;
  prevScrollTop: number;
  nextScrollTop: number;
  count: number;
}): boolean {
  const { prevRange, nextRange, prevScrollTop, nextScrollTop, count } = params;
  if (
    nextRange.startIndex !== prevRange.startIndex ||
    nextRange.endIndex !== prevRange.endIndex ||
    nextRange.isVirtualized !== prevRange.isVirtualized
  ) {
    return true;
  }
  if (!nextRange.isVirtualized && prevScrollTop !== 0) {
    return true;
  }
  if (nextScrollTop < prevScrollTop && prevRange.endIndex === count) {
    return true;
  }
  return false;
}

/**
 * Evicts stale entries from the measured-height cache when the item list changes.
 * Returns `true` when eviction mutated keys that affect the active layout.
 */
export function pruneMeasuredSizes(
  cache: Map<string | number, number>,
  rawCount: number,
  getItemKey?: (index: number) => string | number,
): boolean {
  if (cache.size === 0) return false;
  const count = sanitizeCount(rawCount);

  if (count === 0) {
    cache.clear();
    return true;
  }

  if (!getItemKey) {
    let evicted = false;
    for (const key of cache.keys()) {
      if (typeof key === "number" && key >= count) {
        cache.delete(key);
        evicted = true;
      }
    }
    return evicted;
  }

  if (cache.size <= Math.max(256, count * 2)) return false;
  const activeKeys = new Set<string | number>();
  for (let i = 0; i < count; i++) {
    activeKeys.add(getItemKey(i));
  }
  let evicted = false;
  for (const key of cache.keys()) {
    if (!activeKeys.has(key)) {
      cache.delete(key);
      evicted = true;
    }
  }
  return evicted;
}

export interface UseVirtualWindowOptions {
  count: number;
  estimateSize: number | ((index: number) => number);
  overscan?: number;
  /** Render all rows directly without virtualization when `count <= threshold`. Default 80. */
  virtualizeThreshold?: number;
  /** Viewport height fallback (px) before DOM measurement or during SSR. Default 640. */
  defaultViewportHeight?: number;
  /** Explicitly toggle virtualization. Default true. */
  enabled?: boolean;
  /**
   * Controls above-viewport height delta compensation:
   * - `"auto"` (default): respects native CSS scroll anchoring when supported and active.
   * - `"deferred"`: always bypasses native scroll anchoring detection and defers JS
   *   compensation until user scrolling completes (use when container sets `overflow-anchor: none`).
   */
  scrollAnchoring?: VirtualScrollAnchoring;
  /** Stable key per item used to cache measured variable heights. */
  getItemKey?: (index: number) => string | number;
  /**
   * Optional resolver mapping an element's `data-virtual-key` attribute to its
   * current 0-based index, allowing memoized row components to omit a changing
   * `index` prop across leading trims while still participating in height measurement.
   */
  getIndexByKey?: (key: string) => number;
  /**
   * Optional identity token (e.g. `trace.traceID`). Whenever `resetKey` changes,
   * clears measured height caches and resets scrollTop to 0.
   */
  resetKey?: string | number;
  /**
   * Optional callback invoked synchronously when an active user scroll settles,
   * right after any deferred scroll correction has been applied and `flushScroll()` runs.
   * Receives the actual applied `scrollTop` delta (`after - before`), or `0`.
   */
  onUserScrollEnd?: (appliedDelta: number) => void;
}

export interface UseVirtualWindowResult extends VirtualRange {
  /** Attach to the scrollable container element. */
  scrollRef: RefCallback<HTMLElement>;
  /**
   * Optional ref callback for the inner content wrapper inside `scrollRef`.
   * When attached, freezes `scrollHeight` during active scrollbar thumb drags
   * so Chromium does not swallow mousemove steps on mid-drag height mutations.
   */
  scrollContentRef: RefCallback<HTMLElement>;
  /**
   * Optional ref callback for variable-height row elements.
   * Each observed element must carry `data-virtual-index={item.index}` or
   * `data-virtual-key={key}` paired with `getIndexByKey`.
   */
  measureElement: RefCallback<HTMLElement>;
  items: VirtualItem[];
  getOffset: (index: number) => number;
  /** Returns whether a non-programmatic or smooth scroll is currently in flight. */
  isUserScrolling: () => boolean;
  /** Returns whether the user is actively dragging the scrollbar thumb. */
  isScrollbarDragging: () => boolean;
  /** Returns whether a user/smooth scroll or scrollbar drag is actively in motion (excludes post-`scrollend` confirmation quiesce). */
  isScrollInMotion: () => boolean;
  /** Accumulates a signed `scrollTop` correction to apply once the active user scroll settles. */
  deferScrollCorrection: (delta: number) => void;
  scrollToIndex: (
    index: number,
    options?: { align?: VirtualScrollAlign; behavior?: ScrollBehavior },
  ) => void;
  scrollToOffset: (
    offset: number,
    options?: { behavior?: ScrollBehavior },
  ) => void;
}

/** Fallback delay (ms) to end an active user scroll on engines without `scrollend` or synthetic scroll events. */
const SCROLL_END_FALLBACK_MS = 400;
/** Short quiesce delay (ms) after `scrollend` so stale programmatic or inter-wheel `scrollend` events on WebKit cannot cancel an active scroll animation. */
const SCROLL_END_CONFIRM_MS = 100;
/** Delay (ms) after releasing a scrollbar thumb drag to finish user scroll even if `scrollend` already fired. */
const SCROLLBAR_DRAG_END_MS = 50;

export interface ScrollEndTimerHost {
  setTimeout: (callback: () => void, delayMs: number) => number;
  clearTimeout: (id: number) => void;
}

export type UserScrollPhase = "idle" | "active" | "confirming";

export interface UserScrollEndController {
  markUserActivity: () => void;
  onScrollEnd: (scrollTop?: number) => void;
  scheduleScrollbarDragEnd: () => void;
  finishNow: () => void;
  isInMotion: () => boolean;
  isSamePositionConfirmScroll: (scrollTop: number) => boolean;
  dispose: () => void;
}

export function createUserScrollEndController(params: {
  isUserScrolling: () => boolean;
  isScrollbarDragging: () => boolean;
  hasPendingCorrection: () => boolean;
  clearPendingCorrection: () => void;
  onFinishUserScroll: () => void;
  timers?: ScrollEndTimerHost | null;
}): UserScrollEndController {
  let timerId: number | null = null;
  let phase: UserScrollPhase = "idle";
  let confirmScrollTop: number | null = null;
  const clearTimer = () => {
    if (timerId !== null) {
      params.timers?.clearTimeout(timerId);
      timerId = null;
    }
  };
  const finishNow = () => {
    if (params.isScrollbarDragging()) {
      params.clearPendingCorrection();
      return;
    }
    clearTimer();
    phase = "idle";
    confirmScrollTop = null;
    params.onFinishUserScroll();
  };
  const schedule = (delayMs: number) => {
    if (!params.timers) {
      finishNow();
      return;
    }
    clearTimer();
    timerId = params.timers.setTimeout(finishNow, delayMs);
  };
  return {
    markUserActivity: () => {
      phase = "active";
      confirmScrollTop = null;
      if (!params.timers) return;
      clearTimer();
      timerId = params.timers.setTimeout(finishNow, SCROLL_END_FALLBACK_MS);
    },
    onScrollEnd: (scrollTop?: number) => {
      if (params.isScrollbarDragging()) {
        params.clearPendingCorrection();
        return;
      }
      if (!params.isUserScrolling() && !params.hasPendingCorrection()) {
        return;
      }
      phase = "confirming";
      confirmScrollTop =
        typeof scrollTop === "number" && Number.isFinite(scrollTop) ? scrollTop : null;
      schedule(SCROLL_END_CONFIRM_MS);
    },
    scheduleScrollbarDragEnd: () => {
      phase = "confirming";
      confirmScrollTop = null;
      schedule(SCROLLBAR_DRAG_END_MS);
    },
    finishNow,
    isInMotion: () => phase === "active" || params.isScrollbarDragging(),
    isSamePositionConfirmScroll: (scrollTop: number) =>
      phase === "confirming" &&
      confirmScrollTop !== null &&
      Math.abs(scrollTop - confirmScrollTop) <= 0.5,
    dispose: () => {
      clearTimer();
      phase = "idle";
      confirmScrollTop = null;
    },
  };
}

export type VirtualScrollAnchoring = "auto" | "deferred";

export type ScrollCorrectionAction = "skip" | "defer" | "apply";

/**
 * Resolves whether native CSS scroll anchoring should suppress JS compensation.
 * `"deferred"` mode always returns `false` so engines like WebKit 27.2 (which
 * report `CSS.supports("overflow-anchor", "auto") === true` yet still interrupt
 * scroll animations) use the deterministic JS deferred path instead.
 */
export function resolveHasNativeScrollAnchoring(params: {
  mode: VirtualScrollAnchoring;
  supportsOverflowAnchor: boolean;
  computedOverflowAnchor: string;
}): boolean {
  if (params.mode === "deferred") return false;
  return params.supportsOverflowAnchor && params.computedOverflowAnchor !== "none";
}

/**
 * Decides how to handle a measured above-viewport height delta (`delta`):
 * - `skip` when zero, container has no height, scrollbar thumb drag is active,
 *   or native CSS scroll anchoring is active (so the browser adjusts scrollTop
 *   atomically without cancelling smooth scroll animations or double-adjusting).
 * - `defer` when native scroll anchoring is unavailable/disabled and a user
 *   scroll is currently active (defer until `scrollend` / fallback timeout).
 * - `apply` when native scroll anchoring is unavailable/disabled and idle.
 */
export function decideScrollCorrectionAction(params: {
  delta: number;
  viewportHeight: number;
  hasNativeScrollAnchoring: boolean;
  isUserScrolling: boolean;
  isScrollbarDragging?: boolean;
}): ScrollCorrectionAction {
  const {
    delta,
    viewportHeight,
    hasNativeScrollAnchoring,
    isUserScrolling,
    isScrollbarDragging = false,
  } = params;
  if (delta === 0 || !Number.isFinite(delta) || viewportHeight <= 0) {
    return "skip";
  }
  if (hasNativeScrollAnchoring || isScrollbarDragging) {
    return "skip";
  }
  return isUserScrolling ? "defer" : "apply";
}

/**
 * Guards deferred height-delta compensation so it never pulls the viewport off
 * the top or bottom edge or jumps during/after a scrollbar thumb drag.
 */
export function shouldApplyDeferredScrollCorrection(params: {
  deferred: number;
  scrollTop: number;
  scrollHeight: number;
  clientHeight: number;
  isScrollbarDragging: boolean;
}): boolean {
  const { deferred, scrollTop, scrollHeight, clientHeight, isScrollbarDragging } = params;
  if (
    isScrollbarDragging ||
    deferred === 0 ||
    !Number.isFinite(deferred) ||
    clientHeight <= 0
  ) {
    return false;
  }
  if (scrollTop <= 1) return false;
  const atBottom = scrollHeight - scrollTop - clientHeight <= 1;
  if (atBottom && deferred < 0) return false;
  return true;
}

function elementHasNativeScrollAnchoring(
  el: HTMLElement,
  mode: VirtualScrollAnchoring,
): boolean {
  if (mode === "deferred") return false;
  if (
    typeof window === "undefined" ||
    typeof CSS === "undefined" ||
    typeof CSS.supports !== "function"
  ) {
    return false;
  }
  return resolveHasNativeScrollAnchoring({
    mode,
    supportsOverflowAnchor: CSS.supports("overflow-anchor", "auto"),
    computedOverflowAnchor: window.getComputedStyle(el).overflowAnchor,
  });
}

function isPointerOnScrollbar(el: HTMLElement, event: MouseEvent): boolean {
  if (event.button !== 0 || event.target !== el) return false;
  if (el.scrollHeight <= el.clientHeight + 1) return false;
  const rect = el.getBoundingClientRect();
  const verticalTrackWidth = el.offsetWidth - el.clientWidth - el.clientLeft;
  const isRtl =
    typeof window !== "undefined" &&
    window.getComputedStyle(el).direction === "rtl";
  if (verticalTrackWidth > 0) {
    return isRtl
      ? event.clientX >= rect.left &&
          event.clientX <= rect.left + el.clientLeft + verticalTrackWidth
      : event.clientX >= rect.left + el.clientLeft + el.clientWidth &&
          event.clientX <= rect.right;
  }
  // Overlay scrollbar fallback: treat clicks within 18px of the inline-end edge as thumb drags.
  const overlayEdgePx = 18;
  return isRtl
    ? event.clientX >= rect.left && event.clientX <= rect.left + overlayEdgePx
    : event.clientX >= rect.right - overlayEdgePx && event.clientX <= rect.right;
}

const useIsomorphicLayoutEffect =
  typeof window !== "undefined" ? useLayoutEffect : useEffect;

export interface MeasurableVirtualElement {
  dataset: { virtualIndex?: string; virtualKey?: string };
  getBoundingClientRect(): { height: number };
}

/**
 * Records one mounted row element's measured DOM height against the current
 * `layout`, `getItemKey`, `resetKey`, and `scrollTop`. Returns `0` when the
 * height is unchanged within `MEASURE_TOLERANCE_PX`, a signed px delta when an
 * above-viewport row changed height and requires scrollTop correction, or
 * `Number.EPSILON` when a height changed without scrollTop adjustment.
 */
export function recordVirtualElementHeight(params: {
  el: MeasurableVirtualElement;
  store: VirtualMeasureStore;
  resetKey: string | number | undefined;
  layout: VirtualWindowLayout;
  scrollTop: number;
  getItemKey?: (index: number) => string | number;
  getIndexByKey?: (key: string) => number;
}): number {
  const { el, store, resetKey, layout, scrollTop, getItemKey, getIndexByKey } = params;
  syncMeasureStoreForResetKey(store, resetKey);
  let index: number;
  if (el.dataset.virtualKey !== undefined && getIndexByKey) {
    index = getIndexByKey(el.dataset.virtualKey);
  } else if (el.dataset.virtualIndex !== undefined) {
    index = Number(el.dataset.virtualIndex);
  } else {
    return 0;
  }
  if (!Number.isInteger(index) || index < 0 || index >= layout.count) {
    return 0;
  }

  const rawHeight = el.getBoundingClientRect().height;
  if (!Number.isFinite(rawHeight) || rawHeight <= 0) return 0;
  const height = Math.round(rawHeight * 2) / 2;

  const sizes = store.sizes;
  const key = getItemKey ? getItemKey(index) : index;
  const prevSize = layout.getSize(index);
  const cachedSize = sizes.get(key);
  if (cachedSize !== undefined && Math.abs(cachedSize - height) <= MEASURE_TOLERANCE_PX) {
    return 0;
  }
  if (cachedSize === undefined && Math.abs(prevSize - height) <= MEASURE_TOLERANCE_PX) {
    // Preserve the O(1) fixed-height fast path while unexpanded rows match estimate within deadband.
    if (!layout.isFixed) {
      sizes.set(key, height);
    }
    return 0;
  }

  const delta = height - prevSize;
  sizes.set(key, height);

  const itemEnd = layout.getOffset(index) + prevSize;
  if (itemEnd <= scrollTop && Math.abs(delta) >= 1) {
    return delta;
  }
  return Number.EPSILON; // Signal a height change without scrollTop adjustment.
}

/**
 * Drains elements queued by child `ref={measureElement}` callbacks during the
 * commit phase, measuring them once parent layout-effect state (`layout`,
 * `getItemKey`, `resetKey`, `scrollTop`) is synchronized.
 */
export function flushPendingVirtualMeasurements(params: {
  pendingElements: Set<MeasurableVirtualElement>;
  store: VirtualMeasureStore;
  resetKey: string | number | undefined;
  layout: VirtualWindowLayout;
  scrollTop: number;
  getItemKey?: (index: number) => string | number;
  getIndexByKey?: (key: string) => number;
}): { changed: boolean; scrollCorrection: number } {
  const {
    pendingElements,
    store,
    resetKey,
    layout,
    scrollTop,
    getItemKey,
    getIndexByKey,
  } = params;
  if (pendingElements.size === 0) {
    return { changed: false, scrollCorrection: 0 };
  }
  const elements = Array.from(pendingElements);
  pendingElements.clear();

  let changed = false;
  let scrollCorrection = 0;
  for (const el of elements) {
    const result = recordVirtualElementHeight({
      el,
      store,
      resetKey,
      layout,
      scrollTop,
      getItemKey,
      getIndexByKey,
    });
    if (result !== 0) {
      changed = true;
      if (result !== Number.EPSILON) {
        scrollCorrection += result;
      }
    }
  }
  return { changed, scrollCorrection };
}

const EMPTY_MEASURED_SIZES: ReadonlyMap<string | number, number> = new Map();

export function useVirtualWindow({
  count,
  estimateSize,
  overscan = DEFAULT_OVERSCAN,
  virtualizeThreshold = DEFAULT_VIRTUALIZE_THRESHOLD,
  defaultViewportHeight = DEFAULT_VIEWPORT_HEIGHT,
  enabled = true,
  scrollAnchoring = "auto",
  getItemKey,
  getIndexByKey,
  resetKey,
  onUserScrollEnd,
}: UseVirtualWindowOptions): UseVirtualWindowResult {
  const [scrollElement, setScrollElement] = useState<HTMLElement | null>(null);
  const scrollElementRef = useRef<HTMLElement | null>(null);
  const scrollContentElementRef = useRef<HTMLElement | null>(null);
  const scrollTopRef = useRef(0);
  const [scrollTop, setScrollTop] = useState(0);
  const [viewportHeight, setViewportHeight] = useState(() =>
    sanitizeSize(defaultViewportHeight),
  );
  // Immutable snapshot of measured heights scoped by `resetKey` so render stays
  // pure while layout effects and ResizeObserver record into `measureStoreRef`.
  const [measuredState, setMeasuredState] = useState<{
    resetKey: string | number | undefined;
    sizes: ReadonlyMap<string | number, number>;
  }>(() => ({ resetKey, sizes: EMPTY_MEASURED_SIZES }));
  const [trackedResetKey, setTrackedResetKey] = useState(resetKey);
  const resetChangedInRender = !Object.is(trackedResetKey, resetKey);
  if (resetChangedInRender) {
    setTrackedResetKey(resetKey);
    if (scrollTop !== 0) {
      setScrollTop(0);
    }
  }
  const effectiveScrollTop = resetChangedInRender ? 0 : scrollTop;
  const activeMeasuredSizes =
    Object.is(measuredState.resetKey, resetKey) && measuredState.sizes.size > 0
      ? measuredState.sizes
      : undefined;

  const measureStoreRef = useRef<VirtualMeasureStore>({
    resetKey,
    sizes: new Map(),
  });
  const committedScrollTopRef = useRef(effectiveScrollTop);
  const getItemKeyRef = useRef(getItemKey);
  const getIndexByKeyRef = useRef(getIndexByKey);
  const resetKeyRef = useRef(resetKey);
  const prevLayoutResetKeyRef = useRef(resetKey);
  const prevLayoutVirtualizedRef = useRef(false);
  const mountedElementsRef = useRef<Set<HTMLElement>>(new Set());
  const pendingElementsRef = useRef<Set<HTMLElement>>(new Set());
  const scrollAnchoringRef = useRef<VirtualScrollAnchoring>(scrollAnchoring);
  const scrollbarDragActiveRef = useRef(false);
  const dragReleasePendingRef = useRef(false);
  const pendingMeasuredFlushRef = useRef(false);
  const dragPinnedBottomRef = useRef(false);
  const userScrollActiveRef = useRef(false);
  const expectedProgrammaticTopRef = useRef<number | null>(null);
  const pendingScrollCorrectionRef = useRef(0);
  const onUserScrollEndRef = useRef(onUserScrollEnd);
  const scrollEndControllerRef = useRef<UserScrollEndController | null>(null);

  const applyScrollCorrection = useCallback((el: HTMLElement | null, delta: number) => {
    if (!el || delta === 0) return;
    const action = decideScrollCorrectionAction({
      delta,
      viewportHeight: el.clientHeight,
      hasNativeScrollAnchoring: elementHasNativeScrollAnchoring(
        el,
        scrollAnchoringRef.current,
      ),
      isUserScrolling: userScrollActiveRef.current,
      isScrollbarDragging:
        scrollbarDragActiveRef.current || dragReleasePendingRef.current,
    });
    if (action === "skip") return;
    if (action === "defer") {
      pendingScrollCorrectionRef.current += delta;
      return;
    }
    const before = el.scrollTop;
    const nextTop = Math.max(0, before + delta);
    el.scrollTop = nextTop;
    const after = el.scrollTop;
    scrollTopRef.current = after;
    if (Math.abs(after - before) > 0.5) {
      expectedProgrammaticTopRef.current = after;
    }
  }, []);

  const layout = useMemo(
    () => buildVirtualLayout(count, estimateSize, activeMeasuredSizes, getItemKey),
    [count, estimateSize, getItemKey, activeMeasuredSizes],
  );
  const layoutRef = useRef(layout);

  const range = useMemo(
    () =>
      computeVirtualRange({
        layout,
        scrollTop: effectiveScrollTop,
        viewportHeight,
        overscan,
        virtualizeThreshold,
        enabled,
      }),
    [layout, effectiveScrollTop, viewportHeight, overscan, virtualizeThreshold, enabled],
  );
  const rangeRef = useRef(range);
  const viewportHeightRef = useRef(viewportHeight);
  const overscanRef = useRef(overscan);
  const thresholdRef = useRef(virtualizeThreshold);
  const enabledRef = useRef(enabled);

  // Unified pre-paint commit sync:
  // React runs child `ref={measureElement}` callbacks depth-first before this
  // parent layout effect. Sync `resetKey`, `layoutRef`, `getItemKeyRef`, and
  // `scrollTopRef` first, then flush all pending row elements in one batch so
  // measurements always target the current render's keys and layout.
  useIsomorphicLayoutEffect(() => {
    const resetChanged = !Object.is(prevLayoutResetKeyRef.current, resetKey);
    if (resetChanged) {
      prevLayoutResetKeyRef.current = resetKey;
      syncMeasureStoreForResetKey(measureStoreRef.current, resetKey);
      scrollTopRef.current = 0;
      if (scrollElementRef.current) {
        scrollElementRef.current.scrollTop = 0;
      }
      setScrollTop((prev) => (prev === 0 ? prev : 0));
      for (const el of mountedElementsRef.current) {
        pendingElementsRef.current.add(el);
      }
    }

    committedScrollTopRef.current = effectiveScrollTop;
    getItemKeyRef.current = getItemKey;
    getIndexByKeyRef.current = getIndexByKey;
    layoutRef.current = layout;
    rangeRef.current = range;
    viewportHeightRef.current = viewportHeight;
    overscanRef.current = overscan;
    thresholdRef.current = virtualizeThreshold;
    enabledRef.current = enabled;
    scrollAnchoringRef.current = scrollAnchoring;
    resetKeyRef.current = resetKey;
    onUserScrollEndRef.current = onUserScrollEnd;

    if (pendingElementsRef.current.size > 0) {
      const { changed, scrollCorrection } = flushPendingVirtualMeasurements({
        pendingElements: pendingElementsRef.current,
        store: measureStoreRef.current,
        resetKey,
        layout,
        scrollTop: scrollTopRef.current,
        getItemKey,
        getIndexByKey,
      });
      if (scrollCorrection !== 0) {
        applyScrollCorrection(scrollElementRef.current, scrollCorrection);
      }
      if (changed) {
        if (scrollbarDragActiveRef.current || dragReleasePendingRef.current) {
          pendingMeasuredFlushRef.current = true;
        } else {
          setMeasuredState({
            resetKey,
            sizes: new Map(measureStoreRef.current.sizes),
          });
        }
      }
    }
  });

  const items = useMemo(
    () => computeVirtualItems(layout, range.startIndex, range.endIndex),
    [layout, range.startIndex, range.endIndex],
  );

  const scrollRef = useCallback<RefCallback<HTMLElement>>((node) => {
    scrollElementRef.current = node;
    setScrollElement(node);
  }, []);

  const scrollContentRef = useCallback<RefCallback<HTMLElement>>((node) => {
    scrollContentElementRef.current = node;
  }, []);

  // Track container scroll position and viewport height.
  useIsomorphicLayoutEffect(() => {
    const el = scrollElement;
    if (!el) {
      scrollTopRef.current = 0;
      setScrollTop((prev) => (prev === 0 ? prev : 0));
      return;
    }

    const initialTop = el.scrollTop;
    scrollTopRef.current = initialTop;
    setScrollTop((prev) => (prev === initialTop ? prev : initialTop));

    const syncViewport = () => {
      const nextHeight = el.clientHeight;
      if (nextHeight > 0 && Math.abs(nextHeight - viewportHeightRef.current) >= 1) {
        viewportHeightRef.current = nextHeight;
        setViewportHeight(nextHeight);
      }
    };

    syncViewport();

    let rafId: number | null = null;
    let dragHeightFrozen = false;
    const flushScroll = () => {
      rafId = null;
      const nextScrollTop = el.scrollTop;
      scrollTopRef.current = nextScrollTop;
      const prevRange = rangeRef.current;
      const nextRange = computeVirtualRange({
        layout: layoutRef.current,
        scrollTop: nextScrollTop,
        viewportHeight: viewportHeightRef.current,
        overscan: overscanRef.current,
        virtualizeThreshold: thresholdRef.current,
        enabled: enabledRef.current,
      });
      if (
        shouldCommitScrollTop({
          prevRange,
          nextRange,
          prevScrollTop: committedScrollTopRef.current,
          nextScrollTop,
          count: layoutRef.current.count,
        })
      ) {
        const committed = !nextRange.isVirtualized ? 0 : nextScrollTop;
        setScrollTop((prev) => (prev === committed ? prev : committed));
      }
    };

    const unfreezeDragContent = () => {
      dragHeightFrozen = false;
      const contentEl = scrollContentElementRef.current;
      if (!contentEl) return;
      contentEl.style.height = "";
    };

    const settlePendingDragRelease = () => {
      if (!dragReleasePendingRef.current) return;
      dragReleasePendingRef.current = false;
      unfreezeDragContent();
      if (pendingMeasuredFlushRef.current) {
        pendingMeasuredFlushRef.current = false;
        setMeasuredState({
          resetKey: resetKeyRef.current,
          sizes: new Map(measureStoreRef.current.sizes),
        });
      }
    };

    const scrollEndController = createUserScrollEndController({
      isUserScrolling: () => userScrollActiveRef.current,
      isScrollbarDragging: () => scrollbarDragActiveRef.current,
      hasPendingCorrection: () => pendingScrollCorrectionRef.current !== 0,
      clearPendingCorrection: () => {
        pendingScrollCorrectionRef.current = 0;
      },
      onFinishUserScroll: () => {
        if (dragReleasePendingRef.current) {
          const wasAtBottom = el.scrollHeight - el.scrollTop - el.clientHeight <= 2;
          dragReleasePendingRef.current = false;
          pendingScrollCorrectionRef.current = 0;
          unfreezeDragContent();
          dragPinnedBottomRef.current = wasAtBottom;
          if (wasAtBottom) {
            const before = el.scrollTop;
            const bottomTop = Math.max(0, el.scrollHeight - el.clientHeight);
            if (Math.abs(before - bottomTop) > 0.5) {
              el.scrollTop = bottomTop;
              const after = el.scrollTop;
              scrollTopRef.current = after;
              if (Math.abs(after - before) > 0.5) {
                expectedProgrammaticTopRef.current = after;
              }
              flushScroll();
            }
          }
          const willFlush = pendingMeasuredFlushRef.current;
          if (willFlush) {
            pendingMeasuredFlushRef.current = false;
            setMeasuredState({
              resetKey: resetKeyRef.current,
              sizes: new Map(measureStoreRef.current.sizes),
            });
          }
          if (wasAtBottom || willFlush) {
            userScrollActiveRef.current = true;
            scrollEndController.scheduleScrollbarDragEnd();
            return;
          }
        }
        userScrollActiveRef.current = false;
        dragPinnedBottomRef.current = false;
        const deferred = pendingScrollCorrectionRef.current;
        pendingScrollCorrectionRef.current = 0;
        let appliedDelta = 0;
        if (
          shouldApplyDeferredScrollCorrection({
            deferred,
            scrollTop: el.scrollTop,
            scrollHeight: el.scrollHeight,
            clientHeight: el.clientHeight,
            isScrollbarDragging:
              scrollbarDragActiveRef.current || dragReleasePendingRef.current,
          })
        ) {
          const before = el.scrollTop;
          const nextTop = Math.max(0, before + deferred);
          el.scrollTop = nextTop;
          const after = el.scrollTop;
          appliedDelta = after - before;
          scrollTopRef.current = after;
          if (Math.abs(appliedDelta) > 0.5) {
            expectedProgrammaticTopRef.current = after;
          }
          flushScroll();
        }
        onUserScrollEndRef.current?.(appliedDelta);
      },
      timers:
        typeof window !== "undefined"
          ? {
              setTimeout: (cb, ms) => window.setTimeout(cb, ms),
              clearTimeout: (id) => window.clearTimeout(id),
            }
          : null,
    });
    scrollEndControllerRef.current = scrollEndController;

    const handleMouseDown = (event: MouseEvent) => {
      settlePendingDragRelease();
      if (!isPointerOnScrollbar(el, event)) return;
      scrollbarDragActiveRef.current = true;
      userScrollActiveRef.current = true;
      pendingScrollCorrectionRef.current = 0;
      dragPinnedBottomRef.current = false;
      dragHeightFrozen = false;
      scrollEndController.markUserActivity();
    };

    const endScrollbarDrag = () => {
      if (!scrollbarDragActiveRef.current) return;
      scrollbarDragActiveRef.current = false;
      dragReleasePendingRef.current = true;
      pendingScrollCorrectionRef.current = 0;
      dragPinnedBottomRef.current = false;
      scrollEndController.scheduleScrollbarDragEnd();
    };

    const handleUserWheel = () => {
      settlePendingDragRelease();
      expectedProgrammaticTopRef.current = null;
      dragPinnedBottomRef.current = false;
      userScrollActiveRef.current = true;
      scrollEndController.markUserActivity();
    };

    const handleUserKeyDown = (event: KeyboardEvent) => {
      if (event.altKey || event.ctrlKey || event.metaKey) return;
      if (event.key === "Home" || event.key === "End") {
        settlePendingDragRelease();
        return;
      }
      if (
        event.key === "ArrowUp" ||
        event.key === "ArrowDown" ||
        event.key === "PageUp" ||
        event.key === "PageDown" ||
        event.key === " "
      ) {
        settlePendingDragRelease();
        expectedProgrammaticTopRef.current = null;
        dragPinnedBottomRef.current = false;
        userScrollActiveRef.current = true;
        scrollEndController.markUserActivity();
      }
    };

    const handleScroll = () => {
      const curTop = el.scrollTop;
      scrollTopRef.current = curTop;
      if ((scrollbarDragActiveRef.current || dragReleasePendingRef.current) && !dragHeightFrozen) {
        const contentEl = scrollContentElementRef.current;
        if (contentEl && el.scrollHeight > el.clientHeight) {
          contentEl.style.height = `${el.scrollHeight}px`;
        }
        dragHeightFrozen = true;
      }
      if (dragReleasePendingRef.current) {
        expectedProgrammaticTopRef.current = null;
        scrollEndController.scheduleScrollbarDragEnd();
      } else if (
        expectedProgrammaticTopRef.current !== null &&
        Math.abs(curTop - expectedProgrammaticTopRef.current) <= 1.5
      ) {
        expectedProgrammaticTopRef.current = null;
      } else if (
        userScrollActiveRef.current &&
        scrollEndController.isSamePositionConfirmScroll(curTop)
      ) {
        // Chromium can dispatch the final frame's `scroll` event immediately after
        // `scrollend` at the exact same `scrollTop`. Keep the `confirming` phase and
        // `SCROLL_END_CONFIRM_MS` timer intact instead of falling back to 400ms.
        expectedProgrammaticTopRef.current = null;
      } else {
        expectedProgrammaticTopRef.current = null;
        dragPinnedBottomRef.current = false;
        userScrollActiveRef.current = true;
        scrollEndController.markUserActivity();
      }
      if (typeof requestAnimationFrame === "undefined") {
        flushScroll();
        return;
      }
      if (rafId === null) {
        rafId = requestAnimationFrame(flushScroll);
      }
    };

    const handleScrollEnd = () => {
      if (dragReleasePendingRef.current) {
        scrollEndController.scheduleScrollbarDragEnd();
        return;
      }
      scrollEndController.onScrollEnd(el.scrollTop);
    };

    el.addEventListener("scroll", handleScroll, { passive: true });
    el.addEventListener("scrollend", handleScrollEnd, { passive: true });
    el.addEventListener("wheel", handleUserWheel, { passive: true });
    el.addEventListener("keydown", handleUserKeyDown, { passive: true });
    el.addEventListener("mousedown", handleMouseDown, { passive: true });
    window.addEventListener("mouseup", endScrollbarDrag, { passive: true });
    window.addEventListener("pointerup", endScrollbarDrag, { passive: true });
    window.addEventListener("blur", endScrollbarDrag, { passive: true });

    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(syncViewport);
      observer.observe(el);
    }

    return () => {
      el.removeEventListener("scroll", handleScroll);
      el.removeEventListener("scrollend", handleScrollEnd);
      el.removeEventListener("wheel", handleUserWheel);
      el.removeEventListener("keydown", handleUserKeyDown);
      el.removeEventListener("mousedown", handleMouseDown);
      window.removeEventListener("mouseup", endScrollbarDrag);
      window.removeEventListener("pointerup", endScrollbarDrag);
      window.removeEventListener("blur", endScrollbarDrag);
      scrollEndControllerRef.current = null;
      scrollEndController.dispose();
      unfreezeDragContent();
      scrollbarDragActiveRef.current = false;
      dragReleasePendingRef.current = false;
      pendingMeasuredFlushRef.current = false;
      dragPinnedBottomRef.current = false;
      userScrollActiveRef.current = false;
      pendingScrollCorrectionRef.current = 0;
      expectedProgrammaticTopRef.current = null;
      if (rafId !== null && typeof cancelAnimationFrame !== "undefined") {
        cancelAnimationFrame(rafId);
      }
      observer?.disconnect();
    };
  }, [scrollElement]);

  // Keep committed scrollTop synchronized with the real DOM scrollTop whenever
  // layout/height changes (e.g. collapsing a tall expanded row or shrinking list).
  useIsomorphicLayoutEffect(() => {
    const isVirtualized =
      enabled && layout.count > Math.max(0, Math.floor(virtualizeThreshold));
    const el = scrollElementRef.current;
    const effectiveViewport = el && el.clientHeight > 0 ? el.clientHeight : viewportHeight;
    const domScrollHeight = el ? el.scrollHeight : null;
    const nextTop = reconcileScrollTopOnLayoutChange({
      isVirtualized,
      totalSize: layout.totalSize,
      viewportHeight: effectiveViewport,
      currentScrollTop: committedScrollTopRef.current,
      domScrollTop: el ? el.scrollTop : null,
      domScrollHeight,
    });
    const wasVirtualized = prevLayoutVirtualizedRef.current;
    prevLayoutVirtualizedRef.current = isVirtualized;
    if (!isVirtualized) {
      if (shouldResetDomScrollOnNonVirtualized({ wasVirtualized, count: layout.count })) {
        scrollTopRef.current = 0;
        if (el && el.scrollTop !== 0) el.scrollTop = 0;
      } else if (el) {
        scrollTopRef.current = el.scrollTop;
      }
      setScrollTop((prev) => (prev === 0 ? prev : 0));
      return;
    }
    const safeViewport = sanitizeSize(effectiveViewport);
    const layoutMaxScrollTop = Math.max(0, layout.totalSize - safeViewport);
    const domMaxScrollTop =
      el && Number.isFinite(el.scrollHeight)
        ? Math.max(layoutMaxScrollTop, el.scrollHeight - safeViewport)
        : layoutMaxScrollTop;
    if (
      dragPinnedBottomRef.current &&
      el &&
      !scrollbarDragActiveRef.current &&
      !dragReleasePendingRef.current
    ) {
      const before = el.scrollTop;
      const bottomTop = Math.max(0, el.scrollHeight - el.clientHeight);
      if (Math.abs(before - bottomTop) > 0.5) {
        el.scrollTop = bottomTop;
        const after = el.scrollTop;
        scrollTopRef.current = after;
        if (Math.abs(after - before) > 0.5) {
          expectedProgrammaticTopRef.current = after;
        }
        setScrollTop(after);
        return;
      }
    }
    if (el && el.scrollTop > domMaxScrollTop) {
      el.scrollTop = nextTop;
    }
    if (nextTop !== committedScrollTopRef.current) {
      scrollTopRef.current = nextTop;
      setScrollTop(nextTop);
    }
  }, [layout, viewportHeight, virtualizeThreshold, enabled]);

  // Keep cached measured sizes consistent when the underlying item set changes.
  useEffect(() => {
    syncMeasureStoreForResetKey(measureStoreRef.current, resetKey);
    if (!pruneMeasuredSizes(measureStoreRef.current.sizes, count, getItemKey)) {
      return;
    }
    let cancelled = false;
    const snapshot = new Map(measureStoreRef.current.sizes);
    queueMicrotask(() => {
      if (cancelled) return;
      setMeasuredState((prev) =>
        Object.is(prev.resetKey, resetKey)
          ? { resetKey, sizes: snapshot }
          : prev,
      );
    });
    return () => {
      cancelled = true;
    };
  }, [count, getItemKey, resetKey]);

  // Single shared ResizeObserver for variable-height rows.
  const itemObserverRef = useRef<ResizeObserver | null>(null);

  useEffect(() => {
    return () => {
      itemObserverRef.current?.disconnect();
      itemObserverRef.current = null;
    };
  }, []);

  const ensureItemObserver = useCallback((): ResizeObserver | null => {
    if (typeof ResizeObserver === "undefined") return null;
    if (!itemObserverRef.current) {
      itemObserverRef.current = new ResizeObserver((entries) => {
        let changed = false;
        let scrollCorrection = 0;
        for (const entry of entries) {
          if (!(entry.target instanceof HTMLElement)) continue;
          const result = recordVirtualElementHeight({
            el: entry.target,
            store: measureStoreRef.current,
            resetKey: resetKeyRef.current,
            layout: layoutRef.current,
            scrollTop: scrollTopRef.current,
            getItemKey: getItemKeyRef.current,
            getIndexByKey: getIndexByKeyRef.current,
          });
          if (result !== 0) {
            changed = true;
            if (result !== Number.EPSILON) {
              scrollCorrection += result;
            }
          }
        }
        if (scrollCorrection !== 0) {
          applyScrollCorrection(scrollElementRef.current, scrollCorrection);
        }
        if (changed) {
          if (scrollbarDragActiveRef.current || dragReleasePendingRef.current) {
            pendingMeasuredFlushRef.current = true;
          } else {
            const activeResetKey = resetKeyRef.current;
            setMeasuredState({
              resetKey: activeResetKey,
              sizes: new Map(measureStoreRef.current.sizes),
            });
          }
        }
      });
    }
    return itemObserverRef.current;
  }, [applyScrollCorrection]);

  // Stable ref callback: queues newly attached elements for pre-paint batch
  // measurement inside the parent layout effect once layout/key refs are fresh.
  const measureElement = useCallback<RefCallback<HTMLElement>>(
    (el) => {
      if (!el) return;
      mountedElementsRef.current.add(el);
      pendingElementsRef.current.add(el);
      const observer = ensureItemObserver();
      observer?.observe(el);
      return () => {
        mountedElementsRef.current.delete(el);
        pendingElementsRef.current.delete(el);
        itemObserverRef.current?.unobserve(el);
      };
    },
    [ensureItemObserver],
  );

  const getOffset = useCallback(
    (index: number) => layout.getOffset(index),
    [layout],
  );

  const isUserScrolling = useCallback(() => userScrollActiveRef.current, []);
  const isScrollbarDragging = useCallback(
    () => scrollbarDragActiveRef.current || dragReleasePendingRef.current,
    [],
  );
  const isScrollInMotion = useCallback(
    () =>
      scrollbarDragActiveRef.current ||
      dragReleasePendingRef.current ||
      (scrollEndControllerRef.current?.isInMotion() ?? false),
    [],
  );
  const deferScrollCorrection = useCallback((delta: number) => {
    if (
      delta === 0 ||
      !Number.isFinite(delta) ||
      scrollbarDragActiveRef.current ||
      dragReleasePendingRef.current
    ) {
      return;
    }
    pendingScrollCorrectionRef.current += delta;
  }, []);

  const scrollToIndex = useCallback(
    (
      index: number,
      options?: { align?: VirtualScrollAlign; behavior?: ScrollBehavior },
    ) => {
      const el = scrollElementRef.current;
      const currentTop = el ? el.scrollTop : scrollTopRef.current;
      const targetTop = computeScrollToIndexOffset({
        layout: layoutRef.current,
        index,
        scrollTop: currentTop,
        viewportHeight: viewportHeightRef.current,
        align: options?.align ?? "auto",
      });
      if (targetTop === null) return;

      const behavior = options?.behavior ?? "auto";
      scrollTopRef.current = targetTop;
      if (el) {
        pendingScrollCorrectionRef.current = 0;
        const before = el.scrollTop;
        if (behavior === "smooth") {
          userScrollActiveRef.current = true;
          expectedProgrammaticTopRef.current = null;
          scrollEndControllerRef.current?.markUserActivity();
        }
        if (typeof el.scrollTo === "function") {
          el.scrollTo({ top: targetTop, behavior });
        } else {
          el.scrollTop = targetTop;
        }
        if (behavior !== "smooth") {
          const after = el.scrollTop;
          scrollTopRef.current = after;
          if (Math.abs(after - before) > 0.5) {
            expectedProgrammaticTopRef.current = after;
          }
        }
      }
      setScrollTop(targetTop);
    },
    [],
  );

  const scrollToOffset = useCallback(
    (offset: number, options?: { behavior?: ScrollBehavior }) => {
      const el = scrollElementRef.current;
      const effectiveViewport =
        el && el.clientHeight > 0 ? el.clientHeight : viewportHeightRef.current;
      const targetTop = computeClampedScrollOffset({
        offset,
        totalSize: layoutRef.current.totalSize,
        viewportHeight: effectiveViewport,
        domScrollHeight: el ? el.scrollHeight : null,
      });

      const behavior = options?.behavior ?? "auto";
      scrollTopRef.current = targetTop;
      if (el) {
        pendingScrollCorrectionRef.current = 0;
        const before = el.scrollTop;
        if (behavior === "smooth") {
          userScrollActiveRef.current = true;
          expectedProgrammaticTopRef.current = null;
          scrollEndControllerRef.current?.markUserActivity();
        }
        if (typeof el.scrollTo === "function") {
          el.scrollTo({ top: targetTop, behavior });
        } else {
          el.scrollTop = targetTop;
        }
        if (behavior !== "smooth") {
          const after = el.scrollTop;
          scrollTopRef.current = after;
          if (Math.abs(after - before) > 0.5) {
            expectedProgrammaticTopRef.current = after;
          }
        }
      }
      const committed = rangeRef.current.isVirtualized ? targetTop : 0;
      setScrollTop((prev) => (prev === committed ? prev : committed));
    },
    [],
  );

  return {
    ...range,
    items,
    scrollRef,
    scrollContentRef,
    measureElement,
    getOffset,
    isUserScrolling,
    isScrollbarDragging,
    isScrollInMotion,
    deferScrollCorrection,
    scrollToIndex,
    scrollToOffset,
  };
}
