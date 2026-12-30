package zoo

// ops_network.go — Canonical Operations & Open Network /v1/zoo/* endpoints:
//   Operations:
//     - GET /v1/zoo/optimizations
//     - GET /v1/zoo/releases
//     - GET /v1/zoo/receipts
//   Open Network:
//     - GET /v1/zoo/network
//     - GET /v1/zoo/contributions
//     - GET /v1/zoo/challenges
//     - GET /v1/zoo/verifications
//     - GET /v1/zoo/rewards
//
// Zero fabricated numbers, zero fake payouts or scores: every record is derived
// from real Science Ledger runs/studies/artifacts, OrgStore tracker/audits, and
// live ChainSnapshot PoAI anchors, with strict Zen 8 public redaction.

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"
)

// ── Operations: Optimizations, Releases, Receipts ────────────────────────────

// OptimizationsIn filters GET /v1/zoo/optimizations.
type OptimizationsIn struct {
	Model          string `json:"model"`
	Domain         string `json:"domain"`
	Study          string `json:"study"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooOptimization projects a real training, evolution, quantization, inference,
// or systems optimization record from the Science Ledger.
type ZooOptimization struct {
	ID         string       `json:"id"`
	Kind       string       `json:"kind"` // run | experiment
	Domain     string       `json:"domain"`
	Model      string       `json:"model,omitempty"`
	Study      string       `json:"study,omitempty"`
	Benchmark  string       `json:"benchmark,omitempty"`
	Outcome    string       `json:"outcome"`
	Completion string       `json:"completion,omitempty"`
	Commit     string       `json:"commit,omitempty"`
	Candidate  string       `json:"candidate,omitempty"`
	Measures   []ZooMeasure `json:"measures"`
	Notes      string       `json:"notes,omitempty"`
	When       string       `json:"when,omitempty"`
	Visibility string       `json:"visibility"`
}

// OptimizationsOut is returned by GET /v1/zoo/optimizations.
type OptimizationsOut struct {
	Visibility string            `json:"visibility"`
	Data       []ZooOptimization `json:"data"`
	Total      int               `json:"total"`
}

// listOptimizations returns recorded model, quantization, evolution, and
// inference optimization runs/experiments from the Science Ledger.
func (o ops) listOptimizations(ctx context.Context, in *OptimizationsIn) (*OptimizationsOut, error) {
	if in == nil {
		in = &OptimizationsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	publicOnly := !allowPrivate
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}

	modelF := strings.ToLower(strings.TrimSpace(in.Model))
	domF := strings.ToLower(strings.TrimSpace(in.Domain))
	studyF := strings.ToLower(strings.TrimSpace(in.Study))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	data := []ZooOptimization{}
	for _, r := range res.Runs {
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.ID) || isZen8Text(r.Study)) {
			continue
		}
		dom := classifyRunDomain(r)
		outcome := classifyRunOutcome(r)
		if dom != "evolution" && dom != "inference" && dom != "training" && dom != "systems" && outcome != "confirmed_improvement" {
			continue
		}
		if modelF != "" && !strings.Contains(strings.ToLower(r.System), modelF) {
			continue
		}
		if domF != "" && !strings.EqualFold(dom, domF) {
			continue
		}
		if studyF != "" && !strings.EqualFold(r.Study, studyF) {
			continue
		}
		notes := r.Notes
		if publicOnly {
			notes = sanitizePublicText(notes)
		}
		if qF != "" {
			hay := strings.ToLower(r.ID + " " + dom + " " + r.System + " " + r.Study + " " + r.Benchmark + " " + notes)
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		measures := slices.Clone(r.Measures)
		if measures == nil {
			measures = []ZooMeasure{}
		}
		data = append(data, ZooOptimization{
			ID:         r.ID,
			Kind:       "run",
			Domain:     dom,
			Model:      r.System,
			Study:      r.Study,
			Benchmark:  r.Benchmark,
			Outcome:    outcome,
			Completion: r.Completion,
			Commit:     r.Commit,
			Candidate:  r.Candidate,
			Measures:   measures,
			Notes:      notes,
			When:       r.When,
			Visibility: r.Visibility,
		})
	}

	for _, e := range res.Experiments {
		if publicOnly && (e.Visibility != "public" || isZen8Text(e.ID) || isZen8Text(e.Subject) || isZen8Text(e.Task) || isZen8Text(e.Project)) {
			continue
		}
		lk := strings.ToLower(e.Kind + " " + e.Task + " " + strings.Join(e.Tags, " "))
		if !containsAny(lk, "optim", "quant", "evolv", "speedup", "latency", "throughput", "qat", "kernel", "tune", "distill") {
			continue
		}
		if modelF != "" && !strings.Contains(strings.ToLower(e.Subject), modelF) {
			continue
		}
		if domF != "" && !strings.EqualFold(e.Kind, domF) {
			continue
		}
		if studyF != "" && !strings.EqualFold(e.Project, studyF) {
			continue
		}
		subj := e.Subject
		task := e.Task
		if publicOnly {
			subj = sanitizePublicText(subj)
			task = sanitizePublicText(task)
		}
		if qF != "" {
			hay := strings.ToLower(e.ID + " " + e.Kind + " " + subj + " " + task + " " + e.Metric)
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		ts := ""
		if e.TS > 0 {
			ts = time.Unix(e.TS, 0).UTC().Format(time.RFC3339)
		}
		data = append(data, ZooOptimization{
			ID:         e.ID,
			Kind:       "experiment",
			Domain:     firstNonBlank(e.Kind, "optimization"),
			Model:      subj,
			Study:      e.Project,
			Outcome:    e.Status,
			Measures:   []ZooMeasure{{Category: "all", Metric: e.Metric, Value: e.Value}},
			Notes:      task,
			When:       ts,
			Visibility: e.Visibility,
		})
	}

	sort.Slice(data, func(i, j int) bool {
		if data[i].When != data[j].When {
			return data[i].When > data[j].When
		}
		return data[i].ID < data[j].ID
	})
	return &OptimizationsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// ReleasesIn filters GET /v1/zoo/releases.
type ReleasesIn struct {
	Family         string `json:"family"`
	Model          string `json:"model"`
	Status         string `json:"status"`
	Certified      string `json:"certified"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooReleaseEntry summarizes derived release certification status for one model.
type ZooReleaseEntry struct {
	ID                  string           `json:"id"`
	Name                string           `json:"name"`
	Family              string           `json:"family"`
	FamilySlug          string           `json:"family_slug"`
	Tier                string           `json:"tier"`
	Status              string           `json:"status"`
	Availability        string           `json:"availability"`
	License             string           `json:"license,omitempty"`
	PairedRequired      bool             `json:"paired_required"`
	Certified           bool             `json:"certified"`
	PublishGateReceipts bool             `json:"publish_gate_receipts"`
	GatesSummary        *ZooGatesSummary `json:"gates_summary,omitempty"`
	HFRepos             []string         `json:"hf_repos,omitempty"`
	ConfirmedAudits     int              `json:"confirmed_audits"`
	Visibility          string           `json:"visibility"`
	UpdatedAt           string           `json:"updated_at,omitempty"`
}

// ReleasesSummary aggregates certified vs in-qualification releases.
type ReleasesSummary struct {
	Total           int `json:"total"`
	Certified       int `json:"certified"`
	InQualification int `json:"in_qualification"`
	ConfirmedAudits int `json:"confirmed_audits"`
}

// ReleasesOut is returned by GET /v1/zoo/releases.
type ReleasesOut struct {
	Visibility string            `json:"visibility"`
	Summary    ReleasesSummary   `json:"summary"`
	Data       []ZooReleaseEntry `json:"data"`
	Total      int               `json:"total"`
}

// listReleases returns model release certification records derived strictly
// from paired G1-G12 gates, matching artifact revision, and publication policy.
// Strictly excludes private Zen 8 on public reads.
func (o ops) listReleases(ctx context.Context, in *ReleasesIn) (*ReleasesOut, error) {
	if in == nil {
		in = &ReleasesIn{}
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
		return nil, err
	}
	audits, _ := o.s.State.store.listWeightAudits(ctx, org)
	confirmedByGen := map[string]int{}
	for _, a := range audits {
		if (!allowPrivate && isPrivateVisibility(a.Visibility)) || (!allowPrivResearch && isZen8Text(a.Generation)) {
			continue
		}
		if a.Confirmed && a.SHAVerified {
			confirmedByGen[strings.ToLower(a.Generation)]++
		}
	}

	famF := strings.ToLower(strings.TrimSpace(in.Family))
	modF := strings.ToLower(strings.TrimSpace(in.Model))
	statusF := strings.ToLower(strings.TrimSpace(in.Status))
	certF := strings.ToLower(strings.TrimSpace(in.Certified))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	data := make([]ZooReleaseEntry, 0, len(records))
	var summary ReleasesSummary
	for _, rec := range records {
		if !allowPrivResearch && isPrivateRecord(rec) {
			continue
		}
		zm := toPublicSafeZooModel(rec, globalPublicOnly)
		if famF != "" && !strings.EqualFold(zm.FamilySlug, famF) && !strings.EqualFold(zm.Family, famF) {
			continue
		}
		if modF != "" && !strings.EqualFold(zm.ID, modF) && !strings.Contains(strings.ToLower(zm.ID), modF) {
			continue
		}
		if statusF != "" && !strings.EqualFold(zm.Status, statusF) {
			continue
		}
		if certF == "true" && !zm.Certified {
			continue
		}
		if certF == "false" && zm.Certified {
			continue
		}
		if qF != "" {
			hay := strings.ToLower(zm.ID + " " + zm.Name + " " + zm.Family + " " + zm.FamilySlug + " " + zm.Status)
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		confAudits := confirmedByGen[strings.ToLower(rec.FamilySlug)]
		if c := confirmedByGen[strings.ToLower(rec.ID)]; c > confAudits {
			confAudits = c
		}
		entry := ZooReleaseEntry{
			ID:                  zm.ID,
			Name:                zm.Name,
			Family:              zm.Family,
			FamilySlug:          zm.FamilySlug,
			Tier:                zm.Tier,
			Status:              zm.Status,
			Availability:        zm.Availability,
			License:             zm.License,
			PairedRequired:      zm.PairedRequired,
			Certified:           zm.Certified,
			PublishGateReceipts: zm.PublishGateReceipts,
			GatesSummary:        zm.GatesSummary,
			HFRepos:             zm.HFRepos,
			ConfirmedAudits:     confAudits,
			Visibility:          zm.Visibility,
			UpdatedAt:           zm.UpdatedAt,
		}
		data = append(data, entry)
		summary.Total++
		if entry.Certified {
			summary.Certified++
		} else {
			summary.InQualification++
		}
		summary.ConfirmedAudits += confAudits
	}
	return &ReleasesOut{
		Visibility: visibilityLabel(allowGlobal),
		Summary:    summary,
		Data:       data,
		Total:      len(data),
	}, nil
}

// ReceiptsIn filters GET /v1/zoo/receipts.
type ReceiptsIn struct {
	Kind           string `json:"kind"` // gate | weight_audit | evidence | artifact | poai_anchor
	Model          string `json:"model"`
	RunID          string `json:"run_id"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooReceipt is one verifiable gate, weight audit, evidence, artifact, or PoAI receipt.
type ZooReceipt struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"` // gate | weight_audit | evidence | artifact | poai_anchor
	Model            string `json:"model,omitempty"`
	Format           string `json:"format,omitempty"`
	Gate             string `json:"gate,omitempty"`
	RunID            string `json:"run_id,omitempty"`
	Status           string `json:"status"`
	SHA256           string `json:"sha256,omitempty"`
	ArtifactRevision string `json:"artifact_revision,omitempty"`
	ReceiptRef       string `json:"receipt_ref,omitempty"`
	TxHash           string `json:"tx_hash,omitempty"`
	ChainID          int64  `json:"chain_id,omitempty"`
	RecordedAt       string `json:"recorded_at,omitempty"`
	Visibility       string `json:"visibility"`
}

// ReceiptsOut is returned by GET /v1/zoo/receipts.
type ReceiptsOut struct {
	Visibility string       `json:"visibility"`
	Data       []ZooReceipt `json:"data"`
	Total      int          `json:"total"`
}

// listReceipts returns verifiable gate receipts (publicly gated behind
// dual-format certification + publish_gate_receipts), weight audit digests,
// Science Ledger evidence/artifact digests, and on-chain PoAI anchors.
func (o ops) listReceipts(ctx context.Context, in *ReceiptsIn) (*ReceiptsOut, error) {
	if in == nil {
		in = &ReceiptsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	publicOnly := !allowPrivate
	globalPublicOnly := !allowGlobal

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	records, _ := o.s.State.tracker.listModels(ctx)
	audits, _ := o.s.State.store.listWeightAudits(ctx, org)
	chainSnap, _ := o.loadChain(ctx)

	kindF := strings.ToLower(strings.TrimSpace(in.Kind))
	modF := strings.ToLower(strings.TrimSpace(in.Model))
	runF := strings.ToLower(strings.TrimSpace(in.RunID))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	seen := map[string]bool{}
	data := []ZooReceipt{}
	add := func(rc ZooReceipt) {
		if rc.ID == "" || seen[rc.ID] {
			return
		}
		if !allowPrivResearch && (isZen8Text(rc.Model) || isZen8Text(rc.RunID) || isZen8Text(rc.ReceiptRef)) {
			return
		}
		if publicOnly && (isPrivateVisibility(rc.Visibility) || isZen8Text(rc.Model) || isZen8Text(rc.RunID) || isZen8Text(rc.ReceiptRef)) {
			return
		}
		if kindF != "" && !strings.EqualFold(rc.Kind, kindF) {
			return
		}
		if modF != "" && !strings.Contains(strings.ToLower(rc.Model), modF) {
			return
		}
		if runF != "" && !strings.EqualFold(rc.RunID, runF) {
			return
		}
		if qF != "" {
			hay := strings.ToLower(rc.ID + " " + rc.Kind + " " + rc.Model + " " + rc.Format + " " + rc.Gate + " " + rc.RunID + " " + rc.SHA256 + " " + rc.ReceiptRef + " " + rc.TxHash)
			if !strings.Contains(hay, qF) {
				return
			}
		}
		seen[rc.ID] = true
		data = append(data, rc)
	}

	// 1. One-gate receipts (strictly certified+published on public/cross-tenant reads; never Zen 8 unless global private research authorized).
	for _, rec := range records {
		if !allowPrivResearch && isPrivateRecord(rec) {
			continue
		}
		var fmts []ZooModelFormat
		if globalPublicOnly {
			fmts, _ = certifiedPublicFormats(rec)
		} else {
			fmts = rec.Formats
		}
		vis := "public"
		if isPrivateRecord(rec) {
			vis = "private"
		}
		for _, f := range fmts {
			for _, g := range f.Gates {
				if g.ReceiptRef == "" && g.MeasuredSHA256 == "" {
					continue
				}
				ref := g.ReceiptRef
				if globalPublicOnly {
					ref = sanitizePublicText(ref)
				}
				add(ZooReceipt{
					ID:               "gate:" + rec.ID + ":" + strings.ToLower(f.Format) + ":" + g.Gate,
					Kind:             "gate",
					Model:            rec.ID,
					Format:           f.Format,
					Gate:             g.Gate,
					Status:           g.Status,
					SHA256:           firstNonBlank(g.MeasuredSHA256, f.CheckpointSHA256),
					ArtifactRevision: firstNonBlank(g.ArtifactRevision, f.ArtifactRevision),
					ReceiptRef:       ref,
					RecordedAt:       g.UpdatedAt,
					Visibility:       vis,
				})
			}
		}
	}

	// 2. Weight audit receipts.
	for _, a := range audits {
		if publicOnly && (isPrivateVisibility(a.Visibility) || isZen8Text(a.Generation) || isZen8Text(a.ArtifactKey)) {
			continue
		}
		if publicOnly {
			a = sanitizePublicAudit(a)
		}
		add(ZooReceipt{
			ID:               "audit:" + a.Family + ":" + a.Generation + ":" + a.ArtifactKey,
			Kind:             "weight_audit",
			Model:            a.Generation,
			Format:           a.Format,
			Status:           a.Status,
			SHA256:           a.WeightSHA256,
			ArtifactRevision: a.HFRevision,
			ReceiptRef:       a.HFURL,
			RecordedAt:       a.UpdatedAt,
			Visibility:       a.Visibility,
		})
	}

	// 3. Science Ledger run evidence & artifact receipts.
	for _, r := range res.Runs {
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.ID)) {
			continue
		}
		for i, ref := range r.EvidenceRefs {
			if strings.TrimSpace(ref) == "" {
				continue
			}
			cleanRef := ref
			if publicOnly {
				cleanRef = sanitizePublicText(cleanRef)
			}
			add(ZooReceipt{
				ID:         "ev:" + r.ID + ":" + trimFloat(float64(i)),
				Kind:       "evidence",
				Model:      r.System,
				RunID:      r.ID,
				Status:     firstNonBlank(r.Completion, "recorded"),
				SHA256:     firstNonBlank(r.StoreDigest, r.DatasetDigest),
				ReceiptRef: cleanRef,
				RecordedAt: r.When,
				Visibility: r.Visibility,
			})
		}
	}
	for _, a := range res.Artifacts {
		if publicOnly && (a.Visibility != "public" || isZen8Text(a.Project) || isZen8Text(a.RunID) || isZen8Text(a.ArtifactID)) {
			continue
		}
		sha := firstNonBlank(a.ContentSHA256, a.SHA256)
		if sha == "" {
			continue
		}
		ts := ""
		if a.ReceivedAt > 0 {
			ts = time.Unix(a.ReceivedAt, 0).UTC().Format(time.RFC3339)
		} else if a.TS > 0 {
			ts = time.Unix(a.TS, 0).UTC().Format(time.RFC3339)
		}
		add(ZooReceipt{
			ID:         "art:" + firstNonBlank(a.ArtifactID, sha),
			Kind:       "artifact",
			RunID:      a.RunID,
			Status:     "recorded",
			SHA256:     sha,
			ReceiptRef: sanitizePublicText(a.Ref),
			RecordedAt: ts,
			Visibility: a.Visibility,
		})
	}

	// 4. On-chain settled PoAI anchor receipts.
	for _, anc := range chainSnap.Anchors {
		add(ZooReceipt{
			ID:         "poai:" + anc.Claim,
			Kind:       "poai_anchor",
			Status:     "settled_on_chain",
			ReceiptRef: anc.Claim,
			TxHash:     anc.Tx,
			ChainID:    anc.ChainID,
			RecordedAt: anc.SettledAt,
			Visibility: "public",
		})
	}

	sort.Slice(data, func(i, j int) bool {
		if data[i].RecordedAt != data[j].RecordedAt {
			return data[i].RecordedAt > data[j].RecordedAt
		}
		return data[i].ID < data[j].ID
	})
	return &ReceiptsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// ── Open Network Endpoints ───────────────────────────────────────────────────

// NetworkEndpoints advertises the canonical open-network sub-endpoints.
type NetworkEndpoints struct {
	Commons       string `json:"commons"`
	Federated     string `json:"federated"`
	Contributions string `json:"contributions"`
	Challenges    string `json:"challenges"`
	Verifications string `json:"verifications"`
	Rewards       string `json:"rewards"`
	Chain         string `json:"chain"`
}

// NetworkOut is returned by GET /v1/zoo/network.
type NetworkOut struct {
	Visibility         string            `json:"visibility"`
	Network            string            `json:"network"`
	ChainID            int64             `json:"chain_id"`
	HanzoChainID       int64             `json:"hanzo_chain_id"`
	Asset              string            `json:"asset"`
	Chain              ChainOverview     `json:"chain"`
	Federated          FederatedOverview `json:"federated"`
	CommonsTotal       int               `json:"commons_total"`
	MemoryBanksTotal   int               `json:"memory_banks_total"`
	ContributionsTotal int               `json:"contributions_total"`
	ChallengesTotal    int               `json:"challenges_total"`
	VerificationsTotal int               `json:"verifications_total"`
	RewardsTotal       int               `json:"rewards_total"`
	Governance         GovernanceLinks   `json:"governance"`
	Endpoints          NetworkEndpoints  `json:"endpoints"`
}

// networkSummary returns the unified Open Intelligence Network overview across
// commons, federated DSO rounds, contributions, challenges, verifications,
// PoAI rewards, and live chain state.
func (o ops) networkSummary(ctx context.Context, in *ScopeIn) (*NetworkOut, error) {
	if in == nil {
		in = &ScopeIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	publicOnly := !allowPrivate
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	models := buildZooModelsScoped(o.loadCatalog(ctx), res, nil, publicOnly, !allowPrivResearch)
	commons := buildCommonsArtifacts(res, models, publicOnly)
	banks := buildMemoryBanks(res, models, publicOnly)
	fed := buildFederated(res, visibilityLabel(allowPrivate))
	audits, _ := o.s.State.store.listWeightAudits(ctx, org)
	cs, cerr := o.loadChain(ctx)

	chainSummary := ChainOverview{
		Status:       "degraded",
		ZooChainID:   zooChainID,
		HanzoChainID: hanzoChainID,
	}
	if cerr == nil || cs.Cached || !cs.FetchedAt.IsZero() {
		if cerr == nil {
			chainSummary.Status = "live"
		}
		if cs.ZooMainnet != nil {
			chainSummary.ZooHeight = cs.ZooMainnet.Height
			chainSummary.ZooHasQuorum = cs.ZooMainnet.HasQuorum
		}
		if cs.HanzoMainnet != nil {
			chainSummary.HanzoHeight = cs.HanzoMainnet.Height
			chainSummary.HanzoHasQuorum = cs.HanzoMainnet.HasQuorum
		}
		if cs.QChain != nil {
			chainSummary.QChainHeight = cs.QChain.Height
		}
		if cs.Quasar != nil {
			chainSummary.QuasarHasQuorum = cs.Quasar.HasQuorum
			chainSummary.StateRoot = cs.Quasar.StateRoot
		}
	}

	contribs := collectContributions(res, commons, cs.Anchors, publicOnly)
	challenges := collectChallenges(res, publicOnly)
	verifications := collectVerifications(res, audits, cs.Anchors, publicOnly)
	rewards := collectRewards(res, cs.Anchors, publicOnly)

	return &NetworkOut{
		Visibility:   visibilityLabel(allowPrivate),
		Network:      ScopeZooNetwork,
		ChainID:      zooChainID,
		HanzoChainID: hanzoChainID,
		Asset:        "ZOO",
		Chain:        chainSummary,
		Federated: FederatedOverview{
			Mode:           fed.Mode,
			RecordedRounds: fed.TotalRounds,
			Specs:          []string{"ZIP-0410", "ZIP-0423"},
			GovernanceURL:  zipsGovernanceURL,
		},
		CommonsTotal:       len(commons),
		MemoryBanksTotal:   len(banks),
		ContributionsTotal: len(contribs),
		ChallengesTotal:    len(challenges),
		VerificationsTotal: len(verifications),
		RewardsTotal:       len(rewards),
		Governance:         liveGovernanceLinks(),
		Endpoints: NetworkEndpoints{
			Commons:       "/v1/zoo/commons",
			Federated:     "/v1/zoo/federated",
			Contributions: "/v1/zoo/contributions",
			Challenges:    "/v1/zoo/challenges",
			Verifications: "/v1/zoo/verifications",
			Rewards:       "/v1/zoo/rewards",
			Chain:         "/v1/zoo/chain",
		},
	}, nil
}

// ContributionsIn filters GET /v1/zoo/contributions.
type ContributionsIn struct {
	Kind           string `json:"kind"` // run | commons | poai_anchor
	Contributor    string `json:"contributor"`
	Domain         string `json:"domain"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooContribution represents one open-network scientific, commons, or on-chain contribution.
type ZooContribution struct {
	ID               string   `json:"id"`
	Kind             string   `json:"kind"` // run | commons | poai_anchor
	Title            string   `json:"title"`
	Contributor      string   `json:"contributor"`
	Domain           string   `json:"domain,omitempty"`
	Model            string   `json:"model,omitempty"`
	Study            string   `json:"study,omitempty"`
	Outcome          string   `json:"outcome,omitempty"`
	ScientificCredit int      `json:"scientific_credit"`
	ArtifactSHA256   string   `json:"artifact_sha256,omitempty"`
	TxHash           string   `json:"tx_hash,omitempty"`
	EvidenceRefs     []string `json:"evidence_refs,omitempty"`
	CreatedAt        string   `json:"created_at,omitempty"`
	Visibility       string   `json:"visibility"`
}

// ContributionsOut is returned by GET /v1/zoo/contributions.
type ContributionsOut struct {
	Visibility string            `json:"visibility"`
	Data       []ZooContribution `json:"data"`
	Total      int               `json:"total"`
}

func collectContributions(res ResearchData, commons []CommonsArtifact, anchors []PoAIAnchor, publicOnly bool) []ZooContribution {
	out := []ZooContribution{}
	for _, r := range res.Runs {
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.ID) || isZen8Text(r.Study)) {
			continue
		}
		outcome := classifyRunOutcome(r)
		credit := 0
		if outcome == "confirmed_improvement" || outcome == "falsified" {
			credit = 1
		}
		contrib := r.By
		if publicOnly {
			contrib = sanitizePublicCreator(contrib, "hanzo-research")
		} else if contrib == "" {
			contrib = "hanzo-research"
		}
		refs := slices.Clone(r.EvidenceRefs)
		if publicOnly {
			for i := range refs {
				refs[i] = sanitizePublicText(refs[i])
			}
		}
		out = append(out, ZooContribution{
			ID:               "contrib-run-" + r.ID,
			Kind:             "run",
			Title:            firstNonBlank(r.Benchmark, r.Study, r.ID),
			Contributor:      contrib,
			Domain:           classifyRunDomain(r),
			Model:            r.System,
			Study:            r.Study,
			Outcome:          outcome,
			ScientificCredit: credit,
			ArtifactSHA256:   firstNonBlank(r.StoreDigest, r.DatasetDigest),
			EvidenceRefs:     refs,
			CreatedAt:        r.When,
			Visibility:       r.Visibility,
		})
	}
	for _, c := range commons {
		if publicOnly && (c.Scope != ScopeZooNetwork || isZen8Text(c.ID) || isZen8Text(c.Name)) {
			continue
		}
		out = append(out, ZooContribution{
			ID:             "contrib-commons-" + c.ID,
			Kind:           "commons",
			Title:          c.Name,
			Contributor:    c.Creator,
			Domain:         c.Kind,
			Outcome:        c.VerificationStatus,
			ArtifactSHA256: c.ArtifactSHA256,
			Visibility:     "public",
		})
	}
	for _, a := range anchors {
		out = append(out, ZooContribution{
			ID:               "contrib-poai-" + a.Claim,
			Kind:             "poai_anchor",
			Title:            "PoAI settled claim " + a.Claim,
			Contributor:      a.Provider,
			Domain:           "poai",
			Outcome:          "settled_on_chain",
			ScientificCredit: 1,
			TxHash:           a.Tx,
			CreatedAt:        a.SettledAt,
			Visibility:       "public",
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// listContributions returns verified scientific, commons, and on-chain PoAI contributions.
func (o ops) listContributions(ctx context.Context, in *ContributionsIn) (*ContributionsOut, error) {
	if in == nil {
		in = &ContributionsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	publicOnly := !allowPrivate
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	models := buildZooModelsScoped(o.loadCatalog(ctx), res, nil, publicOnly, !allowPrivResearch)
	commons := buildCommonsArtifacts(res, models, publicOnly)
	cs, _ := o.loadChain(ctx)

	all := collectContributions(res, commons, cs.Anchors, publicOnly)
	kindF := strings.ToLower(strings.TrimSpace(in.Kind))
	whoF := strings.ToLower(strings.TrimSpace(in.Contributor))
	domF := strings.ToLower(strings.TrimSpace(in.Domain))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	data := make([]ZooContribution, 0, len(all))
	for _, c := range all {
		if kindF != "" && !strings.EqualFold(c.Kind, kindF) {
			continue
		}
		if whoF != "" && !strings.Contains(strings.ToLower(c.Contributor), whoF) {
			continue
		}
		if domF != "" && !strings.EqualFold(c.Domain, domF) {
			continue
		}
		if qF != "" {
			hay := strings.ToLower(c.ID + " " + c.Title + " " + c.Contributor + " " + c.Domain + " " + c.Model + " " + c.Study)
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		data = append(data, c)
	}
	return &ContributionsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// ChallengesIn filters GET /v1/zoo/challenges.
type ChallengesIn struct {
	Status         string `json:"status"`
	Domain         string `json:"domain"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooChallenge projects an open scientific challenge or benchmark evaluation track.
type ZooChallenge struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind"` // study | benchmark
	Title         string   `json:"title"`
	Question      string   `json:"question,omitempty"`
	Domain        string   `json:"domain,omitempty"`
	Status        string   `json:"status"` // open | answered | active
	Submissions   int      `json:"submissions"`
	VerifiedRuns  int      `json:"verified_runs"`
	Benchmarks    []string `json:"benchmarks"`
	GovernanceURL string   `json:"governance_url"`
	When          string   `json:"when,omitempty"`
	Visibility    string   `json:"visibility"`
}

// ChallengesOut is returned by GET /v1/zoo/challenges.
type ChallengesOut struct {
	Visibility string         `json:"visibility"`
	Data       []ZooChallenge `json:"data"`
	Total      int            `json:"total"`
}

func collectChallenges(res ResearchData, publicOnly bool) []ZooChallenge {
	studyRuns := map[string]int{}
	studyVerified := map[string]int{}
	studyBench := map[string]map[string]bool{}
	benchRuns := map[string]int{}
	for _, r := range res.Runs {
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.Study) || isZen8Text(r.Benchmark)) {
			continue
		}
		if r.Study != "" {
			studyRuns[r.Study]++
			if r.Completion == "complete" {
				studyVerified[r.Study]++
			}
			if r.Benchmark != "" {
				if studyBench[r.Study] == nil {
					studyBench[r.Study] = map[string]bool{}
				}
				studyBench[r.Study][r.Benchmark] = true
			}
		}
		if r.Benchmark != "" {
			benchRuns[r.Benchmark]++
		}
	}

	out := []ZooChallenge{}
	for _, s := range res.Studies {
		if publicOnly && (isZen8Text(s.ID) || isZen8Text(s.Project) || isZen8Text(s.Title)) {
			continue
		}
		title, q := s.Title, s.Question
		if publicOnly {
			title = sanitizePublicText(title)
			q = sanitizePublicText(q)
		}
		st := "open"
		if strings.TrimSpace(s.Finding) != "" {
			st = "answered"
		}
		out = append(out, ZooChallenge{
			ID:            "challenge-study-" + s.ID,
			Kind:          "study",
			Title:         firstNonBlank(title, s.ID),
			Question:      q,
			Domain:        firstNonBlank(s.Project, "science"),
			Status:        st,
			Submissions:   studyRuns[s.ID],
			VerifiedRuns:  studyVerified[s.ID],
			Benchmarks:    sortedKeys(studyBench[s.ID]),
			GovernanceURL: zipsGovernanceURL,
			When:          s.When,
			Visibility:    "public",
		})
	}
	for _, b := range res.Benchmarks {
		if publicOnly && (isZen8Text(b.ID) || isZen8Text(b.Title)) {
			continue
		}
		title, notes := b.Title, b.Notes
		if publicOnly {
			title = sanitizePublicText(title)
			notes = sanitizePublicText(notes)
		}
		out = append(out, ZooChallenge{
			ID:            "challenge-bench-" + b.ID,
			Kind:          "benchmark",
			Title:         firstNonBlank(title, b.ID),
			Question:      notes,
			Domain:        "benchmark",
			Status:        "active",
			Submissions:   benchRuns[b.ID],
			VerifiedRuns:  benchRuns[b.ID],
			Benchmarks:    []string{b.ID},
			GovernanceURL: zipsGovernanceURL,
			When:          b.When,
			Visibility:    "public",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// listChallenges returns open scientific challenges and benchmark tracks
// grounded in live Science Ledger studies and benchmarks.
func (o ops) listChallenges(ctx context.Context, in *ChallengesIn) (*ChallengesOut, error) {
	if in == nil {
		in = &ChallengesIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	all := collectChallenges(res, !allowPrivate)

	statusF := strings.ToLower(strings.TrimSpace(in.Status))
	domF := strings.ToLower(strings.TrimSpace(in.Domain))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	data := make([]ZooChallenge, 0, len(all))
	for _, ch := range all {
		if statusF != "" && !strings.EqualFold(ch.Status, statusF) {
			continue
		}
		if domF != "" && !strings.EqualFold(ch.Domain, domF) {
			continue
		}
		if qF != "" {
			hay := strings.ToLower(ch.ID + " " + ch.Title + " " + ch.Question + " " + ch.Domain)
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		data = append(data, ch)
	}
	return &ChallengesOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// VerificationsIn filters GET /v1/zoo/verifications.
type VerificationsIn struct {
	Kind           string `json:"kind"` // weight_audit | run_provenance | replication | poai_anchor
	Status         string `json:"status"`
	Model          string `json:"model"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooVerification represents one independent audit, provenance check, replication, or PoAI verification.
type ZooVerification struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"` // weight_audit | run_provenance | replication | poai_anchor
	Model           string   `json:"model,omitempty"`
	RunID           string   `json:"run_id,omitempty"`
	Status          string   `json:"status"` // verified | pending | failed | stale | falsified
	SHAVerified     *bool    `json:"sha_verified,omitempty"`
	ProvenanceClean *bool    `json:"provenance_clean,omitempty"`
	HoldoutBlind    *bool    `json:"holdout_blind,omitempty"`
	ArtifactSHA256  string   `json:"artifact_sha256,omitempty"`
	EvidenceRefs    []string `json:"evidence_refs,omitempty"`
	Verifier        string   `json:"verifier,omitempty"`
	VerifiedAt      string   `json:"verified_at,omitempty"`
	Visibility      string   `json:"visibility"`
}

// VerificationsOut is returned by GET /v1/zoo/verifications.
type VerificationsOut struct {
	Visibility string            `json:"visibility"`
	Data       []ZooVerification `json:"data"`
	Total      int               `json:"total"`
}

func collectVerifications(res ResearchData, audits []WeightAudit, anchors []PoAIAnchor, publicOnly bool) []ZooVerification {
	out := []ZooVerification{}
	for _, a := range audits {
		if publicOnly && (isPrivateVisibility(a.Visibility) || isZen8Text(a.Generation) || isZen8Text(a.ArtifactKey)) {
			continue
		}
		if publicOnly {
			a = sanitizePublicAudit(a)
		}
		st := "pending"
		switch {
		case a.Status == "stale" || !a.SHAVerified:
			st = "stale"
		case a.Status == "fail":
			st = "failed"
		case a.Confirmed && a.SHAVerified:
			st = "verified"
		}
		shaV := a.SHAVerified
		verifier := firstNonBlank(a.ConfirmedBy, a.UpdatedBy)
		if publicOnly {
			verifier = sanitizePublicCreator(verifier, "hanzo-research")
		}
		out = append(out, ZooVerification{
			ID:             "ver-audit-" + a.Family + "-" + a.Generation + "-" + a.ArtifactKey,
			Kind:           "weight_audit",
			Model:          a.Generation,
			Status:         st,
			SHAVerified:    &shaV,
			ArtifactSHA256: a.WeightSHA256,
			Verifier:       verifier,
			VerifiedAt:     firstNonBlank(a.ConfirmedAt, a.UpdatedAt),
			Visibility:     a.Visibility,
		})
	}
	for _, r := range res.Runs {
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.ID)) {
			continue
		}
		if r.ProvenanceClean == nil && r.HoldoutBlind == nil && r.ReplicatedFrom == "" && len(r.EvidenceRefs) == 0 {
			continue
		}
		kind := "run_provenance"
		if r.ReplicatedFrom != "" {
			kind = "replication"
		}
		outcome := classifyRunOutcome(r)
		st := "pending"
		switch {
		case outcome == "falsified":
			st = "falsified"
		case r.ProvenanceClean != nil && !*r.ProvenanceClean:
			st = "failed"
		case r.Completion == "complete" && (r.ProvenanceClean == nil || *r.ProvenanceClean):
			st = "verified"
		}
		refs := slices.Clone(r.EvidenceRefs)
		verifier := r.By
		if publicOnly {
			verifier = sanitizePublicCreator(verifier, "hanzo-research")
			for i := range refs {
				refs[i] = sanitizePublicText(refs[i])
			}
		}
		out = append(out, ZooVerification{
			ID:              "ver-run-" + r.ID,
			Kind:            kind,
			Model:           r.System,
			RunID:           r.ID,
			Status:          st,
			ProvenanceClean: r.ProvenanceClean,
			HoldoutBlind:    r.HoldoutBlind,
			ArtifactSHA256:  firstNonBlank(r.StoreDigest, r.DatasetDigest),
			EvidenceRefs:    refs,
			Verifier:        verifier,
			VerifiedAt:      firstNonBlank(r.Ended, r.When),
			Visibility:      r.Visibility,
		})
	}
	for _, anc := range anchors {
		out = append(out, ZooVerification{
			ID:             "ver-poai-" + anc.Claim,
			Kind:           "poai_anchor",
			Status:         "verified",
			ArtifactSHA256: anc.Claim,
			EvidenceRefs:   []string{anc.Tx},
			Verifier:       "hanzo-chain-poai",
			VerifiedAt:     anc.SettledAt,
			Visibility:     "public",
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].VerifiedAt != out[j].VerifiedAt {
			return out[i].VerifiedAt > out[j].VerifiedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// listVerifications returns independent weight audit, provenance, replication,
// and on-chain PoAI verification records.
func (o ops) listVerifications(ctx context.Context, in *VerificationsIn) (*VerificationsOut, error) {
	if in == nil {
		in = &VerificationsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	audits, _ := o.s.State.store.listWeightAudits(ctx, org)
	cs, _ := o.loadChain(ctx)
	all := collectVerifications(res, audits, cs.Anchors, !allowPrivate)

	kindF := strings.ToLower(strings.TrimSpace(in.Kind))
	statusF := strings.ToLower(strings.TrimSpace(in.Status))
	modF := strings.ToLower(strings.TrimSpace(in.Model))

	data := make([]ZooVerification, 0, len(all))
	for _, v := range all {
		if kindF != "" && !strings.EqualFold(v.Kind, kindF) {
			continue
		}
		if statusF != "" && !strings.EqualFold(v.Status, statusF) {
			continue
		}
		if modF != "" && !strings.Contains(strings.ToLower(v.Model), modF) {
			continue
		}
		data = append(data, v)
	}
	return &VerificationsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// RewardsIn filters GET /v1/zoo/rewards.
type RewardsIn struct {
	Status         string `json:"status"` // settled_on_chain | ledger_recorded
	Kind           string `json:"kind"`   // poai_anchor | confirmed_improvement | falsification
	Recipient      string `json:"recipient"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooRewardEntry represents one settled on-chain PoAI reward or recorded scientific credit entry.
type ZooRewardEntry struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`              // poai_anchor | confirmed_improvement | falsification
	SettlementStatus string `json:"settlement_status"` // settled_on_chain | ledger_recorded
	Recipient        string `json:"recipient"`
	Provider         string `json:"provider,omitempty"`
	Asset            string `json:"asset"`
	ChainID          int64  `json:"chain_id"`
	UserWei          string `json:"user_wei,omitempty"`
	ProviderWei      string `json:"provider_wei,omitempty"`
	ScientificCredit int    `json:"scientific_credit"`
	CreatorShareBPS  int    `json:"creator_share_bps"`
	ProtocolShareBPS int    `json:"protocol_share_bps"`
	RunID            string `json:"run_id,omitempty"`
	Claim            string `json:"claim,omitempty"`
	TxHash           string `json:"tx_hash,omitempty"`
	SettledAt        string `json:"settled_at,omitempty"`
	Visibility       string `json:"visibility"`
}

// RewardsOut is returned by GET /v1/zoo/rewards.
type RewardsOut struct {
	Visibility       string           `json:"visibility"`
	Asset            string           `json:"asset"`
	ChainID          int64            `json:"chain_id"`
	CreatorShareBPS  int              `json:"creator_share_bps"`
	ProtocolShareBPS int              `json:"protocol_share_bps"`
	SettledOnChain   int              `json:"settled_on_chain"`
	LedgerRecorded   int              `json:"ledger_recorded"`
	Data             []ZooRewardEntry `json:"data"`
	Total            int              `json:"total"`
}

func collectRewards(res ResearchData, anchors []PoAIAnchor, publicOnly bool) []ZooRewardEntry {
	out := []ZooRewardEntry{}
	for _, a := range anchors {
		out = append(out, ZooRewardEntry{
			ID:               "rew-poai-" + a.Claim,
			Kind:             "poai_anchor",
			SettlementStatus: "settled_on_chain",
			Recipient:        a.User,
			Provider:         a.Provider,
			Asset:            "ZOO",
			ChainID:          a.ChainID,
			UserWei:          a.UserWei,
			ProviderWei:      a.ProviderWei,
			ScientificCredit: 1,
			CreatorShareBPS:  defaultCreatorBPS,
			ProtocolShareBPS: defaultProtoBPS,
			Claim:            a.Claim,
			TxHash:           a.Tx,
			SettledAt:        a.SettledAt,
			Visibility:       "public",
		})
	}
	for _, r := range res.Runs {
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.ID)) {
			continue
		}
		outcome := classifyRunOutcome(r)
		kind := ""
		switch outcome {
		case "confirmed_improvement":
			kind = "confirmed_improvement"
		case "falsified":
			kind = "falsification"
		default:
			continue
		}
		recip := r.By
		if publicOnly {
			recip = sanitizePublicCreator(recip, "hanzo-research")
		} else if recip == "" {
			recip = "hanzo-research"
		}
		out = append(out, ZooRewardEntry{
			ID:               "rew-run-" + r.ID,
			Kind:             kind,
			SettlementStatus: "ledger_recorded",
			Recipient:        recip,
			Asset:            "ZOO",
			ChainID:          zooChainID,
			ScientificCredit: 1,
			CreatorShareBPS:  defaultCreatorBPS,
			ProtocolShareBPS: defaultProtoBPS,
			RunID:            r.ID,
			SettledAt:        firstNonBlank(r.Ended, r.When),
			Visibility:       r.Visibility,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SettledAt != out[j].SettledAt {
			return out[i].SettledAt > out[j].SettledAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// listRewards returns settled on-chain PoAI rewards and Science Ledger
// scientific credit entries (crediting both confirmed improvements and
// falsifications without fabricating token payouts).
func (o ops) listRewards(ctx context.Context, in *RewardsIn) (*RewardsOut, error) {
	if in == nil {
		in = &RewardsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	cs, _ := o.loadChain(ctx)
	all := collectRewards(res, cs.Anchors, !allowPrivate)

	statusF := strings.ToLower(strings.TrimSpace(in.Status))
	kindF := strings.ToLower(strings.TrimSpace(in.Kind))
	recipF := strings.ToLower(strings.TrimSpace(in.Recipient))

	data := make([]ZooRewardEntry, 0, len(all))
	settled, recorded := 0, 0
	for _, rw := range all {
		if statusF != "" && !strings.EqualFold(rw.SettlementStatus, statusF) {
			continue
		}
		if kindF != "" && !strings.EqualFold(rw.Kind, kindF) {
			continue
		}
		if recipF != "" && !strings.Contains(strings.ToLower(rw.Recipient), recipF) {
			continue
		}
		if rw.SettlementStatus == "settled_on_chain" {
			settled++
		} else {
			recorded++
		}
		data = append(data, rw)
	}
	return &RewardsOut{
		Visibility:       visibilityLabel(allowPrivate),
		Asset:            "ZOO",
		ChainID:          zooChainID,
		CreatorShareBPS:  defaultCreatorBPS,
		ProtocolShareBPS: defaultProtoBPS,
		SettledOnChain:   settled,
		LedgerRecorded:   recorded,
		Data:             data,
		Total:            len(data),
	}, nil
}
