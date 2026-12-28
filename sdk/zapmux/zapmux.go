// Copyright © 2026 Hanzo AI. MIT License.

// Package zapmux implements Hanzo's single shared binary ZAP engine exposed
// through three explicit production transport adapters:
//
//   - /v1/zap  : Primary native binary ZAP — HTTP/2 (`POST`, `application/x-zap`)
//                and ML-KEM-1024 QUIC WebTransport (`https://zap.hanzo.ai/v1/zap`)
//   - /v1/ws   : Full-duplex TCP fallback — binary WebSocket (`permessage-deflate`
//                disabled; raw binary ZAP envelopes, zero JSON)
//   - /v1/sse  : External compatibility & simple unidirectional subscriptions —
//                HTTP/2 Server-Sent Events (`text/event-stream`) with `Last-Event-ID`
//                durable sequence-cursor replay backed by the same event bus
//
// One shared ZAP dispatcher, one IAM/ACL/metering boundary, one schema registry,
// and one multi-replica HA durable event bus (`seq: uint64`) across all Cloud services:
//
//   - 0x0001        MethodAuth        (authenticate session once via IAM bearer in Cap)
//   - 0x0002        MethodPing        (binary keepalive -> [u8 ver=1][i64 LE server_ns])
//   - 0x0010        MethodSubscribe   (subscribe to topic from cursor_seq; replays missed events)
//   - 0x0011        MethodUnsubscribe (cancel subscription by sub_id)
//   - 0x0012        MethodAck         (explicit client acknowledgment of event/receipt seq)
//   - 0x0013        MethodEventPush   (server -> client binary event push with seq + sub_id)
//   - 0x0200..02FF  network           (community compute attach/state/submit/task+settle push)
//   - 0x0300..03FF  workflow          (fleet GPU worker attach/ready/wake push)
//
// ZERO encoding/json on the wire: all payloads are compact little-endian binary
// structs (`WireVersion = 1`).
package zapmux

import (
	"context"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
	"zap-proto.io/go/transport/quic"
	"zap-proto.io/zip"
	"zap-proto.io/zip/wsx"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
)

const (
	// Path is the primary native binary ZAP endpoint (HTTP/2 POST + QUIC WebTransport).
	Path = "/v1/zap"

	// WSPath is the explicit binary ZAP WebSocket full-duplex TCP fallback endpoint.
	WSPath = "/v1/ws"

	// SSEPath is the explicit HTTP/2 Server-Sent Events external compatibility endpoint.
	SSEPath = "/v1/sse"

	// GraphQLPath is the host-wide native GraphQL endpoint projected off the same surface.
	GraphQLPath = "/v1/graphql"

	// MCPPath is the host-wide native MCP endpoint projected off the same surface.
	MCPPath = "/v1/mcp"

	// ContentType is the binary ZAP HTTP/2 streaming media type.
	ContentType = "application/x-zap"

	// TicketHeader carries a stateless "ZPT1" session resumption ticket on HTTP/2,
	// WebSocket upgrade, SSE, and QUIC WebTransport CONNECT requests.
	TicketHeader = "X-Zap-Ticket"

	WireVersion byte = 1

	// Core multiplexed session & shared event bus methods (0x0001..0x00FF).
	MethodAuth        uint32 = 0x0001
	MethodPing        uint32 = 0x0002
	MethodTicket      uint32 = 0x0003
	MethodSubscribe   uint32 = 0x0010
	MethodUnsubscribe uint32 = 0x0011
	MethodAck         uint32 = 0x0012
	MethodEventPush   uint32 = 0x0013
	MethodGraphQL     uint32 = 0x0020
	MethodMCP         uint32 = 0x0021

	maxFrameBytes = 16 << 20
	pingInterval  = 30 * time.Second
	idleTimeout   = 90 * time.Second
	writeTimeout  = 10 * time.Second
	defaultLogCap = 4096
)

// Verifier validates an IAM bearer token from the first ZAP frame's Cap.
type Verifier interface {
	Validate(raw string) (cloud.VerifiedIdentity, error)
}

// PushFunc writes one raw ZAP RPC response/push envelope back to the client.
type PushFunc func(promiseID, status uint32, body []byte) error

