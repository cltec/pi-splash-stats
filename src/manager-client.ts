/**
 * Managed-manager client (Splash Manager slice).
 *
 * Pure module: no Pi imports. Validates the launcher contract
 * (`SPLASH_MAN_LAUNCH` / `SPLASH_MAN_TOKEN`), proves manager identity with a
 * credential-free hello BEFORE any token use, and attests models against the
 * authenticated state document. All failures fail closed (false/null); no
 * secret ever appears in an error value thrown by this module.
 */

import { normalizeEndpoint } from "./identity.ts";
import { pinnedHelloThen } from "./pinned-fetch.ts";

/** Header carrying the verified model fingerprint on managed requests. */
export const FINGERPRINT_HEADER = "X-Splash-Man-Model-Fingerprint";
const MANAGED_API_KEY = "pi-splash-manager-transport-only";

/** Response body bound (matches the discovery bound). */
export const MAX_MANAGER_RESPONSE_BYTES = 1024 * 1024;

/** Default Pi client output ceiling for the managed model. */
export const DEFAULT_MAX_TOKENS = 32768;

export interface LaunchCapabilities {
  contextWindow?: number;
  input?: string[];
  reasoning?: boolean;
  maxTokens?: number;
  fingerprint?: string;
  thinkingLevelMap?: Record<string, string | null>;
  supportsMidConvoSystemMessages?: boolean;
}

const THINKING_LEVEL_KEYS = new Set(["off", "minimal", "low", "medium", "high", "xhigh", "max"]);

/** Validate a Pi thinkingLevelMap: known levels only, string or null values, no substitution. */
function validThinkingLevelMap(value: unknown): Record<string, string | null> | undefined {
  if (!isPlainObject(value)) return undefined;
  const out: Record<string, string | null> = {};
  for (const [key, v] of Object.entries(value)) {
    if (!THINKING_LEVEL_KEYS.has(key) || (v !== null && typeof v !== "string")) return undefined;
    out[key] = v;
  }
  return out;
}

export interface LaunchDescriptor {
  schema: number;
  instanceId: string;
  origin: string;
  modelId: string;
  verified: boolean;
  /** Manager-proven capability fields; absent until the manager verifies them. */
  capabilities?: LaunchCapabilities;
}

export interface VerifiedCapability {
  configGeneration?: number;
  contextWindow?: number;
  maxTokens?: number;
  input?: string[];
  reasoning?: boolean;
  fingerprint?: string;
  [key: string]: unknown;
}

export interface ModelStateEntry {
  id: string;
  name?: string;
  upstreamId?: string;
  phase: string;
  verified: VerifiedCapability | null;
}

export interface ManagerState {
  schema: number;
  configGeneration: number;
  revision: number;
  phase: string;
  readyModelId: string | null;
  gatewayInFlight: number;
  splashActive: number | null;
  models: ModelStateEntry[];
  operation: unknown;
}

export type ManagerFetch = (
  url: string,
  init?: { method?: string; headers?: Record<string, string>; redirect?: string; signal?: AbortSignal },
) => Promise<{ ok: boolean; status: number; arrayBuffer(): Promise<ArrayBuffer> }>;

/** True for a vetted same-origin loopback HTTP target with explicit port. */
export function isLoopbackManagerOrigin(origin: string): boolean {
  let url: URL;
  try {
    url = new URL(origin);
  } catch {
    return false;
  }
  if (url.protocol !== "http:") return false;
  if (url.username || url.password) return false;
  if (url.pathname !== "" && url.pathname !== "/") return false;
  if (url.search || url.hash) return false;
  const host = url.hostname;
  // Literal loopback IPs only: DNS names (e.g. localhost) can resolve anywhere
  // through hosts-file indirection; the launcher emits 127.0.0.1.
  const literalLoopback = host === "[::1]" || /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host);
  if (!literalLoopback) return false;
  if (url.port === "") return false;
  const port = Number(url.port);
  return Number.isInteger(port) && port > 0 && port <= 65535;
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/**
 * Validate the launcher environment. Returns null for missing/malformed/foreign
 * values; callers treat "env present but invalid" as managed mode with failing
 * attestation (never a direct-discovery fallback).
 */
