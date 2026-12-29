package research

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"hanzo.ai/orm"

	"zap-proto.io/zip"
)

// ClaimReplication records one independent clean-room verification run against a
// ResearchClaim (HIP-1403 §3.1).
type ClaimReplication struct {
	// RunID is the completed independent Run that reproduced the primary claim.
	RunID string `json:"run_id"`
	// Verifier is the independent principal (distinct from the claim's proposer)
	// who executed and filed this replication.
	Verifier string `json:"verifier"`
	// Value is the measured value observed on the replication run for the claim's metric.
	Value float64 `json:"value"`
	// ConfidenceLo is the optional lower confidence bound reported by the replication run.
	ConfidenceLo *float64 `json:"confidence_lo,omitempty"`
	// ConfidenceHi is the optional upper confidence bound reported by the replication run.
	ConfidenceHi *float64 `json:"confidence_hi,omitempty"`
	// Agreed reports whether the replication satisfied directional and interval
	// agreement with the primary claim.
	Agreed bool `json:"agreed"`
	// ReplicatedAt is the RFC 3339 UTC server timestamp when this replication was recorded.
	ReplicatedAt string `json:"replicated_at"`
}

// CounterEvidence records verified evidence invalidating or refuting a previously
// filed claim or candidate (HIP-1403 §4.2 & HIP-1402 §3).
type CounterEvidence struct {
	// EvidenceRef is the content-addressed Evidence or artifact digest (sha256:...
	// or ev_...) demonstrating the refutation or regression.
	EvidenceRef string `json:"evidence_ref"`
	// RunID is the optional completed Run ID whose negative or contradictory
	// measurement refuted the claim.
	RunID string `json:"run_id,omitempty"`
	// Summary states concisely how the prior claim or candidate failed verification.
	Summary string `json:"summary"`
	// FiledBy is the principal who submitted the counter-evidence.
	FiledBy string `json:"filed_by"`
	// FiledAt is the RFC 3339 UTC server timestamp when the retraction was recorded.
	FiledAt string `json:"filed_at"`
}

// AttributionShare assigns a fractional credit weight in (0, 1] to one
// contributing principal on a candidate or claim (HIP-1402 §3).
type AttributionShare struct {
	// Principal is the contributing human or agent identity (did:hanzo:... or user id).
	Principal string `json:"principal"`
	// Weight is this contributor's fractional share; shares across a record sum to 1.0.
	Weight float64 `json:"weight"`
}

