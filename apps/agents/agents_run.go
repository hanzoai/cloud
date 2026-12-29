package agents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/geo"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"hanzo.ai/account"
	"hanzo.ai/backoff"
	"hanzo.ai/cloud/client"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/infer"
	"hanzo.ai/cloud/sdk/meter"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// The run's prose, declared beside the wire fact that keeps it untyped: a 502
// answers with the RECORDED RUN as its body and a balance denial answers the
// fleet-wide cloud.DenyResource envelope, and zip's error type can express
// neither, so this route cannot be a typed op. zipdoc lifts a typed op's prose
// from its doc comment, which is where every other operation here states itself
// — /v1/agent/:ref/spend included. Only the untyped ones need this.
func init() {
	spec.Describe("/v1/agent/:ref/run", http.MethodPost,
		"Run one of your org's agents and get the recorded run back.",
		"Composes the agent's stored instructions with the caller's `input`, executes one real "+
			"chat completion through the same in-process AI client the rest of the console uses, "+
			"and answers with the run that was recorded: its id, status, model, output, duration "+
			"and error. Every run this returns reflects an execution that actually happened — a "+
			"model failure is recorded and reported, never hidden and never fabricated. A "+
			"transient upstream failure (429, 5xx, empty choices) is retried up to three times "+
			"with jittered backoff, and a configured failover model is tried before the run is "+
			"called an error.\n\n"+
			"`ref` is the agent's public `agent_…` id or its org-unique name; either resolves the "+
			"same agent, and it must belong to the caller's org, so an agent in another tenant is "+
			"a 404 exactly like one that does not exist. A validated principal is required and "+
			"the check is made twice on purpose: this route MOVES MONEY, so the debit's principal "+
			"requirement is asserted where the money moves rather than inherited from the tenant "+
			"lookup.\n\n"+
			"The org's balance is authorized BEFORE any inference, so an unfunded tenant gets 402 "+
			"and no free compute, and a billing plane that cannot answer gets 503 rather than a "+
			"free run. The flat per-run fee is an operator knob; setting it to zero makes runs "+
			"free and removes the balance gate with them. Only a SUCCESSFUL run is billed, "+
			"attributed to the model actually used — a failover run bills the model it fell over "+
			"to, not the one it started on. A deployment with no inference wired answers 503 "+
			"before any of this.\n\n"+
			"THE RULE A READER GETS WRONG: a failed run is a 502 whose body is the RUN, not an "+
			"error envelope. The execution happened, the run was persisted to this agent's "+
			"history, and its `error` field is the product — so a client that treats every "+
			"non-2xx as an opaque failure throws away the only account of what went wrong. Each "+
			"run also opens a root session in the live session registry, best-effort: a "+
			"bookkeeping failure there never fails the run, because the run and its billing "+
			"already happened.")
}

