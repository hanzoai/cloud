package auto

// inbox_store.go — Durable SQL storage for Inbox cards and task continuations,
// extending the existing automations database (automations_approvals,
// automations_runs, automations_jobs, automations_flows) with zero parallel
// approval store. Every table and index leads with org for tenant isolation
// across both SQLite and PostgreSQL (sdk/dialect).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/mint"
)

// migrateInbox creates the Inbox attention card and durable task continuation
// tables inside the automations store migration.
func migrateInbox(ctx context.Context, tx *sql.Tx) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS automations_inbox_cards (
  id                 TEXT PRIMARY KEY,
  org                TEXT NOT NULL,
  workspace          TEXT NOT NULL DEFAULT '',
  owner              TEXT NOT NULL DEFAULT '',
  type               TEXT NOT NULL,
  title              TEXT NOT NULL DEFAULT '',
  summary            TEXT NOT NULL DEFAULT '',
  agent              TEXT NOT NULL DEFAULT '',
  session_id         TEXT NOT NULL DEFAULT '',
  task_id            TEXT NOT NULL DEFAULT '',
  workflow_run_id    TEXT NOT NULL DEFAULT '',
  approval_id        TEXT NOT NULL DEFAULT '',
  evidence_json      TEXT NOT NULL DEFAULT '[]',
  recommended_action TEXT NOT NULL DEFAULT '',
  why                TEXT NOT NULL DEFAULT '',
  scope              TEXT NOT NULL DEFAULT '',
  status             TEXT NOT NULL DEFAULT 'needs_you',
  resolution         TEXT NOT NULL DEFAULT '',
  params_digest      TEXT NOT NULL DEFAULT '',
  policy_version     BIGINT NOT NULL DEFAULT 0,
  expires_at         BIGINT NOT NULL DEFAULT 0,
  decided_by         TEXT NOT NULL DEFAULT '',
  decided_at         BIGINT NOT NULL DEFAULT 0,
  read_at            BIGINT NOT NULL DEFAULT 0,
  receipt_card_id    TEXT NOT NULL DEFAULT '',
  build_job_id       TEXT NOT NULL DEFAULT '',
  build_receipt_json TEXT NOT NULL DEFAULT '',
  priority           BIGINT NOT NULL DEFAULT 0,
  created_at         BIGINT NOT NULL,
  updated_at         BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_auto_inbox_org_status    ON automations_inbox_cards(org, status, priority DESC, created_at DESC);
CREATE INDEX IF NOT EXISTS ix_auto_inbox_org_type      ON automations_inbox_cards(org, type, created_at DESC);
CREATE INDEX IF NOT EXISTS ix_auto_inbox_org_task      ON automations_inbox_cards(org, task_id, created_at DESC);
CREATE INDEX IF NOT EXISTS ix_auto_inbox_org_approval  ON automations_inbox_cards(org, approval_id);

CREATE TABLE IF NOT EXISTS automations_task_continuations (
  org                TEXT NOT NULL,
  card_id            TEXT NOT NULL,
  task_id            TEXT NOT NULL,
  workspace          TEXT NOT NULL DEFAULT '',
  owner              TEXT NOT NULL DEFAULT '',
  session_id         TEXT NOT NULL DEFAULT '',
  workflow_run_id    TEXT NOT NULL DEFAULT '',
  approval_id        TEXT NOT NULL,
  scope              TEXT NOT NULL,
  status             TEXT NOT NULL DEFAULT 'paused',
  continuation_json  TEXT NOT NULL,
  dispatch_claimed   BIGINT NOT NULL DEFAULT 0,
  build_job_id       TEXT NOT NULL DEFAULT '',
  build_receipt_json TEXT NOT NULL DEFAULT '',
  error              TEXT NOT NULL DEFAULT '',
  resumed_at         BIGINT NOT NULL DEFAULT 0,
  created_at         BIGINT NOT NULL,
  updated_at         BIGINT NOT NULL,
  PRIMARY KEY (org, card_id)
);
CREATE INDEX IF NOT EXISTS ix_auto_cont_org_task   ON automations_task_continuations(org, task_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS ix_auto_cont_org_status ON automations_task_continuations(org, status, updated_at DESC);

CREATE TABLE IF NOT EXISTS automations_inbox_items (
  id            TEXT PRIMARY KEY,
  org           TEXT NOT NULL,
  source        TEXT NOT NULL,
  source_ref    TEXT NOT NULL DEFAULT '',
  account_id    TEXT NOT NULL DEFAULT '',
  thread_id     TEXT NOT NULL DEFAULT '',
  title         TEXT NOT NULL DEFAULT '',
  preview       TEXT NOT NULL DEFAULT '',
  sender        TEXT NOT NULL DEFAULT '',
  state         TEXT NOT NULL DEFAULT 'open',
  priority      TEXT NOT NULL DEFAULT 'normal',
  unread        BIGINT NOT NULL DEFAULT 1,
  snoozed_until BIGINT NOT NULL DEFAULT 0,
  assigned_to   TEXT NOT NULL DEFAULT '',
  metadata      TEXT NOT NULL DEFAULT '{}',
  created_at    BIGINT NOT NULL,
  updated_at    BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_auto_inbox_items_org_state    ON automations_inbox_items(org, state, updated_at);
CREATE INDEX IF NOT EXISTS ix_auto_inbox_items_org_source   ON automations_inbox_items(org, source, state);
CREATE INDEX IF NOT EXISTS ix_auto_inbox_items_org_unread   ON automations_inbox_items(org, unread, state);
CREATE INDEX IF NOT EXISTS ix_auto_inbox_items_org_priority ON automations_inbox_items(org, priority, state);
CREATE UNIQUE INDEX IF NOT EXISTS ux_auto_inbox_items_source_ref ON automations_inbox_items(org, source, source_ref) WHERE source_ref <> '';
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("inbox migrate: %w", err)
	}
	return nil
}

type inboxCardRow struct {
	ID                string
	Org               string
	Workspace         string
	Owner             string
	Type              string
	Title             string
	Summary           string
	Agent             string
	SessionID         string
	TaskID            string
	WorkflowRunID     string
	ApprovalID        string
	EvidenceJSON      string
	RecommendedAction string
	Why               string
	Scope             string
	Status            string
	Resolution        string
	ParamsDigest      string
	PolicyVersion     int64
	ExpiresAt         int64
	DecidedBy         string
	DecidedAt         int64
	ReadAt            int64
	ReceiptCardID     string
	BuildJobID        string
	BuildReceiptJSON  string
	Priority          int
	CreatedAt         int64
	UpdatedAt         int64
}

type taskContinuationRow struct {
	Org              string
	CardID           string
	TaskID           string
	Workspace        string
	Owner            string
	SessionID        string
	WorkflowRunID    string
	ApprovalID       string
	Scope            string
	Status           string
	ContinuationJSON string
	DispatchClaimed  int64
	BuildJobID       string
	BuildReceiptJSON string
	Error            string
	ResumedAt        int64
	CreatedAt        int64
	UpdatedAt        int64
}

const inboxCardCols = `id,org,workspace,owner,type,title,summary,agent,session_id,task_id,workflow_run_id,approval_id,evidence_json,recommended_action,why,scope,status,resolution,params_digest,policy_version,expires_at,decided_by,decided_at,read_at,receipt_card_id,build_job_id,build_receipt_json,priority,created_at,updated_at`

const continuationCols = `org,card_id,task_id,workspace,owner,session_id,workflow_run_id,approval_id,scope,status,continuation_json,dispatch_claimed,build_job_id,build_receipt_json,error,resumed_at,created_at,updated_at`

func scanInboxCard(sc interface{ Scan(...any) error }) (inboxCardRow, error) {
	var r inboxCardRow
	err := sc.Scan(
		&r.ID, &r.Org, &r.Workspace, &r.Owner, &r.Type, &r.Title, &r.Summary,
		&r.Agent, &r.SessionID, &r.TaskID, &r.WorkflowRunID, &r.ApprovalID,
		&r.EvidenceJSON, &r.RecommendedAction, &r.Why, &r.Scope, &r.Status,
		&r.Resolution, &r.ParamsDigest, &r.PolicyVersion, &r.ExpiresAt,
		&r.DecidedBy, &r.DecidedAt, &r.ReadAt, &r.ReceiptCardID, &r.BuildJobID,
		&r.BuildReceiptJSON, &r.Priority, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return inboxCardRow{}, errNotFound
	}
	if err != nil {
		return inboxCardRow{}, fmt.Errorf("scan inbox card: %w", err)
	}
	return r, nil
}

func scanContinuation(sc interface{ Scan(...any) error }) (taskContinuationRow, error) {
	var r taskContinuationRow
	err := sc.Scan(
		&r.Org, &r.CardID, &r.TaskID, &r.Workspace, &r.Owner, &r.SessionID,
		&r.WorkflowRunID, &r.ApprovalID, &r.Scope, &r.Status, &r.ContinuationJSON,
		&r.DispatchClaimed, &r.BuildJobID, &r.BuildReceiptJSON, &r.Error,
		&r.ResumedAt, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return taskContinuationRow{}, errNotFound
	}
	if err != nil {
		return taskContinuationRow{}, fmt.Errorf("scan task continuation: %w", err)
	}
	return r, nil
}

func (r inboxCardRow) toView() InboxCard {
	ev := []EvidenceItem{}
	if r.EvidenceJSON != "" {
		_ = json.Unmarshal([]byte(r.EvidenceJSON), &ev)
	}
	if ev == nil {
		ev = []EvidenceItem{}
	}
	var receipt *FactoryBuildReceipt
	if r.BuildReceiptJSON != "" {
		var br FactoryBuildReceipt
		if json.Unmarshal([]byte(r.BuildReceiptJSON), &br) == nil && br.BuildJobID != "" {
			receipt = &br
		}
	}
	return InboxCard{
		ID:                r.ID,
		Type:              r.Type,
		Title:             r.Title,
		Summary:           r.Summary,
		Agent:             r.Agent,
		Org:               r.Org,
		Workspace:         r.Workspace,
		SessionID:         r.SessionID,
		TaskID:            r.TaskID,
		WorkflowRunID:     r.WorkflowRunID,
		ApprovalID:        r.ApprovalID,
		Evidence:          ev,
		RecommendedAction: r.RecommendedAction,
		Why:               r.Why,
		Scope:             r.Scope,
		Status:            r.Status,
		Resolution:        r.Resolution,
		ParamsDigest:      r.ParamsDigest,
		PolicyVersion:     r.PolicyVersion,
		ExpiresAt:         formatMillisRFC3339(r.ExpiresAt),
		DecidedBy:         r.DecidedBy,
		DecidedAt:         formatMillisRFC3339(r.DecidedAt),
		ReadAt:            formatMillisRFC3339(r.ReadAt),
		ReceiptCardID:     r.ReceiptCardID,
		BuildReceipt:      receipt,
		CreatedAt:         formatMillisRFC3339(r.CreatedAt),
		UpdatedAt:         formatMillisRFC3339(r.UpdatedAt),
	}
}

func (r taskContinuationRow) toView() TaskContinuationView {
	var payload ContinuationPayload
	if r.ContinuationJSON != "" {
		_ = json.Unmarshal([]byte(r.ContinuationJSON), &payload)
	}
	var receipt *FactoryBuildReceipt
	if r.BuildReceiptJSON != "" {
		var br FactoryBuildReceipt
		if json.Unmarshal([]byte(r.BuildReceiptJSON), &br) == nil && br.BuildJobID != "" {
			receipt = &br
		}
	}
	return TaskContinuationView{
		TaskID:        r.TaskID,
		Org:           r.Org,
		Workspace:     r.Workspace,
		SessionID:     r.SessionID,
		WorkflowRunID: r.WorkflowRunID,
		CardID:        r.CardID,
		ApprovalID:    r.ApprovalID,
		Scope:         r.Scope,
		Status:        r.Status,
		Continuation:  payload,
		BuildReceipt:  receipt,
		Error:         r.Error,
		ResumedAt:     formatMillisRFC3339(r.ResumedAt),
		CreatedAt:     formatMillisRFC3339(r.CreatedAt),
		UpdatedAt:     formatMillisRFC3339(r.UpdatedAt),
	}
}

// CreateInboxCard persists an Inbox card. When appr and cont are provided
// (decision card), the authoritative automations_approvals row, the decision
// card, and the durable paused task continuation commit atomically in ONE
// transaction so a restart never sees a half-paused task or orphan decision.
func (s *Store) CreateInboxCard(ctx context.Context, card inboxCardRow, appr *Approval, cont *taskContinuationRow) (inboxCardRow, error) {
	if err := dialect.Text(card.Org, card.Workspace, card.Owner, card.Title, card.Summary, card.Agent, card.SessionID, card.TaskID, card.WorkflowRunID, card.RecommendedAction, card.Why, card.Scope, card.EvidenceJSON); err != nil {
		return inboxCardRow{}, fmt.Errorf("create inbox card: %w", err)
	}
	if card.ID == "" {
		card.ID = mint.ID("card")
	}
	now := time.Now().UnixMilli()
	if card.CreatedAt == 0 {
		card.CreatedAt = now
	}
	if card.UpdatedAt == 0 {
		card.UpdatedAt = card.CreatedAt
	}
	if card.EvidenceJSON == "" {
		card.EvidenceJSON = "[]"
	}
	card.Priority = cardPriority(card.Type, card.Status)

	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return inboxCardRow{}, fmt.Errorf("create inbox card begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if appr != nil {
		if err := dialect.Text(appr.Actor, appr.Approver, appr.Reason, appr.Target, appr.Step, appr.Params); err != nil {
			return inboxCardRow{}, fmt.Errorf("create inbox approval: %w", err)
		}
		if appr.ID == "" {
			appr.ID = mint.ID("appr")
		}
		appr.Status = approvalPending
		if appr.Created == 0 {
			appr.Created = card.CreatedAt
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO automations_approvals (`+approvalCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`,
			appr.ID, appr.Org, appr.RunID, appr.Step, appr.Operation, appr.Actor, appr.Target,
			appr.ParamsDigest, appr.PolicyVersion, appr.Approver, appr.Reason, appr.Status,
			"", appr.Created, appr.ExpiresAt, int64(0), "", appr.Params, "", int64(0), "",
		); err != nil {
			return inboxCardRow{}, fmt.Errorf("insert approval: %w", err)
		}
		card.ApprovalID = appr.ID
		card.ParamsDigest = appr.ParamsDigest
		card.PolicyVersion = appr.PolicyVersion
		card.ExpiresAt = appr.ExpiresAt
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO automations_inbox_cards (`+inboxCardCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30)`,
		card.ID, card.Org, card.Workspace, card.Owner, card.Type, card.Title, card.Summary,
		card.Agent, card.SessionID, card.TaskID, card.WorkflowRunID, card.ApprovalID,
		card.EvidenceJSON, card.RecommendedAction, card.Why, card.Scope, card.Status,
		card.Resolution, card.ParamsDigest, card.PolicyVersion, card.ExpiresAt,
		card.DecidedBy, card.DecidedAt, card.ReadAt, card.ReceiptCardID, card.BuildJobID,
		card.BuildReceiptJSON, card.Priority, card.CreatedAt, card.UpdatedAt,
	); err != nil {
		return inboxCardRow{}, fmt.Errorf("insert inbox card: %w", err)
	}

	if cont != nil {
		if err := dialect.Text(cont.Org, cont.TaskID, cont.Workspace, cont.Owner, cont.SessionID, cont.WorkflowRunID, cont.Scope, cont.ContinuationJSON); err != nil {
			return inboxCardRow{}, fmt.Errorf("create task continuation: %w", err)
		}
		cont.CardID = card.ID
		cont.ApprovalID = card.ApprovalID
		cont.Status = TaskStatusPaused
		if cont.CreatedAt == 0 {
			cont.CreatedAt = card.CreatedAt
		}
		cont.UpdatedAt = card.UpdatedAt
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO automations_task_continuations (`+continuationCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
			cont.Org, cont.CardID, cont.TaskID, cont.Workspace, cont.Owner, cont.SessionID,
			cont.WorkflowRunID, cont.ApprovalID, cont.Scope, cont.Status, cont.ContinuationJSON,
			int64(0), "", "", "", int64(0), cont.CreatedAt, cont.UpdatedAt,
		); err != nil {
			return inboxCardRow{}, fmt.Errorf("insert task continuation: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return inboxCardRow{}, fmt.Errorf("create inbox card commit: %w", err)
	}
	return card, nil
}

// GetInboxCard reads one Inbox card scoped strictly to org.
func (s *Store) GetInboxCard(ctx context.Context, org, id string) (inboxCardRow, error) {
	return scanInboxCard(s.db.QueryRowContext(ctx,
		`SELECT `+inboxCardCols+` FROM automations_inbox_cards WHERE org=$1 AND id=$2`, org, id))
}

// inboxFilter narrows Inbox card queries.
type inboxFilter struct {
	Type          string
	Status        string
	Workspace     string
	Agent         string
	SessionID     string
	TaskID        string
	WorkflowRunID string
	Limit         int
}

// ListInboxCards returns prioritized Inbox cards across the caller's authorized orgs.
func (s *Store) ListInboxCards(ctx context.Context, orgs []string, f inboxFilter) ([]inboxCardRow, error) {
	if len(orgs) == 0 {
		return nil, nil
	}
	where, args, next := orgInClause("org", orgs, 1)
	conds := []string{where}
	if f.Type != "" {
		conds = append(conds, fmt.Sprintf("type=$%d", next))
		args = append(args, f.Type)
		next++
	}
	if f.Status != "" {
		conds = append(conds, fmt.Sprintf("status=$%d", next))
		args = append(args, f.Status)
		next++
	}
	if f.Workspace != "" {
		conds = append(conds, fmt.Sprintf("workspace=$%d", next))
		args = append(args, f.Workspace)
		next++
	}
	if f.Agent != "" {
		conds = append(conds, fmt.Sprintf("agent=$%d", next))
		args = append(args, f.Agent)
		next++
	}
	if f.SessionID != "" {
		conds = append(conds, fmt.Sprintf("session_id=$%d", next))
		args = append(args, f.SessionID)
		next++
	}
	if f.TaskID != "" {
		conds = append(conds, fmt.Sprintf("task_id=$%d", next))
		args = append(args, f.TaskID)
		next++
	}
	if f.WorkflowRunID != "" {
		conds = append(conds, fmt.Sprintf("workflow_run_id=$%d", next))
		args = append(args, f.WorkflowRunID)
		next++
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	args = append(args, limit)
	q := `SELECT ` + inboxCardCols + ` FROM automations_inbox_cards WHERE ` + strings.Join(conds, " AND ") +
		` ORDER BY priority DESC, created_at DESC, id DESC LIMIT $` + strconv.Itoa(next)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list inbox cards: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []inboxCardRow
	for rows.Next() {
		r, err := scanInboxCard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetTaskContinuation reads the most recent durable continuation for (org, taskID).
func (s *Store) GetTaskContinuation(ctx context.Context, org, taskID string) (taskContinuationRow, error) {
	return scanContinuation(s.db.QueryRowContext(ctx,
		`SELECT `+continuationCols+` FROM automations_task_continuations WHERE org=$1 AND task_id=$2 ORDER BY updated_at DESC, card_id DESC LIMIT 1`,
		org, taskID))
}

// GetTaskContinuationByCard reads the durable continuation bound to (org, cardID).
func (s *Store) GetTaskContinuationByCard(ctx context.Context, org, cardID string) (taskContinuationRow, error) {
	return scanContinuation(s.db.QueryRowContext(ctx,
		`SELECT `+continuationCols+` FROM automations_task_continuations WHERE org=$1 AND card_id=$2`,
		org, cardID))
}

// ClaimDecisionApproval atomically transitions an open approval in
// automations_approvals from pending → approved and claims exactly-once task
// resumption + Factory build dispatch in a single write transaction.
//
// Returns won=true ONLY for the single caller that flipped the approval row;
// concurrent or duplicate Approve calls receive won=false and must not dispatch
// a second Factory build.
func (s *Store) ClaimDecisionApproval(ctx context.Context, org, cardID string, appr Approval, who, note string, now, policy int64, digest string) (bool, error) {
	if err := dialect.Text(who, note); err != nil {
		return false, fmt.Errorf("claim decision approval: %w", err)
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, fmt.Errorf("claim decision begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE automations_approvals SET status='approved', decided_by=$1, decided_at=$2, note=$3
WHERE org=$4 AND id=$5 AND status='pending' AND expires_at>$6 AND policy_version=$7 AND params_digest=$8`,
		who, now, note, org, appr.ID, now, policy, digest,
	)
	if err != nil {
		return false, fmt.Errorf("claim approval update: %w", err)
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return false, nil
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_task_continuations SET status=$1, dispatch_claimed=1, resumed_at=$2, updated_at=$2
WHERE org=$3 AND card_id=$4 AND status=$5 AND dispatch_claimed=0`,
		TaskStatusResuming, now, org, cardID, TaskStatusPaused,
	); err != nil {
		return false, fmt.Errorf("claim continuation update: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_inbox_cards SET status=$1, resolution=$2, decided_by=$3, decided_at=$4, priority=$5, updated_at=$4
WHERE org=$6 AND id=$7`,
		CardStatusAnswered, approvalApproved, who, now, cardPriority(CardTypeDecision, CardStatusAnswered), org, cardID,
	); err != nil {
		return false, fmt.Errorf("claim card update: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("claim decision commit: %w", err)
	}
	return true, nil
}

// RecordDecisionBuildOutcome atomically persists the Factory build receipt (or
// honest failure), updates the resumed task continuation, and inserts the
// receipt read card into Inbox.
func (s *Store) RecordDecisionBuildOutcome(ctx context.Context, org, cardID string, receipt *FactoryBuildReceipt, receiptCard inboxCardRow, dispatchErr error) (inboxCardRow, error) {
	contStatus := TaskStatusCompleted
	if dispatchErr != nil {
		contStatus = TaskStatusFailed
	}
	return s.recordDecisionOutcome(ctx, org, cardID, contStatus, receipt, receiptCard, dispatchErr)
}

// RecordDecisionDispatchedOutcome atomically persists the signed approval
// receipt read card and marks the continuation dispatched for execution by the
// owning service's durable continuation consumer (used by non-Factory scopes
// such as mail.send and markets.packet.publish_external).
func (s *Store) RecordDecisionDispatchedOutcome(ctx context.Context, org, cardID string, receiptCard inboxCardRow) (inboxCardRow, error) {
	return s.recordDecisionOutcome(ctx, org, cardID, TaskStatusDispatched, nil, receiptCard, nil)
}

func (s *Store) recordDecisionOutcome(ctx context.Context, org, cardID, contStatus string, receipt *FactoryBuildReceipt, receiptCard inboxCardRow, dispatchErr error) (inboxCardRow, error) {
	now := time.Now().UnixMilli()
	if receiptCard.ID == "" {
		receiptCard.ID = mint.ID("card")
	}
	if receiptCard.CreatedAt == 0 {
		receiptCard.CreatedAt = now
	}
	if receiptCard.UpdatedAt == 0 {
		receiptCard.UpdatedAt = now
	}
	if receiptCard.EvidenceJSON == "" {
		receiptCard.EvidenceJSON = "[]"
	}
	receiptCard.Priority = cardPriority(receiptCard.Type, receiptCard.Status)

	var buildJobID, receiptJSON, errMsg string
	if dispatchErr != nil {
		contStatus = TaskStatusFailed
		errMsg = dispatchErr.Error()
	} else if receipt != nil {
		buildJobID = receipt.BuildJobID
		b, err := json.Marshal(receipt)
		if err != nil {
			return inboxCardRow{}, fmt.Errorf("marshal build receipt: %w", err)
		}
		receiptJSON = string(b)
	}
	receiptCard.BuildJobID = buildJobID
	receiptCard.BuildReceiptJSON = receiptJSON

	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return inboxCardRow{}, fmt.Errorf("record build outcome begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO automations_inbox_cards (`+inboxCardCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30)`,
		receiptCard.ID, receiptCard.Org, receiptCard.Workspace, receiptCard.Owner, receiptCard.Type,
		receiptCard.Title, receiptCard.Summary, receiptCard.Agent, receiptCard.SessionID,
		receiptCard.TaskID, receiptCard.WorkflowRunID, receiptCard.ApprovalID,
		receiptCard.EvidenceJSON, receiptCard.RecommendedAction, receiptCard.Why, receiptCard.Scope,
		receiptCard.Status, receiptCard.Resolution, receiptCard.ParamsDigest, receiptCard.PolicyVersion,
		receiptCard.ExpiresAt, receiptCard.DecidedBy, receiptCard.DecidedAt, receiptCard.ReadAt,
		receiptCard.ReceiptCardID, receiptCard.BuildJobID, receiptCard.BuildReceiptJSON,
		receiptCard.Priority, receiptCard.CreatedAt, receiptCard.UpdatedAt,
	); err != nil {
		return inboxCardRow{}, fmt.Errorf("insert receipt card: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_task_continuations SET status=$1, build_job_id=$2, build_receipt_json=$3, error=$4, updated_at=$5
WHERE org=$6 AND card_id=$7`,
		contStatus, buildJobID, receiptJSON, errMsg, now, org, cardID,
	); err != nil {
		return inboxCardRow{}, fmt.Errorf("update continuation build outcome: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_inbox_cards SET receipt_card_id=$1, build_job_id=$2, build_receipt_json=$3, updated_at=$4
WHERE org=$5 AND id=$6`,
		receiptCard.ID, buildJobID, receiptJSON, now, org, cardID,
	); err != nil {
		return inboxCardRow{}, fmt.Errorf("update decision card receipt: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return inboxCardRow{}, fmt.Errorf("record build outcome commit: %w", err)
	}
	return receiptCard, nil
}

// DenyDecision atomically denies an open approval in automations_approvals,
// marks the decision card held/denied, and transitions the paused task
// continuation to held with zero builds dispatched.
func (s *Store) DenyDecision(ctx context.Context, org, cardID string, appr Approval, who, note string, now, policy int64, digest string) (bool, error) {
	if err := dialect.Text(who, note); err != nil {
		return false, fmt.Errorf("deny decision: %w", err)
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, fmt.Errorf("deny decision begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE automations_approvals SET status='denied', decided_by=$1, decided_at=$2, note=$3
WHERE org=$4 AND id=$5 AND status='pending' AND expires_at>$6 AND policy_version=$7 AND params_digest=$8`,
		who, now, note, org, appr.ID, now, policy, digest,
	)
	if err != nil {
		return false, fmt.Errorf("deny approval update: %w", err)
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return false, nil
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_task_continuations SET status=$1, updated_at=$2 WHERE org=$3 AND card_id=$4`,
		TaskStatusHeld, now, org, cardID,
	); err != nil {
		return false, fmt.Errorf("deny continuation update: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_inbox_cards SET status=$1, resolution=$2, decided_by=$3, decided_at=$4, priority=$5, updated_at=$4
WHERE org=$6 AND id=$7`,
		CardStatusHeld, approvalDenied, who, now, cardPriority(CardTypeDecision, CardStatusHeld), org, cardID,
	); err != nil {
		return false, fmt.Errorf("deny card update: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("deny decision commit: %w", err)
	}
	return true, nil
}

// ExpireInboxDecision marks an expired open decision expired and moves its
// card and paused task continuation to held (timeout is NEVER treated as yes).
func (s *Store) ExpireInboxDecision(ctx context.Context, org, cardID, approvalID string, now int64) error {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_approvals SET status='expired', decided_at=$1 WHERE org=$2 AND id=$3 AND status='pending'`,
		now, org, approvalID,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_task_continuations SET status=$1, updated_at=$2 WHERE org=$3 AND card_id=$4 AND status=$5`,
		TaskStatusHeld, now, org, cardID, TaskStatusPaused,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_inbox_cards SET status=$1, resolution=$2, priority=$3, updated_at=$4 WHERE org=$5 AND id=$6 AND status=$7`,
		CardStatusHeld, approvalExpired, cardPriority(CardTypeDecision, CardStatusHeld), now, org, cardID, CardStatusNeedsYou,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// LookupApprovalTarget resolves an approval identifier — either a decision card
// ID (card_...) or an automations_approvals row ID (appr_...) — across the store
// so consume can distinguish 404 (not found anywhere) from 403 (belongs to
// another organization) while keeping automations_approvals as the single
// authoritative approval table.
func (s *Store) LookupApprovalTarget(ctx context.Context, id string) (ownerOrg string, card *inboxCardRow, appr Approval, err error) {
	if c, cerr := scanInboxCard(s.db.QueryRowContext(ctx,
		`SELECT `+inboxCardCols+` FROM automations_inbox_cards WHERE id=$1`, id)); cerr == nil {
		if c.ApprovalID == "" {
			return c.Org, &c, Approval{}, nil
		}
		a, aerr := s.Approval(ctx, c.Org, c.ApprovalID)
		if aerr != nil {
			return c.Org, &c, Approval{}, aerr
		}
		return c.Org, &c, a, nil
	} else if !errors.Is(cerr, errNotFound) {
		return "", nil, Approval{}, cerr
	}

	a, aerr := scanApproval(s.db.QueryRowContext(ctx,
		`SELECT `+approvalCols+` FROM automations_approvals WHERE id=$1`, id))
	if aerr != nil {
		return "", nil, Approval{}, aerr
	}
	if c, cerr := scanInboxCard(s.db.QueryRowContext(ctx,
		`SELECT `+inboxCardCols+` FROM automations_inbox_cards WHERE org=$1 AND approval_id=$2 ORDER BY created_at ASC LIMIT 1`,
		a.Org, a.ID)); cerr == nil {
		return a.Org, &c, a, nil
	}
	return a.Org, nil, a, nil
}

// ConsumeDecisionApproval atomically transitions ONE approved row in
// automations_approvals from approved → consumed inside a single write
// transaction. It re-verifies org, id, status='approved', expiry, policy
// version, params_digest, operation scope, non-empty decider, and
// requester != decider directly in the SQL predicate so concurrent executors
// observe at most ONE winner (won=true) and every replay or loser gets
// won=false (409 Conflict).
func (s *Store) ConsumeDecisionApproval(ctx context.Context, org, cardID, apprID, scope, paramsDigest string, policyVersion, now int64, consumedBy, consumedReceipt string) (bool, error) {
	if err := dialect.Text(org, apprID, scope, paramsDigest); err != nil {
		return false, fmt.Errorf("consume decision approval: %w", err)
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, fmt.Errorf("consume decision begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE automations_approvals
SET status=$1, consumed_by=$2, consumed_at=$3, consumed_receipt=$4
WHERE org=$5 AND id=$6
  AND status='approved'
  AND expires_at>$7
  AND policy_version=$8
  AND params_digest=$9
  AND operation=$10
  AND decided_by<>''
  AND LOWER(decided_by)<>LOWER(actor)`,
		approvalConsumed, consumedBy, now, consumedReceipt, org, apprID, now, policyVersion, paramsDigest, scope,
	)
	if err != nil {
		return false, fmt.Errorf("consume approval update: %w", err)
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return false, nil
	}

	if cardID != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE automations_inbox_cards SET resolution=$1, updated_at=$2 WHERE org=$3 AND id=$4`,
			approvalConsumed, now, org, cardID,
		); err != nil {
			return false, fmt.Errorf("consume card update: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE automations_task_continuations SET status=$1, updated_at=$2
WHERE org=$3 AND card_id=$4 AND status IN ('resuming','resumed','dispatched')`,
			TaskStatusCompleted, now, org, cardID,
		); err != nil {
			return false, fmt.Errorf("consume continuation update: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("consume decision commit: %w", err)
	}
	return true, nil
}

// MarkInboxCardRead records read_at on a read card (and optionally marks a todo
// card answered/completed). It NEVER modifies a decision card's approval state.
func (s *Store) MarkInboxCardRead(ctx context.Context, org, cardID string, completeTodo bool, now int64) (inboxCardRow, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return inboxCardRow{}, err
	}
	defer func() { _ = tx.Rollback() }()

	card, err := scanInboxCard(tx.QueryRowContext(ctx,
		`SELECT `+inboxCardCols+` FROM automations_inbox_cards WHERE org=$1 AND id=$2`, org, cardID))
	if err != nil {
		return inboxCardRow{}, err
	}
	if card.Type == CardTypeDecision {
		return inboxCardRow{}, errors.New("decision card cannot be approved via read acknowledgement")
	}
	if card.ReadAt == 0 {
		card.ReadAt = now
	}
	if card.Type == CardTypeRead || (card.Type == CardTypeTodo && completeTodo) {
		card.Status = CardStatusAnswered
		if card.Type == CardTypeTodo && completeTodo {
			card.Resolution = "completed"
		}
	}
	card.Priority = cardPriority(card.Type, card.Status)
	card.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_inbox_cards SET status=$1, resolution=$2, read_at=$3, priority=$4, updated_at=$5 WHERE org=$6 AND id=$7`,
		card.Status, card.Resolution, card.ReadAt, card.Priority, card.UpdatedAt, org, cardID,
	); err != nil {
		return inboxCardRow{}, err
	}
	if err := tx.Commit(); err != nil {
		return inboxCardRow{}, err
	}
	return card, nil
}

// HomeSnapshot aggregates real counts and summaries across authorized orgs.
func (s *Store) HomeSnapshot(ctx context.Context, orgs []string, workspace string, limit int) (HomeSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	out := HomeSummary{
		Orgs:        orgs,
		Workspace:   workspace,
		Inbox:       []InboxCard{},
		Activity:    ActivitySummary{Recent: []ActivityItem{}},
		Briefing:    BriefingSummary{Highlights: []InboxCard{}},
		Schedule:    ScheduleSummary{Items: []ScheduleItem{}},
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if len(orgs) == 0 {
		return out, nil
	}

	// 1. Prioritized Inbox cards.
	cards, err := s.ListInboxCards(ctx, orgs, inboxFilter{Workspace: workspace, Limit: limit})
	if err != nil {
		return out, err
	}
	for _, r := range cards {
		v := r.toView()
		out.Inbox = append(out.Inbox, v)
		if r.Type == CardTypeRead {
			if r.ReadAt == 0 {
				out.Briefing.UnreadReads++
			}
			if len(out.Briefing.Highlights) < 10 {
				out.Briefing.Highlights = append(out.Briefing.Highlights, v)
			}
		}
	}

	// 2. Real Inbox counts (needsYou = open decisions + open todos; pendingDecisions; heldTasks).
	whereOrg, baseArgs, next := orgInClause("org", orgs, 1)
	wsCond := ""
	if workspace != "" {
		wsCond = fmt.Sprintf(" AND workspace=$%d", next)
		baseArgs = append(baseArgs, workspace)
	}

	var openDecisions, openTodos, heldCards int
	if err := s.db.QueryRowContext(ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN type='decision' AND status='needs_you' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type='todo' AND status='needs_you' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status='held' THEN 1 ELSE 0 END), 0)
		 FROM automations_inbox_cards WHERE `+whereOrg+wsCond,
		baseArgs...,
	).Scan(&openDecisions, &openTodos, &heldCards); err != nil {
		return out, fmt.Errorf("home inbox counts: %w", err)
	}
	out.Counts.NeedsYou = openDecisions + openTodos
	out.Briefing.PendingDecisions = openDecisions
	out.Briefing.HeldTasks = heldCards

	// 3. Task continuation counts (working = paused + resuming + resumed + dispatched; completed = completed).
	var contWorking, contCompleted int
	if err := s.db.QueryRowContext(ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN status IN ('paused','resuming','resumed','dispatched') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status='completed' THEN 1 ELSE 0 END), 0)
		 FROM automations_task_continuations WHERE `+whereOrg+wsCond,
		baseArgs...,
	).Scan(&contWorking, &contCompleted); err != nil {
		return out, fmt.Errorf("home continuation counts: %w", err)
	}

	// 4. Recent continuations into Activity.
	contRows, err := s.db.QueryContext(ctx,
		`SELECT `+continuationCols+` FROM automations_task_continuations WHERE `+whereOrg+wsCond+` ORDER BY updated_at DESC LIMIT 15`,
		baseArgs...,
	)
	if err != nil {
		return out, fmt.Errorf("home continuation activity: %w", err)
	}
	for contRows.Next() {
		c, err := scanContinuation(contRows)
		if err != nil {
			_ = contRows.Close()
			return out, err
		}
		kind := "task"
		title := fmt.Sprintf("Task %s (%s)", c.TaskID, c.Scope)
		if c.BuildJobID != "" {
			kind = "build"
			title = fmt.Sprintf("Factory build %s for task %s", c.BuildJobID, c.TaskID)
		}
		out.Activity.Recent = append(out.Activity.Recent, ActivityItem{
			ID:        c.CardID,
			Kind:      kind,
			Org:       c.Org,
			Title:     title,
			Status:    c.Status,
			TaskID:    c.TaskID,
			SessionID: c.SessionID,
			UpdatedAt: formatMillisRFC3339(c.UpdatedAt),
		})
	}
	_ = contRows.Close()

	// 5. Existing automations runs & jobs counts (unifying with existing store!).
	orgOnlyWhere, orgOnlyArgs, _ := orgInClause("org", orgs, 1)
	var runsWorking, runsCompleted int
	if err := s.db.QueryRowContext(ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN status IN ('RUNNING','QUEUED','PAUSED') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status='SUCCEEDED' THEN 1 ELSE 0 END), 0)
		 FROM automations_runs WHERE `+orgOnlyWhere,
		orgOnlyArgs...,
	).Scan(&runsWorking, &runsCompleted); err != nil {
		return out, fmt.Errorf("home run counts: %w", err)
	}

	var jobsWorking, jobsCompleted, jobsScheduled int
	if err := s.db.QueryRowContext(ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN state='running' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state='succeeded' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state='scheduled' THEN 1 ELSE 0 END), 0)
		 FROM automations_jobs WHERE `+orgOnlyWhere,
		orgOnlyArgs...,
	).Scan(&jobsWorking, &jobsCompleted, &jobsScheduled); err != nil {
		return out, fmt.Errorf("home job counts: %w", err)
	}

	out.Counts.Working = contWorking + runsWorking + jobsWorking
	out.Counts.Completed = contCompleted + runsCompleted + jobsCompleted
	out.Activity.TotalActive = out.Counts.Working

	// 6. Schedule summary: enabled automations + scheduled jobs.
	var enabledAutos int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM automations_flows WHERE `+orgOnlyWhere+` AND status='ENABLED'`,
		orgOnlyArgs...,
	).Scan(&enabledAutos); err != nil {
		return out, fmt.Errorf("home enabled automations: %w", err)
	}
	out.Schedule.EnabledAutomations = enabledAutos
	out.Schedule.ScheduledJobs = jobsScheduled

	schedRows, err := s.db.QueryContext(ctx,
		`SELECT id, org, product, title, state, updated FROM automations_jobs WHERE `+orgOnlyWhere+` AND state IN ('scheduled','running') ORDER BY updated DESC LIMIT 10`,
		orgOnlyArgs...,
	)
	if err != nil {
		return out, fmt.Errorf("home schedule jobs: %w", err)
	}
	for schedRows.Next() {
		var id, org, product, title, st string
		var upd int64
		if err := schedRows.Scan(&id, &org, &product, &title, &st, &upd); err != nil {
			_ = schedRows.Close()
			return out, err
		}
		out.Schedule.Items = append(out.Schedule.Items, ScheduleItem{
			ID:        id,
			Org:       org,
			Title:     title,
			Status:    st,
			Product:   product,
			UpdatedAt: formatMillisRFC3339(upd),
		})
	}
	_ = schedRows.Close()

	return out, nil
}

// SyncTodoCard idempotently ensures one open org- and scope-bound todo card
// exists for (org, DedupeKey, Scope) when Resolved is false, or atomically
// auto-resolves any open matching todo cards when Resolved is true.
func (s *Store) SyncTodoCard(ctx context.Context, org string, in client.InboxTodoSyncIn) (client.InboxTodoSyncOut, error) {
	if err := dialect.Text(org, in.Workspace, in.DedupeKey, in.Scope, in.Action, in.Title, in.Summary, in.Why, in.Agent); err != nil {
		return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo: %w", err)
	}
	now := time.Now().UnixMilli()

	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if in.Resolved {
		var firstID string
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM automations_inbox_cards
WHERE org=$1 AND type=$2 AND task_id=$3 AND scope=$4 AND status=$5
ORDER BY created_at ASC, id ASC LIMIT 1`,
			org, CardTypeTodo, in.DedupeKey, in.Scope, CardStatusNeedsYou,
		).Scan(&firstID)
		if errors.Is(err, sql.ErrNoRows) {
			if err := tx.Commit(); err != nil {
				return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo resolve commit: %w", err)
			}
			return client.InboxTodoSyncOut{Status: CardStatusAnswered}, nil
		}
		if err != nil {
			return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo resolve lookup: %w", err)
		}

		res, err := tx.ExecContext(ctx,
			`UPDATE automations_inbox_cards
SET status=$1, resolution='completed', decided_by='system:self-heal', decided_at=$2, priority=$3, updated_at=$2
WHERE org=$4 AND type=$5 AND task_id=$6 AND scope=$7 AND status=$8`,
			CardStatusAnswered, now, cardPriority(CardTypeTodo, CardStatusAnswered),
			org, CardTypeTodo, in.DedupeKey, in.Scope, CardStatusNeedsYou,
		)
		if err != nil {
			return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo resolve update: %w", err)
		}
		n, _ := res.RowsAffected()
		if err := tx.Commit(); err != nil {
			return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo resolve commit: %w", err)
		}
		return client.InboxTodoSyncOut{
			CardID:        firstID,
			Status:        CardStatusAnswered,
			ResolvedCount: int(n),
		}, nil
	}

	var existingID, existingStatus string
	err = tx.QueryRowContext(ctx,
		`SELECT id, status FROM automations_inbox_cards
WHERE org=$1 AND type=$2 AND task_id=$3 AND scope=$4 AND status=$5
ORDER BY created_at ASC, id ASC LIMIT 1`,
		org, CardTypeTodo, in.DedupeKey, in.Scope, CardStatusNeedsYou,
	).Scan(&existingID, &existingStatus)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo existing commit: %w", err)
		}
		return client.InboxTodoSyncOut{
			CardID:  existingID,
			Status:  existingStatus,
			Created: false,
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo lookup: %w", err)
	}

	agent := strings.TrimSpace(in.Agent)
	if agent == "" {
		agent = "hanzo-cloud"
	}
	card := inboxCardRow{
		ID:                mint.ID("card"),
		Org:               org,
		Workspace:         strings.TrimSpace(in.Workspace),
		Type:              CardTypeTodo,
		Title:             strings.TrimSpace(in.Title),
		Summary:           strings.TrimSpace(in.Summary),
		Agent:             agent,
		TaskID:            strings.TrimSpace(in.DedupeKey),
		EvidenceJSON:      "[]",
		RecommendedAction: strings.TrimSpace(in.Action),
		Why:               strings.TrimSpace(in.Why),
		Scope:             strings.TrimSpace(in.Scope),
		Status:            CardStatusNeedsYou,
		Priority:          cardPriority(CardTypeTodo, CardStatusNeedsYou),
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO automations_inbox_cards (`+inboxCardCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30)`,
		card.ID, card.Org, card.Workspace, card.Owner, card.Type, card.Title, card.Summary,
		card.Agent, card.SessionID, card.TaskID, card.WorkflowRunID, card.ApprovalID,
		card.EvidenceJSON, card.RecommendedAction, card.Why, card.Scope, card.Status,
		card.Resolution, card.ParamsDigest, card.PolicyVersion, card.ExpiresAt,
		card.DecidedBy, card.DecidedAt, card.ReadAt, card.ReceiptCardID, card.BuildJobID,
		card.BuildReceiptJSON, card.Priority, card.CreatedAt, card.UpdatedAt,
	); err != nil {
		return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo insert: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return client.InboxTodoSyncOut{}, fmt.Errorf("sync inbox todo commit: %w", err)
	}
	return client.InboxTodoSyncOut{
		CardID:  card.ID,
		Status:  card.Status,
		Created: true,
	}, nil
}

// orgInClause constructs `col IN ($start,$start+1,...)` safely for multi-org queries.
func orgInClause(col string, orgs []string, start int) (string, []any, int) {
	placeholders := make([]string, len(orgs))
	args := make([]any, len(orgs))
	for i, o := range orgs {
		placeholders[i] = "$" + strconv.Itoa(start+i)
		args[i] = o
	}
	return col + " IN (" + strings.Join(placeholders, ",") + ")", args, start + len(orgs)
}
