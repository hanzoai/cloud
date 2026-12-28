// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.
//
// Hanzo Shared First-Party Binary ZAP Client (`/v1/zap`, HIP-1501).
//
// - Single canonical endpoint: `/v1/zap`
// - Transport hierarchy:
//     1. QUIC WebTransport (`https://zap.hanzo.ai/v1/zap`) — primary full-duplex
//     2. Binary WebSocket (`wss://api.hanzo.ai/v1/zap`)    — universal duplex fallback
//     3. Binary HTTP/2 fetch (`POST https://api.hanzo.ai/v1/zap`, `application/x-zap`) — unary/stream RPC
// - ZERO JSON serialization on the ZAP wire (Uint8Array / DataView only).
// - Monotonic correlation promise IDs, explicit ACK resolution, durable
//   sequence-cursor subscriptions with automatic replay on reconnect, and
//   exponential backoff with jitter.

import {
  CONTENT_TYPE,
  GRAPHQL_PATH,
  MCP_PATH,
  Method,
  PATH,
  SSE_PATH,
  WIRE_VERSION,
  WS_PATH,
  decodeAuthAck,
  decodeEventPush,
  decodePingAck,
  decodeSubscribeAck,
  encodeAckReq,
  encodeGraphQLReq,
  encodeMCPReq,
  encodeSubscribeReq,
  encodeUnsubscribeReq,
  type AuthAck,
  type EventPush,
  type PingAck,
} from "./codecs.ts";

export * from "./codecs.ts";

// ZAP v2 router envelope wire constants matching `zap-proto.io/go/rpc` and Rust `zaphttp` bit-for-bit.
const ZAP_HEADER_SIZE = 16;
const REQ_FIXED_SIZE = 28;
const RESP_FIXED_SIZE = 20;
const REQ_HEADER_SIZE = ZAP_HEADER_SIZE + REQ_FIXED_SIZE;   // 44
const RESP_HEADER_SIZE = ZAP_HEADER_SIZE + RESP_FIXED_SIZE; // 36
const ZAP_VERSION_2 = 2;
const MSG_TYPE_ROUTER_BASE = 200 << 8;

const textEnc = new TextEncoder();
const textDec = new TextDecoder();

export interface ZapRpcCall {
  method: number;
  promiseId: number;
  target?: number;
  cap?: Uint8Array;
  payload?: Uint8Array;
}

export interface ZapRpcResponse {
  status: number;
  promiseId: number;
  body: Uint8Array;
}

/**
 * Encodes one ZAP v2 RPC request envelope into a single exact-sized Uint8Array
 * byte-identical to `zap-proto.io/go/rpc.BuildRequest` and Rust `zaphttp::router_request`.
 */
export function buildRequestEnvelope(call: ZapRpcCall): Uint8Array {
  const cap = call.cap ?? EMPTY;
  const payload = call.payload ?? EMPTY;
  const total = REQ_HEADER_SIZE + cap.byteLength + payload.byteLength;
  const buf = new Uint8Array(total);
  const dv = new DataView(buf.buffer);

  // 16-byte ZAP header: "ZAP\0", ver=2, flags=200<<8, root=16, total
  buf[0] = 0x5a; // 'Z'
  buf[1] = 0x41; // 'A'
  buf[2] = 0x50; // 'P'
  buf[3] = 0x00;
  dv.setUint16(4, ZAP_VERSION_2, true);
  dv.setUint16(6, MSG_TYPE_ROUTER_BASE, true);
  dv.setUint32(8, ZAP_HEADER_SIZE, true);
  dv.setUint32(12, total, true);

  // 28-byte fixed Request struct at rootPos = 16
  dv.setUint32(16, call.method >>> 0, true);
  dv.setUint32(20, call.promiseId >>> 0, true);
  dv.setUint32(24, (call.target ?? 0) >>> 0, true);

  let dataPos = REQ_HEADER_SIZE;
  if (cap.byteLength > 0) {
    const fieldAbs = 16 + 12; // 28
    dv.setUint32(fieldAbs, dataPos - fieldAbs, true);
    dv.setUint32(fieldAbs + 4, cap.byteLength, true);
    buf.set(cap, dataPos);
    dataPos += cap.byteLength;
  }
  if (payload.byteLength > 0) {
    const fieldAbs = 16 + 20; // 36
    dv.setUint32(fieldAbs, dataPos - fieldAbs, true);
    dv.setUint32(fieldAbs + 4, payload.byteLength, true);
    buf.set(payload, dataPos);
  }
  return buf;
}

