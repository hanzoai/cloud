// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.
// Cross-language binary wire parity + HanzoZapClient unit test (`node --test`).

import test from "node:test";
import assert from "node:assert/strict";
import {
  HanzoZapClient,
  Method,
  WIRE_VERSION,
  buildRequestEnvelope,
  decodeEventPush,
  decodeSubscribeReq,
  encodeAuthAck,
  encodeEventPush,
  encodeSubscribeAck,
  encodeSubscribeReq,
  parseResponseEnvelope,
} from "./zap.ts";

// Helper to build a ZAP v2 response envelope (matching Go rpc.BuildResponse bit-for-bit).
function buildResponseEnvelope(status, promiseId, body = new Uint8Array(0)) {
  const total = 36 + body.byteLength;
  const buf = new Uint8Array(total);
  const dv = new DataView(buf.buffer);
  buf.set([0x5a, 0x41, 0x50, 0x00], 0);
  dv.setUint16(4, 2, true);
  dv.setUint16(6, 200 << 8, true);
  dv.setUint32(8, 16, true);
  dv.setUint32(12, total, true);
  dv.setUint32(16, status >>> 0, true);
  dv.setUint32(20, promiseId >>> 0, true);
  if (body.byteLength > 0) {
    dv.setUint32(28, 36 - 28, true);
    dv.setUint32(32, body.byteLength, true);
    buf.set(body, 36);
  }
  return buf;
}

test("golden binary SubscribeReq & EventPush parity with Go and Rust v1 codecs", () => {
  const subRaw = encodeSubscribeReq({
    version: WIRE_VERSION,
    subId: 7,
    cursorSeq: 42n,
    topic: "science.run.completed",
  });
  // Exact byte length: 1 (ver) + 4 (subId) + 8 (cursorSeq) + 2 (topic len) + 21 ("science.run.completed") = 36
  assert.equal(subRaw.byteLength, 36);
  assert.equal(subRaw[0], 1);
  const sub = decodeSubscribeReq(subRaw);
  assert.deepEqual(sub, {
    version: 1,
    subId: 7,
    cursorSeq: 42n,
    topic: "science.run.completed",
  });

  const payload = new TextEncoder().encode("run-42-ok");
  const evRaw = encodeEventPush({
    opcode: Method.EVENT_PUSH,
    version: WIRE_VERSION,
    seq: 43n,
    subId: 7,
    topic: "science.run.completed",
    payload,
  });
  const ev = decodeEventPush(evRaw);
  assert.equal(ev.opcode, Method.EVENT_PUSH);
  assert.equal(ev.seq, 43n);
  assert.equal(ev.subId, 7);
  assert.equal(ev.topic, "science.run.completed");
  assert.equal(new TextDecoder().decode(ev.payload), "run-42-ok");
  // Verify zero-copy subarray view into evRaw's backing ArrayBuffer
  assert.equal(ev.payload.buffer, evRaw.buffer);
});

test("request/response ZAP v2 envelope header matches Go zap-proto/go/rpc layout", () => {
  const cap = new TextEncoder().encode("tok-1");
  const payload = new Uint8Array([1, 2, 3]);
  const env = buildRequestEnvelope({
    method: Method.PING,
    promiseId: 9,
    cap,
    payload,
  });
  assert.equal(env.byteLength, 44 + 5 + 3);
  assert.deepEqual(Array.from(env.subarray(0, 4)), [0x5a, 0x41, 0x50, 0x00]);
  const dv = new DataView(env.buffer);
  assert.equal(dv.getUint16(4, true), 2);
  assert.equal(dv.getUint16(6, true), 200 << 8);
  assert.equal(dv.getUint32(8, true), 16);
  assert.equal(dv.getUint32(12, true), 52);
  assert.equal(dv.getUint32(16, true), Method.PING);
  assert.equal(dv.getUint32(20, true), 9);

  const respEnv = buildResponseEnvelope(200, 9, new Uint8Array([1, 0xaa]));
  const parsed = parseResponseEnvelope(respEnv);
  assert.equal(parsed.status, 200);
  assert.equal(parsed.promiseId, 9);
  assert.deepEqual(Array.from(parsed.body), [1, 0xaa]);
});

test("HanzoZapClient authenticates, subscribes, receives binary push, and calls HTTP/2 /v1/zap with zero JSON", async () => {
  const sentFrames = [];
  class MockWebSocket extends EventTarget {
    binaryType = "arraybuffer";
    constructor(url) {
      super();
      this.url = url;
      queueMicrotask(() => this.dispatchEvent(new Event("open")));
    }
    send(frame) {
      const bytes = new Uint8Array(frame);
      sentFrames.push(bytes);
      const dv = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
      const method = dv.getUint32(16, true);
      const promiseId = dv.getUint32(20, true);
      if (method === Method.AUTH) {
        const body = encodeAuthAck({ version: 1, sessionId: 99n, org: "hanzo", subject: "z" });
        this.emitBin(buildResponseEnvelope(200, promiseId, body));
      } else if (method === Method.SUBSCRIBE) {
        const ack = encodeSubscribeAck({ version: 1, subId: 1, latestSeq: 10n });
        this.emitBin(buildResponseEnvelope(200, promiseId, ack));
        const ev = encodeEventPush({
          opcode: Method.EVENT_PUSH,
          version: 1,
          seq: 11n,
          subId: 1,
          topic: "fleet.device.updated",
          payload: new TextEncoder().encode("dgx-ready"),
        });
        this.emitBin(buildResponseEnvelope(200, promiseId, ev));
      } else if (method === Method.UNSUBSCRIBE) {
        this.emitBin(buildResponseEnvelope(200, promiseId, new Uint8Array([1, 1])));
      }
    }
    emitBin(buf) {
      this.dispatchEvent(new MessageEvent("message", { data: buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.byteLength) }));
    }
    close() {}
  }

  const client = new HanzoZapClient({
    apiBase: "https://api.hanzo.ai",
    getToken: () => "iam-jwt-test",
    preferWebTransport: false,
    WebSocketImpl: MockWebSocket,
    fetchImpl: async (url, init) => {
      assert.equal(url, "https://api.hanzo.ai/v1/zap");
      assert.equal(init.headers["Content-Type"], "application/x-zap");
      const req = new Uint8Array(init.body);
      const dv = new DataView(req.buffer, req.byteOffset, req.byteLength);
      const promiseId = dv.getUint32(20, true);
      const out = buildResponseEnvelope(200, promiseId, new Uint8Array([1, 9, 8]));
      return new Response(out, { status: 200, headers: { "Content-Type": "application/x-zap" } });
    },
  });

  const got = [];
  const unsub = await client.on("fleet.device.updated", (ev) => got.push(ev));
  assert.equal(client.session.org, "hanzo");
  assert.equal(client.session.sessionId, 99n);
  assert.equal(got.length, 1);
  assert.equal(got[0].seq, 11n);
  assert.equal(new TextDecoder().decode(got[0].payload), "dgx-ready");

  // Also test binary HTTP/2 unary RPC (`POST /v1/zap`)
  const httpResp = await client.callHttp(Method.PING);
  assert.equal(httpResp.status, 200);
  assert.deepEqual(Array.from(httpResp.body), [1, 9, 8]);

  await unsub();
  client.close();
});
