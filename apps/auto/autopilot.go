package auto

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

// autopilot.go is the canonical IFTTT ("if this, then that") autopilot surface
// served at /v1/autopilot/* (and /v1/auto/*).
//
// Rules never introduce a second execution engine, a second database table, or
// any polling loop:
//   - Every rule compiles onto a Flow + FlowVersion backed by the ONE durable
//     /v1/tasks execution engine (engine.go) and the ONE event-driven trigger
//     router (trigger.go).
//   - Every rule also compiles deterministically to a canonical /v1/flows
//     (hanzo.flow/v1) DAG graph so callers can preview, inspect, or run the
//     exact same graph on /v1/flows.
//   - Every external action dispatches through the ONE provider layer
//     (provider_run.go actProvider → provider.ActionFor / client/provider).

const autopilotFlowSchema = "hanzo.flow/v1"

var autopilotIdentRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// AutopilotTrigger describes the "IF" half of an IFTTT autopilot rule.
type AutopilotTrigger struct {
	// Kind selects how the rule starts: "event" (or "webhook"), "schedule", or "manual".
	Kind string `json:"kind"`
	// Provider is the external provider slug emitting an event trigger (e.g. "github", "stripe", "slack").
	Provider string `json:"provider,omitempty"`
	// Event is the event name for an event trigger (e.g. "push", "charge.succeeded").
	Event string `json:"event,omitempty"`
	// Schedule is a structured schedule compiled onto a durable /v1/tasks cron schedule.
	Schedule *Schedule `json:"schedule,omitempty"`
	// Cron is an optional five-field cron expression when Schedule is omitted.
	Cron string `json:"cron,omitempty"`
	// TZ is the IANA time zone for Cron (defaults to UTC).
	TZ string `json:"tz,omitempty"`
}

// AutopilotCondition is an optional filter evaluated before actions run.
type AutopilotCondition struct {
	// Field is the left-hand value or template reference (e.g. "{{trigger.branch}}").
	Field string `json:"field"`
	// Op is the comparison operator: eq (default), neq, contains, gt, lt, exists.
	Op string `json:"op,omitempty"`
	// Value is the right-hand comparison value.
	Value any `json:"value,omitempty"`
}

// AutopilotAction describes one step in the "THEN" half of an IFTTT rule.
type AutopilotAction struct {
	// Name is the step identifier (optional; defaults to step_1, step_2, ...).
	Name string `json:"name,omitempty"`
	// Provider is the target provider ID (e.g. "slack", "google", "core", or any provider in apps/provider).
	Provider string `json:"provider"`
	// Action is the provider action name (e.g. "send_message", "http_request").
	Action string `json:"action"`
	// Input is the action argument map, supporting {{trigger.*}} and {{step.*}} references.
	Input map[string]any `json:"input,omitempty"`
}

// AutopilotRuleIn is the declarative IFTTT rule payload accepted by /v1/autopilot/compile
// and POST /v1/autopilot/rules.
type AutopilotRuleIn struct {
	// Name is the human display name of the rule.
	Name string `json:"name"`
	// If defines when the rule fires (event/webhook, durable schedule, or manual).
	If AutopilotTrigger `json:"if"`
	// Filter optionally gates execution; when false, the run finishes cleanly without running Then actions.
	Filter *AutopilotCondition `json:"filter,omitempty"`
	// Then is the ordered list of provider actions to execute.
	Then []AutopilotAction `json:"then"`
	// Enabled arms the rule's event subscription or durable /v1/tasks schedule immediately on create.
	Enabled bool `json:"enabled,omitempty"`
	// FolderID optionally groups the rule.
	FolderID string `json:"folderId,omitempty"`
	// ExternalID optionally records the caller's own rule identifier.
	ExternalID string `json:"externalId,omitempty"`
}

// AutopilotGraphNode is one node in a compiled hanzo.flow/v1 graph.
type AutopilotGraphNode struct {
	ID   string         `json:"id"`
	Kind string         `json:"kind"`
	Data map[string]any `json:"data,omitempty"`
}

