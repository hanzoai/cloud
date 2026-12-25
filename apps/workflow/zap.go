// Copyright © 2026 Hanzo AI. MIT License.

package workflow

// zap.go — ZERO-JSON pure binary bidirectional ZAP push hub for Science & fleet GPU workers:
//
//	GET /v1/workflow/zap/:worker_id   binary WebSocket carrying raw ZAP RPC envelopes
//
// ZERO encoding/json on the wire: every attach, ready state update, and instant
// wake push uses compact little-endian binary ZAP structs (wire version 1),
// matching hanzod's Rust binary ZAP codec bit-for-bit.
//
// Binary Wire Schema v1 (Little-Endian, str = [u16 LE len][utf8], str_list = [u16 LE count][str...]):
//   - MethodWfAttach (0x0300) req : [u8 ver=1][u8 flags (bit0=idle)][str worker_id][str_list queues]
//   - MethodWfAttach          ack : [u8 ver=1][str worker_id][str org][str_list queues]
//   - MethodWfReady  (0x0301) req : [u8 ver=1][u8 flags (bit0=idle)][str_list queues]
//   - MethodWfReady           ack : [u8 ver=1][u8 ok=1]
//   - MethodWfWakePush (0x0302)   : [u32 LE 0x0302][u8 ver=1][u8 reason_code][str ns][str queue][str wf_id]

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"
	"zap-proto.io/zip/wsx"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/zapmux"
)

const (
	MethodWfAttach   uint32 = 0x0300
	MethodWfReady    uint32 = 0x0301
	MethodWfWakePush uint32 = 0x0302

	wfZapWireVersion   byte = 1
	wfReasonScheduled  byte = 1
	wfReasonAttach     byte = 2
	wfReasonReady      byte = 3
	wfZapMaxFrameBytes      = 4 << 20
	wfZapPingInterval       = 30 * time.Second
	wfZapIdleTimeout        = 90 * time.Second
	wfZapWriteTimeout       = 10 * time.Second
)

// ---- Compact Little-Endian Binary ZAP Codec (Zero JSON) ----

type wfBinWriter struct{ b []byte }

func newWfBinWriter(n int) *wfBinWriter { return &wfBinWriter{b: make([]byte, 0, n)} }
func (w *wfBinWriter) u8(v byte)        { w.b = append(w.b, v) }
func (w *wfBinWriter) u16(v uint16)     { w.b = binary.LittleEndian.AppendUint16(w.b, v) }
func (w *wfBinWriter) u32(v uint32)     { w.b = binary.LittleEndian.AppendUint32(w.b, v) }
func (w *wfBinWriter) str(s string) {
	if len(s) > 0xFFFF {
		s = s[:0xFFFF]
	}
	w.u16(uint16(len(s)))
	w.b = append(w.b, s...)
}
func (w *wfBinWriter) strList(xs []string) {
	n := len(xs)
	if n > 0xFFFF {
		n = 0xFFFF
	}
	w.u16(uint16(n))
	for i := 0; i < n; i++ {
		w.str(xs[i])
	}
}

type wfBinReader struct {
	b   []byte
	off int
}

var errWfTruncated = errors.New("truncated binary workflow ZAP payload")