// run executes the agent: it composes the agent's instructions with the caller
// input and runs a real chat completion via the in-process AI client, then
// records the run. Every returned run reflects an execution that actually
// happened — an inference failure is recorded and returned as an error run, not
// hidden and not fabricated.
func run(s *cloud.Service[state], c *zip.Ctx) error {
	org, ok := tenant(c)
	if !ok {
		return principal.Refused(c)
	}
	// tenant() above already required a VALIDATED principal (principal.Org
	// returns ok only when c.User() — set solely from a JWT SanitizeIdentity
	// verified — is non-empty), so every path here, run included, is closed to the
	// no-bearer direct-to-pod forge path. This explicit re-assertion is a local,
	// money-path invariant: a run MOVES MONEY (debits the org's commerce ledger),
	// so the debit's principal requirement is stated where the money moves and
	// never silently depends on tenant()'s internals (Red MEDIUM-2). Same guard the
	// s3 / provisioning subsystems use.
	if strings.TrimSpace(c.User()) == "" {
		return principal.Unauthenticated()
	}
	sto, err := s.State.storeFor(org)
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "store: %v", err)
	}
	a, err := sto.Resolve(c.Context(), org, refParam(c))
	if err == errNotFound {
		return zip.ErrNotFound("agent not found")
	}
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "get: %v", err)
	}
	var body runReq
	if err := c.Bind(&body); err != nil {
		return err
	}
	if len(body.Input) > maxInput {
		return zip.ErrBadRequest("input too large")
	}
	if body.MaxSteps < 0 {
		return zip.ErrBadRequest("maxSteps must be non-negative")
	}
	if s.State.ai == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "inference is not configured on this deployment")
	}

	// Pre-authorize the caller's org balance BEFORE any inference (fail-closed).
	// The actor is the subject the boundary attested (org/sub), else the bare
	// org — recorded on the debit for attribution and on the run, which is its
	// person's to read (runScope). A credential that names no stable subject would
	// file the run under a name two people can share, so it runs nothing. Gating
	// here means an unfunded org gets 402 and NO free inference; an unreachable
	// commerce gets 503.
	fwd := c.Forward()
	sub, keyed := principal.SubjectFrom(principal.WithSubject(fwd, c))
	if !keyed {
		return zip.ErrForbidden("a run is asked for by a caller with a stable subject")
	}
	actor := billingActor(org, sub)
	// A caller may pay the run fee per call over x402 instead (sdk/x402fee.go): its
	// payment is checked here, before any inference, and rides into the run as its
	// ticket. An unfunded caller's refusal by the fee gate carries the fee's x402
	// terms.
	ctx := fwd
	if body.MaxSteps > 0 {
		ctx = withMaxToolRounds(ctx, body.MaxSteps)
	}
	pay, err := cloud.CheckFee(c, client.AgentRun.Resource())
	if err != nil {
		return cloud.DenyResource(c, err)
	}
	if pay != nil {
		ctx = withFeePayment(ctx, pay)
	}
	if body.Async {
		r, gateErr := startRunAsync(s, ctx, a, body.Input, nil, meter.Payer(c), actor, c.RequestID(), geo.IP(c))
		if gateErr != nil {
			if _, byFee := errors.AsType[*feeRefusal](gateErr); byFee {
				cloud.ChallengeFee(c, client.AgentRun.Resource(), gateErr)
			}
			return cloud.DenyResource(c, gateErr)
		}
		return c.JSON(http.StatusAccepted, toRunView(r))
	}
	r, gateErr := runAgent(s, ctx, a, body.Input, nil, meter.Payer(c), actor, c.RequestID(), geo.IP(c))
	if gateErr != nil {
		if _, byFee := errors.AsType[*feeRefusal](gateErr); byFee {
			cloud.ChallengeFee(c, client.AgentRun.Resource(), gateErr)
		}
		return cloud.DenyResource(c, gateErr)
	}
	if r.Status != "ok" {
		// The run is recorded; surface the upstream failure honestly.
		return c.JSON(http.StatusBadGateway, toRunView(r))
	}
	return c.JSON(http.StatusOK, toRunView(r))
}