// AutopilotGraphEdge connects two nodes in a compiled hanzo.flow/v1 graph.
type AutopilotGraphEdge struct {
	ID        string `json:"id,omitempty"`
	Source    string `json:"source"`
	Target    string `json:"target"`
	Branch    string `json:"branch,omitempty"`
	Condition string `json:"condition,omitempty"`
}

// AutopilotFlowGraph is the canonical /v1/flows (hanzo.flow/v1) DAG representation
// compiled from an autopilot rule or flow.
type AutopilotFlowGraph struct {
	Schema string               `json:"schema"`
	Name   string               `json:"name,omitempty"`
	Nodes  []AutopilotGraphNode `json:"nodes"`
	Edges  []AutopilotGraphEdge `json:"edges"`
}

// AutopilotStepSummary describes one resolved action step in a compiled rule.
type AutopilotStepSummary struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Action   string `json:"action"`
	Tool     string `json:"tool"`
}

// AutopilotCompileOut is the result of compiling an IFTTT rule onto durable
// /v1/tasks execution and a canonical /v1/flows (hanzo.flow/v1) graph.
type AutopilotCompileOut struct {
	Name     string                 `json:"name"`
	Trigger  *FlowTrigger           `json:"trigger"`
	Graph    AutopilotFlowGraph     `json:"graph"`
	Schedule string                 `json:"schedule,omitempty"`
	EventKey string                 `json:"eventKey,omitempty"`
	Steps    []AutopilotStepSummary `json:"steps"`
}

// AutopilotRule is a stored IFTTT autopilot rule backed by the shared flows store.
type AutopilotRule struct {
	ID       string              `json:"id"`
	Org      string              `json:"org"`
	Name     string              `json:"name"`
	Status   FlowStatus          `json:"status"`
	If       AutopilotTrigger    `json:"if"`
	Filter   *AutopilotCondition `json:"filter,omitempty"`
	Then     []AutopilotAction   `json:"then"`
	Graph    AutopilotFlowGraph  `json:"graph"`
	Schedule string              `json:"schedule,omitempty"`
	EventKey string              `json:"eventKey,omitempty"`
	Created  int64               `json:"created"`
	Updated  int64               `json:"updated"`
}

// AutopilotRuleList is a page of the caller's IFTTT autopilot rules.
type AutopilotRuleList struct {
	Data []AutopilotRule `json:"data"`
}

// AutopilotRuleRef addresses one autopilot rule by path ID.
type AutopilotRuleRef struct {
	// ID is the rule (flow) ID from the path.
	ID string `json:"id"`
}

// AutopilotRulePatchIn updates mutable fields on an existing IFTTT autopilot rule.
// Omitted fields are preserved from the current rule definition.
type AutopilotRulePatchIn struct {
	// ID is the rule (flow) ID from the path.
	ID string `json:"id"`
	// Name optionally replaces the rule's display name.
	Name *string `json:"name,omitempty"`
	// If optionally replaces the rule's trigger definition.
	If *AutopilotTrigger `json:"if,omitempty"`
	// Filter optionally replaces the rule's pre-action filter.
	Filter *AutopilotCondition `json:"filter,omitempty"`
	// ClearFilter removes the existing filter when true.
	ClearFilter bool `json:"clearFilter,omitempty"`
	// Then optionally replaces the ordered list of provider actions.
	Then []AutopilotAction `json:"then,omitempty"`
	// Enabled optionally arms or disarms the rule's event subscription or durable schedule.
	Enabled *bool `json:"enabled,omitempty"`
	// FolderID optionally updates the rule's folder grouping.
	FolderID *string `json:"folderId,omitempty"`
	// ExternalID optionally updates the caller's external rule identifier.
	ExternalID *string `json:"externalId,omitempty"`
}

