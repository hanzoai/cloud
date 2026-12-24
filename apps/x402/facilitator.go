package x402

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	protocol "hanzo.ai/commerce/payment/x402"
	"lux.network/geth/crypto"
)

// SettlementStatus tracks the lifecycle of a permissionless facilitator settlement.
type SettlementStatus string

const (
	StatusClaimed  SettlementStatus = "claimed"
	StatusSettled  SettlementStatus = "settled"
	StatusReversed SettlementStatus = "reversed"
)

// Error reasons returned on the wire for permissionless multi-facilitator checks.
const (
	ReasonReplayDetected    = "replay_detected"
	ReasonDuplicateInFlight = "duplicate_in_flight"
	ReasonQuoteInvalid      = "invalid_signed_quote"
	ReasonFacilitatorError  = "facilitator_unavailable"
	ReasonReversed          = "settlement_reversed"
)

// FacilitatorEntry describes one independent x402 facilitator (e.g. a remote
// HTTP facilitator via protocol.Remote, Circle, or a self-hosted settler).
// No single facilitator is mandatory.
type FacilitatorEntry struct {
	ID       string
	Name     string
	URL      string
	Networks []string
	Client   protocol.Facilitator
}

// SupportsNetwork reports whether f serves the given CAIP-2 network.
func (f FacilitatorEntry) SupportsNetwork(network string) bool {
	if len(f.Networks) == 0 {
		return true
	}
	for _, n := range f.Networks {
		if strings.EqualFold(n, network) {
			return true
		}
	}
	return false
}

// FacilitatorRegistry holds zero or more independent x402 facilitators.
type FacilitatorRegistry struct {
	mu      sync.RWMutex
	entries map[string]FacilitatorEntry
	order   []string
}

// NewFacilitatorRegistry creates an empty multi-facilitator registry.
func NewFacilitatorRegistry() *FacilitatorRegistry {
	return &FacilitatorRegistry{entries: make(map[string]FacilitatorEntry)}
}

// Register adds or replaces an independent facilitator by ID.
func (r *FacilitatorRegistry) Register(entry FacilitatorEntry) error {
	if strings.TrimSpace(entry.ID) == "" {
		return errors.New("x402 facilitator: id is required")
	}
	if entry.Client == nil {
		if strings.TrimSpace(entry.URL) == "" {
			return errors.New("x402 facilitator: either Client or URL is required")
		}
		entry.Client = protocol.Remote{URL: strings.TrimRight(entry.URL, "/")}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.entries[entry.ID]; !exists {
		r.order = append(r.order, entry.ID)
	}
	r.entries[entry.ID] = entry
	return nil
}

// Resolve picks an explicit facilitator by ID (if non-empty) or the first
// registered facilitator supporting network.
func (r *FacilitatorRegistry) Resolve(id, network string) (FacilitatorEntry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if id != "" {
		e, ok := r.entries[id]
		if !ok {
			return FacilitatorEntry{}, fmt.Errorf("x402 facilitator: unknown facilitator %q", id)
		}
		if !e.SupportsNetwork(network) {
			return FacilitatorEntry{}, fmt.Errorf("x402 facilitator: %q does not support network %q", id, network)
		}
		return e, nil
	}
	for _, k := range r.order {
		e := r.entries[k]
		if e.SupportsNetwork(network) {
			return e, nil
		}
	}
	return FacilitatorEntry{}, fmt.Errorf("x402 facilitator: no facilitator registered for network %q", network)
}

// List returns all registered facilitators in registration order.
func (r *FacilitatorRegistry) List() []FacilitatorEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]FacilitatorEntry, 0, len(r.order))
	for _, k := range r.order {
		out = append(out, r.entries[k])
	}
	return out
}

