package research

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"hanzo.ai/orm"

	"hanzo.ai/cloud/sdk"
)

// ── route registration & pure helpers ─────────────────────────────────────────

func doRoutes(app cloud.Router, o ops) {
	g := app.Group("/v1/research")
	g.Get("/standard", o.getStandard)
	g.Post("/hypotheses", o.postHypothesis)
	g.Get("/hypotheses", o.listHypotheses)
	g.Post("/claims", o.postClaim)
	g.Get("/claims", o.listClaims)
	g.Post("/claims/:id/replicate", o.replicateClaim)
	g.Post("/claims/:id/retract", o.retractClaim)
	g.Post("/candidates", o.postCandidate)
	g.Get("/candidates", o.listCandidates)
	g.Get("/candidates/status", o.getCandidatesStatus)
	g.Get("/candidates/frontier", o.getCandidateFrontier)
	g.Post("/candidates/:id/qualify", o.qualifyCandidate)
	g.Post("/candidates/:id/retract", o.retractCandidate)
	g.Get("/xp", o.getXP)
	g.Post("/regressions", o.postRegression)
	g.Get("/regressions", o.listRegressions)
}

func actorPrincipal(ctx context.Context) string {
	u := by(ctx)
	if u != "" {
		return u
	}
	if org := strings.TrimSpace(cloud.Who(ctx).Org); org != "" {
		return org
	}
	return ""
}

func canonicalDID(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "did:") {
		return p
	}
	return "did:hanzo:" + p
}

func barePrincipal(p string) string {
	p = strings.TrimSpace(strings.ToLower(p))
	p = strings.TrimPrefix(p, "did:hanzo:")
	return p
}

func samePrincipal(a, b string) bool {
	ba, bb := barePrincipal(a), barePrincipal(b)
	return ba != "" && ba == bb
}

func normalizePrincipal(given, actor string) string {
	g := strings.TrimSpace(given)
	if g != "" {
		return canonicalDID(g)
	}
	return canonicalDID(actor)
}

func normalizeContributors(in []AttributionShare, fallback string) ([]AttributionShare, error) {
	if len(in) == 0 {
		return []AttributionShare{{Principal: fallback, Weight: 1.0}}, nil
	}
	out := make([]AttributionShare, 0, len(in))
	sum := 0.0
	for _, s := range in {
		pr := canonicalDID(s.Principal)
		if pr == "" {
			return nil, fmt.Errorf("contributor principal cannot be empty")
		}
		if s.Weight <= 0 || s.Weight > 1 || math.IsNaN(s.Weight) || math.IsInf(s.Weight, 0) {
			return nil, fmt.Errorf("contributor weight %.4f must be in (0, 1]", s.Weight)
		}
		sum += s.Weight
		out = append(out, AttributionShare{Principal: pr, Weight: s.Weight})
	}
	if math.Abs(sum-1.0) > 1e-6 {
		return nil, fmt.Errorf("contributor attribution weights must sum to 1.0 (got %.6f)", sum)
	}
	return out, nil
}

func hasContributor(cs []AttributionShare, principal string) bool {
	for _, c := range cs {
		if samePrincipal(c.Principal, principal) {
			return true
		}
	}
	return false
}

func validateProductFitness(pf *ProductFitness) error {
	if pf == nil {
		return nil
	}
	for name, v := range map[string]float64{
		"verified_success": pf.VerifiedSuccess,
		"robustness":       pf.Robustness,
		"safety":           pf.Safety,
	} {
		if math.IsNaN(v) || v < 0 || v > 1 {
			return fmt.Errorf("product_fitness.%s must be in [0.0, 1.0]", name)
		}
	}
	for name, v := range map[string]float64{
		"cost_per_success_usd": pf.CostPerSuccessUSD,
		"latency_p50_ms":       pf.LatencyP50Ms,
		"latency_p95_ms":       pf.LatencyP95Ms,
	} {
		if math.IsNaN(v) || v < 0 {
			return fmt.Errorf("product_fitness.%s must be non-negative", name)
		}
	}
	return nil
}

func filterCandidates(recs []candidateRecord, in *candidatesIn) []EvolutionCandidate {
	out := []EvolutionCandidate{}
	for _, r := range recs {
		if in.keeps(r) {
			out = append(out, r.wire())
		}
	}
	return out
}

// keeps reports whether a candidate is one the query asks for.
func (in *candidatesIn) keeps(r candidateRecord) bool {
	wantProj := strings.TrimSpace(in.Project)
	wantID := strings.TrimSpace(in.ID)
	wantSurf := strings.TrimSpace(in.MutationSurface)
	wantStatus := strings.TrimSpace(strings.ToLower(in.Status))
	return (wantProj == "" || r.Project == wantProj) && (wantID == "" || r.CandidateID == wantID) &&
		(wantSurf == "" || r.MutationSurface == wantSurf) && (wantStatus == "" || r.Status == wantStatus)
}

// dominates reports whether candidate a Pareto-dominates b on the HIP-1401 §3.1
// objectives: higher verified_success, lower cost_per_success_usd, lower
// latency_p50_ms, higher robustness, higher safety.
func dominates(a, b ProductFitness) bool {
	atLeast := a.VerifiedSuccess >= b.VerifiedSuccess &&
		a.CostPerSuccessUSD <= b.CostPerSuccessUSD &&
		a.LatencyP50Ms <= b.LatencyP50Ms &&
		a.Robustness >= b.Robustness &&
		a.Safety >= b.Safety
	if !atLeast {
		return false
	}
	return a.VerifiedSuccess > b.VerifiedSuccess ||
		a.CostPerSuccessUSD < b.CostPerSuccessUSD ||
		a.LatencyP50Ms < b.LatencyP50Ms ||
		a.Robustness > b.Robustness ||
		a.Safety > b.Safety
}