// CompileAutopilotRule validates and compiles an IFTTT rule into a canonical
// /v1/flows (hanzo.flow/v1) DAG and durable /v1/tasks trigger tree without
// mutating state.
//
// Example: {"name": "Deploy Alert", "if": {"kind": "event", "provider": "github", "event": "push"}, "then": [{"provider": "slack", "action": "send_message", "input": {"channel": "#ops", "text": "Push to {{trigger.repo}}"}}]}
func (o ops) compileAutopilotRule(ctx context.Context, in *AutopilotRuleIn) (*AutopilotCompileOut, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	out, err := compileAutopilot(*in)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CompileFlowGraph compiles an existing flow into its canonical /v1/flows
// (hanzo.flow/v1) DAG graph and resolved provider step list.
//
// Example: {"id": "flow_1"}
func (o ops) compileFlowGraph(ctx context.Context, in *flowRef) (*AutopilotCompileOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	f, err := held(o.s, ctx, org, text.Trim(in.ID, maxField))
	if err != nil {
		return nil, err
	}
	v, err := runVersion(o.s, ctx, org, f)
	if err != nil {
		return nil, mapStoreErr(err, "flow has no runnable version")
	}
	out := compileVersionToFlowGraph(&v)
	return &out, nil
}

// CreateAutopilotRule compiles an IFTTT rule, persists it on the shared durable
// flows store, and optionally arms its event subscription or durable /v1/tasks
// schedule immediately (zero polling loops).
//
// Example: {"name": "Deploy Alert", "if": {"kind": "event", "provider": "github", "event": "push"}, "then": [{"provider": "slack", "action": "send_message", "input": {"channel": "#ops", "text": "Push to {{trigger.repo}}"}}], "enabled": true}
func (o ops) createAutopilotRule(ctx context.Context, in *AutopilotRuleIn) (*AutopilotRule, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	who, err := person(ctx)
	if err != nil {
		return nil, err
	}
	compiled, err := compileAutopilot(*in)
	if err != nil {
		return nil, err
	}
	if err := validateTrigger(compiled.Trigger); err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%v", err)
	}

	now := time.Now().UnixMilli()
	flowID, verID := mint.ID("flow"), mint.ID("ver")
	f := Flow{
		ID:         flowID,
		Org:        org,
		ExternalID: text.Trim(in.ExternalID, maxField),
		FolderID:   text.Trim(in.FolderID, maxField),
		Status:     FlowDisabled,
		Created:    now,
		Updated:    now,
	}
	if in.Enabled {
		f.Status = FlowEnabled
	}
	if _, err := o.s.State.store.CreateFlow(ctx, f); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "create rule: %v", err)
	}
	if err := o.s.State.store.SetFlowOwner(ctx, org, f.ID, who); err != nil {
		_, _ = o.s.State.store.DeleteFlow(context.WithoutCancel(ctx), org, f.ID)
		return nil, zip.Errorf(http.StatusInternalServerError, "create rule: %v", err)
	}
	v := FlowVersion{
		ID:            verID,
		Org:           org,
		FlowID:        flowID,
		DisplayName:   compiled.Name,
		Trigger:       compiled.Trigger,
		Valid:         true,
		State:         VersionDraft,
		SchemaVersion: LatestFlowSchemaVersion,
		Created:       now,
		Updated:       now,
	}
	saved, err := o.s.State.store.CreateVersion(ctx, v)
	if err != nil {
		_, _ = o.s.State.store.DeleteFlow(context.WithoutCancel(ctx), org, f.ID)
		return nil, mapStoreErr(err, "rule not found")
	}
	if in.Enabled {
		if err := armTrigger(o.s, ctx, org, f, saved, nil, true); err != nil {
			_, _ = o.s.State.store.DeleteFlow(context.WithoutCancel(ctx), org, f.ID)
			return nil, err
		}
	}
	auditHTTP(o.s, ctx, org, "autopilot.rule.create", f.ID, "ok", http.StatusCreated)
	rule := presentAutopilotRule(f, saved)
	return &rule, nil
}

