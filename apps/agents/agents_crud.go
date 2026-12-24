package agents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/internal/aimodel"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	iamschema "hanzo.ai/iam/pkg/schema"
	"zap-proto.io/zip"
)

// CreateAgent defines an agent in the caller's org: a model, a system prompt
// (instructions) and a set of tool names. The name must be unique in the org and
// match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$. An omitted model takes the
// deployment's configured default; a named one is checked against the gateway's
// served catalog, so a model this deployment never serves is refused here rather
// than failing at run time. A long-running agent must carry a 5-field cron
// schedule (the scheduler would otherwise never fire it) and counts against a
// per-org cap on scheduled agents. An agent spawned by another names it as its
// parent; the parent must be an agent of the caller's org, and the new agent
// carries its whole lineage.
//
// Example: {"name": "helper", "model": "enso-flash", "instructions": "be terse"}
func (o agentOps) create(ctx context.Context, in *createAgentIn) (*agentView, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	body := *in
	name := strings.TrimSpace(body.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	if !nameRE.MatchString(name) {
		return nil, zip.ErrBadRequest("name must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
	}
	// Model resolution: a client-supplied model is validated against the
	// gateway's served catalog (a clean 400 for e.g. claude-sonnet-4-5 that this
	// gateway never serves, instead of a confusing run-time 502). An OMITTED
	// model falls back to the deployment default (a valid catalog model the
	// operator configured) — trusted, not re-validated — so a bot launched
	// without a model still runs. If neither is present the model is required.
	//
	// Then aimodel.ZenModel normalizes: an upstream family name never enters the
	// registry, so it can never be served back out of one. The registry stores
	// exactly what we would show, which keeps the read guard in toView a no-op
	// rather than a lie about what the agent runs on.
	model := strings.TrimSpace(body.Model)
	if model == "" {
		model = aimodel.DefaultModel
	} else if err := validateModel(s, ctx, model); err != nil {
		return nil, err
	}
	model = aimodel.ZenModel(model)
	if len(body.Instructions) > maxInstructions {
		return nil, zip.ErrBadRequest("instructions too large")
	}
	mode, schedule, err := validateLifecycle(body.ExecutionMode, body.Schedule)
	if err != nil {
		return nil, err
	}
	computeRef, err := validateRef("computeRef", body.ComputeRef)
	if err != nil {
		return nil, err
	}
	serviceAccountID, err := validateRef("serviceAccountId", body.ServiceAccountID)
	if err != nil {
		return nil, err
	}
	mark, err := iamschema.MarkOf(body.Avatar, body.Emoji)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	source, licence, err := provenanceOf(mark.Avatar, body.AvatarSource, body.AvatarLicence)
	if err != nil {
		return nil, err
	}
	if err := validateBudget(body.CapMicroUSD, body.MaxTaskMicroUSD, body.Period); err != nil {
		return nil, err
	}
	// Cap the org's scheduler footprint (Red LOW-1): a tenant cannot create an
	// unbounded number of scheduled agents that each add recurring load to the
	// shared store. Only counts when this create is itself long-running.
	if mode == ModeLongRunning {
		if err := authorizeResident(ctx, s.State.bill, org); err != nil {
			return nil, err
		}
		n, err := sto.CountLongRunning(ctx, org)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "count: %v", err)
		}
		if n >= longRunningCap() {
			return nil, zip.Errorf(http.StatusConflict,
				"long-running agent limit reached for this org (max %d)", longRunningCap())
		}
	}
	var parent Agent
	if ref := strings.TrimSpace(body.Parent); ref != "" {
		parent, err = sto.Resolve(ctx, org, ref)
		if err == errNotFound {
			return nil, zip.ErrNotFound("parent agent not found in this org")
		}
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "parent: %v", err)
		}
		if len(parent.Lineage) >= maxLineage {
			return nil, zip.Errorf(http.StatusConflict, "a spawn chain is at most %d agents deep", maxLineage)
		}
	}
	if err := validateDeclaredTools(ctx, org, cleanList(body.Tools)); err != nil {
		return nil, err
	}
	id := mint.ID("agent")
	now := time.Now().Unix()
	a := Agent{
		ID: id, Org: org, Name: name, Model: model, Instructions: body.Instructions,
		Description: strings.TrimSpace(body.Description), Tools: cleanList(body.Tools),
		Status: "ready", ExecutionMode: mode, Schedule: schedule,
		ComputeRef: computeRef, ServiceAccountID: serviceAccountID,
		Avatar: mark.Avatar, Emoji: mark.Emoji,
		AvatarSource: source, AvatarLicence: licence,
		CreatedAt: now, UpdatedAt: now,
		// A bot born RESIDENT starts accruing now. A one-shot agent starts no
		// clock at all — it costs its per-run fee when it is invoked and nothing
		// while it sits in the roster — so its watermark stays zero and the sweep
		// never sees it.
		Payer:       payerOf(ctx, org).Subject(),
		CapMicroUSD: body.CapMicroUSD, MaxTaskMicroUSD: body.MaxTaskMicroUSD, Period: body.Period,
		PeriodStartedAt: periodStart(time.Now(), body.Period),
		CreatedBy:       creatorOf(ctx),
	}
	if parent.ID != "" {
		a.Parent, a.Lineage = parent.ID, append([]string{parent.ID}, parent.Lineage...)
	}
	if gRef := strings.TrimSpace(body.GroupID); gRef != "" {
		grp, gerr := sto.ResolveGroup(ctx, org, gRef)
		if errors.Is(gerr, errGroupNotFound) {
			return nil, zip.ErrBadRequest("group not found in this org")
		}
		if gerr != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "group: %v", gerr)
		}
		a.GroupID = grp.ID
		if body.Layer <= 0 {
			a.Layer = grp.Layer
		}
	}
	if body.Layer > 0 {
		if body.Layer > 8 {
			return nil, zip.ErrBadRequest("layer must be between 0 and 8")
		}
		a.Layer = body.Layer
	}
	if body.IsPrimary {
		a.IsPrimary = true
		a.Layer = 0
	}
	if mode == ModeLongRunning {
		a.MeteredAt = now
	}
	if err := sto.Create(ctx, a); err != nil {
		if err == errConflict {
			return nil, zip.ErrConflict("agent already exists in this org")
		}
		return nil, written("persist", err)
	}
	if a.GroupID != "" {
		if grp, gerr := sto.ResolveGroup(ctx, org, a.GroupID); gerr == nil && !slices.Contains(grp.Members, a.Name) {
			grp.Members = append(grp.Members, a.Name)
			grp.UpdatedAt = now
			_ = sto.UpdateGroup(ctx, grp)
		}
	}
	v := toView(a, 0)
	return &v, nil
}

