// Copyright © 2026 Hanzo AI. MIT License.

package network

// zap.go — ZERO-JSON pure binary bidirectional ZAP push transport for the
// Zen 8 Open Network community compute plane:
//
//	GET /v1/network/zap/:device_id   binary WebSocket carrying raw ZAP RPC envelopes
//
// ZERO encoding/json on the wire: every attach, state transition, task push,
// signed receipt submission, and settlement push uses compact little-endian
// binary ZAP structs (wire version 1), matching hanzod's Rust binary ZAP codec
// bit-for-bit.
//
// Bidirectional ZAP methods:
//   - MethodNetAttach (0x0200): node -> cloud (cap = IAM bearer, payload = binary netAttach)
//   - MethodNetState  (0x0201): node -> cloud (payload = binary netState, ~28 bytes)
//   - MethodNetTaskPush   (0x0202): cloud -> node INSTANT PUSH under attachPromise
//   - MethodNetSubmit     (0x0203): node -> cloud (payload = binary netSubmit)
//   - MethodNetSettlePush (0x0204): cloud -> node INSTANT PUSH under attachPromise

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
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
	"hanzo.ai/cloud/sdk/zapmux"
)

const (
	MethodNetAttach     uint32 = 0x0200
	MethodNetState      uint32 = 0x0201
	MethodNetTaskPush   uint32 = 0x0202
	MethodNetSubmit     uint32 = 0x0203
	MethodNetSettlePush uint32 = 0x0204

	netZapWireVersion   byte = 1
	netZapMaxFrameBytes      = 8 << 20
	netZapPingInterval       = 30 * time.Second
	netZapIdleTimeout        = 90 * time.Second
	netZapWriteTimeout       = 10 * time.Second
)

// ---- Compact Little-Endian Binary ZAP Codec (Zero JSON) ----

type binWriter struct{ b []byte }

func newBinWriter(capHint int) *binWriter { return &binWriter{b: make([]byte, 0, capHint)} }
func (w *binWriter) u8(v byte)            { w.b = append(w.b, v) }
func (w *binWriter) u16(v uint16)         { w.b = binary.LittleEndian.AppendUint16(w.b, v) }
func (w *binWriter) u32(v uint32)         { w.b = binary.LittleEndian.AppendUint32(w.b, v) }
func (w *binWriter) u64(v uint64)         { w.b = binary.LittleEndian.AppendUint64(w.b, v) }
func (w *binWriter) i64(v int64)          { w.u64(uint64(v)) }
func (w *binWriter) f64(v float64)        { w.u64(math.Float64bits(v)) }
func (w *binWriter) str(s string) {
	if len(s) > 0xFFFF {
		s = s[:0xFFFF]
	}
	w.u16(uint16(len(s)))
	w.b = append(w.b, s...)
}

type binReader struct {
	b   []byte
	off int
}

var errTruncatedBin = errors.New("truncated binary ZAP payload")

func (r *binReader) u8() (byte, error) {
	if r.off+1 > len(r.b) {
		return 0, errTruncatedBin
	}
	v := r.b[r.off]
	r.off++
	return v, nil
}
func (r *binReader) u16() (uint16, error) {
	if r.off+2 > len(r.b) {
		return 0, errTruncatedBin
	}
	v := binary.LittleEndian.Uint16(r.b[r.off:])
	r.off += 2
	return v, nil
}
func (r *binReader) u32() (uint32, error) {
	if r.off+4 > len(r.b) {
		return 0, errTruncatedBin
	}
	v := binary.LittleEndian.Uint32(r.b[r.off:])
	r.off += 4
	return v, nil
}
func (r *binReader) u64() (uint64, error) {
	if r.off+8 > len(r.b) {
		return 0, errTruncatedBin
	}
	v := binary.LittleEndian.Uint64(r.b[r.off:])
	r.off += 8
	return v, nil
}
func (r *binReader) i64() (int64, error) {
	v, err := r.u64()
	return int64(v), err
}
func (r *binReader) f64() (float64, error) {
	v, err := r.u64()
	return math.Float64frombits(v), err
}
func (r *binReader) str() (string, error) {
	n, err := r.u16()
	if err != nil {
		return "", err
	}
	if r.off+int(n) > len(r.b) {
		return "", errTruncatedBin
	}
	s := string(r.b[r.off : r.off+int(n)])
	r.off += int(n)
	return s, nil
}