// runAgent is the ONE run path — shared by the HTTP handler and the scheduler.
// It (1) pre-authorizes the payer's balance (fail-closed) so no unfunded account
// ever gets free inference, (2) executes one real completion, (3) records the run
// regardless of outcome (the history is real), and (4) debits the run fee to the
// payer ONLY on success. The payer is whoever started the act: the caller's own
// account for a run asked for over HTTP, the agent's org for a schedule or a bridge
// the org connected — never an org standing in for a person. A non-nil error is a BALANCE-GATE
// denial (out-of-funds / commerce-unknown) that the caller renders (402/503) —
// it means no run happened. A run that executed but the model failed returns a
// recorded error-status Run and a nil error.
// history is the conversation this input arrived in, oldest first and NOT
// including input itself. Nil is a run with nothing before it — a scheduled run,
// an API call, or a genuine first message — which is the shape every run had
// before chat could remember one.
func runAgent(s *cloud.Service[state], ctx context.Context, a Agent, input string, history []infer.ChatMessage, payer account.Account, actor, requestID, clientIP string) (Run, error) {
	// Root span per run — the whole trace (balance gate → step → LLM call)
	// nests under it, shipped over ZAP to o11y.
	ctx, span := agentTracer().Start(ctx, "agent.run "+a.Name, trace.WithSpanKind(trace.SpanKindInternal))
	defer span.End()

	// The run's NAME, minted before the work rather than after it.
	//
	// It used to be minted at the end of executeRun, beside the row it fills in,
	// which reads naturally and made the run unobservable: every span the run
	// produced — the step, each tool call, each LLM call — was already finished
	// and exported by the time the run had a name, so none of them could carry
	// it, and neither could the per-token debits the metering decorator makes
	// round by round. The id existed only on the record of a thing that was
	// already over. Minting it here is what lets one value be on the span, on the
	// row and on the money, which is the whole of "drill into this run".
	id := mint.ID("run")
	l := liveFrom(ctx)
	if l != nil {
		id = l.run // the turn named the run before it started, on its session
	}
	if f := firingOf(ctx); f != "" {
		id = f // a due minute of a schedule named it, the same on every pod
	}

	// hanzo.org, not a name of this package's own, because the TRACE PLANE reads
	// exactly this key: apps/o11y/planesink.go planeOrg files each row under
	// attrs["hanzo.org"] and falls back to the PLATFORM's org when it is absent.
	// It is a per-span read — OTel children do not inherit a parent's attributes —
	// so the correctly stamped HTTP span above this one buys the run nothing. A
	// run that named its tenant in a private spelling was stored as the platform's
	// own telemetry: invisible to the org-scoped read the console issues, and
	// sitting in the platform's bucket with this tenant's tool names and users in
	// it. One tenant attribute, the one the plane already reads.
	span.SetAttributes(
		attribute.String("hanzo.agent.name", a.Name),
		attribute.String("hanzo.org", a.Org),
		attribute.String("gen_ai.request.model", a.Model),
		attribute.String("hanzo.agent.run_id", id),
	)
	// WHO, not just which tenant. org answers "whose ledger"; actor answers "which
	// person", and an operator asking why a run happened needs the second. A
	// scheduled run has no person and says so by carrying no attribute, rather
	// than by naming one that does not exist.
	if sub := actorSub(a.Org, actor); sub != "" {
		span.SetAttributes(attribute.String("hanzo.user", sub))
	}

	fee := agentRunFee()
	// Gate the payer — never a caller default, never another tenant. fee<=0 or
	// unconfigured billing makes this a no-op (allows). The project axis is empty
	// and unvalidated (soft): a background run has no request principal to bind it.
	//
	// A payment over x402 the caller made for this run is its ticket (x402fee.go),
	// taken here so nothing the run starts can pay with it, and settled in place of
	// the fee's debit once the run has succeeded.
	pay := takeFeePayment(ctx)
	if err := s.State.bill.Authorize(ctx, payer, "", false, meterKind, fee); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "balance gate denied")
		return Run{}, &feeRefusal{err: err}
	}

	// The client this run is handed asks the budget before every completion —
	// and a tool call, dispatched below the completion loop, finds the same gate
	// on the context. See budget.go: this is the one place a run reaches the
	// model, so it is the one place the gate has to be.
	sto, err := s.State.storeFor(a.Org)
	if err != nil {
		return Run{}, zip.Errorf(http.StatusInternalServerError, "store: %v", err)
	}
	tally := &runTally{ID: id}
	b := &budgeted{inner: s.State.ai, st: &s.State, sto: sto, a: &a, payer: payer, run: tally, sess: sessionFrom(ctx)}
	ctx = withBudget(ctx, b)
	ctx = withCoordination(ctx, s, sto, a.Org, &a, payer, actor, requestID, clientIP)
	// The run's sandbox, leased on its first need for one and given back when this
	// returns — or sooner, when the turn above is stopped or hits its ceiling, since
	// both cancel the context this derives from; a stopped or paused turn parks it
	// instead, for its session to resume. An agent called as a tool shares its
	// caller's: the outermost run owns it. See box.go.
	if boxFrom(ctx) == nil {
		var done context.CancelFunc
		ctx, done = context.WithCancel(ctx)
		ctx = withBoxForAgent(ctx, a.Org, actorSub(a.Org, actor), s.Log, l, a.Name, a.ComputeRef)
		b, bctx := boxFrom(ctx), ctx
		defer func() {
			done()
			b.settle(context.Cause(bctx))
		}()
	}
	// Record the run BEFORE it executes, as "running", the way an async run is
	// recorded (startRunAsync). A synchronous run used to be written only once it
	// finished, so a run that outlived the gateway's timeout (a 504/524 to the
	// caller) and was then abandoned left no record at all (cloud#12). Now the row
	// exists from the start and is completed below; one still "running" after the
	// caller gave up is a run that was cut off, which is the record the caller
	// could not get.
	started := time.Now()
	recorded := false
	if err := sto.InsertRun(context.WithoutCancel(ctx), Run{
		ID: id, Org: a.Org, AgentName: a.Name, Status: "running", Model: a.Model,
		Input: input, Actor: actor, CreatedAt: started.Unix(),
	}); err != nil {
		s.Log.Warn("record run start failed", "org", a.Org, "agent", a.Name, "run", id, "err", err)
	} else {
		recorded = true
	}
	r := executeRun(ctx, b, a.Org, actor, a, input, history, s.State.failoverModel, id)
	if b.refused != nil {
		// A refused run is not a failed run: nothing was bought, so nothing is
		// recorded, and the caller gets the refusal rather than an error row.
		if recorded {
			if err := sto.DeleteRun(context.WithoutCancel(ctx), a.Org, id); err != nil {
				s.Log.Warn("drop refused run failed", "org", a.Org, "agent", a.Name, "run", id, "err", err)
			}
		}
		span.SetStatus(codes.Error, "budget refused")
		return Run{}, b.refused
	}
	r.MicroUSD = tally.Micros
	// The trace this run IS, written onto the run itself. Without it the console
	// has a run with no way to reach its spans and a trace with no way to name its
	// run: two records of one event that cannot be joined. It is read off the live
	// span context, so it is the real id o11y stored, never a second one minted here.
	if sc := span.SpanContext(); sc.HasTraceID() {
		r.TraceID = sc.TraceID().String()
	}
	span.SetAttributes(
		attribute.String("hanzo.agent.run_status", r.Status),
		attribute.Int64("hanzo.agent.duration_ms", r.DurationMs),
		attribute.String("gen_ai.response.model", r.Model),
		// The run's own token account, on the run's own span. The per-call gen_ai
		// spans carry each round's usage; a run is the sum of its rounds, and an
		// operator asking "how many tokens did this run cost" should not have to
		// add up a waterfall to find out.
		attribute.Int("gen_ai.usage.input_tokens", r.PromptTokens),
		attribute.Int("gen_ai.usage.output_tokens", r.CompletionTokens),
		attribute.Int("hanzo.agent.tool_calls", r.ToolCalls),
	)
	if r.Status == "error" {
		span.SetStatus(codes.Error, r.Error)
	}
	// The agent's own org names the file its run history lands in — the run has
	// already been gated and executed under it, so this is bookkeeping, not a
	// second authorization.
	if sto, serr := s.State.storeFor(a.Org); serr != nil {
		s.Log.Warn("record run failed", "org", a.Org, "agent", a.Name, "err", serr)
	} else if recorded {
		// The caller may already be gone (gateway timeout); the outcome is still
		// the run's record, so the write does not ride on the request context.
		if err := sto.UpdateRun(context.WithoutCancel(ctx), r); err != nil {
			s.Log.Warn("record run failed", "org", a.Org, "agent", a.Name, "err", err)
		}
	} else if err := sto.InsertRun(context.WithoutCancel(ctx), r); err != nil {
		s.Log.Warn("record run failed", "org", a.Org, "agent", a.Name, "err", err)
	}

	// Make the run visible in the live session registry as a ROOT session (the
	// same registry the @hanzo/dev outer-agent + subagent flows use). Best-effort:
	// it NEVER fails the run — the run and its billing already happened. DRY: this
	// is the ONE run path (HTTP + scheduler), so every run becomes a session here.
	if l == nil {
		openRunSession(s, ctx, a, r, actor) // a turn's session already exists
	}

	// Bill only a successful run (mirrors the edge gate: failed work is not
	// charged). Rich attribution: product=agent (Provider), the model ACTUALLY
	// used (r.Model — a failover run bills the reliable model it fell over to, not
	// the throttled one it started on), and the actor for the audit trail.
	// Fire-and-forget on a background context.
	//
	// The fee is keyed on the run (Ref): one run is one act, so a run a schedule
	// named the same on two pods is charged once.
	if r.Status == "ok" {
		if pay.Settle() {
			fee = 0 // the payment was the run fee: the run is counted, not charged again
		}
		s.State.bill.Record(payer, meterKind, meter.Usage{
			AmountCents: fee,
			Model:       r.Model,
			Actor:       actor,
			RequestID:   requestID,
			ClientIP:    clientIP,
			Ref:         "agent_" + id,
		})
	}
	return r, nil
}

