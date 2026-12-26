// Copyright © 2026 Hanzo AI. MIT License.

package zapmux

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"

	cloud "hanzo.ai/cloud/sdk"
	iam "hanzo.ai/iam/pkg/model"
)

const (
	kvRingTTL       = 24 * time.Hour
	kvRingMaxEvents = 256
	kvWriteTimeout  = 3 * time.Second
	kvReadTimeout   = 2 * time.Second

	// DefaultTicketTTL is the default validity window for stateless cross-pod
	// AES-256-GCM ZAP session resumption tickets ("ZPT1").
	DefaultTicketTTL = 5 * time.Minute
)

var (
	ticketMagic    = []byte{'Z', 'P', 'T', '1'}
	ticketB64Magic = []byte("WlBUM") // base64url prefix of "ZPT1"
)

// EncodeTicketHeader encodes a raw binary "ZPT1" session ticket as unpadded
// base64url for `X-Zap-Ticket` or `Authorization: Bearer <ticket>`.
func EncodeTicketHeader(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeTicket returns raw binary "ZPT1..." bytes from either a raw binary cap
// frame (zero-copy fast path) or a base64url-encoded HTTP header ticket.
func DecodeTicket(raw []byte) ([]byte, bool) {
	if bytes.HasPrefix(raw, ticketMagic) {
		return raw, true
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, ticketMagic) {
		return trimmed, true
	}
	if bytes.HasPrefix(trimmed, ticketB64Magic) {
		if dec, err := base64.RawURLEncoding.DecodeString(string(trimmed)); err == nil && bytes.HasPrefix(dec, ticketMagic) {
			return dec, true
		}
	}
	return nil, false
}

// IsTicket reports whether raw is a "ZPT1" stateless session ticket.
func IsTicket(raw []byte) bool {
	_, ok := DecodeTicket(raw)
	return ok
}

// ValueStore is the minimal KV persistence contract satisfied directly by
// `*coord.Values` (backed by production `KV_URL` Valkey / Hanzo KV).
type ValueStore interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
}

// SetValueStore installs a shared KV store (typically `co.Values("zapmux")` on
// `KV_URL`) so every Cloud replica stays 100% stateless: cold-booting pods
// hydrate missed events from KV on `MethodSubscribe(cursor_seq > 0)`.
func (m *Mux) SetValueStore(vs ValueStore) {
	m.evMu.Lock()
	m.kv = vs
	m.evMu.Unlock()
}

