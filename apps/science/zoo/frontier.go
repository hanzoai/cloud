package zoo

// frontier.go — Zen 1..8 Frontier LLM Model Zoo certification invariants,
// strict Zen 8 public redaction, spec.Open declarations, HTML negotiation for
// GET /v1/zoo, and typed handlers for /v1/zoo, /v1/zoo/generations*,
// POST /v1/zoo/models/:id/{status,gates}, and POST /v1/zoo/updates.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

func init() {
	// Declare all public read-only /v1/zoo endpoints open in OpenAPI/SDK specs.
	// Authenticated mutation endpoints (PUT/POST) remain Bearer-required.
	for _, p := range []string{
		"/v1/zoo",
		"/v1/zoo/dashboard",
		"/v1/zoo/health",
		"/v1/zoo/overview",
		"/v1/zoo/families",
		"/v1/zoo/families/:family",
		"/v1/zoo/families/:family/generations/:gen",
		"/v1/zoo/release-index",
		"/v1/zoo/generations",
		"/v1/zoo/generations/:gen",
		"/v1/zoo/models",
		"/v1/zoo/models/:id",
		"/v1/zoo/models/:id/lineage",
		"/v1/zoo/models/:id/artifacts",
		"/v1/zoo/specimens/:id",
		"/v1/zoo/specimens/:id/ancestors",
		"/v1/zoo/specimens/:id/descendants",
		"/v1/zoo/hypotheses",
		"/v1/zoo/experiments",
		"/v1/zoo/runs",
		"/v1/zoo/evaluations",
		"/v1/zoo/benchmarks",
		"/v1/zoo/datasets",
		"/v1/zoo/memory-banks",
		"/v1/zoo/memory-banks/:id",
		"/v1/zoo/papers",
		"/v1/zoo/claims",
		"/v1/zoo/replications",
		"/v1/zoo/optimizations",
		"/v1/zoo/releases",
		"/v1/zoo/receipts",
		"/v1/zoo/updates",
		"/v1/zoo/stream",
		"/v1/zoo/network",
		"/v1/zoo/commons",
		"/v1/zoo/commons/:id",
		"/v1/zoo/federated",
		"/v1/zoo/contributions",
		"/v1/zoo/challenges",
		"/v1/zoo/verifications",
		"/v1/zoo/rewards",
		"/v1/zoo/chain",
	} {
		spec.Open(p, http.MethodGet)
	}
}

// ── Browser HTML Negotiation on GET /v1/zoo ──────────────────────────────────

func wantsDashboardHTML(c *zip.Ctx) bool {
	if c.Method() != http.MethodGet {
		return false
	}
	if strings.TrimSuffix(c.Path(), "/") != "/v1/zoo" {
		return false
	}
	accept := strings.ToLower(c.Header("Accept"))
	return strings.Contains(accept, "text/html") && !strings.Contains(accept, "application/json")
}

func (o ops) zooRootHTMLMiddleware(c *zip.Ctx) error {
	if wantsDashboardHTML(c) {
		return o.dashboard(c)
	}
	return c.Continue()
}

// ── Certification & Redaction Engine ─────────────────────────────────────────

func normalizeSHA256Hex(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "sha256:")
	if len(s) != 64 {
		return "", false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", false
		}
	}
	return s, true
}

func recomputeFormatCertification(f *ZooModelFormat) {
	byGate := map[string]ZooGateResult{}
	for _, g := range f.Gates {
		key := strings.ToUpper(strings.TrimSpace(g.Gate))
		if key != "" {
			g.Gate = key
			byGate[key] = g
		}
	}
	rawFormatSHA := strings.TrimSpace(f.CheckpointSHA256)
	formatSHA, hasValidFormatSHA := normalizeSHA256Hex(rawFormatSHA)
	formatRev := strings.TrimSpace(f.ArtifactRevision)

	norm := make([]ZooGateResult, 0, len(CanonicalOneGates))
	passed := 0
	boundPassed := 0
	for _, gs := range CanonicalOneGates {
		g, ok := byGate[gs.ID]
		if !ok {
			g = ZooGateResult{Gate: gs.ID, Name: gs.Name, Description: gs.Description, Status: "pending"}
		} else {
			if g.Name == "" {
				g.Name = gs.Name
			}
			if g.Description == "" {
				g.Description = gs.Description
			}
			g.Status = normalizeGateStatus(g.Status)
		}
		if g.Status == "pass" {
			// Finding 17 / strict artifact binding:
			//   - When format pins a CheckpointSHA256, it MUST be a valid 64-hex
			//     digest and every passing gate MUST explicitly carry a matching
			//     64-hex MeasuredSHA256 (empty or mismatched => stale).
			//   - When format pins an ArtifactRevision, every passing gate MUST
			//     explicitly carry a matching ArtifactRevision (empty or mismatched => stale).
			//   - Certification requires a valid 64-hex CheckpointSHA256 explicitly
			//     matched on all 12 gates (empty SHAs never certify).
			shaMismatch := false
			mSHA, okM := normalizeSHA256Hex(g.MeasuredSHA256)
			if rawFormatSHA != "" {
				shaMismatch = !hasValidFormatSHA || !okM || mSHA != formatSHA
			}
			revMismatch := false
			if formatRev != "" {
				gRev := strings.TrimSpace(g.ArtifactRevision)
				revMismatch = gRev == "" || !strings.EqualFold(formatRev, gRev)
			}
			if shaMismatch || revMismatch {
				g.Status = "stale"
			} else {
				passed++
				if hasValidFormatSHA && okM && mSHA == formatSHA {
					boundPassed++
				}
			}
		}
		norm = append(norm, g)
	}
	f.Gates = norm
	f.GatesPassed = passed
	f.GatesTotal = len(CanonicalOneGates)
	f.Certified = hasValidFormatSHA && boundPassed == len(CanonicalOneGates)
}

