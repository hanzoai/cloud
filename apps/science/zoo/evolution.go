package zoo

// evolution.go — Public Zen 8 Live-Research Federated Evolution Coordinator API
// (`/v1/zoo/evolution/rounds`, `/v1/zoo/evolution/rounds/active`, `/v1/zoo/evolution/deltas`).
//
// Wire-compatible with pure-Rust `hanzo-evo federate` (`zen8-fed-delta/v1`
// `FederatedDeltaEnvelope`), enforcing fail-closed opt-in consent, strict 64-hex
// SHA-256 digests, CR/LF injection blocking, zero PII/street-address/ZIP/Co-CEO
// metadata leakage, 3-way Sybil deduplication on `(round_id, contributor_node_id)`,
// `(round_id, payload_sha256)`, and `(round_id, ml_dsa_65_pubkey_hex)`, exact NIST
// FIPS 204 ML-DSA-65 wire-length validation, non-zero L2 norm verification, and
// real-time `federated_delta_submitted` event publication over sdk/bus + ZAP.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	// FederatedDeltaEnvelopeSchema is the canonical wire schema shared with `hanzo-evo federate`.
	FederatedDeltaEnvelopeSchema = "zen8-fed-delta/v1"

	// FederatedPromotionGate is the mandatory fail-closed promotion requirement for Zen 8 epochs.
	FederatedPromotionGate = "12/12 hanzo-gate + blind SEI v1.0"

	// CanonicalOrgLocation is the sole approved corporate attribution string (zero street addresses or ZIP codes).
	CanonicalOrgLocation = "Hanzo AI, Inc. · San Francisco, CA"
	CanonicalOrgURL      = "https://hanzo.ai"

	// DefaultZen8GenesisBaseSHA256 pins the initial Zen 8 live-research federated round baseline
	// (replaced with the certified Zen 7 v2h -> Zen 8 r0 SHA256SUMS root upon round rotation).
	DefaultZen8GenesisBaseSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	// Exact NIST FIPS 204 ML-DSA-65 hex lengths: 1952B pubkey (3904 hex), 3309B signature (6618 hex).
	mldsa65PubkeyHexLen = 1952 * 2
	mldsa65SigHexLen    = 3309 * 2

	minEvolutionObservedL2Norm = 1e-12
	maxEvolutionNodeIDLen      = 128
	maxEvolutionEvalSummaryLen = 16384
	defaultEvolutionDeltaLimit = 100
	maxEvolutionDeltaLimit     = 500
)

var (
	errEvolutionDuplicateContributor = errors.New("duplicate contributor submission for round")
	errEvolutionDuplicatePayload     = errors.New("duplicate payload_sha256 submission for round")
	errEvolutionDuplicatePubkey      = errors.New("duplicate ml_dsa_65_pubkey_hex submission for round")
)

var (
	validRoundStatuses = map[string]bool{
		"preparing":   true,
		"active":      true,
		"open":        true,
		"aggregating": true,
		"gating":      true,
		"promoted":    true,
		"halted":      true,
		"closed":      true,
	}
	validDeltaEncodings = map[string]bool{
		"safetensors": true,
		"bitdelta":    true,
		"lowrank-i8":  true,
		"ple_bank":    true,
	}
	// Strictly generic fail-closed privacy / policy / leadership patterns aligned with
	// `hanzo-evo federate` `scan_text_violations` (zero literal restricted addresses/ZIPs).
	fedCoCEOPattern         = regexp.MustCompile(`(?i)\bco[\s\-_]*ceo\b`)
	fedStreetAddressPattern = regexp.MustCompile(`(?i)(?:\bsuite\s+\d{1,5}\b|\bapt\.?\s*#?\s*\d{1,5}\b|\bunit\s+#?\s*\d{1,5}\b|\bp\.?\s*o\.?\s*box\s+\d+\b|\b\d{1,6}\s+(?:[A-Za-z0-9.\-]+\s+){1,3}(?:street|st\.?|avenue|ave\.?|boulevard|blvd\.?|road|rd\.?|drive|dr\.?|lane|ln\.?|court|ct\.?|way|parkway|pkwy\.?|plaza|building|bldg\.?|terrace|ter\.?|circle|cir\.?|place|pl\.?)\b)`)
	fedZIPPattern           = regexp.MustCompile(`(?i)(?:\b(?:zip|postal)(?:\s*code)?\s*[:=#]?\s*\d{5}(?:-\d{4})?\b|\b(?:AL|AK|AZ|AR|CA|CO|CT|DE|FL|GA|HI|ID|IL|IN|IA|KS|KY|LA|ME|MD|MA|MI|MN|MS|MO|MT|NE|NV|NH|NJ|NM|NY|NC|ND|OH|OK|OR|PA|RI|SC|SD|TN|TX|UT|VT|VA|WA|WV|WI|WY|DC)\s+\d{5}(?:-\d{4})?\b)`)
	fedLocalPathPattern     = regexp.MustCompile(`(?i)(?:/Users/[^/\s]+|/home/[^/\s]+|/data/[^/\s]+|/tmp/[^/\s]+|[A-Za-z]:\\[^\s]+)`)
)

// EvolutionRound describes one public Zen 8 federated evolution round on `zoo.network`.
type EvolutionRound struct {
	RoundID              string  `json:"round_id"`
	ModelID              string  `json:"model_id"`
	Family               string  `json:"family"`
	Generation           string  `json:"generation"`
	Status               string  `json:"status"`
	BaseCheckpointSHA256 string  `json:"base_checkpoint_sha256"`
	PromotionGate        string  `json:"promotion_gate"`
	MinCosine            float64 `json:"min_cosine"`
	MaxRelFrob           float64 `json:"max_rel_frob"`
	TrimFraction         float64 `json:"trim_fraction"`
	MaxNormRatio         float64 `json:"max_norm_ratio"`
	TargetSubspace       string  `json:"target_subspace,omitempty"`
	Description          string  `json:"description,omitempty"`
	AcceptedDeltas       int     `json:"accepted_deltas"`
	PendingDeltas        int     `json:"pending_deltas"`
	RejectedDeltas       int     `json:"rejected_deltas"`
	CreatedAt            string  `json:"created_at,omitempty"`
	UpdatedAt            string  `json:"updated_at,omitempty"`
	UpdatedBy            string  `json:"updated_by,omitempty"`
}

// UpsertEvolutionRoundIn is the admin-authenticated request body for POST /v1/zoo/evolution/rounds.
type UpsertEvolutionRoundIn struct {
	RoundID              string   `json:"round_id"`
	ModelID              string   `json:"model_id,omitempty"`
	Family               string   `json:"family,omitempty"`
	Generation           string   `json:"generation,omitempty"`
	Status               string   `json:"status,omitempty"`
	BaseCheckpointSHA256 string   `json:"base_checkpoint_sha256"`
	PromotionGate        string   `json:"promotion_gate,omitempty"`
	MinCosine            *float64 `json:"min_cosine,omitempty"`
	MaxRelFrob           *float64 `json:"max_rel_frob,omitempty"`
	TrimFraction         *float64 `json:"trim_fraction,omitempty"`
	MaxNormRatio         *float64 `json:"max_norm_ratio,omitempty"`
	TargetSubspace       string   `json:"target_subspace,omitempty"`
	Description          string   `json:"description,omitempty"`
}

