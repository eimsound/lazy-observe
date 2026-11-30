import assert from "node:assert/strict";
import { test } from "vitest";

import {
  buildUpsertProjectMemberPayload,
  filterAddableProjectUsers,
  normalizeProject,
  normalizeProjectList,
  normalizeProjectMember,
  normalizeProjectMemberList,
} from "./projects-contract.ts";

test("normalizeProject accepts GET /api/projects wire JSON including effective role", () => {
  const wire = [
    {
      id: "1",
      name: "Default",
      slug: "default",
      created_at: "2026-11-21T00:00:00Z",
      role: "member",
    },
    {
      id: 2,
      name: "lazy-observe",
      slug: "lazy-observe",
      created_at: "2026-11-21T00:00:00Z",
      role: "viewer",
    },
    {
      id: "3",
      name: "Admin Created",
      slug: "admin-created",
      created_at: "2026-11-21T00:00:00Z",
    },
  ];

  assert.deepEqual(normalizeProjectList(wire), [
    { id: "1", name: "Default", slug: "default", created_at: "2026-11-21T00:00:00Z", role: "member" },
    { id: "2", name: "lazy-observe", slug: "lazy-observe", created_at: "2026-11-21T00:00:00Z", role: "viewer" },
    { id: "3", name: "Admin Created", slug: "admin-created", created_at: "2026-11-21T00:00:00Z" },
  ]);
  assert.deepEqual(normalizeProjectList(null), []);
  assert.throws(() => normalizeProject({ id: "1", name: "Bad", slug: "bad", role: "user" }), /role/);
});

test("normalizeProjectMemberList matches GET /api/projects/:id/members JSON", () => {
  const wire = {
    members: [
      {
        user_id: 2,
        username: "alice",
        display_name: "Alice",
        email: "alice@example.com",
        role: "member",
        created_at: "2026-11-21T00:00:00Z",
        updated_at: "2026-11-22T00:00:00Z",
      },
      {
        user_id: 4,
        username: "viewer",
        role: "viewer",
        created_at: "2026-11-21T00:00:00Z",
        updated_at: "2026-11-21T00:00:00Z",
      },
    ],
  };

  assert.deepEqual(normalizeProjectMemberList(wire), [
    {
      user_id: "2",
      username: "alice",
      display_name: "Alice",
      email: "alice@example.com",
      role: "member",
      created_at: "2026-11-21T00:00:00Z",
      updated_at: "2026-11-22T00:00:00Z",
    },
    {
      user_id: "4",
      username: "viewer",
      role: "viewer",
      created_at: "2026-11-21T00:00:00Z",
      updated_at: "2026-11-21T00:00:00Z",
    },
  ]);

  assert.deepEqual(normalizeProjectMemberList({ members: null }), []);
  assert.throws(
    () =>
      normalizeProjectMember({
        user_id: 2,
        username: "admin",
        role: "admin",
        created_at: "2026-11-21T00:00:00Z",
        updated_at: "2026-11-21T00:00:00Z",
      }),
    /role/,
  );
  assert.deepEqual(buildUpsertProjectMemberPayload("viewer"), { role: "viewer" });
  assert.throws(() => buildUpsertProjectMemberPayload("admin" as never), /role/);
});

test("filterAddableProjectUsers excludes global admins and existing project members", () => {
  const users = [
    { id: "1", username: "admin", role: "admin" as const, created_at: "" },
    { id: "2", username: "alice", role: "user" as const, created_at: "" },
    { id: "3", username: "bob", role: "user" as const, created_at: "" },
  ];
  const members = [
    {
      user_id: "2",
      username: "alice",
      role: "member" as const,
      created_at: "",
      updated_at: "",
    },
  ];
  assert.deepEqual(
    filterAddableProjectUsers(users, members).map((u) => u.username),
    ["bob"],
  );
});
