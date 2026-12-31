package auto

// inbox_http.go — Typed /v1/autopilot/home and /v1/autopilot/inbox operations.
//
// Every route here is a TYPED zip op so a single registration projects into
// REST, OpenAPI (/v1/openapi.json), MCP tools, CLI commands, and generated
// SDKs. All routes live under /v1/autopilot (auto's existing manifest prefix) and
// persist decisions into automations_approvals with zero parallel approval
// store.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// dispatchFlight deduplicates concurrent in-process Approve requests for the
// same (org, cardID) so concurrent clicks wait for the single winning build
// dispatch and receive the identical Factory build receipt.
type dispatchFlight struct {
	done chan struct{}
}

type flightGroup struct {
	mu sync.Mutex
	m  map[string]*dispatchFlight
}

func newFlightGroup() *flightGroup {
	return &flightGroup{m: make(map[string]*dispatchFlight)}
}

// acquire returns (flight, true) for the single leader that should run the
// claim+dispatch, or (existing, false) for concurrent callers that should wait
// on existing.done and read the persisted resolution.
func (g *flightGroup) acquire(key string) (*dispatchFlight, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f, ok := g.m[key]; ok {
		return f, false
	}
	f := &dispatchFlight{done: make(chan struct{})}
	g.m[key] = f
	return f, true
}

func (g *flightGroup) release(key string, f *dispatchFlight) {
	g.mu.Lock()
	if g.m[key] == f {
		delete(g.m, key)
	}
	g.mu.Unlock()
	close(f.done)
}

// ── Request / Response types ──────────────────────────────────────────────────

// HomeQuery filters the Home Pulse summary.
type HomeQuery struct {
	// Org optionally narrows the summary to one organization in the caller's authorized org set.
	Org string `json:"org,omitempty"`
	// Workspace optionally narrows Inbox cards and task continuations to one workspace/project.
	Workspace string `json:"workspace,omitempty"`
	// Limit caps the number of prioritized Inbox cards returned (default 50, max 200).
	Limit int `json:"limit,omitempty"`
}

// InboxQuery filters the unified Inbox attention stream.
type InboxQuery struct {
	// Org optionally narrows cards to one organization in the caller's authorized org set.
	Org string `json:"org,omitempty"`
	// Type filters by card kind: decision, todo, or read.
	Type string `json:"type,omitempty"`
	// Status filters by attention state: needs_you, held, or answered.
	Status string `json:"status,omitempty"`
	// Workspace filters by workspace or project scope.
	Workspace string `json:"workspace,omitempty"`
	// Agent filters by originating agent name.
	Agent string `json:"agent,omitempty"`
	// SessionID filters by originating agent session id.
	SessionID string `json:"sessionId,omitempty"`
	// TaskID filters by task id.
	TaskID string `json:"taskId,omitempty"`
	// WorkflowRunID filters by durable workflow run id.
	WorkflowRunID string `json:"workflowRunId,omitempty"`
	// Limit caps the number of cards returned (default 100, max 500).
	Limit int `json:"limit,omitempty"`
}

// InboxList is a prioritized list of Inbox attention cards.
type InboxList struct {
	// Data holds the matching cards, ordered by priority and recency. Empty is an empty array, never null.
	Data []InboxCard `json:"data"`
	// Orgs lists the authorized organizations queried.
	Orgs []string `json:"orgs"`
}

// CreateInboxCardIn creates a decision, todo, or read card in Inbox.
// Creating a decision card atomically writes an authoritative approval record
// in automations_approvals and durably pauses the referenced task with its
// continuation payload.
type CreateInboxCardIn struct {
	// Type is required: decision, todo, or read.
	Type string `json:"type"`
	// Title is the concise headline shown in Home and Inbox. Required.
	Title string `json:"title"`
	// Summary explains the context, evidence, or requested action.
	Summary string `json:"summary,omitempty"`
	// Agent names the originating agent (e.g. "hanzo-dev") or human provenance.
	Agent string `json:"agent,omitempty"`
	// Workspace optionally binds the card to a project or workspace inside the caller's org.
	Workspace string `json:"workspace,omitempty"`
	// SessionID links the card to an agent session.
	SessionID string `json:"sessionId,omitempty"`
	// TaskID links the card to a task (required for decision cards).
	TaskID string `json:"taskId,omitempty"`
	// WorkflowRunID links the card to a durable workflow run.
	WorkflowRunID string `json:"workflowRunId,omitempty"`
	// Evidence attaches structured proof artifacts (test reports, diffs, commits, links).
	Evidence []EvidenceItem `json:"evidence,omitempty"`
	// RecommendedAction describes the recommended human action.
	RecommendedAction string `json:"recommendedAction,omitempty"`
	// Why explains the rationale, risk, or limitations behind the request.
	Why string `json:"why,omitempty"`
	// Scope is the exact authorized action for a decision card (e.g. "factory.build.sandbox"). Never wildcard or prod deploy.
	Scope string `json:"scope,omitempty"`
	// Approver optionally restricts a decision card to one specific org admin user id.
	Approver string `json:"approver,omitempty"`
	// TTLSeconds bounds how long a decision card remains open before expiring (default 86400, max 604800).
	TTLSeconds int64 `json:"ttlSeconds,omitempty"`
	// Continuation holds the durable task continuation payload paused until approval (required for decision cards).
	Continuation *ContinuationPayload `json:"continuation,omitempty"`
}

// InboxCardRef addresses one Inbox card by ID.
type InboxCardRef struct {
	// ID is the card identifier from the URL path.
	ID string `json:"id"`
}

// TaskContinuationRef addresses one task's durable pause/resume continuation.
type TaskContinuationRef struct {
	// TaskID is the task identifier from the URL path.
	TaskID string `json:"taskId"`
}

// DecideInboxCardIn carries the human approver's scope verification and optional
// note when approving or denying a decision card.
type DecideInboxCardIn struct {
	// ID is the decision card identifier from the URL path.
	ID string `json:"id"`
	// Scope optionally confirms the exact action being approved; any mismatch with the card's scope is refused 403.
	Scope string `json:"scope,omitempty"`
	// ParamsDigest optionally confirms the SHA-256 digest of the bound continuation payload; any mismatch is refused 409.
	ParamsDigest string `json:"paramsDigest,omitempty"`
	// Note records an optional human rationale stored on the authoritative approval record.
	Note string `json:"note,omitempty"`
}