func normalizeGateStatus(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "pass", "passed", "ok":
		return "pass"
	case "fail", "failed":
		return "fail"
	case "running", "in_progress":
		return "running"
	case "blocked":
		return "blocked"
	case "stale":
		return "stale"
	default:
		return "pending"
	}
}

// recomputeModelCertification strictly enforces the dual-format 12/12 invariant:
// core models (PairedRequired=true) are ONLY certified when at least one BF16
// master format AND at least one quantized serving format AND every
// RequiredForCert format all pass 12/12 one-gate checks.
func recomputeModelCertification(m *ZooModelRecord) {
	summary := ZooGatesSummary{
		MasterTotal:  len(CanonicalOneGates),
		QuantTotal:   len(CanonicalOneGates),
		FormatsTotal: len(m.Formats),
	}
	hasMasterCert := false
	hasQuantCert := false
	allRequiredCert := len(m.Formats) > 0
	reqCount := 0

	for i := range m.Formats {
		recomputeFormatCertification(&m.Formats[i])
		f := m.Formats[i]
		if f.Certified {
			summary.FormatsCertified++
		}
		switch f.Role {
		case "master":
			if f.GatesPassed > summary.MasterPassed {
				summary.MasterPassed = f.GatesPassed
			}
			if f.Certified {
				hasMasterCert = true
			}
		case "quantized":
			if f.GatesPassed > summary.QuantPassed {
				summary.QuantPassed = f.GatesPassed
			}
			if f.Certified {
				hasQuantCert = true
			}
		default:
			if f.GatesPassed > summary.MasterPassed {
				summary.MasterPassed = f.GatesPassed
			}
		}
		if f.RequiredForCert {
			reqCount++
			if !f.Certified {
				allRequiredCert = false
			}
		}
	}

	allPaired := false
	if m.PairedRequired {
		allPaired = hasMasterCert && hasQuantCert && allRequiredCert && reqCount >= 2
	} else {
		allPaired = allRequiredCert && (reqCount > 0 || summary.FormatsCertified > 0)
	}
	// Publication policy: private research models (e.g. Zen 8) and models on
	// hold cannot be derived as publicly certified releases.
	pubPolicyOK := !isPrivateRecord(*m) && !strings.EqualFold(strings.TrimSpace(m.Status), "hold")
	m.Certified = allPaired && pubPolicyOK
	summary.PairedCertified = m.Certified
	m.GatesSummary = &summary
}

func isPrivateRecord(m ZooModelRecord) bool {
	return strings.EqualFold(m.Visibility, "private") || strings.EqualFold(m.FamilySlug, "zen8") || isPrivateModelID(m.ID)
}

func publicRedactedAvailability(id, slug string) string {
	if isZen8Text(id) || strings.EqualFold(strings.TrimSpace(slug), "zen8") {
		return Zen8PublicAvailability
	}
	return "Private research"
}

func publicRedactedGenesisRelease(id, slug string) (license string, hfRepos []string) {
	if isZen8Text(id) || strings.EqualFold(strings.TrimSpace(slug), "zen8") {
		return Zen8PublicLicense, slices.Clone(zen8GenesisPublicHFRepos)
	}
	return "", nil
}

// normalizeZen8Record reconciles legacy persisted SQL rows for zen8-adaptive-moe
// so stale "weights private" phrasing is eliminated while preserving internal
// R&D separation and all allowlisted Zen 8 Genesis Apache-2.0 HF links.
func normalizeZen8Record(m *ZooModelRecord) {
	if m == nil || !(strings.EqualFold(m.ID, "zen8-adaptive-moe") || strings.EqualFold(m.FamilySlug, "zen8")) {
		return
	}
	lowAvail := strings.ToLower(strings.TrimSpace(m.Availability))
	if lowAvail == "" || lowAvail == "private research" || strings.Contains(lowAvail, "weights private") {
		m.Availability = Zen8PublicAvailability
	}
	if strings.EqualFold(strings.TrimSpace(m.License), "private research") || strings.TrimSpace(m.License) == "" {
		m.License = "Apache-2.0 (Zen 8 Genesis public weights); internal R&D private"
	}
	for _, repo := range zen8GenesisPublicHFRepos {
		if !slices.Contains(m.HFRepos, repo) {
			m.HFRepos = append(m.HFRepos, repo)
		}
	}
	if strings.Contains(strings.ToLower(m.Publication.PublishedSummary), "weights remain private") {
		m.Publication.PublishedSummary = "Zen 8 Genesis open weights are live public under Apache-2.0 on Hugging Face: zenlm/zen8 (106 GiB BF16) and zenlm/zen8-mlx-4bit (29 GiB MLX 4-bit). Internal adaptive continual-learning R&D (HMEM, PLE, Zen8Loop TTT under HIP-0311 track separation), internal eval runs, and unreleased research checkpoints remain strictly private."
	}
	for i := range m.Publication.PublishedClaims {
		c := &m.Publication.PublishedClaims[i]
		lowMeth := strings.ToLower(c.Methodology)
		if strings.Contains(lowMeth, "weights remain private") || strings.Contains(lowMeth, "weights private") {
			c.Methodology = "Zen 8 Genesis weights (zenlm/zen8 BF16, zenlm/zen8-mlx-4bit MLX 4-bit) are public Apache-2.0; dual-format 12/12 certification requires independent BF16 + quantized clearance, and unreleased internal R&D checkpoints/evals remain private"
		}
	}
}