export function readLaunchEnv(env: NodeJS.ProcessEnv = process.env): LaunchDescriptor | null {
  const raw = env.SPLASH_MAN_LAUNCH;
  if (typeof raw !== "string" || raw === "") return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return null;
  }
  if (!isPlainObject(parsed)) return null;
  const schema = parsed.schema;
  const instanceId = parsed.instanceId;
  const origin = parsed.origin;
  const modelId = parsed.modelId;
  if (schema !== 1) return null;
  if (typeof instanceId !== "string" || instanceId === "") return null;
  if (typeof origin !== "string" || !isLoopbackManagerOrigin(origin)) return null;
  if (typeof modelId !== "string" || modelId === "") return null;
  let capabilities: LaunchCapabilities | undefined;
  const caps = parsed.capabilities;
  if (isPlainObject(caps)) {
    const ctx = caps.contextWindow;
    const input = caps.input;
    const thinkingLevelMap = validThinkingLevelMap(caps.thinkingLevelMap);
    if (caps.thinkingLevelMap !== undefined && thinkingLevelMap === undefined) return null;
    capabilities = {
      contextWindow: typeof ctx === "number" && ctx > 0 ? ctx : undefined,
      input: Array.isArray(input) && input.every((x) => typeof x === "string") ? [...input] : undefined,
      reasoning: caps.reasoning === true,
      maxTokens: typeof caps.maxTokens === "number" && caps.maxTokens > 0 ? caps.maxTokens : undefined,
      fingerprint: typeof caps.fingerprint === "string" && caps.fingerprint !== "" ? caps.fingerprint : undefined,
      thinkingLevelMap,
      supportsMidConvoSystemMessages: typeof caps.supportsMidConvoSystemMessages === "boolean" ? caps.supportsMidConvoSystemMessages : undefined,
    };
  }
  return {
    schema: 1,
    instanceId,
    origin: new URL(origin).origin,
    modelId,
    verified: parsed.verified === true,
    capabilities,
  };
}

/** The child-only bearer token; empty when absent (never logged). */
export function readManagerToken(env: NodeJS.ProcessEnv = process.env): string {
  const token = env.SPLASH_MAN_TOKEN;
  return typeof token === "string" ? token : "";
}

export interface ManagerClientOptions {
  origin?: string;
  instanceId?: string;
  token?: string;
  /** The launcher record's verified capability fingerprint; required to attest. */
  fingerprint?: string;
  fetchImpl?: ManagerFetch;
  deadlineMs?: number;
  now?: () => number;
  positiveTtlMs?: number;
  negativeTtlMs?: number;
}

interface CacheEntry {
  ok: boolean;
  expiresAt: number;
}

/**
 * Attests managed models against one authenticated manager instance. Identity
 * is proven by matching the credential-free hello instanceId to the launcher
 * descriptor BEFORE the token is used; a foreign or stale instance attests
 * false without sending credentials anywhere.
 */
export class ManagerClient {
  private readonly origin: string;
  private readonly instanceId: string;
  private readonly token: string;
  private readonly expectedFingerprint: string;
  private readonly fetchImpl: ManagerFetch;
  private readonly deadlineMs: number;
  private readonly now: () => number;
  private readonly positiveTtlMs: number;
  private readonly negativeTtlMs: number;
  private readonly valid: boolean;
  private readonly fetchImplInjected: boolean;
  private readonly cache = new Map<string, CacheEntry>();
  private readonly inflight = new Map<string, Promise<boolean>>();

  constructor(options: ManagerClientOptions = {}) {
    this.origin = typeof options.origin === "string" ? options.origin.replace(/\/+$/, "") : "";
    this.instanceId = typeof options.instanceId === "string" ? options.instanceId : "";
    this.token = typeof options.token === "string" ? options.token : "";
    this.expectedFingerprint = typeof options.fingerprint === "string" ? options.fingerprint : "";
    this.fetchImplInjected = options.fetchImpl !== undefined;
    this.fetchImpl = options.fetchImpl ?? ((url, init) => (globalThis.fetch as ManagerFetch)(url, init));
    this.deadlineMs = options.deadlineMs ?? 2000;
    this.now = options.now ?? (() => Date.now());
    this.positiveTtlMs = options.positiveTtlMs ?? 60_000;
    this.negativeTtlMs = options.negativeTtlMs ?? 5_000;
    this.valid = this.origin !== "" && this.instanceId !== "" && isLoopbackManagerOrigin(this.origin);
  }

  /** True when the launcher contract produced a usable managed configuration. */
  get configured(): boolean {
    return this.valid;
  }

