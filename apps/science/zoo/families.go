package zoo

// families.go — Global AI Species, Generation Registry, Management Writes, and
// Live Status Updates API for /v1/zoo/families*, /v1/zoo/updates.

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// ── Validated enums ──────────────────────────────────────────────────────────

var validGenerationStages = map[string]bool{
	"research":      true,
	"live_research": true,
	"training":      true,
	"qat":           true,
	"gating":        true,
	"staged":        true,
	"public":        true,
	"private":       true,
}

var validUpdateKinds = map[string]bool{
	"milestone": true,
	"training":  true,
	"gate":      true,
	"release":   true,
	"blocker":   true,
	"note":      true,
}

// ── Request / Response contracts ─────────────────────────────────────────────

// FamiliesIn filters GET /v1/zoo/families.
type FamiliesIn struct {
	Species        string `json:"species"`
	Family         string `json:"family"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// FamilyIDIn addresses GET /v1/zoo/families/:family.
type FamilyIDIn struct {
	Family         string `json:"family" path:"family"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// GenerationIDIn addresses GET /v1/zoo/families/:family/generations/:gen.
type GenerationIDIn struct {
	Family         string `json:"family" path:"family"`
	Gen            string `json:"gen" path:"gen"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// UpdateGenerationIn is the body for PUT /v1/zoo/families/:family/generations/:gen.
type UpdateGenerationIn struct {
	Family           string          `json:"family" path:"family"`
	Gen              string          `json:"gen" path:"gen"`
	Org              string          `json:"org"`
	Stage            string          `json:"stage,omitempty"`
	Visibility       string          `json:"visibility,omitempty"`
	Owner            string          `json:"owner,omitempty"`
	Workstream       string          `json:"workstream,omitempty"`
	Summary          string          `json:"summary,omitempty"`
	DocsMarkdown     string          `json:"docs_markdown,omitempty"`
	NextMilestone    string          `json:"next_milestone,omitempty"`
	SHA256Verified   *bool           `json:"sha256_verified,omitempty"`
	BF16GatesPassed  *int            `json:"bf16_gates_passed,omitempty"`
	QuantGatesPassed *int            `json:"quant_gates_passed,omitempty"`
	GateTotal        *int            `json:"gate_total,omitempty"`
	GateProgram      string          `json:"gate_program,omitempty"`
	ReceiptRefs      []string        `json:"receipt_refs,omitempty"`
	Formats          []FormatVariant `json:"formats,omitempty"`
	Blockers         []string        `json:"blockers,omitempty"`
	FencingToken     int64           `json:"fencing_token,omitempty"`
	Holder           string          `json:"holder,omitempty"`
	Track            string          `json:"track,omitempty"`
}

// PostUpdateIn is the body for POST /v1/zoo/families/:family/generations/:gen/updates.
type PostUpdateIn struct {
	Family     string         `json:"family" path:"family"`
	Gen        string         `json:"gen" path:"gen"`
	Org        string         `json:"org"`
	Kind       string         `json:"kind"`
	Title      string         `json:"title"`
	Body       string         `json:"body,omitempty"`
	Metrics    map[string]any `json:"metrics,omitempty"`
	CommitSHA  string         `json:"commit_sha,omitempty"`
	ReceiptURL string         `json:"receipt_url,omitempty"`
	Visibility string         `json:"visibility,omitempty"`
}

// UpdatesIn filters GET /v1/zoo/updates.
type UpdatesIn struct {
	Species        string `json:"species"`
	Family         string `json:"family"`
	Generation     string `json:"generation"`
	Kind           string `json:"kind"`
	Limit          int    `json:"limit"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// FamilyReadiness summarizes release stage, format coverage, and 12/12 dual-format gate closure.
type FamilyReadiness struct {
	GenerationsTotal     int            `json:"generations_total"`
	PublicGenerations    int            `json:"public_generations"`
	CertifiedGenerations int            `json:"certified_generations"`
	ActiveRuns           int            `json:"active_runs"`
	Formats              []string       `json:"formats"`
	StageCounts          map[string]int `json:"stage_counts"`
	BF16GatesPassed      int            `json:"bf16_gates_passed"`
	QuantGatesPassed     int            `json:"quant_gates_passed"`
	GatesTotal           int            `json:"gates_total"`
}

// FamilySummary is one top-level AI species card returned by GET /v1/zoo/families.
type FamilySummary struct {
	ID               string              `json:"id"`
	Species          string              `json:"species"`
	Name             string              `json:"name"`
	Tagline          string              `json:"tagline"`
	Category         string              `json:"category"`
	Order            int                 `json:"order"`
	Visibility       string              `json:"visibility"`
	Description      string              `json:"description"`
	Organization     string              `json:"organization"`
	HomepageURL      string              `json:"homepage_url,omitempty"`
	RootArchitecture string              `json:"root_architecture"`
	BaseModels       []ZooBaseModelRef   `json:"base_models"`
	SpecimenCount    int                 `json:"specimen_count"`
	OpenWeight       bool                `json:"open_weight"`
	DefaultLicense   string              `json:"default_license,omitempty"`
	Governance       ZooFamilyGovernance `json:"governance"`
	EvolutionSummary ZooEvolutionSummary `json:"evolution_summary"`
	Readiness        FamilyReadiness     `json:"readiness"`
	Generations      []GenerationRecord  `json:"generations"`
}

// GlobalSpeciesSummary aggregates KPIs across all visible AI species.
type GlobalSpeciesSummary struct {
	SpeciesTotal         int `json:"species_total"`
	GenerationsTotal     int `json:"generations_total"`
	PublicWeights        int `json:"public_weights"`
	CertifiedDual12      int `json:"certified_dual_12"`
	ActiveRuns           int `json:"active_runs"`
	ZenGenerationsTotal  int `json:"zen_generations_total"`
	RecentUpdatesTotal   int `json:"recent_updates_total"`
}

// FamiliesOut is returned by GET /v1/zoo/families.
type FamiliesOut struct {
	Visibility string               `json:"visibility"`
	Data       []FamilySummary      `json:"data"`
	Total      int                  `json:"total"`
	Summary    GlobalSpeciesSummary `json:"summary"`
}

// FamilyDetailOut is returned by GET /v1/zoo/families/:family.
type FamilyDetailOut struct {
	Visibility    string             `json:"visibility"`
	Family        FamilySummary      `json:"family"`
	RecentRuns    []ZooRun           `json:"recent_runs"`
	RecentUpdates []StatusUpdate     `json:"recent_updates"`
	Experiments   int                `json:"experiments_count"`
}

// GenerationDetailOut is returned by GET /v1/zoo/families/:family/generations/:gen
// and PUT /v1/zoo/families/:family/generations/:gen.
type GenerationDetailOut struct {
	Visibility    string                    `json:"visibility"`
	Family        string                    `json:"family"`
	Species       string                    `json:"species"`
	Generation    GenerationRecord          `json:"generation"`
	Lease         *GenerationLease          `json:"lease,omitempty"`
	Leases        []GenerationLease         `json:"leases,omitempty"`
	Audits        []WeightAudit             `json:"audits,omitempty"`
	Benchmarks    map[string]BenchmarkScore `json:"benchmarks"`
	RecentRuns    []ZooRun                  `json:"recent_runs"`
	RecentUpdates []StatusUpdate            `json:"recent_updates"`
}

// PostUpdateOut is returned by POST /v1/zoo/families/:family/generations/:gen/updates.
type PostUpdateOut struct {
	Visibility string       `json:"visibility"`
	Update     StatusUpdate `json:"update"`
}

// UpdatesOut is returned by GET /v1/zoo/updates.
type UpdatesOut struct {
	Visibility string         `json:"visibility"`
	Data       []StatusUpdate `json:"data"`
	Total      int            `json:"total"`
}

// ── Handlers ─────────────────────────────────────────────────────────────────

// listFamilies returns all canonical AI species (Zen, Kai, Enso, Sekai, Jin,
// Satori, Zoo, Search, Guard, Agents) with generation counts, release readiness,
// format coverage, and 12/12 hanzo-gate dual-format status.
func (o ops) listFamilies(ctx context.Context, in *FamiliesIn) (*FamiliesOut, error) {
	if in == nil {
		in = &FamiliesIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	famFilter := firstNonBlank(in.Species, in.Family)
	return o.buildFamiliesResponse(ctx, org, allowPrivate, allowGlobal, allowPrivResearch, famFilter, in.Q)
}

// getFamily returns full detail for one canonical AI species, including every
// generation card, documentation, formats, 12/12 gate progress, live joined
// science runs, and recent status updates.
func (o ops) getFamily(ctx context.Context, in *FamilyIDIn) (*FamilyDetailOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" {
		return nil, zip.ErrBadRequest("family is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	famID := strings.ToLower(strings.TrimSpace(in.Family))
	fams, res, err := o.resolveFamilies(ctx, org, allowPrivate, allowGlobal, allowPrivResearch)
	if err != nil {
		return nil, err
	}
	for _, f := range fams {
		if strings.EqualFold(f.ID, famID) || strings.EqualFold(f.Species, famID) {
			runs := matchingRunsForFamily(f, res, !allowPrivate)
			updates, _ := o.buildUpdatesResponse(ctx, org, allowPrivate, allowPrivResearch, f.ID, "", "", 50)
			exps := countMatchingExperiments(f, res)
			return &FamilyDetailOut{
				Visibility:    visibilityLabel(allowGlobal),
				Family:        f,
				RecentRuns:    runs,
				RecentUpdates: updates.Data,
				Experiments:   exps,
			}, nil
		}
	}
	return nil, zip.ErrNotFound("family not found")
}

// getGeneration returns a deep view of one generation inside an AI species,
// including full documentation, formats, gate receipts, benchmarks, blockers,
// live runs, and status update timeline.
func (o ops) getGeneration(ctx context.Context, in *GenerationIDIn) (*GenerationDetailOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("family and generation are required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	famID := strings.ToLower(strings.TrimSpace(in.Family))
	genID := strings.ToLower(strings.TrimSpace(in.Gen))
	fams, res, err := o.resolveFamilies(ctx, org, allowPrivate, allowGlobal, allowPrivResearch)
	if err != nil {
		return nil, err
	}
	for _, f := range fams {
		if !strings.EqualFold(f.ID, famID) && !strings.EqualFold(f.Species, famID) {
			continue
		}
		for _, g := range f.Generations {
			if strings.EqualFold(g.ID, genID) {
				runs := matchingRunsForGeneration(g, res, !allowPrivate)
				benchmarks := benchmarksForGeneration(g, res, !allowPrivate)
				updates, _ := o.buildUpdatesResponse(ctx, org, allowPrivate, allowPrivResearch, f.ID, g.ID, "", 50)
				includePrivAudits := allowGlobal && (!isAdminRestrictedCanonicalGeneration(FamilyCatalogEntry{ID: f.ID, Visibility: f.Visibility}, g) || allowPrivResearch)
				audits := o.s.State.store.listWeightAuditsForGen(ctx, org, f.ID, g.ID, includePrivAudits)
				return &GenerationDetailOut{
					Visibility:    visibilityLabel(includePrivAudits),
					Family:        f.ID,
					Species:       f.Species,
					Generation:    g,
					Lease:         g.Lease,
					Leases:        g.Leases,
					Audits:        audits,
					Benchmarks:    benchmarks,
					RecentRuns:    runs,
					RecentUpdates: updates.Data,
				}, nil
			}
		}
	}
	return nil, zip.ErrNotFound("generation not found")
}

// putGeneration persists authenticated updates to a generation's stage, docs,
// owner, formats, 12/12 gate progress, blockers, and next milestone, and
// immediately broadcasts a live SSE generation_updated event.
func (o ops) putGeneration(ctx context.Context, in *UpdateGenerationIn) (*GenerationDetailOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("family and generation are required")
	}
	org, actor, err := authorizeWrite(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	famID := strings.ToLower(strings.TrimSpace(in.Family))
	genID := strings.ToLower(strings.TrimSpace(in.Gen))

	baseFam, baseGen, ok := findCanonicalGeneration(famID, genID)
	if !ok {
		return nil, zip.ErrNotFound("generation not found")
	}
	// Global canonical catalog generations belong to defaultPublicOrg() ("hanzo").
	// Private and live_research generations (zen8, ttt) strictly require SuperAdmin or
	// defaultPublicOrg() org admin (matching requireFrontierWriter) so cross-tenant
	// or plain non-admin callers can never mutate or exfiltrate private catalog state.
	if isAdminRestrictedCanonicalGeneration(baseFam, baseGen) {
		if !canViewPrivateResearchCatalog(ctx) {
			return nil, zip.ErrForbidden("SuperAdmin or " + defaultPublicOrg() + " organization admin required to modify private or live_research canonical generations")
		}
	} else if !principal.SuperFrom(ctx) && !strings.EqualFold(org, defaultPublicOrg()) {
		return nil, zip.ErrForbidden("cannot modify global canonical Model Zoo generations from another organization")
	}
	if in.Stage != "" && !validGenerationStages[strings.ToLower(strings.TrimSpace(in.Stage))] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid stage %q", in.Stage)
	}
	if in.Visibility != "" {
		v := strings.ToLower(strings.TrimSpace(in.Visibility))
		if v != "public" && v != "private" {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "visibility must be public or private")
		}
	}
	// Never allow PUT to expose a private base generation (e.g. zen8, ttt) publicly.
	if isPrivateVisibility(baseGen.Visibility) || baseGen.Stage == "private" || isZen8Text(baseGen.ID) {
		if strings.EqualFold(strings.TrimSpace(in.Visibility), "public") || strings.EqualFold(strings.TrimSpace(in.Stage), "public") {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "cannot override private generation %q visibility or stage to public", baseGen.ID)
		}
	}

	// Enforce active generation lease & fencing token before persisting any write.
	callerHolder := resolveLeaseHolder(in.Holder, "", actor)
	if leaseErr := o.s.State.store.checkWriteFencing(
		ctx, org, baseFam.ID, baseGen.ID, in.Track, callerHolder, in.FencingToken, principal.SuperFrom(ctx),
	); leaseErr != nil {
		return nil, leaseErr
	}

	// Load existing override so partial PUT preserves unspecified fields cleanly.
	existingMap, err := o.s.State.store.listOverrides(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load generation state: %v", err)
	}
	ov := existingMap[stateKey(baseFam.ID, baseGen.ID)]
	ov.Family = baseFam.ID
	ov.Generation = baseGen.ID

	if s := strings.ToLower(strings.TrimSpace(in.Stage)); s != "" {
		ov.Stage = s
	}
	if v := strings.ToLower(strings.TrimSpace(in.Visibility)); v != "" {
		ov.Visibility = v
	}
	if s := strings.TrimSpace(in.Owner); s != "" {
		ov.Owner = s
	}
	if s := strings.TrimSpace(in.Workstream); s != "" {
		ov.Workstream = s
	}
	if s := strings.TrimSpace(in.Summary); s != "" {
		ov.Summary = s
	}
	if s := strings.TrimSpace(in.DocsMarkdown); s != "" {
		ov.DocsMarkdown = s
	}
	if s := strings.TrimSpace(in.NextMilestone); s != "" {
		ov.NextMilestone = s
	}
	if in.SHA256Verified != nil {
		ov.SHA256Verified = in.SHA256Verified
	}
	if in.BF16GatesPassed != nil {
		ov.BF16GatesPassed = in.BF16GatesPassed
	}
	if in.QuantGatesPassed != nil {
		ov.QuantGatesPassed = in.QuantGatesPassed
	}
	if in.GateTotal != nil && *in.GateTotal > 0 {
		ov.GateTotal = in.GateTotal
	}
	if s := strings.TrimSpace(in.GateProgram); s != "" {
		ov.GateProgram = s
	}
	if in.ReceiptRefs != nil {
		ov.ReceiptRefs = append([]string(nil), in.ReceiptRefs...)
		ov.HasReceiptRefs = true
	}
	if in.Formats != nil {
		for _, fv := range in.Formats {
			if hasForbiddenTernaryPretender(fv.Format + " " + fv.Precision + " " + fv.Name) {
				return nil, zip.Errorf(http.StatusUnprocessableEntity, "forbidden 2-bit ternary pretender format; use true ternary PTQ1_0 GGUF only")
			}
		}
		ov.Formats = append([]FormatVariant(nil), in.Formats...)
		ov.HasFormats = true
	}
	if in.Blockers != nil {
		ov.Blockers = append([]string(nil), in.Blockers...)
		ov.HasBlockers = true
	}
	ov.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	ov.UpdatedBy = actor

	if err := o.s.State.store.putOverride(ctx, org, ov); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "persist generation state: %v", err)
	}

	merged := applyGenerationOverride(baseGen, ov)
	audits := o.s.State.store.listWeightAuditsForGen(ctx, org, baseFam.ID, merged.ID, true)
	reconcileGenerationCertification(&merged, baseGen.Gate.Certified, audits)
	if allLeases, lerr := o.s.State.store.listLeases(ctx, org); lerr == nil {
		merged.Lease, merged.Leases = attachGenerationLeases(baseFam.ID, merged.ID, allLeases, false)
	}
	if data, err := json.Marshal(merged); err == nil {
		o.publishEvent(ZooEvent{
			Event:      "generation_updated",
			Org:        org,
			Family:     baseFam.ID,
			Species:    baseFam.Species,
			Generation: merged.ID,
			Visibility: merged.Visibility,
			Data:       data,
		})
	}

	res, _ := o.loadResearch(ctx, org, true)
	updates, _ := o.buildUpdatesResponse(ctx, org, true, canViewPrivateResearchCatalog(ctx), baseFam.ID, merged.ID, "", 50)
	return &GenerationDetailOut{
		Visibility:    "private_included",
		Family:        baseFam.ID,
		Species:       baseFam.Species,
		Generation:    merged,
		Lease:         merged.Lease,
		Leases:        merged.Leases,
		Audits:        audits,
		Benchmarks:    benchmarksForGeneration(merged, res, false),
		RecentRuns:    matchingRunsForGeneration(merged, res, false),
		RecentUpdates: updates.Data,
	}, nil
}

