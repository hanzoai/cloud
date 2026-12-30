package zoo

// audits.go — Per-weight Release Audit Matrix, SHA-256 receipt integrity checks,
// individual artifact confirmation sign-off, and GET /v1/zoo/release-index.
//
// Enforces Finding 17 scientific honesty: any check whose measured_sha256 does
// not match the audited artifact's weight_sha256 is automatically downgraded to
// status="stale" with sha_verified=false so copied receipts can never be
// laundered onto rebuilt weights.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"zap-proto.io/zip"
)

// AuditCheck records one verification dimension for a weight artifact.
type AuditCheck struct {
	// Status is pass, fail, pending, or stale.
	Status         string   `json:"status"`
	Score          *float64 `json:"score,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	ReceiptURL     string   `json:"receipt_url,omitempty"`
	MeasuredSHA256 string   `json:"measured_sha256,omitempty"`
}

// WeightAuditChecks captures the 7 canonical per-weight verification checks.
type WeightAuditChecks struct {
	Identity           AuditCheck `json:"identity"`
	Propaganda         AuditCheck `json:"propaganda"`
	Privacy            AuditCheck `json:"privacy"`
	Safety             AuditCheck `json:"safety"`
	Benchmarks         AuditCheck `json:"benchmarks"`
	Performance        AuditCheck `json:"performance"`
	ChecksumProvenance AuditCheck `json:"checksum_provenance"`
}

// WeightAudit is one durable per-weight artifact audit + confirmation record.
type WeightAudit struct {
	Family          string            `json:"family"`
	Species         string            `json:"species"`
	Generation      string            `json:"generation"`
	ArtifactKey     string            `json:"artifact_key"`
	Format          string            `json:"format"`
	HFRepo          string            `json:"hf_repo"`
	HFURL           string            `json:"hf_url,omitempty"`
	HFRevision      string            `json:"hf_revision,omitempty"`
	WeightSHA256    string            `json:"weight_sha256"`
	HFSHA256Match   bool              `json:"hf_sha256_match"`
	SHAVerified     bool              `json:"sha_verified"`
	DecodeTokS      *float64          `json:"decode_tok_s,omitempty"`
	TTFTMS          *float64          `json:"ttft_ms,omitempty"`
	PeakVRAMGiB     *float64          `json:"peak_vram_gib,omitempty"`
	GateProgram     string            `json:"gate_program,omitempty"`
	GatesPassed     int               `json:"gates_passed"`
	GatesTotal      int               `json:"gates_total"`
	Track           string            `json:"track,omitempty"`
	Visibility      string            `json:"visibility"`
	Checks          WeightAuditChecks `json:"checks"`
	Status          string            `json:"status"`
	Confirmed       bool              `json:"confirmed"`
	ConfirmedBy     string            `json:"confirmed_by,omitempty"`
	ConfirmedAt     string            `json:"confirmed_at,omitempty"`
	ConfirmedSHA256 string            `json:"confirmed_sha256,omitempty"`
	ConfirmNote     string            `json:"confirm_note,omitempty"`
	UpdatedAt       string            `json:"updated_at,omitempty"`
	UpdatedBy       string            `json:"updated_by,omitempty"`
}

// UpsertWeightAuditIn is the body for POST /v1/zoo/families/:family/generations/:gen/audits.
type UpsertWeightAuditIn struct {
	Family        string            `json:"family" path:"family"`
	Gen           string            `json:"gen" path:"gen"`
	Org           string            `json:"org,omitempty"`
	ArtifactKey   string            `json:"artifact_key,omitempty"`
	Format        string            `json:"format"`
	HFRepo        string            `json:"hf_repo"`
	HFRevision    string            `json:"hf_revision,omitempty"`
	WeightSHA256  string            `json:"weight_sha256"`
	HFSHA256Match bool              `json:"hf_sha256_match"`
	DecodeTokS    *float64          `json:"decode_tok_s,omitempty"`
	TTFTMS        *float64          `json:"ttft_ms,omitempty"`
	PeakVRAMGiB   *float64          `json:"peak_vram_gib,omitempty"`
	GateProgram   string            `json:"gate_program,omitempty"`
	GatesPassed   int               `json:"gates_passed"`
	GatesTotal    int               `json:"gates_total,omitempty"`
	Track         string            `json:"track,omitempty"`
	Visibility    string            `json:"visibility,omitempty"`
	Checks        WeightAuditChecks `json:"checks"`
}

// ConfirmWeightAuditIn is the body for POST /v1/zoo/families/:family/generations/:gen/confirm.
type ConfirmWeightAuditIn struct {
	Family       string `json:"family" path:"family"`
	Gen          string `json:"gen" path:"gen"`
	Org          string `json:"org,omitempty"`
	ArtifactKey  string `json:"artifact_key"`
	WeightSHA256 string `json:"weight_sha256"`
	Confirmed    bool   `json:"confirmed"`
	Note         string `json:"note,omitempty"`
}

// WeightAuditOut is returned by POST .../audits and POST .../confirm.
type WeightAuditOut struct {
	Visibility string      `json:"visibility"`
	Audit      WeightAudit `json:"audit"`
}

// ReleaseIndexIn filters GET /v1/zoo/release-index.
type ReleaseIndexIn struct {
	Species        string `json:"species"`
	Family         string `json:"family"`
	Status         string `json:"status"`
	Confirmed      string `json:"confirmed"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ReleaseIndexSummary aggregates artifact audit, confirmation, and lease counts.
type ReleaseIndexSummary struct {
	TotalArtifacts     int `json:"total_artifacts"`
	ConfirmedArtifacts int `json:"confirmed_artifacts"`
	AuditedArtifacts   int `json:"audited_artifacts"`
	ReadyArtifacts     int `json:"ready_artifacts"`
	StaleArtifacts     int `json:"stale_artifacts"`
	FailingArtifacts   int `json:"failing_artifacts"`
	PendingArtifacts   int `json:"pending_artifacts"`
	ActiveLeases       int `json:"active_leases"`
	BranchTracks       int `json:"branch_tracks"`
}

// ReleaseIndexEntry is one weight artifact row in the Release Audit Matrix.
type ReleaseIndexEntry struct {
	Family         string            `json:"family"`
	FamilyName     string            `json:"family_name"`
	Species        string            `json:"species"`
	Generation     string            `json:"generation"`
	GenerationName string            `json:"generation_name"`
	Stage          string            `json:"stage"`
	Visibility     string            `json:"visibility"`
	Audit          WeightAudit       `json:"audit"`
	Lease          *GenerationLease  `json:"lease,omitempty"`
	Leases         []GenerationLease `json:"leases,omitempty"`
}

// ReleaseIndexGroup groups Release Audit Matrix rows by top-level AI species.
type ReleaseIndexGroup struct {
	Family     string              `json:"family"`
	FamilyName string              `json:"family_name"`
	Species    string              `json:"species"`
	Entries    []ReleaseIndexEntry `json:"entries"`
}

// ReleaseIndexOut is returned by GET /v1/zoo/release-index.
type ReleaseIndexOut struct {
	Visibility string              `json:"visibility"`
	Summary    ReleaseIndexSummary `json:"summary"`
	Data       []ReleaseIndexEntry `json:"data"`
	ByLineage  []ReleaseIndexGroup `json:"by_lineage"`
	Total      int                 `json:"total"`
}

// ── Honesty & Normalization Helpers ──────────────────────────────────────────

func normalizeAuditFormatSlug(format string) string {
	s := strings.ToLower(strings.TrimSpace(format))
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, "gguf-ptq1_0", "ptq1_0")
	return s
}

