package auto

// inbox_v1_approvals.go — /v1/inbox/approvals* HIP-1452 handlers backed
// directly by apps/auto's single authoritative automations_approvals +
// automations_inbox_cards store and approveInboxCard / denyInboxCard /
// consumeInboxApproval state machine.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

type mailContinuationDispatchIn struct {
	ApprovalID    string `json:"approval_id"`
	MessageID     string `json:"message_id,omitempty"`
	Decision      string `json:"decision"`
	DecidedBy     string `json:"decided_by,omitempty"`
	ReceiptHash   string `json:"receipt_hash,omitempty"`
	ParamsDigest  string `json:"params_digest,omitempty"`
	PolicyVersion int64  `json:"policy_version,omitempty"`
}

func computeMinimumApprovalRole(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch {
	case strings.HasPrefix(k, "platform."),
		strings.HasPrefix(k, "admin."),
		strings.HasPrefix(k, "system."),
		strings.HasPrefix(k, "iam."),
		strings.HasPrefix(k, "kms."),
		strings.HasPrefix(k, "billing.override"):
		return UnifiedRoleSuperAdmin
	default:
		return UnifiedRoleOrgAdmin
	}
}

func canonicalUnifiedJSON(raw json.RawMessage) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []byte("{}"), nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("invalid payload JSON: %w", err)
	}
	if v == nil {
		return []byte("{}"), nil
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("canonicalize payload JSON: %w", err)
	}
	return out, nil
}

func unifiedDecisionReceiptHash(org, id, status, decidedBy string, decidedAtSec int64, idemKey string, policyVersion int64, paramsDigest string) string {
	canonical := fmt.Sprintf("hip1452:v1|%s|%s|%s|%s|%d|%s|%d|%s",
		org, id, status, decidedBy, decidedAtSec, idemKey, policyVersion, paramsDigest,
	)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func normalizeUnifiedDecision(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "approve", "approved":
		return UnifiedApprovalApproved
	case "reject", "rejected", "deny", "denied":
		return UnifiedApprovalRejected
	default:
		return ""
	}
}

func deriveUnifiedActor(ctx context.Context, kind string, allowServiceFallback bool) (actor, agentLabel, owner string, err error) {
	if c, ok := cloud.Request(ctx); ok {
		if p, attested := principal.Minted(c); attested {
			if agent := strings.TrimSpace(p.Agent); agent != "" {
				return "agent:" + agent, agent, strings.TrimSpace(p.User), nil
			}
			if principal.IsApp(c) || p.Kind == principal.App {
				sub := strings.TrimSpace(p.User)
				if sub == "" {
					sub = strings.TrimSpace(p.Subject)
				}
				if sub == "" {
					return "", "", "", zip.ErrUnauthorized("authenticated app identity is required")
				}
				return "agent:" + sub, sub, sub, nil
			}
			if sub := strings.TrimSpace(p.User); sub != "" {
				return sub, "human:" + sub, sub, nil
			}
			if sub := strings.TrimSpace(p.Subject); sub != "" {
				return sub, "human:" + sub, sub, nil
			}
		}
	}
	if who := cloud.Who(ctx); strings.TrimSpace(who.User) != "" {
		sub := strings.TrimSpace(who.User)
		return sub, "human:" + sub, sub, nil
	}
	if sub, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(sub) != "" {
		sub = strings.TrimSpace(sub)
		return sub, "human:" + sub, sub, nil
	}
	if allowServiceFallback {
		svc := "system"
		if idx := strings.IndexByte(kind, '.'); idx > 0 {
			svc = strings.ToLower(strings.TrimSpace(kind[:idx]))
		}
		return "agent:" + svc, svc, "", nil
	}
	return "", "", "", zip.ErrUnauthorized("authenticated caller identity is required")
}

