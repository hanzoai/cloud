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

// ── HIP-1401: Evolutionary Candidate & Population Protocol ────────────────────

// ProductFitness is the Level 1 multi-objective task fitness vector of an
// EvolutionCandidate (HIP-1401 §3.1).
type ProductFitness struct {
	// VerifiedSuccess is the pass rate on deterministic conformance and holdout
	// suites in [0.0, 1.0] (maximize).
	VerifiedSuccess float64 `json:"verified_success"`
	// CostPerSuccessUSD is total token plus sandbox compute spend in US dollars
	// per verified task success (minimize).
	CostPerSuccessUSD float64 `json:"cost_per_success_usd"`
	// LatencyP50Ms is median wall-clock task completion latency in milliseconds (minimize).
	LatencyP50Ms float64 `json:"latency_p50_ms"`
	// LatencyP95Ms is 95th-percentile wall-clock task completion latency in milliseconds (minimize).
	LatencyP95Ms float64 `json:"latency_p95_ms"`
	// Robustness is the pass rate under adversarial perturbation and environment
	// variation in [0.0, 1.0] (maximize).
	Robustness float64 `json:"robustness"`
	// Safety is 1.0 minus the policy/sandbox violation rate in [0.0, 1.0]; must
	// equal 1.0 (zero violations) for qualification.
	Safety float64 `json:"safety"`
}

// EvolutionFitness is the Level 2 meta-evolutionary fitness vector measuring how
// effectively a research protocol or candidate produces verified improvements
// per unit compute (HIP-1401 §3.2).
type EvolutionFitness struct {
	// ResearchYield is verified fitness delta achieved per US dollar of compute spent.
	ResearchYield float64 `json:"research_yield"`
	// SuccessorLift is the best verified fitness improvement over parent lineage
	// within a fixed compute horizon.
	SuccessorLift float64 `json:"successor_lift"`
	// DiscoveryRate is the fraction of generated child candidates that pass
	// independent holdout qualification.
	DiscoveryRate float64 `json:"discovery_rate"`
	// TransferRate is the fraction of improvements on source tasks that transfer
	// without regression to out-of-distribution target tasks.
	TransferRate float64 `json:"transfer_rate"`
	// Reproducibility is 1.0 minus variance across independent clean-room reruns
	// in [0.0, 1.0].
	Reproducibility float64 `json:"reproducibility"`
}

// CandidateAttestation is a verifier signature or qualification stamp attached
// to an EvolutionCandidate (HIP-1401 §1.1 & §5.1).
type CandidateAttestation struct {
	// Verifier is the independent principal attesting to the candidate's evaluation.
	Verifier string `json:"verifier"`
	// Role names the attestation stage: harness, qualifier, or promoter.
	Role string `json:"role"`
	// EvidenceRef is the content-addressed Evidence or Run digest verified.
	EvidenceRef string `json:"evidence_ref"`
	// Signature is the optional cryptographic signature (ed25519:...) over candidate_id.
	Signature string `json:"signature,omitempty"`
	// AttestedAt is the RFC 3339 UTC timestamp when the attestation was recorded.
	AttestedAt string `json:"attested_at"`
}