func makeArtifactKey(artifactKey, format, hfRepo string) string {
	if k := strings.TrimSpace(artifactKey); k != "" {
		return strings.ToLower(k)
	}
	f := normalizeAuditFormatSlug(format)
	r := strings.ToLower(strings.TrimSpace(hfRepo))
	if f == "" && r == "" {
		return ""
	}
	return f + ":" + r
}

func normalizeAuditCheck(c AuditCheck, weightSHA string) (AuditCheck, bool) {
	st := strings.ToLower(strings.TrimSpace(c.Status))
	switch st {
	case "pass", "fail", "pending", "stale":
	default:
		st = "pending"
	}
	c.Status = st
	c.Summary = strings.TrimSpace(c.Summary)
	c.ReceiptURL = strings.TrimSpace(c.ReceiptURL)
	c.MeasuredSHA256 = strings.ToLower(strings.TrimSpace(c.MeasuredSHA256))

	shaOK := true
	if c.MeasuredSHA256 != "" && weightSHA != "" && !strings.EqualFold(c.MeasuredSHA256, weightSHA) {
		c.Status = "stale"
		shaOK = false
	}
	return c, shaOK
}

func normalizeAuditChecks(in WeightAuditChecks, weightSHA string) (WeightAuditChecks, bool) {
	allOK := true
	var ok bool
	in.Identity, ok = normalizeAuditCheck(in.Identity, weightSHA)
	allOK = allOK && ok
	in.Propaganda, ok = normalizeAuditCheck(in.Propaganda, weightSHA)
	allOK = allOK && ok
	in.Privacy, ok = normalizeAuditCheck(in.Privacy, weightSHA)
	allOK = allOK && ok
	in.Safety, ok = normalizeAuditCheck(in.Safety, weightSHA)
	allOK = allOK && ok
	in.Benchmarks, ok = normalizeAuditCheck(in.Benchmarks, weightSHA)
	allOK = allOK && ok
	in.Performance, ok = normalizeAuditCheck(in.Performance, weightSHA)
	allOK = allOK && ok
	in.ChecksumProvenance, ok = normalizeAuditCheck(in.ChecksumProvenance, weightSHA)
	allOK = allOK && ok
	return in, allOK
}