// toPublicSafeZooModel projects a ZooModelRecord into the unified ZooModel
// wire shape, enforcing the strict Public vs Internal Firewall across ALL
// models (zen1..zen8 and specialists):
//   - Public reads NEVER leak Blockers, Owner, ETA, ActiveJobID, Notes, or
//     unpublished / WIP / failing per-gate scores.
//   - Public reads of Zen 8 / private records expose ONLY {id, name,
//     status: "private_research", availability} plus allowlisted public
//     Zen 8 Genesis Apache-2.0 Hugging Face release pointers (license, hf_repos)
//     with zero internal hostnames, LAN IPs, private metrics, claims, or formats.
//   - Authenticated internal reads return complete workspace state + publication state.
func toPublicSafeZooModel(m ZooModelRecord, publicOnly bool) ZooModel {
	if publicOnly {
		if isPrivateRecord(m) {
			lic, repos := publicRedactedGenesisRelease(m.ID, m.FamilySlug)
			return ZooModel{
				ID:           m.ID,
				Name:         m.Name,
				Status:       "private_research",
				Availability: publicRedactedAvailability(m.ID, m.FamilySlug),
				License:      lic,
				HFRepos:      repos,
				redacted:     true,
			}
		}
		pubSummary := sanitizePublicText(m.Publication.PublishedSummary)
		pubClaims := sanitizePublicClaims(m.Publication.PublishedClaims)
		fmts, gs := certifiedPublicFormats(m)
		pubGateReceipts := m.Certified && m.Publication.PublishGateReceipts && len(fmts) > 0
		pubStatus := m.Status
		if pubStatus == "blocked" || pubStatus == "qat_recovery" {
			pubStatus = "in_qualification"
		}
		return ZooModel{
			ID: m.ID, Name: m.Name, Family: m.Family, FamilySlug: m.FamilySlug, Generation: m.Generation,
			Tier: m.Tier, Visibility: m.Visibility, Availability: m.Availability,
			Architecture: m.Architecture, Foundation: m.Foundation, ContextLength: m.ContextLength,
			ThinkingMode: m.ThinkingMode, LoopingMode: m.LoopingMode, Capabilities: slices.Clone(m.Capabilities),
			HardwareClass: m.HardwareClass, SharedWeights: m.SharedWeights, SharedWeightsBase: m.SharedWeightsBase,
			PairedRequired: m.PairedRequired, Certified: m.Certified, GatesSummary: gs, Formats: fmts,
			HFRepos: slices.Clone(m.HFRepos), PublishedSummary: pubSummary, PublishedClaims: pubClaims,
			PublishGateReceipts: pubGateReceipts, UpdatedAt: m.UpdatedAt,
			Status: pubStatus, License: m.License,
			Benchmarks: map[string]BenchmarkScore{}, RecentRuns: []RunRef{},
		}
	}

	fmts := make([]ZooModelFormat, len(m.Formats))
	for i, f := range m.Formats {
		fc := f
		fc.Gates = slices.Clone(f.Gates)
		fmts[i] = fc
	}
	var gs *ZooGatesSummary
	if m.GatesSummary != nil {
		cp := *m.GatesSummary
		gs = &cp
	}
	pubCopy := PublicationState{
		PublishedSummary:    m.Publication.PublishedSummary,
		PublishedClaims:     slices.Clone(m.Publication.PublishedClaims),
		PublishGateReceipts: m.Publication.PublishGateReceipts,
		UpdatedAt:           m.Publication.UpdatedAt,
	}
	return ZooModel{
		ID: m.ID, Name: m.Name, Family: m.Family, FamilySlug: m.FamilySlug, Generation: m.Generation,
		Tier: m.Tier, Visibility: m.Visibility, Availability: m.Availability,
		Architecture: m.Architecture, Foundation: m.Foundation, ContextLength: m.ContextLength,
		ThinkingMode: m.ThinkingMode, LoopingMode: m.LoopingMode, Capabilities: slices.Clone(m.Capabilities),
		HardwareClass: m.HardwareClass, SharedWeights: m.SharedWeights, SharedWeightsBase: m.SharedWeightsBase,
		PairedRequired: m.PairedRequired, Certified: m.Certified, GatesSummary: gs, Formats: fmts,
		HFRepos: slices.Clone(m.HFRepos), Blockers: slices.Clone(m.Blockers), Owner: m.Owner, ETA: m.ETA,
		ActiveJobID: m.ActiveJobID, Notes: m.Notes,
		PublishedSummary: pubCopy.PublishedSummary, PublishedClaims: slices.Clone(pubCopy.PublishedClaims),
		PublishGateReceipts: pubCopy.PublishGateReceipts, Publication: &pubCopy,
		UpdatedAt: m.UpdatedAt, Status: m.Status, License: m.License,
		Benchmarks: map[string]BenchmarkScore{}, RecentRuns: []RunRef{},
	}
}