func (o ops) inboxCardToUnifiedApproval(ctx context.Context, card inboxCardRow) UnifiedApproval {
	status := UnifiedApprovalPending
	switch strings.ToLower(card.Resolution) {
	case "approved", "completed":
		status = UnifiedApprovalApproved
	case "denied", "rejected":
		status = UnifiedApprovalRejected
	case "canceled":
		status = UnifiedApprovalCanceled
	case "superseded":
		status = UnifiedApprovalSuperseded
	case "expired":
		status = UnifiedApprovalExpired
	case "consumed":
		status = UnifiedApprovalConsumed
	default:
		if strings.EqualFold(card.Status, CardStatusAnswered) {
			status = UnifiedApprovalApproved
		}
	}

	requester := strings.TrimPrefix(strings.TrimSpace(card.Agent), "human:")
	rev := int(card.PolicyVersion)
	if rev <= 0 {
		rev = int(approvalPolicyVersion)
	}

	var payload json.RawMessage
	var supersedesID string
	if cont, err := o.s.State.store.GetTaskContinuationByCard(ctx, card.Org, card.ID); err == nil && cont.ContinuationJSON != "" {
		var cp ContinuationPayload
		if json.Unmarshal([]byte(cont.ContinuationJSON), &cp) == nil {
			if raw := strings.TrimSpace(cp.Metadata["payload"]); raw != "" {
				payload = json.RawMessage(raw)
			}
			supersedesID = strings.TrimSpace(cp.Metadata["supersedes_id"])
		}
	}

	var decisionNote string
	if card.ApprovalID != "" {
		if appr, err := o.s.State.store.Approval(ctx, card.Org, card.ApprovalID); err == nil {
			decisionNote = appr.Note
			if appr.Status == approvalConsumed {
				status = UnifiedApprovalConsumed
			} else if appr.Status == approvalExpired {
				status = UnifiedApprovalExpired
			}
		}
	}

	apr := UnifiedApproval{
		ID:            card.ID,
		Org:           card.Org,
		Kind:          card.Scope,
		Title:         card.Title,
		Summary:       card.Summary,
		Requester:     requester,
		RequiredRole:  computeMinimumApprovalRole(card.Scope),
		Target:        card.TaskID,
		Payload:       payload,
		ParamsDigest:  card.ParamsDigest,
		PolicyVersion: card.PolicyVersion,
		Revision:      rev,
		SupersedesID:  supersedesID,
		Status:        status,
		DecidedBy:     card.DecidedBy,
		DecisionNote:  decisionNote,
		DecidedAt:     formatMillisRFC3339(card.DecidedAt),
		ExpiresAt:     formatMillisRFC3339(card.ExpiresAt),
		CreatedAt:     formatMillisRFC3339(card.CreatedAt),
		UpdatedAt:     formatMillisRFC3339(card.UpdatedAt),
	}
	if card.DecidedAt > 0 && card.DecidedBy != "" {
		seed := card.ApprovalID
		if seed == "" {
			seed = card.ID
		}
		apr.ReceiptHash = unifiedDecisionReceiptHash(apr.Org, apr.ID, apr.Status, apr.DecidedBy, card.DecidedAt/1000, seed, apr.PolicyVersion, apr.ParamsDigest)
	}
	return apr
}

func (o ops) projectUnifiedApprovalItem(ctx context.Context, org string, apr UnifiedApproval, priority, accountID, threadID string, extra map[string]any, nowSec int64) (UnifiedInboxItem, error) {
	if priority == "" {
		priority = InboxPriorityHigh
	}
	meta := map[string]any{
		"approval_id":    apr.ID,
		"kind":           apr.Kind,
		"required_role":  apr.RequiredRole,
		"params_digest":  apr.ParamsDigest,
		"policy_version": apr.PolicyVersion,
		"supersedes_id":  apr.SupersedesID,
	}
	for k, v := range extra {
		meta[k] = v
	}
	metaJSON, _ := json.Marshal(meta)
	unread := true
	return o.s.State.store.UpsertInboxItem(ctx, org, EmitInboxItemIn{
		Source:    InboxSourceApproval,
		SourceRef: apr.ID,
		AccountID: accountID,
		ThreadID:  threadID,
		Title:     apr.Title,
		Preview:   apr.Summary,
		Sender:    apr.Requester,
		State:     InboxStateOpen,
		Priority:  priority,
		Unread:    &unread,
		Metadata:  metaJSON,
	}, nowSec)
}

