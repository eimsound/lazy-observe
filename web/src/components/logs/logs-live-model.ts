import type { LogRow } from "@/lib/api/logs";
import { safeJsonStringify } from "./logs-explorer-model";

/** Viewport height matching `h-[560px]` on the Live Tail scroll container. */
export const LIVE_VIEWPORT_HEIGHT = 560;
/** Single-line row estimate: 16px (`text-xs`) + 12px (`py-1.5`) + 1px (`border-b`). */
export const LIVE_ROW_ESTIMATE_H = 29;
export const LIVE_OVERSCAN = 12;
/** Distance from bottom (px) beyond which scrolling upward pauses follow-tail. */
export const LIVE_UNFOLLOW_DISTANCE_PX = 96;
/** Distance from bottom (px) within which scrolling back resumes follow-tail. */
export const LIVE_REFOLLOW_DISTANCE_PX = 16;
/** Distance from bottom (px) considered flush at the tail before a measurement change. */
export const LIVE_AT_BOTTOM_TOLERANCE_PX = 2;
/**
 * Deadband (px) when correcting anchored row offset. Strictly above 0.5px so
 * 1px-quantized `scrollTop` at DPR=1 can never oscillate across adjacent integers,
 * while remaining within ±1px visual accuracy.
 */
export const LIVE_ANCHOR_TOLERANCE_PX = 0.75;

export interface LiveScrollAnchor {
  /** Stable `LogRow["id"]` of the top visible row in the viewport. */
  rowId: string;
  /** Top edge of the anchored row relative to the viewport top (`rowTop - viewportTop`). */
  offsetInViewport: number;
}

export interface LiveViewportMetrics {
  clientWidth: number;
  rootFontSize: number;
  lineHeight: number;
  charWidth: number;
  showStreamColumn: boolean;
}

/**
 * Default desktop metrics matching `16px` root font, `text-xs` (12px/16px),
 * ~7.2px monospace glyph advance, and visible `md:inline` stream column.
 * Yields exactly `LIVE_ROW_ESTIMATE_H` (29px) for short single-line ASCII rows.
 */
export const DEFAULT_LIVE_VIEWPORT_METRICS: LiveViewportMetrics = {
  clientWidth: 960,
  rootFontSize: 16,
  lineHeight: 16,
  charWidth: 7.2,
  showStreamColumn: true,
};

export function areLiveViewportMetricsEqual(
  a: LiveViewportMetrics,
  b: LiveViewportMetrics,
): boolean {
  return (
    Math.abs(a.clientWidth - b.clientWidth) < 1 &&
    Math.abs(a.rootFontSize - b.rootFontSize) < 0.1 &&
    Math.abs(a.lineHeight - b.lineHeight) < 0.1 &&
    Math.abs(a.charWidth - b.charWidth) < 0.05 &&
    a.showStreamColumn === b.showStreamColumn
  );
}

/** Key scoping cached height measurements to mode, width, root font size, and column layout. */
export function buildLiveLayoutMetricsKey(
  rawJson: boolean,
  metrics: LiveViewportMetrics,
): string {
  return `${rawJson ? 1 : 0}:${Math.round(metrics.clientWidth)}:${Math.round(metrics.rootFontSize * 10)}:${metrics.showStreamColumn ? 1 : 0}`;
}

function isWideCodePoint(codePoint: number): boolean {
  if (codePoint < 0x1100) return false;
  return (
    codePoint <= 0x115f ||
    (codePoint >= 0x2e80 && codePoint <= 0x303e) ||
    (codePoint >= 0x3040 && codePoint <= 0xa4cf) ||
    (codePoint >= 0xac00 && codePoint <= 0xd7a3) ||
    (codePoint >= 0xf900 && codePoint <= 0xfaff) ||
    (codePoint >= 0xfe10 && codePoint <= 0xfe19) ||
    (codePoint >= 0xfe30 && codePoint <= 0xfe6f) ||
    (codePoint >= 0xff00 && codePoint <= 0xff60) ||
    (codePoint >= 0xffe0 && codePoint <= 0xffe6) ||
    (codePoint >= 0x1f300 && codePoint <= 0x1faff) ||
    (codePoint >= 0x20000 && codePoint <= 0x3fffd)
  );
}