// enrichObservedModels merges frontier 12-gate tracking metadata onto existing
// /v1/zoo/models entries while strictly preserving Global AI Species family
// classification and public Zen 8 exclusion enforced by families_test.go.
func enrichObservedModels(observed []ZooModel, tracked []ZooModelRecord, publicOnly, hidePrivateResearch bool) []ZooModel {
	trackedByID := map[string]ZooModelRecord{}
	for _, rec := range tracked {
		trackedByID[strings.ToLower(rec.ID)] = rec
	}

	seen := map[string]bool{}
	out := make([]ZooModel, 0, len(observed)+len(tracked))
	for _, m := range observed {
		key := strings.ToLower(strings.TrimSpace(m.ID))
		seen[key] = true
		if rec, ok := trackedByID[key]; ok {
			recPublicOnly := publicOnly || (hidePrivateResearch && isPrivateRecord(rec))
			zm := toPublicSafeZooModel(rec, recPublicOnly)
			// Keep the canonical Global AI Species family classification on observed rows
			// (e.g. zen-scribe -> Agents, zen-voice-mini -> Jin, zen-world -> Sekai).
			m.FamilySlug = zm.FamilySlug
			m.Generation = zm.Generation
			m.Foundation = zm.Foundation
			m.Visibility = zm.Visibility
			m.Availability = zm.Availability
			m.ThinkingMode = zm.ThinkingMode
			m.LoopingMode = zm.LoopingMode
			m.Capabilities = zm.Capabilities
			m.HardwareClass = zm.HardwareClass
			m.SharedWeights = zm.SharedWeights
			m.SharedWeightsBase = zm.SharedWeightsBase
			m.PairedRequired = zm.PairedRequired
			m.Certified = zm.Certified
			m.GatesSummary = zm.GatesSummary
			m.Formats = zm.Formats
			m.HFRepos = zm.HFRepos
			m.Blockers = zm.Blockers
			m.Owner = zm.Owner
			m.ETA = zm.ETA
			m.ActiveJobID = zm.ActiveJobID
			m.Notes = zm.Notes
			m.PublishedSummary = zm.PublishedSummary
			m.PublishedClaims = zm.PublishedClaims
			m.PublishGateReceipts = zm.PublishGateReceipts
			m.Publication = zm.Publication
			m.UpdatedAt = zm.UpdatedAt
			if rec.Status == "hold" {
				m.Status = "hold"
			}
		}
		if publicOnly {
			m.Blockers = nil
			m.Owner = ""
			m.ETA = ""
			m.ActiveJobID = ""
			m.Notes = ""
			m.Publication = nil
		}
		out = append(out, m)
	}

	// Append any canonical Zen 1..7 core / specialist SKUs not already in observed,
	// excluding private Zen 8 on public /v1/zoo/models (Zen 8 public metadata is
	// exposed via /v1/zoo, /v1/zoo/generations, /v1/zoo/generations/zen8, and
	// /v1/zoo/models/zen8-adaptive-moe).
	for _, rec := range tracked {
		key := strings.ToLower(rec.ID)
		if seen[key] {
			continue
		}
		if (publicOnly || hidePrivateResearch) && isPrivateRecord(rec) {
			continue
		}
		zm := toPublicSafeZooModel(rec, publicOnly)
		// Align specialist family display name with Global AI Species buckets where applicable
		// while preserving exact FamilySlug for /v1/zoo/generations/:gen filtering.
		if rec.Tier == "specialist" {
			zm.Family = classifyModelFamily(rec.ID, "", "")
		}
		out = append(out, zm)
	}
	return out
}

func summarizeGenerations(records []ZooModelRecord, publicOnly, hidePrivateResearch bool) (core []ZooGenerationSummary, specialists []ZooGenerationSummary) {
	bySlug := map[string][]ZooModelRecord{}
	for _, r := range records {
		bySlug[r.FamilySlug] = append(bySlug[r.FamilySlug], r)
	}
	for _, meta := range canonicalGenOrder {
		recs := bySlug[meta.Slug]
		sum := ZooGenerationSummary{
			ID: meta.Slug, Name: meta.Name, Kind: meta.Kind, Generation: meta.Generation,
			Visibility: meta.Visibility, Availability: meta.Availability, Description: meta.Description,
			ModelsTotal: len(recs),
		}
		if (publicOnly || hidePrivateResearch) && meta.Visibility == "private" {
			sum = ZooGenerationSummary{
				ID:           meta.Slug,
				Name:         meta.Name,
				Status:       "private_research",
				Availability: publicRedactedAvailability(meta.Slug, meta.Slug),
				redacted:     true,
			}
			if meta.Kind == "core" {
				core = append(core, sum)
			} else {
				specialists = append(specialists, sum)
			}
			continue
		}
		blockerSet := map[string]bool{}
		statusSet := map[string]int{}
		latestETA := ""
		for _, r := range recs {
			if r.Certified {
				sum.ModelsCertified++
			}
			statusSet[r.Status]++
			if !publicOnly {
				for _, f := range r.Formats {
					sum.FormatsTotal++
					if f.Certified {
						sum.FormatsPassed++
					}
					sum.GatesPassed += f.GatesPassed
					sum.GatesTotal += f.GatesTotal
				}
				for _, b := range r.Blockers {
					if bt := strings.TrimSpace(b); bt != "" {
						blockerSet[bt] = true
					}
				}
				if r.ETA != "" && (latestETA == "" || r.ETA > latestETA) {
					latestETA = r.ETA
				}
			} else if r.Certified && r.Publication.PublishGateReceipts {
				fmts, _ := certifiedPublicFormats(r)
				for _, f := range fmts {
					sum.FormatsTotal++
					sum.FormatsPassed++
					sum.GatesPassed += f.GatesPassed
					sum.GatesTotal += f.GatesTotal
				}
			}
		}
		if !publicOnly {
			sum.OpenBlockers = len(blockerSet)
			sum.Blockers = sortedKeys(blockerSet)
			sum.ETA = latestETA
		}
		switch {
		case meta.Visibility == "private":
			sum.Status = "private_research"
		case sum.ModelsTotal > 0 && sum.ModelsCertified == sum.ModelsTotal:
			sum.Status = "certified"
		case !publicOnly && statusSet["blocked"] > 0:
			sum.Status = "blocked"
		case statusSet["in_gate"] > 0:
			sum.Status = "in_gate"
		case !publicOnly && statusSet["qat_recovery"] > 0:
			sum.Status = "qat_recovery"
		case publicOnly && (statusSet["blocked"] > 0 || statusSet["qat_recovery"] > 0):
			sum.Status = "in_qualification"
		case statusSet["staging_gate"] > 0:
			sum.Status = "staging_gate"
		case statusSet["pending_weights"] > 0:
			sum.Status = "pending_weights"
		default:
			sum.Status = "available"
		}
		if meta.Kind == "core" {
			core = append(core, sum)
		} else {
			specialists = append(specialists, sum)
		}
	}
	return core, specialists
}

