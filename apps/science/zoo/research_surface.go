package zoo

// research_surface.go — Canonical Research & Model-Subresource /v1/zoo/* endpoints:
//   - GET /v1/zoo/models/:id/lineage
//   - GET /v1/zoo/models/:id/artifacts
//   - GET /v1/zoo/hypotheses
//   - GET /v1/zoo/experiments
//   - GET /v1/zoo/evaluations
//   - GET /v1/zoo/benchmarks
//   - GET /v1/zoo/papers
//   - GET /v1/zoo/claims
//   - GET /v1/zoo/replications
//
// Every endpoint reads strictly from real backend state (Science Ledger
// ResearchData, OrgStore tracker/audits, and live catalog), returns honest
// empty slices when no records exist, and enforces strict Zen 8 public redaction.

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"zap-proto.io/zip"
)

// ── Model Lineage & Artifacts Subresources ───────────────────────────────────

// ModelLineageOut is returned by GET /v1/zoo/models/:id/lineage.
// On public reads of private research models (Zen 8), MarshalJSON emits ONLY
// {id, name, status: "private_research", availability}.
type ModelLineageOut struct {
	Visibility   string              `json:"visibility"`
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Family       string              `json:"family,omitempty"`
	Status       string              `json:"status"`
	Availability string              `json:"availability"`
	Provenance   *ZooModelProvenance `json:"provenance,omitempty"`
	Specimen     *ZooSpecimenOut     `json:"specimen,omitempty"`
	Ancestors    *ZooAncestorsOut    `json:"ancestors,omitempty"`
	Descendants  *ZooDescendantsOut  `json:"descendants,omitempty"`
	redacted     bool
}

// MarshalJSON strictly limits public wire output for private research models
// (Zen 8) to {id, name, status: "private_research", availability}.
func (o ModelLineageOut) MarshalJSON() ([]byte, error) {
	if o.redacted {
		avail := strings.TrimSpace(o.Availability)
		if avail == "" {
			avail = publicRedactedAvailability(o.ID, "")
		}
		return json.Marshal(struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Status       string `json:"status"`
			Availability string `json:"availability"`
		}{
			ID:           o.ID,
			Name:         o.Name,
			Status:       "private_research",
			Availability: avail,
		})
	}
	type alias ModelLineageOut
	return json.Marshal(alias(o))
}