func (o ops) createUnifiedApprovalCore(ctx context.Context, org string, in CreateUnifiedApprovalIn, extraMeta map[string]any, supersedesID string, allowServiceFallback bool) (UnifiedApproval, UnifiedInboxItem, error) {
	if strings.TrimSpace(in.Kind) == "" || strings.TrimSpace(in.Title) == "" {
		return UnifiedApproval{}, UnifiedInboxItem{}, zip.ErrBadRequest("kind and title are required")
	}
	scope, err := validateDecisionScope(in.Kind)
	if err != nil {
		return UnifiedApproval{}, UnifiedInboxItem{}, err
	}
	priority := strings.ToLower(strings.TrimSpace(in.Priority))
	if priority != "" && !validInboxPriorities[priority] {
		return UnifiedApproval{}, UnifiedInboxItem{}, zip.ErrBadRequest("invalid priority")
	}
	title := strings.TrimSpace(in.Title)
	if len(title) > maxField {
		return UnifiedApproval{}, UnifiedInboxItem{}, zip.ErrBadRequest(fmt.Sprintf("title exceeds %d bytes", maxField))
	}
	summary := strings.TrimSpace(in.Summary)
	if len(summary) > maxField*4 {
		return UnifiedApproval{}, UnifiedInboxItem{}, zip.ErrBadRequest("summary exceeds maximum length")
	}

	actor, agentLabel, owner, err := deriveUnifiedActor(ctx, scope, allowServiceFallback)
	if err != nil {
		return UnifiedApproval{}, UnifiedInboxItem{}, err
	}
	canon, err := canonicalUnifiedJSON(in.Payload)
	if err != nil {
		return UnifiedApproval{}, UnifiedInboxItem{}, zip.ErrBadRequest(err.Error())
	}

	now := time.Now().UTC()
	nowMs := now.UnixMilli()
	nowSec := now.Unix()
	ttl := defaultApprovalTTL
	if in.ExpiresInSeconds > 0 {
		d := time.Duration(in.ExpiresInSeconds) * time.Second
		if d > maxApprovalTTL {
			d = maxApprovalTTL
		}
		ttl = d
	}
	expiresAtMs := nowMs + ttl.Milliseconds()
	if strings.TrimSpace(in.ExpiresAt) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(in.ExpiresAt))
		if err != nil {
			return UnifiedApproval{}, UnifiedInboxItem{}, zip.ErrBadRequest("invalid expires_at: must be RFC3339")
		}
		expiresAtMs = t.UTC().UnixMilli()
	}

	cardID := mint.ID("card")
	taskID := strings.TrimSpace(in.Target)
	if taskID == "" {
		taskID = mint.ID("task")
	}

	meta := map[string]string{
		"payload": string(canon),
	}
	if v := strings.TrimSpace(in.AccountID); v != "" {
		meta["account_id"] = v
	}
	if v := strings.TrimSpace(in.ThreadID); v != "" {
		meta["thread_id"] = v
	}
	if supersedesID != "" {
		meta["supersedes_id"] = supersedesID
	}

	contPayload := ContinuationPayload{
		Action:      scope,
		Environment: "sandbox",
		Metadata:    meta,
	}
	var pm map[string]any
	if json.Unmarshal(canon, &pm) == nil {
		if s, ok := pm["environment"].(string); ok && strings.TrimSpace(s) != "" {
			contPayload.Environment = strings.TrimSpace(s)
		}
		if s, ok := pm["repo"].(string); ok {
			contPayload.Repo = s
		}
		if s, ok := pm["sha"].(string); ok {
			contPayload.SHA = s
		}
		if s, ok := pm["branch"].(string); ok {
			contPayload.Branch = s
		}
		if s, ok := pm["ref"].(string); ok {
			contPayload.Ref = s
		}
		if s, ok := pm["image"].(string); ok {
			contPayload.Image = s
		}
		if s, ok := pm["dockerfile"].(string); ok {
			contPayload.Dockerfile = s
		}
		if s, ok := pm["context"].(string); ok {
			contPayload.Context = s
		}
		if s, ok := pm["dockerTarget"].(string); ok {
			contPayload.DockerTarget = s
		}
		if s, ok := pm["resumeToken"].(string); ok {
			contPayload.ResumeToken = s
		}
		if extra, ok := pm["metadata"].(map[string]any); ok {
			for mk, mv := range extra {
				if sv, ok := mv.(string); ok && sv != "" {
					meta[mk] = sv
				}
			}
		}
	}
	if err := validateContinuationScope(scope, &contPayload); err != nil {
		return UnifiedApproval{}, UnifiedInboxItem{}, err
	}
	paramsJSON, err := canonicalContinuationJSON(contPayload)
	if err != nil {
		return UnifiedApproval{}, UnifiedInboxItem{}, zip.ErrBadRequest(err.Error())
	}

	target := inboxApprovalTarget(taskID, cardID)
	digest := approvalDigest(org, scope, actor, target, paramsJSON)

	card := inboxCardRow{
		ID:           cardID,
		Org:          org,
		Owner:        owner,
		Type:         CardTypeDecision,
		Title:        title,
		Summary:      summary,
		Agent:        agentLabel,
		TaskID:       taskID,
		EvidenceJSON: "[]",
		Why:          summary,
		Scope:        scope,
		Status:       CardStatusNeedsYou,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}
	appr := &Approval{
		ID:            mint.ID("appr"),
		Org:           org,
		RunID:         taskID,
		Step:          cardID,
		Operation:     scope,
		Actor:         actor,
		Target:        target,
		ParamsDigest:  digest,
		Params:        paramsJSON,
		PolicyVersion: approvalPolicyVersion,
		Reason:        clip(summary),
		Status:        approvalPending,
		Created:       nowMs,
		ExpiresAt:     expiresAtMs,
	}
	cont := &taskContinuationRow{
		Org:              org,
		CardID:           cardID,
		TaskID:           taskID,
		Owner:            owner,
		Scope:            scope,
		Status:           TaskStatusPaused,
		ContinuationJSON: paramsJSON,
		CreatedAt:        nowMs,
		UpdatedAt:        nowMs,
	}

	created, err := o.s.State.store.CreateInboxCard(ctx, card, appr, cont)
	if err != nil {
		return UnifiedApproval{}, UnifiedInboxItem{}, zip.Errorf(http.StatusInternalServerError, "create inbox approval: %v", err)
	}
	auditInbox(o.s, ctx, org, "inbox.approval.created", created.ID, "ok", http.StatusCreated)

	uapr := o.inboxCardToUnifiedApproval(ctx, created)
	uapr.Payload = json.RawMessage(canon)
	uapr.SupersedesID = supersedesID

	item, perr := o.projectUnifiedApprovalItem(ctx, org, uapr, priority, strings.TrimSpace(in.AccountID), strings.TrimSpace(in.ThreadID), extraMeta, nowSec)
	if perr != nil {
		return UnifiedApproval{}, UnifiedInboxItem{}, zip.Errorf(http.StatusInternalServerError, "project inbox approval item: %v", perr)
	}
	uapr.InboxItemID = item.ID
	return uapr, item, nil
}

