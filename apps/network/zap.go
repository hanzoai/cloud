// Copyright © 2026 Hanzo AI. MIT License.

package network

// zap.go — full native bidirectional ZAP push transport for the Zen 8 Open
// Network community compute plane:
//
//	GET /v1/network/zap/:device_id   binary WebSocket carrying ZAP RPC envelopes
//
// Replaces 30-second HTTP heartbeat/lease polling loops with one persistent
// full-duplex ZAP binary RPC stream (exact same zap-proto.io/go/rpc + wsx
// framing as apps/dev/ws.go).
//
// Bidirectional ZAP methods:
//   - MethodNetAttach (0x0200): node -> cloud (cap = IAM bearer, payload = CommunityNodeRegisterIn JSON).
//     Authenticates the IAM principal, enforces org ownership, registers the node,
//     attaches its live push channel in communityZapHub, replies 200 with CommunityNodeView,
//     and immediately pushes any already-queued matching TaskLease.
//   - MethodNetState (0x0201): node -> cloud (payload = CommunityHeartbeatSample JSON).
//     Event-driven idle/busy transition + signed heartbeat; when idle==true, immediately
//     leases and pushes a matching TaskLease over the same ZAP stream.
//   - MethodNetTaskPush (0x0202): cloud -> node INSTANT PUSH under attachPromise,
//     body = [u32 LE MethodNetTaskPush][CommunityTaskLeaseView JSON]. Triggered on
//     task enqueue, attach, idle transition, and receipt completion.
//   - MethodNetSubmit (0x0203): node -> cloud (payload = CommunityTaskSubmitIn JSON).
//     Verifies Ed25519 hanzo-community-receipt/1 signature, credits/slashes, replies 200
//     with CommunityTaskSubmitOut, pushes any emitted settlement via MethodNetSettlePush,
//     and immediately pushes the next matching TaskLease if idle.
//   - MethodNetSettlePush (0x0204): cloud -> node INSTANT PUSH under attachPromise,
//     body = [u32 LE MethodNetSettlePush][NetworkSettlementView JSON].

import (
	"context"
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

	"hanzo.ai/cloud/apps/entitlement"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
)

const (
	MethodNetAttach     uint32 = 0x0200
	MethodNetState      uint32 = 0x0201
	MethodNetTaskPush   uint32 = 0x0202
	MethodNetSubmit     uint32 = 0x0203
	MethodNetSettlePush uint32 = 0x0204

	netZapMaxFrameBytes = 8 << 20
	netZapPingInterval  = 30 * time.Second
	netZapIdleTimeout   = 90 * time.Second
	netZapWriteTimeout  = 10 * time.Second
)

type netZapVerifier interface {
	Validate(raw string) (cloud.VerifiedIdentity, error)
}

var (
	netZapValOnce sync.Once
	netZapVal     netZapVerifier
)

func defaultNetZapVerifier() netZapVerifier {
	netZapValOnce.Do(func() {
		netZapVal = cloud.NewTokenValidator(cloud.DiscoveryURL(), nil)
	})
	return netZapVal
}

func encodeZapPush(opcode uint32, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(raw))
	binary.LittleEndian.PutUint32(out[0:4], opcode)
	copy(out[4:], raw)
	return out, nil
}

type netZapPeer struct {
	deviceID      string
	orgID         string
	subject       string
	backend       entitlement.ComputeBackend
	attachPromise uint32
	push          func(promiseID, status uint32, body []byte) error

	mu   sync.Mutex
	idle bool
}

func (p *netZapPeer) setIdle(v bool) {
	p.mu.Lock()
	p.idle = v
	p.mu.Unlock()
}

func (p *netZapPeer) isIdle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.idle
}

func (p *netZapPeer) sendPush(opcode uint32, v any) error {
	body, err := encodeZapPush(opcode, v)
	if err != nil {
		return err
	}
	return p.push(p.attachPromise, http.StatusOK, body)
}

type communityZapHub struct {
	mu    sync.RWMutex
	peers map[string]*netZapPeer
}