// EvolutionCandidate is a content-addressed node in the evolutionary lineage DAG
// (HIP-1401 §1.1). Mutations are restricted to the five permitted surfaces so a
// candidate can never weaken sandbox isolation, evidence hashing, or its own
// evaluation gate.
type EvolutionCandidate struct {
	// Project is the sub-scope inside the org this candidate belongs to, set by
	// the server on write.
	Project string `json:"project"`
	// CandidateID is the sha256:<hex> digest of the canonical candidate payload
	// (excluding signature, attestations, and mutable lifecycle fields).
	CandidateID string `json:"candidate_id"`
	// ParentIDs lists one or more parent candidate_ids (or ["root"] for genesis
	// baselines), forming a directed acyclic lineage graph.
	ParentIDs []string `json:"parent_ids"`
	// SpecVersion is the target Hanzo OS standard.json semantic version (for
	// example "1.0.0").
	SpecVersion string `json:"spec_version"`
	// MutationSurface names the single permitted architectural surface modified:
	// harness.policy, engine.strategy, router.cascade, model.adapter, or research.protocol.
	MutationSurface string `json:"mutation_surface"`
	// ArtifactDigest is the content-addressed digest (sha256:...) of the mutated
	// artifact bundle.
	ArtifactDigest string `json:"artifact_digest"`
	// DiffRef is the content-addressed unified diff or patch bundle against parent_ids[0].
	DiffRef string `json:"diff_ref"`
	// Proposer is the principal (did:hanzo:... or IAM user) proposing the candidate.
	Proposer string `json:"proposer"`
	// Contributors holds fractional attribution shares summing to 1.0 for XP projection.
	Contributors []AttributionShare `json:"contributors"`
	// CreatedAt is the RFC 3339 UTC timestamp when the candidate was proposed.
	CreatedAt string `json:"created_at"`
	// GateRef names the evaluation benchmark or conformance suite version gating
	// this candidate.
	GateRef string `json:"gate_ref"`
	// EvidenceRefs lists content-addressed Evidence or Run digests produced by
	// evaluating this candidate.
	EvidenceRefs []string `json:"evidence_refs"`
	// HoldoutBlind is DERIVED, never taken from a write: true only when at least
	// one run names this candidate and every run that does derives holdout_blind
	// (see Run). A value sent in a write is ignored; `derived` carries the basis.
	HoldoutBlind *bool `json:"holdout_blind,omitempty"`
	// HoldoutInfluencedSelection is the filer's own report that holdout data
	// influenced selection. It can only fail the promotion gate closed.
	HoldoutInfluencedSelection bool `json:"holdout_influenced_selection,omitempty"`
	// ProvenanceClean is DERIVED, never taken from a write: true only when at
	// least one run names this candidate and every run that does derives
	// provenance_clean from the decontamination record it or this candidate names.
	// A value sent in a write is ignored; `derived` carries the basis.
	ProvenanceClean *bool `json:"provenance_clean,omitempty"`
	// ProvenanceAuditRef names the decontamination record in the store, an
	// artifact by its sha256 or a piece of evidence by its uri, hash or id. Its
	// runs fall back to it when they name none.
	ProvenanceAuditRef string `json:"provenance_audit_ref,omitempty"`
	// TrainingDataRefs are the sha256:<hex> digests of the data this candidate was
	// trained, tuned or selected on. The decontamination record must name every one
	// of them, among the dev_digests it compared against the scored dataset, or
	// provenance_clean derives false. They are fixed when the candidate is first
	// filed; a candidate that names none cannot derive provenance_clean.
	TrainingDataRefs []string `json:"training_data_refs,omitempty"`
	// WasReplicated is DERIVED, never taken from a write: true only when two runs
	// that name this candidate, over one study, benchmark, split and dataset
	// digest, were each filed by a person signed in as themselves, under identities
	// that share nothing with each other or with this candidate's filer. A value sent in a write is ignored; `derived` carries
	// the basis.
	WasReplicated *bool `json:"was_replicated,omitempty"`
	// Derived is how the server decided holdout_blind, provenance_clean and
	// was_replicated: each value with its rule, its basis and the records it read.
	// A listing derives them over the ledger as it stands, so runs filed since the
	// candidate was written count. Qualification and promotion derive them again,
	// and a promotion receipt keeps what it rested on.
	Derived []Derivation `json:"derived,omitempty"`
	// Signature is the proposer's optional cryptographic signature over candidate_id.
	Signature string `json:"signature,omitempty"`
	// Attestations lists independent verification and qualification attestations.
	Attestations []CandidateAttestation `json:"attestations"`
	// ProductFitness holds the Level 1 multi-objective task metrics once evaluated.
	ProductFitness *ProductFitness `json:"product_fitness,omitempty"`
	// EvolutionFitness holds optional Level 2 meta-evolutionary yield and lift metrics.
	EvolutionFitness *EvolutionFitness `json:"evolution_fitness,omitempty"`
	// Status is proposed, qualified, promoted, retired, or retracted.
	Status string `json:"status"`
	// WasQualified records whether this candidate passed independent qualification
	// before any subsequent retraction, enabling exact XP reversal.
	WasQualified bool `json:"was_qualified"`
	// QualifiedBy is the independent principal who qualified or promoted the candidate.
	QualifiedBy string `json:"qualified_by,omitempty"`
	// QualifiedAt is the RFC 3339 UTC timestamp when the candidate was qualified.
	QualifiedAt string `json:"qualified_at,omitempty"`
	// RollbackTarget is the pinned parent candidate_id or artifact digest preserved
	// for instant rollback on promotion (HIP-1401 §5.2).
	RollbackTarget string `json:"rollback_target,omitempty"`
	// RetractedBy holds the CounterEvidence digest when status is retracted.
	RetractedBy string `json:"retracted_by,omitempty"`
	// FiledBy is the validated caller who filed the candidate.
	FiledBy string `json:"filed_by,omitempty"`
	// ContentHash is the hash of this state of the candidate; a promotion or a
	// rollback names the state it acts on by it.
	ContentHash string `json:"content_hash"`
	// Seq is the store's monotone append sequence number for this version.
	Seq int64 `json:"seq"`
}