// Session holds the validated identity and per-connection state shared across
// every service multiplexed on one `/v1/zap` connection.
type Session struct {
	ID         uint64
	Who        cloud.VerifiedIdentity
	Org        string
	Subject    string
	Bearer     string
	PublicOnly bool
	Push       PushFunc

	mu     sync.Mutex
	values map[string]any
	clean  []func()
}

// Set stores per-session service state (e.g. attached peer handle).
func (s *Session) Set(key string, val any) {
	s.mu.Lock()
	if s.values == nil {
		s.values = make(map[string]any)
	}
	s.values[key] = val
	s.mu.Unlock()
}

// Get retrieves per-session service state.
func (s *Session) Get(key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		return nil, false
	}
	v, ok := s.values[key]
	return v, ok
}

// OnClose registers a cleanup hook invoked when the session closes.
func (s *Session) OnClose(fn func()) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.clean = append(s.clean, fn)
	s.mu.Unlock()
}

func (s *Session) closeHooks() {
	s.mu.Lock()
	hooks := s.clean
	s.clean = nil
	s.mu.Unlock()
	for i := len(hooks) - 1; i >= 0; i-- {
		hooks[i]()
	}
}

// Handler serves one ZAP RPC method on a validated Session.
// Returning (respBody, status, err): if status != 0, zapmux writes the response
// envelope with call.PromiseID; if status == 0, the handler already pushed its reply.
type Handler func(ctx context.Context, sess *Session, call rpc.Call) (body []byte, status uint32, err error)

// DirectHandler serves a named surface/GraphQL operation directly in-process
// over the singular ZAP engine without fasthttp or JSON relay overhead.
type DirectHandler func(ctx context.Context, kind string, args map[string]any, headers http.Header) (any, error)

// Broadcaster optionally fans out published events across Cloud replicas
// (e.g., via KV pubsub / NATS / Quasar ZAP). Process-local subscribers always
// receive events directly; setting a Broadcaster enables HA cross-replica delivery.
type Broadcaster interface {
	Broadcast(org, topic string, seq uint64, payload []byte)
}

// Event is one immutable binary ZAP event stored in the tenant-isolated replay log.
type Event struct {
	Seq     uint64
	Org     string
	Topic   string
	Payload []byte
}

type subEntry struct {
	id      uint32
	promise uint32
	org     string
	topic   string
	sess    *Session
}

// Mux is the single canonical `/v1/zap` dispatcher, durable replay event bus,
// and transport adapter (WebTransport QUIC + Binary WS + Binary HTTP/2 streaming).
type Mux struct {
	mu       sync.RWMutex
	handlers map[uint32]Handler
	ranges   []methodRange
	direct   map[string]DirectHandler

	verifier   Verifier
	valOnce    sync.Once
	ticketAEAD cipher.AEAD

	nextSess atomic.Uint64

	// Tenant-isolated durable monotonic event log + live subscriptions.
	evMu        sync.RWMutex
	seq         uint64
	logCap      int
	logs        map[string][]Event            // org -> bounded ring ordered by Seq
	subs        map[string]map[*subEntry]bool // org+"\x00"+topic -> subscribers
	broadcaster Broadcaster
	kv          ValueStore
	kvWriteMu   sync.Mutex
	kvLatestSeq map[string]uint64
}

type methodRange struct {
	min, max uint32
	fn       Handler
}

var defaultMux = New()

// Default returns the process-wide `/v1/zap` multiplexer.
func Default() *Mux { return defaultMux }

// New constructs an isolated Mux (used by Default and unit tests).
func New() *Mux {
	return &Mux{
		handlers: make(map[uint32]Handler),
		direct:   make(map[string]DirectHandler),
		logCap:   defaultLogCap,
		logs:     make(map[string][]Event),
		subs:     make(map[string]map[*subEntry]bool),
	}
}

// SetVerifier overrides the IAM token validator (primarily for tests).
func (m *Mux) SetVerifier(v Verifier) {
	m.mu.Lock()
	m.verifier = v
	m.mu.Unlock()
}

// SetBroadcaster installs a cross-replica fanout hook for HA multi-pod delivery.
func (m *Mux) SetBroadcaster(b Broadcaster) {
	m.evMu.Lock()
	m.broadcaster = b
	m.evMu.Unlock()
}

func (m *Mux) activeVerifier() Verifier {
	m.mu.RLock()
	v := m.verifier
	m.mu.RUnlock()
	if v != nil {
		return v
	}
	m.valOnce.Do(func() {
		m.mu.Lock()
		if m.verifier == nil {
			m.verifier = cloud.NewTokenValidator(cloud.DiscoveryURL(), nil)
		}
		m.mu.Unlock()
	})
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.verifier
}