// DecisionOutcome reports the atomic, idempotent resolution of a decision card.
type DecisionOutcome struct {
	// Card is the updated decision card with its resolution and Factory build receipt (when approved).
	Card InboxCard `json:"card"`
	// ApprovalID is the authoritative automations_approvals record identifier.
	ApprovalID string `json:"approvalId"`
	// Decision is the recorded outcome: approved or denied.
	Decision string `json:"decision"`
	// TaskStatus is the resulting durable task state: completed, held, or failed.
	TaskStatus string `json:"taskStatus"`
	// Idempotent is true when this request replayed an already-committed decision without re-triggering execution.
	Idempotent bool `json:"idempotent"`
	// Resumed is true when the paused task was resumed by this approval.
	Resumed bool `json:"resumed"`
	// BuildReceipt holds the Factory build receipt when approved and dispatched.
	BuildReceipt *FactoryBuildReceipt `json:"buildReceipt,omitempty"`
	// ReceiptCard holds the read card posted back into Inbox with the Factory build receipt.
	ReceiptCard *InboxCard `json:"receiptCard,omitempty"`
}

// AckInboxCardIn marks a read card read or completes a todo card.
type AckInboxCardIn struct {
	// ID is the card identifier from the URL path.
	ID string `json:"id"`
	// Complete marks a todo card as answered/completed when true.
	Complete bool `json:"complete,omitempty"`
}

// ConsumeInboxApprovalIn atomically verifies and consumes an approved HIP-1452
// approval record in automations_approvals (approved -> consumed) for a single
// downstream side-effect execution.
type ConsumeInboxApprovalIn struct {
	// ID is the decision card ID (card_...) or authoritative approval ID (appr_...) from the URL path.
	ID string `json:"id"`
	// OrgID optionally asserts the expected tenant organization; any mismatch with the caller's acting org is refused 403.
	OrgID string `json:"orgId,omitempty"`
	// Scope is the required exact action scope being executed; any mismatch with the approval's bound operation is refused 403.
	Scope string `json:"scope"`
	// ParamsDigest is the required SHA-256 hex digest of the canonical payload bound to this approval; any mismatch is refused 409.
	ParamsDigest string `json:"paramsDigest"`
	// PolicyVersion optionally asserts the bound policy revision; any mismatch is refused 409.
	PolicyVersion int64 `json:"policyVersion,omitempty"`
}

// InboxApprovalConsumeReceipt is the authoritative single-use consumption
// receipt emitted when automations_approvals transitions approved -> consumed.
type InboxApprovalConsumeReceipt struct {
	// ApprovalID is the authoritative automations_approvals row identifier.
	ApprovalID string `json:"approvalId"`
	// CardID is the linked Inbox decision card identifier when card-backed.
	CardID string `json:"cardId,omitempty"`
	// Org is the validated tenant organization owning this approval.
	Org string `json:"org"`
	// Scope is the exact authorized action scope verified at consumption.
	Scope string `json:"scope"`
	// Status is always "consumed" on a successful single-use claim.
	Status string `json:"status"`
	// Requester is the server-derived identity that requested the approval.
	Requester string `json:"requester,omitempty"`
	// DecidedBy is the signed human org-admin identity that approved the request.
	DecidedBy string `json:"decidedBy"`
	// DecidedAt is when the human decision was recorded, RFC 3339 UTC.
	DecidedAt string `json:"decidedAt"`
	// ConsumedBy is the authenticated executor identity that consumed the approval.
	ConsumedBy string `json:"consumedBy,omitempty"`
	// ConsumedAt is when the single-use consumption committed, RFC 3339 UTC.
	ConsumedAt string `json:"consumedAt"`
	// ParamsDigest is the verified SHA-256 hex digest of the bound canonical payload.
	ParamsDigest string `json:"paramsDigest"`
	// PolicyVersion is the verified policy revision active for this approval.
	PolicyVersion int64 `json:"policyVersion"`
	// ReceiptHash is the deterministic SHA-256 hex digest of this authoritative consumption receipt.
	ReceiptHash string `json:"receiptHash"`
	// ReceiptSignature is the HMAC-SHA256 hex signature over ReceiptHash when a deployment signing key is configured.
	ReceiptSignature string `json:"receiptSignature,omitempty"`
}

// ── Auth & Scope Helpers ──────────────────────────────────────────────────────

// authorizedOrgs resolves the caller's authorized organization list for read
// surfaces (Home and Inbox). Fails closed when no validated principal exists or
// when filterOrg is outside the caller's authorized set.
func authorizedOrgs(ctx context.Context, filterOrg string) ([]string, error) {
	acting, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	orgs := []string{acting}
	for _, o := range principal.OrgsFrom(ctx) {
		if o != "" && !slices.Contains(orgs, o) {
			orgs = append(orgs, o)
		}
	}
	if want := strings.TrimSpace(filterOrg); want != "" {
		if !slices.Contains(orgs, want) {
			return nil, zip.ErrForbidden(fmt.Sprintf("organization %q is not in caller's authorized orgs", want))
		}
		return []string{want}, nil
	}
	return orgs, nil
}

// resolveWorkspace narrows workspace against a server-validated non-default
// X-Project-Id when present.
func resolveWorkspace(ctx context.Context, requested string) (string, error) {
	req := strings.TrimSpace(requested)
	if proj, bound := principal.ValidatedProjectFrom(ctx); bound {
		if req != "" && req != proj {
			return "", zip.ErrForbidden(fmt.Sprintf("workspace %q is outside caller's bound project %q", req, proj))
		}
		return proj, nil
	}
	return req, nil
}

// inboxDecider enforces HIP-1452 human decision authority:
//   - attested by the identity boundary (principal.Minted),
//   - a signed human person (principal.Signed, not app/agent/key/delegate),
//   - org admin of the card's org (principal.IsOrgAdmin),
//   - never self-approving a human-originated request,
//   - matching any explicit approver restriction on the approval record.
func inboxDecider(ctx context.Context, appr Approval) (string, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return "", zip.ErrForbidden("an approval must be decided by an attested human principal")
	}
	p, attested := principal.Minted(c)
	if !attested {
		return "", zip.ErrForbidden("an approval is decided by a person the identity boundary has vouched for")
	}
	if _, signed := principal.Signed(c); !signed || principal.IsApp(c) || p.Agent != "" || p.Act.Sub != "" || p.Kind != principal.Person {
		return "", zip.ErrForbidden("only a signed human principal may decide an approval")
	}
	sub := strings.TrimSpace(p.User)
	if sub == "" {
		return "", zip.ErrForbidden("approval decider has no user identity")
	}
	if !principal.IsOrgAdmin(c) {
		return "", zip.ErrForbidden("org admin authority required to decide an approval")
	}
	if appr.Actor != "" && !strings.HasPrefix(appr.Actor, "agent:") {
		me := []string{strings.TrimSpace(p.User), strings.TrimSpace(p.Subject), strings.TrimSpace(p.Holder)}
		for _, id := range me {
			if id != "" && strings.EqualFold(appr.Actor, id) {
				return "", zip.ErrForbidden("the requester cannot approve its own request")
			}
		}
	}
	if appr.Approver != "" && appr.Approver != sub {
		return "", zip.ErrForbidden("this approval is for " + appr.Approver + " alone")
	}
	return sub, nil
}