// ListAutopilotRules returns the caller's IFTTT autopilot rules, newest first.
func (o ops) listAutopilotRules(ctx context.Context, in *listQuery) (*AutopilotRuleList, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	sub, _ := principal.SubjectFrom(ctx)
	rows, err := o.s.State.store.ListFlows(ctx, org, strings.TrimSpace(sub), boundLimit(in.Limit))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list rules: %v", err)
	}
	out := &AutopilotRuleList{Data: make([]AutopilotRule, 0, len(rows))}
	for _, f := range rows {
		v, err := runVersion(o.s, ctx, org, f)
		if err != nil || isAutomation(&v) {
			continue
		}
		out.Data = append(out.Data, presentAutopilotRule(f, v))
	}
	return out, nil
}

// GetAutopilotRule returns one IFTTT autopilot rule and its compiled /v1/flows graph.
//
// Example: {"id": "flow_1"}
func (o ops) getAutopilotRule(ctx context.Context, in *AutopilotRuleRef) (*AutopilotRule, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	f, err := held(o.s, ctx, org, text.Trim(in.ID, maxField))
	if err != nil {
		return nil, err
	}
	v, err := runVersion(o.s, ctx, org, f)
	if err != nil {
		return nil, mapStoreErr(err, "rule has no version")
	}
	rule := presentAutopilotRule(f, v)
	return &rule, nil
}

// UpdateAutopilotRule updates mutable fields on an existing IFTTT autopilot rule,
// compiles a new FlowVersion, and atomically re-arms or disarms its event
// subscription or durable /v1/tasks schedule (zero polling loops).
//
// Example: {"id": "flow_1", "name": "Deploy Alert v2", "enabled": false}
func (o ops) updateAutopilotRule(ctx context.Context, in *AutopilotRulePatchIn) (*AutopilotRule, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	f, err := held(o.s, ctx, org, text.Trim(in.ID, maxField))
	if err != nil {
		return nil, err
	}
	if err := o.plain(ctx, org, f.ID); err != nil {
		return nil, err
	}
	prevVer, err := runVersion(o.s, ctx, org, f)
	if err != nil {
		return nil, mapStoreErr(err, "rule has no version")
	}
	cur := presentAutopilotRule(f, prevVer)
	merged := AutopilotRuleIn{
		Name:    cur.Name,
		If:      cur.If,
		Filter:  cur.Filter,
		Then:    cur.Then,
		Enabled: f.Status == FlowEnabled,
	}
	if in.Name != nil {
		merged.Name = *in.Name
	}
	if in.If != nil {
		merged.If = *in.If
	}
	if in.ClearFilter {
		merged.Filter = nil
	} else if in.Filter != nil {
		merged.Filter = in.Filter
	}
	if len(in.Then) > 0 {
		merged.Then = in.Then
	}
	if in.Enabled != nil {
		merged.Enabled = *in.Enabled
	}
	compiled, err := compileAutopilot(merged)
	if err != nil {
		return nil, err
	}
	if err := validateTrigger(compiled.Trigger); err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%v", err)
	}

	if f.Status == FlowEnabled {
		if err := armTrigger(o.s, ctx, org, f, prevVer, nil, false); err != nil {
			return nil, err
		}
	}

	now := time.Now().UnixMilli()
	if in.FolderID != nil {
		f.FolderID = text.Trim(*in.FolderID, maxField)
	}
	if in.ExternalID != nil {
		f.ExternalID = text.Trim(*in.ExternalID, maxField)
	}
	if merged.Enabled {
		f.Status = FlowEnabled
	} else {
		f.Status = FlowDisabled
	}
	f.PublishedVersionID = ""
	f.Updated = now

	savedVer, err := o.s.State.store.CreateVersion(ctx, FlowVersion{
		ID:            mint.ID("ver"),
		Org:           org,
		FlowID:        f.ID,
		DisplayName:   compiled.Name,
		Trigger:       compiled.Trigger,
		Valid:         true,
		State:         VersionDraft,
		SchemaVersion: LatestFlowSchemaVersion,
		Created:       now,
		Updated:       now,
	})
	if err != nil {
		return nil, mapStoreErr(err, "rule not found")
	}
	updatedFlow, err := o.s.State.store.UpdatePlainFlow(ctx, f)
	if errors.Is(err, errIsAutomation) {
		return nil, errAutomation(f.ID)
	}
	if err != nil {
		return nil, mapStoreErr(err, "rule not found")
	}
	if merged.Enabled {
		if err := armTrigger(o.s, ctx, org, updatedFlow, savedVer, nil, true); err != nil {
			updatedFlow.Status = FlowDisabled
			_, _ = o.s.State.store.UpdatePlainFlow(context.WithoutCancel(ctx), updatedFlow)
			return nil, err
		}
	}
	auditHTTP(o.s, ctx, org, "autopilot.rule.update", updatedFlow.ID, "ok", http.StatusOK)
	rule := presentAutopilotRule(updatedFlow, savedVer)
	return &rule, nil
}

