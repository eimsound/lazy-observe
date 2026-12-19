import assert from "node:assert/strict";
import { test } from "vitest";

import type { FlameNode } from "@/lib/api/profiles";
import {
  MIN_WIDTH,
  computeLayout,
  countMatches,
  frameColor,
  isRuntimeFrame,
  moduleKey,
  resolveFocus,
} from "./flamegraph";

const SAMPLE_TREE: FlameNode = {
  name: "root",
  value: 10_000,
  children: [
    {
      name: "github.com/eimsound/lazy-observe/internal/gateway.serve",
      value: 9_980,
      children: [
        { name: "runtime.mallocgc", value: 3_000 },
        { name: "encoding/json.Marshal", value: 6_980 },
      ],
    },
    {
      name: "tiny.parent",
      value: 10,
      children: [{ name: "needleInHaystack", value: 10 }],
    },
    {
      name: "tiny.other",
      value: 10,
    },
  ],
};

test("computeLayout returns an empty layout instead of throwing when focusPath is empty", () => {
  const empty = computeLayout([], "needle");
  assert.deepEqual(empty, { nodes: [], depthCount: 1, focusValue: 0 });
});

test("folded tiny aggregate preserves matched=true when any folded frame or descendant matches query", () => {
  assert.equal(countMatches(SAMPLE_TREE, "needle"), 1);
  const layout = computeLayout([SAMPLE_TREE], "needle");
  const agg = layout.nodes.find((node) => node.aggregated);
  assert.ok(agg, "expected tiny siblings below MIN_WIDTH to fold into aggregate placeholder");
  assert.equal(agg.aggregatedCount, 2);
  assert.ok(agg.x1 - agg.x0 < MIN_WIDTH * 2);
  assert.equal(agg.matched, true);

  const unmatchedLayout = computeLayout([SAMPLE_TREE], "nonexistent_symbol");
  const unmatchedAgg = unmatchedLayout.nodes.find((node) => node.aggregated);
  assert.equal(unmatchedAgg?.matched, false);
});

test("resolveFocus, moduleKey, and isRuntimeFrame classify frames deterministically", () => {
  assert.equal(isRuntimeFrame("runtime.mallocgc"), true);
  assert.equal(isRuntimeFrame("syscall.Syscall"), true);
  assert.equal(isRuntimeFrame("github.com/eimsound/lazy-observe/internal/gateway.serve"), false);
  assert.equal(
    moduleKey("github.com/eimsound/lazy-observe/internal/gateway.(*Gateway).Serve"),
    "github.com/eimsound/lazy-observe",
  );
  assert.equal(frameColor("runtime.gopark").colorIndex, 0);

  const staleChild: FlameNode = { name: "vanished", value: 1 };
  const resolved = resolveFocus(SAMPLE_TREE, [SAMPLE_TREE, SAMPLE_TREE.children![0], staleChild]);
  assert.equal(resolved.length, 2);
  assert.equal(resolved[1].name, SAMPLE_TREE.children![0].name);
});
