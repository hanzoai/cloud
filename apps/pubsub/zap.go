// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package pubsub

// zap.go registers native zero-JSON binary ZAP event-bus opcodes on cloud's
// singular Pure-PQ ZAP multiplexer (sdk/zap on :9653) so PubSub publish,
// request/reply, and broker health ride the same port as /v1/zap subscriptions
// (MethodSubscribe 0x0010 .. MethodEventPush 0x0013) without needing standalone
// :4222/:6222/:8222/:8223 ports once clients speak zap+pq://cloud.zt:9653.
//
// Binary Wire Schema v1 (Little-Endian, str = [u16 LE len][utf8], bytes = [u32 LE len][raw]):
//   - MethodPubSubPublish (0x0400) req : [u8 ver=1][str subject][bytes data]
//   - MethodPubSubPublish          ack : [u8 ver=1][u8 ok][u8 duplicate][u64 LE seq][str stream]
//   - MethodPubSubRequest (0x0401) req : [u8 ver=1][u32 LE timeout_ms][str subject][bytes data]
//   - MethodPubSubRequest          ack : [u8 ver=1][str subject][bytes data]
//   - MethodPubSubHealth  (0x0402) req : empty or [u8 ver=1]
//   - MethodPubSubHealth           ack : [u8 ver=1][u8 ready][u8 ha_enabled][u8 ha_primary][u8 ha_quorum_degraded][u32 LE connections][u32 LE routes][u32 LE streams][u64 LE ha_epoch]

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/apps/pubsub/mq"
	"hanzo.ai/cloud/internal/driver/pubsub/stream"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/sdk/zap"
)

const (
	MethodPubSubPublish uint32 = 0x0400
	MethodPubSubRequest uint32 = 0x0401
	MethodPubSubHealth  uint32 = 0x0402
)

var errBadPubSubZapFrame = errors.New("pubsub zap: malformed binary frame")

// EncodePubSubPublishBin encodes a MethodPubSubPublish request frame.
func EncodePubSubPublishBin(subject string, data []byte) []byte {
	sn := len(subject)
	if sn > 0xFFFF {
		sn = 0xFFFF
	}
	out := make([]byte, 1+2+sn+4+len(data))
	out[0] = zap.WireVersion
	binary.LittleEndian.PutUint16(out[1:3], uint16(sn))
	copy(out[3:3+sn], subject[:sn])
	off := 3 + sn
	binary.LittleEndian.PutUint32(out[off:off+4], uint32(len(data)))
	copy(out[off+4:], data)
	return out
}

// DecodePubSubPublishBin decodes a MethodPubSubPublish request frame.
func DecodePubSubPublishBin(raw []byte) (subject string, data []byte, err error) {
	if len(raw) < 7 || raw[0] != zap.WireVersion {
		return "", nil, errBadPubSubZapFrame
	}
	sn := int(binary.LittleEndian.Uint16(raw[1:3]))
	if 3+sn+4 > len(raw) {
		return "", nil, errBadPubSubZapFrame
	}
	subject = string(raw[3 : 3+sn])
	off := 3 + sn
	dn := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	if off+4+dn > len(raw) {
		return "", nil, errBadPubSubZapFrame
	}
	return subject, raw[off+4 : off+4+dn], nil
}

// EncodePubSubPublishAckBin encodes a MethodPubSubPublish response frame.
func EncodePubSubPublishAckBin(ok, duplicate bool, seq uint64, streamName string) []byte {
	sn := len(streamName)
	if sn > 0xFFFF {
		sn = 0xFFFF
	}
	out := make([]byte, 1+1+1+8+2+sn)
	out[0] = zap.WireVersion
	if ok {
		out[1] = 1
	}
	if duplicate {
		out[2] = 1
	}
	binary.LittleEndian.PutUint64(out[3:11], seq)
	binary.LittleEndian.PutUint16(out[11:13], uint16(sn))
	copy(out[13:], streamName[:sn])
	return out
}