// DeleteAutopilotRule deletes one IFTTT rule, disarming its event subscription
// and any durable /v1/tasks schedule.
//
// Example: {"id": "flow_1"}
func (o ops) deleteAutopilotRule(ctx context.Context, in *AutopilotRuleRef) (*cloud.Unit, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	f, err := held(o.s, ctx, org, text.Trim(in.ID, maxField))
	if err != nil {
		return nil, err
	}
	return nil, o.drop(ctx, org, f)
}

// RunAutopilotRule starts one durable /v1/tasks execution of an IFTTT autopilot rule
// immediately on demand and returns the created FlowRun.
//
// Example: {"id": "flow_1"}
func (o ops) runAutopilotRule(ctx context.Context, in *AutopilotRuleRef) (*FlowRun, error) {
	return o.runFlow(ctx, &flowRef{ID: in.ID})
}

// compileAutopilot validates an IFTTT rule and compiles it into both the durable
// FlowTrigger tree and the canonical /v1/flows (hanzo.flow/v1) DAG graph.
func compileAutopilot(in AutopilotRuleIn) (AutopilotCompileOut, error) {
	name := text.Trim(in.Name, maxField)
	if name == "" {
		return AutopilotCompileOut{}, zip.Errorf(http.StatusUnprocessableEntity, "rule name is required")
	}
	if len(in.Then) == 0 {
		return AutopilotCompileOut{}, zip.Errorf(http.StatusUnprocessableEntity, "rule requires at least one action in then")
	}
	if len(in.Then)+1 > maxSteps {
		return AutopilotCompileOut{}, zip.Errorf(http.StatusUnprocessableEntity, "rule exceeds the %d-step limit", maxSteps)
	}

	trig, schedExpr, eventKey, err := compileAutopilotTrigger(in.If)
	if err != nil {
		return AutopilotCompileOut{}, err
	}

	var head *FlowAction
	var tail *FlowAction
	appendAction := func(a *FlowAction) {
		if head == nil {
			head = a
			tail = a
			return
		}
		tail.NextAction = a
		tail = a
	}

	usedNames := map[string]bool{"trigger": true}
	if in.Filter != nil {
		field := strings.TrimSpace(in.Filter.Field)
		if field == "" {
			return AutopilotCompileOut{}, zip.Errorf(http.StatusUnprocessableEntity, "filter.field is required")
		}
		op := strings.ToLower(strings.TrimSpace(in.Filter.Op))
		if op == "" {
			op = "eq"
		}
		switch op {
		case "eq", "neq", "contains", "gt", "lt", "exists":
		default:
			return AutopilotCompileOut{}, zip.Errorf(http.StatusUnprocessableEntity, "filter.op %q must be eq, neq, contains, gt, lt, or exists", op)
		}
		usedNames["filter"] = true
		appendAction(&FlowAction{
			Name:        "filter",
			Type:        ActionTypeProvider,
			DisplayName: "Filter",
			Valid:       true,
			Settings: StepSettings{
				ProviderName: coreProvider,
				ActionName:   "conditional",
				Input: map[string]any{
					"field":       field,
					"op":          op,
					"value":       in.Filter.Value,
					"haltOnFalse": true,
				},
			},
		})
	}

	for i, act := range in.Then {
		prov := strings.TrimSpace(act.Provider)
		action := strings.TrimSpace(act.Action)
		if !autopilotIdentRE.MatchString(prov) || !autopilotIdentRE.MatchString(action) {
			return AutopilotCompileOut{}, zip.Errorf(http.StatusUnprocessableEntity, "then[%d]: valid provider and action names are required", i)
		}
		stepName := strings.TrimSpace(act.Name)
		if stepName == "" {
			stepName = fmt.Sprintf("step_%d", i+1)
		}
		if !autopilotIdentRE.MatchString(stepName) {
			return AutopilotCompileOut{}, zip.Errorf(http.StatusUnprocessableEntity, "then[%d]: invalid step name %q", i, stepName)
		}
		if usedNames[stepName] {
			return AutopilotCompileOut{}, zip.Errorf(http.StatusUnprocessableEntity, "duplicate step name %q", stepName)
		}
		usedNames[stepName] = true
		input := act.Input
		if input == nil {
			input = map[string]any{}
		}
		appendAction(&FlowAction{
			Name:        stepName,
			Type:        ActionTypeProvider,
			DisplayName: prov + "." + action,
			Valid:       true,
			Settings: StepSettings{
				ProviderName: prov,
				ActionName:   action,
				Input:        input,
			},
		})
	}
	trig.NextAction = head

	v := FlowVersion{DisplayName: name, Trigger: trig}
	out := compileVersionToFlowGraph(&v)
	out.Schedule = schedExpr
	out.EventKey = eventKey
	return out, nil
}