  /**
   * Attest one managed model: hello (no credentials) -> instance match ->
   * authenticated state -> ready entry whose verified metadata binds the
   * launcher record (fingerprint) at the manager's current config generation.
   * Fails closed on any error, timeout, abort, size breach, identity mismatch,
   * missing expected fingerprint, foreign fingerprint, or stale generation.
   */
  async attest(modelId: string): Promise<boolean> {
    if (!this.valid || this.expectedFingerprint === "" || typeof modelId !== "string" || modelId === "") return false;
    const cached = this.cache.get(modelId);
    const nowMs = this.now();
    if (cached && cached.expiresAt > nowMs) return cached.ok;
    const pending = this.inflight.get(modelId);
    if (pending) return pending;
    const attempt = this.probe(modelId).then((ok) => {
      this.cache.set(modelId, { ok, expiresAt: this.now() + (ok ? this.positiveTtlMs : this.negativeTtlMs) });
      this.inflight.delete(modelId);
      return ok;
    });
    this.inflight.set(modelId, attempt);
    return attempt;
  }

  private stateAttests(state: unknown, modelId: string): boolean {
    if (!isPlainObject(state)) return false;
    const models = state.models;
    if (!Array.isArray(models)) return false;
    const generation = state.configGeneration;
    if (typeof generation !== "number") return false;
    return models.some((entry) =>
      isPlainObject(entry) && entry.id === modelId && entry.phase === "ready" &&
      isPlainObject(entry.verified) &&
      entry.verified.fingerprint === this.expectedFingerprint &&
      entry.verified.configGeneration === generation);
  }

  private async probe(modelId: string): Promise<boolean> {
    if (!this.fetchImplInjected) {
      const controller = new AbortController();
      const timer = setTimeout(() => controller.abort(), this.deadlineMs);
      try {
        const exchange = await pinnedHelloThen(
          this.origin, this.instanceId,
          { path: "/manager/v1/state", method: "GET", headers: { authorization: `Bearer ${this.token}`, accept: "application/json" }, bounded: true },
          controller.signal, this.deadlineMs,
        );
        if (exchange.secondJson === null) return false;
        return this.stateAttests(exchange.secondJson, modelId);
      } catch { return false; } finally { clearTimeout(timer); }
    }
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), this.deadlineMs);
    try {
      if (!await this.matchesHello(this.fetchImpl, controller.signal)) return false;
      controller.signal.throwIfAborted();
      const state = await this.getJson(this.origin + "/manager/v1/state", this.token, controller.signal);
      return this.stateAttests(state, modelId);
    } catch {
      return false;
    } finally {
      clearTimeout(timer);
    }
  }

  /** The optional stats observer wraps this guard, never the other way around. */
  installInferenceGuard(target: { fetch: typeof fetch }, modelId: string): () => void {
    const previous = target.fetch;
    const lifetime = new AbortController();
    const route = this.origin + "/v1/chat/completions";
    const denied = () => new Error("Managed Splash request could not be authenticated");
    const guard: typeof fetch = async (input, init) => {
      const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined));
      if (headers.get("authorization") !== `Bearer ${MANAGED_API_KEY}`) return previous(input, init);
      const url = input instanceof URL ? input.href : input;
      if (lifetime.signal.aborted || !this.valid || !this.token || !this.expectedFingerprint ||
          url !== route || init?.method !== "POST" || typeof init.body !== "string") throw denied();
      let body: unknown;
      try {
        body = JSON.parse(init.body);
      } catch {
        throw denied();
      }
      if (!isPlainObject(body) || body.model !== modelId) throw denied();

      // Pinned direct-loopback exchange: one dialed socket, credential-free
      // hello consumed first, authenticated request reuses it (no redial, no
      // proxy, no redirect). Handshake deadline never bounds streamed body.
      const exchange = await pinnedHelloThen(this.origin, this.instanceId,
        { path: "/v1/chat/completions", method: "POST", headers: { ...Object.fromEntries(headers), Authorization: "Bearer " + this.token, [FINGERPRINT_HEADER]: this.expectedFingerprint }, body: init.body, stream: true },
        AbortSignal.any([lifetime.signal, ...(init.signal ? [init.signal] : [])]), this.deadlineMs);
      if (!exchange.response) throw denied();
      return exchange.response;
    };
    target.fetch = guard;
    return () => {
      lifetime.abort();
      if (target.fetch === guard) target.fetch = previous;
    };
  }

  private async matchesHello(fetchImpl: ManagerFetch, signal: AbortSignal): Promise<boolean> {
    const hello = await this.getJson(this.origin + "/manager/v1/hello", null, signal, fetchImpl);
    return isPlainObject(hello) && hello.schema === 1 && hello.instanceId === this.instanceId;
  }

  private async getJson(url: string, token: string | null, signal: AbortSignal, fetchImpl = this.fetchImpl): Promise<unknown> {
    const headers: Record<string, string> = {};
    if (token) headers.Authorization = "Bearer " + token;
    const response = await fetchImpl(url, {
      method: "GET",
      headers,
      redirect: "error",
      signal,
    });
    if (!response || response.ok !== true) return null;
    const buffer = await response.arrayBuffer();
    const bytes = buffer instanceof ArrayBuffer ? buffer.byteLength : 0;
    if (bytes === 0 || bytes > MAX_MANAGER_RESPONSE_BYTES) return null;
    try {
      return JSON.parse(new TextDecoder().decode(buffer));
    } catch {
      return null;
    }
  }
}