func newCommunityZapHub() *communityZapHub {
	return &communityZapHub{peers: make(map[string]*netZapPeer)}
}

func (h *communityZapHub) attach(p *netZapPeer) {
	if h == nil || p == nil {
		return
	}
	h.mu.Lock()
	h.peers[p.deviceID] = p
	h.mu.Unlock()
}

func (h *communityZapHub) detach(deviceID string, p *netZapPeer) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if cur, ok := h.peers[deviceID]; ok && cur == p {
		delete(h.peers, deviceID)
	}
	h.mu.Unlock()
}

func (h *communityZapHub) pushNextForPeer(ctx context.Context, st *communityStore, p *netZapPeer, now time.Time) bool {
	if h == nil || st == nil || p == nil || !p.isIdle() {
		return false
	}
	lease, err := st.LeaseTask(ctx, entitlement.LeaseRequest{
		DeviceID:   p.deviceID,
		ShareScope: entitlement.CommunityShareScope,
		Backend:    p.backend,
		Now:        now,
	})
	if err != nil {
		return false
	}
	view := CommunityTaskLeaseView{
		LeaseID:               lease.LeaseID,
		TaskID:                lease.TaskID,
		TaskKind:              string(lease.TaskKind),
		DeviceID:              lease.DeviceID,
		EpochDate:             lease.EpochDate,
		Tier:                  string(lease.Tier),
		Backend:               string(lease.Backend),
		ModelID:               lease.ModelID,
		ModelParamsB:          lease.ModelParamsB,
		PayloadHash:           lease.PayloadHash,
		RequiresFullPrecision: lease.RequiresFullPrecision,
		ConsolidationShard:    lease.ConsolidationShard,
		OrthogonalComposition: lease.OrthogonalComposition,
		Nonce:                 lease.Nonce,
		IssuedAt:              lease.IssuedAt,
		ExpiresAt:             lease.ExpiresAt,
	}
	p.setIdle(false)
	if err := p.sendPush(MethodNetTaskPush, view); err != nil {
		p.setIdle(true)
		return false
	}
	return true
}

// PushMatching immediately dispatches queued community tasks to connected idle
// nodes over their open bidirectional ZAP streams (zero polling).
func (h *communityZapHub) PushMatching(ctx context.Context, st *communityStore, now time.Time) int {
	if h == nil || st == nil {
		return 0
	}
	h.mu.RLock()
	peers := make([]*netZapPeer, 0, len(h.peers))
	for _, p := range h.peers {
		if p.isIdle() {
			peers = append(peers, p)
		}
	}
	h.mu.RUnlock()

	pushed := 0
	for _, p := range peers {
		if h.pushNextForPeer(ctx, st, p, now) {
			pushed++
		}
	}
	return pushed
}

func (h *communityZapHub) PushSettlement(deviceID string, s NetworkSettlementView) {
	if h == nil {
		return
	}
	h.mu.RLock()
	p := h.peers[deviceID]
	h.mu.RUnlock()
	if p != nil {
		_ = p.sendPush(MethodNetSettlePush, s)
	}
}

func (o ops) wsZap(c *zip.Ctx) error {
	return o.serveWSZap(c, o.netZapVerifier())
}

func (o ops) netZapVerifier() netZapVerifier {
	if o.s != nil && o.s.State.zapVerifier != nil {
		return o.s.State.zapVerifier
	}
	return defaultNetZapVerifier()
}

func (o ops) serveWSZap(c *zip.Ctx, valid netZapVerifier) error {
	deviceID := strings.TrimSpace(c.Param("device_id"))
	if deviceID == "" || strings.Contains(deviceID, "/") {
		return zip.ErrBadRequest("network: device_id is required")
	}
	return wsx.Upgrade(func(conn *wsx.Conn) error {
		o.runNetZapSession(conn, deviceID, valid)
		return nil
	}, wsx.Config{
		CheckOrigin: func(*fasthttp.RequestCtx) bool { return true },
	})(c)
}

