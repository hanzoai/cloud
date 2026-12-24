package research

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"hanzo.ai/orm"

	"zap-proto.io/zip"
)

// ── HIP-1403: Hypotheses, Claims, Replication & Counter-Evidence ──────────────

// HypothesisBudget bounds the compute and dollar spend permitted for confirmatory
// runs under a pre-registered hypothesis (HIP-1403 §1.1 & §2.2).
type HypothesisBudget struct {
	// MaxComputeSeconds is the maximum wall-clock or sandbox compute budget in
	// seconds permitted for one confirmatory execution; 0 leaves duration unbounded.
	MaxComputeSeconds int64 `json:"max_compute_seconds"`
	// MaxCostUSD is the maximum spend in US dollars permitted for one confirmatory
	// execution; 0 leaves dollar spend unbounded.
	MaxCostUSD float64 `json:"max_cost_usd"`
}

// HypothesisRecord is an immutable pre-registered falsifiable hypothesis under
// HIP-1403 §1.1. Its server-assigned append sequence number (seq) MUST precede
// the sequence number of any confirmatory Run that tests it.
type HypothesisRecord struct {
	// Project is the sub-scope inside the org this hypothesis belongs to, set by
	// the server from the caller's project scope on write.
	Project string `json:"project"`
	// HypothesisID is the content-addressed sha256:<hex> digest of the canonical
	// hypothesis specification, computed inside the trust boundary.
	HypothesisID string `json:"hypothesis_id"`
	// Statement is the falsifiable claim predicting a measurable directional effect.
	Statement string `json:"statement"`
	// NullHypothesis states the condition under which the hypothesis is falsified.
	NullHypothesis string `json:"null_hypothesis"`
	// GateRef names the evaluation benchmark or gate suite (for example
	// benchmark://swe-bench-verified@1.2.0 or a ResearchBenchmark id).
	GateRef string `json:"gate_ref"`
	// DatasetRefs lists the content-addressed dataset digests (sha256:...) fixed
	// before execution begins.
	DatasetRefs []string `json:"dataset_refs"`
	// Budget bounds the compute seconds and US dollar cost allowed for confirmatory runs.
	Budget HypothesisBudget `json:"budget"`
	// Proposer is the human or agent principal (did:hanzo:... or IAM user) filing
	// the hypothesis: the authenticated caller, stamped when omitted. A write that
	// names anyone else is refused.
	Proposer string `json:"proposer"`
	// RegisteredAt is the RFC 3339 UTC server timestamp when this hypothesis was
	// recorded.
	RegisteredAt string `json:"registered_at"`
	// Seq is the store's monotone append sequence number establishing strict
	// pre-registration ordering before confirmatory runs.
	Seq int64 `json:"seq"`
}

type hypothesisRecord struct {
	Project        string           `json:"project"`
	HypothesisID   string           `json:"hypothesis_id"`
	Statement      string           `json:"statement"`
	NullHypothesis string           `json:"null_hypothesis"`
	GateRef        string           `json:"gate_ref"`
	DatasetRefs    []string         `json:"dataset_refs"`
	Budget         HypothesisBudget `json:"budget"`
	Proposer       string           `json:"proposer"`
	RegisteredAt   string           `json:"registered_at"`
	Seq            int64            `json:"seq"`
}

func (r hypothesisRecord) stable() string { return r.Project + "\x00" + r.HypothesisID }
func (r hypothesisRecord) key() string    { return "h:" + hashJoin(r.Project, r.HypothesisID) }
func (r hypothesisRecord) clock() int64   { return r.Seq }
func (r hypothesisRecord) gone() bool     { return false }

func (r hypothesisRecord) wire() HypothesisRecord {
	ds := r.DatasetRefs
	if ds == nil {
		ds = []string{}
	}
	return HypothesisRecord{
		Project:        r.Project,
		HypothesisID:   r.HypothesisID,
		Statement:      r.Statement,
		NullHypothesis: r.NullHypothesis,
		GateRef:        r.GateRef,
		DatasetRefs:    ds,
		Budget:         r.Budget,
		Proposer:       r.Proposer,
		RegisteredAt:   r.RegisteredAt,
		Seq:            r.Seq,
	}
}

func hashHypothesis(r hypothesisRecord) (string, error) {
	core := map[string]any{
		"budget": map[string]any{
			"max_compute_seconds": r.Budget.MaxComputeSeconds,
			"max_cost_usd":        r.Budget.MaxCostUSD,
		},
		"dataset_refs":    nonNilStrings(r.DatasetRefs),
		"gate_ref":        r.GateRef,
		"null_hypothesis": r.NullHypothesis,
		"proposer":        r.Proposer,
		"statement":       r.Statement,
	}
	raw, err := json.Marshal(core)
	if err != nil {
		return "", err
	}
	c, err := canon(raw)
	if err != nil {
		return "", err
	}
	return "sha256:" + sha(c), nil
}

