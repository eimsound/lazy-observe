import assert from "node:assert/strict";
import { afterEach, test } from "vitest";

import { copyToClipboard } from "./clipboard.ts";

const originalNavigator = globalThis.navigator;
const originalDocument = globalThis.document;

afterEach(() => {
  Object.defineProperty(globalThis, "navigator", {
    value: originalNavigator,
    configurable: true,
    writable: true,
  });
  Object.defineProperty(globalThis, "document", {
    value: originalDocument,
    configurable: true,
    writable: true,
  });
});

test("copyToClipboard writes via navigator.clipboard when available", async () => {
  let written = "";
  Object.defineProperty(globalThis, "navigator", {
    value: {
      clipboard: {
        writeText: async (text: string) => {
          written = text;
        },
      },
    },
    configurable: true,
    writable: true,
  });

  assert.equal(await copyToClipboard("promql_expr"), true);
  assert.equal(written, "promql_expr");
});

test("copyToClipboard falls back to execCommand when navigator.clipboard is missing or rejects", async () => {
  let execCopied = "";
  let removed = false;
  const fakeTextarea = {
    value: "",
    style: {} as Record<string, string>,
    setAttribute() {},
    select() {},
    remove() {
      removed = true;
    },
  };
  Object.defineProperty(globalThis, "navigator", {
    value: {
      clipboard: {
        writeText: async () => {
          throw new Error("NotAllowedError");
        },
      },
    },
    configurable: true,
    writable: true,
  });
  Object.defineProperty(globalThis, "document", {
    value: {
      createElement: () => fakeTextarea,
      body: { appendChild() {} },
      execCommand: (cmd: string) => {
        if (cmd === "copy") {
          execCopied = fakeTextarea.value;
          return true;
        }
        return false;
      },
    },
    configurable: true,
    writable: true,
  });

  assert.equal(await copyToClipboard("fallback-text"), true);
  assert.equal(execCopied, "fallback-text");
  assert.equal(removed, true);
});

test("copyToClipboard returns false without throwing when no clipboard mechanism is available", async () => {
  Object.defineProperty(globalThis, "navigator", {
    value: {},
    configurable: true,
    writable: true,
  });
  Object.defineProperty(globalThis, "document", {
    value: undefined,
    configurable: true,
    writable: true,
  });

  assert.equal(await copyToClipboard("no-dom"), false);
});