// postGenerationUpdate appends a timestamped status update to a generation,
// attributes the actor from the validated principal, persists to SQL, and
// immediately pushes a live status_update event via /v1/zap and /v1/ws.
func (o ops) postGenerationUpdate(ctx context.Context, in *PostUpdateIn) (*PostUpdateOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("family and generation are required")
	}
	org, actor, err := authorizeWrite(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	famID := strings.ToLower(strings.TrimSpace(in.Family))
	genID := strings.ToLower(strings.TrimSpace(in.Gen))
	baseFam, baseGen, ok := findCanonicalGeneration(famID, genID)
	if !ok {
		return nil, zip.ErrNotFound("generation not found")
	}
	if isAdminRestrictedCanonicalGeneration(baseFam, baseGen) {
		if !canViewPrivateResearchCatalog(ctx) {
			return nil, zip.ErrForbidden("SuperAdmin or " + defaultPublicOrg() + " organization admin required to post updates on private or live_research canonical generations")
		}
	} else if !principal.SuperFrom(ctx) && !strings.EqualFold(org, defaultPublicOrg()) {
		return nil, zip.ErrForbidden("cannot post updates on global canonical Model Zoo generations from another organization")
	}

	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = "note"
	}
	if !validUpdateKinds[kind] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid update kind %q", in.Kind)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, zip.ErrBadRequest("title is required")
	}
	vis := strings.ToLower(strings.TrimSpace(in.Visibility))
	if vis == "" {
		if isPrivateVisibility(baseGen.Visibility) {
			vis = "private"
		} else {
			vis = "public"
		}
	}
	if vis != "public" && vis != "private" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "visibility must be public or private")
	}
	// Private generations (e.g. zen8, ttt) never publish public updates accidentally.
	if isPrivateVisibility(baseGen.Visibility) {
		vis = "private"
	}

	u := StatusUpdate{
		Family:     baseFam.ID,
		Species:    baseFam.Species,
		Generation: baseGen.ID,
		Kind:       kind,
		Title:      title,
		Body:       strings.TrimSpace(in.Body),
		Metrics:    in.Metrics,
		CommitSHA:  strings.TrimSpace(in.CommitSHA),
		ReceiptURL: strings.TrimSpace(in.ReceiptURL),
		Visibility: vis,
		Actor:      actor,
	}
	saved, err := o.s.State.store.appendUpdate(ctx, org, u)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "persist status update: %v", err)
	}

	if data, err := json.Marshal(saved); err == nil {
		o.publishEvent(ZooEvent{
			Event:      "status_update",
			Org:        org,
			Family:     saved.Family,
			Species:    saved.Species,
			Generation: saved.Generation,
			Visibility: saved.Visibility,
			Data:       data,
		})
	}
	return &PostUpdateOut{
		Visibility: "private_included",
		Update:     saved,
	}, nil
}

