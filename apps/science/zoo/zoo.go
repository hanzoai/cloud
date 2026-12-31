package zoo

// zoo.go — canonical /v1/zoo/* embedded plugin composition surface.
//
// Zero duplicated storage, zero idle goroutines, strict public/private
// visibility enforcement, and typed zip routes for OpenAPI / CLI / SDK projection.

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/zap"
	"zap-proto.io/zip"
)

// Options lets tests or custom hosts inject upstream readers or a SQL DB cleanly.
type Options struct {
	Research   ResearchSource
	Models     ModelSource
	Chain      ChainSource
	DB         *sql.DB
	DataDir    string
	MemoryOnly bool
	Now        func() time.Time
	ZapMux     *zap.Mux
}

type state struct {
	research   ResearchSource
	models     ModelSource
	chain      ChainSource
	store      *zooStore
	tracker    *zooTracker
	mux        *zap.Mux
	streamStop chan struct{}
	stopOnce   sync.Once
	// public is each org's public research, and catalog the model list: neither
	// varies by who asks, and both cost a second or more to read.
	public  coord.Cached[ResearchData]
	catalog coord.Cached[[]CatalogModelEntry]
}

var (
	mountedMu     sync.Mutex
	mountedStates []*state
)

// publicKeep bounds how long work an org has just made private can still be
// answered here.
const publicKeep = 2 * time.Minute

// Use mounts the embedded /v1/zoo/* plugin on app using default in-process
// plane clients (apps/research, apps/ai) and the 15s-cached public chain reader.
func Use(app cloud.Router, deps cloud.Deps) error {
	return UseWithOptions(app, deps, Options{})
}

// UseWithOptions mounts /v1/zoo/* with optional injected upstream sources.
func UseWithOptions(app cloud.Router, deps cloud.Deps, opt Options) error {
	b := cloud.NewBase(deps, "zoo")
	zs, err := newZooStore(b, opt)
	if err != nil {
		return err
	}
	mux := opt.ZapMux
	if mux == nil {
		mux = zap.Default()
	}
	st := &state{
		research:   opt.Research,
		models:     opt.Models,
		chain:      opt.Chain,
		store:      zs,
		tracker:    newZooTracker(b, opt),
		mux:        mux,
		streamStop: make(chan struct{}),
		public:     coord.Cached[ResearchData]{Name: "zoo.research", Fresh: 30 * time.Second, Keep: publicKeep},
		catalog:    coord.Cached[[]CatalogModelEntry]{Name: "zoo.catalog", Fresh: time.Minute, Keep: time.Hour},
	}
	if st.research == nil {
		st.research = planeResearchSource{}
	}
	if st.models == nil {
		st.models = newDefaultModelSource()
	}
	if st.chain == nil {
		st.chain = newDefaultChainSource()
	}
	mountedMu.Lock()
	mountedStates = append(mountedStates, st)
	mountedMu.Unlock()

	svc := &cloud.Service[*state]{Base: b, State: st}
	routes(app, svc)
	b.Log.Info("zoo embedded plugin mounted", "prefix", "/v1/zoo")
	return nil
}