func compileAutopilotTrigger(t AutopilotTrigger) (trig *FlowTrigger, schedExpr, eventKey string, err error) {
	kind := strings.ToLower(strings.TrimSpace(t.Kind))
	switch kind {
	case "event", "webhook":
		prov := strings.TrimSpace(t.Provider)
		ev := strings.TrimSpace(t.Event)
		if !autopilotIdentRE.MatchString(prov) || !autopilotIdentRE.MatchString(ev) {
			return nil, "", "", zip.Errorf(http.StatusUnprocessableEntity, "event trigger requires valid provider and event names")
		}
		return &FlowTrigger{
			Name:        "trigger",
			Type:        TriggerTypeProvider,
			DisplayName: prov + "." + ev,
			Valid:       true,
			Strategy:    provider.StrategyWebhook,
			Settings: StepSettings{
				ProviderName: prov,
				TriggerName:  ev,
				Input:        map[string]any{},
			},
		}, "", prov + "/" + ev, nil

	case "schedule", "cron":
		var expr string
		if t.Schedule != nil {
			norm, nerr := normalize(*t.Schedule)
			if nerr != nil {
				return nil, "", "", zip.Errorf(http.StatusUnprocessableEntity, "%v", nerr)
			}
			expr = compile(norm)
			if expr == "" {
				return nil, "", "", zip.Errorf(http.StatusUnprocessableEntity, "schedule trigger requires a non-manual schedule")
			}
		} else {
			rawCron := strings.TrimSpace(t.Cron)
			if rawCron == "" {
				return nil, "", "", zip.Errorf(http.StatusUnprocessableEntity, "schedule trigger requires schedule or cron")
			}
			if !strings.HasPrefix(rawCron, "CRON_TZ=") {
				norm, nerr := normalize(Schedule{Kind: KindCron, Cron: rawCron, TZ: t.TZ})
				if nerr != nil {
					return nil, "", "", zip.Errorf(http.StatusUnprocessableEntity, "%v", nerr)
				}
				expr = compile(norm)
			} else {
				if cerr := checkCron(rawCron); cerr != nil {
					return nil, "", "", zip.Errorf(http.StatusUnprocessableEntity, "%v", cerr)
				}
				expr = strings.Join(strings.Fields(rawCron), " ")
			}
		}
		return &FlowTrigger{
			Name:        "trigger",
			Type:        TriggerTypeProvider,
			DisplayName: "Schedule",
			Valid:       true,
			Strategy:    strategySchedule,
			Settings: StepSettings{
				ProviderName: coreProvider,
				TriggerName:  "schedule",
				Input:        map[string]any{"cron": expr},
			},
		}, expr, "", nil

	case "manual", "":
		return &FlowTrigger{
			Name:        "trigger",
			Type:        TriggerTypeProvider,
			DisplayName: "Manual",
			Valid:       true,
			Strategy:    provider.StrategyManual,
			Settings: StepSettings{
				ProviderName: coreProvider,
				TriggerName:  "manual",
				Input:        map[string]any{},
			},
		}, "", "", nil

	default:
		return nil, "", "", zip.Errorf(http.StatusUnprocessableEntity, "trigger kind %q must be event, webhook, schedule, or manual", t.Kind)
	}
}