// listUpdates returns the filterable live status update activity stream across
// all AI species and generations, strictly filtered by visibility and sanitized
// on public reads.
func (o ops) listUpdates(ctx context.Context, in *UpdatesIn) (*UpdatesOut, error) {
	if in == nil {
		in = &UpdatesIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	famFilter := firstNonBlank(in.Species, in.Family)
	return o.buildUpdatesResponse(ctx, org, allowPrivate, allowPrivResearch, famFilter, in.Generation, in.Kind, in.Limit)
}

// ── Composition & Sanitization Helpers ───────────────────────────────────────

func (o ops) buildFamiliesResponse(ctx context.Context, org string, allowPrivate, allowGlobal, allowPrivResearch bool, famFilter, q string) (*FamiliesOut, error) {
	fams, _, err := o.resolveFamilies(ctx, org, allowPrivate, allowGlobal, allowPrivResearch)
	if err != nil {
		return nil, err
	}
	updates, _ := o.buildUpdatesResponse(ctx, org, allowPrivate, allowPrivResearch, "", "", "", 50)

	ff := strings.ToLower(strings.TrimSpace(famFilter))
	qf := strings.ToLower(strings.TrimSpace(q))
	filtered := make([]FamilySummary, 0, len(fams))
	var summary GlobalSpeciesSummary
	summary.RecentUpdatesTotal = len(updates.Data)

	for _, f := range fams {
		if ff != "" && !strings.EqualFold(f.ID, ff) && !strings.EqualFold(f.Species, ff) && !strings.EqualFold(f.Name, ff) {
			continue
		}
		if qf != "" && !familyMatchesQuery(f, qf) {
			continue
		}
		filtered = append(filtered, f)
		summary.SpeciesTotal++
		summary.GenerationsTotal += f.Readiness.GenerationsTotal
		summary.PublicWeights += f.Readiness.PublicGenerations
		summary.CertifiedDual12 += f.Readiness.CertifiedGenerations
		summary.ActiveRuns += f.Readiness.ActiveRuns
		if f.Species == SpeciesZen {
			summary.ZenGenerationsTotal = f.Readiness.GenerationsTotal
		}
	}
	return &FamiliesOut{
		Visibility: visibilityLabel(allowGlobal),
		Data:       filtered,
		Total:      len(filtered),
		Summary:    summary,
	}, nil
}

func (o ops) resolveFamilies(ctx context.Context, org string, allowPrivate, allowGlobal, allowPrivResearch bool) ([]FamilySummary, ResearchData, error) {
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, ResearchData{}, err
	}
	overrides, err := o.s.State.store.listOverrides(ctx, org)
	if err != nil {
		o.s.Log.Warn("zoo: generation overrides read degraded", "org", org, "err", err)
		overrides = map[string]GenerationOverride{}
	}
	allLeases, lerr := o.s.State.store.listLeases(ctx, org)
	if lerr != nil {
		o.s.Log.Warn("zoo: generation leases read degraded", "org", org, "err", lerr)
		allLeases = nil
	}
	graph := buildSpecimenGraphScoped(o.loadCatalog(ctx), res, !allowPrivate, !allowPrivResearch)

	raw := canonicalSpeciesCatalog()
	out := make([]FamilySummary, 0, len(raw))
	for _, cat := range raw {
		if !allowPrivResearch && isPrivateVisibility(cat.Visibility) {
			continue
		}
		gens := make([]GenerationRecord, 0, len(cat.Generations))
		fmtSet := map[string]bool{}
		stageCounts := map[string]int{}
		var readiness FamilyReadiness

		for _, g := range cat.Generations {
			baseCertified := g.Gate.Certified
			if ov, ok := overrides[stateKey(cat.ID, g.ID)]; ok {
				g = applyGenerationOverride(g, ov)
			}
			genAudits := o.s.State.store.listWeightAuditsForGen(ctx, org, cat.ID, g.ID, true)
			reconcileGenerationCertification(&g, baseCertified, genAudits)
			if !allowPrivResearch && isPrivateCanonicalGeneration(cat, g) {
				continue
			}
			g.Lease, g.Leases = attachGenerationLeases(cat.ID, g.ID, allLeases, !allowGlobal)
			if !allowGlobal {
				g = sanitizePublicGeneration(g)
			}
			gens = append(gens, g)
			readiness.GenerationsTotal++
			if g.Stage == "public" {
				readiness.PublicGenerations++
			}
			if g.Gate.Certified {
				readiness.CertifiedGenerations++
			}
			stageCounts[g.Stage]++
			readiness.BF16GatesPassed += g.Gate.BF16GatesPassed
			readiness.QuantGatesPassed += g.Gate.QuantGatesPassed
			readiness.GatesTotal += g.Gate.GateTotal
			for _, fv := range g.Formats {
				if fv.Format != "" {
					fmtSet[fv.Format] = true
				}
			}
		}
		readiness.Formats = sortedKeys(fmtSet)
		readiness.StageCounts = stageCounts

		fs := FamilySummary{
			ID:           cat.ID,
			Species:      cat.Species,
			Name:         cat.Name,
			Tagline:      cat.Tagline,
			Category:     cat.Category,
			Order:        cat.Order,
			Visibility:   cat.Visibility,
			Description:  cat.Description,
			Organization: cat.Organization,
			HomepageURL:  cat.HomepageURL,
			Readiness:    readiness,
			Generations:  gens,
		}
		fs.Readiness.ActiveRuns = len(matchingRunsForFamily(fs, res, !allowPrivate))
		graph.enrichFamilySummary(&fs, res)
		out = append(out, fs)
	}
	return out, res, nil
}