const rawJsonSegmentUnitsCache = new WeakMap<Record<string, unknown>, number[]>();

function computeSegmentVisualUnits(text: string): number[] {
  const segments: number[] = [];
  let units = 0;
  for (let i = 0; i < text.length; ) {
    const code = text.charCodeAt(i);
    if (code === 10 /* \n */) {
      segments.push(units);
      units = 0;
      i += 1;
      continue;
    }
    if (code === 13 /* \r */) {
      if (i + 1 < text.length && text.charCodeAt(i + 1) === 10) {
        i += 1;
        continue;
      }
      segments.push(units);
      units = 0;
      i += 1;
      continue;
    }
    if (code === 9 /* \t */) {
      units += 4 - (units % 4);
      i += 1;
      continue;
    }
    if (code < 0x80) {
      units += 1;
      i += 1;
      continue;
    }
    const cp = text.codePointAt(i) ?? code;
    units += isWideCodePoint(cp) ? 2 : 1;
    i += cp > 0xffff ? 2 : 1;
  }
  segments.push(units);
  return segments;
}

function getRawJsonSegmentUnits(raw: Record<string, unknown>): number[] {
  const isObject = typeof raw === "object" && raw !== null;
  if (isObject) {
    const cached = rawJsonSegmentUnitsCache.get(raw);
    if (cached) return cached;
  }
  const units = computeSegmentVisualUnits(safeJsonStringify(raw));
  if (isObject) {
    rawJsonSegmentUnitsCache.set(raw, units);
  }
  return units;
}

function countBreakAllLines(
  segmentUnits: ReadonlyArray<number>,
  charsPerLine: number,
): number {
  let lines = 0;
  for (let i = 0; i < segmentUnits.length; i++) {
    const units = segmentUnits[i];
    lines += units <= 0 ? 1 : Math.ceil(units / charsPerLine);
  }
  return Math.max(1, lines);
}

function hasNonTrivialWrapChars(text: string): boolean {
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i);
    if (code === 10 || code === 13 || code === 9 || code >= 0x80) return true;
  }
  return false;
}

/**
 * Zero-allocation greedy line counter approximating `whitespace-pre-wrap break-words`
 * in a monospace column of `charsPerLine` narrow glyph units.
 */
function countWordWrappedLines(text: string, charsPerLine: number): number {
  const len = text.length;
  if (len === 0) return 1;
  if (len <= charsPerLine && !hasNonTrivialWrapChars(text)) return 1;

  let lines = 1;
  let col = 0;
  let i = 0;

  while (i < len) {
    const code = text.charCodeAt(i);
    if (code === 10 /* \n */) {
      lines += 1;
      col = 0;
      i += 1;
      continue;
    }
    if (code === 13 /* \r */) {
      if (i + 1 < len && text.charCodeAt(i + 1) === 10) {
        i += 1;
        continue;
      }
      lines += 1;
      col = 0;
      i += 1;
      continue;
    }
    if (code === 32 /* space */ || code === 9 /* \t */) {
      const w = code === 9 ? 4 - (col % 4) : 1;
      if (col + w > charsPerLine) {
        lines += 1;
        col = w > charsPerLine ? w % charsPerLine : w;
      } else {
        col += w;
      }
      i += 1;
      continue;
    }

    // Consume one breakable word token (stopping before whitespace or right after '-' / '/').
    let tokenWidth = 0;
    while (i < len) {
      const c = text.charCodeAt(i);
      if (c === 10 || c === 13 || c === 32 || c === 9) break;
      if (c < 0x80) {
        tokenWidth += 1;
        i += 1;
        if (c === 45 /* - */ || c === 47 /* / */) break;
      } else {
        const cp = text.codePointAt(i) ?? c;
        tokenWidth += isWideCodePoint(cp) ? 2 : 1;
        i += cp > 0xffff ? 2 : 1;
      }
    }

    if (col > 0 && col + tokenWidth > charsPerLine) {
      lines += 1;
      col = 0;
    }
    if (tokenWidth > charsPerLine) {
      const extraLines = Math.floor((tokenWidth - 1) / charsPerLine);
      lines += extraLines;
      col = tokenWidth - extraLines * charsPerLine;
    } else {
      col += tokenWidth;
    }
  }

  return lines;
}

