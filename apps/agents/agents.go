package agents

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"

	"hanzo.ai/cloud/internal/aimodel"
	"hanzo.ai/cloud/sdk/text"

	luxlog "lux.network/log"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"hanzo.ai/cloud/apps/tools"
	"hanzo.ai/cloud/client"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/infer"
	"zap-proto.io/zip"
)

// agentTracer emits the per-run/per-step agent spans (shipped over ZAP to
// o11y). A run is one root span; each step nests an LLM GenAI client span.
//
// IT IS A FUNCTION, AND IT HAS TO BE. As a package-level `var` it called
// otel.Tracer at INIT — before serve.go installs the process-global provider —
// and pinned a tracer from the provider that existed beforehand. Every
// agent.run, agent.step and agent.tool span was then recorded by a tracer whose
// provider never became the real one, so they were built and went nowhere:
// event.span carried 700+ `chat {model}` spans and, over the same days, ZERO
// beginning with `agent`. Resolving per call always yields the CURRENT global
// provider, so no ordering between package init and telemetry install can
// silence this again.
//
// The ai module hit the same thing and fixed it by capturing the tracer
// immediately AFTER installing the provider (object/telemetry.go
// captureGenAITracer, via AdoptHostTracerProvider). That works and needs a
// caller to remember the order; this needs nothing.
func agentTracer() trace.Tracer { return otel.Tracer("hanzo.ai/cloud/agents") }

// nameRE constrains an agent's org-unique name at the create boundary — the one
// place a name is written. Path addressing (Store.Resolve, parameterized) accepts
// the name OR the `agent_...` id, so it needs no separate path validation.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

const (
	maxInstructions = 32 * 1024 // system prompt cap
	maxInput        = 128 * 1024
	// maxRef bounds the free-text bot-lifecycle references (compute machine id,
	// service-account id). They are opaque identifiers, not documents — a
	// generous 256 keeps a client from bloating the per-org SQLite with a
	// multi-megabyte "id".
	maxRef = 256
	// maxAvatarSource bounds the page an avatar image is described on, and
	// maxAvatarLicence the licence's short name: a link and a few words.
	maxAvatarSource  = 2048
	maxAvatarLicence = 128

	// agentFeeEnvPrefix is the operator knob for an optional flat per-run
	// surcharge. Inference is already metered per-token by MeteredAIClient
	// (sdk/metered_ai.go) and runtime per-hour by apps/agents/meter.go, so the
	// flat per-run surcharge defaults to 0 (cloud.FeeCents(..., 0)) rather than
	// cloud.DefaultResourceFeeCents ($1.00), which double-billed every agent run
	// on top of token metering. Operators can still set CLOUD_AGENT_FEE_CENTS to
	// enable a flat per-run surcharge.
	//
	// The knob's name is client.AgentFeeEnv because the payment rail prices the
	// same fee from it (client.AgentRun, apps/x402 metered.go).
	agentFeeEnvPrefix = client.AgentFeeEnv
	// meterKind is the commerce "provider"/attribution label for agent spend —
	// the task's product:"agent". One value so every agent run (HTTP or
	// scheduled) is attributed identically.
	meterKind = "agent"
	// schedulerActor is the Actor recorded on a scheduled run that has no IAM
	// service account bound. Real service-account identity (the keystone) rides
	// in Agent.ServiceAccountID when present.
	schedulerActor = "scheduler"
	// maxLongRunningPerOrg caps an org's scheduler footprint: how many scheduled
	// long-running agents it may create. Each scheduled agent adds recurring
	// gate+run+debit load to the shared store, so a per-org bound stops one
	// tenant from self-amplifying the once-a-minute scan. Sized for a multi-venture
	// studio (1,133+ roles across 7 functions) and overridable by ops via
	// CLOUD_AGENT_MAX_LONG_RUNNING.
	maxLongRunningPerOrg = 1200
	longRunningCapEnv    = "CLOUD_AGENT_MAX_LONG_RUNNING"
)

