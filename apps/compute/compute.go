package compute

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/fleet"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// state groups the compute backend and org-scoped stores. Keep the compute
// billing scope separate from the historical subsystem meter in Base.
type state struct {
	backend computeBackend
	store   *cloud.OrgStore[*computeStore]
	// fleet is the shared per-org BYO-cluster registry (KMS-sealed kubeconfigs);
	// bill meters the nominal management fee. BYO clusters are MERGED into the
	// managed clusters on /v1/compute/clusters — one fleet surface, two sources.
	fleet        *fleet.Registry
	bill         *cloud.Meter
	reservations *cloud.OrgStore[*reservationStore]
	clock        func() time.Time
}

// ops carries the mounted Service into a TYPED op. zip fixes a typed handler's
// signature at (context.Context, *In) → (*Out, error), so the Service cannot
// arrive as a parameter the way cloud.Handle passes it to a raw handler — it
// arrives on the receiver. Embedding costs nothing and re-plumbs nothing: o.Log
// and o.State reach exactly what s.Log and s.State reach.
//
// A METHOD, not a wrapped free function, is also what makes the surface
// self-documenting: cmd/zipdoc lifts the doc comment off the function NAMED at
// the registration, and an adapter call in that argument position would leave it
// with nothing to read.
type ops struct{ *cloud.Service[state] }

// scope requires a validated request and tenant. The rollback HTTP adapter
// also needs the request to forward the caller's identity.
func scope(ctx context.Context) (*zip.Ctx, string, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, "", principal.RefusedFrom(ctx)
	}
	org, ok := tenant(c)
	if !ok {
		return nil, "", principal.Refused(c)
	}
	return c, org, nil
}

//go:generate go run zap-proto.io/zip/cmd/zipdoc