func auditInbox(s *cloud.Service[state], ctx context.Context, org, action, resourceID, result string, status int) {
	if c, ok := cloud.Request(ctx); ok {
		auditEvent(s, c, org, action, resourceID, result, status)
	}
}

// ── Typed Operations ──────────────────────────────────────────────────────────

// HomeSummary returns the continuously synthesized Home Pulse summary: real
// Needs You / Working / Completed counters, prioritized Inbox attention cards,
// and Activity / Briefing / Schedule summaries scoped to the authenticated
// principal's authorized organizations and workspace.
func (o ops) homeSummary(ctx context.Context, in *HomeQuery) (*HomeSummary, error) {
	orgs, err := authorizedOrgs(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	ws, err := resolveWorkspace(ctx, in.Workspace)
	if err != nil {
		return nil, err
	}
	snap, err := o.s.State.store.HomeSnapshot(ctx, orgs, ws, in.Limit)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "home summary unavailable: %v", err)
	}
	return &snap, nil
}

// ListInbox lists prioritized Inbox attention cards (decision, todo, read)
// scoped to the authenticated principal's authorized organizations.
func (o ops) listInbox(ctx context.Context, in *InboxQuery) (*InboxList, error) {
	orgs, err := authorizedOrgs(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	ws, err := resolveWorkspace(ctx, in.Workspace)
	if err != nil {
		return nil, err
	}
	cardType := strings.ToLower(strings.TrimSpace(in.Type))
	if cardType != "" {
		if _, err := validateCardType(cardType); err != nil {
			return nil, err
		}
	}
	status, err := validateCardStatus(in.Status)
	if err != nil {
		return nil, err
	}
	rows, err := o.s.State.store.ListInboxCards(ctx, orgs, inboxFilter{
		Type:          cardType,
		Status:        status,
		Workspace:     ws,
		Agent:         strings.TrimSpace(in.Agent),
		SessionID:     strings.TrimSpace(in.SessionID),
		TaskID:        strings.TrimSpace(in.TaskID),
		WorkflowRunID: strings.TrimSpace(in.WorkflowRunID),
		Limit:         in.Limit,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "inbox list unavailable: %v", err)
	}
	data := make([]InboxCard, 0, len(rows))
	for _, r := range rows {
		data = append(data, r.toView())
	}
	return &InboxList{Data: data, Orgs: orgs}, nil
}

// CreateInboxCard creates a decision, todo, or read card in Inbox. When type is
// decision, it validates exact non-wildcard non-prod scope, writes an
// authoritative approval record in automations_approvals, and durably pauses
// the task with its continuation payload.
func (o ops) createInboxCard(ctx context.Context, in *CreateInboxCardIn) (*InboxCard, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	ws, err := resolveWorkspace(ctx, in.Workspace)
	if err != nil {
		return nil, err
	}
	cardType, err := validateCardType(in.Type)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, zip.ErrBadRequest("title is required")
	}
	if len(title) > maxField {
		return nil, zip.ErrBadRequest(fmt.Sprintf("title exceeds %d bytes", maxField))
	}
	summary := strings.TrimSpace(in.Summary)
	if len(summary) > maxField*4 {
		return nil, zip.ErrBadRequest("summary exceeds maximum length")
	}

	// Determine caller / agent provenance.
	owner, _ := principal.SubjectFrom(ctx)
	owner = strings.TrimSpace(owner)
	agentName := strings.TrimSpace(in.Agent)
	actor := owner
	if c, hasReq := cloud.Request(ctx); hasReq {
		if p, attested := principal.Minted(c); attested {
			if p.Agent != "" {
				if agentName == "" {
					agentName = p.Agent
				}
				actor = "agent:" + agentName
			} else if principal.IsApp(c) {
				if agentName == "" {
					agentName = strings.TrimSpace(p.User)
				}
				actor = "agent:" + agentName
			} else if owner == "" {
				owner = strings.TrimSpace(p.User)
				actor = owner
			}
		}
	}
	if agentName == "" {
		if owner != "" {
			agentName = "human:" + owner
		} else {
			agentName = "system"
		}
	}

	evBytes, err := json.Marshal(in.Evidence)
	if err != nil || string(evBytes) == "null" {
		evBytes = []byte("[]")
	}

	now := time.Now().UnixMilli()
	cardID := mint.ID("card")
	taskID := strings.TrimSpace(in.TaskID)
	runID := strings.TrimSpace(in.WorkflowRunID)
	sessionID := strings.TrimSpace(in.SessionID)

	card := inboxCardRow{
		ID:                cardID,
		Org:               org,
		Workspace:         ws,
		Owner:             owner,
		Type:              cardType,
		Title:             title,
		Summary:           summary,
		Agent:             agentName,
		SessionID:         sessionID,
		TaskID:            taskID,
		WorkflowRunID:     runID,
		EvidenceJSON:      string(evBytes),
		RecommendedAction: strings.TrimSpace(in.RecommendedAction),
		Why:               strings.TrimSpace(in.Why),
		Scope:             strings.TrimSpace(in.Scope),
		Status:            CardStatusNeedsYou,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	var appr *Approval
	var cont *taskContinuationRow

	if cardType == CardTypeDecision {
		scope, err := validateDecisionScope(in.Scope)
		if err != nil {
			auditInbox(o.s, ctx, org, "inbox.decision.refused", cardID, "denied", statusOf(err))
			return nil, err
		}
		if taskID == "" {
			return nil, zip.ErrBadRequest("decision card requires taskId to durably pause the task")
		}
		if err := validateContinuationScope(scope, in.Continuation); err != nil {
			auditInbox(o.s, ctx, org, "inbox.decision.refused", cardID, "denied", statusOf(err))
			return nil, err
		}
		contPayload := *in.Continuation
		contPayload.Action = scope
		if strings.TrimSpace(contPayload.Environment) == "" {
			contPayload.Environment = "sandbox"
		}
		paramsJSON, err := canonicalContinuationJSON(contPayload)
		if err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}

		ttl := defaultApprovalTTL
		if in.TTLSeconds > 0 {
			d := time.Duration(in.TTLSeconds) * time.Second
			if d > maxApprovalTTL {
				d = maxApprovalTTL
			}
			ttl = d
		}

		approvalRunID := runID
		if approvalRunID == "" {
			approvalRunID = taskID
		}
		target := inboxApprovalTarget(taskID, cardID)
		digest := approvalDigest(org, scope, actor, target, paramsJSON)

		appr = &Approval{
			ID:            mint.ID("appr"),
			Org:           org,
			RunID:         approvalRunID,
			Step:          cardID,
			Operation:     scope,
			Actor:         actor,
			Target:        target,
			ParamsDigest:  digest,
			Params:        paramsJSON,
			PolicyVersion: approvalPolicyVersion,
			Approver:      strings.TrimSpace(in.Approver),
			Reason:        clip(card.Why),
			Status:        approvalPending,
			Created:       now,
			ExpiresAt:     now + ttl.Milliseconds(),
		}
		card.Scope = scope
		cont = &taskContinuationRow{
			Org:              org,
			CardID:           cardID,
			TaskID:           taskID,
			Workspace:        ws,
			Owner:            owner,
			SessionID:        sessionID,
			WorkflowRunID:    runID,
			Scope:            scope,
			Status:           TaskStatusPaused,
			ContinuationJSON: paramsJSON,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
	}

	created, err := o.s.State.store.CreateInboxCard(ctx, card, appr, cont)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "create inbox card: %v", err)
	}
	auditInbox(o.s, ctx, org, "inbox.card.created", created.ID, "ok", http.StatusCreated)
	v := created.toView()
	return &v, nil
}