func (o ops) buildUpdatesResponse(ctx context.Context, org string, allowPrivate, allowPrivResearch bool, family, gen, kind string, limit int) (*UpdatesOut, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	raw, err := o.s.State.store.listUpdates(ctx, org, family, gen, kind, limit*2)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list updates: %v", err)
	}
	out := make([]StatusUpdate, 0, len(raw))
	for _, u := range raw {
		if !allowPrivResearch {
			if strings.EqualFold(u.Generation, "zen8") || strings.EqualFold(u.Generation, "ttt") ||
				isZen8Text(u.Generation) || isZen8Text(u.Family) || isZen8Text(u.Title) || isZen8Text(u.Body) {
				continue
			}
		}
		if !allowPrivate {
			if isPrivateVisibility(u.Visibility) || strings.EqualFold(u.Generation, "zen8") || strings.EqualFold(u.Generation, "ttt") {
				continue
			}
			if isRedactedBaseModel(u.Generation) || isRedactedBaseModel(u.Family) {
				continue
			}
			u = sanitizePublicUpdate(u)
		}
		out = append(out, u)
		if len(out) >= limit {
			break
		}
	}
	return &UpdatesOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       out,
		Total:      len(out),
	}, nil
}

func findCanonicalGeneration(family, gen string) (FamilyCatalogEntry, GenerationRecord, bool) {
	for _, fam := range canonicalSpeciesCatalog() {
		if !strings.EqualFold(fam.ID, family) && !strings.EqualFold(fam.Species, family) {
			continue
		}
		for _, g := range fam.Generations {
			if strings.EqualFold(g.ID, gen) {
				return fam, g, true
			}
		}
	}
	return FamilyCatalogEntry{}, GenerationRecord{}, false
}