// EvolutionRoundsOut is returned by GET /v1/zoo/evolution/rounds.
type EvolutionRoundsOut struct {
	Visibility  string           `json:"visibility"`
	Network     string           `json:"network"`
	ActiveRound *EvolutionRound  `json:"active_round,omitempty"`
	Rounds      []EvolutionRound `json:"rounds"`
	Total       int              `json:"total"`
}

// EvolutionRoundOut is returned by GET /v1/zoo/evolution/rounds/active and POST /v1/zoo/evolution/rounds.
type EvolutionRoundOut struct {
	Visibility string         `json:"visibility"`
	Network    string         `json:"network"`
	Round      EvolutionRound `json:"round"`
}

// FederatedDeltaEnvelope matches `hanzo-evo federate` (`zen8-fed-delta/v1`) for
// POST /v1/zoo/evolution/deltas. `payload_path` is accepted for envelope compatibility
// but NEVER stored verbatim or returned in public receipts.
type FederatedDeltaEnvelope struct {
	SchemaVersion        string         `json:"schema_version"`
	RoundID              string         `json:"round_id"`
	BaseCheckpointSHA256 string         `json:"base_checkpoint_sha256"`
	ContributorNodeID    string         `json:"contributor_node_id"`
	OptInConsent         bool           `json:"opt_in_consent"`
	PayloadPath          string         `json:"payload_path,omitempty"`
	PayloadSHA256        string         `json:"payload_sha256"`
	PayloadEncoding      string         `json:"payload_encoding,omitempty"`
	MaxRelFrob           float64        `json:"max_rel_frob"`
	ObservedL2Norm       float64        `json:"observed_l2_norm"`
	HardwareArch         string         `json:"hardware_arch"`
	LocalEvalSummary     map[string]any `json:"local_eval_summary,omitempty"`
	MLDSA65PubkeyHex     string         `json:"ml_dsa_65_pubkey_hex,omitempty"`
	SignatureHex         string         `json:"signature_hex,omitempty"`
	CreatedAtUTC         string         `json:"created_at_utc,omitempty"`
	Organization         string         `json:"organization,omitempty"`
	URL                  string         `json:"url,omitempty"`
}

// EvolutionDeltaRecord is the internal stored delta submission record.
type EvolutionDeltaRecord struct {
	ID                   string         `json:"id"`
	RoundID              string         `json:"round_id"`
	SchemaVersion        string         `json:"schema_version"`
	BaseCheckpointSHA256 string         `json:"base_checkpoint_sha256"`
	ContributorNodeID    string         `json:"contributor_node_id"`
	ContributorActor     string         `json:"contributor_actor,omitempty"`
	OptInConsent         bool           `json:"opt_in_consent"`
	PayloadSHA256        string         `json:"payload_sha256"`
	PayloadEncoding      string         `json:"payload_encoding"`
	MaxRelFrob           float64        `json:"max_rel_frob"`
	ObservedL2Norm       float64        `json:"observed_l2_norm"`
	HardwareArch         string         `json:"hardware_arch"`
	LocalEvalSummary     map[string]any `json:"local_eval_summary,omitempty"`
	MLDSA65PubkeyHex     string         `json:"ml_dsa_65_pubkey_hex,omitempty"`
	SignatureHex         string         `json:"signature_hex,omitempty"`
	Organization         string         `json:"organization"`
	URL                  string         `json:"url"`
	Status               string         `json:"status"`
	CreatedAt            string         `json:"created_at"`
	ReceivedAt           string         `json:"received_at"`
}

// EvolutionDeltaReceipt is the sanitized public delta receipt returned by
// POST /v1/zoo/evolution/deltas and GET /v1/zoo/evolution/deltas (zero raw paths or PII).
// Note: cryptographic ML-DSA-65 signature verification executes inside `hanzo-evo federate verify-delta`;
// the coordinator validates exact FIPS 204 wire lengths (`ml_dsa_65_format_valid`) at intake.
type EvolutionDeltaReceipt struct {
	ID                    string         `json:"id"`
	RoundID               string         `json:"round_id"`
	SchemaVersion         string         `json:"schema_version"`
	BaseCheckpointSHA256  string         `json:"base_checkpoint_sha256"`
	ContributorNodeID     string         `json:"contributor_node_id"`
	OptInConsent          bool           `json:"opt_in_consent"`
	PayloadSHA256         string         `json:"payload_sha256"`
	PayloadEncoding       string         `json:"payload_encoding"`
	MaxRelFrob            float64        `json:"max_rel_frob"`
	ObservedL2Norm        float64        `json:"observed_l2_norm"`
	HardwareArch          string         `json:"hardware_arch"`
	LocalEvalSummary      map[string]any `json:"local_eval_summary,omitempty"`
	SignaturePresent      bool           `json:"signature_present"`
	MLDSA65FormatValid    bool           `json:"ml_dsa_65_format_valid"`
	SignatureVerification string         `json:"signature_verification"`
	Organization          string         `json:"organization"`
	URL                   string         `json:"url"`
	Status                string         `json:"status"`
	PromotionGate         string         `json:"promotion_gate"`
	CreatedAt             string         `json:"created_at"`
	ReceivedAt            string         `json:"received_at"`
}

// ListEvolutionDeltasIn filters GET /v1/zoo/evolution/deltas.
type ListEvolutionDeltasIn struct {
	RoundID string `json:"round_id"`
	Status  string `json:"status"`
	Limit   int    `json:"limit"`
}

// EvolutionDeltaOut is returned by POST /v1/zoo/evolution/deltas.
type EvolutionDeltaOut struct {
	Visibility string                `json:"visibility"`
	Network    string                `json:"network"`
	Delta      EvolutionDeltaReceipt `json:"delta"`
}

// EvolutionDeltasOut is returned by GET /v1/zoo/evolution/deltas.
type EvolutionDeltasOut struct {
	Visibility string                  `json:"visibility"`
	Network    string                  `json:"network"`
	RoundID    string                  `json:"round_id,omitempty"`
	Limit      int                     `json:"limit"`
	Deltas     []EvolutionDeltaReceipt `json:"deltas"`
	Total      int                     `json:"total"`
}

// ── Seeded Baseline Public Rounds ────────────────────────────────────────────

