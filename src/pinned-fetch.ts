/**
 * Pinned direct-loopback transport (Node stdlib only).
 *
 * One dedicated `node:http.Agent` per exchange (`keepAlive`, `maxSockets: 1`,
 * exactly ONE dial to a literal loopback address). The credential-free hello
 * is consumed bounded and its schema + instanceId are verified INSIDE this
 * helper before any credentialed request is sent on the socket. The
 * authenticated request reuses the still-open socket or fails closed — never
 * redials. No proxy, no redirects. The deadline bounds hello + response
 * headers only; streamed bodies live under the caller's signal. Agent disposed
 * on EOF, error, or cancellation.
 */
import { Agent, request as httpRequest, type IncomingMessage } from "node:http";
import { createConnection } from "node:net";
import { Readable } from "node:stream";
import { isLoopbackManagerOrigin, MAX_MANAGER_RESPONSE_BYTES } from "./manager-client.ts";

export interface PinnedSecond {
  path: string; method: string; headers: Record<string, string>; body?: string;
  /** Long inference: deadline expires once response headers arrive. */
  stream?: boolean;
  /** Non-stream: consume bounded JSON inside the helper (agent disposed before return). */
  bounded?: boolean;
}

export interface PinnedExchangeResult {
  /** Fetch Response for streamed second, or null. */
  response: Response | null;
  /** Parsed bounded JSON for bounded second, or null. */
  secondJson: unknown;
}

const isPlain = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);

async function readBounded(res: IncomingMessage, signal: AbortSignal): Promise<unknown> {
  const chunks: Buffer[] = []; let total = 0;
  const onAbort = () => res.destroy();
  signal.addEventListener("abort", onAbort, { once: true });
  try {
    for await (const chunk of res) {
      if (signal.aborted) return null;
      total += (chunk as Buffer).byteLength;
      if (total > MAX_MANAGER_RESPONSE_BYTES) { res.destroy(); return null; }
      chunks.push(chunk as Buffer);
    }
  } catch { return null; } finally { signal.removeEventListener("abort", onAbort); }
  if (total === 0) return null;
  try { return JSON.parse(Buffer.concat(chunks).toString("utf8")); } catch { return null; }
}

function toResponse(res: IncomingMessage): Response {
  const headers = new Headers();
  for (const [k, v] of Object.entries(res.headers)) {
    if (Array.isArray(v)) for (const item of v) headers.append(k, item);
    else if (v !== undefined) headers.set(k, v);
  }
  return new Response(Readable.toWeb(res) as never, { status: res.statusCode ?? 502, statusText: res.statusMessage, headers });
}

export async function pinnedHelloThen(
  origin: string, expectedInstanceId: string, second: PinnedSecond, signal: AbortSignal, deadlineMs: number,
): Promise<PinnedExchangeResult> {
  const fail: PinnedExchangeResult = { response: null, secondJson: null };
  let parsed: { host: string; port: number; hostname: string } | null = null;
  if (isLoopbackManagerOrigin(origin)) {
    const url = new URL(origin);
    parsed = { host: url.hostname.replace(/^\[(.*)\]$/, "$1"), port: Number(url.port), hostname: url.hostname };
  }
  if (!parsed || signal.aborted) return fail;

  let dials = 0;
  // Node calls the instance method, NOT a constructor option: subclass and
  // override createConnection so the one-dial bound is actually enforced.
  class PinnedAgent extends Agent {
    override createConnection(_options: unknown, cb?: (err: Error | null, socket?: unknown) => void): unknown {
      dials += 1;
      if (dials > 1) { cb?.(new Error("pinned transport: redial refused")); return undefined; }
      // Return the socket synchronously; Agent handles it. No callback to net.
      return createConnection({ host: parsed!.host, port: parsed!.port, family: parsed!.host.includes(":") ? 6 : 4 } as never);
    }
  }
  const agent = new PinnedAgent({ keepAlive: true, maxSockets: 1 });
  let disposed = false;
  const dispose = () => { if (!disposed) { disposed = true; agent.destroy(); } };
  const deadlineCtrl = new AbortController();
  const deadlineTimer = setTimeout(() => deadlineCtrl.abort(), deadlineMs);
  const clearDeadline = () => clearTimeout(deadlineTimer);
  const combined = AbortSignal.any([signal, deadlineCtrl.signal]);

  const doRequest = (path: string, method: string, headers: Record<string, string>, body: string | undefined, handshakeOnly: boolean, effSignal: AbortSignal = signal) =>
    new Promise<IncomingMessage>((resolve, reject) => {
      const req = httpRequest({ agent, host: parsed!.hostname, port: parsed!.port, path, method, headers: { ...headers, host: parsed!.hostname + ":" + parsed!.port } });
      let settled = false;
      const cleanup = () => { effSignal.removeEventListener("abort", onAbort); };
      const onAbort = () => { cleanup(); req.destroy(new Error("aborted")); };
      const failReq = (e: Error) => { if (!settled) { settled = true; cleanup(); req.destroy(e); reject(e); } };
      effSignal.addEventListener("abort", onAbort, { once: true });
      req.on("response", (res) => {
        cleanup();
        // After headers, only the caller signal cancels a stream; the internal
        // deadline is cleared by the caller for streamed seconds. Remove the
        // listener on EOF/close so retained responses cannot dispose later.
        const onStreamAbort = () => { res.destroy(); dispose(); };
        const dropListener = () => { signal.removeEventListener("abort", onStreamAbort); dispose(); };
        if (handshakeOnly) { signal.addEventListener("abort", onStreamAbort, { once: true }); res.once("end", dropListener); res.once("close", dropListener); }
        res.once("error", dispose); res.once("aborted", dispose);
        if (!settled) { settled = true; resolve(res); }
      });
      req.on("error", failReq);
      if (body !== undefined) req.write(body);
      req.end();
    });

  try {
    const helloRes = await doRequest("/manager/v1/hello", "GET", { accept: "application/json" }, undefined, false, combined);
    const helloOk = helloRes.statusCode !== undefined && helloRes.statusCode >= 200 && helloRes.statusCode < 300;
    if (!helloOk) { helloRes.destroy(); clearDeadline(); dispose(); return fail; } // redirects (3xx) rejected, never followed
    const hello = await readBounded(helloRes, combined);
    // Verify INSIDE the single-dial helper before any credentialed request.
    if (!isPlain(hello) || hello.schema !== 1 || hello.instanceId !== expectedInstanceId || combined.aborted) { clearDeadline(); dispose(); return fail; }
    if (String(helloRes.headers.connection ?? "").toLowerCase() === "close" || helloRes.socket?.destroyed) { dispose(); return fail; }
    const secondRes = await doRequest(second.path, second.method, second.headers, second.body, second.stream === true || second.bounded === true, combined);
    if (second.bounded) {
      if (secondRes.statusCode === undefined || secondRes.statusCode < 200 || secondRes.statusCode >= 300) { secondRes.destroy(); clearDeadline(); dispose(); return fail; }
      const secondJson = await readBounded(secondRes, combined);
      clearDeadline(); dispose();
      return { response: null, secondJson };
    }
    // Streamed inference: deliver any non-redirect status unchanged (incl.
    // OpenAI-shaped 4xx/5xx and Retry-After); only 3xx fails closed.
    if (secondRes.statusCode === undefined || (secondRes.statusCode >= 300 && secondRes.statusCode < 400)) { secondRes.destroy(); clearDeadline(); dispose(); return fail; }
    clearDeadline();
    return { response: toResponse(secondRes), secondJson: null };
  } catch { clearDeadline(); dispose(); return fail; }
}