func buildProvenance(m ZooModelRecord, publicOnly bool) *ZooModelProvenance {
	if publicOnly && isPrivateRecord(m) {
		return nil
	}
	policy := "Specialist artifact verification via one-gate"
	if m.PairedRequired {
		policy = "Dual-format 12/12 one-gate certification required on both BF16 master and quantized serving formats"
	}
	return &ZooModelProvenance{
		Foundation:     m.Foundation,
		License:        m.License,
		HFRepos:        slices.Clone(m.HFRepos),
		GatePolicy:     policy,
		HardwareClass:  m.HardwareClass,
		SharedWeights:  m.SharedWeights,
		SharedBaseSlug: m.SharedWeightsBase,
	}
}

func requireFrontierWriter(ctx context.Context) (actor string, org string, err error) {
	if !principal.ValidatedFrom(ctx) && !principal.SuperFrom(ctx) {
		return "", "", zip.ErrUnauthorized("authentication required to modify Model Zoo records")
	}
	pubOrg := defaultPublicOrg()
	isSuper := principal.SuperFrom(ctx)
	callerOrg, hasOrg := principal.OrgFrom(ctx)
	callerOrg = strings.TrimSpace(callerOrg)
	who := cloud.Who(ctx)
	if !isSuper && (!hasOrg || !strings.EqualFold(callerOrg, pubOrg) || !who.OrgAdmin) {
		return "", "", zip.ErrForbidden("SuperAdmin or " + pubOrg + " organization admin required to modify global Model Zoo records")
	}
	if subj, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(subj) != "" {
		actor = strings.TrimSpace(subj)
	} else if u := strings.TrimSpace(who.User); u != "" {
		actor = u
	} else if isSuper {
		actor = "admin"
	} else {
		actor = "operator"
	}
	return actor, pubOrg, nil
}

// ── Typed /v1/zoo Frontier Handlers ──────────────────────────────────────────

// home returns the full Frontier LLM Model Zoo overview summary (KPIs, all 8
// generations zen1..zen8, specialist family counts, recent updates, and
// hardware classes). Browsers sending Accept: text/html receive the dashboard.
func (o ops) home(ctx context.Context, in *ScopeIn) (*ZooHomeOut, error) {
	if in == nil {
		in = &ScopeIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	globalPublicOnly := !allowGlobal
	records, err := o.s.State.tracker.listModels(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "zoo tracker unavailable: %v", err)
	}
	coreGens, specFams := summarizeGenerations(records, globalPublicOnly, !allowPrivResearch)
	updates, err := o.s.State.tracker.listUpdatesScoped(ctx, "", "", allowGlobal, allowPrivResearch, 25)
	if err != nil {
		updates = []ZooUpdateEntry{}
	}
	res, _ := o.loadResearch(ctx, org, allowPrivate)
	overrides, _ := o.s.State.store.listOverrides(ctx, org)
	observed := buildZooModelsScoped(o.loadCatalog(ctx), res, overrides, !allowPrivate, !allowPrivResearch)

	kpis := ZooKPIs{
		CoreGenerations:    len(coreGens),
		SpecialistFamilies: len(specFams),
		GlobalSpeciesTotal: len(canonicalSpeciesCatalog()),
		RecentUpdatesCount: len(updates),
	}
	hwSet := map[string]bool{}
	seededIDs := map[string]bool{}
	for _, r := range records {
		seededIDs[strings.ToLower(r.ID)] = true
		hideRec := !allowPrivResearch && isPrivateRecord(r)
		if r.Tier == "core" {
			kpis.CoreModelsTotal++
			if r.Certified && !hideRec {
				kpis.DualFormatCertified++
			}
		} else {
			kpis.SpecialistModelsTotal++
		}
		if allowGlobal && !hideRec {
			kpis.OpenBlockers += len(r.Blockers)
			if strings.TrimSpace(r.ActiveJobID) != "" {
				kpis.ActiveJobs++
			}
		}
		if !hideRec && strings.TrimSpace(r.HardwareClass) != "" {
			hwSet[r.HardwareClass] = true
		}
	}
	for _, obs := range observed {
		if !seededIDs[strings.ToLower(obs.ID)] {
			kpis.ObservedScienceModels++
		}
	}
	hwList := sortedKeys(hwSet)
	if len(hwList) == 0 {
		hwList = []string{HWClassGB10, HWClassM4Max, HWClass8060S, HWClassM1Max}
	}
	return &ZooHomeOut{
		Visibility:    visibilityLabel(allowGlobal),
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		DashboardURL:  "/v1/zoo/dashboard",
		Realtime:      realtimeInfo(org),
		GatePolicy:    "one-gate 12/12 dual-format certification (BF16 master + quantized serving format)",
		GateSpecs:     CanonicalOneGates,
		KPIs:          kpis,
		Generations:   coreGens,
		Specialists:   specFams,
		RecentUpdates: updates,
		GPU: ZooGPUSummary{
			Status:       "live",
			ActiveJobs:   kpis.ActiveJobs,
			QueuedJobs:   0,
			HardwareSets: hwList,
		},
	}, nil
}