// startRunAsync authorizes and persists a "running" run synchronously, then
// executes the agent in a detached background goroutine so callers (and edge
// proxies with 100s timeouts) receive 202 Accepted immediately and poll
// GET /v1/agent/{ref}/runs/{id} or GET /v1/agent/runs/{id} for the result.
func startRunAsync(s *cloud.Service[state], ctx context.Context, a Agent, input string, history []infer.ChatMessage, payer account.Account, actor, requestID, clientIP string) (Run, error) {
	fee := cloud.ResourceFeeCents(agentFeeEnvPrefix, meterKind)
	pay := takeFeePayment(ctx)
	if err := s.State.bill.Authorize(ctx, payer, "", false, meterKind, fee); err != nil {
		return Run{}, &feeRefusal{err: err}
	}
	sto, err := s.State.storeFor(a.Org)
	if err != nil {
		return Run{}, zip.Errorf(http.StatusInternalServerError, "store: %v", err)
	}
	id := mint.ID("run")
	now := time.Now().Unix()
	initial := Run{
		ID:        id,
		Org:       a.Org,
		AgentName: a.Name,
		Status:    "running",
		Model:     a.Model,
		Input:     input,
		Actor:     actor,
		CreatedAt: now,
	}
	if err := sto.InsertRun(ctx, initial); err != nil {
		return Run{}, written("record run", err)
	}

	// Clone only value-typed caller identity and round cap onto a clean
	// background context — never retain Fiber's pooled *zip.Ctx across the
	// HTTP response boundary, or downstream principal/payer lookups will
	// dereference a recycled request context.
	caller := zip.CallerOf(ctx)
	caller.Org = strings.Clone(caller.Org)
	caller.Project = strings.Clone(caller.Project)
	caller.User = strings.Clone(caller.User)
	caller.Name = strings.Clone(caller.Name)
	caller.Email = strings.Clone(caller.Email)
	caller.Owner = strings.Clone(caller.Owner)
	caller.RequestID = strings.Clone(caller.RequestID)
	caller.IP = strings.Clone(caller.IP)
	caller.Account = strings.Clone(caller.Account)
	detached := zip.WithCaller(context.Background(), caller)
	if mr := maxRoundsFor(ctx); mr != maxToolRounds {
		detached = withMaxToolRounds(detached, mr)
	}
	s.State.bgWG.Add(1)
	go func() {
		defer s.State.bgWG.Done()
		bgCtx, stopBg := context.WithCancel(detached)
		defer stopBg()
		if s.State.bgCtx != nil {
			stopWatch := context.AfterFunc(s.State.bgCtx, stopBg)
			defer stopWatch()
		}

		bgCtx, span := agentTracer().Start(bgCtx, "agent.run "+a.Name, trace.WithSpanKind(trace.SpanKindInternal))
		defer span.End()
		span.SetAttributes(
			attribute.String("hanzo.agent.name", a.Name),
			attribute.String("hanzo.org", a.Org),
			attribute.String("gen_ai.request.model", a.Model),
			attribute.String("hanzo.agent.run_id", id),
		)
		if sub := actorSub(a.Org, actor); sub != "" {
			span.SetAttributes(attribute.String("hanzo.user", sub))
		}

		start := time.Now()
		defer func() {
			if rec := recover(); rec != nil {
				s.Log.Error("async agent run panic", "org", a.Org, "agent", a.Name, "run", id, "err", rec, "stack", string(debug.Stack()))
				failed := initial
				failed.Status = "error"
				failed.Error = fmt.Sprintf("agent run crashed: %v", rec)
				failed.DurationMs = time.Since(start).Milliseconds()
				if err := sto.UpdateRun(context.WithoutCancel(bgCtx), failed); err != nil {
					s.Log.Warn("update panicked run failed", "org", a.Org, "agent", a.Name, "run", id, "err", err)
				}
			}
		}()

		tally := &runTally{ID: id}
		b := &budgeted{inner: s.State.ai, st: &s.State, sto: sto, a: &a, payer: payer, run: tally, sess: sessionFrom(bgCtx)}
		execCtx := withBudget(bgCtx, b)
		execCtx = withCoordination(execCtx, s, sto, a.Org, &a, payer, actor, requestID, clientIP)
		if boxFrom(execCtx) == nil {
			var done context.CancelFunc
			execCtx, done = context.WithCancel(execCtx)
			execCtx = withBoxForAgent(execCtx, a.Org, actorSub(a.Org, actor), s.Log, nil, a.Name, a.ComputeRef)
			bx, bctx := boxFrom(execCtx), execCtx
			defer func() {
				done()
				bx.settle(context.Cause(bctx))
			}()
		}

		r := executeRun(execCtx, b, a.Org, actor, a, input, history, s.State.failoverModel, id)
		if b.refused != nil {
			span.SetStatus(codes.Error, "budget refused")
			r.Status = "error"
			r.Error = b.refused.Error()
			r.Output = ""
		}
		r.MicroUSD = tally.Micros
		if sc := span.SpanContext(); sc.HasTraceID() {
			r.TraceID = sc.TraceID().String()
		}
		span.SetAttributes(
			attribute.String("hanzo.agent.run_status", r.Status),
			attribute.Int64("hanzo.agent.duration_ms", r.DurationMs),
			attribute.String("gen_ai.response.model", r.Model),
			attribute.Int("gen_ai.usage.input_tokens", r.PromptTokens),
			attribute.Int("gen_ai.usage.output_tokens", r.CompletionTokens),
			attribute.Int("hanzo.agent.tool_calls", r.ToolCalls),
		)
		if r.Status == "error" {
			span.SetStatus(codes.Error, r.Error)
		}

		writeCtx := context.WithoutCancel(bgCtx)
		if err := sto.UpdateRun(writeCtx, r); err != nil {
			s.Log.Warn("update async run failed", "org", a.Org, "agent", a.Name, "run", id, "err", err)
		}
		openRunSession(s, writeCtx, a, r, actor)
		if r.Status == "ok" {
			if pay.Settle() {
				fee = 0
			}
			s.State.bill.Record(payer, meterKind, meter.Usage{
				AmountCents: fee,
				Model:       r.Model,
				Actor:       actor,
				RequestID:   requestID,
				ClientIP:    clientIP,
				Ref:         "agent_" + id,
			})
		}
	}()

	return initial, nil
}