// state is agents' own data; the shared deps (logger, brand, KMS) live in the
// embedded cloud.Base, reached as s.Log etc. bill is KEPT here on purpose: it is
// the "agent"-provider meter (the commerce attribution + spend-cap scope key),
// deliberately distinct from the subsystem's own Base.Bill, so it is NOT lifted.
type state struct {
	// stores is the per-org agents database set: one SQLite file per org under
	// {DataDir}/orgs/{slug}/agents.db, opened on first touch and cached. It
	// replaced a single fleet-wide agents.db whose one connection every org's
	// every event append queued behind. Reached ONLY through storeFor — see
	// tenancy.go for why that is the whole isolation argument.
	stores *cloud.OrgStore[*Store]
	ai     infer.Client
	// failoverModel is the reliable model a run falls over to when the agent's own
	// model stays throttled (429/overloaded) after bounded retries
	// (deps.AIFallbackModel, defaulting to aimodel.FallbackModel). It makes an
	// autonomous bot reply
	// still land when the throttled default flash model is overloaded. Empty
	// disables failover (retry-only). Only the run path reads it — interactive
	// chat is untouched.
	failoverModel string
	// bill is the shared per-org gate+meter (reuses deps.Metering, the ONE
	// commerce client — the same object ml/provisioning use). A nil meter
	// makes Authorize allow and Record a no-op, so an unconstructed deployment runs
	// agents without billing rather than failing closed on a missing ledger.
	bill *cloud.Meter
	// sched is the long-running-agent scheduler; nil until started, stopped on
	// Shutdown. It shares the Service so it runs agents through the SAME runAgent path.
	sched       *scheduler
	activeSched atomic.Pointer[scheduler]

	// stopSweep ends the periodic pass that reaps finished sessions and bills the
	// runtime of the ones still open (reap.go). Separate from the scheduler's
	// cancel because the two answer different questions: the scheduler needs
	// inference to have anything to run, while a session accrues wall-clock — and
	// leaks when its client dies — whether or not this deployment can serve a
	// completion.
	stopSweep func()
	// bus is the in-process fan-out behind the live session/event stream (SSE +
	// ZAP). Set in Mount; nil-safe (a direct-construct unit test skips fan-out).
	bus *bus
	// tasks is the client to the hanzoai/tasks durable-execution engine that control
	// commands forward to for task-backed sessions. Defaults to the disabled
	// controller (record-only) until a live tasks client is wired in Mount.
	tasks TaskController
	// audit records the one reach past a person into their conversation: a
	// SuperAdmin reading it (talk.go overheard). Nil records nothing.
	audit *audit.Recorder
	// prog estimates how far along a live run is, from its own transcript, so a
	// board can show a bar and a human can tell a run that is nearly done from one
	// that is stuck (progress.go). Nil-safe throughout: a state built directly by
	// a unit test, or a deployment with no AI plane, leaves every run reading
	// "unknown", which is the honest answer rather than a fabricated zero.
	prog *estimator
	// svc is the service this state belongs to, for the paths that publish or log
	// from below an op — the budget refuses from inside a run.
	svc *cloud.Service[state]
	// bgCtx / bgCancel / bgWG bound and drain async POST /v1/agent/:ref/run
	// executions cleanly on Shutdown so background writes never race store close.
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
}

var mounted *cloud.Service[state]

// Ready reports whether the session store is in THIS process, so a caller can
// tell "no sessions" from "ask the process that owns them" before it reads a
// count as a fact. It is the same question apps/projects.Ready answers for the
// site catalog, and it exists here for the same reason: agents ships as its own
// binary, so the honest answer for an in-process caller is usually "no".
func Ready() bool { return mounted != nil }

// ---- HTTP response shapes (the published contract) ----

