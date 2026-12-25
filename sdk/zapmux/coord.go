// Copyright © 2026 Hanzo AI. MIT License.

package zapmux

import (
	"encoding/binary"

	"hanzo.ai/cloud/sdk/coord"
)

const coordEventSubject = "zapmux/events"

// EncodeReplicaEventBin encodes one cross-replica event frame in zero-JSON binary:
// [u8 ver=1][u64 LE seq][u16 LE org_len][org][u16 LE topic_len][topic][u32 LE payload_len][payload].
func EncodeReplicaEventBin(org, topic string, seq uint64, payload []byte) []byte {
	on, tn := len(org), len(topic)
	if on > 0xFFFF {
		on = 0xFFFF
	}
	if tn > 0xFFFF {
		tn = 0xFFFF
	}
	out := make([]byte, 1+8+2+on+2+tn+4+len(payload))
	out[0] = WireVersion
	binary.LittleEndian.PutUint64(out[1:9], seq)
	binary.LittleEndian.PutUint16(out[9:11], uint16(on))
	copy(out[11:11+on], org[:on])
	off := 11 + on
	binary.LittleEndian.PutUint16(out[off:off+2], uint16(tn))
	copy(out[off+2:off+2+tn], topic[:tn])
	off += 2 + tn
	binary.LittleEndian.PutUint32(out[off:off+4], uint32(len(payload)))
	copy(out[off+4:], payload)
	return out
}

// DecodeReplicaEventBin decodes one cross-replica binary event frame returning
// a zero-copy slice view into payload.
func DecodeReplicaEventBin(raw []byte) (org, topic string, seq uint64, payload []byte, err error) {
	if len(raw) < 17 || raw[0] != WireVersion {
		return "", "", 0, nil, errBadFrame
	}
	seq = binary.LittleEndian.Uint64(raw[1:9])
	on := int(binary.LittleEndian.Uint16(raw[9:11]))
	if 11+on+2 > len(raw) {
		return "", "", 0, nil, errBadFrame
	}
	org = string(raw[11 : 11+on])
	off := 11 + on
	tn := int(binary.LittleEndian.Uint16(raw[off : off+2]))
	if off+2+tn+4 > len(raw) {
		return "", "", 0, nil, errBadFrame
	}
	topic = string(raw[off+2 : off+2+tn])
	off += 2 + tn
	pn := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	if off+4+pn > len(raw) {
		return "", "", 0, nil, errBadFrame
	}
	return org, topic, seq, raw[off+4 : off+4+pn], nil
}

type coordBroadcaster struct {
	co *coord.Coord
}

func (b *coordBroadcaster) Broadcast(org, topic string, seq uint64, payload []byte) {
	if b == nil || b.co == nil {
		return
	}
	_ = b.co.Publish(coordEventSubject, EncodeReplicaEventBin(org, topic, seq, payload))
}

// AttachCoord wires Hanzo Cloud's AES-sealed, replay-protected cross-replica
// coordination bus (`sdk/coord`) into m so events published on any replica fan
// out immediately to every other replica's live `/v1/zap` subscribers and
// populate their replay rings for pod-failover cursor resume.
//
// `coord.Coord` drops self-echoes automatically, and `DeliverReplicaEvent`
// never re-broadcasts, preventing fanout loops. Returns a cancel function.
func (m *Mux) AttachCoord(co *coord.Coord) func() {
	if co == nil {
		return func() {}
	}
	// Share one deployment-wide AES-256-GCM session ticket key across all replicas.
	_ = m.SetTicketKey(co.DeriveKey("hanzo zapmux ticket v1"))
	// Back cold-pod replay hydration with production KV_URL when shared KV is configured.
	if vs := co.Values("zapmux"); vs != nil {
		m.SetValueStore(vs)
	}
	bc := &coordBroadcaster{co: co}
	m.SetBroadcaster(bc)
	cancel := co.Subscribe(coordEventSubject, func(_ string, frame []byte) {
		org, topic, seq, payload, err := DecodeReplicaEventBin(frame)
		if err != nil {
			return
		}
		m.DeliverReplicaEvent(org, topic, seq, payload)
	}, nil)
	return func() {
		cancel()
		m.evMu.Lock()
		if m.broadcaster == bc {
			m.broadcaster = nil
		}
		m.evMu.Unlock()
	}
}
