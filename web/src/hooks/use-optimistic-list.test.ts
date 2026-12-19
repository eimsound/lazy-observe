import assert from "node:assert/strict";
import { QueryClient } from "@tanstack/react-query";
import { test } from "vitest";

import {
  applyOptimisticData,
  createOptimisticListHandlers,
} from "./use-optimistic-list.ts";

test("applyOptimisticData leaves undefined cache entries untouched and updates populated entries", () => {
  assert.equal(
    applyOptimisticData<string[]>(undefined, (items) => [...items, "a"]),
    undefined,
  );
  assert.deepEqual(
    applyOptimisticData(["a", "b"], (items) => items.filter((item) => item !== "a")),
    ["b"],
  );
});

test("optimistic update and rollback preserve cached list integrity on mutation error", () => {
  const queryClient = new QueryClient();
  const key = ["issues", "prod", "open"];
  const initial = { issues: [{ id: "1" }, { id: "2" }], total: 2 };
  queryClient.setQueryData(key, initial);

  const previous = queryClient.getQueryData<typeof initial>(key);
  queryClient.setQueryData<typeof initial>(key, (old) =>
    applyOptimisticData(old, (data) => ({
      ...data,
      issues: data.issues.filter((item) => item.id !== "1"),
    })),
  );
  assert.deepEqual(queryClient.getQueryData(key), { issues: [{ id: "2" }], total: 2 });

  // Simulate rollback on error.
  if (previous !== undefined) {
    queryClient.setQueryData(key, previous);
  }
  assert.deepEqual(queryClient.getQueryData(key), initial);
});

test("createOptimisticListHandlers rolls back and invalidates the snapshotted project/page key when active key changes mid-flight", async () => {
  const queryClient = new QueryClient();
  const alphaKey = ["issues", "alpha", "open", 1] as const;
  const betaKey = ["issues", "beta", "open", 1] as const;
  const alphaInitial = { issues: [{ id: "a1" }, { id: "a2" }], total: 2 };
  const betaInitial = { issues: [{ id: "b1" }], total: 1 };
  queryClient.setQueryData(alphaKey, alphaInitial);
  queryClient.setQueryData(betaKey, betaInitial);

  const invalidated: unknown[] = [];
  const origInvalidate = queryClient.invalidateQueries.bind(queryClient);
  queryClient.invalidateQueries = ((filters: { queryKey?: unknown }) => {
    invalidated.push(filters?.queryKey);
    return origInvalidate(filters as Parameters<typeof origInvalidate>[0]);
  }) as typeof queryClient.invalidateQueries;

  let activeProject = "alpha";
  const errors: Array<string | null> = [];
  const handlers = createOptimisticListHandlers<
    typeof alphaInitial,
    { id: string }
  >(queryClient, () => ({
    queryKey: ["issues", activeProject, "open", 1],
    invalidateKey: ["issues", activeProject],
    optimisticUpdate: (old, { id }) => ({
      ...old,
      issues: old.issues.filter((item) => item.id !== id),
    }),
    onErrorMessage: (msg) => errors.push(msg),
    fallbackError: "update failed",
  }));

  const context = handlers.onMutate({ id: "a1" });
  assert.deepEqual(queryClient.getQueryData(alphaKey), {
    issues: [{ id: "a2" }],
    total: 2,
  });

  // Switch project while the HTTP mutation is still in flight.
  activeProject = "beta";

  const boom = new Error("conflict");
  handlers.onError(boom, { id: "a1" }, context);
  await handlers.onSettled(undefined, boom, { id: "a1" }, context);

  // Alpha must roll back to its pre-mutation snapshot; Beta must NOT be overwritten.
  assert.deepEqual(queryClient.getQueryData(alphaKey), alphaInitial);
  assert.deepEqual(queryClient.getQueryData(betaKey), betaInitial);
  assert.deepEqual(invalidated, [["issues", "alpha"]]);
  assert.deepEqual(errors, [null, "conflict"]);
});
