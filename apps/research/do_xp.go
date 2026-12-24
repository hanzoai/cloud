package research

import (
	"context"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"

	"zap-proto.io/zip"
)

// ── HIP-1402: Hanzo XP Deterministic Read Projection ──────────────────────────

// XPProjection is one deterministic, content-addressed contribution credit or
// retraction reversal derived from the Evidence store (HIP-1402 §2.1).
type XPProjection struct {
	// ProjectionID is the deterministic sha256:<hex> digest of
	// (evidence_ref, principal, domain, reason, rule_version).
	ProjectionID string `json:"projection_id"`
	// Principal is the human or agent identity receiving this non-transferable delta.
	Principal string `json:"principal"`
	// Domain is one of the six closed skill domains: harness, engine, model,
	// sandbox, science, or spec.
	Domain string `json:"domain"`
	// Delta is the signed integer XP change (positive on verified qualification
	// or replication, negative on retraction reversal).
	Delta int `json:"delta"`
	// Reason is candidate_qualified, claim_replicated, conformance_resolved, or retracted.
	Reason string `json:"reason"`
	// EvidenceRef is the Evidence or Run digest backing this XP entry.
	EvidenceRef string `json:"evidence_ref"`
	// CandidateRef is the EvolutionCandidate or ResearchClaim digest that earned
	// or lost this XP.
	CandidateRef string `json:"candidate_ref,omitempty"`
	// RuleVersion is the semantic version of the pure XP projection function ("1.0.0").
	RuleVersion string `json:"rule_version"`
	// EffectiveAt is the RFC 3339 UTC timestamp of the underlying verification or retraction.
	EffectiveAt string `json:"effective_at"`
	// RetractedBy names the CounterEvidence digest when this credit was reversed,
	// or null/empty while active.
	RetractedBy string `json:"retracted_by,omitempty"`
}

// XPBalance summarizes one principal's non-transferable verified XP across
// skill domains (HIP-1402 §1).
type XPBalance struct {
	// Principal is the human or agent identity whose verified reputation this summarizes.
	Principal string `json:"principal"`
	// TotalXP is the sum of net verified XP across all six domains.
	TotalXP int `json:"total_xp"`
	// Domains maps each active skill domain (harness, engine, model, sandbox,
	// science, spec) to its net verified integer XP.
	Domains map[string]int `json:"domains"`
}

// xpIn filters the read-only Hanzo XP projection via query parameters.
type xpIn struct {
	// Project narrows the projection to one project; empty folds the whole org.
	Project string `json:"project"`
	// Principal narrows to one principal (did:hanzo:... or user id).
	Principal string `json:"principal"`
	// Domain narrows to one skill domain (harness, engine, model, sandbox, science, spec).
	Domain string `json:"domain"`
}

// xpOut is the deterministic HIP-1402 Hanzo XP read projection.
type xpOut struct {
	// RuleVersion is the semantic version of the deterministic projection rules ("1.0.0").
	RuleVersion string `json:"rule_version"`
	// NonTransferable is always true: Hanzo XP is soulbound reputation, never a
	// transferable token or currency (HIP-1402 §1).
	NonTransferable bool `json:"non_transferable"`
	// Balances lists per-principal domain XP totals sorted by total_xp descending.
	Balances []XPBalance `json:"balances"`
	// Projections lists every deterministic XPProjection event folded into Balances.
	Projections []XPProjection `json:"projections"`
}

// GetResearchXP computes the deterministic, non-transferable Hanzo XP read
// projection (HIP-1402) from canonical qualified EvolutionCandidates and
// independently replicated confirmatory ResearchClaims. Unqualified proposals,
// exploratory runs, and unreplicated claims yield strictly zero XP, and any
// retracted claim or candidate emits a compensating negative projection that
// reverses the credit to net zero.
func (o ops) getXP(ctx context.Context, in *xpIn) (*xpOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	wantDom := strings.TrimSpace(strings.ToLower(in.Domain))
	if wantDom != "" && !xpDomains[wantDom] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "domain must be harness, engine, model, sandbox, science, or spec")
	}
	cands, err := latest[candidateRecord](ctx, st, kindCandidate)
	if err != nil {
		return nil, o.failed("xp candidate read", org, err)
	}
	claims, err := latest[claimRecord](ctx, st, kindClaim)
	if err != nil {
		return nil, o.failed("xp claim read", org, err)
	}
	regs, err := latest[regressionRecord](ctx, st, kindRegression)
	if err != nil {
		return nil, o.failed("xp regression read", org, err)
	}

	out := projectXP(cands, claims, regs, strings.TrimSpace(in.Project), strings.TrimSpace(in.Principal), wantDom)
	return &out, nil
}