// GetInboxCard reads one Inbox card by ID within the caller's acting organization.
func (o ops) getInboxCard(ctx context.Context, in *InboxCardRef) (*InboxCard, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	row, err := o.s.State.store.GetInboxCard(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mapStoreErr(err, "inbox card not found")
	}
	v := row.toView()
	return &v, nil
}

// GetTaskContinuation reads the durable pause/resume continuation state for a
// task within the caller's acting organization.
func (o ops) getTaskContinuation(ctx context.Context, in *TaskContinuationRef) (*TaskContinuationView, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	row, err := o.s.State.store.GetTaskContinuation(ctx, org, strings.TrimSpace(in.TaskID))
	if err != nil {
		return nil, mapStoreErr(err, "task continuation not found")
	}
	v := row.toView()
	return &v, nil
}

// ApproveInboxCard authorizes a decision card, atomically transitions the
// underlying automations_approvals record, resumes the paused task exactly
// once, dispatches one scoped sandbox Factory build, and posts a read card
// carrying the Factory build receipt back into Inbox. Duplicate and concurrent
// Approve requests are idempotent and return the same resolution without
// re-triggering a second build.
func (o ops) approveInboxCard(ctx context.Context, in *DecideInboxCardIn) (*DecisionOutcome, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	st := o.s.State.store
	cardID := strings.TrimSpace(in.ID)
	card, err := st.GetInboxCard(ctx, org, cardID)
	if err != nil {
		return nil, mapStoreErr(err, "inbox card not found")
	}
	if card.Type != CardTypeDecision || card.ApprovalID == "" {
		return nil, zip.Errorf(http.StatusConflict, "card %q is not an approvable decision", card.ID)
	}
	appr, err := st.Approval(ctx, org, card.ApprovalID)
	if err != nil {
		return nil, zip.Errorf(http.StatusConflict, "approval record not found for decision card %q", card.ID)
	}

	// 1. Verify signed human principal + org admin + no self-approval.
	who, err := inboxDecider(ctx, appr)
	if err != nil {
		auditInbox(o.s, ctx, org, "inbox.decision.approve.refused", card.ID, "denied", statusOf(err))
		return nil, err
	}

	// 2. Enforce exact scope match (NEVER wildcard, NEVER prod deploy, NEVER out-of-scope).
	if reqScope := strings.TrimSpace(in.Scope); reqScope != "" && reqScope != card.Scope {
		auditInbox(o.s, ctx, org, "inbox.decision.scope_mismatch", card.ID, "denied", http.StatusForbidden)
		return nil, zip.ErrForbidden(fmt.Sprintf("scope mismatch: decision authorizes %q, cannot execute %q", card.Scope, reqScope))
	}
	if _, err := validateDecisionScope(card.Scope); err != nil {
		auditInbox(o.s, ctx, org, "inbox.decision.scope_invalid", card.ID, "denied", statusOf(err))
		return nil, err
	}
	if appr.Operation != card.Scope {
		return nil, zip.ErrForbidden(fmt.Sprintf("approval scope %q does not match card scope %q", appr.Operation, card.Scope))
	}

	// 3. Verify digest and policy version integrity.
	if reqDigest := strings.TrimSpace(in.ParamsDigest); reqDigest != "" {
		if subtle.ConstantTimeCompare([]byte(reqDigest), []byte(appr.ParamsDigest)) != 1 {
			return nil, zip.Errorf(http.StatusConflict, "paramsDigest does not match the decision's bound payload")
		}
	}
	expectedDigest := approvalDigest(org, appr.Operation, appr.Actor, appr.Target, appr.Params)
	if subtle.ConstantTimeCompare([]byte(expectedDigest), []byte(appr.ParamsDigest)) != 1 {
		return nil, zip.Errorf(http.StatusConflict, "approval payload integrity check failed")
	}
	if appr.PolicyVersion != approvalPolicyVersion {
		return nil, zip.Errorf(http.StatusConflict, "approval was requested under another policy version")
	}

	// 4. Verify continuation payload scope before attempting any state transition.
	cont, err := st.GetTaskContinuationByCard(ctx, org, card.ID)
	if err != nil {
		return nil, zip.Errorf(http.StatusConflict, "paused task continuation not found for decision %q", card.ID)
	}
	var payload ContinuationPayload
	if err := json.Unmarshal([]byte(cont.ContinuationJSON), &payload); err != nil {
		return nil, zip.Errorf(http.StatusConflict, "corrupt continuation payload: %v", err)
	}
	if err := validateContinuationScope(card.Scope, &payload); err != nil {
		auditInbox(o.s, ctx, org, "inbox.decision.scope_invalid", card.ID, "denied", statusOf(err))
		return nil, err
	}

	// 5. Coordinate concurrent in-process clicks so losers wait for the single
	//    winner's Factory build receipt and return the exact same resolution.
	flightKey := org + "\x00" + card.ID
	flight, leader := o.s.State.flights.acquire(flightKey)
	if !leader {
		select {
		case <-flight.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return o.idempotentApproveOutcome(ctx, org, card.ID, appr.ID)
	}
	defer o.s.State.flights.release(flightKey, flight)

	// Re-read current state now that we hold the in-process leader slot.
	appr, err = st.Approval(ctx, org, card.ApprovalID)
	if err != nil {
		return nil, zip.Errorf(http.StatusConflict, "approval record not found")
	}
	now := time.Now().UnixMilli()
	switch appr.Status {
	case approvalApproved:
		return o.idempotentApproveOutcome(ctx, org, card.ID, appr.ID)
	case approvalDenied:
		return nil, zip.Errorf(http.StatusConflict, "decision was already denied")
	case approvalExpired:
		return nil, zip.Errorf(http.StatusGone, "decision expired")
	case approvalPending:
		if appr.ExpiresAt <= now {
			_ = st.ExpireInboxDecision(ctx, org, card.ID, appr.ID, now)
			auditInbox(o.s, ctx, org, "inbox.decision.expired", card.ID, "denied", http.StatusGone)
			return nil, zip.Errorf(http.StatusGone, "decision expired")
		}
	}

	// 6. Atomic DB claim: transitions automations_approvals pending -> approved
	//    and sets dispatch_claimed=1 in ONE write transaction.
	won, err := st.ClaimDecisionApproval(ctx, org, card.ID, appr, who, strings.TrimSpace(in.Note), now, approvalPolicyVersion, appr.ParamsDigest)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "claim approval: %v", err)
	}
	if !won {
		// Another replica or an expiry landed between read and write.
		return o.idempotentApproveOutcome(ctx, org, card.ID, appr.ID)
	}

	// 7. Scope-specific post-claim dispatch:
	//    - Only ScopeFactoryBuildSandbox invokes currentFactoryBuildExecutor.
	//    - Non-Factory scopes (e.g. mail.send, markets.packet.publish_external)
	//      persist the signed approval receipt read card and mark the durable
	//      continuation dispatched so the owning service executes once-only.
	idemKey := inboxIdempotencyKey(org, card.ID, appr.ID)
	if card.Scope != ScopeFactoryBuildSandbox {
		receiptNow := time.Now().UnixMilli()
		okEvidence, _ := json.Marshal([]EvidenceItem{{
			Kind:    "approval_receipt",
			Label:   fmt.Sprintf("Approved %s (%s)", card.Scope, appr.ID),
			Ref:     appr.ID,
			Digest:  appr.ParamsDigest,
			Summary: fmt.Sprintf("Signed approval %s recorded for task %s under scope %s; continuation dispatched to owning service", appr.ID, cont.TaskID, card.Scope),
			Passed:  boolPtr(true),
			Metadata: map[string]string{
				"approvalId":     appr.ID,
				"scope":          card.Scope,
				"decidedBy":      who,
				"idempotencyKey": idemKey,
				"taskId":         cont.TaskID,
			},
		}})
		receiptCardRow := inboxCardRow{
			ID:            mint.ID("card"),
			Org:           org,
			Workspace:     card.Workspace,
			Owner:         card.Owner,
			Type:          CardTypeRead,
			Title:         fmt.Sprintf("Approval receipt %s (%s)", appr.ID, card.Scope),
			Summary:       fmt.Sprintf("Approved %s for task %s by %s; continuation dispatched to owning service", card.Scope, cont.TaskID, who),
			Agent:         card.Agent,
			SessionID:     cont.SessionID,
			TaskID:        cont.TaskID,
			WorkflowRunID: cont.WorkflowRunID,
			ApprovalID:    appr.ID,
			EvidenceJSON:  string(okEvidence),
			Scope:         card.Scope,
			Status:        CardStatusNeedsYou,
			Resolution:    approvalApproved,
			ParamsDigest:  appr.ParamsDigest,
			PolicyVersion: appr.PolicyVersion,
			DecidedBy:     who,
			DecidedAt:     now,
			CreatedAt:     receiptNow,
			UpdatedAt:     receiptNow,
		}
		postedReceipt, err := st.RecordDecisionDispatchedOutcome(ctx, org, card.ID, receiptCardRow)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "record approval dispatch outcome: %v", err)
		}
		auditInbox(o.s, ctx, org, "inbox.decision.approved", card.ID, "ok", http.StatusOK)
		updatedCard, err := st.GetInboxCard(ctx, org, card.ID)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "reload approved card: %v", err)
		}
		rcView := postedReceipt.toView()
		return &DecisionOutcome{
			Card:        updatedCard.toView(),
			ApprovalID:  appr.ID,
			Decision:    approvalApproved,
			TaskStatus:  TaskStatusDispatched,
			Idempotent:  false,
			Resumed:     true,
			ReceiptCard: &rcView,
		}, nil
	}

	// Execute the scoped sandbox Factory build ONCE and post the receipt read card.
	buildReq := FactoryBuildRequest{
		Org:            org,
		TaskID:         cont.TaskID,
		SessionID:      cont.SessionID,
		WorkflowRunID:  cont.WorkflowRunID,
		CardID:         card.ID,
		ApprovalID:     appr.ID,
		IdempotencyKey: idemKey,
		Scope:          card.Scope,
		Repo:           payload.Repo,
		SHA:            payload.SHA,
		Branch:         payload.Branch,
		Ref:            payload.Ref,
		Image:          payload.Image,
		Dockerfile:     payload.Dockerfile,
		Context:        payload.Context,
		DockerTarget:   payload.DockerTarget,
		Args:           payload.Args,
		Platforms:      payload.Platforms,
	}

	receipt, dispatchErr := currentFactoryBuildExecutor()(ctx, buildReq)

	receiptNow := time.Now().UnixMilli()
	var receiptPtr *FactoryBuildReceipt
	var receiptCardRow inboxCardRow
	if dispatchErr != nil {
		failEvidence, _ := json.Marshal([]EvidenceItem{{
			Kind:    "build_receipt",
			Label:   "Factory sandbox build failed",
			Ref:     payload.SHA,
			Summary: dispatchErr.Error(),
			Passed:  boolPtr(false),
			Metadata: map[string]string{
				"approvalId":     appr.ID,
				"scope":          card.Scope,
				"idempotencyKey": idemKey,
			},
		}})
		receiptCardRow = inboxCardRow{
			ID:            mint.ID("card"),
			Org:           org,
			Workspace:     card.Workspace,
			Owner:         card.Owner,
			Type:          CardTypeRead,
			Title:         fmt.Sprintf("Factory sandbox build failed for %s", cont.TaskID),
			Summary:       dispatchErr.Error(),
			Agent:         "factory",
			SessionID:     cont.SessionID,
			TaskID:        cont.TaskID,
			WorkflowRunID: cont.WorkflowRunID,
			ApprovalID:    appr.ID,
			EvidenceJSON:  string(failEvidence),
			Scope:         card.Scope,
			Status:        CardStatusNeedsYou,
			Resolution:    "failed",
			DecidedBy:     who,
			DecidedAt:     now,
			CreatedAt:     receiptNow,
			UpdatedAt:     receiptNow,
		}
	} else {
		if receipt.Scope == "" {
			receipt.Scope = card.Scope
		}
		if receipt.ApprovalID == "" {
			receipt.ApprovalID = appr.ID
		}
		if receipt.IdempotencyKey == "" {
			receipt.IdempotencyKey = idemKey
		}
		if receipt.DispatchedAt == "" {
			receipt.DispatchedAt = time.UnixMilli(receiptNow).UTC().Format(time.RFC3339)
		}
		receiptPtr = &receipt
		okEvidence, _ := json.Marshal([]EvidenceItem{{
			Kind:    "build_receipt",
			Label:   fmt.Sprintf("Factory build %s (%s)", receipt.BuildJobID, receipt.Status),
			URL:     receipt.LogsURL,
			Ref:     receipt.BuildJobID,
			Digest:  receipt.Digest,
			Summary: fmt.Sprintf("Scoped sandbox build %s dispatched for %s@%s -> %s", receipt.BuildJobID, receipt.Repo, receipt.SHA, receipt.Image),
			Passed:  boolPtr(true),
			Metadata: map[string]string{
				"approvalId":     appr.ID,
				"scope":          receipt.Scope,
				"idempotencyKey": receipt.IdempotencyKey,
				"runnerPool":     receipt.RunnerPool,
			},
		}})
		receiptCardRow = inboxCardRow{
			ID:            mint.ID("card"),
			Org:           org,
			Workspace:     card.Workspace,
			Owner:         card.Owner,
			Type:          CardTypeRead,
			Title:         fmt.Sprintf("Factory build receipt %s (%s)", receipt.BuildJobID, receipt.Status),
			Summary:       fmt.Sprintf("Sandbox build %s dispatched for task %s under scope %s", receipt.BuildJobID, cont.TaskID, card.Scope),
			Agent:         "factory",
			SessionID:     cont.SessionID,
			TaskID:        cont.TaskID,
			WorkflowRunID: cont.WorkflowRunID,
			ApprovalID:    appr.ID,
			EvidenceJSON:  string(okEvidence),
			Scope:         card.Scope,
			Status:        CardStatusNeedsYou,
			Resolution:    "completed",
			DecidedBy:     who,
			DecidedAt:     now,
			CreatedAt:     receiptNow,
			UpdatedAt:     receiptNow,
		}
	}

	postedReceipt, err := st.RecordDecisionBuildOutcome(ctx, org, card.ID, receiptPtr, receiptCardRow, dispatchErr)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "record factory build outcome: %v", err)
	}

	if dispatchErr != nil {
		auditInbox(o.s, ctx, org, "inbox.decision.build_failed", card.ID, "error", http.StatusBadGateway)
		return nil, zip.Errorf(http.StatusBadGateway, "approval recorded, but sandbox factory build failed: %v", dispatchErr)
	}

	auditInbox(o.s, ctx, org, "inbox.decision.approved", card.ID, "ok", http.StatusOK)
	updatedCard, err := st.GetInboxCard(ctx, org, card.ID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "reload approved card: %v", err)
	}
	rcView := postedReceipt.toView()
	return &DecisionOutcome{
		Card:         updatedCard.toView(),
		ApprovalID:   appr.ID,
		Decision:     approvalApproved,
		TaskStatus:   TaskStatusCompleted,
		Idempotent:   false,
		Resumed:      true,
		BuildReceipt: receiptPtr,
		ReceiptCard:  &rcView,
	}, nil
}