func defaultEvolutionRounds() []EvolutionRound {
	return []EvolutionRound{
		{
			RoundID:              "zen8-evolve-r0",
			ModelID:              "zen8",
			Family:               SpeciesZen,
			Generation:           "zen8",
			Status:               "preparing",
			BaseCheckpointSHA256: DefaultZen8GenesisBaseSHA256,
			PromotionGate:        FederatedPromotionGate,
			MinCosine:            0.25,
			MaxRelFrob:           0.05,
			TrimFraction:         0.20,
			MaxNormRatio:         5.0,
			TargetSubspace:       "Canonical BF16 genesis master (Zen 7 v2h 12/12 certified -> Zen 8 r0)",
			Description:          "Zen 8 Genesis preparation round derived from canonical 16-bit BF16 master; requires dual-format 12/12 hanzo-gate before public HF release.",
			CreatedAt:            "2026-12-30T00:00:00Z",
			UpdatedAt:            "2026-12-30T00:00:00Z",
		},
		{
			RoundID:              "zen8-evolve-r1",
			ModelID:              "zen8",
			Family:               SpeciesZen,
			Generation:           "zen8",
			Status:               "active",
			BaseCheckpointSHA256: DefaultZen8GenesisBaseSHA256,
			PromotionGate:        FederatedPromotionGate,
			MinCosine:            0.25,
			MaxRelFrob:           0.05,
			TrimFraction:         0.20,
			MaxNormRatio:         5.0,
			TargetSubspace:       "L24..35 dense projections (57 modules) / L16..39 shared routed experts",
			Description:          "Zen 8 public live-research opt-in federated evolution Round 1 on zoo.network. Accepts ML-DSA-65 signed zen8-fed-delta/v1 BitDelta/LoRA envelopes for Byzantine-robust aggregation.",
			CreatedAt:            "2026-12-30T00:00:00Z",
			UpdatedAt:            "2026-12-30T00:00:00Z",
		},
	}
}

// ── Fail-Closed Validators & Sanitizers ──────────────────────────────────────

func validateSingleLineField(val, field string, required bool) (string, error) {
	if strings.ContainsAny(val, "\r\n\x00") {
		return "", zip.Errorf(http.StatusUnprocessableEntity, "%s must not contain CR/LF or NUL control characters", field)
	}
	trimmed := strings.TrimSpace(val)
	if required && trimmed == "" {
		return "", zip.Errorf(http.StatusUnprocessableEntity, "%s is required", field)
	}
	return trimmed, nil
}

func validateHexSHA256(raw, field string) (string, error) {
	val, err := validateSingleLineField(raw, field, true)
	if err != nil {
		return "", err
	}
	norm := strings.ToLower(val)
	if len(norm) != 64 {
		return "", zip.Errorf(http.StatusUnprocessableEntity, "%s must be a 64-character lowercase hex SHA-256 digest", field)
	}
	allZero := true
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isHex {
			return "", zip.Errorf(http.StatusUnprocessableEntity, "%s must be valid hexadecimal", field)
		}
		if c != '0' {
			allZero = false
		}
	}
	if allZero {
		return "", zip.Errorf(http.StatusUnprocessableEntity, "%s must be a non-zero SHA-256 digest", field)
	}
	return norm, nil
}

func validateOptionalExactHex(raw, field string, exactHexLen int) (string, error) {
	val, err := validateSingleLineField(raw, field, false)
	if err != nil {
		return "", err
	}
	if val == "" {
		return "", nil
	}
	if len(val) != exactHexLen {
		return "", zip.Errorf(http.StatusUnprocessableEntity, "%s must be exactly %d hex characters (%d bytes for NIST FIPS 204 ML-DSA-65)", field, exactHexLen, exactHexLen/2)
	}
	if _, err := hex.DecodeString(val); err != nil {
		return "", zip.Errorf(http.StatusUnprocessableEntity, "%s must be valid hexadecimal", field)
	}
	return strings.ToLower(val), nil
}

func validateFederatedMetadataText(val, field string) error {
	if strings.TrimSpace(val) == "" {
		return nil
	}
	if strings.ContainsAny(val, "\r\n\x00") {
		return zip.Errorf(http.StatusUnprocessableEntity, "%s must not contain CR/LF or NUL characters", field)
	}
	if fedCoCEOPattern.MatchString(val) {
		return zip.Errorf(http.StatusUnprocessableEntity, "%s violates leadership policy (forbidden Co-CEO title)", field)
	}
	if fedStreetAddressPattern.MatchString(val) {
		return zip.Errorf(http.StatusUnprocessableEntity, "%s violates privacy policy (street/building address forbidden)", field)
	}
	if fedZIPPattern.MatchString(val) {
		return zip.Errorf(http.StatusUnprocessableEntity, "%s violates privacy policy (postal/ZIP code forbidden)", field)
	}
	if pemBlockPattern.MatchString(val) || secretTokenPattern.MatchString(val) {
		return zip.Errorf(http.StatusUnprocessableEntity, "%s violates security policy (secret/PEM material forbidden)", field)
	}
	if emailPattern.MatchString(val) {
		return zip.Errorf(http.StatusUnprocessableEntity, "%s violates privacy policy (email address forbidden)", field)
	}
	if privateIPPattern.MatchString(val) || internalHostPattern.MatchString(val) || privateLabNodePattern.MatchString(val) {
		return zip.Errorf(http.StatusUnprocessableEntity, "%s violates privacy policy (internal network/node identifier forbidden)", field)
	}
	if fedLocalPathPattern.MatchString(val) {
		return zip.Errorf(http.StatusUnprocessableEntity, "%s violates privacy policy (local filesystem path forbidden)", field)
	}
	return nil
}

func requireAuthenticatedContributor(ctx context.Context) (actor string, err error) {
	isSuper := isSuperCtx(ctx)
	validated := principal.ValidatedFrom(ctx)
	if !isSuper && !validated {
		return "", zip.ErrUnauthorized("authentication required to submit federated evolution deltas")
	}
	if sub, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(sub) != "" {
		return strings.TrimSpace(sub), nil
	}
	if u := strings.TrimSpace(zip.CallerOf(ctx).User); u != "" {
		return u, nil
	}
	if org, ok := principal.OrgFrom(ctx); ok && strings.TrimSpace(org) != "" {
		return strings.TrimSpace(org), nil
	}
	if isSuper {
		return "admin", nil
	}
	return "zoo-contributor", nil
}

func sanitizePublicEvalValue(v any) any {
	switch tv := v.(type) {
	case string:
		return sanitizePublicText(tv)
	case map[string]any:
		clean := make(map[string]any, len(tv))
		for k, val := range tv {
			ck := sanitizePublicText(k)
			if ck == "" {
				continue
			}
			clean[ck] = sanitizePublicEvalValue(val)
		}
		return clean
	case []any:
		clean := make([]any, len(tv))
		for i, item := range tv {
			clean[i] = sanitizePublicEvalValue(item)
		}
		return clean
	default:
		return v
	}
}