// ListAgents returns every agent defined in the caller's org, each with the
// number of runs recorded against it. A retired built-in is left out.
func (o agentOps) list(ctx context.Context, _ *cloud.Unit) (*agentList, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	rows, err := sto.List(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list: %v", err)
	}
	out := make([]agentView, 0, len(rows))
	scope := runScopeOf(ctx, org)
	for _, a := range rows {
		if a.Status == retired {
			continue
		}
		n, err := sto.CountRuns(ctx, org, a.Name, scope)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "runs: %v", err)
		}
		out = append(out, toView(a, n))
	}
	return &agentList{Agents: out}, nil
}

// GetAgent returns one agent with its system prompt and the caller's own 20 most
// recent runs of it: a run's input and output are its person's.
// The ref is the agent's public id or its org-unique name — a created agent is
// immediately gettable by whatever create handed back.
//
// Example: {"ref": "helper"}
func (o agentOps) get(ctx context.Context, in *agentRef) (*agentDetail, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	a, err := sto.Resolve(ctx, org, strings.TrimSpace(in.Ref))
	if err == errNotFound {
		return nil, zip.ErrNotFound("agent not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get: %v", err)
	}
	runs, err := sto.ListRuns(ctx, org, a.Name, runScopeOf(ctx, org), 20)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "runs: %v", err)
	}
	rv := make([]agentRunView, 0, len(runs))
	for _, r := range runs {
		rv = append(rv, toRunView(r))
	}
	return &agentDetail{
		agentView: toView(a, len(runs)), Instructions: a.Instructions, RecentRuns: rv,
	}, nil
}