// ResearchClaim is a structured scientific finding resting on a completed Run
// (HIP-1403 §1.2 & §3). Confirmatory claims require a prior HypothesisRecord
// (run.seq > hypothesis.seq) and begin as unreplicated, earning zero XP until an
// independent principal replicates them.
type ResearchClaim struct {
	// Project is the sub-scope inside the org this claim belongs to, set by the
	// server on write.
	Project string `json:"project"`
	// ClaimID is the content-addressed sha256:<hex> identity of the claim's core
	// assertion, computed by the server.
	ClaimID string `json:"claim_id"`
	// HypothesisID is the pre-registered HypothesisRecord (sha256:...) this claim
	// tests; required when mode is confirmatory.
	HypothesisID string `json:"hypothesis_id,omitempty"`
	// RunID is the completed primary Run ID supporting this claim.
	RunID string `json:"run_id"`
	// CandidateRef is the optional EvolutionCandidate digest (sha256:...) evaluated
	// by this claim.
	CandidateRef string `json:"candidate_ref,omitempty"`
	// Mode is confirmatory (pre-registered before execution) or exploratory
	// (post-hoc observation, ineligible for confirmatory promotion or XP).
	Mode string `json:"mode"`
	// Metric names the measured quantity on the primary and replication runs.
	Metric string `json:"metric"`
	// Value is the primary run's measured value on Metric, derived from the run
	// record when present.
	Value float64 `json:"value"`
	// EffectSize is the directional delta over the baseline or null threshold.
	EffectSize float64 `json:"effect_size"`
	// ConfidenceLo is the optional lower confidence interval bound for Value.
	ConfidenceLo *float64 `json:"confidence_lo,omitempty"`
	// ConfidenceHi is the optional upper confidence interval bound for Value.
	ConfidenceHi *float64 `json:"confidence_hi,omitempty"`
	// Proposer is the principal filing the claim.
	Proposer string `json:"proposer"`
	// Contributors holds optional multi-principal attribution shares summing to 1.0.
	Contributors []AttributionShare `json:"contributors"`
	// EvidenceRefs lists content-addressed Evidence or artifact digests backing the claim.
	EvidenceRefs []string `json:"evidence_refs"`
	// evidenceIDs holds the evidence_ids a write sent (see UnmarshalJSON).
	evidenceIDs []string
	// Status is unreplicated, replicated, or retracted — derived and enforced by
	// the server's verification state machine.
	Status string `json:"status"`
	// WasReplicated records whether this claim ever achieved independent
	// replication prior to a retraction, so XP reversal is auditable.
	WasReplicated bool `json:"was_replicated"`
	// Replications lists independent replication attempts recorded against this claim.
	Replications []ClaimReplication `json:"replications"`
	// CounterEvidence holds the refutation record when status is retracted.
	CounterEvidence *CounterEvidence `json:"counter_evidence,omitempty"`
	// CreatedAt is the RFC 3339 UTC timestamp when the claim was first filed.
	CreatedAt string `json:"created_at"`
	// UpdatedAt is the RFC 3339 UTC timestamp of the latest state transition.
	UpdatedAt string `json:"updated_at"`
	// Seq is the store's monotone append sequence number for this version.
	Seq int64 `json:"seq"`
}

type claimRecord struct {
	Project         string             `json:"project"`
	ClaimID         string             `json:"claim_id"`
	ContentHash     string             `json:"content_hash"`
	HypothesisID    string             `json:"hypothesis_id,omitempty"`
	RunID           string             `json:"run_id"`
	CandidateRef    string             `json:"candidate_ref,omitempty"`
	Mode            string             `json:"mode"`
	Metric          string             `json:"metric"`
	Value           float64            `json:"value"`
	EffectSize      float64            `json:"effect_size"`
	ConfidenceLo    *float64           `json:"confidence_lo,omitempty"`
	ConfidenceHi    *float64           `json:"confidence_hi,omitempty"`
	Proposer        string             `json:"proposer"`
	Contributors    []AttributionShare `json:"contributors"`
	EvidenceRefs    []string           `json:"evidence_refs"`
	Status          string             `json:"status"`
	WasReplicated   bool               `json:"was_replicated"`
	Replications    []ClaimReplication `json:"replications"`
	CounterEvidence *CounterEvidence   `json:"counter_evidence,omitempty"`
	CreatedAt       string             `json:"created_at"`
	UpdatedAt       string             `json:"updated_at"`
	Seq             int64              `json:"seq"`
}

func (r claimRecord) stable() string { return r.Project + "\x00" + r.ClaimID }
func (r claimRecord) key() string    { return "cl:" + hashJoin(r.Project, r.ClaimID, r.ContentHash) }
func (r claimRecord) clock() int64   { return r.Seq }
func (r claimRecord) gone() bool     { return false } // retracted stays visible with status="retracted" per HIP-1403 §4.1

func (r *claimRecord) seal() error {
	raw, err := json.Marshal(struct {
		ClaimID         string             `json:"claim_id"`
		Status          string             `json:"status"`
		WasReplicated   bool               `json:"was_replicated"`
		Replications    []ClaimReplication `json:"replications"`
		CounterEvidence *CounterEvidence   `json:"counter_evidence,omitempty"`
	}{
		ClaimID:         r.ClaimID,
		Status:          r.Status,
		WasReplicated:   r.WasReplicated,
		Replications:    r.Replications,
		CounterEvidence: r.CounterEvidence,
	})
	if err != nil {
		return err
	}
	c, err := canon(raw)
	if err != nil {
		return err
	}
	r.ContentHash = sha(c)
	return nil
}