type agentView struct {
	// ID is the agent's stable handle, minted here as "agent_" + 32 hex characters
	// of crypto/rand. A caller cannot choose it, and it never changes — unlike Name,
	// which is the other way to address the same agent.
	ID string `json:"id"`
	// Name is the agent's org-unique handle, matching
	// ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$. It addresses the agent everywhere ID does,
	// it is what a run row records, and it is the suffix of the `agent_<name>` tool
	// other agents call this one by. Set once at create; no update route moves it,
	// because moving it would orphan that history.
	Name string `json:"name"`
	// Model is the Zen model this agent runs on, and it is always OUR name for it:
	// writes normalize through aimodel.ZenModel and the read normalizes again, so an
	// upstream family name never leaves here even from a row written before that
	// rule existed. A create that named none took the deployment's configured
	// default, so this is where a caller learns which model it actually got.
	Model string `json:"model"`
	// Description is the one line another agent reads when deciding whether to call
	// this one: the tool catalogue publishes it as the description of `agent_<name>`,
	// falling back to "agent <name>" when it is empty. It is not part of the prompt —
	// Instructions is — so writing the behaviour here reaches the caller and not the
	// model.
	Description string `json:"description,omitempty"`
	// Tools are the tool names this agent may call, and the list IS the authority:
	// an agent that declares none gets none. The single entry "*" means whatever the
	// fleet's MCP server serves at the moment of the run, resolved per run rather
	// than frozen here, which is how the default assistant reaches subsystems that
	// shipped after it was defined. Empty array, never null.
	Tools []string `json:"tools"`
	// Status is the agent's readiness: "ready", or "retired" for a built-in whose
	// member has left Hanzo's team. A retired agent is left out of the list and
	// still answers a get by its handle. Server-set; no route accepts it.
	Status string `json:"status"`
	// ExecutionMode is one-shot or long-running, and it decides who may start this
	// agent. one-shot runs only when something POSTs to it; long-running is
	// additionally invoked by the scheduler on Schedule, once a minute against the
	// cron. An org's long-running agents are capped, so a switch INTO it can be
	// refused with 409.
	ExecutionMode string `json:"executionMode"`
	// Schedule is the 5-field cron the scheduler fires a long-running agent on,
	// evaluated once a minute. Required for long-running and DROPPED for one-shot —
	// a one-shot agent's schedule is not stored, so absence here is the mode's
	// answer rather than a value nobody set.
	Schedule string `json:"schedule,omitempty"`
	// ComputeRef is the visor machine this bot is bound to, opaque here: this
	// package stores and echoes it, and the binding's lifecycle belongs elsewhere.
	// Empty means unbound, which is what every one-shot agent is.
	ComputeRef string `json:"computeRef,omitempty"`
	// ServiceAccountID is the IAM agent service account (<org>-<agent>) a scheduled
	// run is billed AS. It is what makes an autonomous run attributable to a
	// principal rather than only to the org; empty means the org itself wears the
	// spend.
	ServiceAccountID string `json:"serviceAccountId,omitempty"`
	// Avatar is an image the agent is drawn as — a link to one, or the bytes
	// inline as a data URL, up to 96 KiB. Emoji is the one glyph a caller picked
	// when they had no image. At most one is ever set; neither means the agent is
	// drawn as its initial, the same way a person with no photo is. Both are
	// iam/pkg/schema's Mark, so a face means the same thing on an agent as it
	// does on a person or an org.
	// Avatar is the agent's picture: an image URL, or the image itself inline as a
	// data URL up to 96 KiB. Empty when the agent has no image.
	Avatar string `json:"avatar,omitempty"`
	// Emoji is the single glyph a caller picked when they had no image. At most one
	// of avatar and emoji is ever set; neither means the agent is drawn as its
	// initial, the same way a person with no photo is.
	Emoji string `json:"emoji,omitempty"`
	// AvatarSource is the page the avatar image is described on, where its author
	// and licence can be read (a Wikimedia Commons file page, say). Present only
	// with an avatar image.
	AvatarSource string `json:"avatar_source,omitempty"`
	// AvatarLicence is the short name of the licence the avatar image is used
	// under ("Public domain", "CC0"). Present only with an avatar image.
	AvatarLicence string `json:"avatar_licence,omitempty"`
	// Runs is how many executions the org has recorded against this agent, counted
	// at read time. The list and update reads count the WHOLE history; the detail
	// read reports the size of the RecentRuns page it carries, which stops at 20 —
	// so a detail row saying 20 means "at least 20", not "exactly 20".
	Runs int `json:"runs"`
	// CreatedAt is when the agent was defined, RFC 3339 in UTC to the second.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is the last time any field above was written, same format. It moves
	// on an update to the DEFINITION and never on a run, so a busy agent nobody has
	// edited keeps an old one.
	UpdatedAt string `json:"updatedAt"`

	// CapMicroUSD is the total this agent may spend within one Period, as an
	// integer number of micro-USD (1,000,000 = $1). It is required at creation: a
	// cap of zero would mean no limit and no per-agent spend record at all.
	CapMicroUSD int64 `json:"cap_micro_usd"`
	// MaxTaskMicroUSD is the ceiling for a single run, in micro-USD. A session
	// cannot exceed it even when the period cap still has room, so one runaway
	// task cannot consume a month.
	MaxTaskMicroUSD int64 `json:"max_task_micro_usd"`
	// Period is the window the cap resets on: day, week or month.
	Period string `json:"period,omitempty"`
	// ConsumedMicroUSD is what has been spent in the current period, in micro-USD.
	// It is settled from what the gateway reported, not from the quote.
	ConsumedMicroUSD int64 `json:"consumed_micro_usd"`
	// Parent is the agent that spawned this one; absent for an agent a person
	// defined.
	Parent string `json:"parent,omitempty"`
	// Lineage is every agent above this one, nearest first — the parent, its
	// parent, and so on to the agent a person defined. All of them are in this
	// org, so the principal this agent answers to is theirs.
	Lineage []string `json:"lineage,omitempty"`
	// IsPrimary is true for the org's single Primary Bot (at most one per org,
	// default "hanzo") that directs subordinate bots and multi-layer Bot Groups.
	IsPrimary bool `json:"isPrimary,omitempty"`
	// GroupID names the Bot Group ("grp_...") this bot belongs to when assigned to
	// a group; empty when unassigned.
	GroupID string `json:"groupId,omitempty"`
	// Layer is the bot's tier in the coordination hierarchy: 0 for the Primary Bot,
	// 1 for top-level group leads, and 2+ for nested worker and consensus bots.
	Layer int `json:"layer"`
}

// agentDetail is one agent plus what only the detail read carries: the system
// prompt and its most recent runs. agentView is EMBEDDED (promoted inline on the
// wire) rather than spelled out again, because it is the shared list projection
// and a second copy of its 12 fields is a second thing to forget to update.
//
// zip's schema walk takes only EXPORTED fields, and an embedded field of an
// unexported type is not one, so the published response schema for this shape
// currently lists `instructions` and `recentRuns` alone. That is a zip gap (the
// same one that leaves the shipped PATCH /v1/agent/targets/{id} body schema
// holding only `id`), not a wire difference — encoding/json promotes the inner
// fields exactly as it always has. It is fixed once, in zip's structSchema, for
// every embedded shape in the fleet; flattening it here would trade one
// incomplete schema for a field that silently stops being sent.
type agentDetail struct {
	agentView
	// Instructions is the agent's system prompt, verbatim, up to 32 KiB. It is the
	// one field the list read withholds, because it is the agent's whole behaviour
	// and a page of them would be a page of prompts.
	Instructions string `json:"instructions"`
	// RecentRuns is the agent's 20 most recent executions, newest first. It is a
	// window on the history, not the history: the count beside it is `runs`.
	RecentRuns []agentRunView `json:"recentRuns"`
}

