package x402

import (
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	protocol "hanzo.ai/commerce/payment/x402"
	"lux.network/geth/crypto"
)

const (
	// QuoteVersion is the wire version of a signed exact price quote.
	QuoteVersion = "x402-quote/v1"

	// HeaderPaymentQuote carries the base64-encoded SignedQuote alongside
	// PAYMENT-REQUIRED on 402 challenges and PAYMENT-SIGNATURE on retries.
	HeaderPaymentQuote = "X-X402-Quote"

	// HeaderFacilitator selects an independent facilitator by ID on retry.
	HeaderFacilitator = "X-X402-Facilitator"

	quoteDomainPrefix = "hanzo:x402:quote:v1:"
)

// Quote is an exact, time-bounded price commitment issued by an independent
// inference provider. Because the provider signs every field, neither a client
// nor an intermediary nor a facilitator can alter the price, asset, chain, or
// recipient without invalidating the signature.
type Quote struct {
	Version       string `json:"version"`
	QuoteID       string `json:"quoteId"`
	Resource      string `json:"resource"`
	Model         string `json:"model,omitempty"`
	Network       string `json:"network"`       // CAIP-2 (e.g. "eip155:84532")
	Asset         string `json:"asset"`         // EIP-3009 token contract
	AssetName     string `json:"assetName"`     // EIP-712 domain name
	AssetVersion  string `json:"assetVersion"`  // EIP-712 domain version
	AssetDecimals int    `json:"assetDecimals"` // token decimals (e.g. 6 for USDC)
	Amount        string `json:"amount"`        // exact atomic units (decimal string)
	PayTo         string `json:"payTo"`         // provider payout address (0x...)
	FacilitatorID string `json:"facilitatorId,omitempty"`
	IssuedAt      int64  `json:"issuedAt"`
	ExpiresAt     int64  `json:"expiresAt"`
	Nonce         string `json:"nonce"` // 32-byte 0x-prefixed hex
}

// SignedQuote binds a Quote to the provider's secp256k1 signature and address.
type SignedQuote struct {
	Quote     Quote  `json:"quote"`
	Provider  string `json:"provider"`  // 0x-prefixed lowercase EVM address
	Digest    string `json:"digest"`    // 0x-prefixed 32-byte Keccak-256 digest
	Signature string `json:"signature"` // 0x-prefixed 65-byte recoverable secp256k1 signature
}

// Validate checks structural and syntactic validity of a Quote without touching
// clocks or signatures.
func (q Quote) Validate() error {
	if q.Version != QuoteVersion {
		return fmt.Errorf("x402 quote: unsupported version %q", q.Version)
	}
	if strings.TrimSpace(q.QuoteID) == "" {
		return errors.New("x402 quote: missing quoteId")
	}
	if strings.TrimSpace(q.Resource) == "" {
		return errors.New("x402 quote: missing resource")
	}
	if _, err := parseCAIP2ChainID(q.Network); err != nil {
		return fmt.Errorf("x402 quote: %w", err)
	}
	if _, err := protocol.Address(q.Asset); err != nil {
		return fmt.Errorf("x402 quote: invalid asset address: %w", err)
	}
	if _, err := protocol.Address(q.PayTo); err != nil {
		return fmt.Errorf("x402 quote: invalid payTo address: %w", err)
	}
	if q.AssetName == "" || q.AssetVersion == "" {
		return errors.New("x402 quote: missing EIP-712 assetName or assetVersion")
	}
	if q.AssetDecimals <= 0 || q.AssetDecimals > 18 {
		return fmt.Errorf("x402 quote: invalid assetDecimals %d", q.AssetDecimals)
	}
	amt, ok := new(big.Int).SetString(q.Amount, 10)
	if !ok || amt.Sign() <= 0 {
		return fmt.Errorf("x402 quote: invalid positive amount %q", q.Amount)
	}
	if q.ExpiresAt <= q.IssuedAt {
		return errors.New("x402 quote: expiresAt must be after issuedAt")
	}
	if err := validateNonce32(q.Nonce); err != nil {
		return fmt.Errorf("x402 quote: %w", err)
	}
	return nil
}

// Digest computes the domain-separated Keccak-256 digest over the canonical
// fields of q. Addresses and network strings are normalized to lowercase so
// mixed-case EIP-55 spellings never produce two digests for the same quote.
func (q Quote) Digest() ([32]byte, error) {
	if err := q.Validate(); err != nil {
		return [32]byte{}, err
	}
	norm := q
	norm.Network = strings.ToLower(strings.TrimSpace(q.Network))
	norm.Asset = strings.ToLower(strings.TrimSpace(q.Asset))
	norm.PayTo = strings.ToLower(strings.TrimSpace(q.PayTo))
	norm.Nonce = strings.ToLower(strings.TrimSpace(q.Nonce))
	raw, err := json.Marshal(norm)
	if err != nil {
		return [32]byte{}, err
	}
	hash := crypto.Keccak256([]byte(quoteDomainPrefix), raw)
	var out [32]byte
	copy(out[:], hash)
	return out, nil
}

// Requirements converts the quote into a spec-v2 PaymentRequirements carrying
// the EIP-712 asset domain and quote metadata.
func (q Quote) Requirements() protocol.PaymentRequirements {
	timeout := q.ExpiresAt - q.IssuedAt
	if timeout <= 0 {
		timeout = DefaultMaxTimeoutSeconds
	}
	return protocol.PaymentRequirements{
		Scheme:            protocol.SchemeExact,
		Network:           strings.ToLower(strings.TrimSpace(q.Network)),
		Amount:            q.Amount,
		Asset:             strings.ToLower(strings.TrimSpace(q.Asset)),
		PayTo:             strings.ToLower(strings.TrimSpace(q.PayTo)),
		MaxTimeoutSeconds: timeout,
		Extra: &protocol.Extra{
			AssetTransferMethod: protocol.TransferEIP3009,
			Name:                q.AssetName,
			Version:             q.AssetVersion,
		},
	}
}