func backendToCode(b entitlement.ComputeBackend) byte {
	switch entitlement.ComputeBackend(strings.ToLower(strings.TrimSpace(string(b)))) {
	case entitlement.BackendMetal:
		return 0
	case entitlement.BackendCUDA:
		return 1
	case entitlement.BackendROCm:
		return 2
	case entitlement.BackendWGPU:
		return 3
	case entitlement.BackendIOSMetal:
		return 4
	case entitlement.BackendCPU:
		return 5
	default:
		return 255
	}
}

func codeToBackend(c byte) entitlement.ComputeBackend {
	switch c {
	case 0:
		return entitlement.BackendMetal
	case 1:
		return entitlement.BackendCUDA
	case 2:
		return entitlement.BackendROCm
	case 3:
		return entitlement.BackendWGPU
	case 4:
		return entitlement.BackendIOSMetal
	case 5:
		return entitlement.BackendCPU
	default:
		return ""
	}
}

func tierToCode(t entitlement.DeviceTier) byte {
	switch t {
	case entitlement.Tier0Edge:
		return 0
	case entitlement.Tier1CPU:
		return 1
	case entitlement.Tier2GPU:
		return 2
	case entitlement.Tier3HighVRAM:
		return 3
	default:
		return 255
	}
}

func taskKindToCode(k entitlement.TaskKind) byte {
	switch entitlement.TaskKind(strings.ToLower(strings.TrimSpace(string(k)))) {
	case entitlement.TaskInferenceShard:
		return 0
	case entitlement.TaskVerifierEval:
		return 1
	case entitlement.TaskLoraStep:
		return 2
	case entitlement.TaskDataSynthesis:
		return 3
	case entitlement.TaskHmemEmbed:
		return 4
	default:
		return 255
	}
}

func codeToTaskKind(c byte) entitlement.TaskKind {
	switch c {
	case 0:
		return entitlement.TaskInferenceShard
	case 1:
		return entitlement.TaskVerifierEval
	case 2:
		return entitlement.TaskLoraStep
	case 3:
		return entitlement.TaskDataSynthesis
	case 4:
		return entitlement.TaskHmemEmbed
	default:
		return ""
	}
}

// EncodeNetAttachBin encodes a node attach payload in pure little-endian binary ZAP.
func EncodeNetAttachBin(in CommunityNodeRegisterIn) []byte {
	w := newBinWriter(128 + len(in.Heartbeats)*9)
	w.u8(netZapWireVersion)
	var flags byte
	if in.OptedIn {
		flags |= 1 << 0
	}
	if in.ConsentSigned {
		flags |= 1 << 1
	}
	w.u8(flags)
	w.u8(backendToCode(entitlement.ComputeBackend(in.Backend)))
	w.u32(uint32(max(0, in.MemoryGB)))
	w.u64(uint64(max(int64(0), in.ChainID)))
	w.f64(in.BaseComputeScore)
	w.f64(in.StakeAmount)
	w.str(in.DeviceID)
	w.str(in.OrgID)
	w.str(in.OwnerSubject)
	w.str(in.ShareScope)
	w.str(in.PublicKey)
	hbCount := len(in.Heartbeats)
	if hbCount > maxHeartbeatBatch {
		hbCount = maxHeartbeatBatch
	}
	w.u16(uint16(hbCount))
	for i := 0; i < hbCount; i++ {
		h := in.Heartbeats[i]
		w.i64(h.Timestamp.UTC().UnixNano())
		var hf byte
		if h.OptedIn {
			hf |= 1 << 0
		}
		if h.Idle {
			hf |= 1 << 1
		}
		if h.Signed {
			hf |= 1 << 2
		}
		w.u8(hf)
	}
	return w.b
}