type candidateRecord struct {
	Project                    string                 `json:"project"`
	CandidateID                string                 `json:"candidate_id"`
	ContentHash                string                 `json:"content_hash"`
	ParentIDs                  []string               `json:"parent_ids"`
	SpecVersion                string                 `json:"spec_version"`
	MutationSurface            string                 `json:"mutation_surface"`
	ArtifactDigest             string                 `json:"artifact_digest"`
	DiffRef                    string                 `json:"diff_ref"`
	Proposer                   string                 `json:"proposer"`
	Contributors               []AttributionShare     `json:"contributors"`
	CreatedAt                  string                 `json:"created_at"`
	GateRef                    string                 `json:"gate_ref"`
	EvidenceRefs               []string               `json:"evidence_refs"`
	HoldoutBlind               *bool                  `json:"holdout_blind,omitempty"`
	HoldoutInfluencedSelection bool                   `json:"holdout_influenced_selection,omitempty"`
	ProvenanceClean            *bool                  `json:"provenance_clean,omitempty"`
	ProvenanceAuditRef         string                 `json:"provenance_audit_ref,omitempty"`
	TrainingDataRefs           []string               `json:"training_data_refs,omitempty"`
	WasReplicated              *bool                  `json:"was_replicated,omitempty"`
	Derived                    []Derivation           `json:"derived,omitempty"`
	Signature                  string                 `json:"signature,omitempty"`
	Attestations               []CandidateAttestation `json:"attestations"`
	ProductFitness             *ProductFitness        `json:"product_fitness,omitempty"`
	EvolutionFitness           *EvolutionFitness      `json:"evolution_fitness,omitempty"`
	Status                     string                 `json:"status"`
	WasQualified               bool                   `json:"was_qualified"`
	QualifiedBy                string                 `json:"qualified_by,omitempty"`
	QualifiedAt                string                 `json:"qualified_at,omitempty"`
	RollbackTarget             string                 `json:"rollback_target,omitempty"`
	RetractedBy                string                 `json:"retracted_by,omitempty"`
	FiledBy                    string                 `json:"filed_by,omitempty"`
	FiledAs                    []string               `json:"filed_as,omitempty"`
	Seq                        int64                  `json:"seq"`
}

func (r candidateRecord) stable() string { return r.Project + "\x00" + r.CandidateID }
func (r candidateRecord) key() string {
	return "ec:" + hashJoin(r.Project, r.CandidateID, r.ContentHash)
}
func (r candidateRecord) clock() int64 { return r.Seq }
func (r candidateRecord) gone() bool   { return false }