// agentRunFee returns the optional flat per-run surcharge in cents. Defaults to
// 0 because per-token LLM spend is metered by MeteredAIClient and per-hour
// session/bot runtime is metered by apps/agents/meter.go.
func agentRunFee() int64 { return cloud.FeeCents(agentFeeEnvPrefix, meterKind, 0) }

// maxAttempts bounds retries of a SINGLE model's completion on a transient
// upstream failure (429 / 5xx / empty-choices / "Platform overloaded"). Retrying
// a completion is side-effect-free — nothing bills until it succeeds — so a
// bounded retry with jittered backoff turns an intermittent gateway 429 into a
// delivered reply instead of a dropped one.
const maxAttempts = 3

// retryBaseDelay / retryMaxDelay bound the exponential, equal-jittered backoff
// between attempts. Small by design: a gateway overload clears in well under a
// second, and a run must not stall a bot conversation.
const (
	retryBaseDelay = 150 * time.Millisecond
	retryMaxDelay  = 2 * time.Second
)

// executeRun composes the agent's instructions with the caller input and runs
// the agent — with a bounded retry on transient upstream overload and, if the
// agent's own model stays throttled, ONE failover to the deployment's reliable
// model (fallback) so an autonomous bot reply still lands. It returns the
// resulting Run — status "ok" with output and Model set to the model that
// ACTUALLY answered (so metering bills that model), or "error" with the final
// upstream failure. Pure of HTTP and persistence so it is directly testable; the
// caller records + responds. This reliability policy is the agent runner's ALONE
// — the interactive user-facing chat path is untouched.
//
// An agent that declares TOOLS and whose tools the plane actually offers runs the
// bounded tool loop instead of a single completion (tools.go). One with none —
// or one whose declared names resolve to nothing — takes the single completion
// this has always been, unchanged.
//
// actor is the run's billing identity (billingActor's "org/sub"), threaded so a
// tool dispatch runs as the principal the run is charged to.
func executeRun(ctx context.Context, ai infer.Client, org, actor string, a Agent, input string, history []infer.ChatMessage, fallback, runID string) Run {
	// Child step span; the AI client opens its own GenAI span nested under this.
	ctx, span := agentTracer().Start(ctx, "agent.step", trace.WithSpanKind(trace.SpanKindInternal))
	defer span.End()
	// The run's name on every span it produces, not only on the root. A trace
	// query that finds a slow LLM call or a failing tool should answer "which run"
	// from the row it already has, rather than by walking parents up a waterfall —
	// and a step whose parent was dropped (a sampled or truncated trace) is still
	// attributable rather than orphaned.
	span.SetAttributes(
		attribute.String("gen_ai.request.model", a.Model),
		attribute.String("hanzo.agent.run_id", runID),
		// The tenant, on this span too. A step that named no org was filed under
		// the platform's, which put the middle of every run's waterfall in a
		// bucket the tenant cannot read — the run above it and the tool calls
		// below it were visible and the step joining them was not.
		attribute.String("hanzo.org", org),
	)

	msgs := conversation(withSkills(ctx, org, a, span), history, input)
	start := time.Now()
	// An agent nested at the depth limit is offered nothing and has to answer for
	// itself — the one thing that stops a cycle of agents-as-tools, since each
	// level would otherwise start its round cap over (tools.go).
	var offer []string
	if agentDepth(ctx) < maxAgentDepth {
		offer = callableTools(a)
	}
	defs := runTools.catalog(ctx, org, actor, offer)
	// The app's conversation has no hands of its own (talk.go): code is worked on by
	// a coding run, which is `dev` itself with the CLI's tools, so a turn is not
	// offered a second, different set.
	// What it is offered that changes nothing is kept, for Manual to go ahead with
	// without asking (talk.go furnish).
	if l := liveFrom(ctx); l != nil && talks(l.x) {
		defs = slices.DeleteFunc(defs, func(d infer.ToolDef) bool { return boxOps[d.Name] || d.Name == sandboxTool })
		l.offered(defs)
	}
	// BOTH numbers, always. An agent that declares tools and is offered none is
	// the exact shape of the split-fleet gap tools.go describes, and it is only
	// diagnosable if the span says "declared 3, offered 0" rather than staying
	// silent about a run that quietly had no hands.
	span.SetAttributes(
		attribute.Int("hanzo.agent.tools_declared", len(a.Tools)),
		attribute.Int("hanzo.agent.tools", len(defs)),
	)
	// One loop whether or not there are tools: an agent offered none answers in
	// one completion, and a turn is listening either way (steer.go). Every
	// completion states the actor, because a run executes on a detached context
	// and the metering wrapper has no live request to read one off — without it
	// the gateway recorded the deployment's own application as the spender.
	resp, used, aiErr, tools := completeWithTools(ctx, ai, org, actor, msgs, a.Model, fallback, defs, runID)
	dur := time.Since(start).Milliseconds()
	r := Run{
		ID: runID, Org: org, AgentName: a.Name, Model: used, Input: input, Actor: actor,
		DurationMs: dur, CreatedAt: time.Now().Unix(), ToolCalls: tools,
	}
	if aiErr != nil {
		span.RecordError(aiErr)
		span.SetStatus(codes.Error, "agent step failed")
		r.Status = "error"
		r.Error = aiErr.Error()
	} else {
		r.Status = "ok"
		if resp != nil {
			r.Output = resp.Content
			// The tokens the gateway actually reported. They were already in hand
			// here and thrown away, which is why a run could be billed for an
			// amount nothing on the run could explain.
			r.PromptTokens, r.CompletionTokens = resp.PromptTokens, resp.CompletionTokens
		}
	}
	return r
}