func (r *wfBinReader) u8() (byte, error) {
	if r.off+1 > len(r.b) {
		return 0, errWfTruncated
	}
	v := r.b[r.off]
	r.off++
	return v, nil
}
func (r *wfBinReader) u16() (uint16, error) {
	if r.off+2 > len(r.b) {
		return 0, errWfTruncated
	}
	v := binary.LittleEndian.Uint16(r.b[r.off:])
	r.off += 2
	return v, nil
}
func (r *wfBinReader) str() (string, error) {
	n, err := r.u16()
	if err != nil {
		return "", err
	}
	if r.off+int(n) > len(r.b) {
		return "", errWfTruncated
	}
	s := string(r.b[r.off : r.off+int(n)])
	r.off += int(n)
	return s, nil
}
func (r *wfBinReader) strList() ([]string, error) {
	n, err := r.u16()
	if err != nil {
		return nil, err
	}
	if n > 256 {
		return nil, errors.New("too many queues in workflow ZAP frame")
	}
	out := make([]string, 0, n)
	for i := 0; i < int(n); i++ {
		s, err := r.str()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// EncodeWfAttachBin encodes MethodWfAttach payload (zero JSON).
func EncodeWfAttachBin(workerID string, queues []string, idle bool) []byte {
	w := newWfBinWriter(64)
	w.u8(wfZapWireVersion)
	var flags byte
	if idle {
		flags = 1
	}
	w.u8(flags)
	w.str(workerID)
	w.strList(queues)
	return w.b
}

func decodeWfAttachBin(raw []byte) (workerID string, queues []string, idle bool, err error) {
	if len(raw) == 0 {
		return "", nil, true, nil
	}
	r := &wfBinReader{b: raw}
	ver, err := r.u8()
	if err != nil || ver != wfZapWireVersion {
		return "", nil, false, errors.New("unsupported workflow attach version")
	}
	flags, err := r.u8()
	if err != nil {
		return "", nil, false, err
	}
	workerID, err = r.str()
	if err != nil {
		return "", nil, false, err
	}
	queues, err = r.strList()
	if err != nil {
		return "", nil, false, err
	}
	return workerID, queues, (flags & 1) != 0, nil
}

func encodeWfAttachAckBin(workerID, org string, queues []string) []byte {
	w := newWfBinWriter(64)
	w.u8(wfZapWireVersion)
	w.str(workerID)
	w.str(org)
	w.strList(queues)
	return w.b
}

// EncodeWfReadyBin encodes MethodWfReady payload (zero JSON).
func EncodeWfReadyBin(queues []string, idle bool) []byte {
	w := newWfBinWriter(48)
	w.u8(wfZapWireVersion)
	var flags byte
	if idle {
		flags = 1
	}
	w.u8(flags)
	w.strList(queues)
	return w.b
}

func decodeWfReadyBin(raw []byte) (queues []string, idle bool, err error) {
	if len(raw) == 0 {
		return nil, true, nil
	}
	r := &wfBinReader{b: raw}
	ver, err := r.u8()
	if err != nil || ver != wfZapWireVersion {
		return nil, false, errors.New("unsupported workflow ready version")
	}
	flags, err := r.u8()
	if err != nil {
		return nil, false, err
	}
	queues, err = r.strList()
	if err != nil {
		return nil, false, err
	}
	return queues, (flags & 1) != 0, nil
}

// EncodeWfWakePushBin encodes a compact server-pushed wake notification (~30 bytes, zero JSON).
func EncodeWfWakePushBin(reason byte, ns, queue, wfID string) []byte {
	w := newWfBinWriter(24 + len(ns) + len(queue) + len(wfID))
	w.u32(MethodWfWakePush)
	w.u8(wfZapWireVersion)
	w.u8(reason)
	w.str(ns)
	w.str(queue)
	w.str(wfID)
	return w.b
}

// DecodeWfWakePushBin decodes a wake push payload (after stripping the 4-byte opcode).
func DecodeWfWakePushBin(payload []byte) (reason byte, ns, queue, wfID string, err error) {
	r := &wfBinReader{b: payload}
	ver, err := r.u8()
	if err != nil || ver != wfZapWireVersion {
		return 0, "", "", "", errors.New("unsupported wake push version")
	}
	reason, err = r.u8()
	if err != nil {
		return 0, "", "", "", err
	}
	if ns, err = r.str(); err != nil {
		return 0, "", "", "", err
	}
	if queue, err = r.str(); err != nil {
		return 0, "", "", "", err
	}
	if wfID, err = r.str(); err != nil {
		return 0, "", "", "", err
	}
	return reason, ns, queue, wfID, nil
}

// ---- Bidirectional ZAP Worker Hub ----

type wfZapVerifier interface {
	Validate(raw string) (cloud.VerifiedIdentity, error)
}

var (
	wfZapValOnce sync.Once
	wfZapVal     wfZapVerifier
	wfZapValHook wfZapVerifier
	wfHub        = newWorkflowZapHub()
)

func activeWfZapVerifier() wfZapVerifier {
	if wfZapValHook != nil {
		return wfZapValHook
	}
	wfZapValOnce.Do(func() {
		wfZapVal = cloud.NewTokenValidator(cloud.DiscoveryURL(), nil)
	})
	return wfZapVal
}

type wfZapPeer struct {
	workerID      string
	org           string
	subject       string
	attachPromise uint32
	push          func(promiseID, status uint32, body []byte) error

	mu     sync.Mutex
	queues map[string]bool
	idle   bool
}

func (p *wfZapPeer) setQueues(qs []string) {
	m := make(map[string]bool, len(qs))
	for _, q := range qs {
		q = strings.TrimSpace(q)
		if q != "" {
			m[q] = true
		}
	}
	p.mu.Lock()
	p.queues = m
	p.mu.Unlock()
}

func (p *wfZapPeer) matchesQueue(queue string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queues) == 0 || queue == "" {
		return true
	}
	return p.queues[queue]
}

func (p *wfZapPeer) setIdle(v bool) {
	p.mu.Lock()
	p.idle = v
	p.mu.Unlock()
}

func (p *wfZapPeer) wake(reason byte, ns, queue, wfID string) error {
	return p.push(p.attachPromise, http.StatusOK, EncodeWfWakePushBin(reason, ns, queue, wfID))
}

type workflowZapHub struct {
	mu    sync.RWMutex
	peers map[string]map[*wfZapPeer]struct{}
}

func newWorkflowZapHub() *workflowZapHub {
	return &workflowZapHub{peers: make(map[string]map[*wfZapPeer]struct{})}
}

func (h *workflowZapHub) attach(p *wfZapPeer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.peers[p.org]
	if set == nil {
		set = make(map[*wfZapPeer]struct{})
		h.peers[p.org] = set
	}
	set[p] = struct{}{}
}

func (h *workflowZapHub) detach(p *wfZapPeer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if set := h.peers[p.org]; set != nil {
		delete(set, p)
		if len(set) == 0 {
			delete(h.peers, p.org)
		}
	}
}

// Notify immediately pushes a zero-JSON binary MethodWfWakePush frame over
// native bidirectional ZAP to every connected worker in org whose queues match.
func (h *workflowZapHub) Notify(org, ns, queue, wfID string) int {
	if h == nil || org == "" || !isLaneNS(ns) {
		return 0
	}
	h.mu.RLock()
	set := h.peers[org]
	targets := make([]*wfZapPeer, 0, len(set))
	for p := range set {
		if p.matchesQueue(queue) {
			targets = append(targets, p)
		}
	}
	h.mu.RUnlock()

	sent := 0
	for _, p := range targets {
		if err := p.wake(wfReasonScheduled, ns, queue, wfID); err == nil {
			sent++
		}
	}
	// Publish on the shared durable /v1/zap event bus so any subscribed client
	// (hanzod, desktop, CLI, web) receives cursor-replayed binary wakes.
	zapmux.Default().Publish(org, "workflow.gpu", EncodeWfWakePushBin(wfReasonScheduled, ns, queue, wfID)[4:])
	return sent
}

func wsZap(c *zip.Ctx) error {
	return serveWfWSZap(c, activeWfZapVerifier())
}

// registerWorkflowOnZapMux mounts the workflow GPU worker method range
// (0x0300..0x0302) on the single canonical `/v1/zap` multiplexed gateway.
func registerWorkflowOnZapMux(m *zapmux.Mux) {
	if m == nil {
		return
	}
	m.HandleRange(MethodWfAttach, MethodWfWakePush, func(_ context.Context, sess *zapmux.Session, call rpc.Call) ([]byte, uint32, error) {
		var peer *wfZapPeer
		if v, ok := sess.Get("workflow.peer"); ok {
			peer, _ = v.(*wfZapPeer)
		}
		switch call.Method {
		case MethodWfAttach:
			workerID, queues, idle, err := decodeWfAttachBin(call.Payload)
			if err != nil {
				return []byte(err.Error()), http.StatusBadRequest, nil
			}
			if workerID == "" {
				workerID = sess.Subject
			}
			p := &wfZapPeer{
				workerID:      workerID,
				org:           sess.Org,
				subject:       sess.Subject,
				attachPromise: call.PromiseID,
				push:          sess.Push,
				idle:          idle,
			}
			p.setQueues(queues)
			sess.Set("workflow.peer", p)
			wfHub.attach(p)
			sess.OnClose(func() { wfHub.detach(p) })
			_ = sess.Push(call.PromiseID, http.StatusOK, encodeWfAttachAckBin(workerID, sess.Org, queues))
			_ = p.wake(wfReasonAttach, laneNS, "", "")
			return nil, 0, nil
		case MethodWfReady:
			if peer == nil {
				return []byte("workflow worker not attached"), http.StatusBadRequest, nil
			}
			queues, idle, err := decodeWfReadyBin(call.Payload)
			if err != nil {
				return []byte(err.Error()), http.StatusBadRequest, nil
			}
			if len(queues) > 0 {
				peer.setQueues(queues)
			}
			peer.setIdle(idle)
			_ = sess.Push(call.PromiseID, http.StatusOK, []byte{wfZapWireVersion, 1})
			if idle {
				_ = peer.wake(wfReasonReady, laneNS, "", "")
			}
			return nil, 0, nil
		default:
			return []byte("unknown workflow ZAP method"), http.StatusNotFound, nil
		}
	})
}

func serveWfWSZap(c *zip.Ctx, valid wfZapVerifier) error {
	workerID := strings.TrimSpace(c.Param("worker_id"))
	if workerID == "" || strings.Contains(workerID, "/") {
		return zip.ErrBadRequest("workflow: worker_id is required")
	}
	return wsx.Upgrade(func(conn *wsx.Conn) error {
		runWfZapSession(conn, workerID, valid)
		return nil
	}, wsx.Config{
		CheckOrigin: func(*fasthttp.RequestCtx) bool { return true },
	})(c)
}

func runWfZapSession(conn *wsx.Conn, workerID string, valid wfZapVerifier) {
	done := make(chan struct{})
	defer close(done)

	var wmu sync.Mutex
	writeBin := func(payload []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(wfZapWriteTimeout))
		return conn.WriteMessage(wsx.BinaryMessage, payload)
	}
	pushFn := func(promiseID, status uint32, body []byte) error {
		return writeBin(rpc.BuildResponse(status, promiseID, body))
	}

	conn.SetReadLimit(wfZapMaxFrameBytes)
	_ = conn.SetReadDeadline(time.Now().Add(wfZapIdleTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wfZapIdleTimeout))
	})

	ticker := time.NewTicker(wfZapPingInterval)
	defer ticker.Stop()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				wmu.Lock()
				err := conn.WriteControl(wsx.PingMessage, nil, time.Now().Add(wfZapWriteTimeout))
				wmu.Unlock()
				if err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	var peer *wfZapPeer
	defer func() {
		if peer != nil {
			wfHub.detach(peer)
		}
	}()

	for {
		typ, env, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wfZapIdleTimeout))
		if typ != wsx.BinaryMessage || len(env) == 0 {
			continue
		}
		call, err := rpc.ParseRequest(env)
		if err != nil {
			_ = pushFn(0, http.StatusBadRequest, []byte("invalid ZAP request envelope"))
			continue
		}

		if peer == nil {
			if call.Method != MethodWfAttach {
				_ = pushFn(call.PromiseID, http.StatusUnauthorized, []byte("first ZAP frame must be MethodWfAttach"))
				return
			}
			if len(call.Cap) == 0 {
				_ = pushFn(call.PromiseID, http.StatusUnauthorized, []byte("IAM bearer required in cap"))
				return
			}
			who, err := valid.Validate(string(call.Cap))
			org := strings.TrimSpace(who.Home())
			if err != nil || who.Subject == "" || org == "" {
				_ = pushFn(call.PromiseID, http.StatusUnauthorized, []byte("invalid IAM bearer"))
				return
			}
			if who.Kind == principal.App {
				_ = pushFn(call.PromiseID, http.StatusForbidden, []byte("application tokens cannot attach as workflow workers"))
				return
			}
			_, queues, idle, err := decodeWfAttachBin(call.Payload)
			if err != nil {
				_ = pushFn(call.PromiseID, http.StatusBadRequest, []byte(err.Error()))
				return
			}
			p := &wfZapPeer{
				workerID:      workerID,
				org:           org,
				subject:       who.User,
				attachPromise: call.PromiseID,
				push:          pushFn,
				idle:          idle,
			}
			p.setQueues(queues)
			peer = p
			wfHub.attach(p)

			if err := pushFn(call.PromiseID, http.StatusOK, encodeWfAttachAckBin(workerID, org, queues)); err != nil {
				return
			}
			_ = p.wake(wfReasonAttach, laneNS, "", "")
			continue
		}

		switch call.Method {
		case MethodWfReady:
			queues, idle, err := decodeWfReadyBin(call.Payload)
			if err != nil {
				_ = pushFn(call.PromiseID, http.StatusBadRequest, []byte(err.Error()))
				continue
			}
			if len(queues) > 0 {
				peer.setQueues(queues)
			}
			peer.setIdle(idle)
			if err := pushFn(call.PromiseID, http.StatusOK, []byte{wfZapWireVersion, 1}); err != nil {
				return
			}
			if idle {
				_ = peer.wake(wfReasonReady, laneNS, "", "")
			}
		default:
			_ = pushFn(call.PromiseID, http.StatusNotFound, []byte("unknown workflow ZAP method"))
		}
	}
}