// Handle registers an exact ZAP method ID handler.
func (m *Mux) Handle(method uint32, fn Handler) {
	m.mu.Lock()
	m.handlers[method] = fn
	m.mu.Unlock()
}

// HandleRange registers a handler for an inclusive method ID range [min, max].
func (m *Mux) HandleRange(min, max uint32, fn Handler) {
	m.mu.Lock()
	m.ranges = append(m.ranges, methodRange{min: min, max: max, fn: fn})
	m.mu.Unlock()
}

// HandleDirect registers an in-process surface/GraphQL operation directly on
// the ZAP mux so host resolvers (e.g. client/graph.go) invoke it natively
// without allocating a fasthttp request or round-tripping JSON.
func (m *Mux) HandleDirect(opName string, fn DirectHandler) {
	if opName == "" {
		return
	}
	m.mu.Lock()
	if m.direct == nil {
		m.direct = make(map[string]DirectHandler)
	}
	if fn == nil {
		delete(m.direct, opName)
	} else {
		m.direct[opName] = fn
	}
	m.mu.Unlock()
}

// DispatchDirect runs a registered direct operation if one exists for opName.
// Returns (result, true, err) when handled directly; (nil, false, nil) otherwise.
func (m *Mux) DispatchDirect(ctx context.Context, kind, opName string, args map[string]any, headers http.Header) (any, bool, error) {
	m.mu.RLock()
	fn := m.direct[opName]
	m.mu.RUnlock()
	if fn == nil {
		return nil, false, nil
	}
	res, err := fn(ctx, kind, args, headers)
	return res, true, err
}

// Invoke dispatches one binary ZAP RPC call directly in-process with zero
// envelope framing, zero fasthttp, and zero JSON overhead.
func (m *Mux) Invoke(ctx context.Context, sess *Session, call rpc.Call) ([]byte, uint32, error) {
	h := m.lookup(call.Method)
	if h == nil {
		return nil, http.StatusNotFound, errors.New("unknown ZAP method")
	}
	return h(ctx, sess, call)
}

func (m *Mux) lookup(method uint32) Handler {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if fn, ok := m.handlers[method]; ok {
		return fn
	}
	for _, r := range m.ranges {
		if method >= r.min && method <= r.max {
			return r.fn
		}
	}
	return nil
}

// ---- Shared Event Bus + Durable Cursor Replay (Zero JSON) ----

func subKey(org, topic string) string { return org + "\x00" + topic }

// Publish appends a binary event to org's durable replay log, assigns a
// monotonic sequence number, pushes instantaneously to all matching live
// subscribers, and forwards to any configured cross-replica Broadcaster.
func (m *Mux) Publish(org, topic string, payload []byte) uint64 {
	if org == "" || topic == "" {
		return 0
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)

	m.evMu.Lock()
	m.seq++
	seq := m.seq
	ev := Event{Seq: seq, Org: org, Topic: topic, Payload: cp}
	ring := append(m.logs[org], ev)
	if len(ring) > m.logCap {
		ring = ring[len(ring)-m.logCap:]
	}
	m.logs[org] = ring

	var targets []*subEntry
	if len(m.subs) > 0 {
		keys := [2]string{subKey(org, topic), subKey(org, "*")}
		for _, k := range keys {
			for s := range m.subs[k] {
				targets = append(targets, s)
			}
		}
	}
	bc := m.broadcaster
	kv := m.kv
	var snap []Event
	if kv != nil {
		start := 0
		if len(ring) > kvRingMaxEvents {
			start = len(ring) - kvRingMaxEvents
		}
		snap = append([]Event(nil), ring[start:]...)
	}
	m.evMu.Unlock()

	for _, s := range targets {
		frame := EncodeEventPushBin(seq, s.id, topic, cp)
		_ = s.sess.Push(s.promise, http.StatusOK, frame)
	}
	if bc != nil {
		bc.Broadcast(org, topic, seq, cp)
	}
	if kv != nil {
		m.persistRingAsync(kv, org, seq, snap)
	}
	return seq
}

