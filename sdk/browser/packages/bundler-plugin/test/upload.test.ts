import { promises as fs, readFileSync } from "node:fs";
import path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { parseDsn, redactDsn, uploadSourceMaps } from "../src/index";
import { dsnFor, makeOutputDir, startServer } from "./helpers";

interface SharedDsnCorpus {
  valid: Array<{ name: string; dsn: string; endpoint: string; project: string; token: string }>;
  invalid: Array<{ name: string; dsn: string; secret?: string }>;
}

const SHARED_DSN_CORPUS = JSON.parse(
  readFileSync(path.resolve(__dirname, "../../../../testdata/dsn/cases.json"), "utf8"),
) as SharedDsnCorpus;

const cleanups: Array<() => Promise<void>> = [];
afterEach(async () => { await Promise.all(cleanups.splice(0).map((cleanup) => cleanup())); });

async function setup(status = 200) {
  const server = await startServer(status);
  const dir = await makeOutputDir();
  cleanups.push(server.close, () => fs.rm(dir, { recursive: true, force: true }));
  return { server, dir };
}

describe("uploadSourceMaps", () => {
  it("posts every map to the release endpoint with the DSN token", async () => {
    const { server, dir } = await setup();
    const result = await uploadSourceMaps({ dsn: dsnFor(server.origin), release: "rel-1.0", dir });
    expect(result).toEqual({ uploaded: 2, release: "rel-1.0" });
    expect(server.requests).toHaveLength(1);
    const [request] = server.requests;
    expect(request.method).toBe("POST");
    expect(request.url).toBe("/api/releases/rel-1.0/sourcemaps");
    expect(request.authorization).toBe("Bearer los_secret-token");
    expect(request.body).toContain('name="app.js"; filename="app.js.map"');
    expect(request.body).toContain('name="style.css"; filename="style.css.map"');
    expect(request.body).toContain('"sources":["app.ts"]');
    await expect(fs.stat(path.join(dir, "assets", "app.js.map"))).resolves.toBeTruthy();
  });

  it("normalizes Next.js dynamic route chunk names like [id] to satisfy server regex", async () => {
    const { server, dir } = await setup();
    await fs.writeFile(path.join(dir, "assets", "[id]-abc123.js.map"), '{"version":3,"sources":["[id].tsx"]}');
    const result = await uploadSourceMaps({ dsn: dsnFor(server.origin), release: "next-1", dir });
    expect(result).toEqual({ uploaded: 3, release: "next-1" });
    const [request] = server.requests;
    expect(request.body).toContain('name="_5B_id_5D_-abc123.js"; filename="_5B_id_5D_-abc123.js.map"');
    expect(request.body).not.toContain('name="[id]-abc123.js"');
  });

  it("rejects releases containing slashes or invalid characters before uploading", async () => {
    const { server, dir } = await setup();
    await expect(uploadSourceMaps({ dsn: dsnFor(server.origin), release: "rel/1", dir }))
      .rejects.toThrow(/invalid release/);
    expect(server.requests).toHaveLength(0);
  });

  it("strips local .map files even when no DSN is configured if stripSourceMaps is true", async () => {
    const { server, dir } = await setup();
    const warnings: string[] = [];
    const result = await uploadSourceMaps({
      dsn: undefined,
      release: "r",
      dir,
      stripSourceMaps: true,
      warn: (message) => warnings.push(message),
    });
    expect(result).toEqual({ uploaded: 0, skipped: "no-dsn" });
    expect(warnings[0]).toMatch(/no DSN/);
    expect(server.requests).toHaveLength(0);
    await expect(fs.stat(path.join(dir, "assets", "app.js.map"))).rejects.toMatchObject({ code: "ENOENT" });
    await expect(fs.stat(path.join(dir, "assets", "app.js"))).resolves.toBeTruthy();
  });

  it("deletes the local maps after a successful upload when stripSourceMaps is set", async () => {
    const { server, dir } = await setup();
    await uploadSourceMaps({ dsn: dsnFor(server.origin), release: "r", dir, stripSourceMaps: true });
    await expect(fs.stat(path.join(dir, "assets", "app.js.map"))).rejects.toMatchObject({ code: "ENOENT" });
    await expect(fs.stat(path.join(dir, "assets", "app.js"))).resolves.toBeTruthy();
  });

  it.each([undefined, "", "   "])("warns and skips when the DSN is %j", async (dsn) => {
    const { server, dir } = await setup();
    const warnings: string[] = [];
    const result = await uploadSourceMaps({ dsn, release: "r", dir, warn: (message) => warnings.push(message) });
    expect(result).toEqual({ uploaded: 0, skipped: "no-dsn" });
    expect(warnings).toHaveLength(1);
    expect(warnings[0]).toMatch(/no DSN/);
    expect(server.requests).toHaveLength(0);
  });

  afterEach(() => { vi.unstubAllGlobals(); });

  it("rebuilds the multipart body and timeout for a 503 retry", async () => {
    const { server, dir } = await setup();
    const attempts: RequestInit[] = [];
    vi.stubGlobal("fetch", async (_url: string, init: RequestInit) => {
      attempts.push(init);
      const body = await new Response(init.body).text();
      expect(body).toContain('"sources":["app.ts"]');
      expect(body).toContain('filename="style.css.map"');
      return new Response(null, { status: attempts.length === 1 ? 503 : 200, headers: { "Retry-After": "2" } });
    });
    const sleep = vi.fn(async (_ms: number) => {});
    const result = await uploadSourceMaps({ dsn: dsnFor(server.origin), release: "r", dir, sleep });
    expect(result.uploaded).toBe(2);
    expect(sleep.mock.calls).toEqual([[2000]]);
    expect(attempts).toHaveLength(2);
    expect(attempts[0].body).not.toBe(attempts[1].body);
    expect(attempts[0].signal).toBeInstanceOf(AbortSignal);
    expect(attempts[0].signal).not.toBe(attempts[1].signal);
  });

  it("bounds 503 delays and attempts, hides echoed credentials and keeps maps on exhaustion", async () => {
    const { server, dir } = await setup();
    const headers = ["0", "999999", "1.5", "3"];
    const fetch = vi.fn(async () => new Response("Bearer los_secret-token", {
      status: 503, headers: { "Retry-After": headers.shift()! },
    }));
    vi.stubGlobal("fetch", fetch);
    const sleep = vi.fn(async (_ms: number) => {});
    const warn = vi.fn();
    await expect(uploadSourceMaps({
      dsn: dsnFor(server.origin), release: "r", dir, sleep, warn, stripSourceMaps: true,
    })).rejects.toThrow(/^lazy-observe: source map upload failed \(503\)$/);
    expect(fetch).toHaveBeenCalledTimes(4);
    expect(sleep.mock.calls).toEqual([[0], [30000], [expect.any(Number)]]);
    expect(sleep.mock.calls[2][0]).toBeGreaterThanOrEqual(1000);
    expect(sleep.mock.calls[2][0]).toBeLessThan(1500);
    expect(JSON.stringify(warn.mock.calls)).not.toContain("los_");
    await expect(fs.stat(path.join(dir, "assets", "app.js.map"))).resolves.toBeTruthy();
    await expect(fs.stat(path.join(dir, "style.css.map"))).resolves.toBeTruthy();
  });

  it.each([400, 401, 403, 404, 413, 422, 500])("does not retry HTTP %i", async (status) => {
    const { server, dir } = await setup(status);
    await expect(uploadSourceMaps({ dsn: dsnFor(server.origin), release: "r", dir }))
      .rejects.toThrow(`source map upload failed (${status}`);
    expect(server.requests).toHaveLength(1);
  });

  it("does not expose a transport error or its cause after a retry", async () => {
    const { server, dir } = await setup();
    vi.stubGlobal("fetch", vi.fn()
      .mockResolvedValueOnce(new Response(null, { status: 503 }))
      .mockRejectedValue(new Error("los_secret-token", { cause: new Error("Bearer los_secret-token") })));
    const error = await uploadSourceMaps({
      dsn: dsnFor(server.origin), release: "r", dir, sleep: async () => {},
    }).catch((e: Error) => e);
    expect(error).toBeInstanceOf(Error);
    expect(String(error)).toContain("network error");
    expect(String(error)).not.toContain("los_");
    expect((error as Error).cause).toBeUndefined();
  });

  it("throws on a rejected upload and keeps the local maps", async () => {
    const { server, dir } = await setup(403);
    await expect(uploadSourceMaps({ dsn: dsnFor(server.origin), release: "r", dir, stripSourceMaps: true }))
      .rejects.toThrow(/source map upload failed \(403/);
    await expect(fs.stat(path.join(dir, "assets", "app.js.map"))).resolves.toBeTruthy();
  });

  it("throws when the server is unreachable", async () => {
    const { server, dir } = await setup();
    const origin = server.origin;
    await server.close();
    cleanups.splice(cleanups.indexOf(server.close), 1);
    const error = await uploadSourceMaps({ dsn: dsnFor(origin), release: "r", dir }).catch((e: Error) => e);
    expect((error as Error).message).toContain(`lazy-observe: source map upload to ${origin} failed (`);
    expect((error as Error).message).not.toContain("secret-token");
  });

  it("throws when a DSN is set but malformed, without echoing it", async () => {
    const { dir } = await setup();
    const error = await uploadSourceMaps({ dsn: "not a dsn los_secret-token", release: "r", dir }).catch((e: Error) => e);
    expect(error).toBeInstanceOf(Error);
    expect((error as Error).message).toMatch(/DSN must match/);
    expect((error as Error).message).not.toContain("secret-token");
  });

  it.each([
    "https://observe.example/p/default@lo_project_secret_123",
    "https://observe.example/p/default@lou_user_secret_123",
    "https://observe.example/p/default@plain_secret_123",
    "https://observe.example/p/default@los_",
  ])("rejects non-los_ DSN %s before making any HTTP request and without leaking the token", async (badDsn) => {
    const { server, dir } = await setup();
    const error = await uploadSourceMaps({ dsn: badDsn, release: "r", dir }).catch((e: Error) => e);
    expect(error).toBeInstanceOf(Error);
    expect((error as Error).message).toMatch(/source map upload token \(los_/);
    expect((error as Error).message).not.toContain("secret_123");
    expect((error as Error & { cause?: unknown }).cause).toBeUndefined();
    expect(server.requests).toHaveLength(0);
  });

  it("enforces aligned DSN validation and redaction in parseDsn / redactDsn", () => {
    expect(parseDsn("https://observe.example/p/my-app@los_abc123")).toEqual({
      origin: "https://observe.example",
      project: "my-app",
      token: "los_abc123",
    });
    expect(redactDsn("https://observe.example/p/my-app@los_abc123")).toBe(
      "https://observe.example/p/my-app@[redacted]",
    );
    expect(redactDsn("bad@los_abc123")).toBe("[invalid DSN]");
    for (const bad of [
      "ftp://observe.example/p/app@los_abc",
      "https://user:pw@observe.example/p/app@los_abc",
      "https://observe.example/p/app@los_abc?q=1",
      "https://observe.example/p/app@los_abc#frag",
      "https://observe.example/p/app@los_a@b",
      "https://observe.example/p/app@los_%ZZ",
    ]) {
      expect(() => parseDsn(bad)).toThrow(/DSN must match/);
    }
  });

  it("matches shared cross-language DSN conformance corpus (sdk/testdata/dsn/cases.json)", () => {
    const toUploadToken = (value: string) => value.replaceAll("lo_", "los_");
    expect(SHARED_DSN_CORPUS.valid.length).toBeGreaterThan(0);
    expect(SHARED_DSN_CORPUS.invalid.length).toBeGreaterThan(0);
    for (const tc of SHARED_DSN_CORPUS.valid) {
      expect(parseDsn(toUploadToken(tc.dsn)), `valid/${tc.name}`).toEqual({
        origin: tc.endpoint,
        project: tc.project,
        token: toUploadToken(tc.token),
      });
    }
    for (const tc of SHARED_DSN_CORPUS.invalid) {
      const variants = tc.dsn.includes("lo_") ? [tc.dsn, toUploadToken(tc.dsn)] : [tc.dsn];
      for (const candidate of variants) {
        let caught: unknown;
        try {
          parseDsn(candidate);
        } catch (error) {
          caught = error;
        }
        expect(caught, `invalid/${tc.name}`).toBeInstanceOf(Error);
        const err = caught as Error & { cause?: unknown };
        expect(err.message, `invalid/${tc.name} grammar error`).toMatch(/DSN must match/);
        expect(err.cause, `invalid/${tc.name} cause`).toBeUndefined();
        if (tc.secret) {
          expect(err.message, `invalid/${tc.name} raw secret`).not.toContain(tc.secret);
          expect(err.message, `invalid/${tc.name} upload secret`).not.toContain(toUploadToken(tc.secret));
        }
      }
    }
  });

  it("throws when the directory does not exist", async () => {
    const { server, dir } = await setup();
    await expect(uploadSourceMaps({ dsn: dsnFor(server.origin), release: "r", dir: path.join(dir, "missing") }))
      .rejects.toThrow(/directory not found/);
  });

  it("warns and uploads nothing when the directory has no maps", async () => {
    const { server, dir } = await setup();
    const empty = path.join(dir, "empty");
    await fs.mkdir(empty);
    const warnings: string[] = [];
    const result = await uploadSourceMaps({ dsn: dsnFor(server.origin), release: "r", dir: empty, warn: (message) => warnings.push(message) });
    expect(result).toMatchObject({ uploaded: 0, skipped: "no-source-maps" });
    expect(warnings[0]).toMatch(/no \.map files/);
    expect(server.requests).toHaveLength(0);
  });

  it("aborts upload when timeoutMs elapses", async () => {
    const { dir } = await setup();
    const http = await import("node:http");
    const sockets = new Set<import("node:net").Socket>();
    const slow = http.createServer((_req, _res) => { /* intentionally never responds */ });
    slow.on("connection", (socket) => { sockets.add(socket); socket.on("close", () => sockets.delete(socket)); });
    await new Promise<void>((resolve) => slow.listen(0, "127.0.0.1", resolve));
    const address = slow.address() as import("node:net").AddressInfo;
    cleanups.push(() => new Promise<void>((resolve) => {
      for (const socket of sockets) socket.destroy();
      slow.close(() => resolve());
    }));
    await expect(uploadSourceMaps({
      dsn: dsnFor(`http://127.0.0.1:${address.port}`),
      release: "r-timeout",
      dir,
      timeoutMs: 50,
    })).rejects.toThrow(/source map upload to .* failed/);
  });

  it("splits large releases (>50 files) into bounded multipart batches and strips only after all batches succeed", async () => {
    const { server, dir } = await setup();
    for (let i = 0; i < 55; i++) {
      await fs.writeFile(
        path.join(dir, "assets", `chunk-${String(i).padStart(3, "0")}.js.map`),
        `{"version":3,"sources":["chunk-${i}.ts"],"mappings":"AAAA"}`,
      );
    }
    const result = await uploadSourceMaps({
      dsn: dsnFor(server.origin),
      release: "rel-batched",
      dir,
      stripSourceMaps: true,
    });
    // 2 fixture maps + 55 generated maps = 57 total -> 2 batches (50 + 7)
    expect(result).toEqual({ uploaded: 57, release: "rel-batched" });
    expect(server.requests).toHaveLength(2);
    await expect(fs.stat(path.join(dir, "assets", "chunk-054.js.map"))).rejects.toMatchObject({
      code: "ENOENT",
    });
  });
});