func applyGenerationOverride(g GenerationRecord, ov GenerationOverride) GenerationRecord {
	basePrivate := isPrivateVisibility(g.Visibility) || g.Stage == "private" || isZen8Text(g.ID)
	baseCertified := g.Gate.Certified
	if ov.Stage != "" && !(basePrivate && strings.EqualFold(ov.Stage, "public")) {
		g.Stage = ov.Stage
	}
	if ov.Visibility != "" && !(basePrivate && strings.EqualFold(ov.Visibility, "public")) {
		g.Visibility = ov.Visibility
	}
	if ov.Owner != "" {
		g.Owner = ov.Owner
	}
	if ov.Workstream != "" {
		g.Workstream = ov.Workstream
	}
	if ov.Summary != "" {
		g.Summary = ov.Summary
	}
	if ov.DocsMarkdown != "" {
		g.DocsMarkdown = ov.DocsMarkdown
	}
	if ov.NextMilestone != "" {
		g.NextMilestone = ov.NextMilestone
	}
	if ov.SHA256Verified != nil {
		g.SHA256Verified = *ov.SHA256Verified
	}
	if ov.GateTotal != nil && *ov.GateTotal > 0 {
		g.Gate.GateTotal = *ov.GateTotal
	}
	if ov.BF16GatesPassed != nil {
		g.Gate.BF16GatesPassed = *ov.BF16GatesPassed
	}
	if ov.QuantGatesPassed != nil {
		g.Gate.QuantGatesPassed = *ov.QuantGatesPassed
	}
	if ov.GateProgram != "" {
		g.Gate.Program = ov.GateProgram
	}
	if ov.HasReceiptRefs {
		g.Gate.ReceiptRefs = append([]string(nil), ov.ReceiptRefs...)
	}
	// Never forge Gate.Certified=true directly from raw override counts/booleans
	// without verified gate receipts; preserve canonical LTS certification unless
	// gates dropped below total, and require verified confirmed audits for promotion.
	if g.Gate.GateTotal > 0 && (g.Gate.BF16GatesPassed < g.Gate.GateTotal || g.Gate.QuantGatesPassed < g.Gate.GateTotal) {
		g.Gate.Certified = false
	} else {
		g.Gate.Certified = baseCertified && !basePrivate
	}
	if ov.HasFormats {
		g.Formats = append([]FormatVariant(nil), ov.Formats...)
	}
	if ov.HasBlockers {
		g.Blockers = append([]string(nil), ov.Blockers...)
	}
	if ov.UpdatedAt != "" {
		g.UpdatedAt = ov.UpdatedAt
	}
	if ov.UpdatedBy != "" {
		g.UpdatedBy = ov.UpdatedBy
	}
	return g
}

