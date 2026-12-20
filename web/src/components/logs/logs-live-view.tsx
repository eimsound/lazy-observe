import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type RefCallback,
} from "react";
import {
  AlertTriangle,
  CirclePause,
  CirclePlay,
  Radio,
  Trash2,
} from "lucide-react";
import { useTranslation } from "react-i18next";
import type { LogRow } from "@/lib/api/logs";
import { formatDateTime } from "@/lib/format";
import { DEFAULT_VIRTUALIZE_THRESHOLD, useVirtualWindow } from "@/lib/use-virtual-window";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { LevelDot } from "./level-indicator";
import { safeJsonStringify } from "./logs-explorer-model";
import {
  DEFAULT_LIVE_VIEWPORT_METRICS,
  LIVE_ANCHOR_TOLERANCE_PX,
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
  type LiveScrollAnchor,
  type LiveViewportMetrics,
} from "./logs-live-model";
import { cn } from "@/lib/utils";

const useIsomorphicLayoutEffect =
  typeof window !== "undefined" ? useLayoutEffect : useEffect;

const MONO_SAMPLE =
  '{"_time":"2026-01-01T00:00:00Z","_msg":"request payload status ok 0123456789"}';
const STREAM_COL_MEDIA_QUERY = "(min-width: 48rem)";
const measuredCharWidthCache = new Map<string, number>();

function measureMonospaceCharWidth(
  style: CSSStyleDeclaration,
  fontSize: number,
): number {
  const fallback = fontSize * 0.6;
  if (typeof document === "undefined" || !document.body) return fallback;
  const fontKey = `${style.fontStyle}|${style.fontWeight}|${style.fontSize}|${style.fontFamily}`;
  const cached = measuredCharWidthCache.get(fontKey);
  if (cached !== undefined) return cached;
  const probe = document.createElement("span");
  probe.setAttribute("aria-hidden", "true");
  probe.style.position = "fixed";
  probe.style.top = "-9999px";
  probe.style.left = "-9999px";
  probe.style.visibility = "hidden";
  probe.style.pointerEvents = "none";
  probe.style.whiteSpace = "pre";
  probe.style.fontStyle = style.fontStyle;
  probe.style.fontWeight = style.fontWeight;
  probe.style.fontSize = style.fontSize;
  probe.style.fontFamily = style.fontFamily;
  probe.textContent = MONO_SAMPLE.repeat(2);
  document.body.appendChild(probe);
  const totalWidth = probe.getBoundingClientRect().width;
  probe.remove();
  const width = totalWidth / (MONO_SAMPLE.length * 2);
  if (Number.isFinite(width) && width > 0) {
    measuredCharWidthCache.set(fontKey, width);
    return width;
  }
  return fallback;
}

function measureLiveViewportMetrics(el: HTMLElement): LiveViewportMetrics | null {
  if (el.clientWidth <= 0 || el.clientHeight <= 0) return null;
  const style = window.getComputedStyle(el);
  const rootStyle = window.getComputedStyle(document.documentElement);
  const rootFontSize = Number.parseFloat(rootStyle.fontSize) || 16;
  const fontSize = Number.parseFloat(style.fontSize) || rootFontSize * 0.75;
  const lineHeight = Number.parseFloat(style.lineHeight) || fontSize * (4 / 3);
  const charWidth = measureMonospaceCharWidth(style, fontSize);
  const showStreamColumn =
    typeof window.matchMedia === "function"
      ? window.matchMedia(STREAM_COL_MEDIA_QUERY).matches
      : window.innerWidth >= 768;
  return {
    clientWidth: el.clientWidth,
    rootFontSize,
    lineHeight,
    charWidth,
    showStreamColumn,
  };
}

function captureAnchorFromDom(
  viewport: HTMLElement,
  content?: HTMLElement | null,
): LiveScrollAnchor | null {
  const viewportRect = viewport.getBoundingClientRect();
  if (viewportRect.height <= 0) return null;
  const container = content ?? viewport;
  for (let i = 0; i < container.children.length; i++) {
    const child = container.children[i];
    if (!(child instanceof HTMLElement)) continue;
    const rowId = child.dataset.virtualKey;
    if (!rowId) continue;
    const rect = child.getBoundingClientRect();
    if (rect.bottom > viewportRect.top + 0.5 && rect.top < viewportRect.bottom) {
      return {
        rowId,
        offsetInViewport: rect.top - viewportRect.top,
      };
    }
  }
  return null;
}

