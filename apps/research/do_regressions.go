package research

import (
	"context"
	"net/http"
	"strings"

	"hanzo.ai/orm"

	"zap-proto.io/zip"
)

// ── HIP-1404: Errors Become Fixes (Regression Gate Loop) ──────────────────────

// RegressionRecord captures one production error, evaluation failure, or
// conformance failure and binds it to the deterministic gate test that
// reproduces it and the qualified EvolutionCandidate that fixes it (HIP-1404).
type RegressionRecord struct {
	// Project is the sub-scope inside the org this regression belongs to, set by
	// the server on write.
	Project string `json:"project"`
	// RegressionID is the content-addressed sha256:<hex> identity of the captured failure.
	RegressionID string `json:"regression_id"`
	// SourceKind classifies where the failure originated: eval_failure,
	// production_error, counter_evidence, or conformance_failure.
	SourceKind string `json:"source_kind"`
	// ErrorSignature is the normalized failure fingerprint or invariant identifier.
	ErrorSignature string `json:"error_signature"`
	// Summary describes the failure mode and reproduction condition.
	Summary string `json:"summary"`
	// FailingRunID is the optional Run ID or trace digest that exhibited the error.
	FailingRunID string `json:"failing_run_id,omitempty"`
	// GateTestRef names the deterministic regression test added to the evaluation
	// gate so the failure can never recur silently.
	GateTestRef string `json:"gate_test_ref,omitempty"`
	// FixCandidateRef names the qualified EvolutionCandidate (sha256:...) that
	// resolved the regression.
	FixCandidateRef string `json:"fix_candidate_ref,omitempty"`
	// Status is captured (error recorded), gated (reproduction test wired), or
	// fixed (qualified candidate verified against the gate test).
	Status string `json:"status"`
	// ReportedBy is the principal or daemon that captured the failure.
	ReportedBy string `json:"reported_by"`
	// CreatedAt is the RFC 3339 UTC timestamp when the regression was first captured.
	CreatedAt string `json:"created_at"`
	// UpdatedAt is the RFC 3339 UTC timestamp of the latest transition.
	UpdatedAt string `json:"updated_at"`
	// Seq is the store's monotone append sequence number for this version.
	Seq int64 `json:"seq"`
}