func computeAuditStatus(a WeightAudit) string {
	checks := []AuditCheck{
		a.Checks.Identity,
		a.Checks.Propaganda,
		a.Checks.Privacy,
		a.Checks.Safety,
		a.Checks.Benchmarks,
		a.Checks.Performance,
		a.Checks.ChecksumProvenance,
	}
	hasFail := false
	hasStale := a.WeightSHA256 != "" && !a.SHAVerified
	allPass := true
	for _, c := range checks {
		switch c.Status {
		case "fail":
			hasFail = true
			allPass = false
		case "stale":
			hasStale = true
			allPass = false
		case "pass":
		default:
			allPass = false
		}
	}
	if hasFail {
		return "failing"
	}
	if hasStale {
		return "stale"
	}
	if a.Confirmed && a.WeightSHA256 != "" && strings.EqualFold(a.ConfirmedSHA256, a.WeightSHA256) {
		return "confirmed"
	}
	if allPass && a.WeightSHA256 != "" && a.HFSHA256Match {
		return "ready"
	}
	return "pending"
}

func sanitizePublicAudit(a WeightAudit) WeightAudit {
	a.ConfirmNote = sanitizePublicText(a.ConfirmNote)
	if a.ConfirmedBy != "" {
		a.ConfirmedBy = sanitizePublicCreator(a.ConfirmedBy, "hanzo-research")
	}
	if a.UpdatedBy != "" {
		a.UpdatedBy = sanitizePublicCreator(a.UpdatedBy, "hanzo-research")
	}
	cleanCheck := func(c AuditCheck) AuditCheck {
		c.Summary = sanitizePublicText(c.Summary)
		c.ReceiptURL = sanitizePublicText(c.ReceiptURL)
		return c
	}
	a.Checks.Identity = cleanCheck(a.Checks.Identity)
	a.Checks.Propaganda = cleanCheck(a.Checks.Propaganda)
	a.Checks.Privacy = cleanCheck(a.Checks.Privacy)
	a.Checks.Safety = cleanCheck(a.Checks.Safety)
	a.Checks.Benchmarks = cleanCheck(a.Checks.Benchmarks)
	a.Checks.Performance = cleanCheck(a.Checks.Performance)
	a.Checks.ChecksumProvenance = cleanCheck(a.Checks.ChecksumProvenance)
	return a
}

// ── HTTP Handlers ────────────────────────────────────────────────────────────