// ModelArtifactEntry describes one real persisted or observed artifact bound to a model.
type ModelArtifactEntry struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"` // format | weight_audit | research_artifact | hf_repo
	Format           string `json:"format,omitempty"`
	Label            string `json:"label,omitempty"`
	Role             string `json:"role,omitempty"`
	HFRepo           string `json:"hf_repo,omitempty"`
	HFURL            string `json:"hf_url,omitempty"`
	ArtifactRevision string `json:"artifact_revision,omitempty"`
	SHA256           string `json:"sha256,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	GatesPassed      int    `json:"gates_passed,omitempty"`
	GatesTotal       int    `json:"gates_total,omitempty"`
	Certified        bool   `json:"certified,omitempty"`
	Confirmed        bool   `json:"confirmed,omitempty"`
	RunID            string `json:"run_id,omitempty"`
	Visibility       string `json:"visibility"`
	UpdatedAt        string `json:"updated_at,omitempty"`
}

// ModelArtifactsOut is returned by GET /v1/zoo/models/:id/artifacts.
// On public reads of private research models (Zen 8), MarshalJSON emits ONLY
// {id, name, status: "private_research", availability}.
type ModelArtifactsOut struct {
	Visibility   string               `json:"visibility"`
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	Family       string               `json:"family,omitempty"`
	Status       string               `json:"status"`
	Availability string               `json:"availability"`
	Certified    bool                 `json:"certified"`
	Data         []ModelArtifactEntry `json:"data"`
	Total        int                  `json:"total"`
	redacted     bool
}

// MarshalJSON strictly limits public wire output for private research models
// (Zen 8) to {id, name, status: "private_research", availability}.
func (o ModelArtifactsOut) MarshalJSON() ([]byte, error) {
	if o.redacted {
		avail := strings.TrimSpace(o.Availability)
		if avail == "" {
			avail = publicRedactedAvailability(o.ID, "")
		}
		return json.Marshal(struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Status       string `json:"status"`
			Availability string `json:"availability"`
		}{
			ID:           o.ID,
			Name:         o.Name,
			Status:       "private_research",
			Availability: avail,
		})
	}
	type alias ModelArtifactsOut
	return json.Marshal(alias(o))
}

// getModelLineage returns provenance, upstream ancestors, and downstream
// descendants for one model ID. Strictly redacts private Zen 8 on public reads.
func (o ops) getModelLineage(ctx context.Context, in *ModelIDIn) (*ModelLineageOut, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("model id is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	wantID := strings.TrimSpace(in.ID)
	if decoded, derr := url.PathUnescape(wantID); derr == nil && decoded != "" {
		wantID = decoded
	}

	rec, hasRec, _ := o.s.State.tracker.getModel(ctx, wantID)
	if !allowPrivResearch && ((hasRec && isPrivateRecord(rec)) || isPrivateModelID(wantID)) {
		id := wantID
		name := "Zen 8"
		if hasRec {
			id = rec.ID
			name = rec.Name
		}
		return &ModelLineageOut{
			ID:           id,
			Name:         name,
			Status:       "private_research",
			Availability: publicRedactedAvailability(id, rec.FamilySlug),
			redacted:     true,
		}, nil
	}

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	catalog := o.loadCatalog(ctx)
	g := buildSpecimenGraphScoped(catalog, res, !allowPrivate, !allowPrivResearch)
	node, hasSpec := g.lookup(wantID)

	if !hasRec && !hasSpec {
		return nil, zip.ErrNotFound("model not found")
	}

	recPublicOnly := !allowGlobal || (!allowPrivResearch && hasRec && isPrivateRecord(rec))
	out := &ModelLineageOut{
		Visibility: visibilityLabel(!recPublicOnly),
		ID:         wantID,
	}
	if hasRec {
		zm := toPublicSafeZooModel(rec, recPublicOnly)
		out.ID = zm.ID
		out.Name = zm.Name
		out.Family = zm.Family
		out.Status = zm.Status
		out.Availability = zm.Availability
		out.Provenance = buildProvenance(rec, recPublicOnly)
	}
	if hasSpec {
		sp := node.out
		if out.Name == "" {
			out.ID = sp.ID
			out.Name = sp.Name
			out.Family = sp.Family
			out.Status = sp.Status
			out.Availability = "Open weights"
		}
		anc := g.walkAncestors(sp.ID)
		desc := g.walkDescendants(sp.ID, "")
		out.Specimen = &sp
		out.Ancestors = &anc
		out.Descendants = &desc
	}
	return out, nil
}

// getModelArtifacts returns verified formats, weight audits, HF repositories,
// and linked Science Ledger artifacts for one model ID. Strictly redacts
// private Zen 8 on public reads.
func (o ops) getModelArtifacts(ctx context.Context, in *ModelIDIn) (*ModelArtifactsOut, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("model id is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	publicOnly := !allowPrivate
	wantID := strings.TrimSpace(in.ID)
	if decoded, derr := url.PathUnescape(wantID); derr == nil && decoded != "" {
		wantID = decoded
	}

	rec, hasRec, _ := o.s.State.tracker.getModel(ctx, wantID)
	if !allowPrivResearch && ((hasRec && isPrivateRecord(rec)) || isPrivateModelID(wantID)) {
		id := wantID
		name := "Zen 8"
		if hasRec {
			id = rec.ID
			name = rec.Name
		}
		return &ModelArtifactsOut{
			ID:           id,
			Name:         name,
			Status:       "private_research",
			Availability: publicRedactedAvailability(id, rec.FamilySlug),
			redacted:     true,
		}, nil
	}

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	overrides, _ := o.s.State.store.listOverrides(ctx, org)
	observed := buildZooModelsScoped(o.loadCatalog(ctx), res, overrides, publicOnly, !allowPrivResearch)
	var obsMatch *ZooModel
	for i := range observed {
		if strings.EqualFold(observed[i].ID, wantID) {
			cp := observed[i]
			obsMatch = &cp
			break
		}
	}
	if !hasRec && obsMatch == nil {
		return nil, zip.ErrNotFound("model not found")
	}

	recPublicOnly := !allowGlobal || (!allowPrivResearch && hasRec && isPrivateRecord(rec))
	out := &ModelArtifactsOut{
		Visibility: visibilityLabel(!recPublicOnly),
		ID:         wantID,
		Data:       []ModelArtifactEntry{},
	}
	seen := map[string]bool{}
	add := func(e ModelArtifactEntry) {
		if e.ID == "" || seen[e.ID] {
			return
		}
		seen[e.ID] = true
		out.Data = append(out.Data, e)
	}

	var genSlug string
	if hasRec {
		zm := toPublicSafeZooModel(rec, recPublicOnly)
		out.ID = zm.ID
		out.Name = zm.Name
		out.Family = zm.Family
		out.Status = zm.Status
		out.Availability = zm.Availability
		out.Certified = zm.Certified
		genSlug = rec.FamilySlug

		// Public reads ONLY expose certified formats when editorial publish_gate_receipts is enabled.
		for _, f := range zm.Formats {
			add(ModelArtifactEntry{
				ID:               "fmt:" + rec.ID + ":" + strings.ToLower(f.Format),
				Kind:             "format",
				Format:           f.Format,
				Label:            f.Label,
				Role:             f.Role,
				HFRepo:           f.HFRepo,
				HFURL:            hfURL(f.HFRepo),
				ArtifactRevision: f.ArtifactRevision,
				SHA256:           f.CheckpointSHA256,
				GatesPassed:      f.GatesPassed,
				GatesTotal:       f.GatesTotal,
				Certified:        f.Certified,
				Visibility:       zm.Visibility,
				UpdatedAt:        f.UpdatedAt,
			})
		}
		for _, repo := range zm.HFRepos {
			if strings.TrimSpace(repo) == "" {
				continue
			}
			add(ModelArtifactEntry{
				ID:         "hf:" + strings.ToLower(strings.TrimSpace(repo)),
				Kind:       "hf_repo",
				HFRepo:     repo,
				HFURL:      hfURL(repo),
				Visibility: zm.Visibility,
				UpdatedAt:  zm.UpdatedAt,
			})
		}
	} else if obsMatch != nil {
		out.ID = obsMatch.ID
		out.Name = obsMatch.Name
		out.Family = obsMatch.Family
		out.Status = obsMatch.Status
		out.Availability = obsMatch.Availability
		out.Certified = obsMatch.Certified
	}

	// Join durable weight audits matching this model or generation.
	if audits, aerr := o.s.State.store.listWeightAudits(ctx, org); aerr == nil {
		for _, a := range audits {
			if publicOnly && (isPrivateVisibility(a.Visibility) || isZen8Text(a.Generation) || isZen8Text(a.ArtifactKey) || isZen8Text(a.HFRepo)) {
				continue
			}
			match := strings.EqualFold(a.Generation, out.ID) ||
				(genSlug != "" && strings.EqualFold(a.Generation, genSlug)) ||
				strings.Contains(strings.ToLower(a.ArtifactKey), strings.ToLower(out.ID)) ||
				strings.Contains(strings.ToLower(a.HFRepo), strings.ToLower(out.ID))
			if !match {
				continue
			}
			if publicOnly {
				a = sanitizePublicAudit(a)
			}
			add(ModelArtifactEntry{
				ID:               "audit:" + a.Family + ":" + a.Generation + ":" + a.ArtifactKey,
				Kind:             "weight_audit",
				Format:           a.Format,
				HFRepo:           a.HFRepo,
				HFURL:            a.HFURL,
				ArtifactRevision: a.HFRevision,
				SHA256:           a.WeightSHA256,
				GatesPassed:      a.GatesPassed,
				GatesTotal:       a.GatesTotal,
				Certified:        a.Confirmed && a.SHAVerified && a.GatesTotal > 0 && a.GatesPassed >= a.GatesTotal,
				Confirmed:        a.Confirmed,
				Visibility:       a.Visibility,
				UpdatedAt:        a.UpdatedAt,
			})
		}
	}

	// Join Science Ledger artifacts linked to runs of this model.
	runIDs := map[string]bool{}
	for _, r := range res.Runs {
		if strings.EqualFold(r.System, out.ID) || strings.EqualFold(r.System, wantID) {
			runIDs[r.ID] = true
		}
	}
	for _, a := range res.Artifacts {
		if publicOnly && (a.Visibility != "public" || isZen8Text(a.Project) || isZen8Text(a.RunID) || isZen8Text(a.ArtifactID)) {
			continue
		}
		if !runIDs[a.RunID] && !strings.EqualFold(a.Project, out.ID) && !strings.Contains(strings.ToLower(a.Ref), strings.ToLower(out.ID)) {
			continue
		}
		aid := firstNonBlank(a.ArtifactID, a.SHA256, a.Ref)
		if aid == "" {
			continue
		}
		ts := ""
		if a.ReceivedAt > 0 {
			ts = time.Unix(a.ReceivedAt, 0).UTC().Format(time.RFC3339)
		} else if a.TS > 0 {
			ts = time.Unix(a.TS, 0).UTC().Format(time.RFC3339)
		}
		add(ModelArtifactEntry{
			ID:         "art:" + aid,
			Kind:       "research_artifact",
			Label:      firstNonBlank(a.Kind, a.Ref),
			SHA256:     firstNonBlank(a.ContentSHA256, a.SHA256),
			MediaType:  a.MediaType,
			SizeBytes:  a.UncompressedSize,
			RunID:      a.RunID,
			Visibility: a.Visibility,
			UpdatedAt:  ts,
		})
	}

	out.Total = len(out.Data)
	return out, nil
}

// ── Research Endpoints (Science Ledger / OrgStore) ───────────────────────────

// HypothesesIn filters GET /v1/zoo/hypotheses.
type HypothesesIn struct {
	Project        string `json:"project"`
	Status         string `json:"status"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooHypothesis projects a registered research study/hypothesis from the Science Ledger.