// Use mounts Compute. Typed operations feed the REST, CLI, MCP and OpenAPI
// surfaces. Polymorphic and streaming responses retain their raw handlers.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("compute: nil app")
	}
	// This key also selects the historical Base.Bill scope. Preserve it until meter migration.
	b := cloud.NewBase(deps, "visor")
	stores := cloud.NewOrgStore[*computeStore](b, "compute", openComputeStore)
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			backend:      newComputeBackend(stores, nil),
			store:        stores,
			fleet:        fleet.New(deps.KMS, luxlog.Default().New("subsystem", "fleet")),
			bill:         cloud.NewMeter(deps, "compute"),
			reservations: cloud.NewOrgStore[*reservationStore](b, "compute", openReservationStore),
		},
	}
	o := ops{s}

	g := app.Group("/v1/compute")
	// Static routes register before their :param siblings so Fiber's
	// registration-order match never lets a machine/cluster id capture a literal.
	g.Get("/machines", o.listMachines,
		zip.WithOperationID("listMachines"), zip.WithTags("compute"))
	// RAW: launch is polymorphic on the wire — a dryRun answers 200 with a
	// price quote verbatim, a real launch answers 201 with a machineView. One typed
	// Out cannot state both, and re-shaping either is a wire break.
	g.Raw(http.MethodPost, "/machines", cloud.Handle(s, launchMachine))
	g.Get("/machines/:id", o.getMachine,
		zip.WithOperationID("getMachine"), zip.WithTags("compute"))
	g.Delete("/machines/:id", o.deleteMachine,
		zip.WithOperationID("deleteMachine"), zip.WithTags("compute"))

	g.Get("/gpus/alerts", o.gpuAlerts,
		zip.WithOperationID("listGpuAlerts"), zip.WithTags("compute"))
	g.Get("/gpus", o.listGPUs,
		zip.WithOperationID("listGpus"), zip.WithTags("compute"))

	// BYO fleet: the org's bring-your-own machines that dialed in via
	// `hanzo link`. Raw list here; the same workers are folded into
	// /v1/compute/machines and /v1/compute/gpus above (provider="byo") so the
	// console's existing pages show them alongside managed compute.
	g.Get("/fleet/workers", o.listFleetWorkers,
		zip.WithOperationID("listFleetWorkers"), zip.WithTags("fleet"))
	// The org's gpu-jobs fleet queue: list, submit (research.bench / studio.render / fn.run),
	// inspect one job + its result, or cancel a queued/running job. Deeper literals
	// register before bare /v1/compute/fleet so neither shadows the other.
	g.Get("/fleet/jobs", o.listFleetJobs,
		zip.WithOperationID("listFleetJobs"), zip.WithTags("fleet"))
	g.Post("/fleet/jobs", o.submitFleetJob,
		zip.WithOperationID("submitFleetJob"), zip.WithTags("fleet"))
	g.Get("/fleet/jobs/:id", o.getFleetJob,
		zip.WithOperationID("getFleetJob"), zip.WithTags("fleet"))
	g.Post("/fleet/jobs/:id/cancel", o.cancelFleetJob,
		zip.WithOperationID("cancelFleetJob"), zip.WithTags("fleet"))
	// Atomic multi-node exclusive fleet machine reservations. Exposed flat at
	// /v1/compute/reservations and at /v1/compute/fleet/reservations (aliased at
	// /v1/fleet/reservations). Enforced by /v1/flow/jobs, submitFleetJob, and worker claims.
	g.Get("/reservations", o.listFleetReservations,
		zip.WithOperationID("listComputeReservations"), zip.WithTags("compute"))
	g.Post("/reservations", o.createFleetReservation,
		zip.WithStatus(http.StatusCreated),
		zip.WithOperationID("createComputeReservation"), zip.WithTags("compute"))
	g.Delete("/reservations/:id", o.deleteFleetReservation,
		zip.WithOperationID("deleteComputeReservation"), zip.WithTags("compute"))
	g.Get("/fleet/reservations", o.listFleetReservations,
		zip.WithOperationID("listFleetReservations"), zip.WithTags("fleet"))
	g.Post("/fleet/reservations", o.createFleetReservation,
		zip.WithStatus(http.StatusCreated),
		zip.WithOperationID("createFleetReservation"), zip.WithTags("fleet"))
	g.Delete("/fleet/reservations/:id", o.deleteFleetReservation,
		zip.WithOperationID("deleteFleetReservation"), zip.WithTags("fleet"))
	exposeReservationCheck(s.State.reservations)
	// BYO workers self-report GPU utilization here (POST); the GET on the same path
	// (listFleetSamples, below) reads the org's series back.
	g.Post("/fleet/samples", o.ingestSample,
		zip.WithOperationID("recordFleetSample"), zip.WithTags("fleet"))
	// The unified board: every compute source the org has, each with its latest
	// utilization, plus the series behind it (board.go). The deeper literals
	// register before the bare /v1/compute/fleet so neither can shadow the other.
	g.Get("/fleet/samples", o.listFleetSamples,
		zip.WithOperationID("listFleetSamples"), zip.WithTags("fleet"))
	g.Get("/fleet", o.listFleet,
		zip.WithOperationID("listFleet"), zip.WithTags("fleet"))

	g.Get("/clusters", o.listClusters,
		zip.WithOperationID("listClusters"), zip.WithTags("compute"))
	// BYO: attach an existing cluster (kubeconfig) or detach one. Managed
	// clusters (managed DOKS) + BYO ones surface together on
	// GET /v1/compute/clusters.
	g.Post("/clusters", o.attachCluster,
		zip.WithOperationID("attachCluster"), zip.WithTags("compute"))
	g.Delete("/clusters/:id", o.detachCluster,
		zip.WithOperationID("detachCluster"), zip.WithTags("compute"))
	g.Post("/clusters/:clusterId/pools", o.createPool,
		zip.WithOperationID("createNodePool"), zip.WithTags("compute"))
	g.Post("/clusters/:clusterId/pools/:poolId/scale", o.scalePool,
		zip.WithOperationID("scaleNodePool"), zip.WithTags("compute"))
	g.Delete("/clusters/:clusterId/pools/:poolId", o.deletePool,
		zip.WithOperationID("deleteNodePool"), zip.WithTags("compute"))

	// Unified /v1/compute/k8s — the ONE Kubernetes noun (k8s.go): DOKS cluster lifecycle
	// (list / detail+nodes / create / delete) plus the fleet-wide worker NODES,
	// through the selected backend. Reads are org-scoped; create/delete are admin-gated (real
	// house-account infra spend). Static /clusters registers before its :id sibling
	// so a cluster id never captures the literal.
	g.Get("/k8s/clusters", o.listK8sClusters,
		zip.WithOperationID("listKubernetesClusters"), zip.WithTags("kubernetes"))
	g.Post("/k8s/clusters", o.createK8sCluster,
		zip.WithOperationID("createKubernetesCluster"), zip.WithTags("kubernetes"))
	g.Get("/k8s/clusters/:id", o.getK8sCluster,
		zip.WithOperationID("getKubernetesCluster"), zip.WithTags("kubernetes"))
	g.Delete("/k8s/clusters/:id", o.deleteK8sCluster,
		zip.WithOperationID("deleteKubernetesCluster"), zip.WithTags("kubernetes"))
	g.Get("/k8s/nodes", o.listK8sNodes,
		zip.WithOperationID("listKubernetesNodes"), zip.WithTags("kubernetes"))

	// Both catalog endpoints preserve provider-specific fields through catalogList.
	g.Get("/regions", o.regions)
	g.Get("/sizes", o.sizes)

	// Native BYOC cloud provider registry (persisted in Cloud's per-org Postgres
	// store; credentials are referenced via KMS paths only).
	g.Get("/providers", o.listProviders,
		zip.WithOperationID("listComputeProviders"), zip.WithTags("compute"))
	g.Post("/providers", o.upsertProvider,
		zip.WithOperationID("upsertComputeProvider"), zip.WithTags("compute"))
	g.Delete("/providers/:name", o.deleteProvider,
		zip.WithOperationID("deleteComputeProvider"), zip.WithTags("compute"))

	// A machine's AGENT — thin proxy over vm's binding surface (mark a machine as
	// running the @hanzo/bot runtime for a cloud Agent).
	//
	// One noun, one address, and the METHOD carries the verb. This surface used to
	// spell one resource three ways — POST .../bind-agent to create, GET and DELETE
	// .../agent-binding to read and remove, GET /v1/agent-bindings to list — so a
	// caller had to learn that create lives at a different path from its own read,
	// and every projection published three names for one thing. A machine hosts at
	// most one agent, so it is a to-one sub-resource: singular at the member,
	// plural at the collection, which is the same rule everywhere else.
	//
	// PUT, not POST, because binding is idempotent: re-binding the same agent to
	// the same machine is the state the caller asked for, not a second binding.
	//
	// vm now answers on these SAME four addresses, so the translation bots.go used
	// to keep is gone rather than moved — one spelling end to end.
	g.Get("/machines/agents", o.listAgents,
		zip.WithOperationID("listMachineAgents"), zip.WithTags("compute"))
	g.Put("/machines/:id/agent", o.bindAgent,
		zip.WithOperationID("bindMachineAgent"), zip.WithTags("compute"))
	g.Get("/machines/:id/agent", o.getAgent,
		zip.WithOperationID("getMachineAgent"), zip.WithTags("compute"))
	g.Delete("/machines/:id/agent", o.unbindAgent,
		zip.WithOperationID("unbindMachineAgent"), zip.WithTags("compute"))

	// A BOT MACHINE IS A MACHINE, AND IT IS ASKED FOR AS ONE. It was /v1/compute/bots
	// — a second noun for a machine with a kind and an agent bound to it, which put
	// the word "bot" at two addresses meaning two different things (the bot RUN is
	// /v1/bot, and it belongs to apps/bot). The composition did not change; only the
	// address did:
	//
	//	list   GET  /v1/compute/machines?kind=bot   (joined with each binding)
	//	get    GET  /v1/compute/machines/:id        (its binding rides the view)
	//	launch POST /v1/compute/machines {kind:bot} (agent created, then bound)
	//	delete DELETE /v1/compute/machines/:id      (unbinds, then deletes)
	//	stop   DELETE /v1/compute/machines/:id/agent
	//
	// RAW: /:action is a verb dispatch, not a resource. `message` streams the
	// bound agent's answer back VERBATIM, and `computer` relays hanzod's answer
	// (status, Content-Type and body) the same way — an Out would re-encode both
	// and turn a passthrough into a second answer.
	g.Raw(http.MethodPost, "/machines/:id/:action", cloud.Handle(s, botAction))

	// Top-level /v1/gpus resource group, orthogonal and composable with /v1/devices.
	mountGPURoutes(app, o)

	s.Log.Info("compute surface mounted", "mode", s.State.backend.Mode(),
		"target", s.State.backend.Target(), "serviceAuth", serviceClientID() != "", "brand", cloud.Brand())
	return nil
}