func toPublicEvolutionDeltaReceipt(rec EvolutionDeltaRecord) EvolutionDeltaReceipt {
	sigPresent := rec.MLDSA65PubkeyHex != "" && rec.SignatureHex != ""
	formatValid := sigPresent && len(rec.MLDSA65PubkeyHex) == mldsa65PubkeyHexLen && len(rec.SignatureHex) == mldsa65SigHexLen
	sigVerify := "unsigned"
	if sigPresent {
		sigVerify = "pending_hanzo_evo_verify_delta"
	}
	return sanitizePublicEvolutionDelta(EvolutionDeltaReceipt{
		ID:                    rec.ID,
		RoundID:               rec.RoundID,
		SchemaVersion:         rec.SchemaVersion,
		BaseCheckpointSHA256:  rec.BaseCheckpointSHA256,
		ContributorNodeID:     rec.ContributorNodeID,
		OptInConsent:          rec.OptInConsent,
		PayloadSHA256:         rec.PayloadSHA256,
		PayloadEncoding:       rec.PayloadEncoding,
		MaxRelFrob:            rec.MaxRelFrob,
		ObservedL2Norm:        rec.ObservedL2Norm,
		HardwareArch:          rec.HardwareArch,
		LocalEvalSummary:      rec.LocalEvalSummary,
		SignaturePresent:      sigPresent,
		MLDSA65FormatValid:    formatValid,
		SignatureVerification: sigVerify,
		Organization:          rec.Organization,
		URL:                   rec.URL,
		Status:                rec.Status,
		PromotionGate:         FederatedPromotionGate,
		CreatedAt:             rec.CreatedAt,
		ReceivedAt:            rec.ReceivedAt,
	})
}

func sanitizePublicEvolutionDelta(r EvolutionDeltaReceipt) EvolutionDeltaReceipt {
	r.RoundID = sanitizePublicText(r.RoundID)
	r.ContributorNodeID = sanitizePublicText(r.ContributorNodeID)
	r.HardwareArch = sanitizePublicText(r.HardwareArch)
	r.Organization = CanonicalOrgLocation
	r.URL = CanonicalOrgURL
	if r.PromotionGate == "" {
		r.PromotionGate = FederatedPromotionGate
	}
	if len(r.LocalEvalSummary) > 0 {
		if m, ok := sanitizePublicEvalValue(r.LocalEvalSummary).(map[string]any); ok {
			r.LocalEvalSummary = m
		}
	}
	return r
}

func sanitizePublicEvolutionRound(r EvolutionRound) EvolutionRound {
	r.RoundID = sanitizePublicText(r.RoundID)
	r.TargetSubspace = sanitizePublicText(r.TargetSubspace)
	r.Description = sanitizePublicText(r.Description)
	r.UpdatedBy = sanitizePublicCreator(r.UpdatedBy, "hanzo-research")
	if r.PromotionGate == "" {
		r.PromotionGate = FederatedPromotionGate
	}
	return r
}

func isRoundAcceptingDeltas(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "active", "open":
		return true
	default:
		return false
	}
}

func clampEvolutionDeltaLimit(limit int) int {
	if limit <= 0 {
		return defaultEvolutionDeltaLimit
	}
	if limit > maxEvolutionDeltaLimit {
		return maxEvolutionDeltaLimit
	}
	return limit
}

// ── Durable Store Methods (Portable SQL + Thread-Safe Memory Fallback) ───────

func (s *zooStore) listEvolutionRounds(ctx context.Context) ([]EvolutionRound, error) {
	byID := make(map[string]EvolutionRound)
	for _, seed := range defaultEvolutionRounds() {
		byID[seed.RoundID] = seed
	}

	org := defaultPublicOrg()
	if db := s.dbFor(org); db != nil {
		rows, err := db.QueryContext(ctx, `
			SELECT round_id, model_id, family, generation, status, base_checkpoint_sha256,
			       promotion_gate, min_cosine, max_rel_frob, trim_fraction, max_norm_ratio,
			       target_subspace, description, created_at, updated_at, updated_by
			FROM zoo_evolution_rounds`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var r EvolutionRound
			if err := rows.Scan(
				&r.RoundID, &r.ModelID, &r.Family, &r.Generation, &r.Status, &r.BaseCheckpointSHA256,
				&r.PromotionGate, &r.MinCosine, &r.MaxRelFrob, &r.TrimFraction, &r.MaxNormRatio,
				&r.TargetSubspace, &r.Description, &r.CreatedAt, &r.UpdatedAt, &r.UpdatedBy,
			); err != nil {
				return nil, err
			}
			byID[r.RoundID] = r
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}

		// Bounded GROUP BY aggregation (zero full-row scan).
		crows, err := db.QueryContext(ctx, `
			SELECT round_id, LOWER(status), COUNT(1)
			FROM zoo_evolution_deltas
			GROUP BY round_id, LOWER(status)`)
		if err != nil {
			return nil, err
		}
		defer crows.Close()
		for crows.Next() {
			var rid, st string
			var cnt int
			if err := crows.Scan(&rid, &st, &cnt); err != nil {
				return nil, err
			}
			r, ok := byID[rid]
			if !ok {
				continue
			}
			switch st {
			case "accepted", "promoted":
				r.AcceptedDeltas += cnt
			case "rejected", "slashed":
				r.RejectedDeltas += cnt
			default:
				r.PendingDeltas += cnt
			}
			byID[rid] = r
		}
		if err := crows.Err(); err != nil {
			return nil, err
		}
	} else {
		s.memMu.RLock()
		for id, r := range s.memEvoRounds {
			byID[id] = r
		}
		for rid, list := range s.memEvoDeltas {
			r, ok := byID[rid]
			if !ok {
				continue
			}
			for _, d := range list {
				switch strings.ToLower(strings.TrimSpace(d.Status)) {
				case "accepted", "promoted":
					r.AcceptedDeltas++
				case "rejected", "slashed":
					r.RejectedDeltas++
				default:
					r.PendingDeltas++
				}
			}
			byID[rid] = r
		}
		s.memMu.RUnlock()
	}

	out := make([]EvolutionRound, 0, len(byID))
	for _, r := range byID {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].RoundID < out[j].RoundID
	})
	return out, nil
}

func (s *zooStore) getEvolutionRound(ctx context.Context, roundID string) (EvolutionRound, bool, error) {
	rounds, err := s.listEvolutionRounds(ctx)
	if err != nil {
		return EvolutionRound{}, false, err
	}
	for _, r := range rounds {
		if r.RoundID == roundID {
			return r, true, nil
		}
	}
	return EvolutionRound{}, false, nil
}