func (o ops) dispatchMailContinuation(ctx context.Context, org string, apr UnifiedApproval) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(apr.Kind)), "mail.") {
		return
	}
	req := mailContinuationDispatchIn{
		ApprovalID:    apr.ID,
		MessageID:     apr.Target,
		Decision:      apr.Status,
		DecidedBy:     apr.DecidedBy,
		ReceiptHash:   apr.ReceiptHash,
		ParamsDigest:  apr.ParamsDigest,
		PolicyVersion: apr.PolicyVersion,
	}
	if _, err := plane.Call[mailContinuationDispatchIn, json.RawMessage](cloud.For(ctx, org), "mail", "mail_plane_dispatch_continuation", &req); err != nil && !errors.Is(err, cloud.ErrNoPeer) && o.s.Log != nil {
		o.s.Log.Warn("inbox: mail continuation dispatch returned error", "org", org, "approval_id", apr.ID, "err", err)
	}
}

// listUnifiedApprovals lists org approval requests backed by automations_approvals.
func (o ops) listUnifiedApprovals(ctx context.Context, in *ListUnifiedApprovalsIn) (*UnifiedApprovalList, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = unifiedInboxDefaultLimit
	}
	if limit > unifiedInboxMaxLimit {
		limit = unifiedInboxMaxLimit
	}
	cards, err := o.s.State.store.ListInboxCards(ctx, []string{org}, inboxFilter{
		Type:  CardTypeDecision,
		Limit: limit,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "list approvals: %v", err)
	}
	wantStatus := strings.TrimSpace(in.Status)
	wantKind := strings.TrimSpace(in.Kind)
	out := make([]UnifiedApproval, 0, len(cards))
	for _, card := range cards {
		apr := o.inboxCardToUnifiedApproval(ctx, card)
		if wantStatus != "" && apr.Status != wantStatus {
			continue
		}
		if wantKind != "" && apr.Kind != wantKind {
			continue
		}
		out = append(out, apr)
	}
	return &UnifiedApprovalList{Data: out}, nil
}