// tenant returns the organization from the validated principal.
func tenant(c *zip.Ctx) (string, bool) { return principal.Org(c) }

// project resolves the org SUB-SCOPE (principal.Project) that shards the BYO fleet
// registry within an org. The default project keeps the legacy org-only shard, so
// single-project callers are unchanged. Managed clusters (managed node pools) stay
// org-scoped; only the BYO fleet registry is project-sharded.
func project(c *zip.Ctx) string { return principal.Project(c) }

// ---- machines ----

// managedMachines adds Kubernetes workers missing from backend inventory.
// Preserve inventory order and deduplicate worker references by ID or name.
func managedMachines(s *cloud.Service[state], c *zip.Ctx, org string) []machineRecord {
	var registry, nodes []machineRecord
	var err error
	if registry, err = s.State.backend.ListMachines(c.Context(), c, org); err != nil {
		// A backend blip must not hide the org's OTHER machine source (its BYO fold).
		s.Log.Warn("compute machines failed; managed machines omitted", "org", org, "err", err)
		registry = nil
	}
	if list, ok, err := s.State.backend.ListK8sNodes(c.Context(), c, org); err != nil {
		s.Log.Warn("compute k8s nodes failed; DOKS nodes omitted", "org", org, "err", err)
	} else if !ok {
		s.Log.Warn("compute k8s nodes answered without a nodes list; DOKS nodes omitted", "org", org)
	} else {
		nodes = list
	}

	out := make([]machineRecord, 0, len(registry)+len(nodes))
	seen := make(map[string]struct{}, 2*(len(registry)+len(nodes)))
	claim := func(m machineRecord) {
		if m.Id != "" {
			seen["id:"+m.Id] = struct{}{}
		}
		if m.Name != "" {
			seen["name:"+m.Name] = struct{}{}
		}
	}
	claimed := func(m machineRecord) bool {
		if m.Id != "" {
			if _, ok := seen["id:"+m.Id]; ok {
				return true
			}
		}
		if m.Name != "" {
			if _, ok := seen["name:"+m.Name]; ok {
				return true
			}
		}
		return false
	}
	for _, m := range registry {
		out = append(out, m)
		claim(m)
	}
	for _, m := range nodes {
		if claimed(m) {
			continue
		}
		out = append(out, m)
		claim(m)
	}
	return out
}