func decodeNetAttachBin(raw []byte, deviceID string) (CommunityNodeRegisterIn, error) {
	r := &binReader{b: raw}
	ver, err := r.u8()
	if err != nil || ver != netZapWireVersion {
		return CommunityNodeRegisterIn{}, errors.New("unsupported binary attach version")
	}
	flags, err := r.u8()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	beCode, err := r.u8()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	memGB, err := r.u32()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	chainID, err := r.u64()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	baseScore, err := r.f64()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	stakeAmt, err := r.f64()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	devID, err := r.str()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	orgID, err := r.str()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	ownerSub, err := r.str()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	shareScope, err := r.str()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	pubKey, err := r.str()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	hbCount, err := r.u16()
	if err != nil {
		return CommunityNodeRegisterIn{}, err
	}
	if int(hbCount) > maxHeartbeatBatch {
		return CommunityNodeRegisterIn{}, errors.New("too many heartbeats")
	}
	hbs := make([]CommunityHeartbeatSample, 0, hbCount)
	for i := 0; i < int(hbCount); i++ {
		ns, err := r.i64()
		if err != nil {
			return CommunityNodeRegisterIn{}, err
		}
		hf, err := r.u8()
		if err != nil {
			return CommunityNodeRegisterIn{}, err
		}
		hbs = append(hbs, CommunityHeartbeatSample{
			DeviceID:  deviceID,
			Timestamp: time.Unix(0, ns).UTC(),
			OptedIn:   (hf & (1 << 0)) != 0,
			Idle:      (hf & (1 << 1)) != 0,
			Signed:    (hf & (1 << 2)) != 0,
		})
	}
	if devID == "" {
		devID = deviceID
	}
	return CommunityNodeRegisterIn{
		DeviceID:         devID,
		OrgID:            orgID,
		OwnerSubject:     ownerSub,
		ShareScope:       shareScope,
		PublicKey:        pubKey,
		Backend:          string(codeToBackend(beCode)),
		MemoryGB:         int(memGB),
		ChainID:          int64(chainID),
		OptedIn:          (flags & (1 << 0)) != 0,
		ConsentSigned:    (flags & (1 << 1)) != 0,
		BaseComputeScore: baseScore,
		StakeAmount:      stakeAmt,
		Heartbeats:       hbs,
	}, nil
}

func encodeNetAttachAckBin(v CommunityNodeView) []byte {
	w := newBinWriter(96)
	w.u8(netZapWireVersion)
	var flags byte
	if v.OptedIn {
		flags |= 1 << 0
	}
	if v.ConsentSigned {
		flags |= 1 << 1
	}
	if v.Slashed {
		flags |= 1 << 2
	}
	if v.Zen8BetaUnlocked {
		flags |= 1 << 3
	}
	w.u8(flags)
	w.u8(tierToCode(entitlement.DeviceTier(v.Tier)))
	w.u8(byte(v.Stage))
	w.u32(uint32(max(0, v.MemoryGB)))
	w.u64(uint64(max(int64(0), v.ChainID)))
	w.str(v.DeviceID)
	w.str(v.OrgID)
	w.str(v.State)
	return w.b
}

// EncodeNetStateBin encodes a node idle/busy heartbeat state frame (~28 bytes, zero JSON).
func EncodeNetStateBin(s CommunityHeartbeatSample) []byte {
	w := newBinWriter(32 + len(s.DeviceID))
	w.u8(netZapWireVersion)
	var flags byte
	if s.OptedIn {
		flags |= 1 << 0
	}
	if s.Idle {
		flags |= 1 << 1
	}
	if s.Signed {
		flags |= 1 << 2
	}
	w.u8(flags)
	w.i64(s.Timestamp.UTC().UnixNano())
	w.str(s.DeviceID)
	return w.b
}