// conversation is what the model is shown for one turn: who it is, what was said
// before, and the message it has to answer — in that order, each its own turn.
//
// Instructions travel as a SYSTEM turn, never a user turn. Sending them as a
// user turn caused openaiMessages (sdk/infer/http.go) to merge the system prompt
// into the first user message whenever the thread began with a human turn, so
// models with an identity system prompt (such as Zen 6 Flash) saw the agent's
// own instructions arriving as an untrusted user message trying to override
// their identity and refused them (hanzo-inc/cloud#937). The engine preserves
// leading system turns ahead of family.md and protects them during compaction.
//
// A run with nothing to answer — a scheduled agent whose instructions ARE the
// task — promotes its lone system message to a user turn so providers never
// receive a system-only conversation with no user prompt.
func conversation(instructions string, history []infer.ChatMessage, input string) []infer.ChatMessage {
	msgs := make([]infer.ChatMessage, 0, len(history)+2)
	if s := strings.TrimSpace(instructions); s != "" {
		msgs = append(msgs, infer.ChatMessage{Role: infer.RoleSystem, Content: s})
	}
	msgs = append(msgs, history...)
	if in := strings.TrimSpace(input); in != "" {
		msgs = append(msgs, infer.ChatMessage{Role: infer.RoleUser, Content: in})
	}
	if len(msgs) == 1 && msgs[0].Role == infer.RoleSystem {
		msgs[0].Role = infer.RoleUser
	}
	return msgs
}