// SignQuote signs q with the provider's secp256k1 private key and returns a
// self-verifying SignedQuote.
func SignQuote(q Quote, key *ecdsa.PrivateKey) (SignedQuote, error) {
	if key == nil {
		return SignedQuote{}, errors.New("x402 quote: nil signing key")
	}
	if q.Version == "" {
		q.Version = QuoteVersion
	}
	digest, err := q.Digest()
	if err != nil {
		return SignedQuote{}, err
	}
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		return SignedQuote{}, fmt.Errorf("x402 quote: sign: %w", err)
	}
	provider := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	return SignedQuote{
		Quote:     q,
		Provider:  provider,
		Digest:    "0x" + hex.EncodeToString(digest[:]),
		Signature: "0x" + hex.EncodeToString(sig),
	}, nil
}

// VerifyQuote verifies the cryptographic signature, digest integrity, and time
// window of sq at clock instant now.
func VerifyQuote(sq SignedQuote, now time.Time) error {
	digest, err := sq.Quote.Digest()
	if err != nil {
		return err
	}
	wantDigest := "0x" + hex.EncodeToString(digest[:])
	if !strings.EqualFold(sq.Digest, wantDigest) {
		return errors.New("x402 quote: digest mismatch")
	}
	sigBytes, err := hex.DecodeString(strings.TrimPrefix(sq.Signature, "0x"))
	if err != nil || len(sigBytes) != 65 {
		return errors.New("x402 quote: malformed 65-byte signature")
	}
	pub, err := crypto.SigToPub(digest[:], sigBytes)
	if err != nil {
		return fmt.Errorf("x402 quote: signature recovery failed: %w", err)
	}
	recovered := strings.ToLower(crypto.PubkeyToAddress(*pub).Hex())
	if !strings.EqualFold(recovered, sq.Provider) {
		return fmt.Errorf("x402 quote: signer %s does not match provider %s", recovered, sq.Provider)
	}
	unix := now.Unix()
	if unix < sq.Quote.IssuedAt {
		return errors.New("x402 quote: quote not yet valid")
	}
	if unix > sq.Quote.ExpiresAt {
		return errors.New("x402 quote: quote expired")
	}
	return nil
}

// BindPaymentToQuote verifies both the provider's SignedQuote and the payer's
// EIP-3009 PaymentPayload, ensuring exact amount, chain, asset, and recipient
// binding with zero silent drift.
func BindPaymentToQuote(pay protocol.PaymentPayload, sq SignedQuote, now time.Time) (protocol.Parsed, error) {
	if err := VerifyQuote(sq, now); err != nil {
		return protocol.Parsed{}, err
	}
	req := sq.Quote.Requirements()
	if pay.X402Version != protocol.Version {
		return protocol.Parsed{}, &protocol.Error{Reason: protocol.ReasonInvalidVersion, Message: "unsupported x402Version"}
	}
	if !strings.EqualFold(pay.Accepted.Scheme, protocol.SchemeExact) {
		return protocol.Parsed{}, &protocol.Error{Reason: protocol.ReasonInvalidScheme, Message: "scheme must be exact"}
	}
	if !strings.EqualFold(pay.Accepted.Network, req.Network) {
		return protocol.Parsed{}, &protocol.Error{Reason: protocol.ReasonInvalidNetwork, Message: "accepted network does not match quote"}
	}
	if !strings.EqualFold(pay.Accepted.Asset, req.Asset) {
		return protocol.Parsed{}, &protocol.Error{Reason: protocol.ReasonInvalidRequirements, Message: "accepted asset does not match quote"}
	}
	if !strings.EqualFold(pay.Accepted.PayTo, req.PayTo) {
		return protocol.Parsed{}, &protocol.Error{Reason: protocol.ReasonRecipientMismatch, Message: "accepted payTo does not match quote"}
	}
	if pay.Accepted.Amount != req.Amount {
		return protocol.Parsed{}, &protocol.Error{Reason: protocol.ReasonValueMismatch, Message: "accepted amount does not match quote"}
	}
	if err := protocol.Verify(req, pay); err != nil {
		return protocol.Parsed{}, err
	}
	if err := protocol.InWindow(pay.Payload.Authorization, now); err != nil {
		return protocol.Parsed{}, err
	}
	return pay.Payload.Authorization.Parse()
}

func parseCAIP2ChainID(network string) (int64, error) {
	parts := strings.Split(strings.TrimSpace(network), ":")
	if len(parts) != 2 || !strings.EqualFold(parts[0], "eip155") || parts[1] == "" {
		return 0, fmt.Errorf("invalid CAIP-2 EVM network %q", network)
	}
	n, ok := new(big.Int).SetString(parts[1], 10)
	if !ok || !n.IsInt64() || n.Int64() <= 0 {
		return 0, fmt.Errorf("invalid EVM chain id in %q", network)
	}
	return n.Int64(), nil
}

func validateNonce32(nonce string) error {
	if !strings.HasPrefix(nonce, "0x") && !strings.HasPrefix(nonce, "0X") {
		return errors.New("nonce must be 0x-prefixed 32-byte hex")
	}
	raw, err := hex.DecodeString(nonce[2:])
	if err != nil || len(raw) != 32 {
		return errors.New("nonce must be exactly 32 bytes")
	}
	return nil
}