// DeliverReplicaEvent records an event received from a peer Cloud replica in
// the tenant's local replay ring (so cursor replay survives pod failover) and
// delivers it to matching local subscribers without re-broadcasting.
func (m *Mux) DeliverReplicaEvent(org, topic string, seq uint64, payload []byte) {
	if org == "" || topic == "" {
		return
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)

	m.evMu.Lock()
	if seq > m.seq {
		m.seq = seq
	}
	ring := m.logs[org]
	dup := false
	for i := len(ring) - 1; i >= 0; i-- {
		if ring[i].Seq == seq && ring[i].Topic == topic {
			dup = true
			break
		}
		if ring[i].Seq < seq {
			break
		}
	}
	if !dup {
		ring = append(ring, Event{Seq: seq, Org: org, Topic: topic, Payload: cp})
		if len(ring) > m.logCap {
			ring = ring[len(ring)-m.logCap:]
		}
		m.logs[org] = ring
	}

	var targets []*subEntry
	if len(m.subs) > 0 {
		keys := [2]string{subKey(org, topic), subKey(org, "*")}
		for _, k := range keys {
			for s := range m.subs[k] {
				targets = append(targets, s)
			}
		}
	}
	m.evMu.Unlock()
	for _, s := range targets {
		frame := EncodeEventPushBin(seq, s.id, topic, cp)
		_ = s.sess.Push(s.promise, http.StatusOK, frame)
	}
}

func (m *Mux) subscribe(sess *Session, subID, promise uint32, topic string, cursorSeq uint64) (replayed []Event, latestSeq uint64) {
	return m.subscribeOrg(sess, sess.Org, subID, promise, topic, cursorSeq)
}

func (m *Mux) subscribeOrg(sess *Session, org string, subID, promise uint32, topic string, cursorSeq uint64) (replayed []Event, latestSeq uint64) {
	entry := &subEntry{
		id:      subID,
		promise: promise,
		org:     org,
		topic:   topic,
		sess:    sess,
	}
	k := subKey(org, topic)
	// Hydrate cold-pod replay ring from shared KV (KV_URL) before serving cursor replay.
	if cursorSeq > 0 {
		m.evMu.RLock()
		kv := m.kv
		ring := m.logs[org]
		needsHydrate := kv != nil && (len(ring) == 0 || ring[0].Seq > cursorSeq+1)
		m.evMu.RUnlock()
		if needsHydrate {
			m.hydrateFromKV(kv, org)
		}
	}

	m.evMu.Lock()
	latestSeq = m.seq
	set := m.subs[k]
	if set == nil {
		set = make(map[*subEntry]bool)
		m.subs[k] = set
	}
	set[entry] = true
	if cursorSeq > 0 {
		for _, ev := range m.logs[org] {
			if ev.Seq > cursorSeq && (topic == "*" || ev.Topic == topic) {
				replayed = append(replayed, ev)
			}
		}
	}
	m.evMu.Unlock()

	sess.OnClose(func() {
		m.unsubscribe(org, topic, entry)
	})
	return replayed, latestSeq
}

func (m *Mux) unsubscribe(org, topic string, target *subEntry) {
	k := subKey(org, topic)
	m.evMu.Lock()
	if set := m.subs[k]; set != nil {
		delete(set, target)
		if len(set) == 0 {
			delete(m.subs, k)
		}
	}
	m.evMu.Unlock()
}

func (m *Mux) unsubscribeByID(sess *Session, subID uint32) bool {
	m.evMu.Lock()
	defer m.evMu.Unlock()
	removed := false
	for k, set := range m.subs {
		for e := range set {
			if e.sess == sess && e.id == subID {
				delete(set, e)
				removed = true
			}
		}
		if len(set) == 0 {
			delete(m.subs, k)
		}
	}
	return removed
}

// ---- Zero-JSON Binary Wire Codecs for Core Bus (v1, Little-Endian) ----

var (
	errBadFrame = errors.New("zapmux: malformed binary frame")
	ackOK       = []byte{WireVersion, 1}
	ackFalse    = []byte{WireVersion, 0}
)

// EncodeSubscribeBin encodes MethodSubscribe: [u8 ver=1][u32 LE sub_id][u64 LE cursor_seq][u16 LE topic_len][topic].
func EncodeSubscribeBin(subID uint32, cursorSeq uint64, topic string) []byte {
	n := len(topic)
	if n > 0xFFFF {
		n = 0xFFFF
	}
	out := make([]byte, 1+4+8+2+n)
	out[0] = WireVersion
	binary.LittleEndian.PutUint32(out[1:5], subID)
	binary.LittleEndian.PutUint64(out[5:13], cursorSeq)
	binary.LittleEndian.PutUint16(out[13:15], uint16(n))
	copy(out[15:], topic[:n])
	return out
}

