package auto

// inbox_v1.go — Canonical /v1/inbox/* Unified Inbox projection surface and
// internal plane operations (`inbox_plane_emit_item`, `inbox_plane_create_approval`)
// hosted directly in apps/auto (HIP-1452). Approval handlers live in
// inbox_v1_approvals.go and item SQL storage lives in inbox_items_store.go.

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	InboxStateOpen     = "open"
	InboxStateSnoozed  = "snoozed"
	InboxStateResolved = "resolved"
	InboxStateArchived = "archived"

	InboxPriorityLow    = "low"
	InboxPriorityNormal = "normal"
	InboxPriorityHigh   = "high"
	InboxPriorityUrgent = "urgent"

	InboxSourceMail      = "mail"
	InboxSourceTransport = "transport"
	InboxSourceApproval  = "approval"
	InboxSourceAgent     = "agent"
	InboxSourceSystem    = "system"

	UnifiedApprovalPending    = "pending"
	UnifiedApprovalApproved   = "approved"
	UnifiedApprovalRejected   = "rejected"
	UnifiedApprovalCanceled   = "canceled"
	UnifiedApprovalSuperseded = "superseded"
	UnifiedApprovalExpired    = "expired"
	UnifiedApprovalConsumed   = "consumed"

	UnifiedRoleOrgAdmin   = "org_admin"
	UnifiedRoleSuperAdmin = "super_admin"

	unifiedInboxDefaultLimit = 50
	unifiedInboxMaxLimit     = 200
	unifiedSnoozeTTL         = time.Hour
)

var (
	validInboxStates = map[string]bool{
		InboxStateOpen: true, InboxStateSnoozed: true, InboxStateResolved: true, InboxStateArchived: true,
	}
	validInboxPriorities = map[string]bool{
		InboxPriorityLow: true, InboxPriorityNormal: true, InboxPriorityHigh: true, InboxPriorityUrgent: true,
	}
	validInboxSources = map[string]bool{
		InboxSourceMail: true, InboxSourceTransport: true, InboxSourceApproval: true, InboxSourceAgent: true, InboxSourceSystem: true,
	}
	validRequestExecutionClasses = map[string]bool{
		"cpu": true, "cuda": true, "rocm": true, "metal": true,
		"vulkan": true, "inference": true, "train": true,
	}
)