/**
 * Decodes a ZAP v2 RPC response envelope with zero copy (body is a subarray view).
 */
export function parseResponseEnvelope(raw: Uint8Array): ZapRpcResponse {
  if (raw.byteLength < RESP_HEADER_SIZE) {
    throw new RangeError("zap: truncated response envelope");
  }
  if (raw[0] !== 0x5a || raw[1] !== 0x41 || raw[2] !== 0x50 || raw[3] !== 0x00) {
    throw new Error("zap: invalid magic");
  }
  const dv = new DataView(raw.buffer, raw.byteOffset, raw.byteLength);
  const rootPos = dv.getUint32(8, true);
  if (rootPos + RESP_FIXED_SIZE > raw.byteLength) {
    throw new RangeError("zap: invalid response root offset");
  }
  const status = dv.getUint32(rootPos, true);
  const promiseId = dv.getUint32(rootPos + 4, true);
  const bodyFieldAbs = rootPos + 12;
  const relOff = dv.getUint32(bodyFieldAbs, true);
  const bodyLen = dv.getUint32(bodyFieldAbs + 4, true);
  if (bodyLen === 0) {
    return { status, promiseId, body: EMPTY };
  }
  const bodyStart = bodyFieldAbs + relOff;
  if (bodyStart + bodyLen > raw.byteLength) {
    throw new RangeError("zap: response body out of bounds");
  }
  return { status, promiseId, body: raw.subarray(bodyStart, bodyStart + bodyLen) };
}

const EMPTY = new Uint8Array(0);

export interface ZapClientOptions {
  /** Base HTTP/WS API URL, e.g. `https://api.hanzo.ai`. */
  apiBase: string;
  /** Optional dedicated WebTransport base URL, e.g. `https://zap.hanzo.ai`. */
  webTransportBase?: string;
  /** Bearer token supplier (IAM JWT or session token). */
  getToken: () => string | Promise<string>;
  /** Prefer QUIC WebTransport when available in runtime (default: true). */
  preferWebTransport?: boolean;
  /** Optional custom WebSocket constructor (for Node / testing). */
  WebSocketImpl?: typeof WebSocket;
  /** Optional custom fetch implementation (for Node / testing). */
  fetchImpl?: typeof fetch;
}

interface PendingRpc {
  resolve: (resp: ZapRpcResponse) => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
}

interface ActiveSub {
  subId: number;
  topic: string;
  cursorSeq: bigint;
  callback: (ev: EventPush) => void;
}

interface DuplexLink {
  send(frame: Uint8Array): Promise<void>;
  close(): void;
}

/**
 * Shared first-party Hanzo ZAP client (`HanzoZapClient`).
 * One authenticated multiplexed connection per identity/tenant shared across
 * every subsystem in Web, Desktop, or Node/CLI runtimes.
 */
export class HanzoZapClient {
  private readonly opts: ZapClientOptions;
  private nextPromise = 1;
  private nextSub = 1;
  private link: DuplexLink | null = null;
  private closed = false;
  private connecting: Promise<void> | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private backoffMs = 500;
  private readonly pending = new Map<number, PendingRpc>();
  private readonly subs = new Map<number, ActiveSub>();
  private authInfo: AuthAck | null = null;

  constructor(opts: ZapClientOptions) {
    this.opts = opts;
  }

  get session(): AuthAck | null {
    return this.authInfo;
  }

  get connected(): boolean {
    return this.link !== null;
  }

  private allocPromise(): number {
    const p = this.nextPromise++;
    if (this.nextPromise > 0x7fffffff) this.nextPromise = 1;
    return p;
  }

  /**
   * Opens the shared duplex `/v1/zap` connection (WebTransport primary -> binary WS fallback),
   * authenticates once via `Method.AUTH`, and replays any active subscriptions from their cursors.
   */
  async connect(): Promise<AuthAck> {
    if (this.link && this.authInfo) return this.authInfo;
    if (!this.connecting) {
      this.connecting = this.establishDuplex().finally(() => {
        this.connecting = null;
      });
    }
    await this.connecting;
    if (!this.authInfo) throw new Error("zap: authentication did not complete");
    return this.authInfo;
  }