func decodeNetStateBin(raw []byte, deviceID string) (CommunityHeartbeatSample, error) {
	r := &binReader{b: raw}
	ver, err := r.u8()
	if err != nil || ver != netZapWireVersion {
		return CommunityHeartbeatSample{}, errors.New("unsupported binary state version")
	}
	flags, err := r.u8()
	if err != nil {
		return CommunityHeartbeatSample{}, err
	}
	ns, err := r.i64()
	if err != nil {
		return CommunityHeartbeatSample{}, err
	}
	devID, err := r.str()
	if err != nil {
		return CommunityHeartbeatSample{}, err
	}
	if devID == "" {
		devID = deviceID
	}
	var ts time.Time
	if ns != 0 {
		ts = time.Unix(0, ns).UTC()
	}
	return CommunityHeartbeatSample{
		DeviceID:  devID,
		Timestamp: ts,
		OptedIn:   (flags & (1 << 0)) != 0,
		Idle:      (flags & (1 << 1)) != 0,
		Signed:    (flags & (1 << 2)) != 0,
	}, nil
}

func encodeNetStateAckBin(recorded, settlements uint16) []byte {
	w := newBinWriter(5)
	w.u8(netZapWireVersion)
	w.u16(recorded)
	w.u16(settlements)
	return w.b
}

// EncodeNetTaskPushBin encodes a server-pushed TaskLease frame (zero JSON).
func EncodeNetTaskPushBin(l CommunityTaskLeaseView) []byte {
	w := newBinWriter(192)
	w.u32(MethodNetTaskPush)
	w.u8(netZapWireVersion)
	w.u8(taskKindToCode(entitlement.TaskKind(l.TaskKind)))
	w.u8(tierToCode(entitlement.DeviceTier(l.Tier)))
	w.u8(backendToCode(entitlement.ComputeBackend(l.Backend)))
	var flags byte
	if l.RequiresFullPrecision {
		flags |= 1 << 0
	}
	if l.ConsolidationShard {
		flags |= 1 << 1
	}
	if l.OrthogonalComposition {
		flags |= 1 << 2
	}
	w.u8(flags)
	w.f64(l.ModelParamsB)
	w.i64(l.IssuedAt.UTC().UnixNano())
	w.i64(l.ExpiresAt.UTC().UnixNano())
	w.str(l.LeaseID)
	w.str(l.TaskID)
	w.str(l.DeviceID)
	w.str(l.EpochDate)
	w.str(l.ModelID)
	w.str(l.PayloadHash)
	w.str(l.Nonce)
	return w.b
}

// DecodeNetTaskPushBin decodes a server-pushed TaskLease frame (after stripping the 4-byte opcode).
func DecodeNetTaskPushBin(payload []byte) (CommunityTaskLeaseView, error) {
	r := &binReader{b: payload}
	ver, err := r.u8()
	if err != nil || ver != netZapWireVersion {
		return CommunityTaskLeaseView{}, errors.New("unsupported binary task push version")
	}
	kindCode, err := r.u8()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	tierCode, err := r.u8()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	beCode, err := r.u8()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	flags, err := r.u8()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	paramsB, err := r.f64()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	issuedNS, err := r.i64()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	expiresNS, err := r.i64()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	leaseID, err := r.str()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	taskID, err := r.str()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	deviceID, err := r.str()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	epochDate, err := r.str()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	modelID, err := r.str()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	payloadHash, err := r.str()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	nonce, err := r.str()
	if err != nil {
		return CommunityTaskLeaseView{}, err
	}
	var tierStr string
	switch tierCode {
	case 0:
		tierStr = string(entitlement.Tier0Edge)
	case 1:
		tierStr = string(entitlement.Tier1CPU)
	case 2:
		tierStr = string(entitlement.Tier2GPU)
	case 3:
		tierStr = string(entitlement.Tier3HighVRAM)
	}
	return CommunityTaskLeaseView{
		LeaseID:               leaseID,
		TaskID:                taskID,
		TaskKind:              string(codeToTaskKind(kindCode)),
		DeviceID:              deviceID,
		EpochDate:             epochDate,
		Tier:                  tierStr,
		Backend:               string(codeToBackend(beCode)),
		ModelID:               modelID,
		ModelParamsB:          paramsB,
		PayloadHash:           payloadHash,
		RequiresFullPrecision: (flags & (1 << 0)) != 0,
		ConsolidationShard:    (flags & (1 << 1)) != 0,
		OrthogonalComposition: (flags & (1 << 2)) != 0,
		Nonce:                 nonce,
		IssuedAt:              time.Unix(0, issuedNS).UTC(),
		ExpiresAt:             time.Unix(0, expiresNS).UTC(),
	}, nil
}