// machineRef addresses ONE machine. It is flat on purpose: zip binds a path
// segment onto the TOP-LEVEL field whose json name matches, so an id nested in
// an embedded struct would silently never bind.
type machineRef struct {
	// ID is the machine's org-scoped NAME — the stable key Compute uses for a
	// machine by (owner/name), not the ephemeral provider id.
	ID string `json:"id"`
}

// machineList is the org's compute inventory, one row per machine.
type machineList struct {
	// Machines is every machine the org has: managed and BYO together.
	Machines []machineView `json:"machines"`
}

// machineQuery narrows the list. Kind is vm's own tag filter — "bot" selects the
// machines that host a bot runtime, which is what /v1/compute/bots used to be: a
// bot machine is not a second noun, it is a machine with a kind and an agent
// bound to it, so it is asked for here rather than at an address of its own.
//
// It is a STRING and not a typed enum because vm owns the vocabulary: a kind we
// have never heard of is vm's to reject, not ours to hide.
type machineQuery struct {
	Kind string `json:"-" url:"kind"`
}

// listMachines returns managed machines, Kubernetes workers and linked machines.
// If an inventory source fails, the response can omit machines from that source.
//
// Response: {"machines":[{"id":"web-1","name":"Web 1","region":"sfo3","type":"s-2vcpu-4gb","status":"running","provider":"digitalocean","publicIp":"1.2.3.4","vcpu":2,"mem":"4 GB"}]}
func (o ops) listMachines(ctx context.Context, in *machineQuery) (*machineList, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	machines := managedMachines(o.Service, c, org)
	// Join the org's bindings ONCE (O(1), not N+1), keyed by the machine id vm
	// binds by. Enrichment only: a bindings read failure never blanks the list, and
	// it is asked for only when the caller selected the kind that has bindings.
	byMachine := map[string]*agentBinding{}
	if kind == "bot" {
		if bindings, err := o.State.backend.ListAgents(ctx, c, org); err == nil {
			for i := range bindings {
				byMachine[bindings[i].Name] = &bindings[i]
			}
		}
	}
	out := make([]machineView, 0, len(machines))
	for _, m := range machines {
		if kind == "bot" && !machineIsBot(m) {
			continue
		}
		out = append(out, toBotView(m, byMachine[cmp.Or(m.Id, m.Name)]))
	}
	if kind != "" {
		// A kind selects vm-provisioned machines by their launch-time tag; a BYO
		// machine that dialed in carries none, so it is not a member of any kind.
		return &machineList{Machines: out}, nil
	}
	// Fold in the org's BYO machines (provider="byo") so the console's Machines
	// page shows dialed-in GPUs next to managed ones.
	for _, w := range byoWorkers(ctx, org) {
		out = append(out, byoMachineView(w))
	}
	return &machineList{Machines: out}, nil
}

