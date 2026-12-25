// Copyright © 2026 Hanzo AI. MIT License.

package workflow

// zap.go — full native bidirectional ZAP push hub for Science & fleet GPU workers:
//
//	GET /v1/workflow/zap/:worker_id   binary WebSocket carrying ZAP RPC envelopes
//
// Replaces HTTP SSE threads and long-poll claim timers in hanzod's tasks_worker
// with one persistent full-duplex ZAP binary RPC stream (exact same
// zap-proto.io/go/rpc + wsx framing as apps/dev/ws.go).
//
// Bidirectional ZAP methods:
//   - MethodWfAttach (0x0300): worker -> cloud (cap = IAM bearer, payload = wfAttachIn JSON).
//     Authenticates IAM principal + org, registers worker's subscribed task queues in
//     wfZapHub, replies 200, and immediately pushes a MethodWfWakePush so the worker
//     drains any already-queued jobs without polling.
//   - MethodWfReady (0x0301): worker -> cloud (payload = wfReadyIn JSON).
//     Event-driven busy->idle notification and queue update; immediately triggers
//     a wake push when idle==true.
//   - MethodWfWakePush (0x0302): cloud -> worker INSTANT PUSH under attachPromise,
//     body = [u32 LE MethodWfWakePush][wfWakeEvent JSON]. Fired immediately whenever
//     an activity is scheduled on gpu / gpu-jobs via planeEnqueue or HTTP POST.

import (
	"encoding/binary"
	"encoding/json"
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
)

const (
	MethodWfAttach   uint32 = 0x0300
	MethodWfReady    uint32 = 0x0301
	MethodWfWakePush uint32 = 0x0302

	wfZapMaxFrameBytes = 4 << 20
	wfZapPingInterval  = 30 * time.Second
	wfZapIdleTimeout   = 90 * time.Second
	wfZapWriteTimeout  = 10 * time.Second
)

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

type wfAttachIn struct {
	WorkerID string   `json:"worker_id,omitempty"`
	Queues   []string `json:"queues,omitempty"`
	Idle     bool     `json:"idle"`
}

type wfAttachOut struct {
	WorkerID string   `json:"worker_id"`
	Org      string   `json:"org"`
	Queues   []string `json:"queues"`
}

type wfReadyIn struct {
	Queues []string `json:"queues,omitempty"`
	Idle   bool     `json:"idle"`
}

type wfWakeEvent struct {
	Namespace  string `json:"namespace"`
	Queue      string `json:"queue,omitempty"`
	WorkflowID string `json:"workflow_id,omitempty"`
	Reason     string `json:"reason"`
}

func encodeWfPush(opcode uint32, ev wfWakeEvent) ([]byte, error) {
	raw, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(raw))
	binary.LittleEndian.PutUint32(out[0:4], opcode)
	copy(out[4:], raw)
	return out, nil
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

func (p *wfZapPeer) wake(ev wfWakeEvent) error {
	body, err := encodeWfPush(MethodWfWakePush, ev)
	if err != nil {
		return err
	}
	return p.push(p.attachPromise, http.StatusOK, body)
}

type workflowZapHub struct {
	mu    sync.RWMutex
	peers map[string]map[*wfZapPeer]struct{} // org -> set of connected workers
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

// Notify immediately pushes a MethodWfWakePush frame over native bidirectional
// ZAP to every connected worker in org whose subscribed queues match.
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

	ev := wfWakeEvent{
		Namespace:  ns,
		Queue:      queue,
		WorkflowID: wfID,
		Reason:     "activity.scheduled",
	}
	sent := 0
	for _, p := range targets {
		if err := p.wake(ev); err == nil {
			sent++
		}
	}
	return sent
}

func wsZap(c *zip.Ctx) error {
	return serveWfWSZap(c, activeWfZapVerifier())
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
			var in wfAttachIn
			if len(call.Payload) > 0 {
				if err := json.Unmarshal(call.Payload, &in); err != nil {
					_ = pushFn(call.PromiseID, http.StatusBadRequest, []byte("invalid attach payload"))
					return
				}
			}
			p := &wfZapPeer{
				workerID:      workerID,
				org:           org,
				subject:       who.User,
				attachPromise: call.PromiseID,
				push:          pushFn,
				idle:          in.Idle,
			}
			p.setQueues(in.Queues)
			peer = p
			wfHub.attach(p)

			ack, _ := json.Marshal(wfAttachOut{
				WorkerID: workerID,
				Org:      org,
				Queues:   in.Queues,
			})
			if err := pushFn(call.PromiseID, http.StatusOK, ack); err != nil {
				return
			}
			// Trigger immediate drain on attach so queued jobs start with zero polling delay.
			_ = p.wake(wfWakeEvent{Namespace: laneNS, Reason: "attach.drain"})
			continue
		}

		switch call.Method {
		case MethodWfReady:
			var in wfReadyIn
			if len(call.Payload) > 0 {
				if err := json.Unmarshal(call.Payload, &in); err != nil {
					_ = pushFn(call.PromiseID, http.StatusBadRequest, []byte("invalid ready payload"))
					continue
				}
			}
			if len(in.Queues) > 0 {
				peer.setQueues(in.Queues)
			}
			peer.setIdle(in.Idle)
			if err := pushFn(call.PromiseID, http.StatusOK, []byte(`{"ok":true}`)); err != nil {
				return
			}
			if in.Idle {
				_ = peer.wake(wfWakeEvent{Namespace: laneNS, Reason: "worker.ready"})
			}
		default:
			_ = pushFn(call.PromiseID, http.StatusNotFound, []byte("unknown workflow ZAP method"))
		}
	}
}
