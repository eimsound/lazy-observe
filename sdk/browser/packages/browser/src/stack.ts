import type { StackFrame } from "./types";

const EXTENSION = /^(?:chrome|moz|safari-web)-extension:/i;

export function isInApp(filename: string, origin?: string): boolean {
  if (!filename || filename === "<anonymous>" || filename.startsWith("eval")) return true;
  if (EXTENSION.test(filename)) return false;
  try {
    const base = origin ?? (typeof location === "undefined" ? undefined : location.origin);
    if (!base) return !/^https?:/i.test(filename);
    return new URL(filename, base).origin === base;
  } catch { return false; }
}

const MAX_STACK_LINE_LENGTH = 4_096;
const MAX_SCANNED_STACK_LINES = 512;

function isAsciiDigits(value: string): boolean {
  if (value.length === 0) return false;
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code < 48 || code > 57) return false;
  }
  return true;
}

function numeric(value?: string): number | undefined {
  if (!value) return undefined;
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : undefined;
}

function splitTrailingLineCol(location: string): { rawFile: string; line: string; col?: string } | undefined {
  const lastColon = location.lastIndexOf(":");
  if (lastColon <= 0) return undefined;
  const tail = location.slice(lastColon + 1);
  if (!isAsciiDigits(tail)) return undefined;

  const prevColon = location.lastIndexOf(":", lastColon - 1);
  if (prevColon > 0) {
    const middle = location.slice(prevColon + 1, lastColon);
    if (isAsciiDigits(middle)) {
      return { rawFile: location.slice(0, prevColon), line: middle, col: tail };
    }
  }
  return { rawFile: location.slice(0, lastColon), line: tail };
}

function parseLine(line: string, origin?: string): StackFrame | undefined {
  if (line.length > MAX_STACK_LINE_LENGTH) return undefined;
  const trimmed = line.trim();
  // Skip Chrome/V8 error header lines (e.g. "TypeError: boom" or "Error"), without dropping
  // Firefox/Safari function frames whose names end in "Error" (e.g. "handleError@https://...").
  if (!trimmed || /^[\w$]*Error(?::|$)/.test(trimmed)) return undefined;
  let fn = "<anonymous>";
  let location = "";
  if (trimmed.startsWith("at") && trimmed.length > 2 && /\s/.test(trimmed[2]!)) {
    const body = trimmed.slice(3).trimStart();
    if (!body) return undefined;
    let matchedParen = false;
    if (body.endsWith(")")) {
      // The location opens at the first parenthesis preceded by whitespace; names may contain their own.
      const firstParen = body.search(/\s\(/) + 1;
      if (firstParen > 0) {
        let fnEnd = firstParen - 1;
        while (fnEnd > 0 && /\s/.test(body[fnEnd - 1]!)) fnEnd--;
        if (fnEnd > 0) {
          fn = body.slice(0, fnEnd);
          location = body.slice(firstParen + 1, -1);
          matchedParen = true;
        }
      }
    }
    if (!matchedParen) {
      location = body;
    }
  } else {
    const atIndex = trimmed.indexOf("@");
    if (atIndex === -1) return undefined;
    fn = trimmed.slice(0, atIndex);
    location = trimmed.slice(atIndex + 1);
  }

  // Keep the final URL inside Chrome eval frames; line/column always come last.
  // Match :line:col before :line so line-only frames populate lineno rather than colno.
  const loc = splitTrailingLineCol(location);
  if (!loc) return undefined;
  let filename = loc.rawFile.replace(/^async\s+/, "");
  if (filename.includes(", ")) filename = filename.slice(filename.lastIndexOf(", ") + 2);
  if (!filename) filename = "<anonymous>";
  return {
    function: fn || "<anonymous>",
    filename,
    lineno: numeric(loc.line),
    colno: numeric(loc.col),
    in_app: isInApp(filename, origin)
  };
}

export function parseStack(stack?: string, origin?: string): StackFrame[] {
  if (!stack) return [];
  const lines = stack.split("\n");
  const limit = Math.min(lines.length, MAX_SCANNED_STACK_LINES);
  const frames: StackFrame[] = [];
  for (let i = 0; i < limit; i++) {
    const frame = parseLine(lines[i]!, origin);
    if (frame) frames.push(frame);
  }
  return frames.reverse();
}