// idempotentApproveOutcome returns the already-committed approval resolution
// and Factory build receipt for duplicate/concurrent Approve calls.
func (o ops) idempotentApproveOutcome(ctx context.Context, org, cardID, approvalID string) (*DecisionOutcome, error) {
	st := o.s.State.store
	appr, err := st.Approval(ctx, org, approvalID)
	if err != nil {
		return nil, zip.Errorf(http.StatusConflict, "approval record not found")
	}
	switch appr.Status {
	case approvalDenied:
		return nil, zip.Errorf(http.StatusConflict, "decision was already denied")
	case approvalExpired:
		return nil, zip.Errorf(http.StatusGone, "decision expired")
	case approvalApproved:
	default:
		return nil, zip.Errorf(http.StatusConflict, "decision is %s", appr.Status)
	}
	card, err := st.GetInboxCard(ctx, org, cardID)
	if err != nil {
		return nil, mapStoreErr(err, "inbox card not found")
	}
	cont, err := st.GetTaskContinuationByCard(ctx, org, cardID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "reload continuation: %v", err)
	}
	cardView := card.toView()
	var rcView *InboxCard
	if card.ReceiptCardID != "" {
		if rc, err := st.GetInboxCard(ctx, org, card.ReceiptCardID); err == nil {
			v := rc.toView()
			rcView = &v
		}
	}
	return &DecisionOutcome{
		Card:         cardView,
		ApprovalID:   appr.ID,
		Decision:     approvalApproved,
		TaskStatus:   cont.Status,
		Idempotent:   true,
		Resumed:      cont.ResumedAt > 0,
		BuildReceipt: cardView.BuildReceipt,
		ReceiptCard:  rcView,
	}, nil
}