// DecodeSubscribeBin decodes MethodSubscribe with zero intermediate allocations.
func DecodeSubscribeBin(raw []byte) (subID uint32, cursorSeq uint64, topic string, err error) {
	if len(raw) < 15 || raw[0] != WireVersion {
		return 0, 0, "", errBadFrame
	}
	subID = binary.LittleEndian.Uint32(raw[1:5])
	cursorSeq = binary.LittleEndian.Uint64(raw[5:13])
	n := int(binary.LittleEndian.Uint16(raw[13:15]))
	if 15+n > len(raw) {
		return 0, 0, "", errBadFrame
	}
	return subID, cursorSeq, string(raw[15 : 15+n]), nil
}

// EncodeEventPushBin encodes MethodEventPush:
// [u32 LE 0x0013][u8 ver=1][u64 LE seq][u32 LE sub_id][u16 LE topic_len][topic][u32 LE payload_len][payload].
func EncodeEventPushBin(seq uint64, subID uint32, topic string, payload []byte) []byte {
	tn := len(topic)
	if tn > 0xFFFF {
		tn = 0xFFFF
	}
	out := make([]byte, 4+1+8+4+2+tn+4+len(payload))
	binary.LittleEndian.PutUint32(out[0:4], MethodEventPush)
	out[4] = WireVersion
	binary.LittleEndian.PutUint64(out[5:13], seq)
	binary.LittleEndian.PutUint32(out[13:17], subID)
	binary.LittleEndian.PutUint16(out[17:19], uint16(tn))
	copy(out[19:19+tn], topic[:tn])
	off := 19 + tn
	binary.LittleEndian.PutUint32(out[off:off+4], uint32(len(payload)))
	copy(out[off+4:], payload)
	return out
}

// DecodeEventPushBin decodes MethodEventPush (after stripping the 4-byte opcode)
// returning a zero-copy slice view into payload.
func DecodeEventPushBin(raw []byte) (seq uint64, subID uint32, topic string, payload []byte, err error) {
	if len(raw) < 19 || raw[0] != WireVersion {
		return 0, 0, "", nil, errBadFrame
	}
	seq = binary.LittleEndian.Uint64(raw[1:9])
	subID = binary.LittleEndian.Uint32(raw[9:13])
	tn := int(binary.LittleEndian.Uint16(raw[13:15]))
	if 15+tn+4 > len(raw) {
		return 0, 0, "", nil, errBadFrame
	}
	topic = string(raw[15 : 15+tn])
	off := 15 + tn
	pn := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	if off+4+pn > len(raw) {
		return 0, 0, "", nil, errBadFrame
	}
	return seq, subID, topic, raw[off+4 : off+4+pn], nil
}

// EncodeAuthAckBin encodes MethodAuth ack: [u8 ver=1][u64 LE session_id][u16 LE org_len][org][u16 LE sub_len][subject].
func EncodeAuthAckBin(sessID uint64, org, subject string) []byte {
	on, sn := len(org), len(subject)
	out := make([]byte, 1+8+2+on+2+sn)
	out[0] = WireVersion
	binary.LittleEndian.PutUint64(out[1:9], sessID)
	binary.LittleEndian.PutUint16(out[9:11], uint16(on))
	copy(out[11:11+on], org)
	off := 11 + on
	binary.LittleEndian.PutUint16(out[off:off+2], uint16(sn))
	copy(out[off+2:], subject)
	return out
}

// ---- Unified Envelope Dispatch (Shared Across WS, HTTP/2 Streaming, WebTransport) ----

// extractAuthCap extracts a ZAP authentication capability (IAM bearer or
// stateless "ZPT1" session ticket) from HTTP transport headers.
// X-Zap-Ticket takes precedence over Authorization: Bearer when both are set.
func extractAuthCap(authHeader, ticketHeader string) []byte {
	if t := strings.TrimSpace(ticketHeader); t != "" {
		return []byte(t)
	}
	authHeader = strings.TrimSpace(authHeader)
	if len(authHeader) >= 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
		if b := strings.TrimSpace(authHeader[7:]); b != "" {
			return []byte(b)
		}
	}
	return nil
}