// createUnifiedApproval creates a pending HIP-1452 approval and projects it into Unified Inbox.
func (o ops) createUnifiedApproval(ctx context.Context, in *CreateUnifiedApprovalIn) (*UnifiedApproval, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	apr, _, err := o.createUnifiedApprovalCore(ctx, org, *in, nil, "", false)
	if err != nil {
		return nil, err
	}
	return &apr, nil
}

// getUnifiedApproval retrieves one authoritative approval request by ID.
func (o ops) getUnifiedApproval(ctx context.Context, in *UnifiedApprovalRef) (*UnifiedApproval, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	card, err := o.s.State.store.GetInboxCardByApprovalID(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mapStoreErr(err, "approval not found")
	}
	apr := o.inboxCardToUnifiedApproval(ctx, card)
	return &apr, nil
}

// decideUnifiedApproval atomically approves or rejects a pending approval via
// apps/auto's existing approveInboxCard / denyInboxCard state machine.
func (o ops) decideUnifiedApproval(ctx context.Context, in *DecideUnifiedApprovalIn) (*UnifiedApproval, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	decision := normalizeUnifiedDecision(in.Decision)
	if decision == "" {
		return nil, zip.ErrBadRequest("decision must be approved or rejected")
	}
	if trimmed := bytes.TrimSpace(in.EditedPayload); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		return nil, zip.Errorf(http.StatusConflict, "inbox: cannot approve edited payload in place; create a new revision via /revise")
	}

	card, err := o.s.State.store.GetInboxCardByApprovalID(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mapStoreErr(err, "approval not found")
	}
	if card.Type != CardTypeDecision || card.ApprovalID == "" {
		return nil, zip.Errorf(http.StatusConflict, "record %q is not an approvable decision", card.ID)
	}
	if computeMinimumApprovalRole(card.Scope) == UnifiedRoleSuperAdmin {
		c, ok := cloud.Request(ctx)
		if !ok || !principal.Super(c) {
			return nil, zip.ErrForbidden("super_admin authority required to decide this approval")
		}
	}

	digest := strings.TrimSpace(in.ParamsDigest)
	if digest == "" || (card.ParamsDigest != "" && subtle.ConstantTimeCompare([]byte(digest), []byte(card.ParamsDigest)) != 1) {
		return nil, zip.Errorf(http.StatusConflict, "inbox: params_digest does not match bound approval payload")
	}
	if in.PolicyVersion <= 0 || (card.PolicyVersion > 0 && in.PolicyVersion != card.PolicyVersion) {
		return nil, zip.Errorf(http.StatusConflict, "inbox: policy_version does not match current approval revision")
	}

	note := strings.TrimSpace(in.Note)
	if note == "" {
		note = strings.TrimSpace(in.Reason)
	}

	decideIn := &DecideInboxCardIn{
		ID:           card.ID,
		Scope:        card.Scope,
		ParamsDigest: digest,
		Note:         note,
	}
	var outcome *DecisionOutcome
	if decision == UnifiedApprovalApproved {
		outcome, err = o.approveInboxCard(ctx, decideIn)
	} else {
		outcome, err = o.denyInboxCard(ctx, decideIn)
	}
	if err != nil {
		if he, ok := err.(*zip.HTTPError); ok && he.Status == http.StatusGone {
			o.s.State.store.ResolveInboxItemBySourceRef(ctx, org, InboxSourceApproval, card.ID, time.Now().UTC().Unix())
			expApr := o.inboxCardToUnifiedApproval(ctx, card)
			expApr.Status = UnifiedApprovalExpired
			o.dispatchMailContinuation(ctx, org, expApr)
		}
		return nil, err
	}

	updatedCard, err := o.s.State.store.GetInboxCard(ctx, org, card.ID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "reload decided approval: %v", err)
	}
	apr := o.inboxCardToUnifiedApproval(ctx, updatedCard)
	apr.DecisionIdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	apr.IdempotentReplay = outcome.Idempotent

	if !outcome.Idempotent {
		o.s.State.store.ResolveInboxItemBySourceRef(ctx, org, InboxSourceApproval, card.ID, time.Now().UTC().Unix())
		o.dispatchMailContinuation(ctx, org, apr)
	}
	return &apr, nil
}