type regressionRecord struct {
	Project         string `json:"project"`
	RegressionID    string `json:"regression_id"`
	ContentHash     string `json:"content_hash"`
	SourceKind      string `json:"source_kind"`
	ErrorSignature  string `json:"error_signature"`
	Summary         string `json:"summary"`
	FailingRunID    string `json:"failing_run_id,omitempty"`
	GateTestRef     string `json:"gate_test_ref,omitempty"`
	FixCandidateRef string `json:"fix_candidate_ref,omitempty"`
	Status          string `json:"status"`
	ReportedBy      string `json:"reported_by"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
	Seq             int64  `json:"seq"`
}

func (r regressionRecord) stable() string { return r.Project + "\x00" + r.RegressionID }
func (r regressionRecord) key() string {
	return "rg:" + hashJoin(r.Project, r.RegressionID, r.ContentHash)
}
func (r regressionRecord) clock() int64 { return r.Seq }
func (r regressionRecord) gone() bool   { return false }

func (r *regressionRecord) seal() {
	r.ContentHash = hashJoin(r.RegressionID, r.GateTestRef, r.FixCandidateRef, r.Status)
}

func (r regressionRecord) wire() RegressionRecord {
	return RegressionRecord{
		Project:         r.Project,
		RegressionID:    r.RegressionID,
		SourceKind:      r.SourceKind,
		ErrorSignature:  r.ErrorSignature,
		Summary:         r.Summary,
		FailingRunID:    r.FailingRunID,
		GateTestRef:     r.GateTestRef,
		FixCandidateRef: r.FixCandidateRef,
		Status:          r.Status,
		ReportedBy:      r.ReportedBy,
		CreatedAt:       r.CreatedAt,
		UpdatedAt:       r.UpdatedAt,
		Seq:             r.Seq,
	}
}

// RecordResearchRegression captures or advances a HIP-1404 error-to-fix
// regression record. Supplying gate_test_ref advances status to gated; supplying
// a qualified fix_candidate_ref advances status to fixed.
//
// Example: {"source_kind": "conformance_failure", "error_signature": "hip-1403:posthoc-claim", "summary": "Harness attempted confirmatory claim before hypothesis registration", "gate_test_ref": "gate://research/posthoc_test"}
func (o ops) postRegression(ctx context.Context, in *RegressionRecord) (*RegressionRecord, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	proj := project(ctx)
	src := strings.TrimSpace(strings.ToLower(in.SourceKind))
	sig := strings.TrimSpace(in.ErrorSignature)
	sum := strings.TrimSpace(in.Summary)
	if !regressionSources[src] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "source_kind must be eval_failure, production_error, counter_evidence, or conformance_failure")
	}
	if sig == "" || sum == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "regression requires error_signature and summary")
	}
	rid := "sha256:" + hashJoin(src, sig)
	if sent := strings.TrimSpace(in.RegressionID); sent != "" && !strings.EqualFold(sent, rid) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "regression_id mismatch: canonical signature hashes to %s", rid)
	}

	gateRef := strings.TrimSpace(in.GateTestRef)
	fixRef := strings.TrimSpace(in.FixCandidateRef)
	status := "captured"
	if gateRef != "" {
		status = "gated"
	}

	var saved regressionRecord
	err = o.inTx(ctx, st, org, "regression write", func(tx orm.DB) error {
		createdAt := now()
		if cur, ok, err := regressionInTx(ctx, tx, proj, rid); err != nil {
			return err
		} else if ok {
			createdAt = cur.CreatedAt
			if gateRef == "" {
				gateRef = cur.GateTestRef
			}
			if fixRef == "" {
				fixRef = cur.FixCandidateRef
			}
			if gateRef != "" {
				status = "gated"
			}
		}
		if fixRef != "" {
			if gateRef == "" {
				return zip.Errorf(http.StatusUnprocessableEntity, "regression cannot be marked fixed without a gate_test_ref reproducing the error (HIP-1404)")
			}
			cand, cok, err := candidateInTx(ctx, tx, proj, fixRef)
			if err != nil {
				return err
			}
			if !cok || !cand.WasQualified || cand.Status == "retracted" {
				return zip.Errorf(http.StatusUnprocessableEntity, "fix_candidate_ref %q must be an existing qualified non-retracted EvolutionCandidate", fixRef)
			}
			status = "fixed"
		}
		rec := regressionRecord{
			Project:         proj,
			RegressionID:    rid,
			SourceKind:      src,
			ErrorSignature:  sig,
			Summary:         sum,
			FailingRunID:    strings.TrimSpace(in.FailingRunID),
			GateTestRef:     gateRef,
			FixCandidateRef: fixRef,
			Status:          status,
			ReportedBy:      canonicalDID(actorPrincipal(ctx)),
			CreatedAt:       createdAt,
			UpdatedAt:       now(),
		}
		rec.seal()
		if _, err := appendTx(ctx, tx, kindRegression, []regressionRecord{rec}, func(r *regressionRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		return tx.Get(ctx, tx.NewKey(kindRegression, rec.key(), 0, nil), &saved)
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

// regressionsIn filters a regression listing via query parameters.
type regressionsIn struct {
	// Project narrows to one project; empty reads across every project in the org.
	Project string `json:"project"`
	// Status narrows to captured, gated, or fixed.
	Status string `json:"status"`
}

// regressionsOut is a canonical listing of HIP-1404 RegressionRecords.
type regressionsOut struct {
	// Data are the canonical RegressionRecords, newest sequence number first.
	Data []RegressionRecord `json:"data"`
	// Total is len(data).
	Total int `json:"total"`
}

// ListResearchRegressions returns the org's canonical HIP-1404 RegressionRecords
// newest-first.
func (o ops) listRegressions(ctx context.Context, in *regressionsIn) (*regressionsOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := latest[regressionRecord](ctx, st, kindRegression)
	if err != nil {
		return nil, o.failed("regression read", org, err)
	}
	wantProj := strings.TrimSpace(in.Project)
	wantStatus := strings.TrimSpace(strings.ToLower(in.Status))
	out := []RegressionRecord{}
	for _, r := range recs {
		if wantProj != "" && r.Project != wantProj {
			continue
		}
		if wantStatus != "" && r.Status != wantStatus {
			continue
		}
		out = append(out, r.wire())
	}
	return &regressionsOut{Data: out, Total: len(out)}, nil
}