// compileVersionToFlowGraph compiles any FlowVersion into a canonical /v1/flows
// (hanzo.flow/v1) DAG graph plus its resolved provider step summary.
func compileVersionToFlowGraph(v *FlowVersion) AutopilotCompileOut {
	name := ""
	if v != nil {
		name = v.DisplayName
	}
	graph := AutopilotFlowGraph{
		Schema: autopilotFlowSchema,
		Name:   name,
		Nodes:  make([]AutopilotGraphNode, 0, 8),
		Edges:  make([]AutopilotGraphEdge, 0, 8),
	}
	out := AutopilotCompileOut{
		Name:  name,
		Graph: graph,
		Steps: make([]AutopilotStepSummary, 0, 8),
	}
	if v == nil || v.Trigger == nil {
		return out
	}
	out.Trigger = v.Trigger

	trigData := map[string]any{
		"provider": v.Trigger.Settings.ProviderName,
	}
	if cron, ok := scheduleCron(*v, nil); ok {
		out.Schedule = cron
		trigData["triggerType"] = "schedule"
		trigData["cron"] = cron
		trigData["schedule"] = cron
	} else if prov, ev, ok := webhookKey(*v, nil); ok {
		out.EventKey = prov + "/" + ev
		trigData["triggerType"] = "webhook"
		trigData["source"] = prov
		trigData["event"] = ev
	} else {
		trigData["triggerType"] = "manual"
	}

	trigID := strings.TrimSpace(v.Trigger.Name)
	if trigID == "" {
		trigID = "trigger"
	}
	out.Graph.Nodes = append(out.Graph.Nodes, AutopilotGraphNode{
		ID:   trigID,
		Kind: "trigger",
		Data: trigData,
	})

	prevID := trigID
	prevCond := false
	steps := flattenSteps(v)
	for i, step := range steps {
		nodeID := strings.TrimSpace(step.Name)
		if nodeID == "" {
			nodeID = fmt.Sprintf("step_%d", i+1)
		}
		node := stepToFlowNode(nodeID, step)
		out.Graph.Nodes = append(out.Graph.Nodes, node)

		edge := AutopilotGraphEdge{
			ID:     fmt.Sprintf("e_%d", i+1),
			Source: prevID,
			Target: nodeID,
		}
		if prevCond {
			edge.Branch = "true"
		}
		out.Graph.Edges = append(out.Graph.Edges, edge)

		out.Steps = append(out.Steps, AutopilotStepSummary{
			Name:     nodeID,
			Provider: step.ProviderName,
			Action:   step.ActionName,
			Tool:     step.ProviderName + "_" + step.ActionName,
		})
		prevID = nodeID
		prevCond = node.Kind == "condition"
	}
	return out
}