// updateAgentIn is a partial update. Every field is optional — a field the
// request omits is left alone — and the agent is addressed by the path.
//
// The mutable fields are spelled out HERE rather than in an embedded body struct
// that has exactly one user: zip's schema walk skips an embedded field of an
// unexported type, so an embedded body would publish a request schema holding
// only `ref` and every generated client would be unable to send anything.
type updateAgentIn struct {
	// Ref is the agent to update — its public id or org-unique name, from the path.
	Ref string `json:"ref"`
	// Model re-points the agent at another model, checked against the gateway's
	// served catalogue exactly as create checks it. Empty STRING is refused — say
	// nothing to keep the current one. Past runs keep the model that served them.
	Model *string `json:"model"`
	// Instructions replaces the system prompt whole, up to 32 KiB. There is no
	// append: a prompt is one text, and sending "" clears it.
	Instructions *string `json:"instructions"`
	// Description replaces the line other agents read in the tool catalogue.
	Description *string `json:"description"`
	// Tools replaces the whole allow-list, it does not add to it. Sending [] takes
	// every tool away, which is the only way to say that.
	Tools *[]string `json:"tools"`
	// ExecutionMode switches between one-shot and long-running. The RESULTING
	// mode+schedule are validated together, so switching to long-running without a
	// stored or supplied cron is refused rather than accepted into an agent the
	// scheduler would skip forever. A switch INTO long-running counts against the
	// per-org cap and can be a 409.
	ExecutionMode *string `json:"executionMode"`
	// Schedule replaces the cron. It is validated against the mode this update
	// leaves behind, and dropped if that mode is one-shot.
	Schedule *string `json:"schedule"`
	// ComputeRef re-binds (or, with "", unbinds) the visor machine. Opaque here.
	ComputeRef *string `json:"computeRef"`
	// ServiceAccountID re-points (or, with "", clears) the IAM service account a
	// scheduled run is billed as. Clearing it puts that spend back on the org.
	ServiceAccountID *string `json:"serviceAccountId"`
	// Avatar and Emoji re-draw the agent. Sending either replaces the pair, so
	// setting an image clears a glyph and "" for both goes back to the initial —
	// there is no state where a row holds two answers.
	Avatar *string `json:"avatar"`
	// Emoji re-draws the agent as a glyph. Sending either of the pair replaces
	// BOTH, so setting a glyph clears an image and "" for both goes back to the
	// initial — there is no state where a row holds two answers.
	Emoji *string `json:"emoji"`
	// AvatarSource and AvatarLicence say where the avatar image came from. They
	// move with the image: sending avatar replaces both, so an image sent without
	// them has none, and sending either replaces the pair.
	AvatarSource *string `json:"avatar_source"`
	// AvatarLicence is the licence's short name. Sending avatar or avatar_source
	// without it clears it, so a replaced image never keeps the old one's licence.
	AvatarLicence *string `json:"avatar_licence"`

	// The budget, any part of it. Changing the period opens a new window.
	CapMicroUSD *int64 `json:"cap_micro_usd"`
	// MaxTaskMicroUSD is the ceiling for a single run, in micro-USD. A session
	// cannot exceed it even when the period cap still has room, so one runaway
	// task cannot consume a month.
	MaxTaskMicroUSD *int64 `json:"max_task_micro_usd"`
	// Period is the window the cap resets on: day, week or month.
	Period *string `json:"period"`
	// IsPrimary promotes (with true) or demotes (with false) this bot as the org's
	// sole Primary Bot; promoting clears isPrimary on every other bot in the org.
	IsPrimary *bool `json:"isPrimary,omitempty"`
	// GroupID assigns this bot to a Bot Group (by grp_... id or name), or removes
	// it from its group when set to "".
	GroupID *string `json:"groupId,omitempty"`
	// Layer updates the bot's coordination tier (0..8).
	Layer *int `json:"layer,omitempty"`
}