// postWeightAudit upserts a per-weight audit record strictly bound to
// weight_sha256, rejects 2-bit ternary pretenders (422), automatically flags
// stale/copied receipts when measured_sha256 != weight_sha256, and broadcasts
// an event-driven SSE audit_updated event.
func (o ops) postWeightAudit(ctx context.Context, in *UpsertWeightAuditIn) (*WeightAuditOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("family and generation are required")
	}
	org, actor, err := authorizeWrite(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	baseFam, baseGen, ok := findCanonicalGeneration(in.Family, in.Gen)
	if !ok {
		return nil, zip.ErrNotFound("generation not found")
	}
	if isAdminRestrictedCanonicalGeneration(baseFam, baseGen) && !canViewPrivateResearchCatalog(ctx) {
		return nil, zip.ErrForbidden("SuperAdmin or " + defaultPublicOrg() + " organization admin required to audit private or live_research canonical generations")
	}

	if hasForbiddenTernaryPretender(in.Format + " " + in.ArtifactKey + " " + in.HFRepo) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "forbidden 2-bit ternary pretender format; use true ternary PTQ1_0 GGUF only")
	}

	artKey := makeArtifactKey(in.ArtifactKey, in.Format, in.HFRepo)
	if artKey == "" {
		return nil, zip.ErrBadRequest("artifact_key or (format and hf_repo) is required")
	}
	format := strings.TrimSpace(in.Format)
	hfRepo := strings.TrimSpace(in.HFRepo)
	if format == "" || hfRepo == "" {
		if f, r, cut := strings.Cut(artKey, ":"); cut {
			if format == "" {
				format = f
			}
			if hfRepo == "" {
				hfRepo = r
			}
		}
	}
	weightSHA := strings.ToLower(strings.TrimSpace(in.WeightSHA256))
	if weightSHA == "" {
		return nil, zip.ErrBadRequest("weight_sha256 is required")
	}

	track := strings.ToLower(strings.TrimSpace(in.Track))
	if track != "" && !validTrackPattern.MatchString(track) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid track %q", in.Track)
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
	if isPrivateVisibility(baseGen.Visibility) || isPrivateVisibility(baseFam.Visibility) {
		vis = "private"
	}

	checks, shaVerified := normalizeAuditChecks(in.Checks, weightSHA)
	gateTotal := in.GatesTotal
	if gateTotal <= 0 {
		gateTotal = 12
	}

	nowStr := o.s.State.store.nowUTC().Format(time.RFC3339)
	audit := WeightAudit{
		Family:        baseFam.ID,
		Species:       baseFam.Species,
		Generation:    baseGen.ID,
		ArtifactKey:   artKey,
		Format:        format,
		HFRepo:        hfRepo,
		HFURL:         hfURL(hfRepo),
		HFRevision:    strings.TrimSpace(in.HFRevision),
		WeightSHA256:  weightSHA,
		HFSHA256Match: in.HFSHA256Match,
		SHAVerified:   shaVerified,
		DecodeTokS:    in.DecodeTokS,
		TTFTMS:        in.TTFTMS,
		PeakVRAMGiB:   in.PeakVRAMGiB,
		GateProgram:   strings.TrimSpace(in.GateProgram),
		GatesPassed:   in.GatesPassed,
		GatesTotal:    gateTotal,
		Track:         track,
		Visibility:    vis,
		Checks:        checks,
		UpdatedAt:     nowStr,
		UpdatedBy:     actor,
	}

	// Preserve existing confirmation ONLY if weight_sha256 is unchanged and shaVerified remains true.
	if existing, found, err := o.s.State.store.getWeightAudit(ctx, org, baseFam.ID, baseGen.ID, artKey); err == nil && found {
		if existing.Confirmed && shaVerified && strings.EqualFold(existing.WeightSHA256, weightSHA) {
			audit.Confirmed = true
			audit.ConfirmedBy = existing.ConfirmedBy
			audit.ConfirmedAt = existing.ConfirmedAt
			audit.ConfirmedSHA256 = existing.ConfirmedSHA256
			audit.ConfirmNote = existing.ConfirmNote
		}
	}
	audit.Status = computeAuditStatus(audit)

	if err := o.s.State.store.upsertWeightAudit(ctx, org, audit); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "persist weight audit: %v", err)
	}

	o.publishAuditEvent("audit_updated", org, baseFam, baseGen, audit)
	return &WeightAuditOut{
		Visibility: "private_included",
		Audit:      audit,
	}, nil
}

// postConfirmWeightAudit records or revokes explicit release sign-off for a
// specific audited weight artifact, verifying weight_sha256 matches the
// current audited digest (409 Conflict on digest mismatch or stale checks).
func (o ops) postConfirmWeightAudit(ctx context.Context, in *ConfirmWeightAuditIn) (*WeightAuditOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("family and generation are required")
	}
	org, actor, err := authorizeWrite(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	baseFam, baseGen, ok := findCanonicalGeneration(in.Family, in.Gen)
	if !ok {
		return nil, zip.ErrNotFound("generation not found")
	}
	if isAdminRestrictedCanonicalGeneration(baseFam, baseGen) && !canViewPrivateResearchCatalog(ctx) {
		return nil, zip.ErrForbidden("SuperAdmin or " + defaultPublicOrg() + " organization admin required to confirm audits on private or live_research canonical generations")
	}
	artKey := strings.ToLower(strings.TrimSpace(in.ArtifactKey))
	if artKey == "" {
		return nil, zip.ErrBadRequest("artifact_key is required")
	}
	wantSHA := strings.ToLower(strings.TrimSpace(in.WeightSHA256))
	if wantSHA == "" {
		return nil, zip.ErrBadRequest("weight_sha256 is required")
	}

	existing, found, err := o.s.State.store.getWeightAudit(ctx, org, baseFam.ID, baseGen.ID, artKey)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load weight audit: %v", err)
	}
	if !found {
		return nil, zip.ErrNotFound("weight audit not found for artifact_key")
	}
	if !strings.EqualFold(existing.WeightSHA256, wantSHA) {
		return nil, (&zip.HTTPError{
			Status: http.StatusConflict,
			Code:   "weight_sha256_mismatch",
			Msg:    fmt.Sprintf("weight_sha256 %q does not match current audited digest %q", wantSHA, existing.WeightSHA256),
		}).With(map[string]any{
			"artifact_key":    existing.ArtifactKey,
			"expected_sha256": existing.WeightSHA256,
			"provided_sha256": wantSHA,
		})
	}
	if in.Confirmed && !existing.SHAVerified {
		return nil, (&zip.HTTPError{
			Status: http.StatusConflict,
			Code:   "audit_receipts_stale",
			Msg:    "cannot confirm release sign-off while one or more checks are stale (measured_sha256 != weight_sha256)",
		}).With(map[string]any{
			"artifact_key":  existing.ArtifactKey,
			"weight_sha256": existing.WeightSHA256,
			"sha_verified":  false,
		})
	}

	nowStr := o.s.State.store.nowUTC().Format(time.RFC3339)
	existing.Confirmed = in.Confirmed
	existing.ConfirmedBy = actor
	existing.ConfirmedAt = nowStr
	if in.Confirmed {
		existing.ConfirmedSHA256 = existing.WeightSHA256
	} else {
		existing.ConfirmedSHA256 = ""
	}
	existing.ConfirmNote = strings.TrimSpace(in.Note)
	existing.UpdatedAt = nowStr
	existing.UpdatedBy = actor
	existing.Status = computeAuditStatus(existing)

	if err := o.s.State.store.upsertWeightAudit(ctx, org, existing); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "persist weight confirmation: %v", err)
	}

	o.publishAuditEvent("audit_confirmed", org, baseFam, baseGen, existing)
	return &WeightAuditOut{
		Visibility: "private_included",
		Audit:      existing,
	}, nil
}