// SetTicketKey installs a 32-byte AES-256-GCM key shared across all replicas
// in a deployment (derived from `coord.Coord.DeriveKey("hanzo zapmux ticket v1")`)
// for sub-microsecond stateless session resumption tickets (`MethodTicket = 0x0003`).
func (m *Mux) SetTicketKey(key32 []byte) error {
	if len(key32) != 32 {
		return errors.New("zapmux: ticket key must be 32 bytes")
	}
	block, err := aes.NewCipher(key32)
	if err != nil {
		return err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.ticketAEAD = aead
	m.mu.Unlock()
	return nil
}

func (m *Mux) activeTicketAEAD() cipher.AEAD {
	m.mu.RLock()
	a := m.ticketAEAD
	m.mu.RUnlock()
	if a != nil {
		return a
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ticketAEAD == nil {
		var key [32]byte
		_, _ = rand.Read(key[:])
		block, _ := aes.NewCipher(key[:])
		m.ticketAEAD, _ = cipher.NewGCM(block)
	}
	return m.ticketAEAD
}

// IssueTicket mints a compact zero-JSON AES-256-GCM stateless session resumption
// ticket valid across every Cloud replica holding the deployment's ticket key.
//
// Wire layout:
//
//	[4B "ZPT1"][12B GCM nonce][GCM ciphertext+tag of:
//	  [u8 ver=1][i64 LE exp_unix][u64 LE sess_id][u8 flags (bit0=super)]
//	  [u16 LE org_len][org][u16 LE sub_len][subject][u16 LE user_len][user]]
func (m *Mux) IssueTicket(sess *Session, ttl time.Duration) ([]byte, error) {
	if ttl <= 0 {
		ttl = DefaultTicketTTL
	}
	return m.issueTicketAt(sess, time.Now().UTC().Add(ttl))
}

func (m *Mux) issueTicketAt(sess *Session, exp time.Time) ([]byte, error) {
	if sess == nil || sess.Org == "" || sess.Who.Subject == "" {
		return nil, errors.New("zapmux: unauthenticated session")
	}
	aead := m.activeTicketAEAD()
	org, sub, user := sess.Org, sess.Who.Subject, sess.Subject
	plain := make([]byte, 0, 1+8+8+1+2+len(org)+2+len(sub)+2+len(user))
	plain = append(plain, WireVersion)
	plain = binary.LittleEndian.AppendUint64(plain, uint64(exp.UTC().Unix()))
	plain = binary.LittleEndian.AppendUint64(plain, sess.ID)
	var flags byte
	if sess.Who.Super {
		flags |= 1 << 0
	}
	plain = append(plain, flags)
	plain = appendStr16(plain, org)
	plain = appendStr16(plain, sub)
	plain = appendStr16(plain, user)

	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(ticketMagic)+len(nonce)+len(plain)+aead.Overhead())
	out = append(out, ticketMagic...)
	out = append(out, nonce...)
	out = aead.Seal(out, nonce, plain, ticketMagic)
	return out, nil
}

// VerifyTicket validates a "ZPT1" stateless AES-256-GCM session ticket in
// sub-microsecond local time with zero IAM/OIDC/KV roundtrips. Accepts both
// raw binary "ZPT1..." frames and HTTP-header-safe encoded tickets.
func (m *Mux) VerifyTicket(raw []byte) (cloud.VerifiedIdentity, uint64, bool) {
	raw, ok := DecodeTicket(raw)
	if !ok {
		return cloud.VerifiedIdentity{}, 0, false
	}
	aead := m.activeTicketAEAD()
	ns := aead.NonceSize()
	if len(raw) < len(ticketMagic)+ns+aead.Overhead()+24 {
		return cloud.VerifiedIdentity{}, 0, false
	}
	nonce := raw[len(ticketMagic) : len(ticketMagic)+ns]
	ct := raw[len(ticketMagic)+ns:]
	plain, err := aead.Open(nil, nonce, ct, ticketMagic)
	if err != nil || len(plain) < 24 || plain[0] != WireVersion {
		return cloud.VerifiedIdentity{}, 0, false
	}
	expUnix := int64(binary.LittleEndian.Uint64(plain[1:9]))
	if time.Now().UTC().Unix() > expUnix {
		return cloud.VerifiedIdentity{}, 0, false
	}
	sessID := binary.LittleEndian.Uint64(plain[9:17])
	flags := plain[17]
	off := 18
	org, next, ok := readStr16(plain, off)
	if !ok || org == "" {
		return cloud.VerifiedIdentity{}, 0, false
	}
	sub, next, ok := readStr16(plain, next)
	if !ok || sub == "" {
		return cloud.VerifiedIdentity{}, 0, false
	}
	user, _, ok := readStr16(plain, next)
	if !ok {
		return cloud.VerifiedIdentity{}, 0, false
	}
	return cloud.VerifiedIdentity{
		Subject: sub,
		User:    user,
		Owner:   org,
		Super:   (flags & (1 << 0)) != 0,
		Orgs:    []iam.OrgRef{{Org: org, Role: "member"}},
	}, sessID, true
}

// EncodeEventRingBin encodes a tenant's bounded event replay ring in pure
// little-endian binary (zero JSON):
// [u8 ver=1][u32 LE count]([u64 LE seq][u16 LE topic_len][topic][u32 LE pay_len][payload])...
func EncodeEventRingBin(events []Event) []byte {
	if len(events) > kvRingMaxEvents {
		events = events[len(events)-kvRingMaxEvents:]
	}
	total := 1 + 4
	for _, ev := range events {
		total += 8 + 2 + len(ev.Topic) + 4 + len(ev.Payload)
	}
	out := make([]byte, 0, total)
	out = append(out, WireVersion)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(events)))
	for _, ev := range events {
		out = binary.LittleEndian.AppendUint64(out, ev.Seq)
		out = appendStr16(out, ev.Topic)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(ev.Payload)))
		out = append(out, ev.Payload...)
	}
	return out
}