// EncodeNetSubmitBin encodes a signed Ed25519 receipt submission in pure binary ZAP.
func EncodeNetSubmitBin(in CommunityTaskSubmitIn) []byte {
	w := newBinWriter(256)
	w.u8(netZapWireVersion)
	w.u8(taskKindToCode(entitlement.TaskKind(in.Payload.TaskKind)))
	var flags byte
	if in.Payload.VerifierPassed {
		flags |= 1 << 0
	}
	obs := 0.0
	if in.ObservedFrobeniusNorm != nil {
		flags |= 1 << 1
		obs = *in.ObservedFrobeniusNorm
	}
	w.u8(flags)
	w.u64(uint64(max(int64(0), in.ChainID)))
	w.f64(in.Payload.VerifierPassRate)
	w.f64(in.Payload.FrobeniusNorm)
	w.f64(in.Payload.CosineSimilarity)
	w.f64(obs)
	w.i64(in.Payload.IssuedAt.UTC().UnixNano())
	w.str(in.ReceiptID)
	w.str(in.Payload.LeaseID)
	w.str(in.Payload.TaskID)
	w.str(in.Payload.DeviceID)
	w.str(in.Payload.EpochDate)
	w.str(in.Payload.Nonce)
	w.str(in.Payload.OutputDigest)
	w.str(in.Signature)
	return w.b
}

func decodeNetSubmitBin(raw []byte) (CommunityTaskSubmitIn, error) {
	r := &binReader{b: raw}
	ver, err := r.u8()
	if err != nil || ver != netZapWireVersion {
		return CommunityTaskSubmitIn{}, errors.New("unsupported binary submit version")
	}
	kindCode, err := r.u8()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	flags, err := r.u8()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	chainID, err := r.u64()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	passRate, err := r.f64()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	frob, err := r.f64()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	cos, err := r.f64()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	obsVal, err := r.f64()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	issuedNS, err := r.i64()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	receiptID, err := r.str()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	leaseID, err := r.str()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	taskID, err := r.str()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	deviceID, err := r.str()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	epochDate, err := r.str()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	nonce, err := r.str()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	outDigest, err := r.str()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	sig, err := r.str()
	if err != nil {
		return CommunityTaskSubmitIn{}, err
	}
	var obsPtr *float64
	if (flags & (1 << 1)) != 0 {
		v := obsVal
		obsPtr = &v
	}
	return CommunityTaskSubmitIn{
		ReceiptID: receiptID,
		ChainID:   int64(chainID),
		Payload: CommunityReceiptPayloadIn{
			LeaseID:          leaseID,
			TaskID:           taskID,
			TaskKind:         string(codeToTaskKind(kindCode)),
			DeviceID:         deviceID,
			EpochDate:        epochDate,
			Nonce:            nonce,
			OutputDigest:     outDigest,
			VerifierPassed:   (flags & (1 << 0)) != 0,
			VerifierPassRate: passRate,
			FrobeniusNorm:    frob,
			CosineSimilarity: cos,
			IssuedAt:         time.Unix(0, issuedNS).UTC(),
		},
		Signature:             sig,
		ObservedFrobeniusNorm: obsPtr,
	}, nil
}

