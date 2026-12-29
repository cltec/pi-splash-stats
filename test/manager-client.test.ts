import assert from "node:assert/strict";
import test from "node:test";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

import {
  ManagerClient,
  readLaunchEnv,
  providerRegistration,
  FINGERPRINT_HEADER,
} from "../src/manager-client.ts";
import extension from "../src/index.ts";

const ORIGIN = "http://127.0.0.1:9443";
const INSTANCE = "inst-abc";
const TOKEN = "secret-token-value";
const MODEL_ID = "planner";

const CAPS = { contextWindow: 65536, input: ["text"], reasoning: false, maxTokens: 32768, fingerprint: "fp-abc" };

function launchEnvBody(overrides: Record<string, unknown> = {}): string {
  return JSON.stringify({
    schema: 1,
    instanceId: INSTANCE,
    origin: ORIGIN,
    modelId: MODEL_ID,
    verified: true,
    capabilities: CAPS,
    ...overrides,
  });
}

function withEnv(values: Record<string, string | undefined>, fn: () => void | Promise<void>) {
  const saved: Record<string, string | undefined> = {};
  for (const key of Object.keys(values)) saved[key] = process.env[key];
  for (const [key, value] of Object.entries(values)) {
    if (value === undefined) delete process.env[key];
    else process.env[key] = value;
  }
  const restore = () => {
    for (const [key, value] of Object.entries(saved)) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
  };
  const result = fn();
  if (result instanceof Promise) {
    return result.finally(restore);
  }
  restore();
  return result;
}

// --- launcher env validation -------------------------------------------------

test("readLaunchEnv rejects missing, malformed, wrong-schema, and non-loopback origins", () => {
  withEnv({ SPLASH_MAN_LAUNCH: undefined, SPLASH_MAN_TOKEN: undefined }, () => {
    assert.equal(readLaunchEnv(), null);
  });
  for (const bad of [
    "not json",
    launchEnvBody({ schema: 2 }),
    launchEnvBody({ origin: "http://example.com:9443" }),
    launchEnvBody({ origin: "https://127.0.0.1:9443" }),
    launchEnvBody({ origin: "http://127.0.0.1" }),
    launchEnvBody({ instanceId: "" }),
    launchEnvBody({ modelId: "" }),
  ]) {
    withEnv({ SPLASH_MAN_LAUNCH: bad }, () => {
      assert.equal(readLaunchEnv(), null, `expected rejection for ${bad.slice(0, 40)}`);
    });
  }
  withEnv({ SPLASH_MAN_LAUNCH: launchEnvBody() }, () => {
    const d = readLaunchEnv();
    assert.ok(d);
    assert.equal(d.schema, 1);
    assert.equal(d.instanceId, INSTANCE);
    assert.equal(d.origin, ORIGIN);
    assert.equal(d.modelId, MODEL_ID);
  });
});

// --- hello-before-token proof -------------------------------------------------

interface RecordedCall {
  url: string;
  auth: string | null;
  redirect?: string;
}

function recordingFetch(responses: Record<string, { status?: number; body?: unknown; raw?: string }>) {
  const calls: RecordedCall[] = [];
  const impl = async (url: string, init?: any) => {
    calls.push({
      url,
      auth: init?.headers?.["Authorization"] ?? init?.headers?.get?.("Authorization") ?? null,
      redirect: init?.redirect,
    });
    const spec = responses[url] ?? { status: 404 };
    const status = spec.status ?? 200;
    const text = spec.raw ?? JSON.stringify(spec.body ?? {});
    const bytes = new TextEncoder().encode(text);
    return {
      ok: status >= 200 && status < 300,
      status,
      url,
      headers: { get: (name: string) => (name.toLowerCase() === "content-length" ? String(bytes.byteLength) : null) },
      arrayBuffer: async () => bytes.buffer as ArrayBuffer,
      body: null,
    };
  };
  return { calls, impl };
}

