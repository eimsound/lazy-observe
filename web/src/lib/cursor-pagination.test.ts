import assert from "node:assert/strict";
import { test } from "vitest";

import {
  INITIAL_CURSOR_PAGINATION,
  canGoBackCursor,
  initialCursorPagination,
  popCursorPage,
  pushCursorPage,
} from "./cursor-pagination.ts";

test("cursor pagination preserves page 1 (undefined) so page 2 can return to page 1", () => {
  const page1 = INITIAL_CURSOR_PAGINATION;
  assert.equal(page1.before, undefined);
  assert.equal(canGoBackCursor(page1), false);

  const page2 = pushCursorPage(page1, 500);
  assert.equal(page2.before, 500);
  assert.deepEqual(page2.history, [undefined]);
  assert.equal(canGoBackCursor(page2), true);

  const page3 = pushCursorPage(page2, 400);
  assert.equal(page3.before, 400);
  assert.deepEqual(page3.history, [undefined, 500]);

  const backToPage2 = popCursorPage(page3);
  assert.equal(backToPage2.before, 500);
  assert.deepEqual(backToPage2.history, [undefined]);
  assert.equal(canGoBackCursor(backToPage2), true);

  const backToPage1 = popCursorPage(backToPage2);
  assert.equal(backToPage1.before, undefined);
  assert.deepEqual(backToPage1.history, []);
  assert.equal(canGoBackCursor(backToPage1), false);
});

test("popping on page 1 is a safe no-op", () => {
  const same = popCursorPage(INITIAL_CURSOR_PAGINATION);
  assert.deepEqual(same, INITIAL_CURSOR_PAGINATION);
});

test("cursor pagination supports composite keyset cursors", () => {
  interface CompositeCursor {
    before_starts_at: string;
    before_id: string;
  }
  const page1 = initialCursorPagination<CompositeCursor>();
  const c1: CompositeCursor = { before_starts_at: "2026-11-21T00:05:00Z", before_id: "10" };
  const c2: CompositeCursor = { before_starts_at: "2026-11-21T00:05:00Z", before_id: "8" };

  const page2 = pushCursorPage(page1, c1);
  assert.deepEqual(page2.before, c1);
  assert.equal(canGoBackCursor(page2), true);

  const page3 = pushCursorPage(page2, c2);
  assert.deepEqual(page3.before, c2);

  assert.deepEqual(popCursorPage(page3).before, c1);
  assert.equal(popCursorPage(popCursorPage(page3)).before, undefined);
  assert.equal(canGoBackCursor(popCursorPage(popCursorPage(page3))), false);
});