// UnifiedInboxItem is one normalized entry in an organization's Unified Inbox (HIP-1452).
type UnifiedInboxItem struct {
	ID           string          `json:"id"`
	Org          string          `json:"org"`
	Source       string          `json:"source"`
	SourceRef    string          `json:"source_ref,omitempty"`
	AccountID    string          `json:"account_id,omitempty"`
	ThreadID     string          `json:"thread_id,omitempty"`
	Title        string          `json:"title"`
	Preview      string          `json:"preview,omitempty"`
	Sender       string          `json:"sender,omitempty"`
	State        string          `json:"state"`
	Priority     string          `json:"priority"`
	Unread       bool            `json:"unread"`
	SnoozedUntil string          `json:"snoozed_until,omitempty"`
	AssignedTo   string          `json:"assigned_to,omitempty"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	CreatedAt    string          `json:"created_at"`
	UpdatedAt    string          `json:"updated_at"`
}

// UnifiedInboxCounts summarizes unread items, pending authoritative approvals, and urgent items.
type UnifiedInboxCounts struct {
	TotalUnread      int `json:"total_unread"`
	MailUnread       int `json:"mail_unread"`
	TransportUnread  int `json:"transport_unread"`
	PendingApprovals int `json:"pending_approvals"`
	Urgent           int `json:"urgent"`
}

// UnifiedApproval is the Unified Inbox projection over an authoritative HIP-1452
// approval record owned by apps/auto (automations_approvals + automations_inbox_cards).
type UnifiedApproval struct {
	ID                     string          `json:"id"`
	Org                    string          `json:"org"`
	InboxItemID            string          `json:"inbox_item_id,omitempty"`
	Kind                   string          `json:"kind"`
	Title                  string          `json:"title"`
	Summary                string          `json:"summary,omitempty"`
	Requester              string          `json:"requester,omitempty"`
	RequiredRole           string          `json:"required_role"`
	Target                 string          `json:"target,omitempty"`
	Payload                json.RawMessage `json:"payload,omitempty"`
	ParamsDigest           string          `json:"params_digest"`
	PolicyVersion          int64           `json:"policy_version"`
	Revision               int             `json:"revision,omitempty"`
	SupersedesID           string          `json:"supersedes_id,omitempty"`
	SupersededByID         string          `json:"superseded_by_id,omitempty"`
	Status                 string          `json:"status"`
	DecisionIdempotencyKey string          `json:"decision_idempotency_key,omitempty"`
	DecidedBy              string          `json:"decided_by,omitempty"`
	DecisionNote           string          `json:"decision_note,omitempty"`
	DecidedAt              string          `json:"decided_at,omitempty"`
	ReceiptHash            string          `json:"receipt_hash,omitempty"`
	IdempotentReplay       bool            `json:"idempotent_replay,omitempty"`
	ExpiresAt              string          `json:"expires_at"`
	CreatedAt              string          `json:"created_at"`
	UpdatedAt              string          `json:"updated_at"`
}

// UnifiedApprovalConsumeReceipt is the single-use consumption receipt returned by
// POST /v1/inbox/approvals/:id/consume.
type UnifiedApprovalConsumeReceipt struct {
	ApprovalID       string `json:"approval_id"`
	CardID           string `json:"card_id,omitempty"`
	Org              string `json:"org"`
	Kind             string `json:"kind"`
	Status           string `json:"status"`
	Requester        string `json:"requester,omitempty"`
	DecidedBy        string `json:"decided_by"`
	DecidedAt        string `json:"decided_at"`
	ConsumedBy       string `json:"consumed_by,omitempty"`
	ConsumedAt       string `json:"consumed_at"`
	ParamsDigest     string `json:"params_digest"`
	PolicyVersion    int64  `json:"policy_version"`
	ReceiptHash      string `json:"receipt_hash"`
	ReceiptSignature string `json:"receipt_signature,omitempty"`
}

// EmitInboxItemIn is the payload for creating or upserting a Unified Inbox item
// via POST /v1/inbox/items or plane op inbox_plane_emit_item.
type EmitInboxItemIn struct {
	Source     string          `json:"source" url:"-"`
	SourceRef  string          `json:"source_ref,omitempty" url:"-"`
	AccountID  string          `json:"account_id,omitempty" url:"-"`
	ThreadID   string          `json:"thread_id,omitempty" url:"-"`
	Title      string          `json:"title" url:"-"`
	Preview    string          `json:"preview,omitempty" url:"-"`
	Sender     string          `json:"sender,omitempty" url:"-"`
	State      string          `json:"state,omitempty" url:"-"`
	Priority   string          `json:"priority,omitempty" url:"-"`
	Unread     *bool           `json:"unread,omitempty" url:"-"`
	AssignedTo string          `json:"assigned_to,omitempty" url:"-"`
	Metadata   json.RawMessage `json:"metadata,omitempty" url:"-"`
}

// ListInboxItemsIn filters and paginates Unified Inbox items.
type ListInboxItemsIn struct {
	Source   string `json:"source,omitempty"`
	State    string `json:"state,omitempty"`
	Priority string `json:"priority,omitempty"`
	Unread   string `json:"unread,omitempty"`
	Q        string `json:"q,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Offset   int    `json:"offset,omitempty"`
}

// UnifiedInboxItemList is the response envelope for GET /v1/inbox/items.
type UnifiedInboxItemList struct {
	Data []UnifiedInboxItem `json:"data"`
}

// InboxItemRef addresses one Unified Inbox item by path ID.
type InboxItemRef struct {
	ID string `json:"id"`
}

// PatchInboxItemIn updates mutable fields on a Unified Inbox item.
type PatchInboxItemIn struct {
	ID         string  `json:"id"`
	Title      *string `json:"title,omitempty"`
	Preview    *string `json:"preview,omitempty"`
	State      *string `json:"state,omitempty"`
	Priority   *string `json:"priority,omitempty"`
	Unread     *bool   `json:"unread,omitempty"`
	AssignedTo *string `json:"assigned_to,omitempty"`
}