// reviseUnifiedApproval implements Edit & Approve safely by superseding the
// prior pending approval and opening a new policy-reviewed pending revision.
func (o ops) reviseUnifiedApproval(ctx context.Context, in *ReviseUnifiedApprovalIn) (*UnifiedApproval, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || len(bytes.TrimSpace(in.Payload)) == 0 {
		return nil, zip.ErrBadRequest("payload is required to create a new approval revision")
	}
	existingCard, err := o.s.State.store.GetInboxCardByApprovalID(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mapStoreErr(err, "approval not found")
	}
	existingAppr, err := o.s.State.store.Approval(ctx, org, existingCard.ApprovalID)
	if err != nil {
		return nil, zip.Errorf(http.StatusConflict, "approval record not found")
	}
	if existingAppr.Status != approvalPending {
		return nil, zip.Errorf(http.StatusConflict, "only pending approvals can be revised")
	}

	actor, _, _, err := deriveUnifiedActor(ctx, existingCard.Scope, false)
	if err != nil {
		return nil, err
	}

	note := strings.TrimSpace(in.Note)
	if note == "" {
		note = "superseded by edited revision"
	}
	now := time.Now().UTC()
	won, err := o.s.State.store.CancelInboxDecision(ctx, org, existingCard.ID, existingAppr, actor, UnifiedApprovalSuperseded, note, now.UnixMilli())
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "supersede approval: %v", err)
	}
	if !won {
		return nil, zip.Errorf(http.StatusConflict, "approval was already resolved or superseded")
	}
	o.s.State.store.ResolveInboxItemBySourceRef(ctx, org, InboxSourceApproval, existingCard.ID, now.Unix())

	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = existingCard.Title
	}
	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		summary = existingCard.Summary
	}

	revised, _, err := o.createUnifiedApprovalCore(ctx, org, CreateUnifiedApprovalIn{
		Kind:     existingCard.Scope,
		Title:    title,
		Summary:  summary,
		Priority: InboxPriorityHigh,
		Target:   existingCard.TaskID,
		Payload:  in.Payload,
	}, nil, existingCard.ID, false)
	if err != nil {
		return nil, err
	}
	return &revised, nil
}