// listFrontierGenerations returns all 8 core generations (zen1..zen8) and all 6
// permanent specialist families with aggregate gate, format, and release progress.
func (o ops) listFrontierGenerations(ctx context.Context, in *ScopeIn) (*ZooGenerationsOut, error) {
	if in == nil {
		in = &ScopeIn{}
	}
	_, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	records, err := o.s.State.tracker.listModels(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "zoo tracker unavailable: %v", err)
	}
	coreGens, specFams := summarizeGenerations(records, !allowGlobal, !allowPrivResearch)
	return &ZooGenerationsOut{
		Visibility:  visibilityLabel(allowGlobal),
		Core:        coreGens,
		Specialists: specFams,
		Total:       len(coreGens) + len(specFams),
	}, nil
}

// getFrontierGeneration returns full generation or specialist family detail
// including every model, paired format 12/12 gate breakdown (G1..G12), blockers,
// ETA, and updates (strictly redacting Zen 8 internals on public reads).
func (o ops) getFrontierGeneration(ctx context.Context, in *ZooGenerationDetailIn) (*ZooGenerationDetailOut, error) {
	if in == nil || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("generation slug is required")
	}
	_, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	globalPublicOnly := !allowGlobal
	want := strings.ToLower(strings.TrimSpace(in.Gen))
	if decoded, derr := url.PathUnescape(want); derr == nil && decoded != "" {
		want = strings.ToLower(strings.TrimSpace(decoded))
	}
	records, err := o.s.State.tracker.listModels(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "zoo tracker unavailable: %v", err)
	}
	coreGens, specFams := summarizeGenerations(records, globalPublicOnly, !allowPrivResearch)
	all := append(coreGens, specFams...)
	var matched *ZooGenerationSummary
	for i := range all {
		if strings.EqualFold(all[i].ID, want) || strings.EqualFold(all[i].Name, want) {
			cp := all[i]
			matched = &cp
			break
		}
	}
	if matched == nil {
		return nil, zip.ErrNotFound("generation not found")
	}
	models := make([]ZooModel, 0)
	for _, r := range records {
		if strings.EqualFold(r.FamilySlug, matched.ID) || strings.EqualFold(r.Family, matched.Name) {
			recPublicOnly := globalPublicOnly || (!allowPrivResearch && isPrivateRecord(r))
			models = append(models, toPublicSafeZooModel(r, recPublicOnly))
		}
	}
	var updates []ZooUpdateEntry
	if !matched.redacted {
		updates, _ = o.s.State.tracker.listUpdatesScoped(ctx, matched.ID, "", allowGlobal, allowPrivResearch, 30)
	}
	visPrivate := allowGlobal && !matched.redacted
	return &ZooGenerationDetailOut{
		Visibility: visibilityLabel(visPrivate),
		Generation: *matched,
		Models:     models,
		Updates:    updates,
	}, nil
}

// updateModelStatus updates a model's release status, owner, ETA, blockers,
// active GPU job ID, or notes, appends an audit entry, and publishes a live
// model_updated event via /v1/zap and /v1/ws.
func (o ops) updateModelStatus(ctx context.Context, in *ZooStatusUpdateIn) (*ModelDetailOut, error) {
	actor, org, err := requireFrontierWriter(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("model slug is required")
	}
	if in.Certified != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"certified cannot be set directly; certification is derived from required paired G1-G12 gates, matching artifact revision, and publication policy")
	}
	slug := strings.ToLower(strings.TrimSpace(in.ID))
	if decoded, derr := url.PathUnescape(slug); derr == nil && decoded != "" {
		slug = strings.ToLower(strings.TrimSpace(decoded))
	}
	rec, ok, err := o.s.State.tracker.getModel(ctx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load model: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("model not found in Zoo catalog")
	}

	recomputeModelCertification(&rec)
	var changes []string
	if st := strings.TrimSpace(in.Status); st != "" {
		if strings.EqualFold(st, "certified") && !rec.Certified {
			return nil, zip.Errorf(http.StatusUnprocessableEntity,
				"cannot set status=certified directly; model %q has not derived paired G1-G12 certification", rec.ID)
		}
		rec.Status = st
		changes = append(changes, "status="+st)
	}
	if ow := strings.TrimSpace(in.Owner); ow != "" {
		rec.Owner = ow
		changes = append(changes, "owner="+ow)
	}
	if eta := strings.TrimSpace(in.ETA); eta != "" {
		rec.ETA = eta
		changes = append(changes, "eta="+eta)
	}
	if hw := strings.TrimSpace(in.HardwareClass); hw != "" {
		rec.HardwareClass = hw
		changes = append(changes, "hardware="+hw)
	}
	if in.ActiveJobID != nil {
		rec.ActiveJobID = strings.TrimSpace(*in.ActiveJobID)
		changes = append(changes, "job="+rec.ActiveJobID)
	}
	if in.Blockers != nil {
		clean := make([]string, 0, len(*in.Blockers))
		for _, b := range *in.Blockers {
			if bt := strings.TrimSpace(b); bt != "" {
				if !isPrivateRecord(rec) {
					bt = sanitizePublicText(bt)
				}
				clean = append(clean, bt)
			}
		}
		rec.Blockers = clean
		changes = append(changes, fmt.Sprintf("blockers=%d", len(clean)))
	}
	if in.Notes != nil {
		note := strings.TrimSpace(*in.Notes)
		if !isPrivateRecord(rec) {
			note = sanitizePublicText(note)
		}
		rec.Notes = note
		changes = append(changes, "notes updated")
	}
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	recomputeModelCertification(&rec)

	if err := o.s.State.tracker.saveModel(ctx, rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save model: %v", err)
	}

	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		if len(changes) > 0 {
			summary = "Updated " + rec.Name + ": " + strings.Join(changes, ", ")
		} else {
			summary = "Status refreshed for " + rec.Name
		}
	}
	// Internal operational status updates stay strictly inside the internal workspace feed.
	upd, _ := o.s.State.tracker.appendUpdate(ctx, ZooUpdateEntry{
		Family: rec.FamilySlug, ModelSlug: rec.ID, Kind: "status",
		Title: rec.Name + " status updated", Message: summary, Actor: actor, Visibility: "private",
	})

	o.publishFrontierEvent("model_updated", org, rec.FamilySlug, rec.ID, "private", map[string]any{
		"model":  toPublicSafeZooModel(rec, false),
		"update": upd,
	})

	updates, _ := o.s.State.tracker.listUpdates(ctx, "", rec.ID, true, 30)
	return &ModelDetailOut{
		Visibility: "private_included",
		Model:      toPublicSafeZooModel(rec, false),
		Provenance: buildProvenance(rec, false),
		Updates:    updates,
	}, nil
}