// reconcileGenerationCertification promotes Gate.Certified ONLY when backed by
// verified confirmed weight audits with valid SHA-256 verification and full gate
// closure (never from raw PUT bf16_gates_passed / quant_gates_passed / sha256_verified).
func reconcileGenerationCertification(g *GenerationRecord, baseCertified bool, audits []WeightAudit) {
	if g == nil {
		return
	}
	if isPrivateVisibility(g.Visibility) || g.Stage == "private" || isZen8Text(g.ID) {
		g.Gate.Certified = false
		return
	}
	if baseCertified && g.Gate.GateTotal > 0 && g.Gate.BF16GatesPassed >= g.Gate.GateTotal && g.Gate.QuantGatesPassed >= g.Gate.GateTotal {
		g.Gate.Certified = true
		return
	}
	hasConfirmedMaster := false
	hasConfirmedQuant := false
	for _, a := range audits {
		if !a.Confirmed || !a.SHAVerified || a.GatesTotal <= 0 || a.GatesPassed < a.GatesTotal {
			continue
		}
		if _, ok := normalizeSHA256Hex(a.WeightSHA256); !ok {
			continue
		}
		lowFmt := strings.ToLower(strings.TrimSpace(a.Format))
		if lowFmt == "bf16" || strings.Contains(lowFmt, "bf16") {
			hasConfirmedMaster = true
		} else if lowFmt != "" {
			hasConfirmedQuant = true
		}
	}
	g.Gate.Certified = hasConfirmedMaster && hasConfirmedQuant &&
		g.Gate.GateTotal > 0 &&
		g.Gate.BF16GatesPassed >= g.Gate.GateTotal &&
		g.Gate.QuantGatesPassed >= g.Gate.GateTotal
}