// UpdateAgent changes an agent in place. Every field is optional; a field the
// request omits keeps its stored value. The resulting mode+schedule are
// re-validated together, so a partial update can never leave a long-running
// agent without the cron the scheduler needs to fire it, and a transition INTO
// long-running counts against the per-org cap on scheduled agents.
//
// Example: {"ref": "helper", "instructions": "be terse and cite sources"}
func (o agentOps) update(ctx context.Context, in *updateAgentIn) (*agentView, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	a, err := sto.Resolve(ctx, org, strings.TrimSpace(in.Ref))
	if err == errNotFound {
		return nil, zip.ErrNotFound("agent not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get: %v", err)
	}
	if !manages(ctx, org, a) {
		return nil, zip.ErrForbidden("only the agent's creator or an admin of the org may change it")
	}
	body := *in
	if body.Model != nil {
		m := strings.TrimSpace(*body.Model)
		if m == "" {
			return nil, zip.ErrBadRequest("model cannot be empty")
		}
		if err := validateModel(s, ctx, m); err != nil {
			return nil, err
		}
		a.Model = aimodel.ZenModel(m)
	}
	if body.Instructions != nil {
		if len(*body.Instructions) > maxInstructions {
			return nil, zip.ErrBadRequest("instructions too large")
		}
		a.Instructions = *body.Instructions
	}
	if body.Description != nil {
		a.Description = strings.TrimSpace(*body.Description)
	}
	if body.Tools != nil {
		if err := validateDeclaredTools(ctx, org, cleanList(*body.Tools)); err != nil {
			return nil, err
		}
		a.Tools = cleanList(*body.Tools)
	}
	if body.ComputeRef != nil {
		if a.ComputeRef, err = validateRef("computeRef", *body.ComputeRef); err != nil {
			return nil, err
		}
	}
	if body.ServiceAccountID != nil {
		if a.ServiceAccountID, err = validateRef("serviceAccountId", *body.ServiceAccountID); err != nil {
			return nil, err
		}
	}
	prevGroupID := a.GroupID
	if body.GroupID != nil {
		gRef := strings.TrimSpace(*body.GroupID)
		if gRef == "" {
			a.GroupID = ""
		} else {
			grp, gerr := sto.ResolveGroup(ctx, org, gRef)
			if errors.Is(gerr, errGroupNotFound) {
				return nil, zip.ErrBadRequest("group not found in this org")
			}
			if gerr != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "group: %v", gerr)
			}
			a.GroupID = grp.ID
			if body.Layer == nil && !a.IsPrimary {
				a.Layer = grp.Layer
			}
		}
	}
	if body.Layer != nil {
		if *body.Layer < 0 || *body.Layer > 8 {
			return nil, zip.ErrBadRequest("layer must be between 0 and 8")
		}
		a.Layer = *body.Layer
	}
	if body.IsPrimary != nil {
		a.IsPrimary = *body.IsPrimary
		if a.IsPrimary {
			a.Layer = 0
		}
	}
	if body.CapMicroUSD != nil || body.MaxTaskMicroUSD != nil || body.Period != nil {
		cap, task, period := a.CapMicroUSD, a.MaxTaskMicroUSD, a.Period
		if body.CapMicroUSD != nil {
			cap = *body.CapMicroUSD
		}
		if body.MaxTaskMicroUSD != nil {
			task = *body.MaxTaskMicroUSD
		}
		if body.Period != nil {
			period = strings.TrimSpace(*body.Period)
		}
		if err := validateBudget(cap, task, period); err != nil {
			return nil, err
		}
		if period != a.Period {
			// A new window: the old period's spend does not carry into it.
			if err := sto.ResetPeriod(ctx, org, a.Name, periodStart(time.Now(), period)); err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "reset period: %v", err)
			}
			a.ConsumedMicroUSD = 0
		}
		a.CapMicroUSD, a.MaxTaskMicroUSD, a.Period = cap, task, period
	}
	if body.Avatar != nil || body.Emoji != nil || body.AvatarSource != nil || body.AvatarLicence != nil {
		// The pair moves together. Reading the unsent half off the stored row is
		// what makes "set an emoji" clear an image rather than leave the agent
		// holding both.
		avatar, emoji := a.Avatar, a.Emoji
		source, licence := a.AvatarSource, a.AvatarLicence
		if body.Avatar != nil {
			// A new image brings its own provenance or none.
			avatar, source, licence = *body.Avatar, "", ""
		}
		if body.Emoji != nil {
			emoji = *body.Emoji
		}
		if body.AvatarSource != nil || body.AvatarLicence != nil {
			source, licence = "", ""
			if body.AvatarSource != nil {
				source = *body.AvatarSource
			}
			if body.AvatarLicence != nil {
				licence = *body.AvatarLicence
			}
		}
		mark, merr := iamschema.MarkOf(avatar, emoji)
		if merr != nil {
			return nil, zip.ErrBadRequest(merr.Error())
		}
		if source, licence, err = provenanceOf(mark.Avatar, source, licence); err != nil {
			return nil, err
		}
		a.Avatar, a.Emoji = mark.Avatar, mark.Emoji
		a.AvatarSource, a.AvatarLicence = source, licence
	}
	// Re-validate the lifecycle from the RESULTING mode+schedule so a partial
	// update can't leave a long-running agent without a valid cron (which the
	// scheduler would then skip forever). Absent fields keep the stored value.
	wasLongRunning := a.ExecutionMode == ModeLongRunning
	mode, schedule := a.ExecutionMode, a.Schedule
	if body.ExecutionMode != nil {
		mode = *body.ExecutionMode
	}
	if body.Schedule != nil {
		schedule = *body.Schedule
	}
	if a.ExecutionMode, a.Schedule, err = validateLifecycle(mode, schedule); err != nil {
		return nil, err
	}
	// Enforce the per-org scheduler cap on a TRANSITION into long-running, so a
	// tenant can't sidestep the create-time cap by making N one-shot agents and
	// PATCHing them to long-running (Red LOW-1 follow-up). Only counts when the
	// agent was NOT already long-running (a no-op re-save of an existing
	// long-running agent must not 409 against its own row).
	if a.ExecutionMode == ModeLongRunning && !wasLongRunning {
		if err := authorizeResident(ctx, s.State.bill, org); err != nil {
			return nil, err
		}
		n, cerr := sto.CountLongRunning(ctx, org)
		if cerr != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "count: %v", cerr)
		}
		if n >= longRunningCap() {
			return nil, zip.Errorf(http.StatusConflict,
				"long-running agent limit reached for this org (max %d)", longRunningCap())
		}
	}
	a.UpdatedAt = time.Now().Unix()
	// A TRANSITION OUT of residency is a CLOSE, billed before the write that makes
	// it one: Update carries the new mode, and the moment it lands the row is
	// outside Resident and nothing will ever bill its tail. See closeResidency —
	// this is the exit a tenant can drive twice to make a bot free.
	if wasLongRunning && a.ExecutionMode != ModeLongRunning {
		closeResidency(ctx, s, sto, org, a)
	}
	// An org that rewrites a built-in's brief or title takes that agent over:
	// its seat mark goes, so the persona source never rewrites the edit, and a
	// retired seat is the org's live agent again.
	if body.Instructions != nil || body.Description != nil {
		if err := sto.Unseat(ctx, a.ID); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "update: %v", err)
		}
		if a.Status == retired {
			a.Status = "ready"
		}
	}
	if err := sto.Update(ctx, a); err != nil {
		if err == errNotFound {
			return nil, zip.ErrNotFound("agent not found")
		}
		return nil, written("update", err)
	}
	if prevGroupID != a.GroupID {
		if prevGroupID != "" {
			if oldGrp, gerr := sto.ResolveGroup(ctx, org, prevGroupID); gerr == nil {
				oldGrp.Members = slices.DeleteFunc(oldGrp.Members, func(m string) bool { return m == a.Name })
				oldGrp.UpdatedAt = a.UpdatedAt
				_ = sto.UpdateGroup(ctx, oldGrp)
			}
		}
		if a.GroupID != "" {
			if newGrp, gerr := sto.ResolveGroup(ctx, org, a.GroupID); gerr == nil && !slices.Contains(newGrp.Members, a.Name) {
				newGrp.Members = append(newGrp.Members, a.Name)
				newGrp.UpdatedAt = a.UpdatedAt
				_ = sto.UpdateGroup(ctx, newGrp)
			}
		}
	}
	// A TRANSITION into residency starts the runtime clock — and only a
	// transition does. Stamping on every save would be a second writer of a
	// watermark the sweep is moving, and stamping nothing would bill a
	// month-old one-shot agent for the month it was not a bot. Update writes
	// neither column for exactly that reason; this is the one place a mode
	// change reaches them. Same shape as the cap check above, and gated on the
	// same `!wasLongRunning`.
	if a.ExecutionMode == ModeLongRunning && !wasLongRunning {
		if serr := sto.Stamp(ctx, org, a.Name, payerOf(ctx, org).Subject(), a.UpdatedAt); serr != nil {
			s.Log.Warn("runtime meter: a bot went resident unstamped", "org", org, "agent", a.Name, "err", serr)
		}
	}
	n, _ := sto.CountRuns(ctx, org, a.Name, runScopeOf(ctx, org))
	v := toView(a, n)
	return &v, nil
}