// EncodePubSubRequestBin encodes a MethodPubSubRequest request frame.
func EncodePubSubRequestBin(timeoutMs uint32, subject string, data []byte) []byte {
	sn := len(subject)
	if sn > 0xFFFF {
		sn = 0xFFFF
	}
	out := make([]byte, 1+4+2+sn+4+len(data))
	out[0] = zap.WireVersion
	binary.LittleEndian.PutUint32(out[1:5], timeoutMs)
	binary.LittleEndian.PutUint16(out[5:7], uint16(sn))
	copy(out[7:7+sn], subject[:sn])
	off := 7 + sn
	binary.LittleEndian.PutUint32(out[off:off+4], uint32(len(data)))
	copy(out[off+4:], data)
	return out
}

// DecodePubSubRequestBin decodes a MethodPubSubRequest request frame.
func DecodePubSubRequestBin(raw []byte) (timeoutMs uint32, subject string, data []byte, err error) {
	if len(raw) < 11 || raw[0] != zap.WireVersion {
		return 0, "", nil, errBadPubSubZapFrame
	}
	timeoutMs = binary.LittleEndian.Uint32(raw[1:5])
	sn := int(binary.LittleEndian.Uint16(raw[5:7]))
	if 7+sn+4 > len(raw) {
		return 0, "", nil, errBadPubSubZapFrame
	}
	subject = string(raw[7 : 7+sn])
	off := 7 + sn
	dn := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	if off+4+dn > len(raw) {
		return 0, "", nil, errBadPubSubZapFrame
	}
	return timeoutMs, subject, raw[off+4 : off+4+dn], nil
}

// EncodePubSubReplyBin encodes a MethodPubSubRequest response frame.
func EncodePubSubReplyBin(subject string, data []byte) []byte {
	sn := len(subject)
	if sn > 0xFFFF {
		sn = 0xFFFF
	}
	out := make([]byte, 1+2+sn+4+len(data))
	out[0] = zap.WireVersion
	binary.LittleEndian.PutUint16(out[1:3], uint16(sn))
	copy(out[3:3+sn], subject[:sn])
	off := 3 + sn
	binary.LittleEndian.PutUint32(out[off:off+4], uint32(len(data)))
	copy(out[off+4:], data)
	return out
}

// EncodePubSubHealthBin encodes a MethodPubSubHealth binary response frame.
func EncodePubSubHealthBin(snap readiness.PubSubHealth, includeTelemetry bool) []byte {
	var out [25]byte
	out[0] = zap.WireVersion
	if snap.Ready {
		out[1] = 1
	}
	if includeTelemetry {
		if snap.HA != nil && snap.HA.Enabled {
			out[2] = 1
			if snap.HA.IsPrimary {
				out[3] = 1
			}
			if snap.HA.QuorumDegraded {
				out[4] = 1
			}
			binary.LittleEndian.PutUint64(out[17:25], snap.HA.Epoch)
		}
		if snap.Varz != nil {
			binary.LittleEndian.PutUint32(out[5:9], uint32(max(snap.Varz.Connections, 0)))
			binary.LittleEndian.PutUint32(out[9:13], uint32(max(snap.Varz.Routes, 0)))
		}
		if snap.Jsz != nil {
			binary.LittleEndian.PutUint32(out[13:17], uint32(max(snap.Jsz.Streams, 0)))
		}
	}
	return out[:]
}

// registerZapHandlers wires PubSub's native binary ZAP opcodes onto m (default :9653).
func registerZapHandlers(m *zap.Mux) {
	if m == nil {
		return
	}
	m.HandleRange(MethodPubSubPublish, MethodPubSubHealth, func(ctx context.Context, sess *zap.Session, call rpc.Call) ([]byte, uint32, error) {
		if sess == nil || sess.PublicOnly || sess.Org == "" {
			return []byte("IAM bearer required for pubsub ZAP"), http.StatusUnauthorized, nil
		}
		switch call.Method {
		case MethodPubSubPublish:
			return handleZapPublish(ctx, sess, call.Payload)
		case MethodPubSubRequest:
			return handleZapRequest(ctx, sess, call.Payload)
		case MethodPubSubHealth:
			return handleZapHealth(ctx, sess)
		default:
			return []byte("unknown pubsub ZAP method"), http.StatusNotFound, nil
		}
	})
}

