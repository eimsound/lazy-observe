import assert from "node:assert/strict";
import { test } from "vitest";

import { safeMarkdownHref } from "./log-message-renderers.tsx";

test("safeMarkdownHref rejects backslash, protocol-relative, control-char, and javascript open-redirects", () => {
  assert.equal(safeMarkdownHref("/\\evil.example/phish"), null);
  assert.equal(safeMarkdownHref("//evil.example/phish"), null);
  assert.equal(safeMarkdownHref("/\t/evil.example"), null);
  assert.equal(safeMarkdownHref("/foo\\bar"), null);
  assert.equal(safeMarkdownHref("javascript:alert(1)"), null);
  assert.equal(safeMarkdownHref("data:text/html,<script>alert(1)</script>"), null);
});

test("safeMarkdownHref allows safe in-app paths, anchors, http(s) URLs, and mailto links", () => {
  assert.equal(safeMarkdownHref("/logs?query=error"), "/logs?query=error");
  assert.equal(safeMarkdownHref("#trace-span"), "#trace-span");
  assert.equal(safeMarkdownHref("https://example.com/runbook"), "https://example.com/runbook");
  assert.equal(safeMarkdownHref("http://127.0.0.1:8080/healthz"), "http://127.0.0.1:8080/healthz");
  assert.equal(safeMarkdownHref("mailto:oncall@example.com"), "mailto:oncall@example.com");
});
