import assert from "node:assert/strict";
import test from "node:test";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { Agent } from "node:http";
import { ManagerClient } from "../../src/manager-client.ts";

const INSTANCE = "inst-abc";
const TOKEN = "secret-token-value";
const MODEL_ID = "planner";
const SENTINEL = "pi-splash-manager-transport-only";

interface Seen { method?: string; url?: string; auth: string | null; fp: string | null; body?: string; socketId: number }

async function startServer(handler: (req: IncomingMessage, res: ServerResponse, seen: Seen[]) => void | Promise<void>) {
  const seen: Seen[] = [];
  const sockets = new Map<object, number>(); let nextId = 0;
  const server: Server = createServer((req, res) => {
    const id = sockets.get(req.socket) ?? 0;
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", async () => {
      const rec: Seen = { method: req.method, url: req.url, auth: req.headers.authorization ?? null, fp: (req.headers["x-splash-man-model-fingerprint"] as string | undefined) ?? null, body: Buffer.concat(chunks).toString(), socketId: id };
      seen.push(rec);
      await handler(req, res, seen);
    });
  });
  server.on("connection", (s) => { sockets.set(s, ++nextId); });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  const { port } = server.address() as AddressInfo;
  return { server, seen, origin: `http://127.0.0.1:${port}`, connections: () => nextId };
}

