import { randomUUID } from "node:crypto";
import type { SpanContext } from "@opentelemetry/api";
export {
  estimateJsonBytes,
  MAX_ERROR_EVENT_BYTES,
  sanitizeErrorEvent,
  sanitizeUrl,
  trimErrorEventToBudget,
  truncateText,
} from "./sanitize.js";

export interface StackFrame {
  function: string;
  filename: string;
  lineno?: number;
  colno?: number;
  abs_path?: string;
  module?: string;
  in_app: boolean;
}

export interface ErrorEvent {
  event_id: string;
  timestamp: string;
  platform: "node";
  release?: string;
  environment?: string;
  level: "error" | "warning";
  message: string;
  exception: { type: string; value: string; stacktrace: { frames: StackFrame[] } };
  tags?: Record<string, string>;
  contexts?: { trace?: { trace_id: string; span_id: string } };
  url?: string;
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

function parseTrailingLocation(location: string): { rawFile: string; lineno: number; colno?: number } | undefined {
  const lastColon = location.lastIndexOf(":");
  if (lastColon <= 0) return undefined;
  const tail = location.slice(lastColon + 1);
  if (!isAsciiDigits(tail)) return undefined;

  const prevColon = location.lastIndexOf(":", lastColon - 1);
  if (prevColon > 0) {
    const middle = location.slice(prevColon + 1, lastColon);
    if (isAsciiDigits(middle)) {
      const rawFile = location.slice(0, prevColon);
      if (!rawFile || rawFile.includes("(") || rawFile.includes(")")) return undefined;
      return { rawFile, lineno: Number(middle), colno: Number(tail) };
    }
  }

  const rawFile = location.slice(0, lastColon);
  if (!rawFile || rawFile.includes("(") || rawFile.includes(")")) return undefined;
  return { rawFile, lineno: Number(tail) };
}

function parseV8FrameLine(rawLine: string): { isAsync: boolean; fnName?: string; rawFile: string; lineno: number; colno?: number } | undefined {
  const line = rawLine.endsWith("\r") ? rawLine.slice(0, -1) : rawLine;
  if (line.length > MAX_STACK_LINE_LENGTH) return undefined;
  const trimmedStart = line.trimStart();
  if (!trimmedStart.startsWith("at") || trimmedStart.length <= 2) return undefined;
  const afterAt = trimmedStart[2]!;
  if (afterAt !== " " && afterAt !== "\t") return undefined;

  let rest = trimmedStart.slice(3).trimStart();
  if (!rest) return undefined;

  let isAsync = false;
  if (rest.startsWith("async") && rest.length > 5 && (rest[5] === " " || rest[5] === "\t")) {
    isAsync = true;
    rest = rest.slice(6).trimStart();
  }

  let fnName: string | undefined;
  let location = rest;
  if (rest.endsWith(")")) {
    const openParen = rest.lastIndexOf("(");
    if (openParen > 0 && (rest[openParen - 1] === " " || rest[openParen - 1] === "\t")) {
      let fnEnd = openParen - 1;
      while (fnEnd > 0 && (rest[fnEnd - 1] === " " || rest[fnEnd - 1] === "\t")) fnEnd--;
      if (fnEnd > 0) {
        fnName = rest.slice(0, fnEnd);
        location = rest.slice(openParen + 1, -1);
      }
    }
  }

  const parsedLoc = parseTrailingLocation(location);
  if (!parsedLoc) return undefined;
  return { isAsync, fnName, ...parsedLoc };
}

function decodeFilePath(rawFile: string): string {
  if (!rawFile.startsWith("file://")) return rawFile;
  let pathname: string;
  try {
    pathname = new URL(rawFile).pathname;
  } catch {
    return rawFile;
  }
  try {
    return decodeURIComponent(pathname);
  } catch {
    return pathname;
  }
}

export function safeJsonStringify(value: unknown, maxLength?: number): string {
  const seen = new WeakSet<object>();
  try {
    const serialized = JSON.stringify(value, (_key, current: unknown) => {
      if (typeof current === "bigint") return current.toString();
      if (current instanceof Error) {
        return { name: current.name, message: current.message, stack: current.stack };
      }
      if (typeof current === "object" && current !== null) {
        if (seen.has(current)) return "[Circular]";
        seen.add(current);
      }
      return current;
    });
    if (serialized === undefined) return String(value);
    if (maxLength !== undefined && serialized.length > maxLength) {
      return `${serialized.slice(0, maxLength)}...`;
    }
    return serialized;
  } catch {
    return String(value);
  }
}

export function formatNonError(value: unknown): string {
  if (typeof value === "string") return value;
  if (value === null || value === undefined) return String(value);
  if (typeof value === "object") {
    const record = value as Record<string, unknown>;
    if (typeof record.message === "string" && record.message.trim()) return record.message;
    const json = safeJsonStringify(value, 1_024);
    if (json && json !== "{}") return json;
  }
  return String(value);
}

export function parseV8Stack(stack?: string): StackFrame[] {
  if (!stack) return [];
  const frames: StackFrame[] = [];
  const lines = stack.split("\n");
  const limit = Math.min(lines.length, MAX_SCANNED_STACK_LINES + 1);
  for (let i = 1; i < limit; i++) {
    const parsed = parseV8FrameLine(lines[i]!);
    if (!parsed) continue;
    const rawFile = parsed.rawFile.trim();
    const filename = decodeFilePath(rawFile);
    const fn = `${parsed.isAsync ? "async " : ""}${parsed.fnName || "<anonymous>"}`;
    const moduleMatch = /node_modules\/(?:@([^/]+)\/)?([^/]+)/.exec(filename);
    const colno = parsed.colno;
    frames.push({
      function: fn,
      filename,
      lineno: parsed.lineno,
      ...(colno !== undefined ? { colno } : {}),
      abs_path: filename,
      ...(moduleMatch ? { module: moduleMatch[1] ? `@${moduleMatch[1]}/${moduleMatch[2]}` : moduleMatch[2] } : {}),
      in_app: !filename.includes("node_modules") && !filename.startsWith("node:") && !filename.startsWith("internal/"),
    });
  }
  return frames.reverse();
}

export function errorEvent(error: unknown, options: {
  spanContext?: SpanContext;
  release?: string;
  environment?: string;
  tags?: Record<string, string>;
  url?: string;
} = {}): ErrorEvent {
  const err = error instanceof Error ? error : new Error(formatNonError(error));
  const sc = options.spanContext;
  return {
    event_id: randomUUID(), timestamp: new Date().toISOString(), platform: "node", level: "error",
    message: err.message,
    exception: { type: err.name || "Error", value: err.message, stacktrace: { frames: parseV8Stack(err.stack) } },
    ...(options.release ? { release: options.release } : {}),
    ...(options.environment ? { environment: options.environment } : {}),
    ...(options.tags ? { tags: options.tags } : {}),
    ...(options.url ? { url: options.url } : {}),
    ...(sc?.traceId && sc.spanId ? { contexts: { trace: { trace_id: sc.traceId, span_id: sc.spanId } } } : {}),
  };
}