type agentRunView struct {
	// ID is the run's handle, minted as "run_" + 32 hex characters. It is the key
	// the metering ledger records this run's per-round token spend under, so it is
	// how a bill and a run are joined.
	ID string `json:"id"`
	// Status is the run's state: "running" while an async run is still executing,
	// "ok" when the model answered, or "error" when it failed.
	Status string `json:"status"`
	// Model is the model that actually SERVED this run, which is not always the one
	// the agent is defined on — a failover records what answered. Normalized to our
	// name on the way out; the stored row is left exactly as it happened, because a
	// run is a record and rewriting it would be worse than the name it carries.
	Model string `json:"model"`
	// Input is the text the run was given, verbatim.
	Input string `json:"input"`
	// Output is what the model produced. Empty on an error run, and empty is also a
	// legitimate answer from a run that succeeded with nothing to say — Status is
	// what separates those.
	Output string `json:"output,omitempty"`
	// Error is why an "ok"-less run failed, as the failing call reported it. Empty
	// on every successful run.
	Error string `json:"error,omitempty"`
	// DurationMs is wall-clock milliseconds around the completion, including a
	// failover's retries. It is time SPENT, not time billed.
	DurationMs int64 `json:"durationMs"`
	// CreatedAt is when the run finished, RFC 3339 in UTC to the second — the
	// duration above already says how long it had been going.
	CreatedAt string `json:"createdAt"`

	// What an operator needs to answer "what ran, for whom, and what did it do" —
	// and, through traceId, to leave this record for the waterfall of the very
	// same run rather than a search that hopefully lands near it.
	//
	// Agent is on the row because the org-wide feed lists runs across agents, and
	// a run that cannot name its agent is an orphan in exactly the view built to
	// make sense of many of them. Every field but MicroUSD is omitempty: a run recorded
	// before these columns existed reports absence rather than a zero it never measured.
	Agent string `json:"agent,omitempty"`
	// Actor is the "org/sub" identity the run was executed and billed AS. Empty
	// means there was no PERSON — a schedule or a service token — which is a
	// different fact from "we do not know", and the difference is what an audit
	// asks about.
	Actor string `json:"actor,omitempty"`
	// TraceID is the trace this run IS, so the record and its spans are one thing to
	// move between: it opens the waterfall for THIS run rather than a search that
	// lands near it. Empty when the process had no tracer, never a fabricated id.
	TraceID string `json:"traceId,omitempty"`
	// PromptTokens is what the gateway reported for the run's FINAL completion, and
	// only that one — a tool loop's earlier rounds are the metering ledger's account,
	// joined by this run's id. Reading it as the run's total spend undercounts a
	// loop.
	PromptTokens int `json:"promptTokens,omitempty"`
	// CompletionTokens is the same measurement for what the model produced, on the
	// same final completion. It is a count of TOKENS, not of turns and not of money.
	CompletionTokens int `json:"completionTokens,omitempty"`
	// ToolCalls is how many tool dispatches the run made — a count of ACTIONS, which
	// is a different measurement from the token counts above and from the turns a
	// build reports. Zero is a run that answered straight from the model.
	ToolCalls int `json:"toolCalls,omitempty"`
	// MicroUSD is what the run spent, integer micro-USD: 0 for a run that cost nothing.
	MicroUSD int64 `json:"micro_usd"`
}

// ---- overview shapes (console Agents dashboard: metrics + activity) ----
//
// These mirror the console's normalizers EXACTLY (console src/lib/api/agents.ts:
// normalizeMetrics reads {series:[{key,points:[{t,v}]}], resource:{...}};
// normalizeActivity reads {activity:[{id,kind,agent,message,at}]}). Every number
// is derived from real agent_runs rows — never a fabricated trend. A metric this
// store cannot source (CPU/mem/storage/cost metering) is emitted as JSON null so
// the shape is honest and the UI renders "—".

type seriesPoint struct {
	T string `json:"t"` // bucket start, RFC3339 UTC
	V int    `json:"v"` // real invocation count in the bucket
}

type seriesLine struct {
	Key string `json:"key"` // agent name
	// Points is one bucket per interval across the whole window, in time order and
	// never sparse: a bucket with no runs is present with v 0, so two lines drawn
	// from two agents share an x-axis without the client aligning anything. The
	// window decides the count — 24 hourly for 24H, 7 daily, 30 daily.
	Points []seriesPoint `json:"points"`
}