  /** Builds the external HTTP/2 SSE URL (`/v1/sse?topic=...`) for compatibility consumers. */
  sseUrl(topic = "*", cursorSeq?: bigint): string {
    const base = this.opts.apiBase.replace(/\/$/, "");
    const params = new URLSearchParams({ topic });
    if (cursorSeq !== undefined && cursorSeq > 0n) {
      params.set("cursor", cursorSeq.toString());
    }
    return `${base}${SSE_PATH}?${params.toString()}`;
  }

  /** Canonical host-wide GraphQL endpoint (`/v1/graphql`) projected from the same ZAP surface. */
  graphqlUrl(): string {
    return `${this.opts.apiBase.replace(/\/$/, "")}${GRAPHQL_PATH}`;
  }

  /** Canonical host-wide MCP endpoint (`/v1/mcp`) projected from the same ZAP surface. */
  mcpUrl(): string {
    return `${this.opts.apiBase.replace(/\/$/, "")}${MCP_PATH}`;
  }

  /**
   * Executes a GraphQL query/mutation natively over the shared binary ZAP session
   * (`Method.GRAPHQL = 0x0020`), returning the raw response bytes.
   */
  async graphql(
    query: string,
    variables: Uint8Array = EMPTY,
    operationName = "",
  ): Promise<ZapRpcResponse> {
    return this.call(
      Method.GRAPHQL,
      encodeGraphQLReq({ version: WIRE_VERSION, query, operationName, variables }),
    );
  }

  /**
   * Executes an MCP RPC (`initialize`, `tools/list`, `tools/call`) natively over
   * the shared binary ZAP session (`Method.MCP = 0x0021`), returning the raw response bytes.
   */
  async mcp(method: string, params: Uint8Array = EMPTY): Promise<ZapRpcResponse> {
    return this.call(
      Method.MCP,
      encodeMCPReq({ version: WIRE_VERSION, method, params }),
    );
  }

  /**
   * Unary binary ZAP RPC over HTTP/2 (`POST /v1/zap`, `Content-Type: application/x-zap`)
   * without requiring a persistent socket — ideal for single-shot RPCs and serverless/SSR.
   */
  async callHttp(method: number, payload: Uint8Array = EMPTY): Promise<ZapRpcResponse> {
    const token = await this.opts.getToken();
    const promiseId = this.allocPromise();
    const env = buildRequestEnvelope({
      method,
      promiseId,
      cap: textEnc.encode(token),
      payload,
    });
    const fetchFn = this.opts.fetchImpl ?? globalThis.fetch;
    const url = `${this.opts.apiBase.replace(/\/$/, "")}${PATH}`;
    const res = await fetchFn(url, {
      method: "POST",
      headers: { "Content-Type": CONTENT_TYPE },
      body: env as unknown as BodyInit,
    });
    if (!res.ok) {
      throw new Error(`zap http ${res.status}`);
    }
    const raw = new Uint8Array(await res.arrayBuffer());
    return parseResponseEnvelope(raw);
  }

  /**
   * Multiplexed binary ZAP RPC over the shared duplex session (auto-connects if needed),
   * with explicit ACK resolution correlated by monotonic `promiseId`.
   */
  async call(method: number, payload: Uint8Array = EMPTY, timeoutMs = 15_000): Promise<ZapRpcResponse> {
    if (!this.link) {
      await this.connect();
    }
    const promiseId = this.allocPromise();
    const env = buildRequestEnvelope({ method, promiseId, payload });
    return this.sendAndAwait(promiseId, env, timeoutMs);
  }

  /** Binary keepalive returning server UTC unix nanos (`PingAck`). */
  async ping(): Promise<PingAck> {
    const resp = await this.call(Method.PING);
    if (resp.status !== 200) {
      throw new Error(`zap ping failed: ${resp.status}`);
    }
    return decodePingAck(resp.body);
  }

  /** Explicit acknowledgment of a delivered event sequence number. */
  async ack(seq: bigint): Promise<void> {
    const resp = await this.call(Method.ACK, encodeAckReq({ version: WIRE_VERSION, seq }));
    if (resp.status !== 200) {
      throw new Error(`zap ack failed: ${resp.status}`);
    }
  }