func handleZapPublish(ctx context.Context, sess *zap.Session, payload []byte) ([]byte, uint32, error) {
	rawSubj, data, err := DecodePubSubPublishBin(payload)
	if err != nil {
		return []byte(err.Error()), http.StatusBadRequest, nil
	}
	subj, err := mapSubject(mq.SubjectRoot(sess.Org), rawSubj)
	if err != nil {
		return []byte(err.Error()), http.StatusBadRequest, nil
	}
	js, nc, err := stream.Bus()
	if err != nil {
		return []byte(err.Error()), http.StatusServiceUnavailable, nil
	}
	msg := &nats.Msg{Subject: subj, Data: data}
	if _, err := js.StreamNameBySubject(ctx, subj); err == nil {
		ack, perr := js.PublishMsg(ctx, msg)
		if perr != nil {
			return []byte(perr.Error()), http.StatusServiceUnavailable, nil
		}
		streamName, ok := mq.StreamName(sess.Org, ack.Stream)
		if !ok {
			return []byte("unexpected stream in publish receipt"), http.StatusInternalServerError, nil
		}
		if !ack.Duplicate {
			emitPubsubZap(sess.Org, rawSubj, string(data), streamName, ack.Sequence)
		}
		return EncodePubSubPublishAckBin(true, ack.Duplicate, ack.Sequence, streamName), http.StatusOK, nil
	} else if !errors.Is(err, jetstream.ErrStreamNotFound) {
		return []byte(err.Error()), http.StatusServiceUnavailable, nil
	}
	if err := nc.PublishMsg(msg); err != nil {
		return []byte(err.Error()), http.StatusServiceUnavailable, nil
	}
	if err := nc.FlushTimeout(5 * time.Second); err != nil {
		return []byte(err.Error()), http.StatusServiceUnavailable, nil
	}
	emitPubsubZap(sess.Org, rawSubj, string(data), "", 0)
	return EncodePubSubPublishAckBin(true, false, 0, ""), http.StatusOK, nil
}

func handleZapRequest(ctx context.Context, sess *zap.Session, payload []byte) ([]byte, uint32, error) {
	timeoutMs, rawSubj, data, err := DecodePubSubRequestBin(payload)
	if err != nil {
		return []byte(err.Error()), http.StatusBadRequest, nil
	}
	subj, err := mapSubject(requestRoot(sess.Org), rawSubj)
	if err != nil {
		return []byte(err.Error()), http.StatusBadRequest, nil
	}
	_, nc, err := stream.Bus()
	if err != nil {
		return []byte(err.Error()), http.StatusServiceUnavailable, nil
	}
	wait := clamp(int(timeoutMs), 1, 30_000, 5_000)
	rctx, cancel := context.WithTimeout(ctx, time.Duration(wait)*time.Millisecond)
	defer cancel()
	reply, err := nc.RequestMsgWithContext(rctx, &nats.Msg{Subject: subj, Data: data})
	switch {
	case errors.Is(err, nats.ErrNoResponders):
		return []byte("no responder on subject"), http.StatusNotFound, nil
	case errors.Is(err, context.DeadlineExceeded):
		return []byte("no reply within timeout"), http.StatusRequestTimeout, nil
	case err != nil:
		return []byte(err.Error()), http.StatusServiceUnavailable, nil
	}
	return EncodePubSubReplyBin(unmap(sess.Org, reply.Subject), reply.Data), http.StatusOK, nil
}

func handleZapHealth(ctx context.Context, sess *zap.Session) ([]byte, uint32, error) {
	snap, ok := readiness.CheckPubSubHealth(ctx)
	if !ok {
		snap = readiness.PubSubHealth{Status: "ok", Mode: "zap", Ready: true}
	}
	status := uint32(http.StatusOK)
	if !snap.Ready {
		status = http.StatusServiceUnavailable
	}
	return EncodePubSubHealthBin(snap, sess.Who.Super), status, nil
}
