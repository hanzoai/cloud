package zoo

import (
	"context"
	"os"
	"regexp"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// defaultPublicOrg resolves the organization whose visibility=="public"
// research records populate the public Zoo surface.
func defaultPublicOrg() string {
	if v := strings.TrimSpace(os.Getenv("ZOO_PUBLIC_ORG")); v != "" {
		return v
	}
	return "hanzo"
}

// authorizeScope enforces strict visibility isolation:
//   - Public requests (includePrivate=false) always receive public-only data.
//   - includePrivate=true requires a validated platform SuperAdmin
//     (owner == "admin") OR an authenticated caller acting in the target org.
//   - Any unauthenticated or cross-org private request fails closed with 403.
func authorizeScope(ctx context.Context, requestedOrg string, includePrivate bool) (org string, allowPrivate bool, err error) {
	reqOrg := strings.TrimSpace(requestedOrg)
	if !includePrivate {
		if reqOrg == "" {
			reqOrg = defaultPublicOrg()
		}
		return reqOrg, false, nil
	}

	isSuper := isSuperCtx(ctx)
	callerOrg, hasOrg := principal.OrgFrom(ctx)
	callerOrg = strings.TrimSpace(callerOrg)

	if !isSuper && (!hasOrg || callerOrg == "") {
		return "", false, zip.ErrForbidden("include_private requires an authenticated organization or SuperAdmin caller")
	}
	if !isSuper && reqOrg != "" && !strings.EqualFold(reqOrg, callerOrg) {
		return "", false, zip.ErrForbidden("cannot read private zoo data for another organization")
	}
	if reqOrg != "" {
		return reqOrg, true, nil
	}
	if hasOrg && callerOrg != "" {
		return callerOrg, true, nil
	}
	return defaultPublicOrg(), true, nil
}

func isSuperCtx(ctx context.Context) bool {
	if principal.SuperFrom(ctx) {
		return true
	}
	if c, ok := cloud.Request(ctx); ok && c != nil {
		return principal.Super(c)
	}
	return false
}

func isOrgAdminCtx(ctx context.Context) bool {
	if cloud.Who(ctx).OrgAdmin {
		return true
	}
	if c, ok := cloud.Request(ctx); ok && c != nil {
		return principal.IsOrgAdmin(c)
	}
	return false
}

// canViewGlobalCatalogWorkspace reports whether ctx may read internal workspace
// metadata (blockers, owner, ETA, active_job_id, WIP gates) on the global
// defaultPublicOrg() ("hanzo") Model Zoo catalog. Cross-tenant callers (e.g.
// "acme" members or org admins) are always denied.
func canViewGlobalCatalogWorkspace(ctx context.Context) bool {
	if isSuperCtx(ctx) {
		return true
	}
	if !principal.ValidatedFrom(ctx) {
		return false
	}
	callerOrg, hasOrg := principal.OrgFrom(ctx)
	return hasOrg && strings.EqualFold(strings.TrimSpace(callerOrg), defaultPublicOrg())
}

// canViewPrivateResearchCatalog reports whether ctx may read or mutate
// unredacted private research tracks (Zen 8, Satori TTT) from the global
// tracker and canonicalSpeciesCatalog(). Restricted strictly to platform
// SuperAdmins and validated defaultPublicOrg() ("hanzo") organization admins.
func canViewPrivateResearchCatalog(ctx context.Context) bool {
	if isSuperCtx(ctx) {
		return true
	}
	if !principal.ValidatedFrom(ctx) {
		return false
	}
	callerOrg, hasOrg := principal.OrgFrom(ctx)
	return hasOrg && strings.EqualFold(strings.TrimSpace(callerOrg), defaultPublicOrg()) && isOrgAdminCtx(ctx)
}

// isPrivateCanonicalGeneration reports whether a canonical family/generation
// entry represents a private research track hidden from public reads (e.g. Satori TTT).
// Zen 8 is public live_research (opt-in federated evolution on zoo.network),
// while its internal lab writes/evals remain admin-restricted.
func isPrivateCanonicalGeneration(fam FamilyCatalogEntry, gen GenerationRecord) bool {
	return isPrivateVisibility(fam.Visibility) ||
		isPrivateVisibility(gen.Visibility) ||
		strings.EqualFold(strings.TrimSpace(gen.Stage), "private") ||
		strings.EqualFold(strings.TrimSpace(gen.ID), "ttt")
}

// isAdminRestrictedCanonicalGeneration reports whether mutating writes (PUT,
// updates, audits, leases) and private audit reads on a canonical generation
// require SuperAdmin or defaultPublicOrg() organization admin privileges.
func isAdminRestrictedCanonicalGeneration(fam FamilyCatalogEntry, gen GenerationRecord) bool {
	return isPrivateCanonicalGeneration(fam, gen) ||
		strings.EqualFold(strings.TrimSpace(gen.Stage), "live_research") ||
		isZen8Text(gen.ID)
}

// stripPrivateZen8Research removes Zen 8 private research entries from a
// ResearchData snapshot as defense-in-depth when the caller does not hold
// global private research catalog privileges.
func stripPrivateZen8Research(in ResearchData) ResearchData {
	out := ResearchData{
		Org:        in.Org,
		PublicOnly: in.PublicOnly,
	}
	for _, r := range in.Runs {
		if isZen8Text(r.System) || isZen8Text(r.ID) || isZen8Text(r.Study) || isZen8Text(r.Project) || isZen8Text(r.Benchmark) {
			continue
		}
		out.Runs = append(out.Runs, r)
	}
	for _, e := range in.Experiments {
		if isZen8Text(e.Subject) || isZen8Text(e.Task) || isZen8Text(e.ID) || isZen8Text(e.Project) {
			continue
		}
		out.Experiments = append(out.Experiments, e)
	}
	for _, st := range in.Studies {
		if isZen8Text(st.ID) || isZen8Text(st.Project) || isZen8Text(st.Title) {
			continue
		}
		out.Studies = append(out.Studies, st)
	}
	for _, b := range in.Benchmarks {
		if isZen8Text(b.ID) || isZen8Text(b.Project) || isZen8Text(b.Title) {
			continue
		}
		out.Benchmarks = append(out.Benchmarks, b)
	}
	for _, a := range in.Artifacts {
		if isZen8Text(a.Project) || isZen8Text(a.RunID) || isZen8Text(a.ArtifactID) || isZen8Text(a.Ref) {
			continue
		}
		out.Artifacts = append(out.Artifacts, a)
	}
	return out
}

// baseModelPattern matches internal base-model names that must never be leaked
// on public Zoo responses, matching apps/research/served.go.
var baseModelPattern = regexp.MustCompile(`(^|[^a-z])(qwen|kimi|glm|alibaba|moonshot|zhipu|laya)`)

func isRedactedBaseModel(s string) bool {
	return baseModelPattern.MatchString(strings.ToLower(s))
}

var zen8Pattern = regexp.MustCompile(`(?i)(^|[^a-z0-9])(zen[-_/\s]?8|zen8loop|adaptive_zen8)([^a-z0-9]|$)`)

// isZen8Text reports whether s references the private Zen 8 research generation.
func isZen8Text(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	return strings.HasPrefix(low, "zen8") || strings.HasPrefix(low, "zen-8") || strings.HasPrefix(low, "zen/8") || zen8Pattern.MatchString(low)
}

// isPrivateModelID reports whether a model slug belongs to a private research track (Zen 8).
func isPrivateModelID(id string) bool {
	return isZen8Text(id)
}

var (
	privateIPPattern      = regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}|127\.0\.0\.\d{1,3}|100\.(?:6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.\d{1,3}\.\d{1,3})(?::\d{1,5})?\b`)
	internalHostPattern   = regexp.MustCompile(`(?i)\b(?:localhost|[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:local|svc|svc\.cluster\.local|internal|lan|hanzo\.zt))(?::\d{1,5})?\b`)
	secretTokenPattern    = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|hk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|xox[baprs]-[A-Za-z0-9-]{10,}|Bearer\s+[A-Za-z0-9._-]{16,})\b`)
	pemBlockPattern       = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----[\s\S]*?-----END [A-Z0-9 ]+-----`)
	emailPattern          = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`)
	privateLabNodePattern = regexp.MustCompile(`(?i)\b(?:dgx|spark-gb10|halo-node|gpu-lab-\d+|hanzo-runner-\d+|(?:dgx|evo|van|isis|ra)\.(?:local|lan|hanzo\.zt|internal)|(?:dgx|evo|van|isis|ra):/)\b`)
)