  /**
   * Subscribes to a durable event-bus topic on `/v1/zap`.
   * Automatically tracks the highest delivered `seq` and replays missed events
   * across reconnects and Cloud pod failovers. Returns an unsubscribe function.
   */
  async on(
    topic: string,
    callback: (ev: EventPush) => void,
    cursorSeq = 0n,
  ): Promise<() => Promise<void>> {
    await this.connect();
    const subId = this.nextSub++;
    const sub: ActiveSub = { subId, topic, cursorSeq, callback };
    this.subs.set(subId, sub);

    const resp = await this.call(
      Method.SUBSCRIBE,
      encodeSubscribeReq({ version: WIRE_VERSION, subId, cursorSeq, topic }),
    );
    if (resp.status !== 200) {
      this.subs.delete(subId);
      throw new Error(`zap subscribe(${topic}) failed: ${resp.status}`);
    }
    const ack = decodeSubscribeAck(resp.body);
    if (cursorSeq === 0n && ack.latestSeq > sub.cursorSeq) {
      sub.cursorSeq = ack.latestSeq;
    }

    return async () => {
      this.subs.delete(subId);
      if (this.link) {
        await this.call(
          Method.UNSUBSCRIBE,
          encodeUnsubscribeReq({ version: WIRE_VERSION, subId }),
        ).catch(() => {});
      }
    };
  }

  close(): void {
    this.closed = true;
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    this.link?.close();
    this.link = null;
    this.failAllPending(new Error("zap client closed"));
  }