// getMachine returns one of the caller org's machines by its org-scoped name.
// Compute scopes the lookup by owner/name, so an id belonging to another tenant
// resolves to not-found rather than another org's machine.
//
// Response: {"id":"web-1","name":"Web 1","region":"sfo3","type":"s-2vcpu-4gb","status":"running","publicIp":"1.2.3.4","vcpu":2}
func (o ops) getMachine(ctx context.Context, in *machineRef) (*machineView, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.ID)
	if name == "" {
		return nil, zip.ErrBadRequest("machine id required")
	}
	m, ok, err := o.State.backend.GetMachine(ctx, c, org, name)
	if err != nil {
		return nil, err
	}
	if !ok || (m.Name == "" && m.Id == "") {
		return nil, zip.ErrNotFound("machine not found")
	}
	// Attach the agent binding, best-effort. A machine that runs a bot reads whole
	// from this one address instead of from a second noun; a machine with nothing
	// bound leaves both fields absent, which IS the "not bound" signal.
	if binding, bok, _ := o.State.backend.GetAgent(ctx, c, org, name); bok && binding.identifies() {
		v := toBotView(m, &binding)
		return &v, nil
	}
	v := toMachineView(m)
	return &v, nil
}

// ---- compute catalog (regions / sizes) ----

// Regions lists the regions a machine can be launched in.
//
// The catalog is GLOBAL — identical for every tenant — so no owner is forwarded
// upstream. It is still org-gated, because a catalog is a map of what this
// deployment can spend money in and an anonymous caller has no business reading it.
func (o ops) regions(ctx context.Context, _ *cloud.Unit) (*catalogList, error) {
	c, _, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	data, err := o.State.backend.ListRegions(ctx, c)
	if err != nil {
		return nil, err
	}
	return &data, nil
}

// Sizes lists the machine sizes available to launch, with their specifications.
//
// Global and org-gated, exactly as the region catalog is, and for the same reasons.
func (o ops) sizes(ctx context.Context, _ *cloud.Unit) (*catalogList, error) {
	c, _, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	data, err := o.State.backend.ListSizes(ctx, c)
	if err != nil {
		return nil, err
	}
	return &data, nil
}

// catalogList preserves the provider-specific region or size payload.
type catalogList json.RawMessage

// MarshalJSON carries the upstream payload through unchanged. This is what makes
// the RawMessage publish as an open schema instead of as a byte array: zip asks
// whether a type marshals itself before asking what it is made of.
func (l catalogList) MarshalJSON() ([]byte, error) {
	if len(l) == 0 {
		return []byte("null"), nil
	}
	return l, nil
}

// UnmarshalJSON captures the upstream payload verbatim.
func (l *catalogList) UnmarshalJSON(raw []byte) error {
	*l = append((*l)[:0], raw...)
	return nil
}

type launchReq struct {
	Name         string `json:"name"`
	Size         string `json:"size"`
	InstanceType string `json:"instanceType"`
	Region       string `json:"region"`
	DryRun       bool   `json:"dryRun"`
	// Kind is vm's machine kind. "bot" launches a machine that hosts a bot runtime
	// AND the agent it runs, in that order — see launchBotWith. Empty is an
	// ordinary machine. Any other value is vm's to accept or reject.
	Kind string `json:"kind"`
	// Agent, Model and Instructions configure the agent a kind=bot launch creates
	// and binds. They are read only on that path; an ordinary machine runs nothing
	// and ignores them.
	Agent        string `json:"agent"`
	Model        string `json:"model"`
	Instructions string `json:"instructions"`
}