/**
 * Content-aware height estimate (px) for a Live Tail row in either raw JSON or
 * formatted mode, matching `LiveLogRow` padding, border, column widths, and
 * monospace wrapping so scrollbar thumb dragging stays close to final layout
 * even before off-screen rows are mounted and measured.
 */
export function estimateLiveRowHeight(
  row: Pick<LogRow, "message" | "raw">,
  rawJson: boolean,
  metrics: LiveViewportMetrics = DEFAULT_LIVE_VIEWPORT_METRICS,
): number {
  const clientWidth = Math.max(1, metrics.clientWidth);
  const rootFontSize = Math.max(1, metrics.rootFontSize);
  const lineHeight = Math.max(1, metrics.lineHeight);
  const charWidth = Math.max(1, metrics.charWidth);
  // py-1.5 (0.375rem * 2) + border-b (1px)
  const verticalChrome = 0.75 * rootFontSize + 1;

  let lines: number;
  if (rawJson) {
    // px-3 (0.75rem * 2)
    const textWidth = Math.max(charWidth, clientWidth - 1.5 * rootFontSize);
    const charsPerLine = Math.max(1, Math.floor((textWidth - 0.5) / charWidth));
    lines = countBreakAllLines(getRawJsonSegmentUnits(row.raw), charsPerLine);
  } else {
    // w-44 timestamp + px-3 (1.5rem) + LevelDot (0.5rem) + optional stream (10rem) + gaps (1.5rem / 1rem)
    const timestampWidth = 11 * rootFontSize;
    const nonMessageWidth = timestampWidth + (metrics.showStreamColumn ? 13.5 : 3.0) * rootFontSize;
    const textWidth = Math.max(charWidth, clientWidth - nonMessageWidth);
    const charsPerLine = Math.max(1, Math.floor((textWidth - 0.5) / charWidth));
    const messageLines = countWordWrappedLines(row.message, charsPerLine);
    // formatDateTime includes milliseconds ("YYYY-MM-DD HH:mm:ss.SSS").
    const timestampLines = 23 * charWidth > timestampWidth ? 2 : 1;
    lines = Math.max(messageLines, timestampLines);
  }

  return Math.round((lines * lineHeight + verticalChrome) * 2) / 2;
}

/**
 * Returns whether the scroll viewport is currently flush at the bottom tail.
 */
export function isLiveAtBottom(params: {
  scrollHeight: number;
  scrollTop: number;
  clientHeight: number;
}): boolean {
  const { scrollHeight, scrollTop, clientHeight } = params;
  return scrollHeight - scrollTop - clientHeight <= LIVE_AT_BOTTOM_TOLERANCE_PX;
}

/**
 * Computes whether a scroll event should toggle follow-tail mode.
 * Returns `false` to unfollow, `true` to resume following, or `null` when unchanged.
 */
export function computeLiveFollowTransition(params: {
  stopped: boolean;
  following: boolean;
  scrollHeight: number;
  scrollTop: number;
  clientHeight: number;
}): boolean | null {
  const { stopped, following, scrollHeight, scrollTop, clientHeight } = params;
  if (stopped) return null;
  const distance = scrollHeight - scrollTop - clientHeight;
  if (distance > LIVE_UNFOLLOW_DISTANCE_PX && following) return false;
  if (distance <= LIVE_REFOLLOW_DISTANCE_PX && !following) return true;
  return null;
}