func (s *zooStore) upsertEvolutionRound(ctx context.Context, r EvolutionRound) (EvolutionRound, error) {
	s.evoMu.Lock()
	defer s.evoMu.Unlock()

	now := s.nowUTC().Format(time.RFC3339Nano)
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	org := defaultPublicOrg()

	if db := s.dbFor(org); db != nil {
		_, err := db.ExecContext(ctx, `
			INSERT INTO zoo_evolution_rounds (
				round_id, model_id, family, generation, status, base_checkpoint_sha256,
				promotion_gate, min_cosine, max_rel_frob, trim_fraction, max_norm_ratio,
				target_subspace, description, created_at, updated_at, updated_by
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(round_id) DO UPDATE SET
				model_id=excluded.model_id,
				family=excluded.family,
				generation=excluded.generation,
				status=excluded.status,
				base_checkpoint_sha256=excluded.base_checkpoint_sha256,
				promotion_gate=excluded.promotion_gate,
				min_cosine=excluded.min_cosine,
				max_rel_frob=excluded.max_rel_frob,
				trim_fraction=excluded.trim_fraction,
				max_norm_ratio=excluded.max_norm_ratio,
				target_subspace=excluded.target_subspace,
				description=excluded.description,
				updated_at=excluded.updated_at,
				updated_by=excluded.updated_by`,
			r.RoundID, r.ModelID, r.Family, r.Generation, r.Status, r.BaseCheckpointSHA256,
			r.PromotionGate, r.MinCosine, r.MaxRelFrob, r.TrimFraction, r.MaxNormRatio,
			r.TargetSubspace, r.Description, r.CreatedAt, r.UpdatedAt, r.UpdatedBy,
		)
		if err != nil {
			return EvolutionRound{}, err
		}
		s.syncOrg(org)
		return r, nil
	}

	s.memMu.Lock()
	if prev, ok := s.memEvoRounds[r.RoundID]; ok && prev.CreatedAt != "" {
		r.CreatedAt = prev.CreatedAt
	}
	s.memEvoRounds[r.RoundID] = r
	s.memMu.Unlock()
	return r, nil
}

func newEvolutionDeltaID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "feddelta_" + hex.EncodeToString(b[:])
}