function guardClient(origin: string) {
  const client = new ManagerClient({ origin, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", deadlineMs: 2000 });
  const target: { fetch: typeof fetch } = { fetch: (async () => { throw new Error("previous fetch must not be used for managed route"); }) as typeof fetch };
  const uninstall = client.installInferenceGuard(target, MODEL_ID);
  return { client, target, uninstall };
}
const sdkInit = () => ({ method: "POST", headers: { authorization: `Bearer ${SENTINEL}`, "content-type": "application/json" }, body: JSON.stringify({ model: MODEL_ID }) });

test("pinned guard: good streamed request reuses hello socket, no proxy, bearer only second", async () => {
  const { server, seen, origin, connections } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.setHeader("connection", "keep-alive"); res.end(JSON.stringify({ schema: 1, instanceId: INSTANCE })); return; }
    if (req.url === "/v1/chat/completions") {
      res.writeHead(200, { "content-type": "text/event-stream", "connection": "keep-alive" });
      res.write("data: first\n\n"); setTimeout(() => { res.write("data: second\n\n"); res.end(); }, 20); return;
    }
    res.statusCode = 404; res.end();
  });
  try {
    const prev = process.env.HTTP_PROXY; process.env.HTTP_PROXY = "http://127.0.0.1:9";
    const { target, uninstall } = guardClient(origin);
    try {
      const resp = await target.fetch(origin + "/v1/chat/completions", sdkInit());
      assert.equal(resp.status, 200);
      assert.equal(await resp.text(), "data: first\n\ndata: second\n\n");
      assert.equal(connections(), 1, "exactly one dial for hello+inference");
      assert.equal(seen[0].auth, null); assert.equal(seen[1].auth, `Bearer ${TOKEN}`); assert.equal(seen[1].fp, "fp-abc");
      assert.equal(seen[0].socketId, seen[1].socketId, "authenticated request reuses hello socket");
    } finally { uninstall(); if (prev === undefined) delete process.env.HTTP_PROXY; else process.env.HTTP_PROXY = prev; }
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned guard: disconnect after hello (replacement) -> no bearer, no redial", async () => {
  const { server, seen, origin, connections } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.setHeader("connection", "close"); res.end(JSON.stringify({ schema: 1, instanceId: INSTANCE })); req.socket.destroySoon(); return; }
    res.statusCode = 200; res.end("should not happen");
  });
  try {
    const { target, uninstall } = guardClient(origin);
    try { await assert.rejects(() => target.fetch(origin + "/v1/chat/completions", sdkInit())); }
    finally { uninstall(); }
    assert.equal(connections(), 1, "no redial to replacement");
    assert.equal(seen.length, 1); assert.equal(seen[0].auth, null);
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned guard: redirect on authenticated request is not followed", async () => {
  const { server, seen, origin } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.end(JSON.stringify({ schema: 1, instanceId: INSTANCE })); return; }
    if (req.url === "/v1/chat/completions") { res.writeHead(302, { location: "/v1/chat/completions" }); res.end(); return; }
    res.statusCode = 404; res.end();
  });
  try {
    const { target, uninstall } = guardClient(origin);
    try {
      await assert.rejects(() => target.fetch(origin + "/v1/chat/completions", sdkInit()), "redirect is rejected, never followed");
    } finally { uninstall(); }
    assert.equal(seen.length, 2, "exactly hello + one authenticated request");
    assert.equal(seen.filter((s) => s.auth === `Bearer ${TOKEN}`).length, 1);
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned guard: caller cancellation mid-stream aborts and disposes agent", async () => {
  let aborted = false;
  const { server, seen, origin } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.end(JSON.stringify({ schema: 1, instanceId: INSTANCE })); return; }
    res.writeHead(200, { "content-type": "text/event-stream" }); res.write("data: first\n\n");
    req.socket.on("close", () => { aborted = true; }); res.on("close", () => { aborted = true; });
  });
  try {
    const { target, uninstall } = guardClient(origin);
    const ctrl = new AbortController();
    try {
      const resp = await target.fetch(origin + "/v1/chat/completions", { ...sdkInit(), signal: ctrl.signal });
      const reader = resp.body!.getReader();
      const first = await reader.read(); assert.ok(first.value);
      ctrl.abort();
      await assert.rejects(() => reader.read());
      await new Promise((r) => setTimeout(r, 50));
      assert.equal(aborted, true, "server socket closed on cancellation");
    } finally { uninstall(); }
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned guard: wrong hello on same socket sends ZERO bearer/requests", async () => {
  const { server, seen, origin } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.end(JSON.stringify({ schema: 1, instanceId: "replacement-instance" })); return; }
    res.statusCode = 200; res.end("should not happen");
  });
  try {
    const { target, uninstall } = guardClient(origin);
    try { await assert.rejects(() => target.fetch(origin + "/v1/chat/completions", sdkInit())); } finally { uninstall(); }
    assert.equal(seen.length, 1, "only the hello may be sent");
    assert.equal(seen[0].auth, null);
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned probe: wrong hello sends ZERO credentialed state request", async () => {
  const { server, seen, origin } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.end(JSON.stringify({ schema: 2, instanceId: INSTANCE })); return; }
    res.statusCode = 200; res.end("{}");
  });
  try {
    const client = new ManagerClient({ origin, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", deadlineMs: 2000 });
    assert.equal(await client.attest(MODEL_ID), false);
    assert.equal(seen.length, 1, "wrong-schema hello must not trigger state request");
    assert.equal(seen[0].auth, null);
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned probe: credentialed state reuses hello socket (real transport)", async () => {
  const state = { schema: 1, configGeneration: 1, revision: 1, phase: "ready", readyModelId: MODEL_ID, gatewayInFlight: 0, splashActive: null, models: [{ id: MODEL_ID, phase: "ready", verified: { configGeneration: 1, fingerprint: "fp-abc" } }], operation: null };
  const { server, seen, origin, connections } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.end(JSON.stringify({ schema: 1, instanceId: INSTANCE })); return; }
    if (req.url === "/manager/v1/state") { res.end(JSON.stringify(state)); return; }
    res.statusCode = 404; res.end();
  });
  try {
    const client = new ManagerClient({ origin, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", deadlineMs: 2000 });
    assert.equal(await client.attest(MODEL_ID), true);
    assert.equal(connections(), 1); assert.equal(seen[0].auth, null); assert.equal(seen[1].auth, `Bearer ${TOKEN}`);
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned probe: silent pool loss after hello -> no bearer, no redial", async () => {
  // Server advertises keepalive (no Connection: close). Stubbing keepSocketAlive
  // to refuse reuse silently evicts hello's socket; a constructor-option
  // createConnection is ignored by Node, so native Agent would redial and send
  // the bearer on socket 2.
  const proto = Agent.prototype as unknown as { keepSocketAlive: () => boolean };
  const orig = proto.keepSocketAlive;
  const { server, seen, origin, connections } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.setHeader("connection", "keep-alive"); res.end(JSON.stringify({ schema: 1, instanceId: INSTANCE })); return; }
    res.end("{}");
  });
  try {
    proto.keepSocketAlive = () => false;
    try {
      const client = new ManagerClient({ origin, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", deadlineMs: 2000 });
      assert.equal(await client.attest(MODEL_ID), false);
    } finally { proto.keepSocketAlive = orig; }
    assert.equal(connections(), 1, "exactly one dial");
    assert.equal(seen.length, 1, "only hello sent");
    assert.equal(seen[0].auth, null);
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned guard: held hello body rejects promptly under internal deadline, no bearer", async () => {
  const { server, seen, origin } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.writeHead(200, { "content-type": "application/json" }); res.write('{"schema":1,"instance'); /* held: never finish */ return; }
    res.statusCode = 200; res.end("should not happen");
  });
  try {
    const { target, uninstall } = guardClient(origin);
    const t0 = Date.now();
    try { await assert.rejects(() => target.fetch(origin + "/v1/chat/completions", sdkInit())); } finally { uninstall(); }
    assert.ok(Date.now() - t0 < 3000, "hello body deadline must bound the exchange");
    assert.equal(seen.length, 1); assert.equal(seen[0].auth, null);
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});

test("pinned guard: inference 503 JSON with Retry-After delivered unchanged", async () => {
  const { server, seen, origin } = await startServer((req, res) => {
    if (req.url === "/manager/v1/hello") { res.end(JSON.stringify({ schema: 1, instanceId: INSTANCE })); return; }
    if (req.url === "/v1/chat/completions") { res.writeHead(503, { "content-type": "application/json", "retry-after": "7" }); res.end(JSON.stringify({ error: { message: "switching model", type: "switching" } })); return; }
    res.statusCode = 404; res.end();
  });
  try {
    const { target, uninstall } = guardClient(origin);
    try {
      const resp = await target.fetch(origin + "/v1/chat/completions", sdkInit());
      assert.equal(resp.status, 503);
      assert.equal(resp.headers.get("retry-after"), "7");
      assert.deepEqual(await resp.json(), { error: { message: "switching model", type: "switching" } });
      assert.equal(seen[1].auth, `Bearer ${TOKEN}`);
    } finally { uninstall(); }
  } finally { server.closeAllConnections?.(); await new Promise<void>((r) => server.close(() => r())); }
});