// SettlementRecord is one durable, verifiable payment receipt stored in the
// ReplayStore. Its primary key is ReplayKey(network, asset, from, nonce),
// preventing replay across replicas, across resources, and across facilitators.
type SettlementRecord struct {
	ReplayKey      string           `json:"replayKey"`
	QuoteID        string           `json:"quoteId"`
	QuoteDigest    string           `json:"quoteDigest"`
	FacilitatorID  string           `json:"facilitatorId"`
	Network        string           `json:"network"`
	Asset          string           `json:"asset"`
	From           string           `json:"from"`
	PayTo          string           `json:"payTo"`
	Amount         string           `json:"amount"`
	Resource       string           `json:"resource"`
	Status         SettlementStatus `json:"status"`
	TxHash         string           `json:"txHash,omitempty"`
	ReversalReason string           `json:"reversalReason,omitempty"`
	ReceiptDigest  string           `json:"receiptDigest,omitempty"`
	CreatedAt      int64            `json:"createdAt"`
	SettledAt      int64            `json:"settledAt,omitempty"`
	ReversedAt     int64            `json:"reversedAt,omitempty"`
}

// ReplayKey computes the canonical cross-facilitator replay key binding chain,
// token contract, payer address, and 32-byte EIP-3009 nonce.
func ReplayKey(network, asset, from, nonce string) string {
	h := crypto.Keccak256(
		[]byte("hanzo:x402:replay:v1:"),
		[]byte(strings.ToLower(strings.TrimSpace(network))), []byte{0},
		[]byte(strings.ToLower(strings.TrimSpace(asset))), []byte{0},
		[]byte(strings.ToLower(strings.TrimSpace(from))), []byte{0},
		[]byte(strings.ToLower(strings.TrimSpace(nonce))),
	)
	return "0x" + hex.EncodeToString(h)
}

// ComputeReceiptDigest hashes the immutable settlement facts for offline verification.
func ComputeReceiptDigest(rec SettlementRecord) string {
	payload := strings.Join([]string{
		"hanzo:x402:receipt:v1",
		strings.ToLower(rec.ReplayKey),
		rec.QuoteID,
		strings.ToLower(rec.QuoteDigest),
		rec.FacilitatorID,
		strings.ToLower(rec.Network),
		strings.ToLower(rec.Asset),
		strings.ToLower(rec.From),
		strings.ToLower(rec.PayTo),
		rec.Amount,
		rec.Resource,
		strings.ToLower(rec.TxHash),
	}, "|")
	return "0x" + hex.EncodeToString(crypto.Keccak256([]byte(payload)))
}

// ReplayStore persists settlement claims, receipts, and reversals durably across
// replicas and independent facilitators.
type ReplayStore interface {
	Claim(ctx context.Context, rec SettlementRecord) (claimed bool, existing SettlementRecord, err error)
	MarkSettled(ctx context.Context, replayKey, txHash, receiptDigest string, settledAt int64) error
	Unclaim(ctx context.Context, replayKey string) error
	MarkReversed(ctx context.Context, replayKey, reason string, reversedAt int64) error
	Get(ctx context.Context, replayKey string) (SettlementRecord, bool, error)
	List(ctx context.Context, status SettlementStatus) ([]SettlementRecord, error)
}

// SQLReplayStore implements ReplayStore on SQLite or PostgreSQL using the
// shared dialect (strict $1..$n ordering and ON CONFLICT DO NOTHING).
type SQLReplayStore struct {
	db *sql.DB
	d  dialect.Dialect
}