type ZooHypothesis struct {
	ID                    string   `json:"id"`
	Project               string   `json:"project,omitempty"`
	Title                 string   `json:"title"`
	Statement             string   `json:"statement"`
	Finding               string   `json:"finding,omitempty"`
	Status                string   `json:"status"` // confirmed | falsified | testing | recorded
	RunsTotal             int      `json:"runs_total"`
	ConfirmedImprovements int      `json:"confirmed_improvements"`
	Falsifications        int      `json:"falsifications"`
	Replications          int      `json:"replications"`
	Benchmarks            []string `json:"benchmarks"`
	Models                []string `json:"models"`
	When                  string   `json:"when,omitempty"`
	Visibility            string   `json:"visibility"`
}

// HypothesesOut is returned by GET /v1/zoo/hypotheses.
type HypothesesOut struct {
	Visibility string          `json:"visibility"`
	Data       []ZooHypothesis `json:"data"`
	Total      int             `json:"total"`
}

// listHypotheses returns registered research hypotheses/studies from the Science
// Ledger with linked run, confirmation, falsification, and replication counts.
func (o ops) listHypotheses(ctx context.Context, in *HypothesesIn) (*HypothesesOut, error) {
	if in == nil {
		in = &HypothesesIn{}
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

	type studyStats struct {
		runs, confirmed, falsified, replications int
		benches, models                          map[string]bool
		vis                                      string
	}
	stats := map[string]*studyStats{}
	for _, r := range res.Runs {
		if r.Study == "" {
			continue
		}
		st, ok := stats[r.Study]
		if !ok {
			st = &studyStats{benches: map[string]bool{}, models: map[string]bool{}, vis: r.Visibility}
			stats[r.Study] = st
		}
		st.runs++
		if r.Visibility == "public" {
			st.vis = "public"
		}
		switch classifyRunOutcome(r) {
		case "confirmed_improvement":
			st.confirmed++
		case "falsified":
			st.falsified++
		}
		if strings.TrimSpace(r.ReplicatedFrom) != "" {
			st.replications++
		}
		if r.Benchmark != "" {
			st.benches[r.Benchmark] = true
		}
		if r.System != "" {
			st.models[r.System] = true
		}
	}

	projF := strings.ToLower(strings.TrimSpace(in.Project))
	statusF := strings.ToLower(strings.TrimSpace(in.Status))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	data := make([]ZooHypothesis, 0, len(res.Studies))
	for _, s := range res.Studies {
		if publicOnly && (isZen8Text(s.ID) || isZen8Text(s.Project) || isZen8Text(s.Title)) {
			continue
		}
		st := stats[s.ID]
		hStatus := "recorded"
		runs, conf, fals, reps := 0, 0, 0, 0
		benches, models := []string{}, []string{}
		vis := "public"
		if st != nil {
			runs, conf, fals, reps = st.runs, st.confirmed, st.falsified, st.replications
			benches = sortedKeys(st.benches)
			models = sortedKeys(st.models)
			if st.vis != "" {
				vis = st.vis
			}
			switch {
			case fals > 0 && conf == 0:
				hStatus = "falsified"
			case conf > 0:
				hStatus = "confirmed"
			case runs > 0:
				hStatus = "testing"
			}
		} else if !publicOnly {
			vis = "private"
		}

		title := s.Title
		stmt := s.Question
		finding := s.Finding
		if publicOnly {
			title = sanitizePublicText(title)
			stmt = sanitizePublicText(stmt)
			finding = sanitizePublicText(finding)
		}
		if stmt == "" {
			stmt = title
		}

		if projF != "" && !strings.EqualFold(s.Project, projF) {
			continue
		}
		if statusF != "" && !strings.EqualFold(hStatus, statusF) {
			continue
		}
		if qF != "" {
			hay := strings.ToLower(s.ID + " " + s.Project + " " + title + " " + stmt + " " + finding)
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		data = append(data, ZooHypothesis{
			ID:                    s.ID,
			Project:               s.Project,
			Title:                 title,
			Statement:             stmt,
			Finding:               finding,
			Status:                hStatus,
			RunsTotal:             runs,
			ConfirmedImprovements: conf,
			Falsifications:        fals,
			Replications:          reps,
			Benchmarks:            benches,
			Models:                models,
			When:                  s.When,
			Visibility:            vis,
		})
	}
	sort.Slice(data, func(i, j int) bool {
		if data[i].When != data[j].When {
			return data[i].When > data[j].When
		}
		return data[i].ID < data[j].ID
	})
	return &HypothesesOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// ExperimentsIn filters GET /v1/zoo/experiments.
type ExperimentsIn struct {
	Project        string `json:"project"`
	Kind           string `json:"kind"`
	Subject        string `json:"subject"`
	Status         string `json:"status"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooExperiment projects one recorded experiment from the Science Ledger.
type ZooExperiment struct {
	ID         string   `json:"id"`
	Project    string   `json:"project,omitempty"`
	Status     string   `json:"status"`
	Kind       string   `json:"kind"`
	Subject    string   `json:"subject"`
	Task       string   `json:"task,omitempty"`
	Metric     string   `json:"metric,omitempty"`
	Value      float64  `json:"value"`
	N          int      `json:"n,omitempty"`
	NTotal     int      `json:"n_total,omitempty"`
	Tags       []string `json:"tags"`
	Visibility string   `json:"visibility"`
	Timestamp  string   `json:"timestamp,omitempty"`
}

// ExperimentsOut is returned by GET /v1/zoo/experiments.
type ExperimentsOut struct {
	Visibility string          `json:"visibility"`
	Data       []ZooExperiment `json:"data"`
	Total      int             `json:"total"`
}

// listExperiments returns visible experiment records from the Science Ledger.
func (o ops) listExperiments(ctx context.Context, in *ExperimentsIn) (*ExperimentsOut, error) {
	if in == nil {
		in = &ExperimentsIn{}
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

	projF := strings.ToLower(strings.TrimSpace(in.Project))
	kindF := strings.ToLower(strings.TrimSpace(in.Kind))
	subjF := strings.ToLower(strings.TrimSpace(in.Subject))
	statusF := strings.ToLower(strings.TrimSpace(in.Status))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	data := make([]ZooExperiment, 0, len(res.Experiments))
	for _, e := range res.Experiments {
		if publicOnly && (e.Visibility != "public" || isZen8Text(e.ID) || isZen8Text(e.Subject) || isZen8Text(e.Task) || isZen8Text(e.Project) || isRedactedBaseModel(e.Subject)) {
			continue
		}
		if projF != "" && !strings.EqualFold(e.Project, projF) {
			continue
		}
		if kindF != "" && !strings.EqualFold(e.Kind, kindF) {
			continue
		}
		if subjF != "" && !strings.Contains(strings.ToLower(e.Subject), subjF) {
			continue
		}
		if statusF != "" && !strings.EqualFold(e.Status, statusF) {
			continue
		}
		tags := slices.Clone(e.Tags)
		if tags == nil {
			tags = []string{}
		}
		if qF != "" {
			hay := strings.ToLower(e.ID + " " + e.Project + " " + e.Kind + " " + e.Subject + " " + e.Task + " " + e.Metric + " " + strings.Join(tags, " "))
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		ts := ""
		if e.TS > 0 {
			ts = time.Unix(e.TS, 0).UTC().Format(time.RFC3339)
		}
		subj := e.Subject
		task := e.Task
		if publicOnly {
			subj = sanitizePublicText(subj)
			task = sanitizePublicText(task)
		}
		data = append(data, ZooExperiment{
			ID:         e.ID,
			Project:    e.Project,
			Status:     e.Status,
			Kind:       e.Kind,
			Subject:    subj,
			Task:       task,
			Metric:     e.Metric,
			Value:      e.Value,
			N:          e.N,
			NTotal:     e.NTotal,
			Tags:       tags,
			Visibility: e.Visibility,
			Timestamp:  ts,
		})
	}
	sort.Slice(data, func(i, j int) bool {
		if data[i].Timestamp != data[j].Timestamp {
			return data[i].Timestamp > data[j].Timestamp
		}
		return data[i].ID < data[j].ID
	})
	return &ExperimentsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// EvaluationsIn filters GET /v1/zoo/evaluations.
type EvaluationsIn struct {
	Model          string `json:"model"`
	Benchmark      string `json:"benchmark"`
	Study          string `json:"study"`
	Split          string `json:"split"`
	Outcome        string `json:"outcome"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooEvaluation projects one benchmark evaluation run with measured scores and provenance.
type ZooEvaluation struct {
	ID              string       `json:"id"`
	Model           string       `json:"model"`
	Version         string       `json:"version,omitempty"`
	Benchmark       string       `json:"benchmark"`
	Split           string       `json:"split,omitempty"`
	Study           string       `json:"study,omitempty"`
	Baseline        bool         `json:"baseline,omitempty"`
	Questions       *int         `json:"questions,omitempty"`
	Answered        *int         `json:"answered,omitempty"`
	HoldoutBlind    *bool        `json:"holdout_blind,omitempty"`
	ProvenanceClean *bool        `json:"provenance_clean,omitempty"`
	Completion      string       `json:"completion"`
	Outcome         string       `json:"outcome"`
	Measures        []ZooMeasure `json:"measures"`
	EvidenceRefs    []string     `json:"evidence_refs"`
	When            string       `json:"when,omitempty"`
	Ended           string       `json:"ended,omitempty"`
	Visibility      string       `json:"visibility"`
}

// EvaluationsOut is returned by GET /v1/zoo/evaluations.
type EvaluationsOut struct {
	Visibility string          `json:"visibility"`
	Data       []ZooEvaluation `json:"data"`
	Total      int             `json:"total"`
}

// listEvaluations returns visible benchmark evaluation records from the Science Ledger.
func (o ops) listEvaluations(ctx context.Context, in *EvaluationsIn) (*EvaluationsOut, error) {
	if in == nil {
		in = &EvaluationsIn{}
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
	benchF := strings.ToLower(strings.TrimSpace(in.Benchmark))
	studyF := strings.ToLower(strings.TrimSpace(in.Study))
	splitF := strings.ToLower(strings.TrimSpace(in.Split))
	outF := strings.ToLower(strings.TrimSpace(in.Outcome))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	data := make([]ZooEvaluation, 0, len(res.Runs))
	for _, r := range res.Runs {
		if r.Benchmark == "" && len(r.Measures) == 0 {
			continue
		}
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.ID) || isZen8Text(r.Study) || isZen8Text(r.Benchmark)) {
			continue
		}
		outcome := classifyRunOutcome(r)
		if modelF != "" && !strings.Contains(strings.ToLower(r.System), modelF) {
			continue
		}
		if benchF != "" && !strings.EqualFold(r.Benchmark, benchF) {
			continue
		}
		if studyF != "" && !strings.EqualFold(r.Study, studyF) {
			continue
		}
		if splitF != "" && !strings.EqualFold(r.Split, splitF) {
			continue
		}
		if outF != "" && !strings.EqualFold(outcome, outF) {
			continue
		}
		if qF != "" {
			hay := strings.ToLower(r.ID + " " + r.System + " " + r.Benchmark + " " + r.Study + " " + r.Split + " " + outcome)
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		measures := slices.Clone(r.Measures)
		if measures == nil {
			measures = []ZooMeasure{}
		}
		refs := slices.Clone(r.EvidenceRefs)
		if refs == nil {
			refs = []string{}
		}
		if publicOnly {
			for i := range refs {
				refs[i] = sanitizePublicText(refs[i])
			}
		}
		data = append(data, ZooEvaluation{
			ID:              r.ID,
			Model:           r.System,
			Version:         r.Version,
			Benchmark:       r.Benchmark,
			Split:           r.Split,
			Study:           r.Study,
			Baseline:        r.Baseline,
			Questions:       r.Questions,
			Answered:        r.Answered,
			HoldoutBlind:    r.HoldoutBlind,
			ProvenanceClean: r.ProvenanceClean,
			Completion:      r.Completion,
			Outcome:         outcome,
			Measures:        measures,
			EvidenceRefs:    refs,
			When:            r.When,
			Ended:           r.Ended,
			Visibility:      r.Visibility,
		})
	}
	sort.Slice(data, func(i, j int) bool {
		if data[i].When != data[j].When {
			return data[i].When > data[j].When
		}
		return data[i].ID < data[j].ID
	})
	return &EvaluationsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// BenchmarksIn filters GET /v1/zoo/benchmarks.
type BenchmarksIn struct {
	Project        string `json:"project"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooBenchmarkSummary projects one benchmark specification and real observed run coverage.
type ZooBenchmarkSummary struct {
	ID              string         `json:"id"`
	Project         string         `json:"project,omitempty"`
	Title           string         `json:"title"`
	Version         string         `json:"version,omitempty"`
	Dataset         string         `json:"dataset,omitempty"`
	License         string         `json:"license,omitempty"`
	Origin          string         `json:"origin,omitempty"`
	Metric          string         `json:"metric,omitempty"`
	Metrics         []string       `json:"metrics"`
	Splits          []DatasetSplit `json:"splits"`
	Citation        string         `json:"citation,omitempty"`
	Notes           string         `json:"notes,omitempty"`
	ObservedRuns    int            `json:"observed_runs"`
	ModelsEvaluated []string       `json:"models_evaluated"`
	LatestWhen      string         `json:"latest_when,omitempty"`
	Visibility      string         `json:"visibility"`
}

// BenchmarksOut is returned by GET /v1/zoo/benchmarks.
type BenchmarksOut struct {
	Visibility string                `json:"visibility"`
	Data       []ZooBenchmarkSummary `json:"data"`
	Total      int                   `json:"total"`
}

// listBenchmarks returns canonical benchmark specifications and live observed
// run coverage from the Science Ledger.
func (o ops) listBenchmarks(ctx context.Context, in *BenchmarksIn) (*BenchmarksOut, error) {
	if in == nil {
		in = &BenchmarksIn{}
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

	type benchObs struct {
		runs   int
		models map[string]bool
		latest string
		vis    string
	}
	obs := map[string]*benchObs{}
	for _, r := range res.Runs {
		if r.Benchmark == "" {
			continue
		}
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.Benchmark) || isZen8Text(r.System)) {
			continue
		}
		b, ok := obs[r.Benchmark]
		if !ok {
			b = &benchObs{models: map[string]bool{}, vis: r.Visibility}
			obs[r.Benchmark] = b
		}
		b.runs++
		if r.System != "" {
			b.models[r.System] = true
		}
		if r.When > b.latest {
			b.latest = r.When
		}
		if r.Visibility == "public" {
			b.vis = "public"
		}
	}

	byID := map[string]ZooBenchmarkSummary{}
	for _, b := range res.Benchmarks {
		if publicOnly && (isZen8Text(b.ID) || isZen8Text(b.Project) || isZen8Text(b.Title)) {
			continue
		}
		notes := b.Notes
		title := b.Title
		cit := b.Citation
		if publicOnly {
			notes = sanitizePublicText(notes)
			title = sanitizePublicText(title)
			cit = sanitizePublicText(cit)
		}
		if title == "" {
			title = b.ID
		}
		metrics := slices.Clone(b.Metrics)
		if metrics == nil {
			metrics = []string{}
		}
		splits := slices.Clone(b.Splits)
		if splits == nil {
			splits = []DatasetSplit{}
		}
		bo := obs[b.ID]
		runs, latest, vis := 0, b.When, "public"
		models := []string{}
		if bo != nil {
			runs = bo.runs
			models = sortedKeys(bo.models)
			if bo.latest > latest {
				latest = bo.latest
			}
			if bo.vis != "" {
				vis = bo.vis
			}
		}
		byID[b.ID] = ZooBenchmarkSummary{
			ID:              b.ID,
			Project:         b.Project,
			Title:           title,
			Version:         b.Version,
			Dataset:         b.Dataset,
			License:         b.License,
			Origin:          b.Origin,
			Metric:          b.Metric,
			Metrics:         metrics,
			Splits:          splits,
			Citation:        cit,
			Notes:           notes,
			ObservedRuns:    runs,
			ModelsEvaluated: models,
			LatestWhen:      latest,
			Visibility:      vis,
		}
	}
	for id, bo := range obs {
		if _, exists := byID[id]; exists {
			continue
		}
		byID[id] = ZooBenchmarkSummary{
			ID:              id,
			Title:           id,
			Metrics:         []string{},
			Splits:          []DatasetSplit{},
			ObservedRuns:    bo.runs,
			ModelsEvaluated: sortedKeys(bo.models),
			LatestWhen:      bo.latest,
			Visibility:      bo.vis,
		}
	}

	projF := strings.ToLower(strings.TrimSpace(in.Project))
	qF := strings.ToLower(strings.TrimSpace(in.Q))
	data := make([]ZooBenchmarkSummary, 0, len(byID))
	for _, item := range byID {
		if projF != "" && !strings.EqualFold(item.Project, projF) {
			continue
		}
		if qF != "" {
			hay := strings.ToLower(item.ID + " " + item.Title + " " + item.Dataset + " " + item.Metric + " " + item.Notes)
			if !strings.Contains(hay, qF) {
				continue
			}
		}
		data = append(data, item)
	}
	sort.Slice(data, func(i, j int) bool { return data[i].ID < data[j].ID })
	return &BenchmarksOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// PapersIn filters GET /v1/zoo/papers.
type PapersIn struct {
	Study          string `json:"study"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooPaper projects a paper, technical report, or benchmark citation recorded in the Science Ledger.
type ZooPaper struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"` // artifact | study_report | benchmark_citation
	Title       string   `json:"title"`
	Citation    string   `json:"citation,omitempty"`
	Study       string   `json:"study,omitempty"`
	Benchmark   string   `json:"benchmark,omitempty"`
	SHA256      string   `json:"sha256,omitempty"`
	MediaType   string   `json:"media_type,omitempty"`
	Ref         string   `json:"ref,omitempty"`
	Authors     []string `json:"authors"`
	PublishedAt string   `json:"published_at,omitempty"`
	Visibility  string   `json:"visibility"`
}

// PapersOut is returned by GET /v1/zoo/papers.
type PapersOut struct {
	Visibility string     `json:"visibility"`
	Data       []ZooPaper `json:"data"`
	Total      int        `json:"total"`
}

// listPapers returns recorded papers, manuscript artifacts, and benchmark
// citations from the Science Ledger (returns empty list when none are recorded).
func (o ops) listPapers(ctx context.Context, in *PapersIn) (*PapersOut, error) {
	if in == nil {
		in = &PapersIn{}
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

	studyF := strings.ToLower(strings.TrimSpace(in.Study))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	seen := map[string]bool{}
	data := []ZooPaper{}
	add := func(p ZooPaper) {
		if p.ID == "" || seen[p.ID] {
			return
		}
		if studyF != "" && !strings.EqualFold(p.Study, studyF) {
			return
		}
		if qF != "" {
			hay := strings.ToLower(p.ID + " " + p.Title + " " + p.Citation + " " + p.Study + " " + p.Benchmark + " " + p.Ref)
			if !strings.Contains(hay, qF) {
				return
			}
		}
		seen[p.ID] = true
		data = append(data, p)
	}

	// 1. Paper / report / PDF / TeX artifacts stored in the Science Ledger.
	for _, a := range res.Artifacts {
		if publicOnly && (a.Visibility != "public" || isZen8Text(a.Project) || isZen8Text(a.ArtifactID) || isZen8Text(a.Ref)) {
			continue
		}
		lk := strings.ToLower(a.Kind + " " + a.MediaType + " " + a.Ref)
		if !containsAny(lk, "paper", "preprint", "manuscript", "report", "application/pdf", "tex") {
			continue
		}
		ts := ""
		if a.ReceivedAt > 0 {
			ts = time.Unix(a.ReceivedAt, 0).UTC().Format(time.RFC3339)
		} else if a.TS > 0 {
			ts = time.Unix(a.TS, 0).UTC().Format(time.RFC3339)
		}
		title := firstNonBlank(a.Ref, a.ArtifactID, a.SHA256)
		if publicOnly {
			title = sanitizePublicText(title)
		}
		add(ZooPaper{
			ID:          "paper-art-" + sanitizeSlug(firstNonBlank(a.ArtifactID, a.SHA256, a.Ref)),
			Kind:        "artifact",
			Title:       title,
			SHA256:      firstNonBlank(a.ContentSHA256, a.SHA256),
			MediaType:   a.MediaType,
			Ref:         sanitizePublicText(a.Ref),
			Authors:     []string{"hanzo-research"},
			PublishedAt: ts,
			Visibility:  a.Visibility,
		})
	}

	// 2. Benchmark citations recorded in Science Ledger benchmark specifications.
	for _, b := range res.Benchmarks {
		if strings.TrimSpace(b.Citation) == "" {
			continue
		}
		if publicOnly && (isZen8Text(b.ID) || isZen8Text(b.Title) || isZen8Text(b.Citation)) {
			continue
		}
		cit := b.Citation
		title := firstNonBlank(b.Title, b.ID)
		if publicOnly {
			cit = sanitizePublicText(cit)
			title = sanitizePublicText(title)
		}
		add(ZooPaper{
			ID:          "paper-bench-" + sanitizeSlug(b.ID),
			Kind:        "benchmark_citation",
			Title:       title,
			Citation:    cit,
			Benchmark:   b.ID,
			Authors:     []string{},
			PublishedAt: b.When,
			Visibility:  "public",
		})
	}

	// 3. Studies with recorded findings (synthesized technical reports).
	for _, s := range res.Studies {
		if strings.TrimSpace(s.Finding) == "" {
			continue
		}
		if publicOnly && (isZen8Text(s.ID) || isZen8Text(s.Project) || isZen8Text(s.Title)) {
			continue
		}
		title := firstNonBlank(s.Title, s.ID)
		finding := s.Finding
		if publicOnly {
			title = sanitizePublicText(title)
			finding = sanitizePublicText(finding)
		}
		add(ZooPaper{
			ID:          "paper-study-" + sanitizeSlug(s.ID),
			Kind:        "study_report",
			Title:       title,
			Citation:    finding,
			Study:       s.ID,
			Authors:     []string{"hanzo-research"},
			PublishedAt: s.When,
			Visibility:  "public",
		})
	}

	sort.Slice(data, func(i, j int) bool {
		if data[i].PublishedAt != data[j].PublishedAt {
			return data[i].PublishedAt > data[j].PublishedAt
		}
		return data[i].ID < data[j].ID
	})
	return &PapersOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// ZooClaimsIn filters GET /v1/zoo/claims.
type ZooClaimsIn struct {
	Model          string `json:"model"`
	Track          string `json:"track"`
	Kind           string `json:"kind"` // editorial | confirmed_improvement | falsified
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooClaimEntry represents one published editorial claim or verified discovery claim.
type ZooClaimEntry struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"` // editorial | confirmed_improvement | falsified
	Model           string   `json:"model,omitempty"`
	Track           string   `json:"track,omitempty"`
	Label           string   `json:"label"`
	Value           string   `json:"value"`
	Methodology     string   `json:"methodology,omitempty"`
	Benchmark       string   `json:"benchmark,omitempty"`
	Study           string   `json:"study,omitempty"`
	RunID           string   `json:"run_id,omitempty"`
	ReceiptRef      string   `json:"receipt_ref,omitempty"`
	EvidenceRefs    []string `json:"evidence_refs,omitempty"`
	ProvenanceClean *bool    `json:"provenance_clean,omitempty"`
	PublishedBy     string   `json:"published_by,omitempty"`
	PublishedAt     string   `json:"published_at,omitempty"`
	Visibility      string   `json:"visibility"`
}

// ZooClaimsOut is returned by GET /v1/zoo/claims.
type ZooClaimsOut struct {
	Visibility string          `json:"visibility"`
	Data       []ZooClaimEntry `json:"data"`
	Total      int             `json:"total"`
}

// listClaims returns curated editorial claims (excluding private Zen 8 on
// public reads) and verified scientific discovery claims from the Science Ledger.
func (o ops) listClaims(ctx context.Context, in *ZooClaimsIn) (*ZooClaimsOut, error) {
	if in == nil {
		in = &ZooClaimsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	publicOnly := !allowPrivate
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	tracked, _ := o.s.State.tracker.listModels(ctx)

	modelF := strings.ToLower(strings.TrimSpace(in.Model))
	trackF := strings.ToLower(strings.TrimSpace(in.Track))
	kindF := strings.ToLower(strings.TrimSpace(in.Kind))
	qF := strings.ToLower(strings.TrimSpace(in.Q))

	data := []ZooClaimEntry{}
	add := func(c ZooClaimEntry) {
		if modelF != "" && !strings.Contains(strings.ToLower(c.Model), modelF) {
			return
		}
		if trackF != "" && !strings.EqualFold(c.Track, trackF) {
			return
		}
		if kindF != "" && !strings.EqualFold(c.Kind, kindF) {
			return
		}
		if qF != "" {
			hay := strings.ToLower(c.ID + " " + c.Model + " " + c.Track + " " + c.Label + " " + c.Value + " " + c.Benchmark + " " + c.Study)
			if !strings.Contains(hay, qF) {
				return
			}
		}
		data = append(data, c)
	}

	// 1. Editorial claims from tracked models (strictly excluding Zen 8 / private records unless authorized for global private research).
	for _, rec := range tracked {
		if !allowPrivResearch && isPrivateRecord(rec) {
			continue
		}
		claims := rec.Publication.PublishedClaims
		if !allowGlobal {
			claims = sanitizePublicClaims(claims)
		}
		for _, c := range claims {
			vis := "public"
			if isPrivateRecord(rec) {
				vis = "private"
			}
			add(ZooClaimEntry{
				ID:          rec.ID + ":" + c.ID,
				Kind:        "editorial",
				Model:       rec.ID,
				Track:       c.Track,
				Label:       c.Label,
				Value:       c.Value,
				Methodology: c.Methodology,
				ReceiptRef:  c.ReceiptRef,
				PublishedBy: c.PublishedBy,
				PublishedAt: c.PublishedAt,
				Visibility:  vis,
			})
		}
	}

	// 2. Scientific discovery claims (confirmed improvements & falsifications) from Science Ledger runs.
	for _, r := range res.Runs {
		outcome := classifyRunOutcome(r)
		if outcome != "confirmed_improvement" && outcome != "falsified" {
			continue
		}
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.ID) || isZen8Text(r.Study)) {
			continue
		}
		val := r.Completion
		if len(r.Measures) > 0 {
			val = formatMeasureSummary(r.Measures[0])
		}
		refs := slices.Clone(r.EvidenceRefs)
		if publicOnly {
			for i := range refs {
				refs[i] = sanitizePublicText(refs[i])
			}
		}
		by := r.By
		if publicOnly {
			by = sanitizePublicCreator(by, "hanzo-research")
		}
		add(ZooClaimEntry{
			ID:              "claim-run-" + r.ID,
			Kind:            outcome,
			Model:           r.System,
			Track:           "science_ledger",
			Label:           firstNonBlank(r.Benchmark, r.Study, r.ID),
			Value:           val,
			Benchmark:       r.Benchmark,
			Study:           r.Study,
			RunID:           r.ID,
			EvidenceRefs:    refs,
			ProvenanceClean: r.ProvenanceClean,
			PublishedBy:     by,
			PublishedAt:     r.When,
			Visibility:      r.Visibility,
		})
	}

	sort.Slice(data, func(i, j int) bool {
		if data[i].PublishedAt != data[j].PublishedAt {
			return data[i].PublishedAt > data[j].PublishedAt
		}
		return data[i].ID < data[j].ID
	})
	return &ZooClaimsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

// ReplicationsIn filters GET /v1/zoo/replications.
type ReplicationsIn struct {
	Model          string `json:"model"`
	Benchmark      string `json:"benchmark"`
	ReplicatedFrom string `json:"replicated_from"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooReplication projects one independent replication run recorded in the Science Ledger.
type ZooReplication struct {
	ID              string       `json:"id"`
	RunID           string       `json:"run_id"`
	ReplicatedFrom  string       `json:"replicated_from"`
	Model           string       `json:"model"`
	Benchmark       string       `json:"benchmark,omitempty"`
	Study           string       `json:"study,omitempty"`
	Outcome         string       `json:"outcome"`
	Completion      string       `json:"completion"`
	ProvenanceClean *bool        `json:"provenance_clean,omitempty"`
	Measures        []ZooMeasure `json:"measures"`
	EvidenceRefs    []string     `json:"evidence_refs"`
	Scientist       string       `json:"scientist,omitempty"`
	When            string       `json:"when,omitempty"`
	Visibility      string       `json:"visibility"`
}

// ReplicationsOut is returned by GET /v1/zoo/replications.
type ReplicationsOut struct {
	Visibility string           `json:"visibility"`
	Data       []ZooReplication `json:"data"`
	Total      int              `json:"total"`
}

// listReplications returns independent replication runs from the Science Ledger.
func (o ops) listReplications(ctx context.Context, in *ReplicationsIn) (*ReplicationsOut, error) {
	if in == nil {
		in = &ReplicationsIn{}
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
	benchF := strings.ToLower(strings.TrimSpace(in.Benchmark))
	fromF := strings.ToLower(strings.TrimSpace(in.ReplicatedFrom))

	data := []ZooReplication{}
	for _, r := range res.Runs {
		if strings.TrimSpace(r.ReplicatedFrom) == "" && !strings.Contains(strings.ToLower(r.DiscoveryKind), "replicat") {
			continue
		}
		if publicOnly && (r.Visibility != "public" || isZen8Text(r.System) || isZen8Text(r.ID) || isZen8Text(r.ReplicatedFrom)) {
			continue
		}
		if modelF != "" && !strings.Contains(strings.ToLower(r.System), modelF) {
			continue
		}
		if benchF != "" && !strings.EqualFold(r.Benchmark, benchF) {
			continue
		}
		if fromF != "" && !strings.EqualFold(r.ReplicatedFrom, fromF) {
			continue
		}
		measures := slices.Clone(r.Measures)
		if measures == nil {
			measures = []ZooMeasure{}
		}
		refs := slices.Clone(r.EvidenceRefs)
		if refs == nil {
			refs = []string{}
		}
		sci := r.By
		if publicOnly {
			sci = sanitizePublicCreator(sci, "hanzo-research")
			for i := range refs {
				refs[i] = sanitizePublicText(refs[i])
			}
		}
		data = append(data, ZooReplication{
			ID:              "rep-" + r.ID,
			RunID:           r.ID,
			ReplicatedFrom:  r.ReplicatedFrom,
			Model:           r.System,
			Benchmark:       r.Benchmark,
			Study:           r.Study,
			Outcome:         classifyRunOutcome(r),
			Completion:      r.Completion,
			ProvenanceClean: r.ProvenanceClean,
			Measures:        measures,
			EvidenceRefs:    refs,
			Scientist:       sci,
			When:            r.When,
			Visibility:      r.Visibility,
		})
	}
	sort.Slice(data, func(i, j int) bool {
		if data[i].When != data[j].When {
			return data[i].When > data[j].When
		}
		return data[i].ID < data[j].ID
	})
	return &ReplicationsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       data,
		Total:      len(data),
	}, nil
}

func formatMeasureSummary(m ZooMeasure) string {
	if m.Metric == "" {
		return ""
	}
	if pct, ok := normalizePercent(m.Value); ok && isPercentMetric(m.Metric) {
		return m.Metric + "=" + trimFloat(pct) + "%"
	}
	return m.Metric + "=" + trimFloat(m.Value)
}

func trimFloat(v float64) string {
	b, _ := json.Marshal(round2(v))
	return string(b)
}