func (r claimRecord) wire() ResearchClaim {
	reps := r.Replications
	if reps == nil {
		reps = []ClaimReplication{}
	}
	evs := r.EvidenceRefs
	if evs == nil {
		evs = []string{}
	}
	contribs := r.Contributors
	if len(contribs) == 0 {
		contribs = []AttributionShare{{Principal: r.Proposer, Weight: 1}}
	}
	return ResearchClaim{
		Project:         r.Project,
		ClaimID:         r.ClaimID,
		HypothesisID:    r.HypothesisID,
		RunID:           r.RunID,
		CandidateRef:    r.CandidateRef,
		Mode:            r.Mode,
		Metric:          r.Metric,
		Value:           r.Value,
		EffectSize:      r.EffectSize,
		ConfidenceLo:    r.ConfidenceLo,
		ConfidenceHi:    r.ConfidenceHi,
		Proposer:        r.Proposer,
		Contributors:    contribs,
		EvidenceRefs:    evs,
		Status:          r.Status,
		WasReplicated:   r.WasReplicated,
		Replications:    reps,
		CounterEvidence: r.CounterEvidence,
		CreatedAt:       r.CreatedAt,
		UpdatedAt:       r.UpdatedAt,
		Seq:             r.Seq,
	}
}

func hashClaimID(r claimRecord) (string, error) {
	core := map[string]any{
		"candidate_ref": r.CandidateRef,
		"confidence_hi": r.ConfidenceHi,
		"confidence_lo": r.ConfidenceLo,
		"effect_size":   r.EffectSize,
		"hypothesis_id": r.HypothesisID,
		"metric":        r.Metric,
		"mode":          r.Mode,
		"proposer":      r.Proposer,
		"run_id":        r.RunID,
		"value":         r.Value,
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

// FileResearchClaim records a scientific claim backed by a completed Run
// (HIP-1403 §1.2 & §3). A confirmatory claim MUST reference an existing
// HypothesisRecord whose sequence number strictly precedes the supporting Run's
// sequence number, and begins in the unreplicated state.
//
// Example: {"hypothesis_id": "sha256:...", "run_id": "swe-verified-cand-1", "mode": "confirmatory", "metric": "pass@1", "effect_size": 0.042}
func (o ops) postClaim(ctx context.Context, in *ResearchClaim) (*ResearchClaim, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	proj := project(ctx)
	actor := actorPrincipal(ctx)
	proposer := normalizePrincipal(in.Proposer, actor)
	contribs, err := normalizeContributors(in.Contributors, proposer)
	if err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	}
	evidenceIDs := cleanStrings(in.evidenceIDs)
	for _, id := range evidenceIDs {
		if !strings.HasPrefix(id, "ev_") {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "evidence_ids entry %s is not a ledger evidence id (ev_...)", strconv.Quote(id))
		}
	}

	mode := strings.TrimSpace(strings.ToLower(in.Mode))
	if mode == "" {
		if strings.TrimSpace(in.HypothesisID) != "" {
			mode = "confirmatory"
		} else {
			mode = "exploratory"
		}
	}
	if !claimModes[mode] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "mode must be confirmatory or exploratory")
	}

	runID := strings.TrimSpace(in.RunID)
	metric := strings.TrimSpace(in.Metric)
	if runID == "" || metric == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "claim requires run_id and metric")
	}
	if in.ConfidenceLo != nil && in.ConfidenceHi != nil && *in.ConfidenceLo > *in.ConfidenceHi {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "confidence_lo cannot exceed confidence_hi")
	}

	var saved claimRecord
	err = o.inTx(ctx, st, org, "claim write", func(tx orm.DB) error {
		refs := mergeStrings(cleanStrings(in.EvidenceRefs), evidenceIDs)
		if err := checkEvidenceIDsInTx(ctx, tx, refs, evidenceIDs); err != nil {
			return err
		}

		runRec, ok, err := canonicalRunInTx(ctx, tx, proj, runID)
		if err != nil {
			return err
		}
		if !ok {
			return zip.ErrNotFound("no canonical run " + strconv.Quote(runID))
		}
		runWire := runRec.toRun()
		if runWire.Completion != completionComplete {
			return zip.Errorf(http.StatusUnprocessableEntity, "supporting run %q is not complete (completion %s)", runID, runWire.Completion)
		}
		val, lo, hi, hasMetric := measureFromRun(runWire, metric)
		if !hasMetric {
			val = in.Value
		}
		cLo, cHi := in.ConfidenceLo, in.ConfidenceHi
		if cLo == nil && lo != nil {
			cLo = lo
		}
		if cHi == nil && hi != nil {
			cHi = hi
		}

		hypID := strings.TrimSpace(in.HypothesisID)
		if mode == "confirmatory" {
			if hypID == "" {
				return zip.Errorf(http.StatusUnprocessableEntity, "confirmatory claim requires a pre-registered hypothesis_id")
			}
			hyp, hok, err := hypothesisInTx(ctx, tx, proj, hypID)
			if err != nil {
				return err
			}
			if !hok {
				return zip.ErrNotFound("no pre-registered hypothesis " + strconv.Quote(hypID))
			}
			// HIP-1403 §1.2: HypothesisRecord sequence number MUST precede the Run's.
			if runRec.Seq <= hyp.Seq {
				return zip.Errorf(http.StatusUnprocessableEntity,
					"post-hoc confirmatory claim refused: run %q (seq %d) was recorded before or alongside hypothesis %q (seq %d); file as exploratory or execute a fresh run",
					runID, runRec.Seq, hypID, hyp.Seq)
			}
			if hyp.Budget.MaxCostUSD > 0 {
				if cost, ok := costFromRun(runWire); ok && cost > hyp.Budget.MaxCostUSD {
					return zip.Errorf(http.StatusUnprocessableEntity,
						"run %q spent $%.4f, exceeding hypothesis budget max_cost_usd $%.4f",
						runID, cost, hyp.Budget.MaxCostUSD)
				}
			}
		}

		t := now()
		rec := claimRecord{
			Project:       proj,
			HypothesisID:  hypID,
			RunID:         runID,
			CandidateRef:  strings.TrimSpace(in.CandidateRef),
			Mode:          mode,
			Metric:        metric,
			Value:         val,
			EffectSize:    in.EffectSize,
			ConfidenceLo:  cLo,
			ConfidenceHi:  cHi,
			Proposer:      proposer,
			Contributors:  contribs,
			EvidenceRefs:  refs,
			Status:        "unreplicated",
			WasReplicated: false,
			Replications:  []ClaimReplication{},
			CreatedAt:     t,
			UpdatedAt:     t,
		}
		cid, err := hashClaimID(rec)
		if err != nil {
			return zip.Errorf(http.StatusUnprocessableEntity, "invalid claim: %v", err)
		}
		if sent := strings.TrimSpace(in.ClaimID); sent != "" && !strings.EqualFold(sent, cid) {
			return zip.Errorf(http.StatusUnprocessableEntity, "claim_id mismatch: canonical claim hashes to %s", cid)
		}
		rec.ClaimID = cid
		if cur, exists, err := claimInTx(ctx, tx, proj, cid); err != nil {
			return err
		} else if exists {
			saved = cur
			return nil
		}
		if err := rec.seal(); err != nil {
			return err
		}
		if _, err := appendTx(ctx, tx, kindClaim, []claimRecord{rec}, func(r *claimRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		return tx.Get(ctx, tx.NewKey(kindClaim, rec.key(), 0, nil), &saved)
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

// claimsIn narrows a ResearchClaim listing via query parameters.
type claimsIn struct {
	// Project narrows to one project; empty reads across every project in the org.
	Project string `json:"project"`
	// ID narrows to one claim by its sha256:... claim_id.
	ID string `json:"id"`
	// HypothesisID narrows to claims referencing one pre-registered hypothesis.
	HypothesisID string `json:"hypothesis_id"`
	// EvidenceID narrows to claims citing this evidence record.
	EvidenceID string `json:"evidence_id"`
	// Status narrows to unreplicated, replicated, or retracted.
	Status string `json:"status"`
}

// claimsOut is a canonical listing of ResearchClaims.
type claimsOut struct {
	// Data are the canonical ResearchClaims, newest sequence number first.
	Data []ResearchClaim `json:"data"`
	// Total is len(data).
	Total int `json:"total"`
}

// ListResearchClaims returns the org's canonical ResearchClaims newest-first.
func (o ops) listClaims(ctx context.Context, in *claimsIn) (*claimsOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := latest[claimRecord](ctx, st, kindClaim)
	if err != nil {
		return nil, o.failed("claim read", org, err)
	}
	wantProj := strings.TrimSpace(in.Project)
	wantID := strings.TrimSpace(in.ID)
	wantHyp := strings.TrimSpace(in.HypothesisID)
	wantStatus := strings.TrimSpace(strings.ToLower(in.Status))
	wantEvidence := strings.TrimSpace(in.EvidenceID)
	out := []ResearchClaim{}
	for _, r := range recs {
		if wantProj != "" && r.Project != wantProj {
			continue
		}
		if wantID != "" && r.ClaimID != wantID {
			continue
		}
		if wantHyp != "" && r.HypothesisID != wantHyp {
			continue
		}
		if wantStatus != "" && r.Status != wantStatus {
			continue
		}
		if wantEvidence != "" && !slices.Contains(r.EvidenceRefs, wantEvidence) {
			continue
		}
		out = append(out, r.wire())
	}
	return &claimsOut{Data: out, Total: len(out)}, nil
}

// replicateClaimIn submits an independent replication run for a ResearchClaim.
type replicateClaimIn struct {
	// ID is the target claim's sha256:... claim_id from the URL path.
	ID string `json:"id" path:"id"`
	// RunID is the completed independent clean-room Run reproducing the claim.
	RunID string `json:"run_id"`
	// Value is the optional replication measurement when the run's measures array
	// omits the named metric.
	Value *float64 `json:"value,omitempty"`
	// ConfidenceLo is the optional lower confidence bound of the replication run.
	ConfidenceLo *float64 `json:"confidence_lo,omitempty"`
	// ConfidenceHi is the optional upper confidence bound of the replication run.
	ConfidenceHi *float64 `json:"confidence_hi,omitempty"`
	// Tolerance is the maximum absolute difference permitted when neither run
	// carries confidence intervals; defaults to 0.05 (5% relative or absolute).
	Tolerance *float64 `json:"tolerance,omitempty"`
}

// ReplicateResearchClaim verifies an unreplicated confirmatory ResearchClaim
// using an independent completed Run (HIP-1403 §3.1). Self-replication by the
// proposer or any listed contributor is refused 403, and exploratory claims
// cannot be replicated into confirmatory truth.
func (o ops) replicateClaim(ctx context.Context, in *replicateClaimIn) (*ResearchClaim, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	proj := project(ctx)
	verifier := actorPrincipal(ctx)
	if verifier == "" {
		return nil, zip.ErrForbidden("replication requires an authenticated verifier principal")
	}
	claimID := strings.TrimSpace(in.ID)
	repRunID := strings.TrimSpace(in.RunID)
	if claimID == "" || repRunID == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "replication requires claim id and run_id")
	}

	var updated claimRecord
	err = o.inTx(ctx, st, org, "claim replication", func(tx orm.DB) error {
		cur, ok, err := claimInTx(ctx, tx, proj, claimID)
		if err != nil {
			return err
		}
		if !ok {
			return zip.ErrNotFound("no claim " + strconv.Quote(claimID))
		}
		if cur.Status == "retracted" {
			return zip.ErrConflict("claim " + strconv.Quote(claimID) + " has been retracted")
		}
		if cur.Mode != "confirmatory" {
			return zip.Errorf(http.StatusUnprocessableEntity, "exploratory claims cannot transition to replicated; pre-register a new HypothesisRecord first (HIP-1403 §1.2)")
		}
		if samePrincipal(verifier, cur.Proposer) || hasContributor(cur.Contributors, verifier) {
			return zip.ErrForbidden("independent replication requires a verifier principal distinct from the claim proposer and contributors (HIP-1403 §3.1)")
		}
		if repRunID == cur.RunID {
			return zip.Errorf(http.StatusUnprocessableEntity, "replication run_id must be an independent execution distinct from primary run %q", cur.RunID)
		}

		primaryRec, pok, err := canonicalRunInTx(ctx, tx, cur.Project, cur.RunID)
		if err != nil {
			return err
		}
		repRec, rok, err := canonicalRunInTx(ctx, tx, cur.Project, repRunID)
		if err != nil {
			return err
		}
		if !rok {
			return zip.ErrNotFound("no canonical replication run " + strconv.Quote(repRunID))
		}
		repWire := repRec.toRun()
		if repWire.Completion != completionComplete {
			return zip.Errorf(http.StatusUnprocessableEntity, "replication run %q is not complete (completion %s)", repRunID, repWire.Completion)
		}
		if pok {
			primWire := primaryRec.toRun()
			if primWire.Benchmark != repWire.Benchmark || primWire.Split != repWire.Split {
				return zip.Errorf(http.StatusUnprocessableEntity,
					"replication run %q measured (%s, %s), which does not match primary run (%s, %s)",
					repRunID, repWire.Benchmark, repWire.Split, primWire.Benchmark, primWire.Split)
			}
		}

		repVal, rLo, rHi, hasM := measureFromRun(repWire, cur.Metric)
		if !hasM {
			if in.Value == nil {
				return zip.Errorf(http.StatusUnprocessableEntity, "replication run %q does not report metric %q and no value was supplied", repRunID, cur.Metric)
			}
			repVal = *in.Value
		}
		if in.ConfidenceLo != nil {
			rLo = in.ConfidenceLo
		}
		if in.ConfidenceHi != nil {
			rHi = in.ConfidenceHi
		}

		tol := 0.05
		if in.Tolerance != nil && *in.Tolerance >= 0 {
			tol = *in.Tolerance
		}
		agreed := replicationAgrees(cur.Value, cur.ConfidenceLo, cur.ConfidenceHi, repVal, rLo, rHi, tol)

		next := cur
		next.Replications = append(slices.Clone(cur.Replications), ClaimReplication{
			RunID:        repRunID,
			Verifier:     canonicalDID(verifier),
			Value:        repVal,
			ConfidenceLo: rLo,
			ConfidenceHi: rHi,
			Agreed:       agreed,
			ReplicatedAt: now(),
		})
		if agreed {
			next.Status = "replicated"
			next.WasReplicated = true
		}
		next.UpdatedAt = now()
		if err := next.seal(); err != nil {
			return err
		}
		if _, err := appendTx(ctx, tx, kindClaim, []claimRecord{next}, func(r *claimRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		return tx.Get(ctx, tx.NewKey(kindClaim, next.key(), 0, nil), &updated)
	})
	if err != nil {
		return nil, err
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	out := updated.wire()
	return &out, nil
}

// retractIn submits verified CounterEvidence retracting a claim or candidate.
type retractIn struct {
	// ID is the target claim or candidate sha256:... identifier from the URL path.
	ID string `json:"id" path:"id"`
	// EvidenceRef is the content-addressed Evidence or artifact digest proving the
	// refutation or post-deployment regression.
	EvidenceRef string `json:"evidence_ref"`
	// RunID is the optional completed Run ID demonstrating the refutation.
	RunID string `json:"run_id,omitempty"`
	// Summary explains concisely why the prior claim or candidate is retracted.
	Summary string `json:"summary"`
}

// RetractResearchClaim files CounterEvidence against a ResearchClaim, marking it
// retracted while preserving the full historical version chain and reversing any
// derived science XP (HIP-1403 §4.2 & HIP-1402 §3).
func (o ops) retractClaim(ctx context.Context, in *retractIn) (*ResearchClaim, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	proj := project(ctx)
	claimID := strings.TrimSpace(in.ID)
	evRef := strings.TrimSpace(in.EvidenceRef)
	summary := strings.TrimSpace(in.Summary)
	if claimID == "" || evRef == "" || summary == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "retraction requires id, evidence_ref, and summary")
	}

	var updated claimRecord
	err = o.inTx(ctx, st, org, "claim retraction", func(tx orm.DB) error {
		cur, ok, err := claimInTx(ctx, tx, proj, claimID)
		if err != nil {
			return err
		}
		if !ok {
			return zip.ErrNotFound("no claim " + strconv.Quote(claimID))
		}
		t := now()
		next := cur
		next.Status = "retracted"
		next.CounterEvidence = &CounterEvidence{
			EvidenceRef: evRef,
			RunID:       strings.TrimSpace(in.RunID),
			Summary:     summary,
			FiledBy:     canonicalDID(actorPrincipal(ctx)),
			FiledAt:     t,
		}
		next.UpdatedAt = t
		if err := next.seal(); err != nil {
			return err
		}
		if _, err := appendTx(ctx, tx, kindClaim, []claimRecord{next}, func(r *claimRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		return tx.Get(ctx, tx.NewKey(kindClaim, next.key(), 0, nil), &updated)
	})
	if err != nil {
		return nil, err
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	out := updated.wire()
	return &out, nil
}

// checkEvidenceIDsInTx refuses a claim that names ledger evidence the org's
// /v1/research/evidence ledger does not hold. Every evidence_ids entry must be a
// filed ev_... id; an evidence_refs entry spelled as an ev_... id must be one
// too. Other evidence_refs (sha256:... artifact digests, URIs) are not ledger
// ids and are kept as filed.
func checkEvidenceIDsInTx(ctx context.Context, tx orm.DB, refs, required []string) error {
	var want []string
	for _, r := range refs {
		if strings.HasPrefix(r, "ev_") {
			want = append(want, r)
		}
	}
	want = mergeStrings(want, required)
	if len(want) == 0 {
		return nil
	}
	var held []evidenceRecord
	if _, err := tx.Query(kindEvidence).GetAll(ctx, &held); err != nil {
		return err
	}
	known := make(map[string]bool, len(held))
	for _, v := range held {
		known[v.id()] = true
	}
	var unknown []string
	for _, id := range want {
		if !known[id] {
			unknown = append(unknown, strconv.Quote(id))
		}
	}
	if len(unknown) > 0 {
		return zip.Errorf(http.StatusUnprocessableEntity, "unknown evidence id %s: not filed in /v1/research/evidence", strings.Join(unknown, ", "))
	}
	return nil
}

// UnmarshalJSON decodes a ResearchClaim and also reads the issue #131 spelling
// evidence_ids, a list of ledger evidence ids (ev_...) the claim rests on. They
// are kept apart from evidence_refs until the write validates and merges them, so
// the published ResearchClaim shape is unchanged and a claim answers its linked
// ev ids among evidence_refs.
func (c *ResearchClaim) UnmarshalJSON(b []byte) error {
	type plain ResearchClaim
	var p struct {
		plain
		EvidenceIDs []string `json:"evidence_ids"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*c = ResearchClaim(p.plain)
	c.evidenceIDs = p.EvidenceIDs
	return nil
}