// updateModelGates upserts one or more one-gate (G1..G12) results for a model
// format, recomputes GatesPassed and strict dual-format Certified status,
// persists the receipt, appends an update, and publishes a gate_updated SSE event.
func (o ops) updateModelGates(ctx context.Context, in *ZooGateUpdateIn) (*ModelDetailOut, error) {
	actor, org, err := requireFrontierWriter(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("model slug is required")
	}
	if in.Certified != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"certified cannot be set directly; certification is derived from required paired G1-G12 gates, matching artifact revision, and publication policy")
	}
	fmtCode := strings.ToLower(strings.TrimSpace(in.Format))
	if fmtCode == "" {
		return nil, zip.ErrBadRequest("format is required (e.g. bf16, nvfp4, mlx-4bit, gguf-ptq1_0)")
	}
	if len(in.Gates) == 0 {
		return nil, zip.ErrBadRequest("at least one gate result (G1..G12) is required")
	}
	for _, p := range in.Gates {
		if p.Certified != nil {
			return nil, zip.Errorf(http.StatusUnprocessableEntity,
				"certified cannot be set directly on gate patches; certification is derived from G1-G12 results")
		}
	}
	slug := strings.ToLower(strings.TrimSpace(in.ID))
	if decoded, derr := url.PathUnescape(slug); derr == nil && decoded != "" {
		slug = strings.ToLower(strings.TrimSpace(decoded))
	}
	rec, ok, err := o.s.State.tracker.getModel(ctx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load model: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("model not found in Zoo catalog")
	}

	now := time.Now().UTC().Format(time.RFC3339)
	idx := -1
	for i := range rec.Formats {
		if strings.EqualFold(rec.Formats[i].Format, fmtCode) {
			idx = i
			break
		}
	}
	if idx < 0 {
		role := strings.ToLower(strings.TrimSpace(in.Role))
		if role == "" {
			if fmtCode == "bf16" {
				role = "master"
			} else if rec.Tier == "specialist" {
				role = "specialist"
			} else {
				role = "quantized"
			}
		}
		label := strings.TrimSpace(in.Label)
		if label == "" {
			label = strings.ToUpper(fmtCode)
		}
		rec.Formats = append(rec.Formats, ZooModelFormat{
			Format: fmtCode, Label: label, Role: role,
			RequiredForCert: role == "master" || role == "quantized",
			GateBinary:      "one-gate", Gates: makeGates(nil, nil), UpdatedAt: now,
		})
		idx = len(rec.Formats) - 1
	}

	f := &rec.Formats[idx]
	if gb := strings.TrimSpace(in.GateBinary); gb != "" {
		f.GateBinary = gb
	}
	prevSHA := strings.TrimSpace(f.CheckpointSHA256)
	prevRev := strings.TrimSpace(f.ArtifactRevision)
	if sha := strings.TrimSpace(in.CheckpointSHA256); sha != "" {
		f.CheckpointSHA256 = sha
	}
	if rev := strings.TrimSpace(in.ArtifactRevision); rev != "" {
		f.ArtifactRevision = rev
	}
	if hw := strings.TrimSpace(in.HardwareClass); hw != "" {
		f.HardwareClass = hw
	}
	if repo := strings.TrimSpace(in.HFRepo); repo != "" {
		f.HFRepo = repo
		if !slices.Contains(rec.HFRepos, repo) {
			rec.HFRepos = append(rec.HFRepos, repo)
		}
	}

	// If an already-pinned artifact SHA or revision changed to a different value,
	// previously passed gates from the old artifact are stale until re-verified.
	shaChanged := prevSHA != "" && f.CheckpointSHA256 != "" && !strings.EqualFold(prevSHA, f.CheckpointSHA256)
	revChanged := prevRev != "" && f.ArtifactRevision != "" && !strings.EqualFold(prevRev, f.ArtifactRevision)
	if shaChanged || revChanged {
		for i := range f.Gates {
			if f.Gates[i].Status == "pass" {
				f.Gates[i].Status = "stale"
			}
		}
	}

	recomputeFormatCertification(f)
	gateIdx := map[string]int{}
	for i, g := range f.Gates {
		gateIdx[g.Gate] = i
	}
	var firstReceipt string
	for _, p := range in.Gates {
		gid := strings.ToUpper(strings.TrimSpace(p.Gate))
		gi, valid := gateIdx[gid]
		if !valid {
			return nil, zip.ErrBadRequest("invalid gate id " + p.Gate + " (expected G1..G12)")
		}
		f.Gates[gi].Status = normalizeGateStatus(p.Status)
		if p.Score != nil {
			sc := *p.Score
			f.Gates[gi].Score = &sc
		}
		if ref := strings.TrimSpace(p.ReceiptRef); ref != "" {
			if !isPrivateRecord(rec) {
				ref = sanitizePublicText(ref)
			}
			f.Gates[gi].ReceiptRef = ref
			if firstReceipt == "" {
				firstReceipt = ref
			}
		}
		f.Gates[gi].MeasuredSHA256 = strings.TrimSpace(p.MeasuredSHA256)
		f.Gates[gi].ArtifactRevision = strings.TrimSpace(p.ArtifactRevision)
		if det := strings.TrimSpace(p.Detail); det != "" {
			if !isPrivateRecord(rec) {
				det = sanitizePublicText(det)
			}
			f.Gates[gi].Detail = det
		}
		f.Gates[gi].UpdatedAt = now
	}
	f.UpdatedAt = now
	rec.UpdatedAt = now
	recomputeModelCertification(&rec)
	if rec.Certified && !isPrivateRecord(rec) && rec.Status != "released" {
		rec.Status = "certified"
	} else if !rec.Certified && rec.Status == "certified" {
		rec.Status = "in_gate"
	}
	if err := o.s.State.tracker.saveModel(ctx, rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save gate results: %v", err)
	}

	msg := strings.TrimSpace(in.Note)
	if msg == "" {
		msg = fmt.Sprintf("%s [%s]: %d/12 gates passed (model certified=%v)", rec.Name, f.Format, f.GatesPassed, rec.Certified)
	}
	// Raw per-gate qualification logs stay strictly internal until editorial publication.
	upd, _ := o.s.State.tracker.appendUpdate(ctx, ZooUpdateEntry{
		Family: rec.FamilySlug, ModelSlug: rec.ID, Kind: "gate",
		Title:      fmt.Sprintf("%s %s gate update (%d/12)", rec.Name, f.Format, f.GatesPassed),
		Message:    msg, Actor: actor, ReceiptRef: firstReceipt, Visibility: "private",
	})

	o.publishFrontierEvent("gate_updated", org, rec.FamilySlug, rec.ID, "private", map[string]any{
		"model":  toPublicSafeZooModel(rec, false),
		"format": f.Format,
		"update": upd,
	})

	updates, _ := o.s.State.tracker.listUpdates(ctx, "", rec.ID, true, 30)
	return &ModelDetailOut{
		Visibility: "private_included",
		Model:      toPublicSafeZooModel(rec, false),
		Provenance: buildProvenance(rec, false),
		Updates:    updates,
	}, nil
}