func (m *Mux) authenticate(capBytes []byte, pushFn PushFunc) (*Session, uint32, []byte) {
	if len(capBytes) == 0 {
		return nil, http.StatusUnauthorized, []byte("IAM bearer required in cap")
	}
	// Fast path (~400 ns): stateless cross-pod AES-256-GCM ZAP session resumption ticket
	// (accepts raw binary "ZPT1..." frames and HTTP-header-safe base64url/"ZPT1.<b64>").
	if IsTicket(capBytes) {
		who, sessID, ok := m.VerifyTicket(capBytes)
		if !ok {
			return nil, http.StatusUnauthorized, []byte("invalid or expired ZAP session ticket")
		}
		if sessID == 0 {
			sessID = m.nextSess.Add(1)
		}
		return &Session{
			ID:      sessID,
			Who:     who,
			Org:     who.Home(),
			Subject: who.User,
			Push:    pushFn,
		}, http.StatusOK, nil
	}
	who, err := m.activeVerifier().Validate(string(capBytes))
	org := strings.TrimSpace(who.Home())
	if err != nil || who.Subject == "" || org == "" {
		return nil, http.StatusUnauthorized, []byte("invalid IAM bearer")
	}
	if who.Kind == principal.App {
		return nil, http.StatusForbidden, []byte("application tokens cannot open user ZAP sessions")
	}
	sess := &Session{
		ID:      m.nextSess.Add(1),
		Who:     who,
		Org:     org,
		Subject: who.User,
		Bearer:  string(capBytes),
		Push:    pushFn,
	}
	return sess, http.StatusOK, nil
}

func (m *Mux) dispatch(ctx context.Context, sess **Session, call rpc.Call, pushFn PushFunc) (resp []byte, closeAfter bool) {
	if *sess == nil {
		if len(call.Cap) == 0 && call.Method == MethodSubscribe {
			if _, _, topic, derr := DecodeSubscribeBin(call.Payload); derr == nil {
				if pubOrg, _, isPub, ok := parseZooSubject(topic); ok && isPub {
					if pubOrg == "" {
						pubOrg = defaultZooPublicOrg()
					}
					*sess = &Session{
						ID:         m.nextSess.Add(1),
						Org:        pubOrg,
						Subject:    "public",
						PublicOnly: true,
						Push:       pushFn,
					}
				}
			}
		}
		if *sess == nil {
			s, code, msg := m.authenticate(call.Cap, pushFn)
			if code != http.StatusOK {
				return rpc.BuildResponse(code, call.PromiseID, msg), true
			}
			*sess = s
			if call.Method == MethodAuth {
				return rpc.BuildResponse(http.StatusOK, call.PromiseID, EncodeAuthAckBin(s.ID, s.Org, s.Subject)), false
			}
			// Allow single-roundtrip implicit auth on first service RPC (e.g. MethodNetAttach / MethodWfAttach).
		}
	}

	s := *sess
	switch call.Method {
	case MethodAuth:
		if s.PublicOnly {
			return rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("public ZAP session is read-only")), false
		}
		return rpc.BuildResponse(http.StatusOK, call.PromiseID, EncodeAuthAckBin(s.ID, s.Org, s.Subject)), false

	case MethodPing:
		var ack [9]byte
		ack[0] = WireVersion
		binary.LittleEndian.PutUint64(ack[1:9], uint64(time.Now().UTC().UnixNano()))
		return rpc.BuildResponse(http.StatusOK, call.PromiseID, ack[:]), false

	case MethodTicket:
		if s.PublicOnly {
			return rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("public ZAP session is read-only")), false
		}
		ticket, err := m.IssueTicket(s, DefaultTicketTTL)
		if err != nil {
			return rpc.BuildResponse(http.StatusInternalServerError, call.PromiseID, []byte("ticket issue failed")), false
		}
		return rpc.BuildResponse(http.StatusOK, call.PromiseID, ticket), false

	case MethodSubscribe:
		subID, cursorSeq, topic, err := DecodeSubscribeBin(call.Payload)
		if err != nil || topic == "" {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte("invalid subscribe frame")), false
		}
		targetOrg, targetTopic, code, msg := resolveSubscribeTarget(s, topic)
		if code != http.StatusOK {
			return rpc.BuildResponse(code, call.PromiseID, []byte(msg)), false
		}
		replayed, latestSeq := m.subscribeOrg(s, targetOrg, subID, call.PromiseID, targetTopic, cursorSeq)
		ack := make([]byte, 13)
		ack[0] = WireVersion
		binary.LittleEndian.PutUint32(ack[1:5], subID)
		binary.LittleEndian.PutUint64(ack[5:13], latestSeq)
		if err := pushFn(call.PromiseID, http.StatusOK, ack); err != nil {
			return nil, true
		}
		for _, ev := range replayed {
			if err := pushFn(call.PromiseID, http.StatusOK, EncodeEventPushBin(ev.Seq, subID, ev.Topic, ev.Payload)); err != nil {
				return nil, true
			}
		}
		return nil, false

	case MethodUnsubscribe:
		if len(call.Payload) < 5 || call.Payload[0] != WireVersion {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte("invalid unsubscribe frame")), false
		}
		subID := binary.LittleEndian.Uint32(call.Payload[1:5])
		if m.unsubscribeByID(s, subID) {
			return rpc.BuildResponse(http.StatusOK, call.PromiseID, ackOK), false
		}
		return rpc.BuildResponse(http.StatusOK, call.PromiseID, ackFalse), false

	case MethodAck:
		if len(call.Payload) < 9 || call.Payload[0] != WireVersion {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte("invalid ack frame")), false
		}
		return rpc.BuildResponse(http.StatusOK, call.PromiseID, ackOK), false
	}

	if s.PublicOnly {
		return rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("public ZAP session is read-only")), false
	}

	h := m.lookup(call.Method)
	if h == nil {
		return rpc.BuildResponse(http.StatusNotFound, call.PromiseID, []byte("unknown ZAP method")), false
	}
	body, status, err := h(ctx, s, call)
	if err != nil {
		if status == 0 {
			status = http.StatusBadRequest
		}
		return rpc.BuildResponse(status, call.PromiseID, []byte(err.Error())), false
	}
	if status != 0 {
		return rpc.BuildResponse(status, call.PromiseID, body), false
	}
	return nil, false
}