// DeleteAgent removes an agent and every run recorded against it. Answers 204.
//
// Example: {"ref": "helper"}
func (o agentOps) del(ctx context.Context, in *agentRef) (*cloud.Unit, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	// Resolve id-or-name first, then delete by the canonical name (agent_runs
	// cascades on agent_name). Deleting by a raw id would never match the store's
	// name key and silently 404 a real agent.
	a, err := sto.Resolve(ctx, org, strings.TrimSpace(in.Ref))
	if err == errNotFound {
		return nil, zip.ErrNotFound("agent not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "resolve: %v", err)
	}
	if !manages(ctx, org, a) {
		return nil, zip.ErrForbidden("only the agent's creator or an admin of the org may delete it")
	}
	// The same close as the mode change above, at the other exit from the billable
	// set: a resident bot's row is about to stop existing, so its tail is charged
	// while there is still a row to charge it against.
	if a.ExecutionMode == ModeLongRunning {
		closeResidency(ctx, s, sto, org, a)
	}
	deleted, err := sto.Delete(ctx, org, a.Name)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "delete: %v", err)
	}
	if !deleted {
		return nil, zip.ErrNotFound("agent not found")
	}
	return nil, nil
}

type runReq struct {
	// Input is the caller's message for this run, composed with the agent's stored
	// instructions as the system prompt. Capped at 128 KiB.
	Input string `json:"input"`
	// Async starts the run asynchronously and returns 202 Accepted immediately
	// with the run handle (status "running"), avoiding edge proxy read timeouts
	// on long multi-step tool runs. Poll GET /v1/agent/{ref}/runs/{id} or
	// GET /v1/agent/runs/{id} for the terminal status and output.
	Async bool `json:"async,omitempty"`
	// MaxSteps optionally overrides the tool-round limit for this run (1..32,
	// default 20). Zero uses the default.
	MaxSteps int `json:"maxSteps,omitempty"`
}