// DenyInboxCard denies a decision card, transitions the authoritative approval
// record to denied, and leaves the paused task held with zero Factory builds
// dispatched. Duplicate Deny requests are idempotent.
func (o ops) denyInboxCard(ctx context.Context, in *DecideInboxCardIn) (*DecisionOutcome, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	st := o.s.State.store
	cardID := strings.TrimSpace(in.ID)
	card, err := st.GetInboxCard(ctx, org, cardID)
	if err != nil {
		return nil, mapStoreErr(err, "inbox card not found")
	}
	if card.Type != CardTypeDecision || card.ApprovalID == "" {
		return nil, zip.Errorf(http.StatusConflict, "card %q is not a decision", card.ID)
	}
	appr, err := st.Approval(ctx, org, card.ApprovalID)
	if err != nil {
		return nil, zip.Errorf(http.StatusConflict, "approval record not found for decision card %q", card.ID)
	}

	who, err := inboxDecider(ctx, appr)
	if err != nil {
		auditInbox(o.s, ctx, org, "inbox.decision.deny.refused", card.ID, "denied", statusOf(err))
		return nil, err
	}

	if reqDigest := strings.TrimSpace(in.ParamsDigest); reqDigest != "" {
		if subtle.ConstantTimeCompare([]byte(reqDigest), []byte(appr.ParamsDigest)) != 1 {
			return nil, zip.Errorf(http.StatusConflict, "paramsDigest does not match the decision's bound payload")
		}
	}

	now := time.Now().UnixMilli()
	switch appr.Status {
	case approvalDenied:
		return &DecisionOutcome{
			Card:       card.toView(),
			ApprovalID: appr.ID,
			Decision:   approvalDenied,
			TaskStatus: TaskStatusHeld,
			Idempotent: true,
			Resumed:    false,
		}, nil
	case approvalApproved:
		return nil, zip.Errorf(http.StatusConflict, "decision was already approved")
	case approvalExpired:
		return nil, zip.Errorf(http.StatusGone, "decision expired")
	case approvalPending:
		if appr.ExpiresAt <= now {
			_ = st.ExpireInboxDecision(ctx, org, card.ID, appr.ID, now)
			return nil, zip.Errorf(http.StatusGone, "decision expired")
		}
	}

	won, err := st.DenyDecision(ctx, org, card.ID, appr, who, strings.TrimSpace(in.Note), now, approvalPolicyVersion, appr.ParamsDigest)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "deny approval: %v", err)
	}
	if !won {
		appr, err = st.Approval(ctx, org, card.ApprovalID)
		if err == nil && appr.Status == approvalDenied {
			updated, _ := st.GetInboxCard(ctx, org, card.ID)
			return &DecisionOutcome{
				Card:       updated.toView(),
				ApprovalID: appr.ID,
				Decision:   approvalDenied,
				TaskStatus: TaskStatusHeld,
				Idempotent: true,
				Resumed:    false,
			}, nil
		}
		return nil, zip.Errorf(http.StatusConflict, "decision was resolved or lapsed first")
	}

	auditInbox(o.s, ctx, org, "inbox.decision.denied", card.ID, "ok", http.StatusOK)
	updated, err := st.GetInboxCard(ctx, org, card.ID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "reload denied card: %v", err)
	}
	return &DecisionOutcome{
		Card:       updated.toView(),
		ApprovalID: appr.ID,
		Decision:   approvalDenied,
		TaskStatus: TaskStatusHeld,
		Idempotent: false,
		Resumed:    false,
	}, nil
}