// ---- Mounting: One Canonical `/v1/zap` Endpoint Across All Three Transports ----

// Mount binds the three explicit transport adapters onto the single shared ZAP engine:
//   - POST /v1/zap  (primary binary HTTP/2 RPC & streaming; QUIC WebTransport mounts /v1/zap on UDP/443)
//   - GET  /v1/ws   (the one binary WebSocket full-duplex fallback, compression disabled)
//   - GET  /v1/sse  (the one HTTP/2 SSE external compatibility stream with Last-Event-ID replay)
func (m *Mux) Mount(app *zip.App) {
	if app == nil {
		return
	}
	app.Raw(http.MethodPost, Path, m.handleHTTPBinary)
	app.Raw(http.MethodGet, WSPath, m.handleWS)
	app.Raw(http.MethodGet, SSEPath, m.handleSSE)
}

// WebTransportHandler returns a transport.Dispatch factory for mounting `/v1/zap`
// on a ML-KEM-1024 QUIC WebTransport listener (`https://zap.hanzo.ai/v1/zap`).
// Supports authentication via first-frame Cap OR HTTP/3 CONNECT headers
// (`Authorization: Bearer <token|ticket>` or `X-Zap-Ticket: <ticket>`).
func (m *Mux) WebTransportHandler() func(*http.Request, *quic.Session) transport.Dispatch {
	return func(r *http.Request, sess *quic.Session) transport.Dispatch {
		headerCap := extractAuthCap(r.Header.Get("Authorization"), r.Header.Get(TicketHeader))
		r.Header.Del("Origin")
		var (
			mu    sync.Mutex
			state *Session
		)
		go func() {
			<-sess.Done()
			mu.Lock()
			s := state
			mu.Unlock()
			if s != nil {
				s.closeHooks()
			}
		}()
		return func(env []byte) ([]byte, error) {
			call, err := rpc.ParseRequest(env)
			if err != nil {
				return rpc.BuildResponse(http.StatusBadRequest, 0, []byte("invalid ZAP request")), nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			mu.Lock()
			defer mu.Unlock()
			if state == nil && len(call.Cap) == 0 && len(headerCap) > 0 {
				call.Cap = headerCap
			}
			resp, _ := m.dispatch(ctx, &state, call, sess.Push)
			return resp, nil
		}
	}
}

// handleWS serves `GET /v1/ws` over binary WebSocket (permessage-deflate disabled).
// Accepts IAM bearer or stateless "ZPT1" tickets via first-frame Cap OR upgrade
// headers (`Authorization: Bearer <token|ticket>` or `X-Zap-Ticket: <ticket>`).
func (m *Mux) handleWS(c *zip.Ctx) error {
	hdr := &c.Fiber().Request().Header
	headerCap := extractAuthCap(string(hdr.Peek("Authorization")), string(hdr.Peek(TicketHeader)))
	return wsx.Upgrade(func(conn *wsx.Conn) error {
		m.runWSSession(conn, headerCap)
		return nil
	}, wsx.Config{
		CheckOrigin:       func(*fasthttp.RequestCtx) bool { return true },
		EnableCompression: false,
	})(c)
}

func (m *Mux) runWSSession(conn *wsx.Conn, headerCap []byte) {
	done := make(chan struct{})
	defer close(done)

	var wmu sync.Mutex
	writeBin := func(payload []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		return conn.WriteMessage(wsx.BinaryMessage, payload)
	}
	pushFn := func(promiseID, status uint32, body []byte) error {
		return writeBin(rpc.BuildResponse(status, promiseID, body))
	}

	conn.SetReadLimit(maxFrameBytes)
	_ = conn.SetReadDeadline(time.Now().Add(idleTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(idleTimeout))
	})

	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				wmu.Lock()
				err := conn.WriteControl(wsx.PingMessage, nil, time.Now().Add(writeTimeout))
				wmu.Unlock()
				if err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	var sess *Session
	defer func() {
		if sess != nil {
			sess.closeHooks()
		}
	}()

	for {
		typ, env, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(idleTimeout))
		if typ != wsx.BinaryMessage || len(env) == 0 {
			continue
		}
		call, err := rpc.ParseRequest(env)
		if err != nil {
			_ = pushFn(0, http.StatusBadRequest, []byte("invalid ZAP request envelope"))
			continue
		}
		if sess == nil && len(call.Cap) == 0 && len(headerCap) > 0 {
			call.Cap = headerCap
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		resp, closeAfter := m.dispatch(ctx, &sess, call, pushFn)
		cancel()
		if len(resp) > 0 {
			if err := writeBin(resp); err != nil {
				return
			}
		}
		if closeAfter {
			return
		}
	}
}