// DecodeEventRingBin decodes a binary tenant event replay ring persisted in KV.
func DecodeEventRingBin(org string, raw []byte) ([]Event, error) {
	if len(raw) < 5 || raw[0] != WireVersion {
		return nil, errBadFrame
	}
	count := int(binary.LittleEndian.Uint32(raw[1:5]))
	if count > kvRingMaxEvents {
		return nil, errBadFrame
	}
	out := make([]Event, 0, count)
	off := 5
	for i := 0; i < count; i++ {
		if off+8 > len(raw) {
			return nil, errBadFrame
		}
		seq := binary.LittleEndian.Uint64(raw[off : off+8])
		off += 8
		topic, next, ok := readStr16(raw, off)
		if !ok || next+4 > len(raw) {
			return nil, errBadFrame
		}
		pn := int(binary.LittleEndian.Uint32(raw[next : next+4]))
		off = next + 4
		if off+pn > len(raw) {
			return nil, errBadFrame
		}
		cp := make([]byte, pn)
		copy(cp, raw[off:off+pn])
		off += pn
		out = append(out, Event{Seq: seq, Org: org, Topic: topic, Payload: cp})
	}
	return out, nil
}

func (m *Mux) persistRingAsync(kv ValueStore, org string, seq uint64, snapshot []Event) {
	if kv == nil || org == "" || len(snapshot) == 0 {
		return
	}
	raw := EncodeEventRingBin(snapshot)
	go func() {
		m.kvWriteMu.Lock()
		defer m.kvWriteMu.Unlock()
		if m.kvLatestSeq == nil {
			m.kvLatestSeq = make(map[string]uint64)
		}
		if seq <= m.kvLatestSeq[org] {
			return // newer snapshot already persisted; never overwrite backwards
		}
		ctx, cancel := context.WithTimeout(context.Background(), kvWriteTimeout)
		defer cancel()
		if err := kv.Set(ctx, "log:"+org, raw, kvRingTTL); err == nil {
			m.kvLatestSeq[org] = seq
		}
	}()
}

// hydrateFromKV loads persisted events for org from shared KV (KV_URL) into the
// pod's local replay ring so cold-booting or autoscaled pods replay missed events
// cleanly across pod restarts and failovers.
func (m *Mux) hydrateFromKV(kv ValueStore, org string) {
	if kv == nil || org == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), kvReadTimeout)
	defer cancel()
	raw, ok, err := kv.Get(ctx, "log:"+org)
	if err != nil || !ok || len(raw) == 0 {
		return
	}
	evs, err := DecodeEventRingBin(org, raw)
	if err != nil || len(evs) == 0 {
		return
	}
	m.evMu.Lock()
	defer m.evMu.Unlock()
	existing := m.logs[org]
	seen := make(map[uint64]bool, len(existing))
	for _, e := range existing {
		seen[e.Seq] = true
	}
	merged := make([]Event, 0, len(evs)+len(existing))
	for _, e := range evs {
		if !seen[e.Seq] {
			merged = append(merged, e)
			seen[e.Seq] = true
		}
		if e.Seq > m.seq {
			m.seq = e.Seq
		}
	}
	merged = append(merged, existing...)
	if len(merged) > m.logCap {
		merged = merged[len(merged)-m.logCap:]
	}
	m.logs[org] = merged
}

func appendStr16(dst []byte, s string) []byte {
	if len(s) > 0xFFFF {
		s = s[:0xFFFF]
	}
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(s)))
	return append(dst, s...)
}

func readStr16(src []byte, off int) (string, int, bool) {
	if off+2 > len(src) {
		return "", off, false
	}
	n := int(binary.LittleEndian.Uint16(src[off : off+2]))
	if off+2+n > len(src) {
		return "", off, false
	}
	return string(src[off+2 : off+2+n]), off + 2 + n, true
}