func sanitizePublicGeneration(g GenerationRecord) GenerationRecord {
	g.Summary = sanitizePublicText(g.Summary)
	g.DocsMarkdown = sanitizePublicText(g.DocsMarkdown)
	g.Workstream = sanitizePublicText(g.Workstream)
	g.NextMilestone = sanitizePublicText(g.NextMilestone)
	g.Owner = sanitizePublicCreator(g.Owner, "hanzo-research")
	if g.UpdatedBy != "" {
		g.UpdatedBy = sanitizePublicCreator(g.UpdatedBy, "hanzo-research")
	}
	if len(g.Blockers) > 0 {
		clean := make([]string, 0, len(g.Blockers))
		for _, b := range g.Blockers {
			clean = append(clean, sanitizePublicText(b))
		}
		g.Blockers = clean
	}
	for i := range g.Formats {
		g.Formats[i].Notes = sanitizePublicText(g.Formats[i].Notes)
	}
	if g.Lease != nil {
		clean := sanitizePublicLease(*g.Lease)
		g.Lease = &clean
	}
	if len(g.Leases) > 0 {
		clean := make([]GenerationLease, len(g.Leases))
		for i, l := range g.Leases {
			clean[i] = sanitizePublicLease(l)
		}
		g.Leases = clean
	}
	return g
}