// authorizeWrite enforces authenticated write authorization for mutating /v1/zoo
// endpoints (PUT generation state, POST status updates).
// Requires either a platform SuperAdmin (owner == "admin") OR a validated
// authenticated member of the target organization. Fails closed with 403.
func authorizeWrite(ctx context.Context, requestedOrg string) (org string, actor string, err error) {
	isSuper := isSuperCtx(ctx)
	callerOrg, hasOrg := principal.OrgFrom(ctx)
	callerOrg = strings.TrimSpace(callerOrg)
	validated := principal.ValidatedFrom(ctx)

	if !isSuper && (!validated || !hasOrg || callerOrg == "") {
		return "", "", zip.ErrForbidden("write access requires an authenticated organization member or SuperAdmin caller")
	}

	reqOrg := strings.TrimSpace(requestedOrg)
	if !isSuper && reqOrg != "" && !strings.EqualFold(reqOrg, callerOrg) {
		return "", "", zip.ErrForbidden("cannot modify zoo data for another organization")
	}

	switch {
	case reqOrg != "":
		org = reqOrg
	case hasOrg && callerOrg != "":
		org = callerOrg
	default:
		org = defaultPublicOrg()
	}

	if sub, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(sub) != "" {
		actor = strings.TrimSpace(sub)
	} else if u := strings.TrimSpace(zip.CallerOf(ctx).User); u != "" {
		actor = u
	} else if isSuper {
		actor = "admin"
	} else {
		actor = org
	}
	return org, actor, nil
}