func projectXP(cands []candidateRecord, claims []claimRecord, regs []regressionRecord, wantProj, wantPrincipal, wantDom string) xpOut {
	// Order chronologically by Seq ascending so projections fold deterministically.
	slices.SortFunc(cands, func(a, b candidateRecord) int { return int(a.Seq - b.Seq) })
	slices.SortFunc(claims, func(a, b claimRecord) int { return int(a.Seq - b.Seq) })
	slices.SortFunc(regs, func(a, b regressionRecord) int { return int(a.Seq - b.Seq) })

	var projs []XPProjection
	appendEntry := func(p XPProjection) {
		if wantPrincipal != "" && !samePrincipal(p.Principal, wantPrincipal) {
			return
		}
		if wantDom != "" && p.Domain != wantDom {
			return
		}
		p.ProjectionID = "sha256:" + hashJoin(p.EvidenceRef, p.Principal, p.Domain, p.Reason, p.CandidateRef, p.RuleVersion)
		projs = append(projs, p)
	}

	// 1. Qualified / Promoted EvolutionCandidates (HIP-1401 -> HIP-1402).
	for _, c := range cands {
		if wantProj != "" && c.Project != wantProj {
			continue
		}
		if !c.WasQualified {
			continue // No XP for unqualified activity (HIP-1402 §1).
		}
		domain := mutationSurfaces[c.MutationSurface]
		if domain == "" {
			domain = "engine"
		}
		baseXP := 100.0
		if c.ProductFitness != nil {
			baseXP += 100.0 * math.Max(0, math.Min(1, c.ProductFitness.VerifiedSuccess))
		}
		evRef := c.CandidateID
		if len(c.EvidenceRefs) > 0 {
			evRef = c.EvidenceRefs[0]
		}
		contribs := c.Contributors
		if len(contribs) == 0 {
			contribs = []AttributionShare{{Principal: c.Proposer, Weight: 1}}
		}
		for _, sh := range contribs {
			award := int(math.Round(baseXP * sh.Weight))
			if award <= 0 {
				continue
			}
			pr := canonicalDID(sh.Principal)
			appendEntry(XPProjection{
				Principal:    pr,
				Domain:       domain,
				Delta:        award,
				Reason:       "candidate_qualified",
				EvidenceRef:  evRef,
				CandidateRef: c.CandidateID,
				RuleVersion:  xpRuleVersion,
				EffectiveAt:  firstNonEmpty(c.QualifiedAt, c.CreatedAt),
				RetractedBy:  c.RetractedBy,
			})
			if c.Status == "retracted" {
				appendEntry(XPProjection{
					Principal:    pr,
					Domain:       domain,
					Delta:        -award,
					Reason:       "retracted",
					EvidenceRef:  firstNonEmpty(c.RetractedBy, evRef),
					CandidateRef: c.CandidateID,
					RuleVersion:  xpRuleVersion,
					EffectiveAt:  firstNonEmpty(c.QualifiedAt, c.CreatedAt),
					RetractedBy:  c.RetractedBy,
				})
			}
		}
	}

	// 2. Independently Replicated Confirmatory ResearchClaims (HIP-1403 -> HIP-1402).
	for _, cl := range claims {
		if wantProj != "" && cl.Project != wantProj {
			continue
		}
		if cl.Mode != "confirmatory" || !cl.WasReplicated {
			continue // Exploratory and unreplicated claims earn 0 XP (HIP-1402 §1 & HIP-1403 §3.1).
		}
		evRef := cl.RunID
		if len(cl.EvidenceRefs) > 0 {
			evRef = cl.EvidenceRefs[0]
		}
		retractedBy := ""
		if cl.CounterEvidence != nil {
			retractedBy = cl.CounterEvidence.EvidenceRef
		}
		contribs := cl.Contributors
		if len(contribs) == 0 {
			contribs = []AttributionShare{{Principal: cl.Proposer, Weight: 1}}
		}
		for _, sh := range contribs {
			award := int(math.Round(100.0 * sh.Weight))
			if award <= 0 {
				continue
			}
			pr := canonicalDID(sh.Principal)
			appendEntry(XPProjection{
				Principal:    pr,
				Domain:       "science",
				Delta:        award,
				Reason:       "claim_replicated",
				EvidenceRef:  evRef,
				CandidateRef: cl.ClaimID,
				RuleVersion:  xpRuleVersion,
				EffectiveAt:  cl.UpdatedAt,
				RetractedBy:  retractedBy,
			})
			if cl.Status == "retracted" {
				appendEntry(XPProjection{
					Principal:    pr,
					Domain:       "science",
					Delta:        -award,
					Reason:       "retracted",
					EvidenceRef:  firstNonEmpty(retractedBy, evRef),
					CandidateRef: cl.ClaimID,
					RuleVersion:  xpRuleVersion,
					EffectiveAt:  cl.UpdatedAt,
					RetractedBy:  retractedBy,
				})
			}
		}
		// Independent verifiers whose replication agreed earn 50 science XP (also reversed if claim retracted).
		seenVerifier := map[string]bool{}
		for _, rep := range cl.Replications {
			if !rep.Agreed {
				continue
			}
			vp := canonicalDID(rep.Verifier)
			if seenVerifier[vp] {
				continue
			}
			seenVerifier[vp] = true
			appendEntry(XPProjection{
				Principal:    vp,
				Domain:       "science",
				Delta:        50,
				Reason:       "claim_replicated",
				EvidenceRef:  rep.RunID,
				CandidateRef: cl.ClaimID,
				RuleVersion:  xpRuleVersion,
				EffectiveAt:  rep.ReplicatedAt,
				RetractedBy:  retractedBy,
			})
			if cl.Status == "retracted" {
				appendEntry(XPProjection{
					Principal:    vp,
					Domain:       "science",
					Delta:        -50,
					Reason:       "retracted",
					EvidenceRef:  firstNonEmpty(retractedBy, rep.RunID),
					CandidateRef: cl.ClaimID,
					RuleVersion:  xpRuleVersion,
					EffectiveAt:  cl.UpdatedAt,
					RetractedBy:  retractedBy,
				})
			}
		}
	}

	// 3. Resolved Conformance / Regression Fixes (HIP-1404 -> HIP-1402).
	candByID := map[string]candidateRecord{}
	for _, c := range cands {
		candByID[c.CandidateID] = c
	}
	for _, rg := range regs {
		if wantProj != "" && rg.Project != wantProj {
			continue
		}
		if rg.Status != "fixed" || rg.FixCandidateRef == "" {
			continue
		}
		fix, ok := candByID[rg.FixCandidateRef]
		if !ok || !fix.WasQualified || fix.Status == "retracted" {
			continue
		}
		dom := "harness"
		if rg.SourceKind == "conformance_failure" {
			dom = "spec"
		}
		appendEntry(XPProjection{
			Principal:    canonicalDID(fix.Proposer),
			Domain:       dom,
			Delta:        50,
			Reason:       "conformance_resolved",
			EvidenceRef:  rg.RegressionID,
			CandidateRef: fix.CandidateID,
			RuleVersion:  xpRuleVersion,
			EffectiveAt:  rg.UpdatedAt,
		})
	}

	// Fold Projections into per-principal domain balances.
	byPrincipal := map[string]map[string]int{}
	for _, p := range projs {
		dm := byPrincipal[p.Principal]
		if dm == nil {
			dm = map[string]int{}
			byPrincipal[p.Principal] = dm
		}
		dm[p.Domain] += p.Delta
	}
	balances := make([]XPBalance, 0, len(byPrincipal))
	for pr, dm := range byPrincipal {
		tot := 0
		for _, v := range dm {
			tot += v
		}
		balances = append(balances, XPBalance{
			Principal: pr,
			TotalXP:   tot,
			Domains:   dm,
		})
	}
	sort.Slice(balances, func(i, j int) bool {
		if balances[i].TotalXP != balances[j].TotalXP {
			return balances[i].TotalXP > balances[j].TotalXP
		}
		return balances[i].Principal < balances[j].Principal
	})
	if projs == nil {
		projs = []XPProjection{}
	}
	return xpOut{
		RuleVersion:     xpRuleVersion,
		NonTransferable: true,
		Balances:        balances,
		Projections:     projs,
	}
}