func encodeNetSubmitAckBin(out CommunityTaskSubmitOut) []byte {
	w := newBinWriter(144)
	w.u8(netZapWireVersion)
	var flags byte
	if out.Accepted {
		flags |= 1 << 0
	}
	if out.Slashed {
		flags |= 1 << 1
	}
	if out.Zen8BetaUnlocked {
		flags |= 1 << 2
	}
	if out.Settlement != nil {
		flags |= 1 << 3
	}
	w.u8(flags)
	w.f64(out.SIWeight)
	w.f64(out.CreditEarned)
	w.f64(out.StakeMultiplier)
	w.str(out.ReceiptID)
	w.str(out.ReceiptSHA256)
	w.str(out.Evaluation.State)
	return w.b
}

// DecodeNetSubmitAckBin decodes a binary MethodNetSubmit response.
func DecodeNetSubmitAckBin(raw []byte) (accepted, slashed, unlocked bool, receiptID, receiptSHA, state string, err error) {
	r := &binReader{b: raw}
	ver, err := r.u8()
	if err != nil || ver != netZapWireVersion {
		return false, false, false, "", "", "", errors.New("unsupported binary submit ack version")
	}
	flags, err := r.u8()
	if err != nil {
		return false, false, false, "", "", "", err
	}
	if _, err = r.f64(); err != nil {
		return
	}
	if _, err = r.f64(); err != nil {
		return
	}
	if _, err = r.f64(); err != nil {
		return
	}
	if receiptID, err = r.str(); err != nil {
		return
	}
	if receiptSHA, err = r.str(); err != nil {
		return
	}
	if state, err = r.str(); err != nil {
		return
	}
	return (flags & 1) != 0, (flags & 2) != 0, (flags & 4) != 0, receiptID, receiptSHA, state, nil
}

func encodeNetSettlePushBin(s NetworkSettlementView) []byte {
	w := newBinWriter(128)
	w.u32(MethodNetSettlePush)
	w.u8(netZapWireVersion)
	var kindCode byte
	if strings.EqualFold(s.Kind, "slash") {
		kindCode = 1
	}
	w.u8(kindCode)
	w.u64(uint64(max(int64(0), s.ChainID)))
	w.f64(s.SICredit + s.SlashedAmount)
	w.str(s.SettlementID)
	w.str(s.DeviceID)
	w.str(s.ReceiptID)
	w.str(s.ReceiptSHA256)
	return w.b
}

// ---- Bidirectional ZAP Session Hub ----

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
	if err := p.push(p.attachPromise, http.StatusOK, EncodeNetTaskPushBin(view)); err != nil {
		p.setIdle(true)
		return false
	}
	return true
}

// PushMatching immediately dispatches queued community tasks to connected idle
// nodes over their open bidirectional binary ZAP streams (zero polling, zero JSON).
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
		_ = p.push(p.attachPromise, http.StatusOK, encodeNetSettlePushBin(s))
	}
}

func (o ops) wsZap(c *zip.Ctx) error {
	return o.serveWSZap(c, o.netZapVerifier())
}