/**
 * Decides whether a layout-effect pass should pin the viewport to the tail.
 * New rows or follow/pause/rawJson state transitions pin unconditionally while
 * following; measurement-only updates re-pin only if the viewport was already
 * flush at the bottom before the measurement change.
 */
export function shouldPinLiveTailToBottom(params: {
  stopped: boolean;
  following: boolean;
  rowsChanged: boolean;
  followingChanged: boolean;
  stoppedChanged: boolean;
  rawJsonChanged: boolean;
  wasAtBottom: boolean;
}): boolean {
  const {
    stopped,
    following,
    rowsChanged,
    followingChanged,
    stoppedChanged,
    rawJsonChanged,
    wasAtBottom,
  } = params;
  if (stopped || !following) return false;
  if (rowsChanged || followingChanged || stoppedChanged || rawJsonChanged) return true;
  return wasAtBottom;
}

/**
 * Finds the top visible row and its viewport offset from the virtual layout
 * when no mounted DOM row currently intersects the viewport (e.g. after a large
 * scrollbar jump across a virtual spacer).
 */
export function findLiveAnchorFromLayout(params: {
  rows: ReadonlyArray<Pick<LogRow, "id">>;
  getOffset: (index: number) => number;
  scrollTop: number;
}): LiveScrollAnchor | null {
  const { rows, getOffset, scrollTop } = params;
  if (rows.length === 0) return null;
  const target = Number.isFinite(scrollTop) && scrollTop > 0 ? scrollTop : 0;

  let lo = 0;
  let hi = rows.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (getOffset(mid + 1) <= target) {
      lo = mid + 1;
    } else {
      hi = mid;
    }
  }
  const row = rows[lo];
  if (!row) return null;
  return {
    rowId: row.id,
    offsetInViewport: getOffset(lo) - target,
  };
}

/**
 * Resolves the target `scrollTop` that keeps `anchor.rowId` at
 * `anchor.offsetInViewport` across any layout change (leading ring-buffer trim,
 * limit reduction, raw JSON toggle, container width resize, or height
 * measurements above the viewport).
 *
 * When the anchored row is currently mounted, uses its exact DOM offset for
 * sub-pixel correction; otherwise jumps via the virtual layout offset so the
 * next render mounts and refines it. If the anchor row itself was trimmed out,
 * falls back to `0` (top of remaining rows, never empty space).
 */
export function computeAnchoredScrollTop(params: {
  anchor: LiveScrollAnchor;
  rowIndexById: ReadonlyMap<string, number>;
  getOffset: (index: number) => number;
  currentScrollTop: number;
  mountedRowOffsetInViewport?: number | null;
}): { targetScrollTop: number; found: boolean } {
  const {
    anchor,
    rowIndexById,
    getOffset,
    currentScrollTop,
    mountedRowOffsetInViewport,
  } = params;
  const index = rowIndexById.get(anchor.rowId);
  if (index === undefined) {
    return { targetScrollTop: 0, found: false };
  }
  const safeCurrent = Number.isFinite(currentScrollTop) && currentScrollTop > 0 ? currentScrollTop : 0;
  if (
    mountedRowOffsetInViewport !== undefined &&
    mountedRowOffsetInViewport !== null &&
    Number.isFinite(mountedRowOffsetInViewport)
  ) {
    const delta = mountedRowOffsetInViewport - anchor.offsetInViewport;
    return {
      targetScrollTop: Math.max(0, safeCurrent + delta),
      found: true,
    };
  }
  const layoutTop = getOffset(index);
  return {
    targetScrollTop: Math.max(0, layoutTop - anchor.offsetInViewport),
    found: true,
  };
}