func sanitizePublicUpdate(u StatusUpdate) StatusUpdate {
	u.Title = sanitizePublicText(u.Title)
	u.Body = sanitizePublicText(u.Body)
	u.Actor = sanitizePublicCreator(u.Actor, "hanzo-research")
	u.ReceiptURL = sanitizePublicText(u.ReceiptURL)
	return u
}

func hasForbiddenTernaryPretender(s string) bool {
	low := strings.ToLower(s)
	return containsAny(low, "pq2_0", "q2_0", "mlx-2bit")
}

func familyMatchesQuery(f FamilySummary, q string) bool {
	if containsAny(strings.ToLower(f.ID+" "+f.Name+" "+f.Tagline+" "+f.Description), q) {
		return true
	}
	for _, g := range f.Generations {
		if containsAny(strings.ToLower(g.ID+" "+g.Name+" "+g.Title+" "+g.Summary+" "+g.Architecture+" "+strings.Join(g.ModelIDs, " ")), q) {
			return true
		}
	}
	return false
}

func matchingRunsForFamily(f FamilySummary, res ResearchData, publicOnly bool) []ZooRun {
	all := buildZooRuns(res, publicOnly)
	out := []ZooRun{}
	for _, r := range all {
		for _, g := range f.Generations {
			if runMatchesGeneration(r, g) {
				out = append(out, r)
				break
			}
		}
		if len(out) >= 25 {
			break
		}
	}
	return out
}

func matchingRunsForGeneration(g GenerationRecord, res ResearchData, publicOnly bool) []ZooRun {
	all := buildZooRuns(res, publicOnly)
	out := []ZooRun{}
	for _, r := range all {
		if runMatchesGeneration(r, g) {
			out = append(out, r)
			if len(out) >= 25 {
				break
			}
		}
	}
	return out
}

func runMatchesGeneration(r ZooRun, g GenerationRecord) bool {
	low := strings.ToLower(r.Model + " " + r.Study + " " + r.ID)
	if strings.Contains(low, strings.ToLower(g.ID)) {
		return true
	}
	for _, mid := range g.ModelIDs {
		if mid != "" && strings.Contains(low, strings.ToLower(mid)) {
			return true
		}
	}
	return strings.EqualFold(classifyModelFamily(r.Model, "", ""), g.ModelFamilyName) && g.Family == SpeciesZen
}

func benchmarksForGeneration(g GenerationRecord, res ResearchData, publicOnly bool) map[string]BenchmarkScore {
	models := buildZooModels(nil, res, publicOnly)
	out := map[string]BenchmarkScore{}
	for _, m := range models {
		match := slices.ContainsFunc(g.ModelIDs, func(id string) bool {
			return strings.EqualFold(m.ID, id) || strings.Contains(strings.ToLower(m.ID), strings.ToLower(g.ID))
		}) || (g.Family == SpeciesZen && strings.EqualFold(m.Family, g.ModelFamilyName))
		if !match {
			continue
		}
		for k, v := range m.Benchmarks {
			if prev, ok := out[k]; !ok || v.MeasuredAt >= prev.MeasuredAt {
				out[k] = v
			}
		}
	}
	return out
}

func countMatchingExperiments(f FamilySummary, res ResearchData) int {
	n := 0
	for _, e := range res.Experiments {
		low := strings.ToLower(e.Subject + " " + e.Task + " " + e.Project)
		if strings.Contains(low, strings.ToLower(f.ID)) || strings.Contains(low, strings.ToLower(f.Name)) {
			n++
			continue
		}
		for _, g := range f.Generations {
			if strings.Contains(low, strings.ToLower(g.ID)) {
				n++
				break
			}
		}
	}
	return n
}