// isPrivateVisibility reports whether a record's visibility is restricted to
// authenticated org/SuperAdmin callers.
func isPrivateVisibility(vis string) bool {
	switch strings.ToLower(strings.TrimSpace(vis)) {
	case "private", "org", "internal":
		return true
	default:
		return false
	}
}

// sanitizePublicText removes private LAN IPs, internal hostnames, secrets,
// PEM blocks, email addresses, and internal cluster node names from text
// returned to public callers.
func sanitizePublicText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = pemBlockPattern.ReplaceAllString(s, "[redacted]")
	s = secretTokenPattern.ReplaceAllString(s, "[redacted]")
	s = privateIPPattern.ReplaceAllString(s, "[redacted]")
	s = internalHostPattern.ReplaceAllString(s, "[redacted]")
	s = privateLabNodePattern.ReplaceAllString(s, "[redacted]")
	s = emailPattern.ReplaceAllString(s, "[redacted]")
	if isRedactedBaseModel(s) {
		s = baseModelPattern.ReplaceAllString(s, "$1[redacted]")
	}
	return s
}

// sanitizePublicCreator normalizes scientist / creator identifiers on public
// responses so external engineer names, emails, or internal usernames are never
// leaked publicly while preserving canonical public lab/commons attribution.
func sanitizePublicCreator(raw string, fallback string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return fallback
	}
	low := strings.ToLower(v)
	switch {
	case strings.Contains(low, "hanzo"):
		return "hanzo-research"
	case strings.Contains(low, "zoo"):
		return "zoo-labs"
	case strings.Contains(low, "zen"):
		return "zen-lm"
	case strings.Contains(low, "satori"):
		return "hanzo-research"
	case strings.Contains(low, "ci") || strings.Contains(low, "harness") || strings.Contains(low, "bot") || strings.Contains(low, "fleet"):
		return "hanzo-research"
	default:
		// Never leak personal/external engineer names or emails on public reads.
		return fallback
	}
}

// filterPublicResearch applies defense-in-depth visibility filtering inside
// apps/zoo even if a test or upstream returns mixed records.
func filterPublicResearch(in ResearchData) ResearchData {
	out := ResearchData{
		Org:        in.Org,
		PublicOnly: true,
	}
	pubStudyIDs := map[string]bool{}
	pubBenchIDs := map[string]bool{}
	for _, r := range in.Runs {
		if r.Visibility != "public" {
			continue
		}
		if isRedactedBaseModel(r.System) || isRedactedBaseModel(r.ID) || isRedactedBaseModel(r.Benchmark) ||
			isZen8Text(r.System) || isZen8Text(r.ID) || isZen8Text(r.Study) || isZen8Text(r.Project) {
			continue
		}
		r.By = sanitizePublicCreator(r.By, "hanzo-research")
		r.Notes = sanitizePublicText(r.Notes)
		if len(r.EvidenceRefs) > 0 {
			refs := make([]string, len(r.EvidenceRefs))
			for i, ref := range r.EvidenceRefs {
				refs[i] = sanitizePublicText(ref)
			}
			r.EvidenceRefs = refs
		}
		out.Runs = append(out.Runs, r)
		if r.Study != "" {
			pubStudyIDs[r.Study] = true
		}
		if r.Benchmark != "" {
			pubBenchIDs[r.Benchmark] = true
		}
	}
	for _, e := range in.Experiments {
		if e.Visibility != "public" {
			continue
		}
		if isRedactedBaseModel(e.Subject) || isRedactedBaseModel(e.Task) || isRedactedBaseModel(e.ID) ||
			isZen8Text(e.Subject) || isZen8Text(e.Task) || isZen8Text(e.ID) || isZen8Text(e.Project) {
			continue
		}
		e.Subject = sanitizePublicText(e.Subject)
		e.Task = sanitizePublicText(e.Task)
		out.Experiments = append(out.Experiments, e)
	}
	for _, st := range in.Studies {
		if !pubStudyIDs[st.ID] {
			continue
		}
		if isZen8Text(st.ID) || isZen8Text(st.Project) || isZen8Text(st.Title) {
			continue
		}
		st.Title = sanitizePublicText(st.Title)
		st.Question = sanitizePublicText(st.Question)
		st.Finding = sanitizePublicText(st.Finding)
		out.Studies = append(out.Studies, st)
	}
	for _, b := range in.Benchmarks {
		if !pubBenchIDs[b.ID] {
			continue
		}
		if isZen8Text(b.ID) || isZen8Text(b.Project) || isZen8Text(b.Title) {
			continue
		}
		b.Title = sanitizePublicText(b.Title)
		b.Notes = sanitizePublicText(b.Notes)
		b.Citation = sanitizePublicText(b.Citation)
		out.Benchmarks = append(out.Benchmarks, b)
	}
	for _, a := range in.Artifacts {
		if a.Visibility != "public" {
			continue
		}
		if isZen8Text(a.Project) || isZen8Text(a.RunID) || isZen8Text(a.ArtifactID) || isZen8Text(a.Ref) {
			continue
		}
		a.Ref = sanitizePublicText(a.Ref)
		out.Artifacts = append(out.Artifacts, a)
	}
	return out
}