// stepToFlowNode maps one FlowStep onto the canonical /v1/flows (hanzo.flow/v1)
// node shape executed by apps/workflow/flow/dag.go.
func stepToFlowNode(id string, step FlowStep) AutopilotGraphNode {
	input := step.Input
	if input == nil {
		input = map[string]any{}
	}
	if step.ProviderName == coreProvider {
		switch step.ActionName {
		case "http_request":
			data := cloneMap(input)
			data["provider"] = coreProvider
			data["action"] = "http_request"
			return AutopilotGraphNode{ID: id, Kind: "http", Data: data}
		case "delay":
			data := cloneMap(input)
			data["provider"] = coreProvider
			data["action"] = "delay"
			return AutopilotGraphNode{ID: id, Kind: "wait", Data: data}
		case "code":
			return AutopilotGraphNode{
				ID:   id,
				Kind: "transform",
				Data: map[string]any{"provider": coreProvider, "action": "code", "input": cloneMap(input)},
			}
		case "conditional":
			data := cloneMap(input)
			data["provider"] = coreProvider
			data["action"] = "conditional"
			return AutopilotGraphNode{ID: id, Kind: "condition", Data: data}
		case "wait_for_approval":
			data := cloneMap(input)
			data["provider"] = coreProvider
			data["action"] = "wait_for_approval"
			return AutopilotGraphNode{ID: id, Kind: "decision", Data: data}
		case agentAction:
			data := cloneMap(input)
			data["provider"] = coreProvider
			data["action"] = agentAction
			return AutopilotGraphNode{ID: id, Kind: "agent", Data: data}
		}
	}
	// Every external provider action compiles to a canonical tool node targeting
	// the unified provider/tool plane (<provider>_<action>).
	return AutopilotGraphNode{
		ID:   id,
		Kind: "tool",
		Data: map[string]any{
			"tool":      step.ProviderName + "_" + step.ActionName,
			"provider":  step.ProviderName,
			"action":    step.ActionName,
			"arguments": cloneMap(input),
		},
	}
}

func presentAutopilotRule(f Flow, v FlowVersion) AutopilotRule {
	compiled := compileVersionToFlowGraph(&v)
	rule := AutopilotRule{
		ID:       f.ID,
		Org:      f.Org,
		Name:     v.DisplayName,
		Status:   status(f, &v),
		Graph:    compiled.Graph,
		Schedule: compiled.Schedule,
		EventKey: compiled.EventKey,
		Then:     []AutopilotAction{},
		Created:  f.Created,
		Updated:  f.Updated,
	}
	if v.Trigger != nil {
		if cron, ok := scheduleCron(v, nil); ok {
			rule.If = AutopilotTrigger{Kind: "schedule", Cron: cron}
		} else if prov, ev, ok := webhookKey(v, nil); ok {
			rule.If = AutopilotTrigger{Kind: "event", Provider: prov, Event: ev}
		} else {
			rule.If = AutopilotTrigger{Kind: "manual"}
		}
		for a := v.Trigger.NextAction; a != nil; a = a.NextAction {
			if a.Skip {
				continue
			}
			prov, act := stepProviderAction(a)
			if prov == "" {
				continue
			}
			if prov == coreProvider && act == "conditional" && a.Name == "filter" && rule.Filter == nil {
				rule.Filter = &AutopilotCondition{
					Field: strInput(a.Settings.Input, "field"),
					Op:    strInput(a.Settings.Input, "op"),
					Value: a.Settings.Input["value"],
				}
				continue
			}
			rule.Then = append(rule.Then, AutopilotAction{
				Name:     a.Name,
				Provider: prov,
				Action:   act,
				Input:    cloneMap(a.Settings.Input),
			})
		}
	}
	return rule
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