// resourceUsage is the Resource Usage panel rollup. This store holds agent
// definitions and run I/O only — it does NOT meter CPU/memory/storage/cost — so
// every field is nil, marshalling to explicit JSON null (honest "no data", not 0).
type resourceUsage struct {
	// CPUVcpuHours would be vCPU-hours over the window. Always null: this store
	// holds agent definitions and run I/O, and nothing here meters a CPU. Null is
	// the honest answer and 0 would be a claim.
	CPUVcpuHours *float64 `json:"cpuVcpuHours"`
	// MemGbHours would be gigabyte-hours of memory. Always null, same reason.
	MemGbHours *float64 `json:"memGbHours"`
	// StorageIoBytes would be bytes moved to and from storage. Always null, same
	// reason.
	StorageIoBytes *float64 `json:"storageIoBytes"`
	// CostCents would be the window's spend in cents. Always null here — the money
	// a run costs is the metering ledger's, joined by the run id, and repeating it
	// from this side would be a second number that could disagree with the bill.
	CostCents *float64 `json:"costCents"`
}

type metricsView struct {
	Range  string       `json:"range"`  // echoes the requested window (24H|7D|30D)
	Series []seriesLine `json:"series"` // per-agent invocation histogram (real)
	// Resource is the Resource Usage panel's rollup, and every field of it is
	// currently null — see resourceUsage. It is present rather than omitted so a
	// panel renders "—" instead of guessing.
	Resource resourceUsage `json:"resource"`
}

type activityView struct {
	// ID identifies the event, and its shape says which kind it is: a run event
	// carries the run's own id, while an agent event is the agent id suffixed
	// ":created" or ":updated". Unique within a feed, and not an address — there is
	// nothing to fetch it by.
	ID    string `json:"id"`
	Kind  string `json:"kind"`  // invoked|failed|created|updated (from real events)
	Agent string `json:"agent"` // agent name
	// Message is the line to render, already bounded: "Invoked <model>" for a run
	// that worked, the run's own error truncated to 200 characters for one that did
	// not (or "Run failed" when it said nothing), and a fixed phrase for the two
	// agent events. Nothing here is invented — every event is a row that exists.
	Message string `json:"message,omitempty"`
	At      string `json:"at"` // RFC3339 UTC
}

// toView projects a stored agent onto the wire. Model goes out through
// aimodel.ZenModel: writes already normalize, so in steady state this changes
// nothing — it is the backstop that keeps a row written before the normalization
// existed (or restored from an old backup) from publishing an upstream name.
func toView(a Agent, runs int) agentView {
	return agentView{
		ID: a.ID, Name: a.Name, Model: aimodel.ZenModel(a.Model), Description: a.Description,
		Tools: nonNil(a.Tools), Status: a.Status,
		ExecutionMode: a.ExecutionMode, Schedule: a.Schedule,
		ComputeRef: a.ComputeRef, ServiceAccountID: a.ServiceAccountID,
		Avatar: a.Avatar, Emoji: a.Emoji,
		AvatarSource: a.AvatarSource, AvatarLicence: a.AvatarLicence,
		Runs:      runs,
		CreatedAt: text.Unix(a.CreatedAt), UpdatedAt: text.Unix(a.UpdatedAt),
		CapMicroUSD: a.CapMicroUSD, MaxTaskMicroUSD: a.MaxTaskMicroUSD, Period: a.Period,
		ConsumedMicroUSD: a.ConsumedMicroUSD,
		Parent:           a.Parent, Lineage: a.Lineage,
		IsPrimary: a.IsPrimary, GroupID: a.GroupID, Layer: a.Layer,
	}
}

// toRunView projects one execution onto the wire. Run history is customer-visible
// too, and a run recorded before the migration carries the model it actually ran
// on — so it is guarded the same way the agent is.
func toRunView(r Run) agentRunView {
	return agentRunView{
		ID: r.ID, Status: r.Status, Model: aimodel.ZenModel(r.Model), Input: r.Input, Output: r.Output,
		Error: r.Error, DurationMs: r.DurationMs, CreatedAt: text.Unix(r.CreatedAt),
		Agent: r.AgentName, Actor: r.Actor, TraceID: r.TraceID,
		PromptTokens: r.PromptTokens, CompletionTokens: r.CompletionTokens, ToolCalls: r.ToolCalls,
		MicroUSD: r.MicroUSD,
	}
}