// cancelUnifiedApproval cancels a pending approval request (requester or signed org admin).
func (o ops) cancelUnifiedApproval(ctx context.Context, in *UnifiedApprovalRef) (*UnifiedApproval, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	card, err := o.s.State.store.GetInboxCardByApprovalID(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mapStoreErr(err, "approval not found")
	}
	appr, err := o.s.State.store.Approval(ctx, org, card.ApprovalID)
	if err != nil {
		return nil, zip.Errorf(http.StatusConflict, "approval record not found")
	}
	if appr.Status != approvalPending {
		return nil, zip.Errorf(http.StatusConflict, "approval is %s and cannot be canceled", appr.Status)
	}

	requester := strings.TrimPrefix(strings.TrimSpace(appr.Actor), "human:")
	var actor string
	if reqActor, _, _, derr := deriveUnifiedActor(ctx, card.Scope, false); derr == nil && requester != "" && strings.EqualFold(reqActor, requester) {
		actor = reqActor
	} else {
		checkAppr := appr
		checkAppr.Actor = ""
		who, ierr := inboxDecider(ctx, checkAppr)
		if ierr != nil {
			return nil, ierr
		}
		actor = who
	}

	now := time.Now().UTC()
	won, err := o.s.State.store.CancelInboxDecision(ctx, org, card.ID, appr, actor, UnifiedApprovalCanceled, "canceled", now.UnixMilli())
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cancel approval: %v", err)
	}
	if !won {
		return nil, zip.Errorf(http.StatusConflict, "approval was already resolved or canceled")
	}
	o.s.State.store.ResolveInboxItemBySourceRef(ctx, org, InboxSourceApproval, card.ID, now.Unix())

	updatedCard, err := o.s.State.store.GetInboxCard(ctx, org, card.ID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "reload canceled approval: %v", err)
	}
	uapr := o.inboxCardToUnifiedApproval(ctx, updatedCard)
	uapr.Status = UnifiedApprovalCanceled
	o.dispatchMailContinuation(ctx, org, uapr)
	return &uapr, nil
}

// consumeUnifiedApproval delegates directly to consumeInboxApproval so both
// /v1/inbox/approvals/:id/consume and /v1/autopilot/inbox/:id/consume share one
// atomic single-use approved -> consumed transaction in automations_approvals.
func (o ops) consumeUnifiedApproval(ctx context.Context, in *ConsumeUnifiedApprovalIn) (*UnifiedApprovalConsumeReceipt, error) {
	rec, err := o.consumeInboxApproval(ctx, &ConsumeInboxApprovalIn{
		ID:            strings.TrimSpace(in.ID),
		OrgID:         strings.TrimSpace(in.OrgID),
		Scope:         strings.TrimSpace(in.ActionScope),
		ParamsDigest:  strings.TrimSpace(in.ParamsDigest),
		PolicyVersion: in.PolicyVersion,
	})
	if err != nil {
		return nil, err
	}
	return &UnifiedApprovalConsumeReceipt{
		ApprovalID:       rec.ApprovalID,
		CardID:           rec.CardID,
		Org:              rec.Org,
		Kind:             rec.Scope,
		Status:           rec.Status,
		Requester:        rec.Requester,
		DecidedBy:        rec.DecidedBy,
		DecidedAt:        rec.DecidedAt,
		ConsumedBy:       rec.ConsumedBy,
		ConsumedAt:       rec.ConsumedAt,
		ParamsDigest:     rec.ParamsDigest,
		PolicyVersion:    rec.PolicyVersion,
		ReceiptHash:      rec.ReceiptHash,
		ReceiptSignature: rec.ReceiptSignature,
	}, nil
}