test("attestation proves identity via credential-free hello before any token use", async () => {
  const hello = { schema: 1, instanceId: INSTANCE };
  const state = {
    schema: 1,
    configGeneration: 1,
    revision: 1,
    phase: "ready",
    readyModelId: MODEL_ID,
    gatewayInFlight: 0,
    splashActive: null,
    models: [{ id: MODEL_ID, name: MODEL_ID, upstreamId: "real-planner", phase: "ready", verified: { configGeneration: 1, fingerprint: "fp-abc" } }],
    operation: null,
  };
  const { calls, impl } = recordingFetch({
    [ORIGIN + "/manager/v1/hello"]: { body: hello },
    [ORIGIN + "/manager/v1/state"]: { body: state },
  });
  const client = new ManagerClient({
    origin: ORIGIN,
    instanceId: INSTANCE,
    token: TOKEN,
    fingerprint: "fp-abc",
    fetchImpl: impl as never,
    deadlineMs: 1000,
  });
  const attested = await client.attest(MODEL_ID);
  assert.equal(attested, true);
  // First request is the credential-free hello; the token only appears after.
  assert.equal(calls.length, 2);
  assert.equal(calls[0].url, ORIGIN + "/manager/v1/hello");
  assert.equal(calls[0].auth, null, "hello must not carry credentials");
  assert.equal(calls[1].url, ORIGIN + "/manager/v1/state");
  assert.equal(calls[1].auth, "Bearer " + TOKEN);
  // Redirects are refused, never followed.
  assert.equal(calls[0].redirect, "error");
});

test("foreign instance hello fails attestation without sending the token anywhere", async () => {
  const { calls, impl } = recordingFetch({
    [ORIGIN + "/manager/v1/hello"]: { body: { schema: 1, instanceId: "some-other-instance" } },
  });
  const client = new ManagerClient({
    origin: ORIGIN,
    instanceId: INSTANCE,
    token: TOKEN,
    fingerprint: "fp-abc",
    fetchImpl: impl as never,
    deadlineMs: 1000,
  });
  const attested = await client.attest(MODEL_ID);
  assert.equal(attested, false);
  const authed = calls.filter((c) => c.auth !== null);
  assert.equal(authed.length, 0, "no authenticated request may follow a failed identity proof");
});

test("invalid launcher config attests false without network and never throws secrets", async () => {
  let threw = false;
  let result: unknown;
  try {
    const client = new ManagerClient({ origin: "", instanceId: "", token: "", fetchImpl: undefined as never });
    result = await client.attest(MODEL_ID);
  } catch {
    threw = true;
  }
  assert.equal(threw, false);
  assert.equal(result, false);
});