// AckInboxCard marks a read card as read (distinct from approval) or completes
// a todo card. Calling this on a decision card is refused with 409 Conflict.
func (o ops) ackInboxCard(ctx context.Context, in *AckInboxCardIn) (*InboxCard, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	cardID := strings.TrimSpace(in.ID)
	card, err := o.s.State.store.GetInboxCard(ctx, org, cardID)
	if err != nil {
		return nil, mapStoreErr(err, "inbox card not found")
	}
	if card.Type == CardTypeDecision {
		return nil, zip.Errorf(http.StatusConflict, "decision cards require explicit approve or deny, not read acknowledgement")
	}
	updated, err := o.s.State.store.MarkInboxCardRead(ctx, org, cardID, in.Complete, time.Now().UnixMilli())
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "ack inbox card: %v", err)
	}
	v := updated.toView()
	return &v, nil
}

func boolPtr(b bool) *bool { return &b }

func computeConsumeReceiptHash(org, approvalID, scope, decidedBy string, decidedAt, consumedAt, policyVersion int64, paramsDigest string) string {
	canonical := fmt.Sprintf("hip1452:consume:v1|%s|%s|%s|consumed|%s|%d|%d|%d|%s",
		org, approvalID, scope, decidedBy, decidedAt, consumedAt, policyVersion, paramsDigest,
	)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func signConsumeReceipt(key []byte, receiptHash string) string {
	if len(key) == 0 || receiptHash == "" {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("hip1452:consume:sig:v1|"))
	_, _ = mac.Write([]byte(receiptHash))
	return hex.EncodeToString(mac.Sum(nil))
}

func consumeActorIdentity(ctx context.Context) string {
	if c, ok := cloud.Request(ctx); ok {
		if p, attested := principal.Minted(c); attested {
			if p.Agent != "" {
				return "agent:" + strings.TrimSpace(p.Agent)
			}
			if sub := strings.TrimSpace(p.User); sub != "" {
				return sub
			}
			if sub := strings.TrimSpace(p.Subject); sub != "" {
				return sub
			}
		}
	}
	if sub, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(sub) != "" {
		return strings.TrimSpace(sub)
	}
	return ""
}

// ConsumeInboxApproval atomically verifies and consumes an approved HIP-1452
// approval record in automations_approvals (approved -> consumed) for a single
// downstream side-effect execution. It enforces acting-org ownership (403 on
// cross-org), exact action scope match (403), constant-time paramsDigest and
// policyVersion binding (409), non-self-approval integrity (409), non-expiry
// (410 Gone), and single-use consumption (409 Conflict on replay or concurrent
// race losers).
func (o ops) consumeInboxApproval(ctx context.Context, in *ConsumeInboxApprovalIn) (*InboxApprovalConsumeReceipt, error) {
	org, ok := principal.OrgFrom(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	if reqOrg := strings.TrimSpace(in.OrgID); reqOrg != "" && reqOrg != org {
		auditInbox(o.s, ctx, org, "inbox.decision.consume.refused", strings.TrimSpace(in.ID), "denied", http.StatusForbidden)
		return nil, zip.ErrForbidden("orgId does not match caller's acting organization")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("approval id is required")
	}
	scope := strings.TrimSpace(in.Scope)
	if scope == "" {
		return nil, zip.ErrBadRequest("scope is required to consume an approval")
	}
	digest := strings.TrimSpace(in.ParamsDigest)
	if digest == "" {
		return nil, zip.ErrBadRequest("paramsDigest is required to consume an approval")
	}

	st := o.s.State.store
	ownerOrg, card, appr, err := st.LookupApprovalTarget(ctx, id)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, zip.ErrNotFound("approval not found")
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup approval: %v", err)
	}
	if ownerOrg != org {
		auditInbox(o.s, ctx, org, "inbox.decision.consume.cross_org", id, "denied", http.StatusForbidden)
		return nil, zip.ErrForbidden("approval belongs to another organization")
	}
	if appr.ID == "" {
		return nil, zip.Errorf(http.StatusConflict, "record %q is not an approvable decision", id)
	}

	// 1. Exact action scope verification.
	if scope != appr.Operation {
		auditInbox(o.s, ctx, org, "inbox.decision.consume.scope_mismatch", appr.ID, "denied", http.StatusForbidden)
		return nil, zip.ErrForbidden(fmt.Sprintf("scope mismatch: approval authorizes %q, cannot execute %q", appr.Operation, scope))
	}

	// 2. Constant-time paramsDigest and stored payload integrity verification.
	if subtle.ConstantTimeCompare([]byte(digest), []byte(appr.ParamsDigest)) != 1 {
		auditInbox(o.s, ctx, org, "inbox.decision.consume.digest_mismatch", appr.ID, "denied", http.StatusConflict)
		return nil, zip.Errorf(http.StatusConflict, "paramsDigest does not match the approval's bound payload")
	}
	expectedDigest := approvalDigest(org, appr.Operation, appr.Actor, appr.Target, appr.Params)
	if subtle.ConstantTimeCompare([]byte(expectedDigest), []byte(appr.ParamsDigest)) != 1 {
		auditInbox(o.s, ctx, org, "inbox.decision.consume.integrity_failed", appr.ID, "denied", http.StatusConflict)
		return nil, zip.Errorf(http.StatusConflict, "approval payload integrity check failed")
	}

	// 3. Policy version verification.
	if in.PolicyVersion > 0 && in.PolicyVersion != appr.PolicyVersion {
		return nil, zip.Errorf(http.StatusConflict, "policyVersion does not match the approval's bound policy version")
	}
	if appr.PolicyVersion != approvalPolicyVersion {
		return nil, zip.Errorf(http.StatusConflict, "approval was requested under another policy version")
	}

	cardID := ""
	if card != nil {
		cardID = card.ID
	}

	// 4. Expiry check (410 Gone).
	now := time.Now().UnixMilli()
	if appr.Status == approvalExpired || (appr.Status != approvalConsumed && appr.ExpiresAt > 0 && appr.ExpiresAt <= now) {
		if appr.Status == approvalPending && cardID != "" {
			_ = st.ExpireInboxDecision(ctx, org, cardID, appr.ID, now)
		}
		auditInbox(o.s, ctx, org, "inbox.decision.consume.expired", appr.ID, "denied", http.StatusGone)
		return nil, zip.Errorf(http.StatusGone, "approval expired")
	}

	// 5. Status check (only approved may be consumed; replay returns 409).
	switch appr.Status {
	case approvalConsumed:
		auditInbox(o.s, ctx, org, "inbox.decision.consume.replay", appr.ID, "denied", http.StatusConflict)
		return nil, zip.Errorf(http.StatusConflict, "approval was already consumed")
	case approvalApproved:
	default:
		return nil, zip.Errorf(http.StatusConflict, "approval is %s and cannot be consumed", appr.Status)
	}

	// 6. Requester != decider invariant check on the persisted approval row.
	decider := strings.TrimSpace(appr.DecidedBy)
	requester := strings.TrimPrefix(strings.TrimSpace(appr.Actor), "human:")
	if decider == "" {
		return nil, zip.Errorf(http.StatusConflict, "approval is missing a verified human decider")
	}
	if requester != "" && !strings.HasPrefix(requester, "agent:") && strings.EqualFold(requester, decider) {
		auditInbox(o.s, ctx, org, "inbox.decision.consume.self_approval", appr.ID, "denied", http.StatusConflict)
		return nil, zip.Errorf(http.StatusConflict, "self-approved record cannot be consumed")
	}

	receiptHash := computeConsumeReceiptHash(org, appr.ID, scope, decider, appr.DecidedAt, now, appr.PolicyVersion, appr.ParamsDigest)
	receiptSig := signConsumeReceipt(o.s.State.receiptKey, receiptHash)
	consumedBy := consumeActorIdentity(ctx)

	// 7. Atomic single-use transition approved -> consumed in automations_approvals.
	won, err := st.ConsumeDecisionApproval(ctx, org, cardID, appr.ID, scope, appr.ParamsDigest, appr.PolicyVersion, now, consumedBy, receiptHash)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "consume approval: %v", err)
	}
	if !won {
		latest, rerr := st.Approval(ctx, org, appr.ID)
		if rerr == nil && (latest.Status == approvalExpired || (latest.Status != approvalConsumed && latest.ExpiresAt > 0 && latest.ExpiresAt <= now)) {
			auditInbox(o.s, ctx, org, "inbox.decision.consume.expired", appr.ID, "denied", http.StatusGone)
			return nil, zip.Errorf(http.StatusGone, "approval expired")
		}
		auditInbox(o.s, ctx, org, "inbox.decision.consume.replay", appr.ID, "denied", http.StatusConflict)
		return nil, zip.Errorf(http.StatusConflict, "approval was already consumed")
	}

	auditInbox(o.s, ctx, org, "inbox.decision.consumed", appr.ID, "ok", http.StatusOK)
	return &InboxApprovalConsumeReceipt{
		ApprovalID:       appr.ID,
		CardID:           cardID,
		Org:              org,
		Scope:            scope,
		Status:           approvalConsumed,
		Requester:        requester,
		DecidedBy:        decider,
		DecidedAt:        formatMillisRFC3339(appr.DecidedAt),
		ConsumedBy:       consumedBy,
		ConsumedAt:       formatMillisRFC3339(now),
		ParamsDigest:     appr.ParamsDigest,
		PolicyVersion:    appr.PolicyVersion,
		ReceiptHash:      receiptHash,
		ReceiptSignature: receiptSig,
	}, nil
}