// NewSQLReplayStore initializes the x402_facilitator_receipts table on db.
func NewSQLReplayStore(db *sql.DB) (*SQLReplayStore, error) {
	s := &SQLReplayStore{db: db, d: dialect.Of(db)}
	if err := s.migrate(context.Background()); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SQLReplayStore) migrate(ctx context.Context) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS x402_facilitator_receipts (
	replay_key      TEXT PRIMARY KEY,
	quote_id        TEXT NOT NULL,
	quote_digest    TEXT NOT NULL,
	facilitator_id  TEXT NOT NULL,
	network         TEXT NOT NULL,
	asset           TEXT NOT NULL,
	payer           TEXT NOT NULL,
	pay_to          TEXT NOT NULL,
	amount          TEXT NOT NULL,
	resource        TEXT NOT NULL,
	status          TEXT NOT NULL,
	tx_hash         TEXT NOT NULL DEFAULT '',
	reversal_reason TEXT NOT NULL DEFAULT '',
	receipt_digest  TEXT NOT NULL DEFAULT '',
	created_at      BIGINT NOT NULL,
	settled_at      BIGINT NOT NULL DEFAULT 0,
	reversed_at     BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS ix_x402_fac_status ON x402_facilitator_receipts(status, created_at);
`
	_, err := s.db.ExecContext(ctx, ddl)
	return err
}

func (s *SQLReplayStore) Claim(ctx context.Context, rec SettlementRecord) (bool, SettlementRecord, error) {
	res, err := s.db.ExecContext(ctx, `
INSERT INTO x402_facilitator_receipts (
	replay_key, quote_id, quote_digest, facilitator_id, network, asset,
	payer, pay_to, amount, resource, status, created_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (replay_key) DO NOTHING`,
		rec.ReplayKey, rec.QuoteID, rec.QuoteDigest, rec.FacilitatorID,
		rec.Network, rec.Asset, rec.From, rec.PayTo, rec.Amount, rec.Resource,
		string(StatusClaimed), rec.CreatedAt,
	)
	if err != nil {
		return false, SettlementRecord{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, SettlementRecord{}, err
	}
	if n == 1 {
		rec.Status = StatusClaimed
		return true, rec, nil
	}
	ex, found, err := s.Get(ctx, rec.ReplayKey)
	if err != nil {
		return false, SettlementRecord{}, err
	}
	if !found {
		return false, SettlementRecord{}, errors.New("x402 replay: concurrent claim vanished")
	}
	return false, ex, nil
}

func (s *SQLReplayStore) MarkSettled(ctx context.Context, replayKey, txHash, receiptDigest string, settledAt int64) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE x402_facilitator_receipts
SET status = $1, tx_hash = $2, receipt_digest = $3, settled_at = $4
WHERE replay_key = $5 AND status = $6`,
		string(StatusSettled), txHash, receiptDigest, settledAt, replayKey, string(StatusClaimed),
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("x402 replay: cannot mark %s settled (not in claimed state)", replayKey)
	}
	return nil
}

func (s *SQLReplayStore) Unclaim(ctx context.Context, replayKey string) error {
	_, err := s.db.ExecContext(ctx, `
DELETE FROM x402_facilitator_receipts WHERE replay_key = $1 AND status = $2`,
		replayKey, string(StatusClaimed),
	)
	return err
}

func (s *SQLReplayStore) MarkReversed(ctx context.Context, replayKey, reason string, reversedAt int64) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE x402_facilitator_receipts
SET status = $1, reversal_reason = $2, reversed_at = $3
WHERE replay_key = $4 AND status = $5`,
		string(StatusReversed), reason, reversedAt, replayKey, string(StatusSettled),
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("x402 replay: cannot mark %s reversed (not in settled state)", replayKey)
	}
	return nil
}

func (s *SQLReplayStore) Get(ctx context.Context, replayKey string) (SettlementRecord, bool, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT replay_key, quote_id, quote_digest, facilitator_id, network, asset,
       payer, pay_to, amount, resource, status, tx_hash, reversal_reason,
       receipt_digest, created_at, settled_at, reversed_at
FROM x402_facilitator_receipts WHERE replay_key = $1`, replayKey)
	var rec SettlementRecord
	var status string
	err := row.Scan(
		&rec.ReplayKey, &rec.QuoteID, &rec.QuoteDigest, &rec.FacilitatorID,
		&rec.Network, &rec.Asset, &rec.From, &rec.PayTo, &rec.Amount,
		&rec.Resource, &status, &rec.TxHash, &rec.ReversalReason,
		&rec.ReceiptDigest, &rec.CreatedAt, &rec.SettledAt, &rec.ReversedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return SettlementRecord{}, false, nil
	}
	if err != nil {
		return SettlementRecord{}, false, err
	}
	rec.Status = SettlementStatus(status)
	return rec, true, nil
}