// Raw launches and streaming actions supply their help directly to the registry.
func init() {
	spec.Describe("/v1/compute/machines", http.MethodPost,
		"Launch a metered machine for your org, or price one first with dryRun",
		"Provisions a machine owned by the caller's org and answers 201 with the machine. "+
			"Send `dryRun: true` to get a PRICE QUOTE instead: 200 with the upstream quote passed "+
			"through verbatim, nothing launched and nothing spent. Two response shapes on one "+
			"address is the rule to know, and it is why this is not a typed op.\n\n"+
			"Metering is not this plane's: the launch fronts the compute provider's resell "+
			"endpoint, which owns the balance gate and the per-hour meter, and cloud only forwards "+
			"the tenant. Ownership is the validated principal's org and is never read from the "+
			"body, so a launch always lands in the caller's OWN tenant and the machine it creates "+
			"is only ever visible to that tenant. Fails closed: a validated principal is required "+
			"(401 without one) and `size` (or its `instanceType` alias) is required (400).")
	spec.Describe("/v1/compute/machines/:id/:action", http.MethodPost,
		"Message a bot, drive its machine, or stop it, by naming the action in the path",
		"Dispatches one verb against a bot the caller's org owns. `message` runs the bot's bound "+
			"agent with the request body as the message and streams the agent's answer back "+
			"VERBATIM — the upstream body, its content type and its status — so a message is a "+
			"real agent run, recorded, billed and traced exactly like any other, under the "+
			"caller's own identity rather than a fabricated one.\n\n"+
			"`computer` drives the machine's GUI. Its body is `{\"action\":\"…\",\"args\":{…},"+
			"\"approval\":true}`. The action vocabulary and the read/act split are hanzod's: reads "+
			"(screenshot, screen_size, position, window lists, info, health…) are open; every act "+
			"(click, type, key, scroll, drag, focus, batch, …) needs approval evidence — either "+
			"`approval: true` or an `X-Hanzo-Approve: true` header — which is forwarded to hanzod "+
			"along with the action. An unrecognised action is treated as an act and refused without "+
			"approval. hanzod keeps the audit record; Cloud never logs screen pixels, typed text or "+
			"credentials, and passes the upstream status, Content-Type and body back unchanged. The "+
			"relay needs Visor's `POST /v1/machines/{owner}/{name}/computer`; where Visor does not "+
			"serve it the route answers 503 rather than fabricating a transport. A machine that does "+
			"not exist in the caller's org, or has no bound agent, is refused before any relay.\n\n"+
			"`stop` and `pause` are the same single honest capability: they halt the runtime by "+
			"unbinding the agent while LEAVING THE MACHINE UP, so the bot stops answering but keeps "+
			"costing — rebind to resume, or delete the bot to tear it down. Stopping is idempotent; "+
			"a bot with no binding still reports stopped.\n\n"+
			"Org-scoped and fails closed: a validated principal is required (401 without one) and "+
			"the bot is addressed under the caller's OWN org, so another tenant's id is not "+
			"reachable. An unknown action is a clean 400 naming the four it accepts, never a "+
			"silent no-op, and messaging a bot with no bound agent is a 400.")
}

// launchMachine returns either a price quote or a newly provisioned machine.
func launchMachine(s *cloud.Service[state], c *zip.Ctx) error {
	org, ok := tenant(c)
	if !ok {
		return principal.Refused(c)
	}
	var body launchReq
	if err := c.Bind(&body); err != nil {
		return err
	}
	// Blank is blank. zip's Bind does not trim, and these four are free text that
	// The backend echoes back into the machine we render — a name of "   " came back and
	// won the choice against the real id.
	body.Name = strings.TrimSpace(body.Name)
	body.Size = strings.TrimSpace(body.Size)
	body.InstanceType = strings.TrimSpace(body.InstanceType)
	body.Region = strings.TrimSpace(body.Region)
	// A bot machine is a machine, so it is launched here — but it is a COMPOSITION
	// (agent, then machine, then the binding), and the order is load-bearing: the
	// agent is created first so a bad model fails before anything metered is
	// provisioned. That sequence lives in bots.go and is entered, not restated.
	if strings.EqualFold(strings.TrimSpace(body.Kind), "bot") {
		return launchBotWith(s, c, org, botLaunchReq{
			Name: body.Name, Agent: body.Agent, Model: body.Model,
			Instructions: body.Instructions, Size: body.Size,
			InstanceType: body.InstanceType, Region: body.Region, DryRun: body.DryRun,
		})
	}
	if cmp.Or(body.Size, body.InstanceType) == "" {
		return zip.ErrBadRequest("size is required")
	}
	out, err := s.State.backend.LaunchMachine(c.Context(), c, org, body)
	if err != nil {
		return err
	}
	// dryRun: pass price quote through unchanged.
	if body.DryRun {
		return c.JSON(http.StatusOK, out.Quote)
	}
	return c.JSON(http.StatusCreated, toMachineView(out.Machine))
}