func nonNil(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

// Mount wires the agents surface onto app per HIP-0106.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return fmt.Errorf("agents.Use:  nil app")
	}
	log := luxlog.Default()
	if log == nil {
		return fmt.Errorf("agents.Use:  nil luxlog.Default()")
	}
	log = log.New("subsystem", "agents")

	// The tool-using conversation surface, folded in from what used to be a second
	// app called `agent`. One concept does not get two plugins, and two apps whose
	// names differ by an `s` are a reader's problem forever.
	if err := mountConversation(app, deps); err != nil {
		return err
	}
	if cloud.DataDir() == "" {
		return fmt.Errorf("agents.Use:  empty DataDir")
	}
	// The typed-op registry lives on the App: it is what makes each op a document
	// operation, an MCP tool, a CLI command and an SDK method rather than only a
	// route. A Router that cannot reach it must fail the mount rather than serve
	// routes no projection knows about.
	if app == nil {
		return fmt.Errorf("agents.Use:  router carries no typed-op registry")
	}
	// deps.AI may be nil when no gateway is configured; run() degrades honestly.
	// agents is a "complex" mount (package-global `mounted`, a background scheduler,
	// a shutdown teardown), so it builds the Service value directly.
	b := cloud.NewBase(deps, "agents")
	bgCtx, bgCancel := context.WithCancel(context.Background())
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			ai:            deps.AI,
			failoverModel: aimodel.FallbackModel,
			bill:          cloud.NewMeter(deps, meterKind),
			bus:           newBus(),
			// TASKS PLUG-IN POINT: durable execution rides hanzoai/tasks, not a
			// bespoke engine. Default is record-only; wiring client.Dial(TASKS_URL)
			// from github.com/hanzoai/tasks/pkg/sdk/client here makes control forward
			// to the engine's Signal/Cancel API (see sessions_tasks.go).
			tasks:    disabledTaskController{},
			prog:     newEstimator(deps.AI),
			audit:    deps.Audit,
			bgCtx:    bgCtx,
			bgCancel: bgCancel,
		},
	}
	s.State.stores = cloud.NewOrgStore[*Store](b, "agents", s.State.openStore)
	// Split a pre-existing fleet-wide agents database into per-org files BEFORE a
	// route exists to read them, and fail the mount if it cannot be done: an empty
	// registry served over live rows is the one outcome worse than not booting.
	if err := fanOutLegacy(context.Background(), cloud.DataDir(), &s.State); err != nil {
		_ = s.State.stores.CloseAll()
		return fmt.Errorf("agents.Use:  %w", err)
	}
	mounted = s
	// This pod answers the others about the runs it executes (runs.go).
	running.attach(s.Coord)
	s.State.bus.link(s.Coord)
	// The login-manager teardown, for the link process that has no session store
	// in it — two endpoints onto the ONE StopSessions (sessions_rpc.go).
	exposeSessions()
	exposeRunOnBehalf()
	exposeTurns()
	exposeRoster()
	exposeLineage()

	s.State.svc = s
	o := agentOps{s: s}
	agent := app.Group("/v1/agent")
	// Bridge FIRST, and at the entry point this SUBSYSTEM is, not on one node inside
	// it: a typed op receives only a context, so the validated org reaches it by being
	// parked there — never as an In field, which is caller-supplied and would be a
	// cross-tenant read the caller asserted for itself.
	//
	// IT IS INSTALLED ON THE ROUTER, NOT ON THE /v1/agent GROUP, because this
	// surface is not composed under that group. A group's middleware wraps the
	// routes in its OWN subtree, and three quarters of this surface is registered
	// somewhere else: the collection root and the two sub-planes go on the Router by
	// absolute path (app.Get("/v1/agent"), mountSessions(s, app),
	// mountTargets(s, app)) and only /metrics, /activity and the :ref leaves are
	// composed beneath g. So a Bridge on g parked no org for /v1/agent/targets or
	// /v1/agent/sessions, and every op there answered 403 "X-Org-Id required" to a
	// request that carried one. Serve installs one app-wide, which is why serving
	// was unaffected and only the tests — which Mount onto a bare app — could see
	// it; a gate whose absence just one route away is invisible in production is the
	// cloud.Bridge parks the validated org on the context a typed op receives; it
	// is the composer's install — once at the root of every program — so this
	// package does not install its own.
	agent.Get("", o.list)
	agent.Post("", o.create, zip.WithStatus(http.StatusCreated))
	agent.Get("/:ref/spend", o.spend)
	g := app.Group("/v1/agent")
	// The static org-wide surfaces are listed before the :ref wildcard for reading
	// order, not for matching: the router resolves by SPECIFICITY, so a literal
	// beats a param whatever order they register in ("metrics" is never captured as
	// a ref). Registration order decides nothing here — it only decides which
	// handler silently wins when two patterns are byte-identical, which is a
	// collision, not a precedence.
	g.Get("/metrics", o.metrics)
	g.Get("/activity", o.activity)
	g.Get("/runs", o.orgRuns)
	g.Get("/runs/:id", o.getOrgRun)
	g.Get("/roster/templates", o.rosterTemplates)
	g.Post("/roster", o.applyRoster)
	g.Post("/briefs", o.submitBrief)
	g.Get("/briefs", o.listBriefs)
	g.Get("/briefs/:id", o.getBrief)
	g.Post("/briefs/:id/rerun", o.rerunBrief)
	g.Post("/proposals/review", o.reviewRoleGaps)
	g.Get("/proposals", o.listProposals)
	g.Post("/proposals/:id/decide", o.decideProposal)
	g.Post("/bootstrap", o.bootstrap)
	g.Get("/groups", o.listGroups)
	g.Post("/groups", o.createGroup, zip.WithStatus(http.StatusCreated))
	g.Get("/groups/:ref", o.getGroup)
	g.Patch("/groups/:ref", o.updateGroup)
	g.Delete("/groups/:ref", o.deleteGroup)
	g.Post("/groups/:ref/run", o.runGroup)
	// Live agent-session control plane: /v1/agent/sessions[/...].
	mountSessions(s, app)
	// Agent targets: /v1/agent/targets[/...] — the #48 dispatch destinations a
	// session runs on.
	mountTargets(s, app)
	// The A2A server (a2a.go): untyped for the run's reason, and then some — its
	// body is a JSON-RPC envelope whatever the outcome.
	g.Raw(http.MethodPost, "/a2a", cloud.Handle(s, a2a))
	g.Get("/:ref", o.get)
	g.Patch("/:ref", o.update)
	g.Delete("/:ref", o.del)
	// UNTYPED, and it has to be: a run answers 502 with the RECORDED RUN as its
	// body (the execution happened and its error is the product), and a balance
	// denial answers the fleet-wide 402/503 contract through cloud.DenyResource
	// ({"error":{"code","message"}}). zip's error type carries {status,code,error}
	// and nothing else, so a typed op would silently reshape both. It is the
	// conditional-BODY twin of the conditional-status class — see LLM.md.
	g.Raw(http.MethodPost, "/:ref/run", cloud.Handle(s, run))
	g.Get("/:ref/runs", o.runs)
	g.Get("/:ref/runs/:id", o.getRun)

	// Long-running scheduler: invokes each long-running agent's run on its cron
	// cadence through the SAME runAgent path as the HTTP handler (one run path,
	// one gate, one meter). Only started when inference is wired — with no AI a
	// scheduled run could never execute, so there is nothing to schedule.
	if s.State.ai != nil {
		s.State.sched = newScheduler(s, log)
		s.State.sched.start()
	}

	// The periodic pass: reap the sessions nobody is driving any more, then bill
	// the runtime of the ones still open (reap.go). Record reaches the ledger
	// wherever it lives; a deployment that runs no commerce answers ErrNoPeer and
	// the debit is a no-op. The reap half is not money at all and runs regardless.
	s.State.stopSweep = startSweep(s)

	// Register agents into the unified tool plane (SourceAgent): an agent is callable
	// as a tool via RunOnBehalf, activation-gated by the plane.
	tools.Register(agentToolProvider{})

	// Close the deploy client clients/projects left open: a site going live becomes
	// the last turn of the session that built it, so the story a visitor reads
	// ends where the product starts (provenance.go).
	mountProvenance(s)

	log.Info("agents mounted", "ai", s.State.ai != nil,
		"scheduler", s.State.sched != nil, "brand", cloud.Brand())
	return nil
}