// SnoozeInboxItemIn snoozes a Unified Inbox item until an RFC3339 timestamp or duration.
type SnoozeInboxItemIn struct {
	ID              string `json:"id"`
	Until           string `json:"until,omitempty"`
	DurationSeconds int64  `json:"duration_seconds,omitempty"`
}

// ListUnifiedApprovalsIn filters org approval requests.
type ListUnifiedApprovalsIn struct {
	Status string `json:"status,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// UnifiedApprovalList is the response envelope for GET /v1/inbox/approvals.
type UnifiedApprovalList struct {
	Data []UnifiedApproval `json:"data"`
}

// CreateUnifiedApprovalIn creates a new HIP-1452 approval via POST /v1/inbox/approvals
// or plane op inbox_plane_create_approval. Requester and required_role are always
// derived server-side and never accepted from caller input.
type CreateUnifiedApprovalIn struct {
	Kind             string          `json:"kind" url:"-"`
	Title            string          `json:"title" url:"-"`
	Summary          string          `json:"summary,omitempty" url:"-"`
	Priority         string          `json:"priority,omitempty" url:"-"`
	AccountID        string          `json:"account_id,omitempty" url:"-"`
	ThreadID         string          `json:"thread_id,omitempty" url:"-"`
	Target           string          `json:"target,omitempty" url:"-"`
	Payload          json.RawMessage `json:"payload,omitempty" url:"-"`
	ExpiresAt        string          `json:"expires_at,omitempty" url:"-"`
	ExpiresInSeconds int64           `json:"expires_in_seconds,omitempty" url:"-"`
}

// UnifiedApprovalRef addresses one approval by path ID.
type UnifiedApprovalRef struct {
	ID string `json:"id"`
}

// DecideUnifiedApprovalIn records an atomic, idempotent approval decision per HIP-1452.
type DecideUnifiedApprovalIn struct {
	ID             string          `json:"id"`
	IdempotencyKey string          `json:"-" header:"Idempotency-Key"`
	Decision       string          `json:"decision"`
	ParamsDigest   string          `json:"params_digest"`
	PolicyVersion  int64           `json:"policy_version"`
	EditedPayload  json.RawMessage `json:"edited_payload,omitempty"`
	Note           string          `json:"note,omitempty"`
	Reason         string          `json:"reason,omitempty"`
}

// ReviseUnifiedApprovalIn submits an edited payload as a new policy-reviewed pending
// revision, superseding the prior pending approval without in-place mutation.
type ReviseUnifiedApprovalIn struct {
	ID      string          `json:"id"`
	Payload json.RawMessage `json:"payload"`
	Title   string          `json:"title,omitempty"`
	Summary string          `json:"summary,omitempty"`
	Note    string          `json:"note,omitempty"`
}

// ConsumeUnifiedApprovalIn atomically verifies and consumes an approved HIP-1452
// approval in automations_approvals (approved -> consumed).
type ConsumeUnifiedApprovalIn struct {
	ID            string `json:"id"`
	OrgID         string `json:"org_id,omitempty"`
	ActionScope   string `json:"action_scope"`
	ParamsDigest  string `json:"params_digest"`
	PolicyVersion int64  `json:"policy_version,omitempty"`
}

// CreateInboxRequestIn creates a cross-device hardware dispatch request backed by
// an authoritative HIP-1452 approval (`kind: "device_dispatch"`) and a projected
// Unified Inbox item (`source: "approval"`).
type CreateInboxRequestIn struct {
	Title                  string `json:"title"`
	Summary                string `json:"summary,omitempty"`
	SourceDeviceID         string `json:"source_device_id,omitempty"`
	SourceDeviceName       string `json:"source_device_name,omitempty"`
	TargetDeviceID         string `json:"target_device_id,omitempty"`
	RequiredArch           string `json:"required_arch,omitempty"`
	RequiredExecutionClass string `json:"required_execution_class,omitempty"`
	Command                string `json:"command,omitempty"`
	ScheduleAt             string `json:"schedule_at,omitempty"`
	Priority               string `json:"priority,omitempty"`
	ThreadID               string `json:"thread_id,omitempty"`
}

// CreateInboxRequestOut returns the projected Unified Inbox item and backing approval.
type CreateInboxRequestOut struct {
	Item     UnifiedInboxItem `json:"item"`
	Approval UnifiedApproval  `json:"approval"`
}

// UnifiedInboxOverviewCounts summarizes open items, unread items, pending approvals,
// and pending device requests.
type UnifiedInboxOverviewCounts struct {
	OpenItems             int `json:"open_items"`
	UnreadItems           int `json:"unread_items"`
	PendingApprovals      int `json:"pending_approvals"`
	PendingDeviceRequests int `json:"pending_device_requests"`
}

// UnifiedInboxOverview is the single-call Hanzo Inbox overview for the caller's org.
type UnifiedInboxOverview struct {
	Counts    UnifiedInboxOverviewCounts `json:"counts"`
	Items     []UnifiedInboxItem         `json:"items"`
	Approvals []UnifiedApproval          `json:"approvals"`
}

func mountUnifiedInboxRoutes(app cloud.Router, o ops) {
	ig := app.Group("/v1/inbox")

	ig.Get("/counts", o.getUnifiedInboxCounts)
	ig.Get("/overview", o.getUnifiedInboxOverview)

	ig.Get("/items", o.listUnifiedInboxItems)
	ig.Post("/items", o.createUnifiedInboxItem, zip.WithStatus(http.StatusCreated))
	ig.Get("/items/:id", o.getUnifiedInboxItem)
	ig.Patch("/items/:id", o.patchUnifiedInboxItem)
	ig.Post("/items/:id/snooze", o.snoozeUnifiedInboxItem)
	ig.Post("/items/:id/resolve", o.resolveUnifiedInboxItem)

	ig.Post("/requests", o.createUnifiedInboxRequest, zip.WithStatus(http.StatusCreated))

	ig.Get("/approvals", o.listUnifiedApprovals)
	ig.Post("/approvals", o.createUnifiedApproval, zip.WithStatus(http.StatusCreated))
	ig.Get("/approvals/:id", o.getUnifiedApproval)
	ig.Post("/approvals/:id/decide", o.decideUnifiedApproval)
	ig.Post("/approvals/:id/revise", o.reviseUnifiedApproval, zip.WithStatus(http.StatusCreated))
	ig.Post("/approvals/:id/cancel", o.cancelUnifiedApproval)
	ig.Post("/approvals/:id/consume", o.consumeUnifiedApproval)
}

func unifiedInboxOrg(ctx context.Context) (string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", zip.ErrUnauthorized("inbox: a validated principal with an org scope is required")
	}
	return org, nil
}

// ── Internal Plane Operations ─────────────────────────────────────────────────

// planeEmitInboxItem handles internal peer calls to inbox_plane_emit_item
// (POST /inbox/items/emit), replacing INC apps/inbox's plane emitter.
func (o ops) planeEmitInboxItem(ctx context.Context, in *EmitInboxItemIn) (*UnifiedInboxItem, error) {
	org, ok := cloud.Tenant(ctx)
	if !ok {
		return nil, zip.ErrUnauthorized("inbox: org tenant required")
	}
	if in == nil {
		return nil, zip.ErrBadRequest("inbox item payload is required")
	}
	if in.Source != "" && !validInboxSources[in.Source] {
		return nil, zip.ErrBadRequest("invalid source")
	}
	if in.State != "" && !validInboxStates[in.State] {
		return nil, zip.ErrBadRequest("invalid state")
	}
	if in.Priority != "" && !validInboxPriorities[in.Priority] {
		return nil, zip.ErrBadRequest("invalid priority")
	}
	it, err := o.s.State.store.UpsertInboxItem(ctx, org, *in, time.Now().UTC().Unix())
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "inbox: %v", err)
	}
	return &it, nil
}

// planeCreateUnifiedApproval handles internal peer calls to
// inbox_plane_create_approval (POST /inbox/approvals/create), creating an
// authoritative HIP-1452 approval in automations_approvals and projecting it
// into Unified Inbox.
func (o ops) planeCreateUnifiedApproval(ctx context.Context, in *CreateUnifiedApprovalIn) (*UnifiedApproval, error) {
	org, ok := cloud.Tenant(ctx)
	if !ok {
		return nil, zip.ErrUnauthorized("inbox: org tenant required")
	}
	if in == nil {
		return nil, zip.ErrBadRequest("approval payload is required")
	}
	apr, _, err := o.createUnifiedApprovalCore(ctx, org, *in, nil, "", true)
	if err != nil {
		return nil, err
	}
	return &apr, nil
}

// ── HTTP /v1/inbox/{counts,overview,items*,requests} Typed Operations ─────────

// getUnifiedInboxCounts returns live unread, pending authoritative approval, and urgent counts.
func (o ops) getUnifiedInboxCounts(ctx context.Context, _ *cloud.Unit) (*UnifiedInboxCounts, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	c, err := o.s.State.store.InboxItemCounts(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "inbox counts unavailable: %v", err)
	}
	cards, err := o.s.State.store.ListInboxCards(ctx, []string{org}, inboxFilter{
		Type:   CardTypeDecision,
		Status: CardStatusNeedsYou,
		Limit:  unifiedInboxMaxLimit,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "inbox approvals unavailable: %v", err)
	}
	c.PendingApprovals = len(cards)
	return &c, nil
}

// getUnifiedInboxOverview returns a single-call Hanzo Inbox overview with counts, items, and approvals.
func (o ops) getUnifiedInboxOverview(ctx context.Context, _ *cloud.Unit) (*UnifiedInboxOverview, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	openItems, unreadItems, err := o.s.State.store.InboxOverviewCounts(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "inbox overview counts unavailable: %v", err)
	}
	items, err := o.s.State.store.ListInboxItems(ctx, org, unifiedItemFilter{Limit: unifiedInboxMaxLimit})
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "inbox overview items unavailable: %v", err)
	}
	cards, err := o.s.State.store.ListInboxCards(ctx, []string{org}, inboxFilter{
		Type:  CardTypeDecision,
		Limit: unifiedInboxMaxLimit,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "inbox overview approvals unavailable: %v", err)
	}
	approvals := make([]UnifiedApproval, 0, len(cards))
	pendingApprovals := 0
	pendingDeviceRequests := 0
	for _, card := range cards {
		apr := o.inboxCardToUnifiedApproval(ctx, card)
		approvals = append(approvals, apr)
		if apr.Status == UnifiedApprovalPending {
			pendingApprovals++
			if apr.Kind == ScopeDeviceDispatch {
				pendingDeviceRequests++
			}
		}
	}
	return &UnifiedInboxOverview{
		Counts: UnifiedInboxOverviewCounts{
			OpenItems:             openItems,
			UnreadItems:           unreadItems,
			PendingApprovals:      pendingApprovals,
			PendingDeviceRequests: pendingDeviceRequests,
		},
		Items:     items,
		Approvals: approvals,
	}, nil
}

// listUnifiedInboxItems returns filtered, paginated Unified Inbox items for the caller's org.
func (o ops) listUnifiedInboxItems(ctx context.Context, in *ListInboxItemsIn) (*UnifiedInboxItemList, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	f := unifiedItemFilter{
		Source:   strings.TrimSpace(in.Source),
		State:    strings.TrimSpace(in.State),
		Priority: strings.TrimSpace(in.Priority),
		Query:    strings.TrimSpace(in.Q),
		Limit:    in.Limit,
		Offset:   in.Offset,
	}
	if f.Source != "" && !validInboxSources[f.Source] {
		return nil, zip.ErrBadRequest("invalid source filter")
	}
	if f.State != "" && !validInboxStates[f.State] {
		return nil, zip.ErrBadRequest("invalid state filter")
	}
	if f.Priority != "" && !validInboxPriorities[f.Priority] {
		return nil, zip.ErrBadRequest("invalid priority filter")
	}
	if u := strings.TrimSpace(in.Unread); u != "" {
		b, err := strconv.ParseBool(u)
		if err != nil {
			return nil, zip.ErrBadRequest("unread must be true or false")
		}
		f.Unread = &b
	}
	items, err := o.s.State.store.ListInboxItems(ctx, org, f)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "list inbox items: %v", err)
	}
	return &UnifiedInboxItemList{Data: items}, nil
}

// createUnifiedInboxItem ingests a new item into the caller's org Unified Inbox.
func (o ops) createUnifiedInboxItem(ctx context.Context, in *EmitInboxItemIn) (*UnifiedInboxItem, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || strings.TrimSpace(in.Title) == "" {
		return nil, zip.ErrBadRequest("title is required")
	}
	if in.Source != "" && !validInboxSources[in.Source] {
		return nil, zip.ErrBadRequest("invalid source")
	}
	if in.State != "" && !validInboxStates[in.State] {
		return nil, zip.ErrBadRequest("invalid state")
	}
	if in.Priority != "" && !validInboxPriorities[in.Priority] {
		return nil, zip.ErrBadRequest("invalid priority")
	}
	it, err := o.s.State.store.UpsertInboxItem(ctx, org, *in, time.Now().UTC().Unix())
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "create inbox item: %v", err)
	}
	return &it, nil
}

// getUnifiedInboxItem returns a single Unified Inbox item by ID.
func (o ops) getUnifiedInboxItem(ctx context.Context, in *InboxItemRef) (*UnifiedInboxItem, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	it, err := o.s.State.store.GetInboxItem(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mapStoreErr(err, "inbox item not found")
	}
	return &it, nil
}

// patchUnifiedInboxItem updates mutable fields on a Unified Inbox item.
func (o ops) patchUnifiedInboxItem(ctx context.Context, in *PatchInboxItemIn) (*UnifiedInboxItem, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	if in.State != nil && !validInboxStates[*in.State] {
		return nil, zip.ErrBadRequest("invalid state")
	}
	if in.Priority != nil && !validInboxPriorities[*in.Priority] {
		return nil, zip.ErrBadRequest("invalid priority")
	}
	it, err := o.s.State.store.PatchInboxItem(ctx, org, strings.TrimSpace(in.ID), unifiedItemPatch{
		Title:      in.Title,
		Preview:    in.Preview,
		State:      in.State,
		Priority:   in.Priority,
		Unread:     in.Unread,
		AssignedTo: in.AssignedTo,
	}, time.Now().UTC().Unix())
	if err != nil {
		return nil, mapStoreErr(err, "inbox item not found")
	}
	return &it, nil
}

// snoozeUnifiedInboxItem sets an inbox item's state to snoozed until the requested deadline.
func (o ops) snoozeUnifiedInboxItem(ctx context.Context, in *SnoozeInboxItemIn) (*UnifiedInboxItem, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	nowSec := time.Now().UTC().Unix()
	until := nowSec + int64(unifiedSnoozeTTL/time.Second)
	if strings.TrimSpace(in.Until) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(in.Until))
		if err != nil {
			return nil, zip.ErrBadRequest("until must be an RFC3339 timestamp")
		}
		until = t.UTC().Unix()
	} else if in.DurationSeconds > 0 {
		until = nowSec + in.DurationSeconds
	}
	it, err := o.s.State.store.SnoozeInboxItem(ctx, org, strings.TrimSpace(in.ID), until, nowSec)
	if err != nil {
		return nil, mapStoreErr(err, "inbox item not found")
	}
	return &it, nil
}

// resolveUnifiedInboxItem marks a Unified Inbox item resolved and read.
func (o ops) resolveUnifiedInboxItem(ctx context.Context, in *InboxItemRef) (*UnifiedInboxItem, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	it, err := o.s.State.store.ResolveInboxItem(ctx, org, strings.TrimSpace(in.ID), time.Now().UTC().Unix())
	if err != nil {
		return nil, mapStoreErr(err, "inbox item not found")
	}
	return &it, nil
}

func validateInboxReqText(name, raw string, maxLen int, allowNewlines bool) (string, error) {
	v := strings.TrimSpace(raw)
	if len(v) > maxLen {
		return "", zip.ErrBadRequest(name + " is too long")
	}
	for _, r := range v {
		if r == 0 || (unicode.IsControl(r) && !(allowNewlines && (r == '\n' || r == '\r' || r == '\t'))) {
			return "", zip.ErrBadRequest(name + " contains invalid control characters")
		}
	}
	return v, nil
}

// createUnifiedInboxRequest creates a cross-device hardware dispatch approval
// (`kind: "device_dispatch"`) and projects a linked Unified Inbox item.
func (o ops) createUnifiedInboxRequest(ctx context.Context, in *CreateInboxRequestIn) (*CreateInboxRequestOut, error) {
	org, err := unifiedInboxOrg(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	title, err := validateInboxReqText("title", in.Title, 200, false)
	if err != nil {
		return nil, err
	}
	if title == "" {
		return nil, zip.ErrBadRequest("title is required")
	}
	summary, err := validateInboxReqText("summary", in.Summary, 2000, true)
	if err != nil {
		return nil, err
	}
	sourceDeviceID, err := validateInboxReqText("source_device_id", in.SourceDeviceID, 128, false)
	if err != nil {
		return nil, err
	}
	sourceDeviceName, err := validateInboxReqText("source_device_name", in.SourceDeviceName, 128, false)
	if err != nil {
		return nil, err
	}
	targetDeviceID, err := validateInboxReqText("target_device_id", in.TargetDeviceID, 128, false)
	if err != nil {
		return nil, err
	}
	requiredArch, err := validateInboxReqText("required_arch", in.RequiredArch, 64, false)
	if err != nil {
		return nil, err
	}
	requiredExecClass, err := validateInboxReqText("required_execution_class", in.RequiredExecutionClass, 32, false)
	if err != nil {
		return nil, err
	}
	requiredExecClass = strings.ToLower(requiredExecClass)
	if requiredExecClass != "" && !validRequestExecutionClasses[requiredExecClass] {
		return nil, zip.ErrBadRequest("required_execution_class must be one of cpu, cuda, rocm, metal, vulkan, inference, train")
	}
	command, err := validateInboxReqText("command", in.Command, 4096, true)
	if err != nil {
		return nil, err
	}
	scheduleAt, err := validateInboxReqText("schedule_at", in.ScheduleAt, 64, false)
	if err != nil {
		return nil, err
	}
	if scheduleAt != "" {
		t, err := time.Parse(time.RFC3339, scheduleAt)
		if err != nil {
			return nil, zip.ErrBadRequest("schedule_at must be an RFC3339 timestamp")
		}
		scheduleAt = t.UTC().Format(time.RFC3339)
	}
	priority := strings.ToLower(strings.TrimSpace(in.Priority))
	if priority == "" {
		priority = InboxPriorityHigh
	}
	if !validInboxPriorities[priority] {
		return nil, zip.ErrBadRequest("invalid priority")
	}
	threadID, err := validateInboxReqText("thread_id", in.ThreadID, 128, false)
	if err != nil {
		return nil, err
	}

	reqMeta := map[string]any{
		"request_kind":             ScopeDeviceDispatch,
		"source_device_id":         sourceDeviceID,
		"source_device_name":       sourceDeviceName,
		"target_device_id":         targetDeviceID,
		"required_arch":            requiredArch,
		"required_execution_class": requiredExecClass,
		"command":                  command,
		"schedule_at":              scheduleAt,
	}
	payloadJSON, _ := json.Marshal(reqMeta)

	apr, item, err := o.createUnifiedApprovalCore(ctx, org, CreateUnifiedApprovalIn{
		Kind:     ScopeDeviceDispatch,
		Title:    title,
		Summary:  summary,
		Priority: priority,
		ThreadID: threadID,
		Target:   targetDeviceID,
		Payload:  payloadJSON,
	}, reqMeta, "", false)
	if err != nil {
		return nil, err
	}
	return &CreateInboxRequestOut{Item: item, Approval: apr}, nil
}