  private async establishDuplex(): Promise<void> {
    const token = await this.opts.getToken();
    const preferWT = this.opts.preferWebTransport ?? true;
    let link: DuplexLink | null = null;

    // 1. Primary: QUIC WebTransport (when available in browser/native runtime).
    if (preferWT && typeof (globalThis as Record<string, unknown>).WebTransport === "function") {
      const wtBase = (this.opts.webTransportBase ?? this.opts.apiBase).replace(/\/$/, "");
      try {
        link = await this.openWebTransport(`${wtBase}${PATH}`);
      } catch {
        link = null;
      }
    }

    // 2. Universal fallback: explicit binary WebSocket endpoint (`wss://.../v1/ws`, zero JSON).
    if (!link) {
      const wsBase = this.opts.apiBase
        .replace(/\/$/, "")
        .replace(/^https:\/\//, "wss://")
        .replace(/^http:\/\//, "ws://");
      link = await this.openWebSocket(`${wsBase}${WS_PATH}`);
    }

    this.link = link;
    this.backoffMs = 500;

    // Authenticate once on the shared session.
    const authPromise = this.allocPromise();
    const authEnv = buildRequestEnvelope({
      method: Method.AUTH,
      promiseId: authPromise,
      cap: textEnc.encode(token),
    });
    const authResp = await this.sendAndAwait(authPromise, authEnv, 10_000);
    if (authResp.status !== 200) {
      link.close();
      this.link = null;
      throw new Error(`zap auth rejected (${authResp.status}): ${textDec.decode(authResp.body)}`);
    }
    this.authInfo = decodeAuthAck(authResp.body);

    // Re-subscribe all durable topics from their latest received sequence cursor.
    for (const sub of this.subs.values()) {
      const p = this.allocPromise();
      const subEnv = buildRequestEnvelope({
        method: Method.SUBSCRIBE,
        promiseId: p,
        payload: encodeSubscribeReq({
          version: WIRE_VERSION,
          subId: sub.subId,
          cursorSeq: sub.cursorSeq,
          topic: sub.topic,
        }),
      });
      await this.sendAndAwait(p, subEnv, 10_000).catch(() => {});
    }
  }

  private async openWebTransport(url: string): Promise<DuplexLink> {
    const WT = (globalThis as unknown as { WebTransport: new (u: string) => any }).WebTransport;
    const wt = new WT(url);
    await wt.ready;
    const stream = await wt.createBidirectionalStream();
    const writer = stream.writable.getWriter();
    const reader = stream.readable.getReader();

    // Background framing reader: [u32 LE len][ZAP envelope]
    (async () => {
      let acc = new Uint8Array(0);
      try {
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          if (!value || value.byteLength === 0) continue;
          const merged = new Uint8Array(acc.byteLength + value.byteLength);
          merged.set(acc, 0);
          merged.set(value, acc.byteLength);
          acc = merged;
          while (acc.byteLength >= 4) {
            const len = new DataView(acc.buffer, acc.byteOffset, 4).getUint32(0, true);
            if (acc.byteLength < 4 + len) break;
            const frame = acc.subarray(4, 4 + len);
            acc = acc.subarray(4 + len);
            this.handleIncoming(frame);
          }
        }
      } catch {
        // stream dropped -> reconnect
      } finally {
        this.onDisconnect();
      }
    })();

    return {
      async send(frame: Uint8Array) {
        const out = new Uint8Array(4 + frame.byteLength);
        new DataView(out.buffer).setUint32(0, frame.byteLength, true);
        out.set(frame, 4);
        await writer.write(out);
      },
      close() {
        try {
          wt.close();
        } catch {}
      },
    };
  }

  private openWebSocket(url: string): Promise<DuplexLink> {
    const WS = this.opts.WebSocketImpl ?? globalThis.WebSocket;
    return new Promise((resolve, reject) => {
      const ws = new WS(url);
      ws.binaryType = "arraybuffer";
      let opened = false;

      ws.addEventListener("open", () => {
        opened = true;
        resolve({
          async send(frame: Uint8Array) {
            ws.send(frame);
          },
          close() {
            try {
              ws.close();
            } catch {}
          },
        });
      });

      ws.addEventListener("message", (ev: MessageEvent) => {
        if (ev.data instanceof ArrayBuffer) {
          this.handleIncoming(new Uint8Array(ev.data));
        } else if (ev.data instanceof Uint8Array) {
          this.handleIncoming(ev.data);
        }
      });

      ws.addEventListener("error", () => {
        if (!opened) reject(new Error(`zap ws connect failed: ${url}`));
      });

      ws.addEventListener("close", () => {
        if (opened) this.onDisconnect();
      });
    });
  }

  private sendAndAwait(promiseId: number, frame: Uint8Array, timeoutMs: number): Promise<ZapRpcResponse> {
    const link = this.link;
    if (!link) return Promise.reject(new Error("zap: not connected"));
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(promiseId);
        reject(new Error(`zap rpc timeout (promise=${promiseId})`));
      }, timeoutMs);
      this.pending.set(promiseId, { resolve, reject, timer });
      link.send(frame).catch((err) => {
        clearTimeout(timer);
        this.pending.delete(promiseId);
        reject(err instanceof Error ? err : new Error(String(err)));
      });
    });
  }

  private handleIncoming(raw: Uint8Array): void {
    let resp: ZapRpcResponse;
    try {
      resp = parseResponseEnvelope(raw);
    } catch {
      return;
    }

    const waiter = this.pending.get(resp.promiseId);
    if (waiter) {
      clearTimeout(waiter.timer);
      this.pending.delete(resp.promiseId);
      waiter.resolve(resp);
      return;
    }

    if (resp.status === 200 && resp.body.byteLength >= 5) {
      const op = new DataView(resp.body.buffer, resp.body.byteOffset, 4).getUint32(0, true);
      if (op === Method.EVENT_PUSH) {
        try {
          const ev = decodeEventPush(resp.body);
          const sub = this.subs.get(ev.subId);
          if (sub) {
            if (ev.seq > sub.cursorSeq) sub.cursorSeq = ev.seq;
            sub.callback(ev);
          }
        } catch {
          // ignore malformed frame
        }
      }
    }
  }

  private onDisconnect(): void {
    this.link = null;
    this.failAllPending(new Error("zap connection closed"));
    if (this.closed || this.subs.size === 0) return;
    if (this.reconnectTimer !== null) return;
    const jitter = Math.floor(Math.random() * Math.max(1, this.backoffMs / 4));
    const delay = this.backoffMs + jitter;
    this.backoffMs = Math.min(this.backoffMs * 2, 30_000);
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      this.connect().catch(() => this.onDisconnect());
    }, delay);
  }

  private failAllPending(err: Error): void {
    for (const [id, p] of this.pending.entries()) {
      clearTimeout(p.timer);
      this.pending.delete(id);
      p.reject(err);
    }
  }
}