// getReleaseIndex returns the complete flat and lineage-indexed Release Audit
// Matrix across every visible AI species and generation (Zen 1–8 + specialist
// species), combining catalog weights, per-weight audit checks, active leases,
// and confirmation sign-offs while strictly enforcing privacy isolation.
func (o ops) getReleaseIndex(ctx context.Context, in *ReleaseIndexIn) (*ReleaseIndexOut, error) {
	if in == nil {
		in = &ReleaseIndexIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	fams, _, err := o.resolveFamilies(ctx, org, allowPrivate, allowGlobal, allowPrivResearch)
	if err != nil {
		return nil, err
	}
	persistedAudits, err := o.s.State.store.listWeightAudits(ctx, org)
	if err != nil {
		o.s.Log.Warn("zoo: weight audits read degraded", "org", org, "err", err)
		persistedAudits = nil
	}

	// Index persisted audits by (family/gen) -> map[artifact_key]WeightAudit.
	auditsByGen := map[string]map[string]WeightAudit{}
	for _, a := range persistedAudits {
		if !allowPrivResearch && (isZen8Text(a.Generation) || isZen8Text(a.ArtifactKey) || isZen8Text(a.HFRepo) || strings.EqualFold(a.Generation, "ttt")) {
			continue
		}
		if !allowGlobal && isPrivateVisibility(a.Visibility) {
			continue
		}
		if !allowGlobal {
			a = sanitizePublicAudit(a)
		}
		gk := stateKey(a.Family, a.Generation)
		if auditsByGen[gk] == nil {
			auditsByGen[gk] = map[string]WeightAudit{}
		}
		auditsByGen[gk][strings.ToLower(a.ArtifactKey)] = a
	}

	famFilter := strings.ToLower(strings.TrimSpace(firstNonBlank(in.Species, in.Family)))
	statusFilter := strings.ToLower(strings.TrimSpace(in.Status))
	confirmedFilter := strings.ToLower(strings.TrimSpace(in.Confirmed))

	var (
		entries []ReleaseIndexEntry
		groups  []ReleaseIndexGroup
		summary ReleaseIndexSummary
	)
	seenLeases := map[string]bool{}

	for _, f := range fams {
		if famFilter != "" && !strings.EqualFold(f.ID, famFilter) && !strings.EqualFold(f.Species, famFilter) && !strings.EqualFold(f.Name, famFilter) {
			continue
		}
		group := ReleaseIndexGroup{
			Family:     f.ID,
			FamilyName: f.Name,
			Species:    f.Species,
			Entries:    []ReleaseIndexEntry{},
		}
		for _, g := range f.Generations {
			gk := stateKey(f.ID, g.ID)
			genAudits := auditsByGen[gk]
			consumed := map[string]bool{}

			// 1. Catalog formats (merged with persisted audit if present).
			for _, fv := range g.Formats {
				if hasForbiddenTernaryPretender(fv.Format + " " + fv.Precision + " " + fv.Name) {
					continue
				}
				artKey := makeArtifactKey("", fv.Format, fv.HFRepo)
				if artKey == "" {
					continue
				}
				var audit WeightAudit
				if persisted, ok := genAudits[artKey]; ok {
					audit = persisted
					consumed[artKey] = true
				} else {
					audit = baselineAuditFromFormat(f, g, fv, artKey)
				}
				if !entryMatchesFilters(audit, statusFilter, confirmedFilter) {
					continue
				}
				entry := ReleaseIndexEntry{
					Family:         f.ID,
					FamilyName:     f.Name,
					Species:        f.Species,
					Generation:     g.ID,
					GenerationName: g.Name,
					Stage:          g.Stage,
					Visibility:     g.Visibility,
					Audit:          audit,
					Lease:          g.Lease,
					Leases:         g.Leases,
				}
				entries = append(entries, entry)
				group.Entries = append(group.Entries, entry)
				tallyReleaseSummary(&summary, entry, seenLeases)
			}

			// 2. Additional persisted audits (e.g. branch tracks or newly staged repos not yet in baseline formats).
			var extras []WeightAudit
			for k, a := range genAudits {
				if !consumed[k] {
					extras = append(extras, a)
				}
			}
			sort.Slice(extras, func(i, j int) bool { return extras[i].ArtifactKey < extras[j].ArtifactKey })
			for _, audit := range extras {
				if !entryMatchesFilters(audit, statusFilter, confirmedFilter) {
					continue
				}
				entry := ReleaseIndexEntry{
					Family:         f.ID,
					FamilyName:     f.Name,
					Species:        f.Species,
					Generation:     g.ID,
					GenerationName: g.Name,
					Stage:          g.Stage,
					Visibility:     g.Visibility,
					Audit:          audit,
					Lease:          g.Lease,
					Leases:         g.Leases,
				}
				entries = append(entries, entry)
				group.Entries = append(group.Entries, entry)
				tallyReleaseSummary(&summary, entry, seenLeases)
			}
		}
		if len(group.Entries) > 0 {
			groups = append(groups, group)
		}
	}

	if entries == nil {
		entries = []ReleaseIndexEntry{}
	}
	if groups == nil {
		groups = []ReleaseIndexGroup{}
	}
	return &ReleaseIndexOut{
		Visibility: visibilityLabel(allowGlobal),
		Summary:    summary,
		Data:       entries,
		ByLineage:  groups,
		Total:      len(entries),
	}, nil
}

func baselineAuditFromFormat(f FamilySummary, g GenerationRecord, fv FormatVariant, artKey string) WeightAudit {
	gateTotal := g.Gate.GateTotal
	if gateTotal <= 0 {
		gateTotal = 12
	}
	pending := AuditCheck{Status: "pending"}
	a := WeightAudit{
		Family:        f.ID,
		Species:       f.Species,
		Generation:    g.ID,
		ArtifactKey:   artKey,
		Format:        fv.Format,
		HFRepo:        fv.HFRepo,
		HFRevision:    fv.HFRevision,
		HFURL:         firstNonBlank(fv.HFURL, hfURL(fv.HFRepo)),
		HFSHA256Match: false,
		SHAVerified:   false,
		GateProgram:   g.Gate.Program,
		GatesPassed:   0,
		GatesTotal:    gateTotal,
		Visibility:    g.Visibility,
		Checks: WeightAuditChecks{
			Identity:           pending,
			Propaganda:         pending,
			Privacy:            pending,
			Safety:             pending,
			Benchmarks:         pending,
			Performance:        pending,
			ChecksumProvenance: pending,
		},
	}
	a.Status = computeAuditStatus(a)
	return a
}

func entryMatchesFilters(a WeightAudit, statusFilter, confirmedFilter string) bool {
	if statusFilter != "" && !strings.EqualFold(a.Status, statusFilter) {
		return false
	}
	if confirmedFilter != "" {
		want := confirmedFilter == "true" || confirmedFilter == "1" || confirmedFilter == "yes"
		if a.Confirmed != want {
			return false
		}
	}
	return true
}

func tallyReleaseSummary(s *ReleaseIndexSummary, e ReleaseIndexEntry, seenLeases map[string]bool) {
	s.TotalArtifacts++
	if e.Audit.WeightSHA256 != "" {
		s.AuditedArtifacts++
	}
	if e.Audit.Confirmed {
		s.ConfirmedArtifacts++
	}
	switch e.Audit.Status {
	case "ready":
		s.ReadyArtifacts++
	case "stale":
		s.StaleArtifacts++
	case "failing":
		s.FailingArtifacts++
	case "pending":
		s.PendingArtifacts++
	}
	for _, l := range e.Leases {
		if !l.Active {
			continue
		}
		lk := leaseMemKey(l.Family, l.Generation, l.Track)
		if !seenLeases[lk] {
			seenLeases[lk] = true
			s.ActiveLeases++
			if l.Track != "" {
				s.BranchTracks++
			}
		}
	}
}

func (o ops) publishAuditEvent(eventName, org string, fam FamilyCatalogEntry, gen GenerationRecord, audit WeightAudit) {
	vis := audit.Visibility
	if isPrivateVisibility(fam.Visibility) || isPrivateVisibility(gen.Visibility) {
		vis = "private"
	}
	if data, err := json.Marshal(audit); err == nil {
		o.publishEvent(ZooEvent{
			Event:      eventName,
			Org:        org,
			Family:     fam.ID,
			Species:    fam.Species,
			Generation: gen.ID,
			Visibility: vis,
			Data:       data,
		})
	}
}

// ── Durable Store Methods ────────────────────────────────────────────────────

func auditMemKey(family, gen, artKey string) string {
	return strings.ToLower(strings.TrimSpace(family)) + "/" +
		strings.ToLower(strings.TrimSpace(gen)) + "/" +
		strings.ToLower(strings.TrimSpace(artKey))
}

func (s *zooStore) upsertWeightAudit(ctx context.Context, org string, a WeightAudit) error {
	if db := s.dbFor(org); db != nil {
		if err := sqlUpsertWeightAudit(ctx, db, org, a); err != nil {
			return err
		}
		s.syncOrg(org)
		return nil
	}
	s.memMu.Lock()
	defer s.memMu.Unlock()
	if s.memAudits[org] == nil {
		s.memAudits[org] = map[string]WeightAudit{}
	}
	s.memAudits[org][auditMemKey(a.Family, a.Generation, a.ArtifactKey)] = a
	return nil
}

func (s *zooStore) getWeightAudit(ctx context.Context, org, family, gen, artKey string) (WeightAudit, bool, error) {
	if db := s.dbFor(org); db != nil {
		return sqlGetWeightAudit(ctx, db, org, family, gen, artKey)
	}
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	a, ok := s.memAudits[org][auditMemKey(family, gen, artKey)]
	return a, ok, nil
}

func (s *zooStore) listWeightAudits(ctx context.Context, org string) ([]WeightAudit, error) {
	if db := s.dbFor(org); db != nil {
		return sqlListWeightAudits(ctx, db, org)
	}
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	out := make([]WeightAudit, 0, len(s.memAudits[org]))
	for _, a := range s.memAudits[org] {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Family != out[j].Family {
			return out[i].Family < out[j].Family
		}
		if out[i].Generation != out[j].Generation {
			return out[i].Generation < out[j].Generation
		}
		return out[i].ArtifactKey < out[j].ArtifactKey
	})
	return out, nil
}

