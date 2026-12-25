# Cloud subscriptions

The host installs one topic registry in `Deps.Streams` before plugin mount. A
publisher registers a named projection when enabled. Subscribe to the app's
existing hub or `sdk/bus`. Do not create a second connection to the broker.
A user-supplied topic is never a broker subject. Only the publisher knows how
to authorize a reader and redact, filter and resume a stream.

## Routes

- POST `/v1/zap` with Content-Type `application/zap`. Send one raw ZAP v2
  router request. Read u32 little-endian length followed by that many bytes
  of ZAP v2 router response, repeated. The length excludes its own four bytes.
  A response can cross any number of HTTP chunks.
- GET `/v1/ws` upgrades to WebSocket. One ZAP envelope per binary message.
  Multiplex by promise and subscription ID. WebTransport on the existing
  configured QUIC listener uses `/v1/zap` and the QUIC library's length framing.
- GET `/v1/sse?topic=leaderboard.feed` is the text adapter. JSON is produced
  only at this boundary. A durable projection may set an event ID and honor
  Last-Event-ID. A snapshot projection sends sequence zero and no SSE ID.

## Wire v1

All integers are little-endian. Use a unique nonzero promise per in-flight
call. Target and capability are empty for the public projection. Status 200
with an empty body means ready or heartbeat. Status 204 ends the stream.
A 409 response to a stale cursor means refresh the snapshot. A 501 marks
an unsupported method. A permission failure must not trigger a downgrade.

| Method | Payload |
| --- | --- |
| 2 Ping | Empty |
| 0x10 Subscribe | version u8=1, subscription ID u32, cursor u64, topic byte count u16, UTF-8 topic |
| 0x11 Unsubscribe | version u8=1, subscription ID u32 |
| 0x13 Event push | response body starts with opcode u32, version u8=1, sequence u64, subscription ID u32, topic byte count u16, topic, data byte count u32, data |

The leaderboard data is the display ID u64 and four strings (kind, at,
handle, detail) each prefixed with a u32 byte count. Request cursor zero.
The masked last twenty lines are replayed by timestamp before live delivery.
IDs are local to a replica. Reconnect by requesting a fresh window.
No raw admin event is available through this topic.

## Migration

Keep existing API-specific routes available while clients migrate.
The HTTP and WebSocket adapters are mounted inside the host middleware.
The direct QUIC listener only allows public subscriptions without identity.
Worker attach and receipt methods require the separate Factory worker handlers.
Do not switch those workers solely on the basis of a successful upgrade.

Deploy binary-capable pulse consumers together with the upgraded Cloud SDK
before retiring old producers. Pulse delivery remains best effort. Durable
work and receipts still require a separate commit acknowledgment.