// ---- handlers ----

// agentOps binds the service to the typed agent ops. A TypedHandler is
// func(context.Context, *In) (*Out, error) — no parameter for the service — so it
// arrives as a RECEIVER and every op is a method value (o.list), which is also
// the only bound form cmd/zipdoc can lift prose from.
type agentOps struct{ s *cloud.Service[state] }

// agentRef addresses one agent. The ref is the path segment, and the URL is the
// addressing authority, so it binds from there whatever a body says.
type agentRef struct {
	// Ref is the agent's public id (the agent_… handle create and list return) or
	// its org-unique name, from the path. Either resolves the same agent.
	Ref string `json:"ref"`
}

// agentList is every agent defined in the caller's org.
type agentList struct {
	// Agents is the org's agents, each carrying its recorded run count.
	Agents []agentView `json:"agents"`
}

// runsQuery addresses one agent's run history.
type runsQuery struct {
	// Ref is the agent's public id or its org-unique name, from the path.
	Ref string `json:"ref"`
	// Limit caps how many runs come back, newest first. Absent, zero or out of
	// range (1..200) reads as 50.
	Limit int `json:"limit"`
}

// runList is a page of one agent's recorded executions.
type runList struct {
	// Runs is the agent's executions, newest first.
	Runs []agentRunView `json:"runs"`
}

// orgRunsQuery pages the org's runs across every agent.
type orgRunsQuery struct {
	// Limit caps how many runs come back, newest first. Absent, zero or out of
	// range (1..200) reads as 50.
	Limit int `json:"limit"`
	// Status keeps only runs with this state ("running", "ok", or "error"). Empty keeps
	// all. It is the filter an operator reaches for first — "show me what broke"
	// — and answering it here rather than by paging the whole history client-side
	// is the difference between a usable feed and a download.
	Status string `json:"status"`
}

// runRef addresses one recorded agent run by id.
type runRef struct {
	// ID is the run's handle ("run_..."), from the path.
	ID string `json:"id"`
}

// agentRunRef addresses one recorded run belonging to a specific agent.
type agentRunRef struct {
	// Ref is the agent's public id or its org-unique name, from the path.
	Ref string `json:"ref"`
	// ID is the run's handle ("run_..."), from the path.
	ID string `json:"id"`
}

// metricsQuery selects the dashboard window.
type metricsQuery struct {
	// Range is the window to bucket: 24H, 7D or 30D. Anything else reads as 30D.
	Range string `json:"range"`
}