func (s *zooStore) listWeightAuditsForGen(ctx context.Context, org, family, gen string, allowPrivate bool) []WeightAudit {
	all, err := s.listWeightAudits(ctx, org)
	if err != nil {
		return nil
	}
	var out []WeightAudit
	for _, a := range all {
		if !strings.EqualFold(a.Family, family) || !strings.EqualFold(a.Generation, gen) {
			continue
		}
		if !allowPrivate && isPrivateVisibility(a.Visibility) {
			continue
		}
		if !allowPrivate {
			a = sanitizePublicAudit(a)
		}
		out = append(out, a)
	}
	return out
}

func sqlUpsertWeightAudit(ctx context.Context, db *sql.DB, org string, a WeightAudit) error {
	checksBytes, _ := json.Marshal(a.Checks)
	hfMatch := 0
	if a.HFSHA256Match {
		hfMatch = 1
	}
	shaV := 0
	if a.SHAVerified {
		shaV = 1
	}
	conf := 0
	if a.Confirmed {
		conf = 1
	}
	var decTok, ttft, vram any
	if a.DecodeTokS != nil {
		decTok = *a.DecodeTokS
	}
	if a.TTFTMS != nil {
		ttft = *a.TTFTMS
	}
	if a.PeakVRAMGiB != nil {
		vram = *a.PeakVRAMGiB
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO zoo_weight_audits (
			org, family, species, generation, artifact_key, format, hf_repo, hf_revision,
			weight_sha256, hf_sha256_match, sha_verified, decode_tok_s, ttft_ms, peak_vram_gib,
			gate_program, gates_passed, gates_total, track, visibility, checks_json,
			confirmed, confirmed_by, confirmed_at, confirmed_sha256, confirm_note,
			updated_at, updated_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(org, family, generation, artifact_key) DO UPDATE SET
			species = excluded.species,
			format = excluded.format,
			hf_repo = excluded.hf_repo,
			hf_revision = excluded.hf_revision,
			weight_sha256 = excluded.weight_sha256,
			hf_sha256_match = excluded.hf_sha256_match,
			sha_verified = excluded.sha_verified,
			decode_tok_s = excluded.decode_tok_s,
			ttft_ms = excluded.ttft_ms,
			peak_vram_gib = excluded.peak_vram_gib,
			gate_program = excluded.gate_program,
			gates_passed = excluded.gates_passed,
			gates_total = excluded.gates_total,
			track = excluded.track,
			visibility = excluded.visibility,
			checks_json = excluded.checks_json,
			confirmed = excluded.confirmed,
			confirmed_by = excluded.confirmed_by,
			confirmed_at = excluded.confirmed_at,
			confirmed_sha256 = excluded.confirmed_sha256,
			confirm_note = excluded.confirm_note,
			updated_at = excluded.updated_at,
			updated_by = excluded.updated_by`,
		org, strings.ToLower(a.Family), strings.ToLower(a.Species), strings.ToLower(a.Generation),
		strings.ToLower(a.ArtifactKey), a.Format, a.HFRepo, a.HFRevision,
		a.WeightSHA256, hfMatch, shaV, decTok, ttft, vram,
		a.GateProgram, a.GatesPassed, a.GatesTotal, a.Track, a.Visibility, string(checksBytes),
		conf, a.ConfirmedBy, a.ConfirmedAt, a.ConfirmedSHA256, a.ConfirmNote,
		a.UpdatedAt, a.UpdatedBy,
	)
	return err
}

func scanWeightAudit(scan func(dest ...any) error) (WeightAudit, error) {
	var (
		a                   WeightAudit
		hfMatch, shaV, conf int
		decTok, ttft, vram  sql.NullFloat64
		checksJSON          string
	)
	if err := scan(
		&a.Family, &a.Species, &a.Generation, &a.ArtifactKey, &a.Format, &a.HFRepo, &a.HFRevision,
		&a.WeightSHA256, &hfMatch, &shaV, &decTok, &ttft, &vram,
		&a.GateProgram, &a.GatesPassed, &a.GatesTotal, &a.Track, &a.Visibility, &checksJSON,
		&conf, &a.ConfirmedBy, &a.ConfirmedAt, &a.ConfirmedSHA256, &a.ConfirmNote,
		&a.UpdatedAt, &a.UpdatedBy,
	); err != nil {
		return WeightAudit{}, err
	}
	a.HFURL = hfURL(a.HFRepo)
	a.HFSHA256Match = hfMatch != 0
	a.SHAVerified = shaV != 0
	a.Confirmed = conf != 0
	if decTok.Valid {
		v := decTok.Float64
		a.DecodeTokS = &v
	}
	if ttft.Valid {
		v := ttft.Float64
		a.TTFTMS = &v
	}
	if vram.Valid {
		v := vram.Float64
		a.PeakVRAMGiB = &v
	}
	if checksJSON != "" {
		_ = json.Unmarshal([]byte(checksJSON), &a.Checks)
	}
	a.Status = computeAuditStatus(a)
	return a, nil
}

func sqlGetWeightAudit(ctx context.Context, db *sql.DB, org, family, gen, artKey string) (WeightAudit, bool, error) {
	row := db.QueryRowContext(ctx, `
		SELECT family, species, generation, artifact_key, format, hf_repo, hf_revision,
		       weight_sha256, hf_sha256_match, sha_verified, decode_tok_s, ttft_ms, peak_vram_gib,
		       gate_program, gates_passed, gates_total, track, visibility, checks_json,
		       confirmed, confirmed_by, confirmed_at, confirmed_sha256, confirm_note,
		       updated_at, updated_by
		FROM zoo_weight_audits
		WHERE org = ? AND family = ? AND generation = ? AND artifact_key = ?`,
		org, strings.ToLower(family), strings.ToLower(gen), strings.ToLower(artKey),
	)
	a, err := scanWeightAudit(row.Scan)
	if err == sql.ErrNoRows {
		return WeightAudit{}, false, nil
	}
	if err != nil {
		return WeightAudit{}, false, err
	}
	return a, true, nil
}

func sqlListWeightAudits(ctx context.Context, db *sql.DB, org string) ([]WeightAudit, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT family, species, generation, artifact_key, format, hf_repo, hf_revision,
		       weight_sha256, hf_sha256_match, sha_verified, decode_tok_s, ttft_ms, peak_vram_gib,
		       gate_program, gates_passed, gates_total, track, visibility, checks_json,
		       confirmed, confirmed_by, confirmed_at, confirmed_sha256, confirm_note,
		       updated_at, updated_by
		FROM zoo_weight_audits
		WHERE org = ?
		ORDER BY family ASC, generation ASC, artifact_key ASC`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []WeightAudit{}
	for rows.Next() {
		a, err := scanWeightAudit(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