// handleHTTPBinary serves `POST /v1/zap`: raw binary ZAP RPC over HTTP/2.
// Accepts either a single raw ZAP RPC request envelope (returns single raw ZAP
// response envelope) OR a length-prefixed `[u32 LE len][envelope]...` batch
// returning length-prefixed `[u32 LE len][response]...` frames with
// `Content-Type: application/x-zap`. Zero JSON, zero Base64, zero WS upgrade.
func (m *Mux) handleHTTPBinary(c *zip.Ctx) error {
	raw := c.Fiber().Body()
	if len(raw) == 0 || len(raw) > maxFrameBytes {
		return zip.ErrBadRequest("zap: empty or oversized binary body")
	}

	var out []byte
	pushFn := func(promiseID, status uint32, body []byte) error {
		env := rpc.BuildResponse(status, promiseID, body)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(env)))
		out = append(out, env...)
		return nil
	}

	call, err := rpc.ParseRequest(raw)
	if err != nil {
		return zip.ErrBadRequest("zap: invalid binary ZAP request envelope")
	}
	// If Cap is empty, accept X-Zap-Ticket or Authorization: Bearer <token|ticket>.
	if len(call.Cap) == 0 {
		hdr := &c.Fiber().Request().Header
		call.Cap = extractAuthCap(string(hdr.Peek("Authorization")), string(hdr.Peek(TicketHeader)))
	}

	var sess *Session
	defer func() {
		if sess != nil {
			sess.closeHooks()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, _ := m.dispatch(ctx, &sess, call, pushFn)

	c.Fiber().Response().Header.Set("Content-Type", ContentType)
	if len(out) > 0 {
		if len(resp) > 0 {
			out = binary.LittleEndian.AppendUint32(out, uint32(len(resp)))
			out = append(out, resp...)
		}
		return c.Fiber().Status(http.StatusOK).Send(out)
	}
	return c.Fiber().Status(http.StatusOK).Send(resp)
}