func (s *SQLReplayStore) List(ctx context.Context, status SettlementStatus) ([]SettlementRecord, error) {
	var rows *sql.Rows
	var err error
	if status == "" {
		rows, err = s.db.QueryContext(ctx, `
SELECT replay_key, quote_id, quote_digest, facilitator_id, network, asset,
       payer, pay_to, amount, resource, status, tx_hash, reversal_reason,
       receipt_digest, created_at, settled_at, reversed_at
FROM x402_facilitator_receipts ORDER BY created_at ASC, replay_key ASC`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT replay_key, quote_id, quote_digest, facilitator_id, network, asset,
       payer, pay_to, amount, resource, status, tx_hash, reversal_reason,
       receipt_digest, created_at, settled_at, reversed_at
FROM x402_facilitator_receipts WHERE status = $1 ORDER BY created_at ASC, replay_key ASC`, string(status))
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SettlementRecord
	for rows.Next() {
		var rec SettlementRecord
		var st string
		if err := rows.Scan(
			&rec.ReplayKey, &rec.QuoteID, &rec.QuoteDigest, &rec.FacilitatorID,
			&rec.Network, &rec.Asset, &rec.From, &rec.PayTo, &rec.Amount,
			&rec.Resource, &st, &rec.TxHash, &rec.ReversalReason,
			&rec.ReceiptDigest, &rec.CreatedAt, &rec.SettledAt, &rec.ReversedAt,
		); err != nil {
			return nil, err
		}
		rec.Status = SettlementStatus(st)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// QuotePricer produces a Quote for an incoming HTTP inference request.
type QuotePricer func(r *http.Request) (Quote, error)

// PermissionlessGate enforces wallet-native x402 v2 payment over independent
// facilitators without requiring Hanzo registration or wallet custody:
//
//	402 (+ signed exact quote) -> client signs EIP-3009 -> durable claim ->
//	Facilitator.Verify -> serve inference -> Facilitator.Settle -> PAYMENT-RESPONSE.
//
// If inference fails (HTTP >= 500), Settle is skipped and the claim is released.
type PermissionlessGate struct {
	ProviderKey  *ecdsa.PrivateKey
	Facilitators *FacilitatorRegistry
	Store        ReplayStore
	Pricer       QuotePricer
	Now          func() time.Time
}

func (g *PermissionlessGate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Middleware wraps an inference http.Handler with permissionless x402 payment.
func (g *PermissionlessGate) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payHdr := strings.TrimSpace(r.Header.Get(protocol.HeaderPaymentSignature))
		if payHdr == "" {
			g.writeChallenge(w, r, "")
			return
		}
		quoteHdr := strings.TrimSpace(r.Header.Get(HeaderPaymentQuote))
		if quoteHdr == "" {
			g.writeRefusal(w, http.StatusPaymentRequired, ReasonQuoteInvalid, "missing signed quote header", "")
			return
		}
		sq, err := decodeSignedQuote(quoteHdr)
		if err != nil {
			g.writeRefusal(w, http.StatusPaymentRequired, ReasonQuoteInvalid, err.Error(), "")
			return
		}
		expectedProvider := strings.ToLower(crypto.PubkeyToAddress(g.ProviderKey.PublicKey).Hex())
		if !strings.EqualFold(sq.Provider, expectedProvider) {
			g.writeRefusal(w, http.StatusPaymentRequired, ReasonQuoteInvalid, "quote signer does not match provider", sq.Quote.Network)
			return
		}
		if sq.Quote.Resource != r.URL.Path {
			g.writeRefusal(w, http.StatusPaymentRequired, ReasonQuoteInvalid, "quote resource does not match request path", sq.Quote.Network)
			return
		}

		pay, err := decodePaymentPayload(payHdr)
		if err != nil {
			g.writeRefusal(w, http.StatusPaymentRequired, protocol.ReasonInvalidPayload, err.Error(), sq.Quote.Network)
			return
		}
		parsed, err := BindPaymentToQuote(pay, sq, g.now())
		if err != nil {
			reason := protocol.ReasonSignature
			var pe *protocol.Error
			if errors.As(err, &pe) {
				reason = pe.Reason
			}
			g.writeRefusal(w, http.StatusPaymentRequired, reason, err.Error(), sq.Quote.Network)
			return
		}

		facID := strings.TrimSpace(r.Header.Get(HeaderFacilitator))
		if facID == "" {
			facID = sq.Quote.FacilitatorID
		}
		if sq.Quote.FacilitatorID != "" && facID != sq.Quote.FacilitatorID {
			g.writeRefusal(w, http.StatusPaymentRequired, ReasonQuoteInvalid, "facilitator does not match quote binding", sq.Quote.Network)
			return
		}
		fac, err := g.Facilitators.Resolve(facID, sq.Quote.Network)
		if err != nil {
			g.writeRefusal(w, http.StatusServiceUnavailable, ReasonFacilitatorError, err.Error(), sq.Quote.Network)
			return
		}

		fromHex := "0x" + hex.EncodeToString(parsed.From[:])
		nonceHex := "0x" + hex.EncodeToString(parsed.Nonce[:])
		rkey := ReplayKey(sq.Quote.Network, sq.Quote.Asset, fromHex, nonceHex)
		rec := SettlementRecord{
			ReplayKey:     rkey,
			QuoteID:       sq.Quote.QuoteID,
			QuoteDigest:   sq.Digest,
			FacilitatorID: fac.ID,
			Network:       strings.ToLower(sq.Quote.Network),
			Asset:         strings.ToLower(sq.Quote.Asset),
			From:          strings.ToLower(fromHex),
			PayTo:         strings.ToLower(sq.Quote.PayTo),
			Amount:        sq.Quote.Amount,
			Resource:      sq.Quote.Resource,
			CreatedAt:     g.now().Unix(),
		}
		claimed, existing, err := g.Store.Claim(r.Context(), rec)
		if err != nil {
			g.writeRefusal(w, http.StatusServiceUnavailable, protocol.ReasonSettleError, err.Error(), sq.Quote.Network)
			return
		}
		if !claimed {
			switch existing.Status {
			case StatusClaimed:
				g.writeRefusal(w, http.StatusConflict, ReasonDuplicateInFlight, "duplicate payment authorization already in flight", sq.Quote.Network)
			case StatusReversed:
				g.writeRefusal(w, http.StatusPaymentRequired, ReasonReversed, "authorization belongs to a reversed settlement", sq.Quote.Network)
			default:
				g.writeRefusal(w, http.StatusPaymentRequired, ReasonReplayDetected, "payment authorization already settled", sq.Quote.Network)
			}
			return
		}

		settled := false
		defer func() {
			if !settled {
				_ = g.Store.Unclaim(context.Background(), rkey)
			}
		}()

		req := sq.Quote.Requirements()
		vres, err := fac.Client.Verify(r.Context(), pay, req)
		if err != nil {
			g.writeRefusal(w, http.StatusServiceUnavailable, ReasonFacilitatorError, err.Error(), sq.Quote.Network)
			return
		}
		if !vres.IsValid {
			reason := vres.InvalidReason
			if reason == "" {
				reason = protocol.ReasonSignature
			}
			g.writeRefusal(w, http.StatusPaymentRequired, reason, vres.InvalidMessage, sq.Quote.Network)
			return
		}

		bw := newBufferedWriter()
		next.ServeHTTP(bw, r)
		if bw.status >= http.StatusInternalServerError {
			bw.flushTo(w)
			return
		}

		sres, err := fac.Client.Settle(r.Context(), pay, req)
		if err != nil {
			g.writeRefusal(w, http.StatusServiceUnavailable, ReasonFacilitatorError, err.Error(), sq.Quote.Network)
			return
		}
		if !sres.Success || strings.TrimSpace(sres.Transaction) == "" {
			reason := sres.ErrorReason
			if reason == "" {
				reason = protocol.ReasonSettleError
			}
			g.writeRefusal(w, http.StatusPaymentRequired, reason, sres.ErrorMessage, sq.Quote.Network)
			return
		}

		rec.Status = StatusSettled
		rec.TxHash = sres.Transaction
		rec.SettledAt = g.now().Unix()
		rec.ReceiptDigest = ComputeReceiptDigest(rec)
		if err := g.Store.MarkSettled(r.Context(), rkey, rec.TxHash, rec.ReceiptDigest, rec.SettledAt); err != nil {
			g.writeRefusal(w, http.StatusServiceUnavailable, protocol.ReasonSettleError, err.Error(), sq.Quote.Network)
			return
		}
		settled = true

		if raw, err := json.Marshal(sres); err == nil {
			w.Header().Set(protocol.HeaderPaymentResponse, base64.StdEncoding.EncodeToString(raw))
		}
		w.Header().Set(HeaderFacilitator, fac.ID)
		bw.flushTo(w)
	})
}

func (g *PermissionlessGate) writeChallenge(w http.ResponseWriter, r *http.Request, msg string) {
	q, err := g.Pricer(r)
	if err != nil {
		http.Error(w, "x402 quote unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	if q.Nonce == "" {
		q.Nonce = randomNonce32()
	}
	sq, err := SignQuote(q, g.ProviderKey)
	if err != nil {
		http.Error(w, "x402 quote signing failed: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	pr := protocol.PaymentRequired{
		X402Version: protocol.Version,
		Error:       msg,
		Resource: protocol.ResourceInfo{
			URL: r.URL.Path,
		},
		Accepts: []protocol.PaymentRequirements{sq.Quote.Requirements()},
	}
	if raw, err := json.Marshal(pr); err == nil {
		w.Header().Set(protocol.HeaderPaymentRequired, base64.StdEncoding.EncodeToString(raw))
	}
	if raw, err := json.Marshal(sq); err == nil {
		w.Header().Set(HeaderPaymentQuote, base64.StdEncoding.EncodeToString(raw))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":        "payment_required",
		"x402Version":  protocol.Version,
		"signedQuote":  sq,
		"facilitators": facilitatorIDs(g.Facilitators.List(), sq.Quote.Network),
	})
}

func (g *PermissionlessGate) writeRefusal(w http.ResponseWriter, status int, reason, msg, network string) {
	sres := protocol.SettlementResponse{
		Success:      false,
		ErrorReason:  reason,
		ErrorMessage: msg,
		Network:      network,
	}
	if raw, err := json.Marshal(sres); err == nil {
		w.Header().Set(protocol.HeaderPaymentResponse, base64.StdEncoding.EncodeToString(raw))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(sres)
}

func facilitatorIDs(entries []FacilitatorEntry, network string) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.SupportsNetwork(network) {
			out = append(out, e.ID)
		}
	}
	return slices.Clip(out)
}

func decodeSignedQuote(hdr string) (SignedQuote, error) {
	raw, err := base64.StdEncoding.DecodeString(hdr)
	if err != nil {
		return SignedQuote{}, fmt.Errorf("invalid base64 quote header: %w", err)
	}
	var sq SignedQuote
	if err := json.Unmarshal(raw, &sq); err != nil {
		return SignedQuote{}, fmt.Errorf("invalid quote JSON: %w", err)
	}
	return sq, nil
}

func decodePaymentPayload(hdr string) (protocol.PaymentPayload, error) {
	raw, err := base64.StdEncoding.DecodeString(hdr)
	if err != nil {
		return protocol.PaymentPayload{}, fmt.Errorf("invalid base64 payment header: %w", err)
	}
	var pay protocol.PaymentPayload
	if err := json.Unmarshal(raw, &pay); err != nil {
		return protocol.PaymentPayload{}, fmt.Errorf("invalid payment JSON: %w", err)
	}
	return pay, nil
}

func randomNonce32() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return "0x" + hex.EncodeToString(b[:])
}

type bufferedWriter struct {
	header http.Header
	buf    bytes.Buffer
	status int
}

func newBufferedWriter() *bufferedWriter {
	return &bufferedWriter{header: make(http.Header), status: http.StatusOK}
}

func (b *bufferedWriter) Header() http.Header         { return b.header }
func (b *bufferedWriter) WriteHeader(code int)        { b.status = code }
func (b *bufferedWriter) Write(p []byte) (int, error) { return b.buf.Write(p) }

func (b *bufferedWriter) flushTo(w http.ResponseWriter) {
	for k, vals := range b.header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(b.status)
	_, _ = w.Write(b.buf.Bytes())
}