// Every delete here answers 204 and returns *cloud.Unit to say so: zip writes 204
// for a nil Out, and an ANONYMOUS struct has no name for the spec to $ref — which
// is what makes the document state "204 no content" instead of promising a body.
// (This paragraph is deliberately NOT part of the doc comment below: zipdoc lifts
// that one into the published spec, and how the Go type spells "no content" is
// not something an API reader needs to know.)

// deleteMachine terminates a machine in the authenticated organization and returns 204.
func (o ops) deleteMachine(ctx context.Context, in *machineRef) (*cloud.Unit, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.ID)
	if name == "" {
		return nil, zip.ErrBadRequest("machine id required")
	}
	// Unbind first, best-effort: a machine running a bot has an agent bound to it,
	// and terminating the machine without detaching the runtime leaves the binding
	// pointing at something that is gone.
	_ = o.State.backend.UnbindAgent(ctx, c, org, name)
	if err := o.State.backend.DeleteMachine(ctx, c, org, name); err != nil {
		return nil, err
	}
	return nil, nil
}

// ---- GPUs (derived from the org's real GPU machines) ----

// gpuList is the per-accelerator inventory: one row per physical card, not per
// machine — a gpu-h100x8 node contributes eight rows.
type gpuList struct {
	// GPUs is every accelerator the org has, from managed GPU machines and from BYO
	// workers alike.
	GPUs []gpuView `json:"gpus"`
}

// gpuAlertList is the GPU alert inventory.
type gpuAlertList struct {
	// Alerts is empty until a GPU alert source is connected.
	Alerts []any `json:"alerts"`
}

// listGPUs returns one row per physical accelerator the caller's org has, derived
// from its real GPU machines (the size slug says how many cards a node holds) and
// from the accelerators BYO workers report through nvidia-smi.
//
// The managed inventory omits unavailable telemetry.
//
// Response: {"gpus":[{"id":"gpu-1#0","name":"gpu-1","model":"H100","region":"nyc2","status":"running","machine":"gpu-1","provider":"digitalocean"}]}
func (o ops) listGPUs(ctx context.Context, _ *cloud.Unit) (*gpuList, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]gpuView, 0)
	// Same managed-machine union as listMachines (registry + live DO, deduped), so
	// a GPU droplet present only in the live DO list is not hidden from the GPUs page.
	for _, m := range managedMachines(o.Service, c, org) {
		out = append(out, gpusFromMachine(m)...)
	}
	// Fold in the org's BYO accelerators (provider="byo") so the console's GPUs
	// page lists dialed-in cards with their real model + VRAM.
	for _, w := range byoWorkers(ctx, org) {
		out = append(out, byoGPUViews(w)...)
	}
	return &gpuList{GPUs: out}, nil
}

// gpuAlerts returns an empty list. This endpoint has no connected alert source.
//
// Response: {"alerts":[]}
func (o ops) gpuAlerts(ctx context.Context, _ *cloud.Unit) (*gpuAlertList, error) {
	if _, _, err := scope(ctx); err != nil {
		return nil, err
	}
	return &gpuAlertList{Alerts: []any{}}, nil
}

// ---- clusters (DOKS clusters, projected from managed node pools) ----

// clusterList is the org's ONE fleet of clusters: managed node pools and
// attached BYO clusters in a single list, each row saying which it is (`kind`).
type clusterList struct {
	// Clusters is the merged fleet — kind "managed" for managed, "byo"
	// for an attached kubeconfig.
	Clusters []clusterView `json:"clusters"`
	// Degraded names any source that did not answer, so an empty Clusters means
	// "you have none" only when this is absent. Omitted when everything answered,
	// so a healthy response is unchanged. See degraded.go.
	Degraded []sourceFailure `json:"degraded,omitempty"`
}

// listClusters combines managed node pools with the project's attached clusters.
// Check degraded for managed inventory errors.
//
// Response: {"clusters":[{"doksClusterId":"cl-1","name":"prod","status":"running","nodePools":[{"poolId":"p-1","name":"gpu","size":"gpu-h100x8-640gb","count":2}],"nodeSize":"gpu-h100x8-640gb","nodeCount":2,"kind":"managed"}]}
func (o ops) listClusters(ctx context.Context, _ *cloud.Unit) (*clusterList, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	pools, err := o.State.backend.ListNodePools(ctx, c, org)
	var down []sourceFailure
	if err != nil {
		down = managedSourceFailure(err)
		o.Log.Warn("compute pools failed; returning BYO-only cluster list", "org", org, "err", err)
		pools = nil
	}
	// ONE fleet surface: managed clusters (managed node pools) + the org's BYO ones,
	// the latter sharded by the caller's project sub-scope.
	clusters := clustersFromPools(pools)
	clusters = append(clusters, byoClusters(ctx, o.Service, org, project(c))...)
	return &clusterList{Clusters: clusters, Degraded: down}, nil
}