// Shutdown releases resources held by mounted zoo plugin instances (open SQL
// stores). Idempotent.
func Shutdown() error {
	mountedMu.Lock()
	list := mountedStates
	mountedStates = nil
	mountedMu.Unlock()

	var firstErr error
	for _, st := range list {
		if st.streamStop != nil {
			st.stopOnce.Do(func() { close(st.streamStop) })
		}
		if st.store != nil {
			if err := st.store.close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if st.tracker != nil {
			if err := st.tracker.close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

//go:generate go run zap-proto.io/zip/cmd/zipdoc
func routes(app cloud.Router, s *cloud.Service[*state]) {
	o := ops{s: s}
	g := app.Group("/v1/zoo")
	g.Use(zip.H(zooBrandGate))
	g.Use(zip.H(o.zooRootHTMLMiddleware))
	g.Get("", o.home)
	g.Get("/health", o.health)
	g.Get("/overview", o.overview)
	g.Get("/generations", o.listFrontierGenerations)
	g.Get("/generations/:gen", o.getFrontierGeneration)
	g.Get("/families", o.listFamilies)
	g.Get("/families/:family", o.getFamily)
	g.Get("/families/:family/generations/:gen", o.getGeneration)
	g.Put("/families/:family/generations/:gen", o.putGeneration)
	g.Post("/families/:family/generations/:gen/updates", o.postGenerationUpdate)
	g.Post("/families/:family/generations/:gen/claim", o.claimGenerationLease)
	g.Post("/families/:family/generations/:gen/renew", o.renewGenerationLease)
	g.Post("/families/:family/generations/:gen/release", o.releaseGenerationLease)
	g.Post("/families/:family/generations/:gen/audits", o.postWeightAudit)
	g.Post("/families/:family/generations/:gen/confirm", o.postConfirmWeightAudit)
	g.Get("/release-index", o.getReleaseIndex)
	g.Get("/specimens/:id", o.getSpecimen)
	g.Get("/specimens/:id/ancestors", o.getSpecimenAncestors)
	g.Get("/specimens/:id/descendants", o.getSpecimenDescendants)
	g.Get("/updates", o.listUpdates)
	g.Post("/updates", o.postZooUpdate, zip.WithStatus(http.StatusCreated))
	g.Get("/models", o.listModels)
	g.Get("/models/:id", o.getModel)
	g.Get("/models/:id/lineage", o.getModelLineage)
	g.Get("/models/:id/artifacts", o.getModelArtifacts)
	g.Post("/models/:id/status", o.updateModelStatus)
	g.Post("/models/:id/gates", o.updateModelGates)
	g.Post("/models/:id/publish", o.publishModelClaims)
	g.Delete("/models/:id/publish/:claim_id", o.retractPublishedClaim)
	g.Get("/hypotheses", o.listHypotheses)
	g.Get("/experiments", o.listExperiments)
	g.Get("/runs", o.listRuns)
	g.Get("/evaluations", o.listEvaluations)
	g.Get("/benchmarks", o.listBenchmarks)
	g.Get("/datasets", o.listDatasets)
	g.Get("/memory-banks", o.listMemoryBanks)
	g.Get("/memory-banks/:id", o.getMemoryBank)
	g.Get("/papers", o.listPapers)
	g.Get("/claims", o.listClaims)
	g.Get("/replications", o.listReplications)
	g.Get("/optimizations", o.listOptimizations)
	g.Get("/releases", o.listReleases)
	g.Get("/receipts", o.listReceipts)
	g.Raw(http.MethodGet, "/stream", o.streamEvents)
	g.Get("/network", o.networkSummary)
	g.Get("/commons", o.listCommons)
	g.Get("/commons/:id", o.getCommonsArtifact)
	g.Get("/federated", o.federated)
	g.Get("/evolution/rounds", o.listEvolutionRounds)
	g.Get("/evolution/rounds/active", o.getActiveEvolutionRound)
	g.Post("/evolution/rounds", o.upsertEvolutionRound, zip.WithStatus(http.StatusCreated))
	g.Get("/evolution/deltas", o.listEvolutionDeltas)
	g.Post("/evolution/deltas", o.submitEvolutionDelta, zip.WithStatus(http.StatusCreated))
	g.Get("/contributions", o.listContributions)
	g.Get("/challenges", o.listChallenges)
	g.Get("/verifications", o.listVerifications)
	g.Get("/rewards", o.listRewards)
	g.Get("/chain", o.chain)
	g.Get("/fleet", o.getFleet)
	g.Post("/agents/heartbeat", o.postAgentHeartbeat)
	g.Delete("/agents/:agent_id", o.deleteAgentHeartbeat)
	g.Raw(http.MethodGet, "/dashboard", o.dashboard)
}

type ops struct{ s *cloud.Service[*state] }

// loadResearch fetches canonical research data with strict visibility isolation
// and graceful degradation when the research peer is unavailable.
func (o ops) loadResearch(ctx context.Context, org string, includePrivate bool) (ResearchData, error) {
	read := func(ctx context.Context) (ResearchData, error) {
		return o.s.State.research.Snapshot(ctx, org, includePrivate)
	}
	var data ResearchData
	var err error
	if includePrivate {
		data, err = read(ctx)
		if err == nil && !canViewPrivateResearchCatalog(ctx) {
			data = stripPrivateZen8Research(data)
		}
	} else {
		data, err = o.s.State.public.Get(ctx, org, func(ctx context.Context) (ResearchData, error) {
			d, err := read(ctx)
			if err != nil {
				return d, err
			}
			return filterPublicResearch(d), nil
		})
	}
	if err != nil {
		// Propagate explicit 403/401 auth refusals; degrade gracefully on transport/peer errors.
		var he *zip.HTTPError
		if ok := asHTTPError(err, &he); ok && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
			return ResearchData{}, err
		}
		o.s.Log.Warn("zoo: research snapshot degraded", "org", org, "err", err)
		return ResearchData{Org: org, PublicOnly: !includePrivate}, nil
	}
	return data, nil
}

func (o ops) loadCatalog(ctx context.Context) []CatalogModelEntry {
	rows, err := o.s.State.catalog.Get(ctx, "all", o.s.State.models.ListModels)
	if err != nil {
		o.s.Log.Warn("zoo: model catalog degraded", "err", err)
		return nil
	}
	return rows
}

func (o ops) loadChain(ctx context.Context) (ChainSnapshot, error) {
	return o.s.State.chain.State(ctx)
}

func visibilityLabel(includePrivate bool) string {
	if includePrivate {
		return "private_included"
	}
	return "public"
}

// ── Handlers ─────────────────────────────────────────────────────────────────

// health reports liveness of /v1/zoo and live readiness of its composed
// upstream sources (research, models, and chain).
func (o ops) health(ctx context.Context, _ *noIn) (*HealthOut, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	t0 := time.Now()
	_, rErr := o.s.State.research.Snapshot(probeCtx, defaultPublicOrg(), false)
	rStatus := UpstreamStatus{Status: "ready", LatencyMS: time.Since(t0).Milliseconds()}
	if rErr != nil {
		rStatus.Status = "degraded"
		if isNoPeerErr(rErr) {
			rStatus.Status = "unavailable"
		}
		rStatus.Detail = "research snapshot unavailable"
	}

	t1 := time.Now()
	_, mErr := o.s.State.models.ListModels(probeCtx)
	mStatus := UpstreamStatus{Status: "ready", LatencyMS: time.Since(t1).Milliseconds()}
	if mErr != nil {
		mStatus.Status = "degraded"
		if isNoPeerErr(mErr) {
			mStatus.Status = "unavailable"
		}
		mStatus.Detail = "model catalog unavailable"
	}

	t2 := time.Now()
	_, cErr := o.s.State.chain.State(probeCtx)
	cStatus := UpstreamStatus{Status: "ready", LatencyMS: time.Since(t2).Milliseconds()}
	if cErr != nil {
		cStatus.Status = "degraded"
		cStatus.Detail = "chain state upstream degraded"
	}

	return &HealthOut{
		OK:        true,
		Subsystem: "zoo",
		Upstreams: HealthUpstreams{
			Research: rStatus,
			Models:   mStatus,
			Chain:    cStatus,
		},
	}, nil
}

// overview returns the aggregated Zoo summary across models, studies, runs,
// datasets, verified discoveries, Satori milestones, federated DSO status,
// shared memory banks / social commons, and live chain state.
func (o ops) overview(ctx context.Context, in *ScopeIn) (*OverviewOut, error) {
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
	catalog := o.loadCatalog(ctx)
	overrides, _ := o.s.State.store.listOverrides(ctx, org)
	models := buildZooModelsScoped(catalog, res, overrides, publicOnly, !allowPrivResearch)
	datasets := buildZooDatasets(res)
	confirmed, falsifications := countDiscoveries(res)
	fed := buildFederated(res, visibilityLabel(allowPrivate))
	commons := buildCommonsArtifacts(res, models, publicOnly)
	banks := buildMemoryBanks(res, models, publicOnly)

	pubBanks := 0
	for _, b := range banks {
		if b.Scope == ScopeZooNetwork {
			pubBanks++
		}
	}
	pubCommons := 0
	for _, c := range commons {
		if c.Scope == ScopeZooNetwork {
			pubCommons++
		}
	}

	chainSummary := ChainOverview{
		Status:       "degraded",
		ZooChainID:   zooChainID,
		HanzoChainID: hanzoChainID,
	}
	if cs, cerr := o.loadChain(ctx); cerr == nil || cs.Cached || !cs.FetchedAt.IsZero() {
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

	gov := liveGovernanceLinks()
	return &OverviewOut{
		Visibility: visibilityLabel(allowPrivate),
		Models: ModelFamilySummary{
			Total:    len(models),
			ByFamily: countByFamily(models),
		},
		StudiesTotal:          len(res.Studies),
		RunsTotal:             len(res.Runs),
		DatasetsTotal:         len(datasets),
		ConfirmedImprovements: confirmed,
		Falsifications:        falsifications,
		ScientificCredit:      confirmed + falsifications,
		SatoriMilestones:      buildSatoriMilestones(res),
		Federated: FederatedOverview{
			Mode:           fed.Mode,
			RecordedRounds: fed.TotalRounds,
			Specs:          []string{"ZIP-0410", "ZIP-0423"},
			GovernanceURL:  zipsGovernanceURL,
		},
		MemoryBanks: MemoryBankOverview{
			Total:           len(banks),
			PublicCount:     pubBanks,
			Endpoint:        "/v1/zoo/memory-banks",
			CommonsTotal:    len(commons),
			CommonsPublic:   pubCommons,
			CommonsEndpoint: "/v1/zoo/commons",
			MarketplaceURL:  zooNetworkURL,
		},
		Chain:             chainSummary,
		Realtime:          realtimeInfo(org),
		FamiliesEndpoint:  "/v1/zoo/families",
		SpecimensEndpoint: "/v1/zoo/specimens/{id}",
		Governance:        &gov,
	}, nil
}

// getSpecimen returns one model specimen or checkpoint by ID with parameter
// counts (null when unknown), observed weights metadata, dataset tags, explicit
// parent lineage, lineage policy, DAO governance, benchmarks, and recent runs.
func (o ops) getSpecimen(ctx context.Context, in *ZooSpecimenIDIn) (*ZooSpecimenOut, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("specimen id is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	g := buildSpecimenGraphScoped(o.loadCatalog(ctx), res, !allowPrivate, !allowPrivResearch)
	node, ok := g.lookup(in.ID)
	if !ok {
		return nil, zip.ErrNotFound("specimen not found")
	}
	cp := node.out
	return &cp, nil
}

// getSpecimenAncestors performs a cycle-safe upstream BFS walk over a
// specimen's base models, merged parents, and pretraining corpora with
// transitive license and decontamination summaries.
func (o ops) getSpecimenAncestors(ctx context.Context, in *ZooSpecimenIDIn) (*ZooAncestorsOut, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("specimen id is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	g := buildSpecimenGraphScoped(o.loadCatalog(ctx), res, !allowPrivate, !allowPrivResearch)
	node, ok := g.lookup(in.ID)
	if !ok {
		return nil, zip.ErrNotFound("specimen not found")
	}
	out := g.walkAncestors(node.out.ID)
	return &out, nil
}

// getSpecimenDescendants performs a cycle-safe downstream walk over derived
// specimens (finetune, adapter, merge, quantized), supporting optional
// ?relation= filtering (returns 422 on invalid relation).
func (o ops) getSpecimenDescendants(ctx context.Context, in *ZooDescendantsIn) (*ZooDescendantsOut, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("specimen id is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)
	relFilter := strings.ToLower(strings.TrimSpace(in.Relation))
	if relFilter != "" && !isValidDescendantRelationFilter(relFilter) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "relation must be one of finetune, adapter, merge, or quantized")
	}
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	g := buildSpecimenGraphScoped(o.loadCatalog(ctx), res, !allowPrivate, !allowPrivResearch)
	node, ok := g.lookup(in.ID)
	if !ok {
		return nil, zip.ErrNotFound("specimen not found")
	}
	out := g.walkDescendants(node.out.ID, relFilter)
	return &out, nil
}

// listModels returns every model in the Model Zoo with real benchmark scores,
// strictly measured 0..100 radar axes (null when unmeasured), telemetry, and
// compatible shared memory banks.
func (o ops) listModels(ctx context.Context, in *ModelsIn) (*ModelsOut, error) {
	if in == nil {
		in = &ModelsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	allowGlobal := allowPrivate && canViewGlobalCatalogWorkspace(ctx)
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(ctx)

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	overrides, _ := o.s.State.store.listOverrides(ctx, org)
	observed := buildZooModelsScoped(o.loadCatalog(ctx), res, overrides, !allowPrivate, !allowPrivResearch)
	tracked, _ := o.s.State.tracker.listModels(ctx)
	all := enrichObservedModels(observed, tracked, !allowGlobal, !allowPrivResearch)

	famFilter := strings.ToLower(strings.TrimSpace(in.Family))
	tierFilter := strings.ToLower(strings.TrimSpace(in.Tier))
	statusFilter := strings.ToLower(strings.TrimSpace(in.Status))
	qFilter := strings.ToLower(strings.TrimSpace(in.Q))
	filtered := make([]ZooModel, 0, len(all))
	for _, m := range all {
		if famFilter != "" &&
			!strings.EqualFold(m.Family, famFilter) &&
			!strings.EqualFold(m.FamilySlug, famFilter) &&
			!strings.Contains(strings.ToLower(m.Family), famFilter) {
			continue
		}
		if tierFilter != "" && !strings.EqualFold(m.Tier, tierFilter) {
			continue
		}
		if statusFilter != "" && !strings.EqualFold(m.Status, statusFilter) {
			continue
		}
		if qFilter != "" {
			hay := strings.ToLower(m.ID + " " + m.Name + " " + m.Family + " " + m.FamilySlug + " " + m.Architecture + " " + m.Foundation + " " + m.Tier)
			if !strings.Contains(hay, qFilter) {
				continue
			}
		}
		filtered = append(filtered, m)
	}

	return &ModelsOut{
		Visibility: visibilityLabel(allowGlobal),
		Data:       filtered,
		Total:      len(filtered),
		ByFamily:   countByFamily(filtered),
	}, nil
}

// getModel returns one Zoo model by ID, including radar axes, benchmarks,
// telemetry, recent runs, shared memory banks, 12-gate format status, provenance,
// and chronological updates (strictly redacting Zen 8 internals on public reads).
func (o ops) getModel(ctx context.Context, in *ModelIDIn) (*ModelDetailOut, error) {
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
	if decoded, err := url.PathUnescape(wantID); err == nil && decoded != "" {
		wantID = decoded
	}

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	overrides, _ := o.s.State.store.listOverrides(ctx, org)
	observed := buildZooModelsScoped(o.loadCatalog(ctx), res, overrides, !allowPrivate, !allowPrivResearch)
	tracked, _ := o.s.State.tracker.listModels(ctx)
	all := enrichObservedModels(observed, tracked, !allowGlobal, !allowPrivResearch)
	for _, m := range all {
		if m.ID == wantID || strings.EqualFold(m.ID, wantID) {
			rec, hasRec, _ := o.s.State.tracker.getModel(ctx, m.ID)
			visPrivate := allowPrivate
			if hasRec {
				recPublicOnly := !allowGlobal || (!allowPrivResearch && isPrivateRecord(rec))
				visPrivate = !recPublicOnly
			}
			out := &ModelDetailOut{
				Visibility: visibilityLabel(visPrivate),
				Model:      m,
			}
			if hasRec {
				recPublicOnly := !allowGlobal || (!allowPrivResearch && isPrivateRecord(rec))
				out.Provenance = buildProvenance(rec, recPublicOnly)
				if !(recPublicOnly && isPrivateRecord(rec)) {
					out.Updates, _ = o.s.State.tracker.listUpdatesScoped(ctx, "", rec.ID, allowGlobal, allowPrivResearch, 30)
				}
			}
			return out, nil
		}
	}
	// Allow direct public metadata lookup for private Zen 8 record (redacted on public reads).
	if rec, ok, _ := o.s.State.tracker.getModel(ctx, wantID); ok {
		recPublicOnly := !allowGlobal || (!allowPrivResearch && isPrivateRecord(rec))
		out := &ModelDetailOut{
			Visibility: visibilityLabel(!recPublicOnly),
			Model:      toPublicSafeZooModel(rec, recPublicOnly),
			Provenance: buildProvenance(rec, recPublicOnly),
		}
		if !(recPublicOnly && isPrivateRecord(rec)) {
			out.Updates, _ = o.s.State.tracker.listUpdatesScoped(ctx, "", rec.ID, allowGlobal, allowPrivResearch, 30)
		}
		return out, nil
	}
	return nil, zip.ErrNotFound("model not found")
}

// listDatasets indexes training & evaluation datasets referenced across visible
// research studies, benchmarks, runs, and artifacts.
func (o ops) listDatasets(ctx context.Context, in *DatasetsIn) (*DatasetsOut, error) {
	if in == nil {
		in = &DatasetsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	all := buildZooDatasets(res)

	dom := strings.ToLower(strings.TrimSpace(in.Domain))
	q := strings.ToLower(strings.TrimSpace(in.Q))
	out := make([]ZooDataset, 0, len(all))
	for _, ds := range all {
		if dom != "" && !strings.EqualFold(ds.Domain, dom) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(ds.ID + " " + ds.Name + " " + ds.Domain + " " + strings.Join(ds.Tags, " "))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, ds)
	}
	return &DatasetsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       out,
		Total:      len(out),
	}, nil
}

// listRuns provides a filterable, cursor-paginated explorer across all visible
// training, evolution, inference, systems, memory, federated, and benchmark runs.
func (o ops) listRuns(ctx context.Context, in *RunsIn) (*RunsOut, error) {
	if in == nil {
		in = &RunsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	limit := in.Limit
	if limit < 0 || limit > 200 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "limit must be 1 to 200")
	}
	if limit == 0 {
		limit = 50
	}
	offset, ok := decodeRunCursor(strings.TrimSpace(in.Cursor))
	if !ok {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid cursor")
	}

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	all := buildZooRuns(res, !allowPrivate)

	dom := strings.ToLower(strings.TrimSpace(in.Domain))
	modelF := strings.ToLower(strings.TrimSpace(in.Model))
	studyF := strings.ToLower(strings.TrimSpace(in.Study))
	benchF := strings.ToLower(strings.TrimSpace(in.Benchmark))
	sciF := strings.ToLower(strings.TrimSpace(in.Scientist))
	outF := strings.ToLower(strings.TrimSpace(in.Outcome))
	q := strings.ToLower(strings.TrimSpace(in.Q))

	matched := make([]ZooRun, 0, len(all))
	for _, r := range all {
		if dom != "" && !strings.EqualFold(r.Domain, dom) {
			continue
		}
		if modelF != "" && !strings.EqualFold(r.Model, modelF) && !strings.Contains(strings.ToLower(r.Model), modelF) {
			continue
		}
		if studyF != "" && !strings.EqualFold(r.Study, studyF) {
			continue
		}
		if benchF != "" && !strings.EqualFold(r.Benchmark, benchF) {
			continue
		}
		if sciF != "" && !strings.Contains(strings.ToLower(r.Scientist), sciF) {
			continue
		}
		if outF != "" && !strings.EqualFold(r.Outcome, outF) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(r.ID + " " + r.Model + " " + r.Study + " " + r.Benchmark + " " + r.Domain + " " + r.Notes)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		matched = append(matched, r)
	}

	total := len(matched)
	if offset >= total {
		return &RunsOut{
			Visibility: visibilityLabel(allowPrivate),
			Data:       []ZooRun{},
			Total:      total,
		}, nil
	}
	end := offset + limit
	nextCursor := ""
	if end < total {
		nextCursor = encodeRunCursor(end)
	} else {
		end = total
	}
	return &RunsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       matched[offset:end],
		Total:      total,
		NextCursor: nextCursor,
	}, nil
}

// federated returns open network federated training & DSO status (ZIP-0410 /
// ZIP-0423), honestly distinguishing spec_and_reference from live_rounds.
func (o ops) federated(ctx context.Context, in *ScopeIn) (*FederatedOut, error) {
	if in == nil {
		in = &ScopeIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	out := buildFederated(res, visibilityLabel(allowPrivate))
	return &out, nil
}

// chain returns live on-chain Zoo/Hanzo L1 and Quasar consensus state (15s TTL
// cached, graceful degradation on timeout), the newest Proof-of-AI claims the
// Hanzo chain settled, and ZIP links.
func (o ops) chain(ctx context.Context, _ *noIn) (*ChainOut, error) {
	snap, err := o.loadChain(ctx)
	if snap.Anchors == nil {
		snap.Anchors = []PoAIAnchor{}
	}
	out := &ChainOut{
		Status:       "live",
		Cached:       snap.Cached,
		ZooMainnet:   snap.ZooMainnet,
		HanzoMainnet: snap.HanzoMainnet,
		QChain:       snap.QChain,
		Quasar:       snap.Quasar,
		PoAIAnchors:  snap.Anchors,
		Governance:   liveGovernanceLinks(),
	}
	if !snap.FetchedAt.IsZero() {
		out.FetchedAt = snap.FetchedAt.UTC().Format(time.RFC3339)
	}
	if err != nil {
		out.Status = "degraded"
		out.Detail = "chain state upstream temporarily unavailable"
	}
	return out, nil
}

// listMemoryBanks returns cross-model Shared Memory Banks mountable across
// compatible Zoo models and monetizable on zoo.network.
func (o ops) listMemoryBanks(ctx context.Context, in *MemoryBanksIn) (*MemoryBanksOut, error) {
	if in == nil {
		in = &MemoryBanksIn{}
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
	all := buildMemoryBanks(res, models, publicOnly)

	kindF := normalizeMemoryKindFilter(in.Kind)
	modelF := strings.ToLower(strings.TrimSpace(in.CompatibleModel))
	q := strings.ToLower(strings.TrimSpace(in.Q))

	filtered := make([]MemoryBank, 0, len(all))
	for _, b := range all {
		if kindF != "" && !strings.EqualFold(b.Kind, kindF) {
			continue
		}
		if modelF != "" && !containsModelFold(b.CompatibleModels, modelF) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(b.ID + " " + b.Name + " " + b.Description + " " + b.Kind + " " + b.SchemaVersion)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		filtered = append(filtered, b)
	}
	return &MemoryBanksOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       filtered,
		Total:      len(filtered),
	}, nil
}

// getMemoryBank returns one Shared Memory Bank by ID, enforcing scope visibility.
func (o ops) getMemoryBank(ctx context.Context, in *MemoryBankIDIn) (*MemoryBank, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("memory bank id is required")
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
	want := normalizeMemCommonsID(strings.TrimSpace(in.ID))
	for _, b := range buildMemoryBanks(res, models, publicOnly) {
		if b.ID == want || strings.EqualFold(b.ID, want) {
			bc := b
			return &bc, nil
		}
	}
	return nil, zip.ErrNotFound("memory bank not found")
}

// listCommons returns the unified zoo.network Open Network Social Commons feed
// across all shareable AI artifact kinds (weight, mem, agent, dataset, policy,
// system, study). Accepts ?kind=hmem as a backwards-compatible alias for mem.
func (o ops) listCommons(ctx context.Context, in *CommonsIn) (*CommonsOut, error) {
	if in == nil {
		in = &CommonsIn{}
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
	all := buildCommonsArtifacts(res, models, publicOnly)

	kindF := normalizeCommonsKindFilter(in.Kind)
	modelF := strings.ToLower(strings.TrimSpace(in.CompatibleModel))
	q := strings.ToLower(strings.TrimSpace(in.Q))

	filtered := make([]CommonsArtifact, 0, len(all))
	byKind := map[string]int{
		ArtifactKindWeight:  0,
		ArtifactKindMem:     0,
		ArtifactKindAgent:   0,
		ArtifactKindDataset: 0,
		ArtifactKindPolicy:  0,
		ArtifactKindSystem:  0,
		ArtifactKindStudy:   0,
	}
	for _, a := range all {
		if kindF != "" && !strings.EqualFold(a.Kind, kindF) {
			continue
		}
		if modelF != "" && !containsModelFold(a.CompatibleModels, modelF) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(a.ID + " " + a.Name + " " + a.Description + " " + a.Kind + " " + strings.Join(a.Tags, " "))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		filtered = append(filtered, a)
		byKind[a.Kind]++
	}
	return &CommonsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       filtered,
		Total:      len(filtered),
		ByKind:     byKind,
	}, nil
}

// getCommonsArtifact returns one Open Network Social Commons artifact by ID.
func (o ops) getCommonsArtifact(ctx context.Context, in *CommonsIDIn) (*CommonsArtifact, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("commons artifact id is required")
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
	want := normalizeMemCommonsID(strings.TrimSpace(in.ID))
	for _, a := range buildCommonsArtifacts(res, models, publicOnly) {
		if a.ID == want || strings.EqualFold(a.ID, want) {
			ac := a
			return &ac, nil
		}
	}
	return nil, zip.ErrNotFound("commons artifact not found")
}

func normalizeCommonsKindFilter(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "hmem" || k == ".mem" {
		return ArtifactKindMem
	}
	return k
}

func normalizeMemoryKindFilter(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "hmem_episodic" {
		return MemoryKindMemEpisodic
	}
	return k
}

func normalizeMemCommonsID(id string) string {
	if strings.HasPrefix(strings.ToLower(id), "hmem-commons-") {
		return "mem-commons-" + id[len("hmem-commons-"):]
	}
	return id
}

func containsModelFold(models []string, want string) bool {
	return slices.ContainsFunc(models, func(m string) bool {
		return strings.EqualFold(m, want) || strings.Contains(strings.ToLower(m), want)
	})
}

func asHTTPError(err error, target **zip.HTTPError) bool {
	if err == nil {
		return false
	}
	he, ok := err.(*zip.HTTPError)
	if ok {
		*target = he
		return true
	}
	return false
}