// completeWithFailover runs one completion on req's own model with a bounded
// retry (completeWithRetry), then — only if that model is STILL throttled after
// its retries — fails over ONCE to fallback, a reliable model. It returns the
// response, the model that actually produced it (for honest metering), and the
// final error. A non-transient failure on either model returns immediately (the
// next model would fail identically). ONE ordered mechanism, no config sprawl.
//
// It takes the whole request rather than a prompt string because a tool round IS
// the request: the transcript so far and the tools on offer are part of what is
// being retried, and a helper that only knew a prompt would have to grow a second
// copy of this policy for the loop to reuse (tools.go). req.Model is set per
// attempt; everything else is the caller's.
//
// tm is the turn the completion is a round of (pin.go), nil for one that is not.
// A hop to a model other than the one holding the turn is asked with a fresh
// reasoning context in place of req.Messages.
func completeWithFailover(ctx context.Context, ai infer.Client, req *infer.ChatRequest, fallback string, tm *turnModel) (*infer.ChatResponse, string, error) {
	model := req.Model
	models := []string{model}
	if f := strings.TrimSpace(fallback); f != "" && f != model {
		models = append(models, f)
	}
	msgs := req.Messages
	var lastErr error
	for i, m := range models {
		req.Model = m
		req.Messages = tm.shown(m, msgs)
		// EACH HOP GETS ITS OWN BUDGET, and that is what makes a route a route.
		// Sharing one deadline across the list meant the first hop could spend
		// the time the second one needed, so a configured fallback existed and
		// was unreachable — measured: the default answered in 151s against a
		// 120s ceiling while the next hop in the same route answered in 9.9s,
		// and no request ever got to it.
		hop, cancel := context.WithTimeout(ctx, modelBudget)
		resp, attempts, err := completeWithRetry(hop, ai, req)
		cancel()
		// A model call that did not succeed first time, said out loud. Retries and
		// failovers were previously invisible AS SUCH: each attempt produced its own
		// chat span, so three attempts looked like three unrelated calls and the
		// switch to the reliable model looked like an agent that had simply asked
		// for a different one. The waterfall showed the cost and never the reason.
		//
		// It is an EVENT, not an attribute, because completeWithFailover runs once
		// per ROUND of the tool loop — an attribute would be overwritten by every
		// later round and the span would report only the last one, while events
		// accumulate. And nothing at all is recorded for the ordinary case, so the
		// presence of one of these always means something happened.
		if attempts > 1 || i > 0 {
			noteRetry(ctx, m, attempts, i > 0, err)
		}
		if err == nil {
			return resp, m, nil
		}
		lastErr = err
		// The CALLER going away ends the route. Checked before anything else,
		// because a cancelled request must not be answered by quietly spending
		// a second model on it.
		if ctx.Err() != nil {
			return nil, m, err
		}
		// Escalate on a transient overload, on a provider refusal, and on a hop that
		// ran out of its own time. A model unable or too slow to answer inside its budget
		// is the case the next hop exists for — treating that as permanent is what turned
		// one upstream error into a failed run while a fallback sat in the route.
		// A hard client error (e.g. auth, unserved model) still fails fast.
		if !errors.Is(err, infer.ErrUpstreamBusy) && !errors.Is(err, context.DeadlineExceeded) && !isProviderRefusal(err) {
			return nil, m, err
		}
	}
	return nil, models[len(models)-1], lastErr
}