// poolCreate takes the cluster ID from the path and a provider selector from the request.
type poolCreate struct {
	// ClusterID is the cluster to add the pool to, from the URL path.
	ClusterID string `json:"clusterId"`
	// Provider selects a backend-supported cloud. Native provisioning currently
	// accepts the platform DigitalOcean account using "digitalocean".
	Provider string `json:"provider"`
	// Name is the pool's name.
	Name string `json:"name"`
	// Size is the provider size slug for each node (e.g. "s-4vcpu-8gb").
	Size string `json:"size"`
	// Count is how many nodes the pool starts with.
	Count int `json:"count"`
	// MinNodes is the floor the autoscaler may not shrink the pool below. Ignored
	// unless AutoScale is set.
	MinNodes int `json:"minNodes"`
	// MaxNodes is the ceiling the autoscaler may not grow the pool past, and so the
	// bound on what this pool can spend. Ignored unless AutoScale is set.
	MaxNodes int `json:"maxNodes"`
	// AutoScale turns the provider's cluster autoscaler on for this pool.
	AutoScale bool `json:"autoScale"`
}

// createPool adds a node pool to a managed cluster and returns the provider response.
// Requires an organization administrator or platform super administrator.
//
// Example: {"provider":"digitalocean","name":"gpu","size":"gpu-h100x8-640gb","count":2,"autoScale":false}
// Response: {"poolId":"p-1","name":"gpu","size":"gpu-h100x8-640gb","count":2}
func (o ops) createPool(ctx context.Context, in *poolCreate) (*nodePoolView, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireClusterAdmin(c); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Provider) == "" {
		return nil, zip.ErrBadRequest("provider is required")
	}
	created, err := o.State.backend.CreateNodePool(ctx, c, org, in)
	if err != nil {
		return nil, err
	}
	cloud.Created(ctx)
	v := toNodePoolView(created)
	return &v, nil
}

// poolScale is the resize request: which pool, and how many nodes it should have.
type poolScale struct {
	// ClusterID is the cluster holding the pool, from the URL path.
	ClusterID string `json:"clusterId"`
	// PoolID is the pool to resize, from the URL path — the `poolId` a cluster read
	// reports for it. Required.
	PoolID string `json:"poolId"`
	// Provider optionally confirms the native pool binding.
	Provider string `json:"provider"`
	// Count is the node count to scale TO — an absolute target, not a delta, and
	// never negative.
	Count int `json:"count"`
}

// scalePool sets the requested node count. Health and availability require a separate read.
// Requires an organization administrator or platform super administrator.
//
// Example: {"provider":"digitalocean","count":4}
// Response: {"poolId":"p-1","name":"gpu","size":"gpu-h100x8-640gb","count":4}
func (o ops) scalePool(ctx context.Context, in *poolScale) (*nodePoolView, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireClusterAdmin(c); err != nil {
		return nil, err
	}
	poolID := strings.TrimSpace(in.PoolID)
	if poolID == "" {
		return nil, zip.ErrBadRequest("poolId required")
	}
	if in.Count < 0 {
		return nil, zip.ErrBadRequest("count must be non-negative")
	}
	scaled, err := o.State.backend.ScaleNodePool(ctx, c, org, in)
	if err != nil {
		return nil, err
	}
	v := toNodePoolView(scaled)
	return &v, nil
}

// poolRef addresses ONE node pool for deletion.
type poolRef struct {
	// ClusterID and PoolID address the pool, from the URL path.
	ClusterID string `json:"clusterId"`
	PoolID    string `json:"poolId"`
	// Provider optionally confirms the native pool binding via ?provider=.
	Provider string `json:"provider"`
}

// deletePool removes the specified pool from the caller's organization and returns 204.
// Requires an organization administrator or platform super administrator.
func (o ops) deletePool(ctx context.Context, in *poolRef) (*cloud.Unit, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireClusterAdmin(c); err != nil {
		return nil, err
	}
	poolID := strings.TrimSpace(in.PoolID)
	if poolID == "" {
		return nil, zip.ErrBadRequest("poolId required")
	}
	if err := o.State.backend.DeleteNodePool(ctx, c, org, in); err != nil {
		return nil, err
	}
	return nil, nil
}