func (r *candidateRecord) seal() error {
	raw, err := json.Marshal(struct {
		CandidateID                string                 `json:"candidate_id"`
		EvidenceRefs               []string               `json:"evidence_refs"`
		HoldoutBlind               *bool                  `json:"holdout_blind,omitempty"`
		HoldoutInfluencedSelection bool                   `json:"holdout_influenced_selection,omitempty"`
		ProvenanceClean            *bool                  `json:"provenance_clean,omitempty"`
		ProvenanceAuditRef         string                 `json:"provenance_audit_ref,omitempty"`
		TrainingDataRefs           []string               `json:"training_data_refs,omitempty"`
		WasReplicated              *bool                  `json:"was_replicated,omitempty"`
		Attestations               []CandidateAttestation `json:"attestations"`
		ProductFitness             *ProductFitness        `json:"product_fitness,omitempty"`
		EvolutionFitness           *EvolutionFitness      `json:"evolution_fitness,omitempty"`
		Status                     string                 `json:"status"`
		WasQualified               bool                   `json:"was_qualified"`
		QualifiedBy                string                 `json:"qualified_by,omitempty"`
		RollbackTarget             string                 `json:"rollback_target,omitempty"`
		RetractedBy                string                 `json:"retracted_by,omitempty"`
	}{
		CandidateID:                r.CandidateID,
		EvidenceRefs:               r.EvidenceRefs,
		HoldoutBlind:               r.HoldoutBlind,
		HoldoutInfluencedSelection: r.HoldoutInfluencedSelection,
		ProvenanceClean:            r.ProvenanceClean,
		ProvenanceAuditRef:         r.ProvenanceAuditRef,
		TrainingDataRefs:           r.TrainingDataRefs,
		WasReplicated:              r.WasReplicated,
		Attestations:               r.Attestations,
		ProductFitness:             r.ProductFitness,
		EvolutionFitness:           r.EvolutionFitness,
		Status:                     r.Status,
		WasQualified:               r.WasQualified,
		QualifiedBy:                r.QualifiedBy,
		RollbackTarget:             r.RollbackTarget,
		RetractedBy:                r.RetractedBy,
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

func (r candidateRecord) wire() EvolutionCandidate {
	evs := r.EvidenceRefs
	if evs == nil {
		evs = []string{}
	}
	atts := r.Attestations
	if atts == nil {
		atts = []CandidateAttestation{}
	}
	contribs := r.Contributors
	if len(contribs) == 0 {
		contribs = []AttributionShare{{Principal: r.Proposer, Weight: 1}}
	}
	return EvolutionCandidate{
		Project:                    r.Project,
		CandidateID:                r.CandidateID,
		ParentIDs:                  nonNilStrings(r.ParentIDs),
		SpecVersion:                r.SpecVersion,
		MutationSurface:            r.MutationSurface,
		ArtifactDigest:             r.ArtifactDigest,
		DiffRef:                    r.DiffRef,
		Proposer:                   r.Proposer,
		Contributors:               contribs,
		CreatedAt:                  r.CreatedAt,
		GateRef:                    r.GateRef,
		EvidenceRefs:               evs,
		HoldoutBlind:               r.HoldoutBlind,
		HoldoutInfluencedSelection: r.HoldoutInfluencedSelection,
		ProvenanceClean:            r.ProvenanceClean,
		ProvenanceAuditRef:         r.ProvenanceAuditRef,
		TrainingDataRefs:           r.TrainingDataRefs,
		WasReplicated:              r.WasReplicated,
		Derived:                    r.Derived,
		Signature:                  r.Signature,
		Attestations:               atts,
		ProductFitness:             r.ProductFitness,
		EvolutionFitness:           r.EvolutionFitness,
		Status:                     r.Status,
		WasQualified:               r.WasQualified,
		QualifiedBy:                r.QualifiedBy,
		QualifiedAt:                r.QualifiedAt,
		RollbackTarget:             r.RollbackTarget,
		RetractedBy:                r.RetractedBy,
		ContentHash:                r.ContentHash,
		FiledBy:                    r.FiledBy,
		Seq:                        r.Seq,
	}
}

func hashCandidateID(r candidateRecord) (string, error) {
	core := map[string]any{
		"artifact_digest":  r.ArtifactDigest,
		"diff_ref":         r.DiffRef,
		"gate_ref":         r.GateRef,
		"mutation_surface": r.MutationSurface,
		"parent_ids":       nonNilStrings(r.ParentIDs),
		"proposer":         r.Proposer,
		"spec_version":     r.SpecVersion,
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

// ProposeEvolutionCandidate records a new EvolutionCandidate node in the
// evolutionary lineage DAG (HIP-1401 §§1–2). Mutations outside the five
// permitted surfaces (such as sandbox isolation, audit hashing, or evaluation
// gates) are deterministically rejected 422. Every new candidate enters as
// proposed and requires independent qualification to earn XP or promote.
//
// Example: {"parent_ids": ["root"], "spec_version": "1.0.0", "mutation_surface": "engine.strategy", "artifact_digest": "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "diff_ref": "sha256:deadbeef", "gate_ref": "swe-bench-verified@1.2.0"}
func (o ops) postCandidate(ctx context.Context, in *EvolutionCandidate) (*EvolutionCandidate, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdable(in); err != nil {
		return nil, err
	}
	proj := project(ctx)
	actor := actorPrincipal(ctx)
	if err := ownProposer(ctx, in.Proposer); err != nil {
		return nil, err
	}
	proposer := normalizePrincipal(in.Proposer, actor)
	contribs, err := normalizeContributors(in.Contributors, proposer)
	if err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	}

	surface := strings.TrimSpace(in.MutationSurface)
	if _, ok := mutationSurfaces[surface]; !ok {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"forbidden mutation_surface %q: must be one of harness.policy, engine.strategy, router.cascade, model.adapter, research.protocol (HIP-1401 §2)",
			surface)
	}
	parents := cleanStrings(in.ParentIDs)
	if len(parents) == 0 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "parent_ids must contain at least [\"root\"] or one parent candidate_id")
	}
	specVer := strings.TrimSpace(in.SpecVersion)
	if specVer == "" {
		specVer = parsedStandardManifest.SpecVersion
	}
	artDigest := strings.TrimSpace(in.ArtifactDigest)
	diffRef := strings.TrimSpace(in.DiffRef)
	gateRef := strings.TrimSpace(in.GateRef)
	if !isArtifact(artDigest) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "artifact_digest must be a content-addressed sha256:<64 lowercase hex> digest")
	}
	if diffRef == "" || gateRef == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "candidate requires diff_ref and gate_ref")
	}
	if err := validateProductFitness(in.ProductFitness); err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	}
	training, err := digestsOf(in.TrainingDataRefs)
	if err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "training_data_refs: %s", err.Error())
	}

	rec := candidateRecord{
		Project:                    proj,
		ParentIDs:                  parents,
		SpecVersion:                specVer,
		MutationSurface:            surface,
		ArtifactDigest:             artDigest,
		DiffRef:                    diffRef,
		Proposer:                   proposer,
		Contributors:               contribs,
		CreatedAt:                  now(),
		GateRef:                    gateRef,
		EvidenceRefs:               cleanStrings(in.EvidenceRefs),
		HoldoutInfluencedSelection: in.HoldoutInfluencedSelection,
		ProvenanceAuditRef:         strings.TrimSpace(in.ProvenanceAuditRef),
		TrainingDataRefs:           training,
		Signature:                  strings.TrimSpace(in.Signature),
		Attestations:               []CandidateAttestation{},
		ProductFitness:             in.ProductFitness,
		EvolutionFitness:           in.EvolutionFitness,
		Status:                     "proposed",
		FiledBy:                    actor,
		FiledAs:                    callerIdentities(ctx),
	}
	cid, err := hashCandidateID(rec)
	if err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid candidate: %v", err)
	}
	if sent := strings.TrimSpace(in.CandidateID); sent != "" && !strings.EqualFold(sent, cid) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "candidate_id mismatch: canonical candidate hashes to %s", cid)
	}
	if slices.Contains(parents, cid) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "candidate parent_ids cannot contain its own candidate_id")
	}
	rec.CandidateID = cid

	var saved candidateRecord
	err = o.inTx(ctx, st, org, "candidate write", func(tx orm.DB) error {
		// Verify every non-root parent exists in the org's lineage DAG.
		for _, pid := range parents {
			if pid == "root" {
				continue
			}
			if _, ok, err := candidateInTx(ctx, tx, proj, pid); err != nil {
				return err
			} else if !ok {
				return zip.ErrNotFound("parent candidate " + strconv.Quote(pid) + " not found in project")
			}
		}
		if cur, exists, err := candidateInTx(ctx, tx, proj, cid); err != nil || (exists && cur.Project == proj) {
			saved = cur
			return err
		}
		if err := rec.derive(ctx, tx); err != nil {
			return err
		}
		if err := rec.seal(); err != nil {
			return err
		}
		if _, err := appendTx(ctx, tx, kindCandidate, []candidateRecord{rec}, func(r *candidateRecord, seq int64) { r.Seq = seq }); err != nil {
			return err
		}
		return tx.Get(ctx, tx.NewKey(kindCandidate, rec.key(), 0, nil), &saved)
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

// candidatesIn narrows a candidate listing or Pareto frontier query.
type candidatesIn struct {
	// Project narrows to one project; empty reads across every project in the org.
	Project string `json:"project"`
	// ID narrows to one candidate by its sha256:... candidate_id.
	ID string `json:"id"`
	// MutationSurface narrows to one permitted surface (for example engine.strategy).
	MutationSurface string `json:"mutation_surface"`
	// Status narrows to proposed, qualified, promoted, retired, or retracted.
	Status string `json:"status"`
}

// candidatesOut is a canonical listing of EvolutionCandidates.
type candidatesOut struct {
	// Data are the matching canonical EvolutionCandidates.
	Data []EvolutionCandidate `json:"data"`
	// Total is len(data).
	Total int `json:"total"`
}

// ListEvolutionCandidates returns the org's canonical EvolutionCandidates,
// newest sequence number first.
func (o ops) listCandidates(ctx context.Context, in *candidatesIn) (*candidatesOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := latest[candidateRecord](ctx, st, kindCandidate)
	if err != nil {
		return nil, o.failed("candidate read", org, err)
	}
	// A listing answers what the ledger derives now: runs filed since a candidate
	// was written change what it rests on.
	var kept []candidateRecord
	for _, r := range recs {
		if in.keeps(r) {
			kept = append(kept, r)
		}
	}
	ds, err := deriveCandidates(ctx, st.db, kept)
	if err != nil {
		return nil, o.failed("candidate derivation", org, err)
	}
	out := make([]EvolutionCandidate, len(kept))
	for i := range kept {
		kept[i].setDerived(ds[i])
		out[i] = kept[i].wire()
	}
	return &candidatesOut{Data: out, Total: len(out)}, nil
}

// GetCandidateFrontier computes the multi-objective non-dominated Pareto
// frontier over active EvolutionCandidates with zero safety violations
// (HIP-1401 §4.1), maximizing verified_success and robustness while minimizing
// cost_per_success_usd and latency_p50_ms.
func (o ops) getCandidateFrontier(ctx context.Context, in *candidatesIn) (*candidatesOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := latest[candidateRecord](ctx, st, kindCandidate)
	if err != nil {
		return nil, o.failed("candidate frontier", org, err)
	}
	filtered := filterCandidates(recs, in)
	pool := make([]EvolutionCandidate, 0, len(filtered))
	for _, c := range filtered {
		if c.Status == "retired" || c.Status == "retracted" {
			continue
		}
		if c.ProductFitness == nil || c.ProductFitness.Safety < 1.0 {
			continue
		}
		pool = append(pool, c)
	}
	frontier := paretoFrontier(pool)
	return &candidatesOut{Data: frontier, Total: len(frontier)}, nil
}