// RegisterHypothesis pre-registers one falsifiable HypothesisRecord (HIP-1403 §1)
// before confirmatory runs begin. Re-submitting identical hypothesis content is
// idempotent and preserves the original sequence number and timestamp.
//
// Example: {"statement": "Tree-search verification raises SWE-bench Verified pass@1 by >= 3.0% at <= $0.80/task.", "null_hypothesis": "Pass@1 lift is < 3.0% or cost exceeds $0.80/task.", "gate_ref": "swe-bench-verified", "dataset_refs": ["sha256:4a8b1f"], "budget": {"max_compute_seconds": 3600, "max_cost_usd": 50}}
func (o ops) postHypothesis(ctx context.Context, in *HypothesisRecord) (*HypothesisRecord, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	if err := ownProposer(ctx, strings.TrimSpace(in.Proposer)); err != nil {
		return nil, err
	}
	proj := project(ctx)
	actor := actorPrincipal(ctx)
	proposer := normalizePrincipal(in.Proposer, actor)
	rec := hypothesisRecord{
		Project:        proj,
		Statement:      strings.TrimSpace(in.Statement),
		NullHypothesis: strings.TrimSpace(in.NullHypothesis),
		GateRef:        strings.TrimSpace(in.GateRef),
		DatasetRefs:    cleanStrings(in.DatasetRefs),
		Budget:         in.Budget,
		Proposer:       proposer,
		RegisteredAt:   now(),
	}
	if rec.Statement == "" || rec.NullHypothesis == "" || rec.GateRef == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "hypothesis requires statement, null_hypothesis, and gate_ref")
	}
	if rec.Budget.MaxComputeSeconds < 0 || rec.Budget.MaxCostUSD < 0 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "hypothesis budget bounds must be non-negative")
	}
	hid, err := hashHypothesis(rec)
	if err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid hypothesis specification: %v", err)
	}
	if sent := strings.TrimSpace(in.HypothesisID); sent != "" && !strings.EqualFold(sent, hid) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "hypothesis_id mismatch: canonical specification hashes to %s", hid)
	}
	rec.HypothesisID = hid

	var saved hypothesisRecord
	err = o.inTx(ctx, st, org, "hypothesis write", func(tx orm.DB) error {
		var existing hypothesisRecord
		if e := tx.Get(ctx, tx.NewKey(kindHypothesis, rec.key(), 0, nil), &existing); e == nil && existing.HypothesisID != "" {
			saved = existing
			return nil
		}
		if _, e := appendTx(ctx, tx, kindHypothesis, []hypothesisRecord{rec}, func(r *hypothesisRecord, seq int64) { r.Seq = seq }); e != nil {
			return e
		}
		return tx.Get(ctx, tx.NewKey(kindHypothesis, rec.key(), 0, nil), &saved)
	})
	if err != nil {
		return nil, err
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	out := saved.wire()
	return &out, nil
}

// hypothesesIn narrows a hypothesis listing via query parameters.
type hypothesesIn struct {
	// Project narrows to one project; empty reads across every project in the org.
	Project string `json:"project"`
	// ID narrows to one hypothesis by its sha256:... hypothesis_id.
	ID string `json:"id"`
}

// hypothesesOut is a canonical listing of pre-registered hypotheses.
type hypothesesOut struct {
	// Data are the pre-registered hypotheses, newest sequence number first.
	Data []HypothesisRecord `json:"data"`
	// Total is len(data).
	Total int `json:"total"`
}

// ListHypotheses returns the org's pre-registered HypothesisRecords newest-first,
// each carrying its server-assigned sequence number so confirmatory run ordering
// is auditable.
func (o ops) listHypotheses(ctx context.Context, in *hypothesesIn) (*hypothesesOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := latest[hypothesisRecord](ctx, st, kindHypothesis)
	if err != nil {
		return nil, o.failed("hypothesis read", org, err)
	}
	wantID := strings.TrimSpace(in.ID)
	wantProj := strings.TrimSpace(in.Project)
	out := []HypothesisRecord{}
	for _, r := range recs {
		if wantProj != "" && r.Project != wantProj {
			continue
		}
		if wantID != "" && r.HypothesisID != wantID {
			continue
		}
		out = append(out, r.wire())
	}
	return &hypothesesOut{Data: out, Total: len(out)}, nil
}