/**
 * True when a request base URL targets the managed manager inference base
 * (launch origin + `/v1`) after normalization. An ID collision with a real
 * non-manager provider normalizes to something else and stays unmanaged.
 */
export function isManagedTarget(baseUrl: string, origin: string): boolean {
  const normalized = normalizeEndpoint(baseUrl);
  if (normalized === null) return false;
  return normalized === normalizeEndpoint(origin + "/v1");
}

export interface ProviderRegistration {
  baseUrl: string;
  apiKey: string;
  api: string;
  authHeader: boolean;
  models: Array<{
    id: string;
    name: string;
    reasoning: boolean;
    thinkingLevelMap?: Record<string, string | null>;
    input: string[];
    contextWindow: number;
    maxTokens: number;
    compat: { supportsStore: boolean; supportsDeveloperRole: boolean; supportsReasoningEffort: boolean; supportsMidConvoSystemMessages?: boolean };
    headers?: Record<string, string>;
  }>;
}

/**
 * Build the Pi provider registration for the managed model. Capability fields
 * come from verified manager metadata when available; otherwise conservative
 * defaults preserve everything Pi needs (input modalities, reasoning flag,
 * context window, output ceiling). Pi gets only a nonsecret API key marker;
 * the managed fetch guard alone sets the bearer and fingerprint on the wire.
 */
export function providerRegistration(descriptor: LaunchDescriptor): ProviderRegistration | null {
  const caps = descriptor.capabilities;
  if (!descriptor.verified || !caps || !caps.contextWindow || !caps.input || caps.input.length === 0) {
    // No static placeholders: without manager-proven capability fields the
    // provider is not registered and requests pass through unenriched.
    return null;
  }
  const reasoning = caps.reasoning === true;
  const thinkingLevelMap = validThinkingLevelMap(caps.thinkingLevelMap);
  // No fallback substitution: a reasoning model must carry its verified
  // map; a non-reasoning model must carry none.
  if (reasoning && (!thinkingLevelMap || Object.keys(thinkingLevelMap).length === 0)) return null;
  if (!reasoning && thinkingLevelMap && Object.keys(thinkingLevelMap).length > 0) return null;
  const model: ProviderRegistration["models"][number] = {
    id: descriptor.modelId,
    name: descriptor.modelId,
    reasoning,
    ...(thinkingLevelMap && Object.keys(thinkingLevelMap).length > 0 ? { thinkingLevelMap } : {}),
    input: [...caps.input],
    contextWindow: caps.contextWindow,
    maxTokens: caps.maxTokens && caps.maxTokens > 0 ? caps.maxTokens : DEFAULT_MAX_TOKENS,
    compat: {
      supportsStore: false,
      supportsDeveloperRole: false,
      supportsReasoningEffort: reasoning && Object.values(thinkingLevelMap ?? {}).some((v) => typeof v === "string" && v !== "none"),
      ...(typeof caps.supportsMidConvoSystemMessages === "boolean" ? { supportsMidConvoSystemMessages: caps.supportsMidConvoSystemMessages } : {}),
    },
    // Local managed backend: zero pricing keeps Pi's model merge total
    // (it reads cost.tiers when an override supplies a partial cost).
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
  };
  return {
    // Pi's openai-completions transport appends /chat/completions to the base
    // URL; the manager's inference route is /v1/chat/completions.
    baseUrl: descriptor.origin.replace(/\/+$/, "") + "/v1",
    apiKey: MANAGED_API_KEY,
    api: "openai-completions",
    authHeader: true,
    models: [model],
  };
}