func paretoFrontier(pool []EvolutionCandidate) []EvolutionCandidate {
	out := []EvolutionCandidate{}
	for i, cand := range pool {
		dominated := false
		for j, other := range pool {
			if i == j {
				continue
			}
			if dominates(*other.ProductFitness, *cand.ProductFitness) {
				dominated = true
				break
			}
		}
		if !dominated {
			out = append(out, cand)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		fi, fj := out[i].ProductFitness, out[j].ProductFitness
		if fi.VerifiedSuccess != fj.VerifiedSuccess {
			return fi.VerifiedSuccess > fj.VerifiedSuccess
		}
		if fi.CostPerSuccessUSD != fj.CostPerSuccessUSD {
			return fi.CostPerSuccessUSD < fj.CostPerSuccessUSD
		}
		return out[i].CandidateID < out[j].CandidateID
	})
	return out
}

func replicationAgrees(v1 float64, lo1, hi1 *float64, v2 float64, lo2, hi2 *float64, tol float64) bool {
	if lo1 != nil && hi1 != nil && lo2 != nil && hi2 != nil {
		return *lo1 <= *hi2 && *lo2 <= *hi1
	}
	if lo1 != nil && hi1 != nil {
		return v2 >= *lo1 && v2 <= *hi1
	}
	if lo2 != nil && hi2 != nil {
		return v1 >= *lo2 && v1 <= *hi2
	}
	scale := math.Max(1.0, math.Abs(v1))
	return math.Abs(v1-v2) <= tol*scale
}

func canonicalRunInTx(ctx context.Context, tx orm.DB, proj, id string) (runRecord, bool, error) {
	var recs []runRecord
	if _, err := tx.Query(kindRun).GetAll(ctx, &recs); err != nil {
		return runRecord{}, false, err
	}
	canonMap := canonical(recs)
	if r, ok := canonMap[proj+"\x00"+id]; ok {
		return r, true, nil
	}
	for _, r := range canonMap {
		if r.ID == id {
			return r, true, nil
		}
	}
	return runRecord{}, false, nil
}

func hypothesisInTx(ctx context.Context, tx orm.DB, proj, id string) (hypothesisRecord, bool, error) {
	var recs []hypothesisRecord
	if _, err := tx.Query(kindHypothesis).GetAll(ctx, &recs); err != nil {
		return hypothesisRecord{}, false, err
	}
	canonMap := canonical(recs)
	if r, ok := canonMap[proj+"\x00"+id]; ok {
		return r, true, nil
	}
	for _, r := range canonMap {
		if r.HypothesisID == id {
			return r, true, nil
		}
	}
	return hypothesisRecord{}, false, nil
}

func claimInTx(ctx context.Context, tx orm.DB, proj, id string) (claimRecord, bool, error) {
	var recs []claimRecord
	if _, err := tx.Query(kindClaim).GetAll(ctx, &recs); err != nil {
		return claimRecord{}, false, err
	}
	canonMap := canonical(recs)
	if r, ok := canonMap[proj+"\x00"+id]; ok {
		return r, true, nil
	}
	for _, r := range canonMap {
		if r.ClaimID == id {
			return r, true, nil
		}
	}
	return claimRecord{}, false, nil
}

func candidateInTx(ctx context.Context, tx orm.DB, proj, id string) (candidateRecord, bool, error) {
	var recs []candidateRecord
	if _, err := tx.Query(kindCandidate).GetAll(ctx, &recs); err != nil {
		return candidateRecord{}, false, err
	}
	canonMap := canonical(recs)
	if r, ok := canonMap[proj+"\x00"+id]; ok {
		return r, true, nil
	}
	for _, r := range canonMap {
		if r.CandidateID == id {
			return r, true, nil
		}
	}
	return candidateRecord{}, false, nil
}

func regressionInTx(ctx context.Context, tx orm.DB, proj, id string) (regressionRecord, bool, error) {
	var recs []regressionRecord
	if _, err := tx.Query(kindRegression).GetAll(ctx, &recs); err != nil {
		return regressionRecord{}, false, err
	}
	canonMap := canonical(recs)
	if r, ok := canonMap[proj+"\x00"+id]; ok {
		return r, true, nil
	}
	for _, r := range canonMap {
		if r.RegressionID == id {
			return r, true, nil
		}
	}
	return regressionRecord{}, false, nil
}

func measureFromRun(r Run, metric string) (float64, *float64, *float64, bool) {
	for _, m := range r.Measures {
		if m.Metric == metric && (m.Category == "all" || m.Category == "") {
			return m.Value, m.Lo, m.Hi, true
		}
	}
	for _, m := range r.Measures {
		if m.Metric == metric {
			return m.Value, m.Lo, m.Hi, true
		}
	}
	return 0, nil, nil, false
}

func costFromRun(r Run) (float64, bool) {
	for _, m := range r.Measures {
		if m.Metric == "cost_usd" && (m.Category == "all" || m.Category == "") {
			return m.Value, true
		}
	}
	return 0, false
}

func cleanStrings(xs []string) []string {
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if s := strings.TrimSpace(x); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func nonNilStrings(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

func mergeStrings(a, b []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(a)+len(b))
	for _, x := range append(slices.Clone(a), b...) {
		if x != "" && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
