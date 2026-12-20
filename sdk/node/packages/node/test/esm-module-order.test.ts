import { execFile } from "node:child_process";
import { existsSync, mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import type { AddressInfo } from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { promisify } from "node:util";
import { describe, expect, it } from "vitest";

const execFileAsync = promisify(execFile);

const PKG_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const DIST_ESM = path.join(PKG_DIR, "dist", "index.js");
const EXPRESS_ESM = pathToFileURL(path.join(PKG_DIR, "node_modules", "express", "index.js")).href;

interface DecodedSpan {
  name: string;
  attributes: Record<string, string>;
}

function readVarint(buf: Buffer, offset: number): { value: number; next: number } {
  let value = 0;
  let shift = 0;
  let pos = offset;
  while (pos < buf.length) {
    const byte = buf[pos++]!;
    value += (byte & 0x7f) * 2 ** shift;
    if ((byte & 0x80) === 0) {
      return { value, next: pos };
    }
    shift += 7;
  }
  throw new Error("truncated protobuf varint");
}

function iterFields(buf: Buffer): Array<{ field: number; wire: number; bytes?: Buffer }> {
  const out: Array<{ field: number; wire: number; bytes?: Buffer }> = [];
  let pos = 0;
  while (pos < buf.length) {
    const tag = readVarint(buf, pos);
    pos = tag.next;
    const field = Math.floor(tag.value / 8);
    const wire = tag.value & 7;
    if (wire === 0) {
      pos = readVarint(buf, pos).next;
      out.push({ field, wire });
    } else if (wire === 1) {
      pos += 8;
      out.push({ field, wire });
    } else if (wire === 2) {
      const len = readVarint(buf, pos);
      pos = len.next;
      out.push({ field, wire, bytes: buf.subarray(pos, pos + len.value) });
      pos += len.value;
    } else if (wire === 5) {
      pos += 4;
      out.push({ field, wire });
    } else {
      throw new Error(`unsupported protobuf wire type ${wire}`);
    }
  }
  return out;
}

function decodeOtlpTraceSpans(payload: Buffer): DecodedSpan[] {
  const spans: DecodedSpan[] = [];
  for (const rs of iterFields(payload)) {
    if (rs.field !== 1 || !rs.bytes) continue;
    for (const ss of iterFields(rs.bytes)) {
      if (ss.field !== 2 || !ss.bytes) continue;
      for (const sp of iterFields(ss.bytes)) {
        if (sp.field !== 2 || !sp.bytes) continue;
        let name = "";
        const attributes: Record<string, string> = {};
        for (const f of iterFields(sp.bytes)) {
          if (f.field === 5 && f.bytes) {
            name = f.bytes.toString("utf8");
          } else if (f.field === 9 && f.bytes) {
            let key = "";
            let val: string | undefined;
            for (const kv of iterFields(f.bytes)) {
              if (kv.field === 1 && kv.bytes) key = kv.bytes.toString("utf8");
              if (kv.field === 2 && kv.bytes) {
                for (const av of iterFields(kv.bytes)) {
                  if (av.field === 1 && av.bytes) val = av.bytes.toString("utf8");
                }
              }
            }
            if (key && val !== undefined) {
              attributes[key] = val;
            }
          }
        }
        spans.push({ name, attributes });
      }
    }
  }
  return spans;
}

async function startOtlpTraceSink(): Promise<{
  origin: string;
  spans: DecodedSpan[];
  close(): Promise<void>;
}> {
  const spans: DecodedSpan[] = [];
  const server = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      if (req.url === "/v1/traces") {
        spans.push(...decodeOtlpTraceSpans(Buffer.concat(chunks)));
      }
      res.writeHead(200, { "Content-Type": "application/x-protobuf" });
      res.end();
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address() as AddressInfo;
  return {
    origin: `http://127.0.0.1:${port}`,
    spans,
    close: () => new Promise<void>((resolve) => server.close(() => resolve())),
  };
}

function writeRouteModules(dir: string): void {
  const routesDir = path.join(dir, "routes");
  mkdirSync(routesDir, { recursive: true });

  writeFileSync(
    path.join(routesDir, "orders.mjs"),
    `import express from ${JSON.stringify(EXPRESS_ESM)};
export const ordersRouter = express.Router({ mergeParams: true });
ordersRouter.get("/:orderId", (_req, res) => res.json({ ok: true }));
`,
  );

  writeFileSync(
    path.join(routesDir, "users.mjs"),
    `import express from ${JSON.stringify(EXPRESS_ESM)};
import { ordersRouter } from "./orders.mjs";
export const usersRouter = express.Router();
usersRouter.get("/:id", (_req, res) => res.json({ ok: true }));
usersRouter.use("/:id/orders", ordersRouter);
`,
  );

  writeFileSync(
    path.join(routesDir, "api.mjs"),
    `import express from ${JSON.stringify(EXPRESS_ESM)};
import { usersRouter } from "./users.mjs";
export const apiRouter = express.Router();
apiRouter.get("/health", (_req, res) => res.json({ ok: true }));
apiRouter.use("/users", usersRouter);
`,
  );

  // Middle mount registered at module-evaluation time (used to test partial-template prevention).
  writeFileSync(
    path.join(routesDir, "mid.mjs"),
    `import express from ${JSON.stringify(EXPRESS_ESM)};
export const midOuter = express.Router();
export const midCenter = express.Router();
midOuter.use("/v2/:ver", midCenter);
`,
  );
}

describe("ESM module load order for Express mount tracking", () => {
  it("reports full nested templates when an instrument module is imported first", async () => {
    expect(existsSync(DIST_ESM), "run pnpm build before pnpm test").toBe(true);
    const sink = await startOtlpTraceSink();
    const tmp = mkdtempSync(path.join(os.tmpdir(), "lo-esm-order-good-"));
    try {
      writeRouteModules(tmp);
      const sdkUrl = pathToFileURL(DIST_ESM).href;
      writeFileSync(
        path.join(tmp, "instrument.mjs"),
        `import { init } from ${JSON.stringify(sdkUrl)};
export const lo = init({
  dsn: process.env.LO_TEST_DSN,
  serviceName: "esm-good",
  metrics: false,
  logs: false,
  traces: true,
  profiling: false,
});
`,
      );
      writeFileSync(
        path.join(tmp, "main.mjs"),
        `import { lo } from "./instrument.mjs";
import express from ${JSON.stringify(EXPRESS_ESM)};
import { usersRouter } from "./routes/users.mjs";
import { apiRouter } from "./routes/api.mjs";

const app = express();
app.use(lo.express());
app.use("/users", usersRouter);
app.use("/api", apiRouter);

const srv = await new Promise((resolve) => {
  const s = app.listen(0, "127.0.0.1", () => resolve(s));
});
const { port } = srv.address();
for (const p of ["/users/7", "/api/health", "/users/7/orders/3", "/api/users/7", "/api/users/7/orders/3"]) {
  const r = await fetch(\`http://127.0.0.1:\${port}\${p}\`);
  if (r.status !== 200) throw new Error(\`unexpected status \${r.status} for \${p}\`);
  await r.arrayBuffer();
}
await new Promise((resolve) => srv.close(resolve));
await lo.shutdown({ timeoutMs: 5_000 });
`,
      );

      await execFileAsync(process.execPath, [path.join(tmp, "main.mjs")], {
        env: { ...process.env, LO_TEST_DSN: `${sink.origin}/p/test@lo_tok` },
      });

      const observed = sink.spans.map((s) => ({
        path: s.attributes["url.path"],
        name: s.name,
        route: s.attributes["http.route"],
      }));
      expect(observed).toEqual([
        { path: "/users/7", name: "GET /users/:id", route: "/users/:id" },
        { path: "/api/health", name: "GET /api/health", route: "/api/health" },
        { path: "/users/7/orders/3", name: "GET /users/:id/orders/:orderId", route: "/users/:id/orders/:orderId" },
        { path: "/api/users/7", name: "GET /api/users/:id", route: "/api/users/:id" },
        {
          path: "/api/users/7/orders/3",
          name: "GET /api/users/:id/orders/:orderId",
          route: "/api/users/:id/orders/:orderId",
        },
      ]);
    } finally {
      await sink.close();
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("omits http.route (never emits a partial template) when route modules are imported before init()", async () => {
    expect(existsSync(DIST_ESM), "run pnpm build before pnpm test").toBe(true);
    const sink = await startOtlpTraceSink();
    const tmp = mkdtempSync(path.join(os.tmpdir(), "lo-esm-order-bad-"));
    try {
      writeRouteModules(tmp);
      const sdkUrl = pathToFileURL(DIST_ESM).href;
      // Wrong order: static route imports execute router.use(...) BEFORE init() runs.
      writeFileSync(
        path.join(tmp, "main.mjs"),
        `import express from ${JSON.stringify(EXPRESS_ESM)};
import { init } from ${JSON.stringify(sdkUrl)};
import { usersRouter } from "./routes/users.mjs";
import { apiRouter } from "./routes/api.mjs";
import { midOuter, midCenter } from "./routes/mid.mjs";

const lo = init({
  dsn: process.env.LO_TEST_DSN,
  serviceName: "esm-bad",
  metrics: false,
  logs: false,
  traces: true,
  profiling: false,
});

const app = express();
app.use(lo.express());
app.use("/users", usersRouter);
app.use("/api", apiRouter);

// Middle mount (/v2/:ver) ran in mid.mjs BEFORE init(); outer and inner run AFTER init().
const inner = express.Router();
inner.get("/s/:id", (_req, res) => res.json({ ok: true }));
midCenter.use("/v3", inner);
app.use("/premid2/:p", midOuter);

const srv = await new Promise((resolve) => {
  const s = app.listen(0, "127.0.0.1", () => resolve(s));
});
const { port } = srv.address();
for (const p of [
  "/users/7",
  "/api/health",
  "/users/7/orders/3",
  "/api/users/7",
  "/api/users/7/orders/3",
  "/premid2/PP/v2/77/v3/s/1",
]) {
  const r = await fetch(\`http://127.0.0.1:\${port}\${p}\`);
  if (r.status !== 200) throw new Error(\`unexpected status \${r.status} for \${p}\`);
  await r.arrayBuffer();
}
await new Promise((resolve) => srv.close(resolve));
await lo.shutdown({ timeoutMs: 5_000 });
`,
      );

      await execFileAsync(process.execPath, [path.join(tmp, "main.mjs")], {
        env: { ...process.env, LO_TEST_DSN: `${sink.origin}/p/test@lo_tok` },
      });

      const observed = sink.spans.map((s) => ({
        path: s.attributes["url.path"],
        name: s.name,
        route: s.attributes["http.route"],
      }));
      expect(observed).toEqual([
        { path: "/users/7", name: "GET /users/:id", route: "/users/:id" },
        { path: "/api/health", name: "GET /api/health", route: "/api/health" },
        { path: "/users/7/orders/3", name: "GET", route: undefined },
        { path: "/api/users/7", name: "GET", route: undefined },
        { path: "/api/users/7/orders/3", name: "GET", route: undefined },
        { path: "/premid2/PP/v2/77/v3/s/1", name: "GET", route: undefined },
      ]);
    } finally {
      await sink.close();
      rmSync(tmp, { recursive: true, force: true });
    }
  });
});