// validateDeclaredTools refuses a tool name the org's tool plane does not serve.
//
// Agent.Tools is the agent's authority, and a name the plane never serves can
// never be called: the run silently offers the model nothing for it and the
// model answers from memory instead (cloud#12, where "fetch" and a mistyped
// grant were both accepted at create). Refusing it at create/update time turns
// that silence into a 400 that names the tool.
//
// Like validateModel it is a best-effort guard, not a security boundary: when
// the plane cannot be asked, or answers an empty surface, the check is skipped
// (fail open) so an outage never blocks a create. ToolsAll ("*") is the one way
// to say "whatever the surface serves" and is always accepted.
func validateDeclaredTools(ctx context.Context, org string, names []string) error {
	want := make([]string, 0, len(names))
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" && n != ToolsAll {
			want = append(want, n)
		}
	}
	if len(want) == 0 {
		return nil
	}
	actor := billingActor(org, zip.CallerOf(ctx).User)
	served, ok := servedTools(ctx, org, actor)
	if !ok || len(served) == 0 {
		return nil
	}
	var unknown []string
	for _, n := range want {
		if !served[n] {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return zip.ErrBadRequest(fmt.Sprintf("tool %s is not served by this org's tool plane", quoteAll(unknown)))
}

func quoteAll(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("%q", n)
	}
	return strings.Join(q, ", ")
}