// registerOnZapMux mounts the network community ZAP method range (0x0200..0x0204)
// on the single canonical `/v1/zap` multiplexed gateway so clients share ONE
// authenticated connection across all Hanzo services.
func (o ops) registerOnZapMux(m *zapmux.Mux) {
	if m == nil {
		return
	}
	m.HandleRange(MethodNetAttach, MethodNetSettlePush, func(ctx context.Context, sess *zapmux.Session, call rpc.Call) ([]byte, uint32, error) {
		var peer *netZapPeer
		if v, ok := sess.Get("network.peer"); ok {
			peer, _ = v.(*netZapPeer)
		}
		if peer == nil {
			if call.Method != MethodNetAttach {
				return []byte("first network ZAP frame must be MethodNetAttach"), http.StatusBadRequest, nil
			}
			in, err := decodeNetAttachBin(call.Payload, "")
			if err != nil {
				return []byte(err.Error()), http.StatusBadRequest, nil
			}
			deviceID := strings.TrimSpace(in.DeviceID)
			if deviceID == "" {
				return []byte("device_id is required"), http.StatusBadRequest, nil
			}
			if !sess.Who.Super && in.OrgID != "" && in.OrgID != sess.Org {
				return []byte("cannot register a community node for another organization"), http.StatusForbidden, nil
			}
			if in.OrgID == "" {
				in.OrgID = sess.Org
			}
			if in.OwnerSubject == "" {
				in.OwnerSubject = sess.Subject
			}
			if in.ShareScope == "" {
				in.ShareScope = entitlement.CommunityShareScope
			}
			st, err := o.openCommunity()
			if err != nil {
				return []byte("community store unavailable"), http.StatusServiceUnavailable, nil
			}
			if existing, _, ok := st.GetNode(deviceID); ok && !sess.Who.Super && existing.Device.OrgID != sess.Org {
				return []byte("caller does not own this community node"), http.StatusForbidden, nil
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
			saved, cid, eval, err := st.RegisterNode(ctx, entitlement.CommunityNode{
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
			}, in.ChainID, now)
			if err != nil {
				return []byte(err.Error()), http.StatusBadRequest, nil
			}
			p := &netZapPeer{
				deviceID:      deviceID,
				orgID:         saved.Device.OrgID,
				subject:       sess.Subject,
				backend:       saved.Backend,
				attachPromise: call.PromiseID,
				push:          sess.Push,
				idle:          true,
			}
			sess.Set("network.peer", p)
			if o.s != nil && o.s.State.hub != nil {
				o.s.State.hub.attach(p)
				sess.OnClose(func() { o.s.State.hub.detach(deviceID, p) })
			}
			ack := encodeNetAttachAckBin(CommunityNodeView{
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
			})
			_ = sess.Push(call.PromiseID, http.StatusOK, ack)
			if o.s != nil && o.s.State.hub != nil {
				o.s.State.hub.pushNextForPeer(ctx, st, p, now)
			}
			return nil, 0, nil
		}
		resp, _ := o.handleNetZapCall(ctx, peer.deviceID, call, o.netZapVerifier(), sess.Push, &peer)
		if len(resp) > 0 {
			if parsed, err := rpc.ParseResponse(resp); err == nil {
				return parsed.Body, parsed.Status, nil
			}
		}
		return nil, 0, nil
	})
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

		in, err := decodeNetAttachBin(call.Payload, deviceID)
		if err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte(err.Error())), true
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
		if err := pushFn(call.PromiseID, http.StatusOK, encodeNetAttachAckBin(view)); err != nil {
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
		sample, err := decodeNetStateBin(call.Payload, deviceID)
		if err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte(err.Error())), false
		}
		ts := sample.Timestamp
		if ts.IsZero() {
			ts = now
		}
		p.setIdle(sample.Idle)
		_, emitted, err := st.RecordHeartbeats(ctx, []entitlement.Zen8Heartbeat{{
			DeviceID:  deviceID,
			Timestamp: ts,
			OptedIn:   sample.OptedIn,
			Idle:      sample.Idle,
			Signed:    sample.Signed,
		}}, now)
		if err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte(err.Error())), false
		}
		for _, s := range emitted {
			_ = p.push(p.attachPromise, http.StatusOK, encodeNetSettlePushBin(toSettlementView(s)))
		}
		if err := pushFn(call.PromiseID, http.StatusOK, encodeNetStateAckBin(1, uint16(len(emitted)))); err != nil {
			return nil, true
		}
		if sample.Idle && o.s != nil && o.s.State.hub != nil {
			o.s.State.hub.pushNextForPeer(ctx, st, p, now)
		}
		return nil, false

	case MethodNetSubmit:
		in, err := decodeNetSubmitBin(call.Payload)
		if err != nil {
			return rpc.BuildResponse(http.StatusBadRequest, call.PromiseID, []byte(err.Error())), false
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
		if settlement != nil {
			sv := toSettlementView(*settlement)
			out.Settlement = &sv
		}
		if err := pushFn(call.PromiseID, http.StatusOK, encodeNetSubmitAckBin(out)); err != nil {
			return nil, true
		}
		if out.Settlement != nil {
			_ = p.push(p.attachPromise, http.StatusOK, encodeNetSettlePushBin(*out.Settlement))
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
