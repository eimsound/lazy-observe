import assert from "node:assert/strict";
import { test } from "vitest";

import {
  PROJECT_SCOPES,
  buildCreateUserAPITokenPayload,
  normalizeIssuedUserAPIToken,
  normalizeUserAPITokenList,
  resolveUserTokenSnippetSlug,
} from "./user-api-tokens-contract.ts";

test("PROJECT_SCOPES matches backend token scope values", () => {
  assert.deepEqual(PROJECT_SCOPES, ["all_accessible", "selected_projects"]);
});

test("buildCreateUserAPITokenPayload enforces all_accessible vs selected_projects invariants", () => {
  assert.deepEqual(
    buildCreateUserAPITokenPayload({ name: "  local-cli  " }),
    { name: "local-cli", project_scope: "all_accessible", project_ids: [] },
  );

  assert.deepEqual(
    buildCreateUserAPITokenPayload({
      name: "prod-only",
      project_scope: "selected_projects",
      project_ids: [1, 2, 1],
    }),
    { name: "prod-only", project_scope: "selected_projects", project_ids: [1, 2] },
  );

  assert.throws(
    () =>
      buildCreateUserAPITokenPayload({
        name: "bad-empty-selected",
        project_scope: "selected_projects",
        project_ids: [],
      }),
    /at least 1/,
  );

  assert.throws(
    () =>
      buildCreateUserAPITokenPayload({
        name: "bad-all-with-ids",
        project_scope: "all_accessible",
        project_ids: [1],
      }),
    /cannot specify project_ids/,
  );
});

test("normalizeUserAPITokenList and normalizeIssuedUserAPIToken match gateway JSON including fail-closed 0-project tokens", () => {
  const wireList = [
    {
      id: "10",
      name: "global-cli",
      prefix: "lou_abc12345",
      created_at: "2026-11-21T00:00:00Z",
      last_used_at: null,
      revoked: false,
      project_scope: "all_accessible",
      project_ids: [],
    },
    {
      id: "11",
      name: "orphaned-scoped",
      prefix: "lou_def67890",
      created_at: "2026-11-21T00:00:00Z",
      last_used_at: null,
      revoked: false,
      project_scope: "selected_projects",
      project_ids: [],
    },
  ];
  assert.deepEqual(normalizeUserAPITokenList(wireList), wireList);

  const issued = normalizeIssuedUserAPIToken({
    id: 12,
    name: "staging-cli",
    prefix: "lou_11223344",
    created_at: "2026-11-21T00:00:00Z",
    last_used_at: null,
    revoked: false,
    project_scope: "selected_projects",
    project_ids: [2],
    value: "lou_11223344secret",
  });
  assert.equal(issued.id, "12");
  assert.deepEqual(issued.project_ids, [2]);
  assert.equal(issued.value, "lou_11223344secret");
});

test("resolveUserTokenSnippetSlug prefers matching selected project and falls back to <project-slug> when 0 projects", () => {
  const projects = [
    { id: "1", slug: "production" },
    { id: "2", slug: "staging" },
  ];

  assert.equal(
    resolveUserTokenSnippetSlug(
      { project_scope: "selected_projects", project_ids: [2] },
      projects,
      "production",
    ),
    "staging",
  );
  assert.equal(
    resolveUserTokenSnippetSlug(
      { project_scope: "selected_projects", project_ids: [1, 2] },
      projects,
      "staging",
    ),
    "staging",
  );
  assert.equal(
    resolveUserTokenSnippetSlug(
      { project_scope: "all_accessible", project_ids: [] },
      projects,
      "production",
    ),
    "production",
  );
  assert.equal(
    resolveUserTokenSnippetSlug(
      { project_scope: "all_accessible", project_ids: [] },
      [],
      "",
    ),
    "<project-slug>",
  );
});