func (s *zooStore) insertEvolutionDelta(ctx context.Context, rec EvolutionDeltaRecord) (EvolutionDeltaRecord, error) {
	s.evoMu.Lock()
	defer s.evoMu.Unlock()

	now := s.nowUTC().Format(time.RFC3339Nano)
	if rec.ID == "" {
		rec.ID = newEvolutionDeltaID()
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = now
	}
	rec.ReceivedAt = now
	if rec.Status == "" {
		rec.Status = "pending_verification"
	}
	nodeNorm := strings.ToLower(strings.TrimSpace(rec.ContributorNodeID))
	rec.PayloadSHA256 = strings.ToLower(strings.TrimSpace(rec.PayloadSHA256))
	rec.BaseCheckpointSHA256 = strings.ToLower(strings.TrimSpace(rec.BaseCheckpointSHA256))
	rec.MLDSA65PubkeyHex = strings.ToLower(strings.TrimSpace(rec.MLDSA65PubkeyHex))
	rec.SignatureHex = strings.ToLower(strings.TrimSpace(rec.SignatureHex))

	evalJSON := "{}"
	if len(rec.LocalEvalSummary) > 0 {
		if b, err := json.Marshal(rec.LocalEvalSummary); err == nil {
			evalJSON = string(b)
		}
	}

	org := defaultPublicOrg()
	if db := s.dbFor(org); db != nil {
		// 3-way Sybil pre-check under evoMu: contributor_node_id_norm, payload_sha256, and non-empty ml_dsa_65_pubkey_hex.
		var dup int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM zoo_evolution_deltas WHERE round_id = ? AND contributor_node_id_norm = ?`,
			rec.RoundID, nodeNorm,
		).Scan(&dup); err != nil {
			return EvolutionDeltaRecord{}, err
		}
		if dup > 0 {
			return EvolutionDeltaRecord{}, errEvolutionDuplicateContributor
		}
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM zoo_evolution_deltas WHERE round_id = ? AND payload_sha256 = ?`,
			rec.RoundID, rec.PayloadSHA256,
		).Scan(&dup); err != nil {
			return EvolutionDeltaRecord{}, err
		}
		if dup > 0 {
			return EvolutionDeltaRecord{}, errEvolutionDuplicatePayload
		}
		if rec.MLDSA65PubkeyHex != "" {
			if err := db.QueryRowContext(ctx,
				`SELECT COUNT(1) FROM zoo_evolution_deltas WHERE round_id = ? AND ml_dsa_65_pubkey_hex = ?`,
				rec.RoundID, rec.MLDSA65PubkeyHex,
			).Scan(&dup); err != nil {
				return EvolutionDeltaRecord{}, err
			}
			if dup > 0 {
				return EvolutionDeltaRecord{}, errEvolutionDuplicatePubkey
			}
		}

		consentInt := 0
		if rec.OptInConsent {
			consentInt = 1
		}
		_, err := db.ExecContext(ctx, `
			INSERT INTO zoo_evolution_deltas (
				id, round_id, schema_version, base_checkpoint_sha256, contributor_node_id,
				contributor_node_id_norm, contributor_actor, opt_in_consent, payload_sha256, payload_encoding,
				max_rel_frob, observed_l2_norm, hardware_arch, local_eval_summary_json,
				ml_dsa_65_pubkey_hex, signature_hex, organization, url, status, created_at, received_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.ID, rec.RoundID, rec.SchemaVersion, rec.BaseCheckpointSHA256, rec.ContributorNodeID,
			nodeNorm, rec.ContributorActor, consentInt, rec.PayloadSHA256, rec.PayloadEncoding,
			rec.MaxRelFrob, rec.ObservedL2Norm, rec.HardwareArch, evalJSON,
			rec.MLDSA65PubkeyHex, rec.SignatureHex, rec.Organization, rec.URL, rec.Status, rec.CreatedAt, rec.ReceivedAt,
		)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return EvolutionDeltaRecord{}, errEvolutionDuplicateContributor
			}
			return EvolutionDeltaRecord{}, err
		}
		s.syncOrg(org)
		return rec, nil
	}

	s.memMu.Lock()
	defer s.memMu.Unlock()
	for _, existing := range s.memEvoDeltas[rec.RoundID] {
		if strings.EqualFold(existing.ContributorNodeID, rec.ContributorNodeID) {
			return EvolutionDeltaRecord{}, errEvolutionDuplicateContributor
		}
		if strings.EqualFold(existing.PayloadSHA256, rec.PayloadSHA256) {
			return EvolutionDeltaRecord{}, errEvolutionDuplicatePayload
		}
		if rec.MLDSA65PubkeyHex != "" && existing.MLDSA65PubkeyHex != "" && strings.EqualFold(existing.MLDSA65PubkeyHex, rec.MLDSA65PubkeyHex) {
			return EvolutionDeltaRecord{}, errEvolutionDuplicatePubkey
		}
	}
	s.memEvoDeltas[rec.RoundID] = append(s.memEvoDeltas[rec.RoundID], rec)
	return rec, nil
}

func (s *zooStore) listEvolutionDeltas(ctx context.Context, roundID, status string, limit int) ([]EvolutionDeltaRecord, error) {
	roundFilter := strings.TrimSpace(roundID)
	statusFilter := strings.ToLower(strings.TrimSpace(status))
	limit = clampEvolutionDeltaLimit(limit)
	org := defaultPublicOrg()

	var out []EvolutionDeltaRecord
	if db := s.dbFor(org); db != nil {
		q := `
			SELECT id, round_id, schema_version, base_checkpoint_sha256, contributor_node_id,
			       contributor_actor, opt_in_consent, payload_sha256, payload_encoding,
			       max_rel_frob, observed_l2_norm, hardware_arch, local_eval_summary_json,
			       ml_dsa_65_pubkey_hex, signature_hex, organization, url, status, created_at, received_at
			FROM zoo_evolution_deltas`
		var args []any
		var where []string
		if roundFilter != "" {
			where = append(where, "round_id = ?")
			args = append(args, roundFilter)
		}
		if statusFilter != "" {
			where = append(where, "LOWER(status) = ?")
			args = append(args, statusFilter)
		}
		if len(where) > 0 {
			q += " WHERE " + strings.Join(where, " AND ")
		}
		q += " ORDER BY received_at DESC, id ASC LIMIT ?"
		args = append(args, limit)

		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var rec EvolutionDeltaRecord
			var consentInt int
			var evalJSON string
			if err := rows.Scan(
				&rec.ID, &rec.RoundID, &rec.SchemaVersion, &rec.BaseCheckpointSHA256, &rec.ContributorNodeID,
				&rec.ContributorActor, &consentInt, &rec.PayloadSHA256, &rec.PayloadEncoding,
				&rec.MaxRelFrob, &rec.ObservedL2Norm, &rec.HardwareArch, &evalJSON,
				&rec.MLDSA65PubkeyHex, &rec.SignatureHex, &rec.Organization, &rec.URL, &rec.Status, &rec.CreatedAt, &rec.ReceivedAt,
			); err != nil {
				return nil, err
			}
			rec.OptInConsent = consentInt != 0
			if strings.TrimSpace(evalJSON) != "" && evalJSON != "{}" {
				_ = json.Unmarshal([]byte(evalJSON), &rec.LocalEvalSummary)
			}
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}

	s.memMu.RLock()
	for rid, list := range s.memEvoDeltas {
		if roundFilter != "" && rid != roundFilter {
			continue
		}
		for _, rec := range list {
			if statusFilter != "" && !strings.EqualFold(rec.Status, statusFilter) {
				continue
			}
			out = append(out, rec)
		}
	}
	s.memMu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].ReceivedAt != out[j].ReceivedAt {
			return out[i].ReceivedAt > out[j].ReceivedAt
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ── HTTP Handlers ────────────────────────────────────────────────────────────

// listEvolutionRounds serves GET /v1/zoo/evolution/rounds — public list of Zen 8
// federated evolution rounds with truthful delta counts and active round pointer.
func (o ops) listEvolutionRounds(ctx context.Context, _ *noIn) (*EvolutionRoundsOut, error) {
	rounds, err := o.s.State.store.listEvolutionRounds(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list evolution rounds: %v", err)
	}
	sanitized := make([]EvolutionRound, 0, len(rounds))
	var active *EvolutionRound
	for _, r := range rounds {
		sr := sanitizePublicEvolutionRound(r)
		sanitized = append(sanitized, sr)
		if isRoundAcceptingDeltas(sr.Status) {
			if active == nil || sr.UpdatedAt >= active.UpdatedAt {
				cp := sr
				active = &cp
			}
		}
	}
	return &EvolutionRoundsOut{
		Visibility:  "public",
		Network:     "zoo.network",
		ActiveRound: active,
		Rounds:      sanitized,
		Total:       len(sanitized),
	}, nil
}

// getActiveEvolutionRound serves GET /v1/zoo/evolution/rounds/active — auto-discovery
// endpoint for opted-in `zoo.network` nodes.
func (o ops) getActiveEvolutionRound(ctx context.Context, _ *noIn) (*EvolutionRoundOut, error) {
	rounds, err := o.s.State.store.listEvolutionRounds(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load active evolution round: %v", err)
	}
	var active *EvolutionRound
	for _, r := range rounds {
		if isRoundAcceptingDeltas(r.Status) {
			sr := sanitizePublicEvolutionRound(r)
			if active == nil || sr.UpdatedAt >= active.UpdatedAt {
				cp := sr
				active = &cp
			}
		}
	}
	if active == nil {
		return nil, zip.ErrNotFound("no active Zen 8 federated evolution round")
	}
	return &EvolutionRoundOut{
		Visibility: "public",
		Network:    "zoo.network",
		Round:      *active,
	}, nil
}

// upsertEvolutionRound serves POST /v1/zoo/evolution/rounds — strictly admin-authenticated
// (SuperAdmin or hanzo org admin via requireFrontierWriter) to open or update a round.
func (o ops) upsertEvolutionRound(ctx context.Context, in *UpsertEvolutionRoundIn) (*EvolutionRoundOut, error) {
	actor, org, err := requireFrontierWriter(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("round payload is required")
	}

	roundID, err := validateSingleLineField(in.RoundID, "round_id", true)
	if err != nil {
		return nil, err
	}
	if err := validateFederatedMetadataText(roundID, "round_id"); err != nil {
		return nil, err
	}
	baseSHA, err := validateHexSHA256(in.BaseCheckpointSHA256, "base_checkpoint_sha256")
	if err != nil {
		return nil, err
	}

	status := strings.ToLower(strings.TrimSpace(in.Status))
	if status == "" {
		status = "active"
	}
	if !validRoundStatuses[status] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid status %q", in.Status)
	}

	modelID, err := validateSingleLineField(in.ModelID, "model_id", false)
	if err != nil {
		return nil, err
	}
	if modelID == "" {
		modelID = "zen8"
	}
	if err := validateFederatedMetadataText(modelID, "model_id"); err != nil {
		return nil, err
	}

	family, err := validateSingleLineField(in.Family, "family", false)
	if err != nil {
		return nil, err
	}
	if family == "" {
		family = SpeciesZen
	}
	if err := validateFederatedMetadataText(family, "family"); err != nil {
		return nil, err
	}

	generation, err := validateSingleLineField(in.Generation, "generation", false)
	if err != nil {
		return nil, err
	}
	if generation == "" {
		generation = "zen8"
	}
	if err := validateFederatedMetadataText(generation, "generation"); err != nil {
		return nil, err
	}

	promoGate, err := validateSingleLineField(in.PromotionGate, "promotion_gate", false)
	if err != nil {
		return nil, err
	}
	if promoGate == "" {
		promoGate = FederatedPromotionGate
	}
	if err := validateFederatedMetadataText(promoGate, "promotion_gate"); err != nil {
		return nil, err
	}

	targetSubspace, err := validateSingleLineField(in.TargetSubspace, "target_subspace", false)
	if err != nil {
		return nil, err
	}
	if err := validateFederatedMetadataText(targetSubspace, "target_subspace"); err != nil {
		return nil, err
	}
	desc, err := validateSingleLineField(in.Description, "description", false)
	if err != nil {
		return nil, err
	}
	if err := validateFederatedMetadataText(desc, "description"); err != nil {
		return nil, err
	}

	minCos := 0.25
	if in.MinCosine != nil {
		if math.IsNaN(*in.MinCosine) || math.IsInf(*in.MinCosine, 0) || *in.MinCosine < -1.0 || *in.MinCosine > 1.0 {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "min_cosine must be in [-1.0, 1.0]")
		}
		minCos = *in.MinCosine
	}
	maxRelFrob := 0.05
	if in.MaxRelFrob != nil {
		if math.IsNaN(*in.MaxRelFrob) || math.IsInf(*in.MaxRelFrob, 0) || *in.MaxRelFrob <= 0 || *in.MaxRelFrob > 1.0 {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "max_rel_frob must be in (0.0, 1.0]")
		}
		maxRelFrob = *in.MaxRelFrob
	}
	trimFrac := 0.20
	if in.TrimFraction != nil {
		if math.IsNaN(*in.TrimFraction) || math.IsInf(*in.TrimFraction, 0) || *in.TrimFraction < 0.0 || *in.TrimFraction >= 0.5 {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "trim_fraction must be in [0.0, 0.5)")
		}
		trimFrac = *in.TrimFraction
	}
	maxNormRatio := 5.0
	if in.MaxNormRatio != nil {
		if math.IsNaN(*in.MaxNormRatio) || math.IsInf(*in.MaxNormRatio, 0) || *in.MaxNormRatio < 1.0 {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "max_norm_ratio must be >= 1.0")
		}
		maxNormRatio = *in.MaxNormRatio
	}

	saved, err := o.s.State.store.upsertEvolutionRound(ctx, EvolutionRound{
		RoundID:              roundID,
		ModelID:              modelID,
		Family:               family,
		Generation:           generation,
		Status:               status,
		BaseCheckpointSHA256: baseSHA,
		PromotionGate:        promoGate,
		MinCosine:            minCos,
		MaxRelFrob:           maxRelFrob,
		TrimFraction:         trimFrac,
		MaxNormRatio:         maxNormRatio,
		TargetSubspace:       targetSubspace,
		Description:          desc,
		UpdatedBy:            actor,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save evolution round: %v", err)
	}
	if full, ok, gerr := o.s.State.store.getEvolutionRound(ctx, saved.RoundID); gerr == nil && ok {
		saved = full
	}
	pub := sanitizePublicEvolutionRound(saved)
	if raw, merr := json.Marshal(pub); merr == nil {
		o.publishEvent(ZooEvent{
			Event:      "evolution_round_updated",
			Org:        org,
			Family:     pub.Family,
			Species:    pub.Family,
			Generation: pub.Generation,
			Visibility: "public",
			Data:       raw,
		})
	}
	return &EvolutionRoundOut{
		Visibility: "public",
		Network:    "zoo.network",
		Round:      pub,
	}, nil
}

// submitEvolutionDelta serves POST /v1/zoo/evolution/deltas — accepts an authenticated,
// opt-in `zen8-fed-delta/v1` `FederatedDeltaEnvelope`, applies fail-closed privacy,
// schema, CR/LF, SHA-256, non-zero norm, exact NIST FIPS 204 ML-DSA-65 length,
// Frobenius, and 3-way Sybil checks, stores it pending `hanzo-evo federate verify-delta`
// & `aggregate-round`, and publishes `federated_delta_submitted`.
func (o ops) submitEvolutionDelta(ctx context.Context, in *FederatedDeltaEnvelope) (*EvolutionDeltaOut, error) {
	actor, err := requireAuthenticatedContributor(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("federated delta envelope is required")
	}

	// 1. Hard opt-in consent gate (422 if false).
	if !in.OptInConsent {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "FAIL-CLOSED: opt_in_consent must be true to submit a federated delta")
	}

	// 2. Schema version & single-line CR/LF validation across all fields.
	schema, err := validateSingleLineField(in.SchemaVersion, "schema_version", true)
	if err != nil {
		return nil, err
	}
	if schema != FederatedDeltaEnvelopeSchema {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "unsupported schema_version %q (expected %q)", schema, FederatedDeltaEnvelopeSchema)
	}

	roundID, err := validateSingleLineField(in.RoundID, "round_id", true)
	if err != nil {
		return nil, err
	}
	if err := validateFederatedMetadataText(roundID, "round_id"); err != nil {
		return nil, err
	}

	nodeID, err := validateSingleLineField(in.ContributorNodeID, "contributor_node_id", true)
	if err != nil {
		return nil, err
	}
	if len(nodeID) > maxEvolutionNodeIDLen {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "contributor_node_id exceeds %d characters", maxEvolutionNodeIDLen)
	}
	if err := validateFederatedMetadataText(nodeID, "contributor_node_id"); err != nil {
		return nil, err
	}

	hwArch, err := validateSingleLineField(in.HardwareArch, "hardware_arch", true)
	if err != nil {
		return nil, err
	}
	if err := validateFederatedMetadataText(hwArch, "hardware_arch"); err != nil {
		return nil, err
	}

	// Reject CR/LF in payload_path if supplied, but never store or echo raw paths.
	if _, err := validateSingleLineField(in.PayloadPath, "payload_path", false); err != nil {
		return nil, err
	}

	encoding, err := validateSingleLineField(in.PayloadEncoding, "payload_encoding", false)
	if err != nil {
		return nil, err
	}
	if encoding == "" {
		encoding = "safetensors"
	}
	encoding = strings.ToLower(encoding)
	if !validDeltaEncodings[encoding] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "unsupported payload_encoding %q", in.PayloadEncoding)
	}

	// 3. Strict 64-hex non-zero SHA-256 checks.
	baseSHA, err := validateHexSHA256(in.BaseCheckpointSHA256, "base_checkpoint_sha256")
	if err != nil {
		return nil, err
	}
	payloadSHA, err := validateHexSHA256(in.PayloadSHA256, "payload_sha256")
	if err != nil {
		return nil, err
	}

	// 4. Optional exact NIST FIPS 204 ML-DSA-65 wire-length validation (3904 hex pubkey, 6618 hex sig).
	pubHex, err := validateOptionalExactHex(in.MLDSA65PubkeyHex, "ml_dsa_65_pubkey_hex", mldsa65PubkeyHexLen)
	if err != nil {
		return nil, err
	}
	sigHex, err := validateOptionalExactHex(in.SignatureHex, "signature_hex", mldsa65SigHexLen)
	if err != nil {
		return nil, err
	}
	if (pubHex == "") != (sigHex == "") {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "ml_dsa_65_pubkey_hex and signature_hex must both be provided together or both omitted")
	}

	// 5. Privacy / Co-CEO / street-address / ZIP checks across metadata & local_eval_summary.
	orgField, err := validateSingleLineField(in.Organization, "organization", false)
	if err != nil {
		return nil, err
	}
	if err := validateFederatedMetadataText(orgField, "organization"); err != nil {
		return nil, err
	}
	if orgField == "" {
		orgField = CanonicalOrgLocation
	}

	urlField, err := validateSingleLineField(in.URL, "url", false)
	if err != nil {
		return nil, err
	}
	if err := validateFederatedMetadataText(urlField, "url"); err != nil {
		return nil, err
	}
	if urlField == "" {
		urlField = CanonicalOrgURL
	}

	createdAt, err := validateSingleLineField(in.CreatedAtUTC, "created_at_utc", false)
	if err != nil {
		return nil, err
	}
	if err := validateFederatedMetadataText(createdAt, "created_at_utc"); err != nil {
		return nil, err
	}
	if len(in.LocalEvalSummary) > 0 {
		evalRaw, merr := json.Marshal(in.LocalEvalSummary)
		if merr != nil {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid local_eval_summary: %v", merr)
		}
		if len(evalRaw) > maxEvolutionEvalSummaryLen {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "local_eval_summary exceeds %d bytes", maxEvolutionEvalSummaryLen)
		}
		if err := validateFederatedMetadataText(string(evalRaw), "local_eval_summary"); err != nil {
			return nil, err
		}
	}

	// 6. Verify target round exists, is open/active, matches base_checkpoint_sha256, and obeys non-zero Frobenius bounds.
	round, found, err := o.s.State.store.getEvolutionRound(ctx, roundID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup evolution round: %v", err)
	}
	if !found {
		return nil, zip.ErrNotFound(fmt.Sprintf("evolution round %q not found", roundID))
	}
	if !isRoundAcceptingDeltas(round.Status) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "evolution round %q is not accepting submissions (status=%s)", roundID, round.Status)
	}
	if round.BaseCheckpointSHA256 != "" && !strings.EqualFold(round.BaseCheckpointSHA256, baseSHA) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "base_checkpoint_sha256 mismatch for round %q", roundID)
	}

	if math.IsNaN(in.MaxRelFrob) || math.IsInf(in.MaxRelFrob, 0) || in.MaxRelFrob <= 0 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "max_rel_frob must be finite and > 0")
	}
	if round.MaxRelFrob > 0 && in.MaxRelFrob > round.MaxRelFrob+1e-9 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "max_rel_frob %.6f exceeds round cap %.6f", in.MaxRelFrob, round.MaxRelFrob)
	}
	if math.IsNaN(in.ObservedL2Norm) || math.IsInf(in.ObservedL2Norm, 0) || in.ObservedL2Norm <= minEvolutionObservedL2Norm {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "observed_l2_norm must be finite and > 1e-12 (zero-norm deltas rejected)")
	}
	if in.ObservedL2Norm > in.MaxRelFrob+1e-9 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "observed_l2_norm %.6f exceeds max_rel_frob %.6f", in.ObservedL2Norm, in.MaxRelFrob)
	}

	// 7. Store pending verification with atomic 3-way Sybil dedup (409 on duplicate node, payload, or pubkey).
	saved, err := o.s.State.store.insertEvolutionDelta(ctx, EvolutionDeltaRecord{
		RoundID:              roundID,
		SchemaVersion:        schema,
		BaseCheckpointSHA256: baseSHA,
		ContributorNodeID:    nodeID,
		ContributorActor:     actor,
		OptInConsent:         true,
		PayloadSHA256:        payloadSHA,
		PayloadEncoding:      encoding,
		MaxRelFrob:           in.MaxRelFrob,
		ObservedL2Norm:       in.ObservedL2Norm,
		HardwareArch:         hwArch,
		LocalEvalSummary:     in.LocalEvalSummary,
		MLDSA65PubkeyHex:     pubHex,
		SignatureHex:         sigHex,
		Organization:         orgField,
		URL:                  urlField,
		Status:               "pending_verification",
		CreatedAt:            createdAt,
	})
	if err != nil {
		if errors.Is(err, errEvolutionDuplicateContributor) {
			return nil, zip.Errorf(http.StatusConflict, "Sybil guard: contributor_node_id %q already submitted a delta for round %q", nodeID, roundID)
		}
		if errors.Is(err, errEvolutionDuplicatePayload) {
			return nil, zip.Errorf(http.StatusConflict, "Sybil guard: payload_sha256 already submitted for round %q", roundID)
		}
		if errors.Is(err, errEvolutionDuplicatePubkey) {
			return nil, zip.Errorf(http.StatusConflict, "Sybil guard: ml_dsa_65_pubkey_hex already submitted a delta for round %q", roundID)
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "store federated delta: %v", err)
	}

	receipt := toPublicEvolutionDeltaReceipt(saved)
	if raw, merr := json.Marshal(receipt); merr == nil {
		o.publishEvent(ZooEvent{
			Event:      "federated_delta_submitted",
			Org:        defaultPublicOrg(),
			Family:     round.Family,
			Species:    round.Family,
			Generation: round.Generation,
			Visibility: "public",
			Data:       raw,
		})
	}

	return &EvolutionDeltaOut{
		Visibility: "public",
		Network:    "zoo.network",
		Delta:      receipt,
	}, nil
}

// listEvolutionDeltas serves GET /v1/zoo/evolution/deltas?round_id=...&limit=... — returns
// bounded, strictly sanitized public delta receipts (never raw filesystem paths or PII).
func (o ops) listEvolutionDeltas(ctx context.Context, in *ListEvolutionDeltasIn) (*EvolutionDeltasOut, error) {
	if in == nil {
		in = &ListEvolutionDeltasIn{}
	}
	roundID := strings.TrimSpace(in.RoundID)
	status := strings.TrimSpace(in.Status)
	limit := clampEvolutionDeltaLimit(in.Limit)
	records, err := o.s.State.store.listEvolutionDeltas(ctx, roundID, status, limit)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list federated deltas: %v", err)
	}
	receipts := make([]EvolutionDeltaReceipt, 0, len(records))
	for _, rec := range records {
		receipts = append(receipts, toPublicEvolutionDeltaReceipt(rec))
	}
	return &EvolutionDeltasOut{
		Visibility: "public",
		Network:    "zoo.network",
		RoundID:    roundID,
		Limit:      limit,
		Deltas:     receipts,
		Total:      len(receipts),
	}, nil
}

// Verify compile-time usage of cloud package (kept consistent with sibling handlers).
var _ = (*cloud.Service[*state])(nil)