test("negative, timeout, abort, and oversized bodies all fail closed", async () => {
  // HTTP error status.
  const errFetch = recordingFetch({ [ORIGIN + "/manager/v1/hello"]: { status: 401 } });
  const c1 = new ManagerClient({ origin: ORIGIN, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", fetchImpl: errFetch.impl as never, deadlineMs: 1000 });
  assert.equal(await c1.attest(MODEL_ID), false);
  // Transport failure carrying a secret must not surface it.
  const throwing = async () => {
    throw new Error("leaked " + TOKEN);
  };
  const c2 = new ManagerClient({ origin: ORIGIN, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", fetchImpl: throwing as never, deadlineMs: 1000 });
  assert.equal(await c2.attest(MODEL_ID), false);
  // Deadline abort: fetch honors the signal by rejecting.
  const aborting = (_url: string, init: any) =>
    new Promise((_resolve, reject) => {
      const signal = init?.signal;
      if (signal) {
        if (signal.aborted) reject(new Error("aborted"));
        else signal.addEventListener("abort", () => reject(new Error("aborted")));
      }
    });
  const c3 = new ManagerClient({ origin: ORIGIN, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", fetchImpl: aborting as never, deadlineMs: 30 });
  assert.equal(await c3.attest(MODEL_ID), false);
  // Oversized body beyond the 1 MiB bound.
  const huge = new TextEncoder().encode("x".repeat(1024 * 1024 + 16));
  const oversized = async () => ({
    ok: true,
    status: 200,
    headers: { get: () => String(huge.byteLength) },
    arrayBuffer: async () => huge.buffer as ArrayBuffer,
  });
  const c4 = new ManagerClient({ origin: ORIGIN, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", fetchImpl: oversized as never, deadlineMs: 1000 });
  assert.equal(await c4.attest(MODEL_ID), false);
  // Non-JSON body.
  const garbage = recordingFetch({ [ORIGIN + "/manager/v1/hello"]: { raw: "<html>" } });
  const c5 = new ManagerClient({ origin: ORIGIN, instanceId: INSTANCE, token: TOKEN, fingerprint: "fp-abc", fetchImpl: garbage.impl as never, deadlineMs: 1000 });
  assert.equal(await c5.attest(MODEL_ID), false);
});

// --- provider registration metadata ------------------------------------------------

test("provider registration preserves capabilities without exposing the manager bearer", () => {
  const d = { schema: 1, instanceId: INSTANCE, origin: ORIGIN, modelId: "planner", verified: true, capabilities: CAPS };
  const reg = providerRegistration(d);
  assert.ok(reg, "registration requires manager-proven capabilities");
  assert.equal(reg.baseUrl, ORIGIN + "/v1");
  assert.ok(reg.apiKey && !JSON.stringify(reg).includes(TOKEN));
  assert.equal(reg.api, "openai-completions");
  const model = reg.models[0];
  assert.equal(model.id, "planner");
  assert.equal(model.maxTokens, 32768, "default Pi output ceiling");
  assert.ok(Array.isArray(model.input) && model.input.includes("text"));
  assert.equal(typeof model.reasoning, "boolean");
  // Verified capability metadata wins when the manager has proven it.
  // No capabilities => no registration (never static placeholders).
  assert.equal(providerRegistration({ ...d, capabilities: undefined }), null);
  assert.equal(providerRegistration({ ...d, verified: false }), null);
  const reg2 = providerRegistration({ ...d, capabilities: { contextWindow: 65536, maxTokens: 8192, input: ["text", "image"], reasoning: true, fingerprint: "fp-123" } });
  const model2 = reg2.models[0];
  assert.equal(model2.contextWindow, 65536);
  assert.equal(model2.maxTokens, 8192);
  assert.deepEqual(model2.input, ["text", "image"]);
  assert.equal(model2.reasoning, true);
  assert.equal(model2.headers?.[FINGERPRINT_HEADER], undefined, "only the wire guard sets the fingerprint");
});

// --- extension wiring: managed eligibility replaces discovery, no fallback ----------------

function makePi() {
  const handlers = new Map<string, Function[]>();
  const providers: { name: string; config: any }[] = [];
  const api = {
    registerCommand() {},
    registerTool() {},
    registerProvider(name: string, config: any) {
      providers.push({ name, config });
    },
    on(event: string, handler: Function) {
      if (!handlers.has(event)) handlers.set(event, []);
      handlers.get(event)!.push(handler);
    },
    sendMessage() {
      throw new Error("extension must not send messages");
    },
  };
  return {
    api: api as unknown as ExtensionAPI,
    providers,
    emit: async (event: string, e: unknown, ctx: unknown) => {
      const list = handlers.get(event) ?? [];
      let result: unknown;
      for (const handler of list) result = await handler(e, ctx);
      return result;
    },
  };
}

function managedCtx(mode: string) {
  const uiCalls: unknown[][] = [];
  return {
    mode,
    model: {
      api: "openai-completions",
      baseUrl: ORIGIN + "/v1",
      id: MODEL_ID,
      provider: "splash-manager",
    },
    ui: {
      setWorkingMessage(message?: string) {
        uiCalls.push(["working", message]);
      },
      setWidget(_key: string, content: unknown) {
        uiCalls.push(["widget", typeof content === "function" ? (content as Function)() : content]);
      },
    },
    uiCalls,
  };
}

test("managed chat stats render in TUI and stay silent in headless modes", async () => {
  const hello = { schema: 1, instanceId: INSTANCE };
  const state = {
    schema: 1, configGeneration: 1, revision: 1, phase: "ready", readyModelId: MODEL_ID,
    gatewayInFlight: 0, splashActive: null,
    models: [{ id: MODEL_ID, name: MODEL_ID, upstreamId: "real-planner", phase: "ready", verified: { configGeneration: 1, fingerprint: "fp-abc" } }],
    operation: null,
  };
  const { calls, impl } = recordingFetch({
    [ORIGIN + "/manager/v1/hello"]: { body: hello },
    [ORIGIN + "/manager/v1/state"]: { body: state },
  });
  await withEnv({
    SPLASH_MAN_LAUNCH: launchEnvBody(),
    SPLASH_MAN_TOKEN: TOKEN,
    SPLASH_MAN_FETCH_FOR_TEST: "1",
  }, async () => {
    const pi = makePi();
    // Injection seam for tests: the extension uses this hook when present.
    const realFetch = globalThis.fetch;
    globalThis.fetch = impl as never;
    try {
      extension(pi.api);
      assert.ok(pi.providers.some((p) => p.name === "splash-manager"), "managed provider must be registered");
      const ctx = managedCtx("tui");
      await pi.emit("session_start", { reason: "startup" }, ctx);
      const enriched = await pi.emit("before_provider_request", { payload: { model: MODEL_ID, messages: [], stream: true } }, ctx);
      assert.ok(enriched, "attested managed chat must be enriched");
      // Stream a progress frame through the provider hook.
      await pi.emit("provider_stream_event", {
        provider: "splash-manager",
        api: "openai-completions",
        model: MODEL_ID,
        data: { prompt_progress: { total: 10, processed: 5, time_ms: 0 } },
      }, ctx);
      // Live updates are coalesced to <=10/sec; give the window to flush.
      await new Promise((resolve) => setTimeout(resolve, 130));
      assert.ok(ctx.uiCalls.some((c) => c[0] === "working"), "TUI must show the working stats line");
      // Headless modes stay silent even when attestation succeeds.
      const jsonCtx = managedCtx("json");
      await pi.emit("session_start", { reason: "startup" }, jsonCtx);
      await pi.emit("before_provider_request", { payload: { model: MODEL_ID, messages: [], stream: true } }, jsonCtx);
      assert.equal(jsonCtx.uiCalls.length, 0, "headless JSON mode must produce no UI");
    } finally {
      globalThis.fetch = realFetch;
    }
  });
  // Attestation happened over the manager origin only.
  assert.ok(calls.some((c) => c.url === ORIGIN + "/manager/v1/hello"));
  assert.ok(!calls.some((c) => c.url.includes("/models")), "managed mode must not use direct discovery");
});

test("failed managed attestation never falls back to direct discovery", async () => {
  const failing = async () => ({ ok: false, status: 500, headers: { get: () => null }, arrayBuffer: async () => new ArrayBuffer(0) });
  await withEnv({ SPLASH_MAN_LAUNCH: launchEnvBody(), SPLASH_MAN_TOKEN: TOKEN }, async () => {
    const pi = makePi();
    const realFetch = globalThis.fetch;
    globalThis.fetch = failing as never;
    try {
      extension(pi.api);
      const ctx = managedCtx("tui");
      await pi.emit("session_start", { reason: "startup" }, ctx);
      const result = await pi.emit("before_provider_request", { payload: { model: MODEL_ID, messages: [], stream: true } }, ctx);
      assert.equal(result, undefined, "failed attestation must pass the request through unchanged");
      assert.equal(ctx.uiCalls.length, 0, "no stats UI without attestation");
    } finally {
      globalThis.fetch = realFetch;
    }
  });
});

test("managed SDK fetch authenticates only the exact completion after a fresh credential-free hello", async () => {
  const route = ORIGIN + "/v1/chat/completions";
  const calls: Array<{ url: string; auth: string | null; fingerprint: string | null; redirect?: string }> = [];
  let instanceId = INSTANCE;
  const original = globalThis.fetch;
  const socketFetch: typeof fetch = async (input, init) => {
    const headers = new Headers(init?.headers);
    calls.push({ url: String(input), auth: headers.get("authorization"), fingerprint: headers.get(FINGERPRINT_HEADER), redirect: init?.redirect });
    return String(input).endsWith("/hello") ? Response.json({ schema: 1, instanceId }) : new Response("unchanged");
  };
  await withEnv({ SPLASH_MAN_LAUNCH: launchEnvBody(), SPLASH_MAN_TOKEN: TOKEN, HTTP_PROXY: undefined, http_proxy: undefined, NO_PROXY: undefined, no_proxy: undefined }, async () => {
    globalThis.fetch = socketFetch;
    try {
      const pi = makePi();
      extension(pi.api);
      // Headless initialization has no summary observer or chat statistics hooks.
      const ctx = managedCtx("json");
      await pi.emit("session_start", { reason: "startup" }, ctx);
      const sdkFetch = globalThis.fetch;
      const sdkInit = { method: "POST", headers: { authorization: `Bearer ${pi.providers[0].config.apiKey}` }, body: JSON.stringify({ model: MODEL_ID }) };
      assert.equal(await (await sdkFetch(new URL(route), sdkInit)).text(), "unchanged");
      assert.deepEqual(calls.splice(0), [
        { url: ORIGIN + "/manager/v1/hello", auth: null, fingerprint: null, redirect: "error" },
        { url: route, auth: `Bearer ${TOKEN}`, fingerprint: "fp-abc", redirect: "error" },
      ]);
      for (const bad of [route + "?q=1", route + "#", ORIGIN + "/other/chat/completions", "http://127.0.0.1:9444/v1/chat/completions"]) {
        await assert.rejects(() => sdkFetch(bad, sdkInit));
      }
      await assert.rejects(() => sdkFetch(new Request(route, sdkInit)));
      assert.deepEqual(calls, [], "out-of-scope sentinel requests must never reach the network");
      const ordinary = { method: "POST", headers: { authorization: "Bearer ordinary" } };
      await sdkFetch("http://127.0.0.1:9444/v1/chat/completions", ordinary);
      assert.deepEqual(calls.splice(0), [{ url: "http://127.0.0.1:9444/v1/chat/completions", auth: "Bearer ordinary", fingerprint: null, redirect: undefined }]);
      // Pi 1.6.0's default HTTP dispatcher honors HTTP_PROXY; never give a
      // proxy the chance to impersonate the loopback manager or read the bearer.
      await withEnv({ HTTP_PROXY: "http://127.0.0.1:8080" }, async () => {
        await assert.rejects(() => sdkFetch(route, sdkInit));
        assert.deepEqual(calls, [], "no hello or bearer may be sent through a configured proxy");
      });
      instanceId = "replacement";
      await assert.rejects(() => sdkFetch(route, sdkInit));
      assert.deepEqual(calls.splice(0), [{ url: ORIGIN + "/manager/v1/hello", auth: null, fingerprint: null, redirect: "error" }]);
      await pi.emit("session_shutdown", { reason: "quit" }, ctx);
      assert.equal(globalThis.fetch, socketFetch);
      await assert.rejects(() => sdkFetch(route, sdkInit));
      assert.deepEqual(calls, [], "retained SDK references cannot authenticate after disposal");
    } finally {
      globalThis.fetch = original;
    }
  });
});

// --- fail-closed correctness checkpoint: literal loopback, verified binding, base-URL routing ---

test("launcher origin must be a literal loopback IP, not a DNS name", () => {
  withEnv({ SPLASH_MAN_LAUNCH: launchEnvBody({ origin: "http://localhost:9443" }) }, () => {
    assert.equal(readLaunchEnv(), null, "localhost is a DNS name; only literal loopback IPs are valid");
  });
  withEnv({ SPLASH_MAN_LAUNCH: launchEnvBody({ origin: "http://[::1]:9443" }) }, () => {
    assert.ok(readLaunchEnv(), "literal IPv6 loopback is accepted");
  });
});

test("attestation requires the verified fingerprint and current config generation", async () => {
  const buildState = (verified: unknown, configGeneration: number) => ({
    schema: 1,
    configGeneration,
    revision: 1,
    phase: "ready",
    readyModelId: MODEL_ID,
    gatewayInFlight: 0,
    splashActive: null,
    models: [{ id: MODEL_ID, name: MODEL_ID, upstreamId: "real-planner", phase: "ready", verified }],
    operation: null,
  });
  const attestWith = async (verified: unknown, configGeneration: number, expectedFingerprint?: string) => {
    const { impl } = recordingFetch({
      [ORIGIN + "/manager/v1/hello"]: { body: { schema: 1, instanceId: INSTANCE } },
      [ORIGIN + "/manager/v1/state"]: { body: buildState(verified, configGeneration) },
    });
    const client = new ManagerClient({
      origin: ORIGIN,
      instanceId: INSTANCE,
      token: TOKEN,
      fingerprint: expectedFingerprint,
      fetchImpl: impl as never,
      deadlineMs: 1000,
    });
    return client.attest(MODEL_ID);
  };
  assert.equal(await attestWith(null, 1, "fp-abc"), false, "phase alone never attests");
  assert.equal(await attestWith({ configGeneration: 1, fingerprint: "wrong-fp" }, 1, "fp-abc"), false, "foreign fingerprint never attests");
  assert.equal(await attestWith({ configGeneration: 0, fingerprint: "fp-abc" }, 1, "fp-abc"), false, "stale config generation never attests");
  assert.equal(await attestWith({ configGeneration: 1, fingerprint: "fp-abc" }, 1, "fp-abc"), true);
  // No expected fingerprint in the launcher record: fail closed without network.
  assert.equal(await attestWith({ configGeneration: 1, fingerprint: "fp-abc" }, 1, undefined), false, "missing expected fingerprint fails closed");
});

test("ID collision with a non-manager provider keeps direct discovery, never manager attestation", async () => {
  const foreignBase = "http://127.0.0.1:9999/v1";
  const splashIdentity = { body: { data: [{ id: MODEL_ID, owned_by: "splash" }] } };
  const foreignIdentity = { body: { data: [{ id: MODEL_ID, owned_by: "not-splash" }] } };
  await withEnv({ SPLASH_MAN_LAUNCH: launchEnvBody(), SPLASH_MAN_TOKEN: TOKEN }, async () => {
    const pi = makePi();
    const realFetch = globalThis.fetch;
    try {
      // Phase 1: the colliding ID resolves through direct discovery to a real
      // Splash backend -> enriched by discovery, never by manager attestation.
      const good = recordingFetch({ [foreignBase + "/models"]: splashIdentity });
      globalThis.fetch = good.impl as never;
      extension(pi.api);
      let ctx = managedCtx("tui");
      ctx.model = { api: "openai-completions", baseUrl: foreignBase, id: MODEL_ID, provider: "some-other-provider" };
      await pi.emit("session_start", { reason: "startup" }, ctx);
      const enriched = await pi.emit("before_provider_request", { payload: { model: MODEL_ID, messages: [], stream: true } }, ctx);
      assert.ok(enriched, "a real non-manager Splash provider stays enriched via direct discovery");
      assert.ok(!good.calls.some((c) => c.url.startsWith(ORIGIN)), "manager attestation must never run for a foreign base");
      // Phase 2: same ID collision, but discovery identity fails -> pass through
      // unenriched, and still never via the manager.
      const bad = recordingFetch({ [foreignBase + "/models"]: foreignIdentity });
      globalThis.fetch = bad.impl as never;
      ctx = managedCtx("tui");
      ctx.model = { api: "openai-completions", baseUrl: foreignBase, id: MODEL_ID, provider: "some-other-provider" };
      await pi.emit("session_start", { reason: "startup" }, ctx);
      const result = await pi.emit("before_provider_request", { payload: { model: MODEL_ID, messages: [], stream: true } }, ctx);
      assert.equal(result, undefined, "failed discovery identity passes the request through unchanged");
      assert.ok(!bad.calls.some((c) => c.url.startsWith(ORIGIN)), "manager attestation must never run for a foreign base");
    } finally {
      globalThis.fetch = realFetch;
    }
  });
});

test("summary attribution uses the actual request URL, not the provider name", async () => {
  const state = {
    schema: 1,
    configGeneration: 1,
    revision: 1,
    phase: "ready",
    readyModelId: MODEL_ID,
    gatewayInFlight: 0,
    splashActive: null,
    models: [{ id: MODEL_ID, name: MODEL_ID, upstreamId: "real-planner", phase: "ready", verified: { configGeneration: 1, fingerprint: "fp-abc" } }],
    operation: null,
  };
  const { calls, impl } = recordingFetch({
    [ORIGIN + "/manager/v1/hello"]: { body: { schema: 1, instanceId: INSTANCE } },
    [ORIGIN + "/manager/v1/state"]: { body: state },
  });
  await withEnv({ SPLASH_MAN_LAUNCH: launchEnvBody(), SPLASH_MAN_TOKEN: TOKEN }, async () => {
    const pi = makePi();
    const realFetch = globalThis.fetch;
    globalThis.fetch = impl as never;
    try {
      extension(pi.api);
      const ctx = managedCtx("tui");
      await pi.emit("session_start", { reason: "startup" }, ctx);
      await pi.emit("session_before_compact", { reason: "threshold" }, ctx);
      const post = (base: string) =>
        globalThis.fetch(base + "/chat/completions", {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({ model: MODEL_ID, stream: true }),
        });
      // Managed base: eligibility went through the manager attestation.
      await post(ORIGIN + "/v1");
      assert.ok(calls.some((c) => c.url === ORIGIN + "/manager/v1/hello"), "managed-base summary attests via the manager");
      const before = calls.length;
      // Foreign base with the same model ID: direct discovery path, never the manager.
      await post("http://127.0.0.1:9999/v1");
      const after = calls.slice(before);
      assert.ok(
        after.some((c) => c.url === "http://127.0.0.1:9999/v1/models"),
        "foreign-base summary falls back to direct discovery, not manager attestation",
      );
      assert.ok(!after.some((c) => c.url.startsWith(ORIGIN)), "foreign-base summary must not attest via the manager");
    } finally {
      globalThis.fetch = realFetch;
    }
  });
});