export const LiveLogRow = memo(function LiveLogRow({
  row,
  rawJson,
  measureRef,
  onOpenRow,
}: {
  row: LogRow;
  rawJson: boolean;
  measureRef: RefCallback<HTMLElement>;
  onOpenRow: (row: LogRow) => void;
}) {
  return (
    <button
      ref={measureRef}
      type="button"
      data-virtual-key={row.id}
      className="flex w-full items-start gap-2 border-b border-border/50 px-3 py-1.5 text-left hover:bg-muted/40"
      onClick={() => onOpenRow(row)}
    >
      {rawJson ? (
        <span className="min-w-0 break-all whitespace-pre-wrap">
          {safeJsonStringify(row.raw)}
        </span>
      ) : (
        <>
          <span className="w-44 shrink-0 tabular-nums text-muted-foreground">
            {formatDateTime(row.time)}
          </span>
          <LevelDot level={row.level} />
          <span className="hidden w-40 shrink-0 truncate text-muted-foreground md:inline">
            {row.stream}
          </span>
          <span className="min-w-0 flex-1 whitespace-pre-wrap break-words">
            {row.message}
          </span>
        </>
      )}
    </button>
  );
});

export function LogsLiveView({
  rows,
  stopped,
  following,
  connected,
  reconnecting,
  rawJson,
  offset,
  limit,
  rate,
  dropped,
  error,
  onStoppedChange,
  onFollowingChange,
  onRawJsonChange,
  onOffsetChange,
  onLimitChange,
  onRetry,
  onClear,
  onOpenRow,
}: {
  rows: LogRow[];
  stopped: boolean;
  following: boolean;
  connected: boolean;
  reconnecting: boolean;
  rawJson: boolean;
  offset: string;
  limit: number;
  rate: number;
  dropped: number;
  error?: string;
  onStoppedChange: (stopped: boolean) => void;
  onFollowingChange: (following: boolean) => void;
  onRawJsonChange: (rawJson: boolean) => void;
  onOffsetChange: (offset: string) => void;
  onLimitChange: (limit: number) => void;
  onRetry: () => void;
  onClear: () => void;
  onOpenRow: (row: LogRow) => void;
}) {
  const { t } = useTranslation();
  const [viewportElement, setViewportElement] = useState<HTMLDivElement | null>(null);
  const [viewportMetrics, setViewportMetrics] = useState<LiveViewportMetrics>(
    DEFAULT_LIVE_VIEWPORT_METRICS,
  );
  const viewportRef = useRef<HTMLDivElement | null>(null);
  const contentRef = useRef<HTMLDivElement | null>(null);
  const mountedRowsRef = useRef<Map<string, HTMLElement>>(new Map());
  const anchorRef = useRef<LiveScrollAnchor | null>(null);
  const anchorNeedsDomRefineRef = useRef(false);
  const pendingAnchorRefineRef = useRef(false);
  const pinToEndPendingRef = useRef(false);
  const wasAtBottomRef = useRef(true);
  const ignoreScrollUntilTopRef = useRef<number | null>(null);
  const focusedRowIdRef = useRef<string | null>(null);
  const deferredEvictionDuringScrollRef = useRef(false);
  const pendingLayoutAnchorRestoreRef = useRef(false);
  const layoutAnchorRestoredDuringConfirmRef = useRef(false);
  const rowIndexByIdRef = useRef<ReadonlyMap<string, number>>(new Map());
  const getOffsetRef = useRef<(index: number) => number>(() => 0);
  const totalSizeRef = useRef(0);
  const scrollToOffsetRef = useRef<
    (offset: number, options?: { behavior?: ScrollBehavior }) => void
  >(() => {});
  const prevStateRef = useRef<{
    rowsLength: number;
    firstRowId: string | undefined;
    lastRowId: string | undefined;
    following: boolean;
    stopped: boolean;
    rawJson: boolean;
    layoutMetricsKey: string;
    totalSize: number;
    rowIndexById: ReadonlyMap<string, number>;
    getOffset: (index: number) => number;
  } | null>(null);

  useIsomorphicLayoutEffect(() => {
    const el = viewportElement;
    if (!el) return;
    const syncMetrics = () => {
      const next = measureLiveViewportMetrics(el);
      if (!next) return;
      setViewportMetrics((prev) =>
        areLiveViewportMetricsEqual(prev, next) ? prev : next,
      );
    };
    syncMetrics();

    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(syncMetrics);
      observer.observe(el);
    }
    const mediaQuery =
      typeof window.matchMedia === "function"
        ? window.matchMedia(STREAM_COL_MEDIA_QUERY)
        : null;
    mediaQuery?.addEventListener("change", syncMetrics);

    return () => {
      observer?.disconnect();
      mediaQuery?.removeEventListener("change", syncMetrics);
    };
  }, [viewportElement]);

  const layoutMetricsKey = useMemo(
    () => buildLiveLayoutMetricsKey(rawJson, viewportMetrics),
    [rawJson, viewportMetrics],
  );

  const rowIndexById = useMemo(() => {
    const map = new Map<string, number>();
    for (let i = 0; i < rows.length; i++) {
      map.set(rows[i].id, i);
    }
    return map;
  }, [rows]);

  const getItemKey = useCallback(
    (index: number) => {
      const row = rows[index];
      return row ? `${row.id}:${layoutMetricsKey}` : `${index}:${layoutMetricsKey}`;
    },
    [rows, layoutMetricsKey],
  );

  const estimateRowSize = useCallback(
    (index: number) => {
      const row = rows[index];
      return row
        ? estimateLiveRowHeight(row, rawJson, viewportMetrics)
        : LIVE_ROW_ESTIMATE_H;
    },
    [rows, rawJson, viewportMetrics],
  );

  const getIndexByKey = useCallback(
    (key: string) => rowIndexById.get(key) ?? -1,
    [rowIndexById],
  );

  const willVirtualize = rows.length > DEFAULT_VIRTUALIZE_THRESHOLD;

  const handleUserScrollEnd = useCallback(
    (appliedDelta: number) => {
      deferredEvictionDuringScrollRef.current = false;
      const hadLayoutRestoreDuringConfirm = layoutAnchorRestoredDuringConfirmRef.current;
      layoutAnchorRestoredDuringConfirmRef.current = false;
      const shouldRestorePendingLayout = pendingLayoutAnchorRestoreRef.current;
      pendingLayoutAnchorRestoreRef.current = false;
      const el = viewportRef.current;
      if (!el || el.clientHeight <= 0) return;

      if (
        (shouldRestorePendingLayout || (hadLayoutRestoreDuringConfirm && appliedDelta !== 0)) &&
        anchorRef.current
      ) {
        const anchor = anchorRef.current;
        const mountedEl = mountedRowsRef.current.get(anchor.rowId);
        const mountedRowOffsetInViewport = mountedEl
          ? mountedEl.getBoundingClientRect().top - el.getBoundingClientRect().top
          : null;
        const { targetScrollTop, found } = computeAnchoredScrollTop({
          anchor,
          rowIndexById: rowIndexByIdRef.current,
          getOffset: getOffsetRef.current,
          currentScrollTop: el.scrollTop,
          mountedRowOffsetInViewport,
        });
        const before = el.scrollTop;
        if (!found) {
          pendingAnchorRefineRef.current = false;
          if (el.scrollTop > LIVE_ANCHOR_TOLERANCE_PX) {
            scrollToOffsetRef.current(0);
          }
          if (Math.abs(el.scrollTop - before) > 0.5 || Math.abs(appliedDelta) > 0.5) {
            ignoreScrollUntilTopRef.current = el.scrollTop;
          }
          anchorRef.current = captureAnchorFromDom(el, contentRef.current);
          anchorNeedsDomRefineRef.current = anchorRef.current === null;
        } else {
          const maxScrollTop = Math.max(
            0,
            Math.max(totalSizeRef.current, el.scrollHeight) - el.clientHeight,
          );
          const clampedTarget = Math.max(0, Math.min(maxScrollTop, targetScrollTop));
          if (Math.abs(clampedTarget - el.scrollTop) > LIVE_ANCHOR_TOLERANCE_PX) {
            scrollToOffsetRef.current(clampedTarget);
          }
          if (Math.abs(el.scrollTop - before) > 0.5 || Math.abs(appliedDelta) > 0.5) {
            ignoreScrollUntilTopRef.current = el.scrollTop;
          }
          pendingAnchorRefineRef.current = mountedEl === undefined;
          anchorNeedsDomRefineRef.current = false;
        }
        wasAtBottomRef.current = isLiveAtBottom({
          scrollHeight: el.scrollHeight,
          scrollTop: el.scrollTop,
          clientHeight: el.clientHeight,
        });
        return;
      }

      if (appliedDelta === 0) return;
      if (Math.abs(appliedDelta) > 0.5) {
        ignoreScrollUntilTopRef.current = el.scrollTop;
      }
      wasAtBottomRef.current = isLiveAtBottom({
        scrollHeight: el.scrollHeight,
        scrollTop: el.scrollTop,
        clientHeight: el.clientHeight,
      });
      const domAnchor = captureAnchorFromDom(el, contentRef.current);
      if (domAnchor) {
        anchorRef.current = domAnchor;
        anchorNeedsDomRefineRef.current = false;
      } else if (rows.length > 0 && prevStateRef.current) {
        anchorRef.current = findLiveAnchorFromLayout({
          rows,
          getOffset: getOffsetRef.current,
          scrollTop: el.scrollTop,
        });
        anchorNeedsDomRefineRef.current = true;
      }
    },
    [rows],
  );

  const {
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
    isVirtualized,
    paddingTop,
    paddingBottom,
    totalSize,
    items,
  } = useVirtualWindow({
    count: rows.length,
    estimateSize: estimateRowSize,
    overscan: LIVE_OVERSCAN,
    defaultViewportHeight: LIVE_VIEWPORT_HEIGHT,
    scrollAnchoring: willVirtualize ? "deferred" : "auto",
    getItemKey,
    getIndexByKey,
    onUserScrollEnd: handleUserScrollEnd,
  });

  // A native scroll and its virtual slice commit can both see rewrapped rows
  // before ResizeObserver commits the new width. Keep the last matching anchor
  // until the layout effect can restore it or defer restoration to scroll end.
  const canSampleScrollAnchor = useCallback(
    (el: HTMLElement) =>
      !pendingLayoutAnchorRestoreRef.current &&
      (!isVirtualized || isScrollbarDragging() || el.clientWidth === viewportMetrics.clientWidth),
    [isVirtualized, isScrollbarDragging, viewportMetrics.clientWidth],
  );

  const setViewportRef = useCallback(
    (node: HTMLDivElement | null) => {
      viewportRef.current = node;
      scrollRef(node);
      setViewportElement(node);
    },
    [scrollRef],
  );

  const setContentRef = useCallback(
    (node: HTMLDivElement | null) => {
      contentRef.current = node;
      scrollContentRef(node);
    },
    [scrollContentRef],
  );

  const measureRowRef = useCallback<RefCallback<HTMLElement>>(
    (node) => {
      if (!node) return;
      const key = node.dataset.virtualKey;
      if (key) mountedRowsRef.current.set(key, node);
      const cleanup = measureElement(node);
      return () => {
        if (key && mountedRowsRef.current.get(key) === node) {
          mountedRowsRef.current.delete(key);
        }
        if (typeof cleanup === "function") cleanup();
      };
    },
    [measureElement],
  );

  useIsomorphicLayoutEffect(() => {
    const el = viewportRef.current;
    const prev = prevStateRef.current;
    const firstRowId = rows[0]?.id;
    const lastRowId = rows[rows.length - 1]?.id;
    const rowsChanged =
      !prev ||
      prev.rowsLength !== rows.length ||
      prev.firstRowId !== firstRowId ||
      prev.lastRowId !== lastRowId;
    const followingChanged = !prev || prev.following !== following;
    const stoppedChanged = !prev || prev.stopped !== stopped;
    const rawJsonChanged = !prev || prev.rawJson !== rawJson;
    const layoutMetricsChanged = !prev || prev.layoutMetricsKey !== layoutMetricsKey;
    const totalSizeChanged = !prev || Math.abs(prev.totalSize - totalSize) > 0.5;
    const leadingEvicted = Boolean(
      prev?.firstRowId && prev.firstRowId !== firstRowId && !rowIndexById.has(prev.firstRowId),
    );
    prevStateRef.current = {
      rowsLength: rows.length,
      firstRowId,
      lastRowId,
      following,
      stopped,
      rawJson,
      layoutMetricsKey,
      totalSize,
      rowIndexById,
      getOffset,
    };
    rowIndexByIdRef.current = rowIndexById;
    getOffsetRef.current = getOffset;
    totalSizeRef.current = totalSize;
    scrollToOffsetRef.current = scrollToOffset;

    const applyProgrammaticScroll = (targetTop: number) => {
      const before = el?.scrollTop ?? 0;
      scrollToOffset(targetTop);
      if (el && Math.abs(el.scrollTop - before) > 0.5) {
        ignoreScrollUntilTopRef.current = el.scrollTop;
      }
    };

    if (!el || rows.length === 0) {
      prevStateRef.current = null;
      deferredEvictionDuringScrollRef.current = false;
      pendingLayoutAnchorRestoreRef.current = false;
      layoutAnchorRestoredDuringConfirmRef.current = false;
      anchorRef.current = null;
      anchorNeedsDomRefineRef.current = false;
      pendingAnchorRefineRef.current = false;
      pinToEndPendingRef.current = false;
      wasAtBottomRef.current = true;
      ignoreScrollUntilTopRef.current = null;
      focusedRowIdRef.current = null;
      return;
    }

    // Hidden container (e.g. `display: none`): all DOM rects read 0, so bail out
    // to avoid a layout-effect restore loop (React #185) and preserve the anchor.
    if (el.clientHeight <= 0 || el.getBoundingClientRect().height <= 0) {
      return;
    }

    const userScrolling = isUserScrolling();
    const scrollbarDragging = isScrollbarDragging();
    if (!userScrolling || scrollbarDragging) {
      deferredEvictionDuringScrollRef.current = false;
      pendingLayoutAnchorRestoreRef.current = false;
      layoutAnchorRestoredDuringConfirmRef.current = false;
    }
    const wantsPin = shouldPinLiveTailToBottom({
      stopped,
      following,
      rowsChanged,
      followingChanged,
      stoppedChanged,
      rawJsonChanged,
      wasAtBottom: wasAtBottomRef.current,
    });
    const layoutChanged = rowsChanged || rawJsonChanged || layoutMetricsChanged || totalSizeChanged;
    const canCompensateLeadingEviction =
      isVirtualized &&
      leadingEvicted &&
      Boolean(anchorRef.current) &&
      !wantsPin &&
      !scrollbarDragging;
    let deferLeadingEviction = false;
    if (
      canCompensateLeadingEviction &&
      userScrolling &&
      (isScrollInMotion() || deferredEvictionDuringScrollRef.current)
    ) {
      const prevSurvivingIdx =
        prev && firstRowId ? prev.rowIndexById.get(firstRowId) : undefined;
      if (prev && prevSurvivingIdx !== undefined && prevSurvivingIdx > 0) {
        const evictedHeight = prev.getOffset(prevSurvivingIdx);
        if (Number.isFinite(evictedHeight) && evictedHeight > 0) {
          deferScrollCorrection(-evictedHeight);
          deferredEvictionDuringScrollRef.current = true;
          deferLeadingEviction = true;
        }
      }
    }
    const compensateLeadingEviction = canCompensateLeadingEviction && !deferLeadingEviction;
    const restoreLayoutAnchorDuringConfirm =
      (rawJsonChanged || layoutMetricsChanged) &&
      Boolean(anchorRef.current) &&
      !wantsPin &&
      !scrollbarDragging &&
      !isScrollInMotion() &&
      !deferredEvictionDuringScrollRef.current;
    const deferLayoutAnchorDuringMotion =
      (rawJsonChanged || layoutMetricsChanged) &&
      Boolean(anchorRef.current) &&
      !wantsPin &&
      !scrollbarDragging &&
      userScrolling &&
      (isScrollInMotion() || deferredEvictionDuringScrollRef.current);
    if (deferLayoutAnchorDuringMotion) {
      pendingLayoutAnchorRestoreRef.current = true;
    }
    const refineLayoutAnchorDuringConfirm =
      layoutAnchorRestoredDuringConfirmRef.current &&
      totalSizeChanged &&
      Boolean(anchorRef.current) &&
      !wantsPin &&
      !scrollbarDragging &&
      !isScrollInMotion() &&
      !deferredEvictionDuringScrollRef.current;
    const allowAnchorRestoreDuringScroll =
      !scrollbarDragging &&
      (compensateLeadingEviction ||
        restoreLayoutAnchorDuringConfirm ||
        refineLayoutAnchorDuringConfirm ||
        pendingAnchorRefineRef.current);

    if (
      (pinToEndPendingRef.current && !userScrolling) ||
      (wantsPin && (!userScrolling || followingChanged || stoppedChanged || rawJsonChanged))
    ) {
      deferredEvictionDuringScrollRef.current = false;
      pendingLayoutAnchorRestoreRef.current = false;
      layoutAnchorRestoredDuringConfirmRef.current = false;
      const before = el.scrollTop;
      if (isVirtualized) {
        scrollToIndex(rows.length - 1, { align: "end" });
      }
      const bottomTarget = Math.max(totalSize, el.scrollHeight);
      const bottomTop = Math.max(0, el.scrollHeight - el.clientHeight);
      if (Math.abs(el.scrollTop - bottomTop) > 0.5) {
        scrollToOffset(bottomTarget);
      }
      if (Math.abs(el.scrollTop - before) > 0.5) {
        ignoreScrollUntilTopRef.current = el.scrollTop;
      }
      wasAtBottomRef.current = true;
      pendingAnchorRefineRef.current = false;
      if (
        pinToEndPendingRef.current &&
        lastRowId !== undefined &&
        mountedRowsRef.current.has(lastRowId) &&
        !totalSizeChanged &&
        isLiveAtBottom({
          scrollHeight: el.scrollHeight,
          scrollTop: el.scrollTop,
          clientHeight: el.clientHeight,
        })
      ) {
        pinToEndPendingRef.current = false;
      }
      const domAnchor = captureAnchorFromDom(el, contentRef.current);
      if (domAnchor) {
        anchorRef.current = domAnchor;
        anchorNeedsDomRefineRef.current = false;
      }
    } else if (
      (userScrolling && !allowAnchorRestoreDuringScroll) ||
      (!layoutChanged && !pendingAnchorRefineRef.current) ||
      (anchorNeedsDomRefineRef.current &&
        !pendingAnchorRefineRef.current &&
        !refineLayoutAnchorDuringConfirm &&
        !rowsChanged &&
        !rawJsonChanged &&
        !layoutMetricsChanged)
    ) {
      // Never restore the anchor while a user-initiated scroll is in progress, on a
      // slice-only commit, or right after a large scrollbar jump mounts its target
      // slice: re-capture the live DOM anchor without writing scrollTop.
      pendingAnchorRefineRef.current = false;
      if (canSampleScrollAnchor(el)) {
        const domAnchor = captureAnchorFromDom(el, contentRef.current);
        if (domAnchor) {
          anchorRef.current = domAnchor;
          anchorNeedsDomRefineRef.current = false;
        }
      }
    } else if (anchorRef.current) {
      deferredEvictionDuringScrollRef.current = false;
      pendingLayoutAnchorRestoreRef.current = false;
      if (restoreLayoutAnchorDuringConfirm && userScrolling) {
        layoutAnchorRestoredDuringConfirmRef.current = true;
      }
      const anchor = anchorRef.current;
      const mountedEl = mountedRowsRef.current.get(anchor.rowId);
      const mountedRowOffsetInViewport = mountedEl
        ? mountedEl.getBoundingClientRect().top - el.getBoundingClientRect().top
        : null;
      const { targetScrollTop, found } = computeAnchoredScrollTop({
        anchor,
        rowIndexById,
        getOffset,
        currentScrollTop: el.scrollTop,
        mountedRowOffsetInViewport,
      });

      if (!found) {
        // Anchor row itself was evicted (e.g. limit shrink or overflow past reading
        // point): fall back to top of remaining rows, never blank space.
        pendingAnchorRefineRef.current = false;
        if (el.scrollTop > LIVE_ANCHOR_TOLERANCE_PX) {
          applyProgrammaticScroll(0);
        }
        anchorRef.current = captureAnchorFromDom(el, contentRef.current);
        anchorNeedsDomRefineRef.current = anchorRef.current === null;
      } else {
        const maxScrollTop = Math.max(
          0,
          Math.max(totalSize, el.scrollHeight) - el.clientHeight,
        );
        const clampedTarget = Math.max(0, Math.min(maxScrollTop, targetScrollTop));
        if (Math.abs(clampedTarget - el.scrollTop) > LIVE_ANCHOR_TOLERANCE_PX) {
          applyProgrammaticScroll(clampedTarget);
        }
        pendingAnchorRefineRef.current = mountedEl === undefined;
        anchorNeedsDomRefineRef.current = false;
      }
    }

    // If a focused row button unmounted as the virtual window advanced, move
    // focus to the scroll container instead of letting it drop to <body>.
    const focusedRowId = focusedRowIdRef.current;
    if (
      focusedRowId !== null &&
      !mountedRowsRef.current.has(focusedRowId) &&
      typeof document !== "undefined" &&
      (document.activeElement === null || document.activeElement === document.body)
    ) {
      focusedRowIdRef.current = null;
      el.focus({ preventScroll: true });
    }
  }, [
    canSampleScrollAnchor,
    deferScrollCorrection,
    following,
    getOffset,
    isScrollInMotion,
    isScrollbarDragging,
    isUserScrolling,
    isVirtualized,
    items,
    layoutMetricsKey,
    rawJson,
    rowIndexById,
    rows,
    scrollToIndex,
    scrollToOffset,
    stopped,
    totalSize,
  ]);

  return (
    <div className="overflow-hidden rounded-md border border-border">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border bg-muted/20 px-3 py-2">
        <div className="flex flex-wrap items-center gap-2">
          <Button
            type="button"
            variant={stopped ? "default" : "outline"}
            size="sm"
            onClick={() => onStoppedChange(!stopped)}
          >
            {stopped ? <CirclePlay /> : <CirclePause />}
            {stopped ? t("logs.resumeLive") : t("logs.pauseLive")}
          </Button>
          <Button type="button" variant="outline" size="sm" onClick={onClear}>
            <Trash2 />
            {t("common.clear")}
          </Button>
          <span
            className={cn(
              "inline-flex items-center gap-1.5 text-xs",
              connected ? "text-emerald-600" : "text-muted-foreground",
            )}
          >
            <Radio className={cn("size-3.5", connected && !stopped && "animate-pulse")} />
            {stopped
              ? t("logs.livePaused")
              : connected
                ? t("logs.liveConnected")
                : reconnecting
                  ? t("logs.liveReconnecting")
                  : t("logs.liveConnecting")}
          </span>
          <span className="text-xs tabular-nums text-muted-foreground">
            {t("logs.liveRate", { count: rate })}
          </span>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <Label className="flex items-center gap-2 text-xs font-normal">
            {t("logs.rawJson")}
            <Switch checked={rawJson} onCheckedChange={onRawJsonChange} />
          </Label>
          <Label className="flex items-center gap-2 text-xs font-normal">
            {t("logs.liveOffset")}
            <Select
              value={offset}
              onValueChange={onOffsetChange}
            >
              <SelectTrigger className="h-8 w-20">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {[5, 10, 15, 30, 45, 60].map((seconds) => (
                  <SelectItem key={seconds} value={`${seconds}s`}>
                    {seconds}s
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </Label>
          <Label className="flex items-center gap-2 text-xs font-normal">
            {t("logs.liveLimit")}
            <Input
              type="number"
              min={10}
              max={50_000}
              value={limit}
              className="h-8 w-24"
              onChange={(event) => onLimitChange(
                Math.max(10, Math.min(50_000, Number(event.target.value) || 100)),
              )}
            />
          </Label>
        </div>
      </div>

      {(dropped > 0 || rate > 1_000) && (
        <div className="flex items-start gap-2 border-b border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs">
          <AlertTriangle className="mt-0.5 size-4 shrink-0 text-amber-600" />
          <span>
            {t("logs.liveHighVolume", { rate, dropped })}
          </span>
        </div>
      )}
      {error && (
        <div className="flex items-center justify-between gap-3 border-b border-destructive/40 bg-destructive/5 px-3 py-2 text-xs text-destructive">
          <span>{error}</span>
          <Button type="button" variant="outline" size="sm" onClick={onRetry}>
            {t("common.retry")}
          </Button>
        </div>
      )}

      <div
        ref={setViewportRef}
        role="region"
        tabIndex={0}
        aria-label={t("logs.liveViewport")}
        data-virtualized={isVirtualized ? "true" : "false"}
        className={cn(
          "h-[560px] overflow-auto bg-background font-mono text-xs focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring",
          isVirtualized && "[overflow-anchor:none]",
        )}
        onFocus={(event) => {
          const target = event.target;
          if (target instanceof HTMLElement) {
            focusedRowIdRef.current = target.dataset.virtualKey ?? null;
          }
        }}
        onBlur={(event) => {
          const nextFocus = event.relatedTarget;
          if (nextFocus instanceof Node) {
            if (!event.currentTarget.contains(nextFocus)) {
              focusedRowIdRef.current = null;
            }
            return;
          }
          if (event.target instanceof Node && event.target.isConnected) {
            focusedRowIdRef.current = null;
          }
        }}
        onWheel={() => {
          ignoreScrollUntilTopRef.current = null;
          pinToEndPendingRef.current = false;
          pendingAnchorRefineRef.current = false;
          pendingLayoutAnchorRestoreRef.current = false;
          layoutAnchorRestoredDuringConfirmRef.current = false;
        }}
        onKeyDown={(event) => {
          if (
            event.defaultPrevented ||
            event.altKey ||
            event.ctrlKey ||
            event.metaKey ||
            event.shiftKey ||
            rows.length === 0
          ) {
            return;
          }
          if (
            event.key === "ArrowUp" ||
            event.key === "ArrowDown" ||
            event.key === "PageUp" ||
            event.key === "PageDown" ||
            event.key === "Home" ||
            event.key === "End" ||
            event.key === " "
          ) {
            ignoreScrollUntilTopRef.current = null;
            pendingAnchorRefineRef.current = false;
            pendingLayoutAnchorRestoreRef.current = false;
            layoutAnchorRestoredDuringConfirmRef.current = false;
            if (event.key !== "End") {
              pinToEndPendingRef.current = false;
            }
          }
          if (event.key !== "Home" && event.key !== "End") return;
          const target = event.currentTarget;
          if (target.clientHeight <= 0) return;

          event.preventDefault();
          const before = target.scrollTop;

          if (event.key === "Home") {
            deferredEvictionDuringScrollRef.current = false;
            pinToEndPendingRef.current = false;
            pendingAnchorRefineRef.current = false;
            scrollToOffset(0);
            if (Math.abs(target.scrollTop - before) > 0.5) {
              ignoreScrollUntilTopRef.current = target.scrollTop;
            }
            wasAtBottomRef.current = isLiveAtBottom({
              scrollHeight: target.scrollHeight,
              scrollTop: target.scrollTop,
              clientHeight: target.clientHeight,
            });
            const domAnchor = captureAnchorFromDom(target, contentRef.current);
            if (domAnchor) {
              anchorRef.current = domAnchor;
              anchorNeedsDomRefineRef.current = false;
            } else {
              anchorRef.current = { rowId: rows[0].id, offsetInViewport: 0 };
              anchorNeedsDomRefineRef.current = true;
            }
            const nextFollowing = computeLiveFollowTransition({
              stopped,
              following,
              scrollHeight: target.scrollHeight,
              scrollTop: target.scrollTop,
              clientHeight: target.clientHeight,
            });
            if (nextFollowing !== null) onFollowingChange(nextFollowing);
            return;
          }

          // End: jump directly to the last row and finish pinning once tail rows measure.
          deferredEvictionDuringScrollRef.current = false;
          pinToEndPendingRef.current = true;
          pendingAnchorRefineRef.current = false;
          if (isVirtualized) {
            scrollToIndex(rows.length - 1, { align: "end" });
          }
          scrollToOffset(Math.max(totalSize, target.scrollHeight));
          if (Math.abs(target.scrollTop - before) > 0.5) {
            ignoreScrollUntilTopRef.current = target.scrollTop;
          }
          wasAtBottomRef.current = true;
          const nextFollowing = computeLiveFollowTransition({
            stopped,
            following,
            scrollHeight: target.scrollHeight,
            scrollTop: target.scrollTop,
            clientHeight: target.clientHeight,
          });
          if (nextFollowing !== null) onFollowingChange(nextFollowing);
        }}
        onScroll={(event) => {
          const target = event.currentTarget;
          if (target.clientHeight <= 0) return;
          const currentTop = target.scrollTop;
          if (
            ignoreScrollUntilTopRef.current !== null &&
            Math.abs(currentTop - ignoreScrollUntilTopRef.current) <= 1
          ) {
            ignoreScrollUntilTopRef.current = null;
            return;
          }
          ignoreScrollUntilTopRef.current = null;
          pinToEndPendingRef.current = false;
          pendingAnchorRefineRef.current = false;
          layoutAnchorRestoredDuringConfirmRef.current = false;

          wasAtBottomRef.current = isLiveAtBottom({
            scrollHeight: target.scrollHeight,
            scrollTop: currentTop,
            clientHeight: target.clientHeight,
          });

          if (canSampleScrollAnchor(target)) {
            const domAnchor = captureAnchorFromDom(target, contentRef.current);
            if (domAnchor) {
              anchorRef.current = domAnchor;
              anchorNeedsDomRefineRef.current = false;
            } else if (rows.length > 0) {
              anchorRef.current = findLiveAnchorFromLayout({
                rows,
                getOffset,
                scrollTop: currentTop,
              });
              anchorNeedsDomRefineRef.current = true;
            }
          }

          const nextFollowing = computeLiveFollowTransition({
            stopped,
            following,
            scrollHeight: target.scrollHeight,
            scrollTop: currentTop,
            clientHeight: target.clientHeight,
          });
          if (nextFollowing !== null) onFollowingChange(nextFollowing);
        }}
      >
        {rows.length === 0 ? (
          <div className="flex h-full items-center justify-center text-muted-foreground">
            {stopped ? t("logs.livePausedEmpty") : t("logs.waitingLive")}
          </div>
        ) : (
          <div ref={setContentRef} className="overflow-y-clip">
            {paddingTop > 0 && (
              <div aria-hidden="true" style={{ height: paddingTop }} />
            )}
            {items.map((item) => {
              const row = rows[item.index];
              if (!row) return null;
              return (
                <LiveLogRow
                  key={row.id}
                  row={row}
                  rawJson={rawJson}
                  measureRef={measureRowRef}
                  onOpenRow={onOpenRow}
                />
              );
            })}
            {paddingBottom > 0 && (
              <div aria-hidden="true" style={{ height: paddingBottom }} />
            )}
          </div>
        )}
      </div>
    </div>
  );
}