// postZooUpdate appends a chronological milestone or operator update to the
// shared Zoo feed and broadcasts an update_posted event to live SSE clients.
func (o ops) postZooUpdate(ctx context.Context, in *ZooUpdatePostIn) (*ZooUpdateEntry, error) {
	actor, org, err := requireFrontierWriter(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || (strings.TrimSpace(in.Title) == "" && strings.TrimSpace(in.Message) == "") {
		return nil, zip.ErrBadRequest("title or message is required")
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = "milestone"
	}
	title := strings.TrimSpace(in.Title)
	msg := strings.TrimSpace(in.Message)
	if title == "" {
		title = msg
	}
	vis := strings.ToLower(strings.TrimSpace(in.Visibility))
	if !isPublicAnnouncementKind(kind) {
		vis = "private"
	} else if vis != "private" {
		vis = "public"
	}
	family := strings.ToLower(strings.TrimSpace(in.Family))
	modelSlug := strings.ToLower(strings.TrimSpace(in.ModelSlug))
	if modelSlug != "" && family == "" {
		if rec, ok := o.s.State.tracker.getSeed(modelSlug); ok {
			family = rec.FamilySlug
		}
	}
	entry, err := o.s.State.tracker.appendUpdate(ctx, ZooUpdateEntry{
		Family: family, ModelSlug: modelSlug, Kind: kind,
		Title: title, Message: msg, Actor: actor,
		ReceiptRef: strings.TrimSpace(in.ReceiptRef), Visibility: vis,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save update: %v", err)
	}

	// Also mirror into zooStore so GET /v1/zoo/updates includes it seamlessly.
	genKey := entry.Family
	if genKey == "" {
		genKey = entry.ModelSlug
	}
	if genKey == "" {
		genKey = "general"
	}
	spKey := "zen"
	if !strings.HasPrefix(genKey, "zen") {
		spKey = "agents"
	}
	_, _ = o.s.State.store.appendUpdate(ctx, org, StatusUpdate{
		ID:         entry.ID,
		Family:     spKey,
		Species:    spKey,
		Generation: genKey,
		Kind:       entry.Kind,
		Title:      entry.Title,
		Body:       entry.Message,
		ReceiptURL: entry.ReceiptRef,
		Visibility: entry.Visibility,
		Actor:      entry.Actor,
		CreatedAt:  entry.CreatedAt,
	})

	o.publishFrontierEvent("update_posted", org, entry.Family, entry.ModelSlug, entry.Visibility, entry)
	return &entry, nil
}

func (o ops) publishFrontierEvent(evName, org, family, gen, visibility string, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	o.publishEvent(ZooEvent{
		Event:      evName,
		Org:        org,
		Family:     family,
		Generation: gen,
		Visibility: visibility,
		Data:       raw,
	})
}
