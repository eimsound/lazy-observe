import { memo, useCallback, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { ChevronRight, Home } from "lucide-react";
import type { FlameNode } from "@/lib/api/profiles";
import {
  chartVar,
  computeLayout,
  resolveFocus,
  type FlameLayoutNode,
} from "@/lib/flamegraph";
import { formatPercent } from "@/lib/format";
import { cn } from "@/lib/utils";

/**
 * Self-built flamegraph (icicle, root on top). Layered absolutely-positioned
 * DOM: one block per node, width proportional to value, depth downward. All
 * geometry comes from lib/flamegraph.ts (pure). Colors are CSS-var tints of the
 * --chart-N palette (via color-mix on tokens, so text stays readable and the
 * whole thing re-themes for free); runtime/aggregate frames use --muted grey.
 *
 * Interactions: hover → tooltip (full name, samples, % of total, % of parent);
 * click → zoom (the node fills the width, breadcrumb to return); an active
 * search desaturates non-matching frames. Sub-0.5%-wide frames are folded into
 * a "…" placeholder and re-expand when their parent is zoomed.
 */

const ROW_H = 23;

interface FlamegraphProps {
  tree: FlameNode;
  /** Absolute total (root value) for the "% of total" readout. */
  total: number;
  query: string;
  className?: string;
}

function positionTooltipElement(el: HTMLDivElement | null, x: number, y: number): void {
  if (!el || typeof window === "undefined") return;
  const flipX = x > window.innerWidth - 320;
  const flipY = y > window.innerHeight - 160;
  el.style.left = flipX ? "" : `${x + 14}px`;
  el.style.right = flipX ? `${window.innerWidth - x + 14}px` : "";
  el.style.top = flipY ? "" : `${y + 14}px`;
  el.style.bottom = flipY ? `${window.innerHeight - y + 14}px` : "";
}

export function Flamegraph({ tree, total, query, className }: FlamegraphProps) {
  const { t } = useTranslation();
  const [focusPath, setFocusPath] = useState<FlameNode[]>([tree]);
  const [hoveredNode, setHoveredNode] = useState<FlameLayoutNode | null>(null);
  const pointerRef = useRef({ x: 0, y: 0 });
  const tooltipRef = useRef<HTMLDivElement>(null);

  // Re-anchor the focus to the (possibly new) tree on every data refresh,
  // tolerating a stale path by walking child names.
  const safePath = useMemo(() => resolveFocus(tree, focusPath), [tree, focusPath]);
  const layout = useMemo(() => computeLayout(safePath, query), [safePath, query]);
  const searchActive = query.trim().length > 0;

  const zoom = useCallback((node: FlameLayoutNode) => {
    if (node.aggregated || node.pathFromFocus.length === 0) return;
    setFocusPath((prev) => {
      const anchored = resolveFocus(tree, prev);
      return [...anchored, ...node.pathFromFocus];
    });
    setHoveredNode(null);
  }, [tree]);

  const handleBarEnter = useCallback((node: FlameLayoutNode, x: number, y: number) => {
    pointerRef.current = { x, y };
    positionTooltipElement(tooltipRef.current, x, y);
    setHoveredNode((prev) => (prev?.key === node.key ? prev : node));
  }, []);

  const handleBarMove = useCallback((x: number, y: number) => {
    pointerRef.current = { x, y };
    positionTooltipElement(tooltipRef.current, x, y);
  }, []);

  useLayoutEffect(() => {
    if (hoveredNode) {
      positionTooltipElement(tooltipRef.current, pointerRef.current.x, pointerRef.current.y);
    }
  }, [hoveredNode]);

  return (
    <div className={cn("overflow-hidden rounded-lg border border-border", className)}>
      {/* Breadcrumb / zoom trail */}
      <div className="flex items-center gap-1 overflow-x-auto border-b border-border bg-muted/30 px-3 py-1.5 text-xs">
        <button
          type="button"
          onClick={() => setFocusPath([tree])}
          className="flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 text-muted-foreground hover:bg-accent hover:text-foreground"
          aria-label={t("profiling.resetZoom")}
        >
          <Home className="size-3" />
        </button>
        {safePath.map((node, i) => {
          const last = i === safePath.length - 1;
          return (
            <div key={`${i}:${node.name}`} className="flex shrink-0 items-center gap-1">
              <ChevronRight className="size-3 text-muted-foreground/50" />
              <button
                type="button"
                onClick={() => setFocusPath(safePath.slice(0, i + 1))}
                disabled={last}
                className={cn(
                  "max-w-[280px] truncate rounded px-1.5 py-0.5 font-mono",
                  last
                    ? "text-foreground"
                    : "text-muted-foreground hover:bg-accent hover:text-foreground",
                )}
                title={node.name}
              >
                {node.name}
              </button>
            </div>
          );
        })}
      </div>

      {/* Icicle canvas */}
      <div
        className="relative w-full bg-background"
        style={{ height: layout.depthCount * ROW_H }}
        onMouseLeave={() => setHoveredNode(null)}
      >
        {layout.nodes.map((node) => (
          <FlameBar
            key={node.key}
            node={node}
            searchActive={searchActive}
            isHover={hoveredNode?.key === node.key}
            onZoom={zoom}
            onEnter={handleBarEnter}
            onMove={handleBarMove}
          />
        ))}
      </div>

      {hoveredNode && <FlameTooltip tooltipRef={tooltipRef} node={hoveredNode} total={total} />}
    </div>
  );
}

const FlameBar = memo(function FlameBar({
  node,
  searchActive,
  isHover,
  onZoom,
  onEnter,
  onMove,
}: {
  node: FlameLayoutNode;
  searchActive: boolean;
  isHover: boolean;
  onZoom: (node: FlameLayoutNode) => void;
  onEnter: (node: FlameLayoutNode, x: number, y: number) => void;
  onMove: (x: number, y: number) => void;
}) {
  const wide = node.x1 - node.x0;
  const showLabel = wide > 0.02;
  const dim = searchActive && !node.matched;
  const tint = tintFor(node, isHover);
  const accent =
    node.aggregated || node.runtime ? "var(--border)" : chartVar(node.colorIndex);
  return (
    <div
      role="button"
      tabIndex={node.aggregated ? -1 : 0}
      title={node.aggregated ? undefined : node.name}
      onClick={() => onZoom(node)}
      onKeyDown={(e) => {
        if (e.key === "Enter") onZoom(node);
      }}
      onMouseMove={(e) => onMove(e.clientX, e.clientY)}
      onMouseEnter={(e) => onEnter(node, e.clientX, e.clientY)}
      className={cn(
        "absolute flex items-center overflow-hidden rounded-[3px] border-l-2 px-1.5 text-[10px] leading-none transition-[filter,opacity]",
        node.aggregated ? "cursor-default text-muted-foreground italic" : "cursor-pointer text-foreground",
        node.matched && searchActive && "ring-1 ring-ring ring-inset",
      )}
      style={{
        left: `${node.x0 * 100}%`,
        width: `${wide * 100}%`,
        top: node.depth * ROW_H,
        height: ROW_H - 2,
        backgroundColor: tint,
        borderLeftColor: accent,
        opacity: dim ? 0.32 : 1,
      }}
    >
      {showLabel && (
        <span className="truncate font-mono">
          {node.aggregated ? node.name : shortName(node.name)}
        </span>
      )}
    </div>
  );
});

function FlameTooltip({
  tooltipRef,
  node,
  total,
}: {
  tooltipRef: React.RefObject<HTMLDivElement | null>;
  node: FlameLayoutNode;
  total: number;
}) {
  const { t } = useTranslation();
  return (
    <div
      ref={tooltipRef}
      className="pointer-events-none fixed z-50 max-w-[320px] rounded-md border border-border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-md"
    >
      <div className="mb-1 break-all font-mono font-medium">
        {node.aggregated ? t("profiling.aggregatedFrames", { count: node.aggregatedCount }) : node.name}
      </div>
      <div className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5 text-muted-foreground">
        <span>{t("profiling.samples")}</span>
        <span className="text-right font-medium tabular-nums text-foreground">
          {node.value.toLocaleString()}
        </span>
        <span>{t("profiling.ofTotal")}</span>
        <span className="text-right font-medium tabular-nums text-foreground">
          {formatPercent(total > 0 ? node.value / total : 0)}
        </span>
        <span>{t("profiling.ofParent")}</span>
        <span className="text-right font-medium tabular-nums text-foreground">
          {formatPercent(node.parentValue > 0 ? node.value / node.parentValue : 0)}
        </span>
      </div>
    </div>
  );
}

/** Tint a block: a light wash of its palette color over the card surface. */
function tintFor(node: FlameLayoutNode, hovered: boolean): string {
  if (node.aggregated || node.runtime) {
    return `color-mix(in oklab, var(--muted) ${hovered ? 90 : 62}%, var(--card))`;
  }
  const pct = hovered ? 42 : node.matched ? 34 : 22;
  return `color-mix(in oklab, ${chartVar(node.colorIndex)} ${pct}%, var(--card))`;
}

/** Trim the leading module path for the on-block label (tooltip has the full). */
function shortName(name: string): string {
  const slash = name.lastIndexOf("/");
  return slash >= 0 ? name.slice(slash + 1) : name;
}