// activityFeed is the org-wide recent-activity feed.
type activityFeed struct {
	// Activity is the merged run/create/update events, newest first, capped at 50.
	Activity []activityView `json:"activity"`
}

type createAgentIn struct {
	// Name is the agent's org-unique handle and the only required field. It must
	// match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$, and a name already taken in this org
	// is a 409 rather than an overwrite. It is permanent: no update route moves it.
	Name string `json:"name"`
	// Model names the model to run on. Omit it to take the deployment's configured
	// default; name one and it is checked against the gateway's served catalogue
	// here, so a model this deployment cannot serve is refused now rather than at
	// the first run. Stored under our own name for it, whatever spelling arrives.
	Model string `json:"model"`
	// Instructions is the system prompt, up to 32 KiB, stored verbatim. This is what
	// the model reads; Description is what other CALLERS read.
	Instructions string `json:"instructions"`
	// Description is the one line published as the description of the `agent_<name>`
	// tool, which is how another agent decides whether to call this one. Optional,
	// and worth writing for exactly that reason.
	Description string `json:"description"`
	// Tools are the tool names this agent may call. Omitted or empty grants NONE —
	// that default is the agent's authority and is not widened anywhere. The single
	// entry "*" means whatever the fleet's MCP server serves at the time of each run.
	Tools []string `json:"tools"`
	// ExecutionMode is one-shot or long-running. Empty takes one-shot, which runs
	// only when something POSTs to it. long-running additionally requires Schedule,
	// and counts against a per-org cap that answers 409 when it is full.
	ExecutionMode string `json:"executionMode"`
	// Schedule is the 5-field cron a long-running agent fires on, parsed here so a
	// bad expression is a 400 and not an agent that silently never runs. Required
	// with long-running; DISCARDED for one-shot rather than stored unused.
	Schedule string `json:"schedule"`
	// ComputeRef optionally binds this bot to a visor machine. Opaque here, bounded
	// at 256 characters, and not resolved — this package stores the reference and
	// the binding's lifecycle belongs elsewhere.
	ComputeRef string `json:"computeRef"`
	// ServiceAccountID optionally names the IAM agent service account (<org>-<agent>)
	// a scheduled run should be billed AS, so an autonomous run is attributable to a
	// principal rather than only to the org. Same 256-character bound, also
	// unresolved here.
	ServiceAccountID string `json:"serviceAccountId"`
	// Avatar and Emoji are how the agent APPEARS. An image wins when both are
	// given — it is the thing somebody made — and both empty leaves the agent
	// drawn as its initial. Validated by iam/pkg/schema, the same rule a person's
	// avatar passes, so the 96 KiB bound and the accepted URL forms are stated
	// once for every subject that has a face.
	Avatar string `json:"avatar"`
	// Emoji is the single glyph shown when there is no image. An image WINS when
	// both are given — it is the thing somebody made — and both empty leaves the
	// agent drawn as its initial.
	Emoji string `json:"emoji"`
	// AvatarSource is the https page the avatar image is described on, up to 2048
	// characters. It belongs to the image: without an avatar it is not stored.
	AvatarSource string `json:"avatar_source"`
	// AvatarLicence is the licence's short name, one line of up to 128 characters
	// ("Public domain"). Like avatar_source, it is not stored without an avatar.
	AvatarLicence string `json:"avatar_licence"`

	// The budget, required. An agent is not creatable without one: a zero cap
	// would mean no limit and no record of its spend, which is what a budget
	// exists to remove. Integer micro-USD; the CLI converts dollars before sending.
	CapMicroUSD int64 `json:"cap_micro_usd"`
	// MaxTaskMicroUSD is the ceiling for a single run, in micro-USD. A session
	// cannot exceed it even when the period cap still has room, so one runaway
	// task cannot consume a month.
	MaxTaskMicroUSD int64 `json:"max_task_micro_usd"`
	// Period is the window the cap resets on: day, week or month.
	Period string `json:"period"`
	// Parent is the agent spawning this one — its id or name, in the caller's
	// org. The new agent answers to the org its parent answers to, and a parent
	// outside the caller's org is not found: an agent is never spawned into a
	// principal its creator does not answer to. Omitted for an agent a person
	// defines. Set once; no update moves it.
	Parent string `json:"parent,omitempty"`
	// IsPrimary promotes this newly created bot to the org's sole Primary Bot
	// (Layer 0), atomically clearing isPrimary on any previous Primary Bot in the
	// org.
	IsPrimary bool `json:"isPrimary,omitempty"`
	// GroupID optionally assigns this bot to an existing Bot Group (by grp_... id
	// or group name) at creation time.
	GroupID string `json:"groupId,omitempty"`
	// Layer sets the bot's coordination tier (0 for Primary Bot, 1+ for subordinate
	// layers).
	Layer int `json:"layer,omitempty"`
}

// maxLineage bounds how deep a spawn chain may go. A lineage is carried whole on
// every agent and every attestation, so an unbounded one is a row that grows by
// one entry per generation for ever.
const maxLineage = 16