func (o ops) runNetZapSession(conn *wsx.Conn, deviceID string, valid netZapVerifier) {
	done := make(chan struct{})
	defer close(done)

	var wmu sync.Mutex
	writeBin := func(payload []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(netZapWriteTimeout))
		return conn.WriteMessage(wsx.BinaryMessage, payload)
	}
	pushFn := func(promiseID, status uint32, body []byte) error {
		return writeBin(rpc.BuildResponse(status, promiseID, body))
	}

	conn.SetReadLimit(netZapMaxFrameBytes)
	_ = conn.SetReadDeadline(time.Now().Add(netZapIdleTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(netZapIdleTimeout))
	})

	ticker := time.NewTicker(netZapPingInterval)
	defer ticker.Stop()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				wmu.Lock()
				err := conn.WriteControl(wsx.PingMessage, nil, time.Now().Add(netZapWriteTimeout))
				wmu.Unlock()
				if err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	var peer *netZapPeer
	defer func() {
		if peer != nil && o.s != nil && o.s.State.hub != nil {
			o.s.State.hub.detach(deviceID, peer)
		}
	}()

	for {
		typ, env, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(netZapIdleTimeout))
		if typ != wsx.BinaryMessage || len(env) == 0 {
			continue
		}
		call, err := rpc.ParseRequest(env)
		if err != nil {
			_ = pushFn(0, http.StatusBadRequest, []byte("invalid ZAP request envelope"))
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		resp, closeAfter := o.handleNetZapCall(ctx, deviceID, call, valid, pushFn, &peer)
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

func (o ops) handleNetZapCall(
	ctx context.Context,
	deviceID string,
	call rpc.Call,
	valid netZapVerifier,
	pushFn func(promiseID, status uint32, body []byte) error,
	peerSlot **netZapPeer,
) ([]byte, bool) {
	if *peerSlot == nil {
		if call.Method != MethodNetAttach {
			return rpc.BuildResponse(http.StatusUnauthorized, call.PromiseID, []byte("first ZAP frame must be MethodNetAttach")), true
		}
		if len(call.Cap) == 0 {
			return rpc.BuildResponse(http.StatusUnauthorized, call.PromiseID, []byte("IAM bearer required in cap")), true
		}
		who, err := valid.Validate(string(call.Cap))
		org := strings.TrimSpace(who.Home())
		if err != nil || who.Subject == "" || org == "" {
			return rpc.BuildResponse(http.StatusUnauthorized, call.PromiseID, []byte("invalid IAM bearer")), true
		}
		if who.Kind == principal.App {
			return rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("application tokens cannot attach as community nodes")), true
		}

		var in CommunityNodeRegisterIn
		if len(call.Payload) > 0 {
			if err := json.Unmarshal(call.Payload, &in); err != nil {
				return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte("invalid attach payload")), true
			}
		}
		in.DeviceID = deviceID
		if !who.Super && in.OrgID != "" && in.OrgID != org {
			return rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("cannot register a community node for another organization")), true
		}
		if in.OrgID == "" {
			in.OrgID = org
		}
		if in.OwnerSubject == "" {
			in.OwnerSubject = who.User
		}
		if in.ShareScope == "" {
			in.ShareScope = entitlement.CommunityShareScope
		}

		st, err := o.openCommunity()
		if err != nil {
			return rpc.BuildResponse(http.StatusServiceUnavailable, call.PromiseID, []byte("community store unavailable")), true
		}
		if existing, _, ok := st.GetNode(deviceID); ok && !who.Super && existing.Device.OrgID != org {
			return rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("caller does not own this community node")), true
		}

		now := o.meshNow()
		hbs := make([]entitlement.Zen8Heartbeat, 0, len(in.Heartbeats))
		for _, h := range in.Heartbeats {
			hbs = append(hbs, entitlement.Zen8Heartbeat{
				DeviceID:  deviceID,
				Timestamp: h.Timestamp,
				OptedIn:   h.OptedIn,
				Idle:      h.Idle,
				Signed:    h.Signed,
			})
		}
		node := entitlement.CommunityNode{
			Device: entitlement.Zen8ContributorDevice{
				DeviceID:         deviceID,
				OwnerSubject:     in.OwnerSubject,
				OrgID:            in.OrgID,
				OptedIn:          in.OptedIn,
				ConsentSigned:    in.ConsentSigned,
				BaseComputeScore: in.BaseComputeScore,
				StakeAmount:      in.StakeAmount,
			},
			ShareScope: in.ShareScope,
			PublicKey:  strings.TrimSpace(in.PublicKey),
			Backend:    entitlement.ComputeBackend(strings.TrimSpace(in.Backend)),
			MemoryGB:   in.MemoryGB,
			Heartbeats: hbs,
		}
		saved, cid, eval, err := st.RegisterNode(ctx, node, in.ChainID, now)
		if err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte(err.Error())), true
		}

		p := &netZapPeer{
			deviceID:      deviceID,
			orgID:         saved.Device.OrgID,
			subject:       who.User,
			backend:       saved.Backend,
			attachPromise: call.PromiseID,
			push:          pushFn,
			idle:          true,
		}
		*peerSlot = p
		if o.s != nil && o.s.State.hub != nil {
			o.s.State.hub.attach(p)
		}

		view := CommunityNodeView{
			DeviceID:         saved.Device.DeviceID,
			OrgID:            saved.Device.OrgID,
			OwnerSubject:     saved.Device.OwnerSubject,
			ShareScope:       saved.ShareScope,
			PublicKey:        saved.PublicKey,
			Backend:          string(saved.Backend),
			MemoryGB:         saved.MemoryGB,
			Tier:             string(saved.Tier),
			ChainID:          cid,
			OptedIn:          saved.Device.OptedIn,
			ConsentSigned:    saved.Device.ConsentSigned,
			BaseComputeScore: saved.Device.BaseComputeScore,
			StakeAmount:      saved.Device.StakeAmount,
			Slashed:          saved.Device.Slashed,
			State:            string(eval.State),
			Stage:            eval.Stage,
			Zen8BetaUnlocked: eval.Zen8BetaUnlocked,
		}
		body, _ := json.Marshal(view)
		if err := pushFn(call.PromiseID, http.StatusOK, body); err != nil {
			return nil, true
		}
		if o.s != nil && o.s.State.hub != nil {
			o.s.State.hub.pushNextForPeer(ctx, st, p, now)
		}
		return nil, false
	}

	p := *peerSlot
	st, err := o.openCommunity()
	if err != nil {
		return rpc.BuildResponse(http.StatusServiceUnavailable, call.PromiseID, []byte("community store unavailable")), false
	}
	now := o.meshNow()

	switch call.Method {
	case MethodNetState:
		var sample CommunityHeartbeatSample
		if err := json.Unmarshal(call.Payload, &sample); err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte("invalid state payload")), false
		}
		ts := sample.Timestamp
		if ts.IsZero() {
			ts = now
		}
		p.setIdle(sample.Idle)
		evals, emitted, err := st.RecordHeartbeats(ctx, []entitlement.Zen8Heartbeat{{
			DeviceID:  deviceID,
			Timestamp: ts,
			OptedIn:   sample.OptedIn,
			Idle:      sample.Idle,
			Signed:    sample.Signed,
		}}, now)
		if err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte(err.Error())), false
		}
		outEvals := make([]CommunityNodeEvaluation, 0, len(evals))
		for _, e := range evals {
			outEvals = append(outEvals, toEvaluationView(e))
		}
		outSettlements := make([]NetworkSettlementView, 0, len(emitted))
		for _, s := range emitted {
			sv := toSettlementView(s)
			outSettlements = append(outSettlements, sv)
			_ = p.sendPush(MethodNetSettlePush, sv)
		}
		body, _ := json.Marshal(CommunityHeartbeatOut{
			Recorded:    1,
			Evaluations: outEvals,
			Settlements: outSettlements,
		})
		if err := pushFn(call.PromiseID, http.StatusOK, body); err != nil {
			return nil, true
		}
		if sample.Idle && o.s != nil && o.s.State.hub != nil {
			o.s.State.hub.pushNextForPeer(ctx, st, p, now)
		}
		return nil, false

	case MethodNetSubmit:
		var in CommunityTaskSubmitIn
		if err := json.Unmarshal(call.Payload, &in); err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte("invalid submit payload")), false
		}
		if strings.TrimSpace(in.Payload.DeviceID) != deviceID {
			return rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("receipt device_id mismatch")), false
		}
		node, _, ok := st.GetNode(deviceID)
		if !ok {
			return rpc.BuildResponse(http.StatusNotFound, call.PromiseID, []byte(entitlement.ErrNodeNotFound.Error())), false
		}
		req := entitlement.SubmitReceiptRequest{
			ReceiptID: strings.TrimSpace(in.ReceiptID),
			Payload: entitlement.ReceiptPayload{
				LeaseID:          strings.TrimSpace(in.Payload.LeaseID),
				TaskID:           strings.TrimSpace(in.Payload.TaskID),
				TaskKind:         entitlement.TaskKind(strings.TrimSpace(in.Payload.TaskKind)),
				DeviceID:         deviceID,
				EpochDate:        strings.TrimSpace(in.Payload.EpochDate),
				Nonce:            strings.TrimSpace(in.Payload.Nonce),
				OutputDigest:     strings.TrimSpace(in.Payload.OutputDigest),
				VerifierPassed:   in.Payload.VerifierPassed,
				VerifierPassRate: in.Payload.VerifierPassRate,
				FrobeniusNorm:    in.Payload.FrobeniusNorm,
				CosineSimilarity: in.Payload.CosineSimilarity,
				IssuedAt:         in.Payload.IssuedAt.UTC(),
			},
			Signature:             strings.TrimSpace(in.Signature),
			ObservedFrobeniusNorm: in.ObservedFrobeniusNorm,
		}
		outcome, settlement, receiptSHA, err := st.SubmitReceipt(ctx, req, in.ChainID, now)
		if err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte(err.Error())), false
		}
		out := CommunityTaskSubmitOut{
			Accepted:         outcome.Accepted,
			Slashed:          outcome.Slashed,
			ReceiptID:        outcome.ReceiptID,
			ReceiptSHA256:    receiptSHA,
			Evaluation:       toEvaluationView(outcome.Evaluation),
			Zen8BetaUnlocked: outcome.Zen8BetaUnlocked,
			SIWeight:         outcome.SIWeight,
			CreditEarned:     outcome.CreditEarned,
			StakeMultiplier:  entitlement.StakeMultiplier(node.Device.StakeAmount),
		}
		if outcome.SlashDecision != nil {
			slashedAmt := 0.0
			if outcome.SlashEvent != nil {
				slashedAmt = outcome.SlashEvent.SlashedAmount
			}
			out.SlashDecision = &CommunitySlashDecisionView{
				Reason:               string(outcome.SlashDecision.Reason),
				NewState:             string(outcome.SlashDecision.NewState),
				EpochCreditForfeited: outcome.SlashDecision.EpochCreditForfeited,
				Zen8BetaRevoked:      outcome.SlashDecision.Zen8BetaRevoked,
				RevokedProduct:       outcome.SlashDecision.RevokedProduct,
				StakeQuarantined:     outcome.SlashDecision.StakeQuarantined,
				SlashBPS:             outcome.SlashDecision.SlashBPS,
				SlashFraction:        outcome.SlashDecision.SlashFraction,
				SlashedAmount:        slashedAmt,
			}
		}
		if settlement != nil {
			sv := toSettlementView(*settlement)
			out.Settlement = &sv
		}
		body, _ := json.Marshal(out)
		if err := pushFn(call.PromiseID, http.StatusOK, body); err != nil {
			return nil, true
		}
		if out.Settlement != nil {
			_ = p.sendPush(MethodNetSettlePush, *out.Settlement)
		}
		p.setIdle(!outcome.Slashed)
		if !outcome.Slashed && o.s != nil && o.s.State.hub != nil {
			o.s.State.hub.pushNextForPeer(ctx, st, p, now)
		}
		return nil, false

	default:
		return rpc.BuildResponse(http.StatusNotFound, call.PromiseID, []byte("unknown network ZAP method")), false
	}
}