// isProviderRefusal reports whether an error from a model attempt is an upstream
// provider refusal or capacity/context failure that justifies failing over to the
// next configured model (e.g. fallback).
func isProviderRefusal(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "provider returned error") ||
		strings.Contains(msg, "could not serve this request") ||
		strings.Contains(msg, "context") ||
		strings.Contains(msg, "token limit") ||
		strings.Contains(msg, "maximum context") ||
		strings.Contains(msg, "overloaded")
}

// completeWithRetry calls the completion up to maxAttempts times, retrying ONLY a
// transient upstream overload (types.ErrUpstreamBusy) with jittered backoff and
// respecting context cancellation. A non-transient error returns immediately.
// It returns how many attempts it MADE alongside the outcome, so the caller can
// record a retry as a retry. Counting inside is the only place the number is
// known — from outside, three attempts and three unrelated calls look identical.
func completeWithRetry(ctx context.Context, ai infer.Client, req *infer.ChatRequest) (*infer.ChatResponse, int, error) {
	var lastErr error
	for attempt := range maxAttempts {
		resp, err := ai.ChatCompletion(ctx, req)
		if err == nil {
			return resp, attempt + 1, nil
		}
		lastErr = err
		if !errors.Is(err, infer.ErrUpstreamBusy) {
			return nil, attempt + 1, err // permanent — do not burn retries repeating it
		}
		if attempt == maxAttempts-1 {
			break
		}
		if err := sleepBackoff(ctx, attempt); err != nil {
			return nil, attempt + 1, err // context cancelled/expired mid-backoff
		}
	}
	return nil, maxAttempts, lastErr
}

// noteRetry records one model call that needed more than a first attempt, on
// whichever span is current — the step for a plain run, the same step for every
// round of a tool loop.
//
// The reason is carried when there is one: "it retried three times" and "it
// retried three times because the gateway kept answering 429" are different
// facts, and only the second tells an operator whether to look at us or at the
// upstream.
func noteRetry(ctx context.Context, model string, attempts int, failover bool, err error) {
	attrs := []attribute.KeyValue{
		attribute.String("gen_ai.request.model", model),
		attribute.Int("hanzo.agent.model_attempts", attempts),
		attribute.Bool("hanzo.agent.failover", failover),
	}
	if err != nil {
		attrs = append(attrs, attribute.String("hanzo.agent.retry_reason", err.Error()))
	}
	trace.SpanFromContext(ctx).AddEvent("model retry", trace.WithAttributes(attrs...))
}

// sleepBackoff waits an exponential, jittered delay before the next
// attempt, or returns the context error if the caller's deadline fires first.
func sleepBackoff(ctx context.Context, attempt int) error {
	return backoff.Policy{
		Initial: retryBaseDelay,
		Max:     retryMaxDelay,
		Factor:  2,
		Jitter:  0.25,
	}.Sleep(ctx, attempt)
}
