package auto

// inbox_items_store.go — Shared-dialect SQL storage for Unified Inbox items
// (automations_inbox_items) and approval cancellation/superseding inside the
// existing automations Store (zero second database, zero parallel approval store).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/mint"
)

const unifiedInboxItemCols = `id, org, source, source_ref, account_id, thread_id, title, preview, sender, state, priority, unread, snoozed_until, assigned_to, metadata, created_at, updated_at`

type unifiedItemFilter struct {
	Source   string
	State    string
	Priority string
	Unread   *bool
	Query    string
	Limit    int
	Offset   int
}

type unifiedItemPatch struct {
	Title      *string
	Preview    *string
	State      *string
	Priority   *string
	Unread     *bool
	AssignedTo *string
}

func formatSecRFC3339(sec int64) string {
	if sec <= 0 {
		return ""
	}
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

func normalizeRawJSON(raw json.RawMessage, fallback string) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return fallback
	}
	return s
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func scanUnifiedInboxItem(sc interface{ Scan(...any) error }) (UnifiedInboxItem, error) {
	var (
		it           UnifiedInboxItem
		unread       int64
		snoozedUntil int64
		meta         string
		createdAt    int64
		updatedAt    int64
	)
	err := sc.Scan(
		&it.ID, &it.Org, &it.Source, &it.SourceRef, &it.AccountID, &it.ThreadID,
		&it.Title, &it.Preview, &it.Sender, &it.State, &it.Priority,
		&unread, &snoozedUntil, &it.AssignedTo, &meta, &createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return UnifiedInboxItem{}, errNotFound
	}
	if err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("scan inbox item: %w", err)
	}
	it.Unread = unread != 0
	it.SnoozedUntil = formatSecRFC3339(snoozedUntil)
	if meta != "" && meta != "{}" {
		it.Metadata = json.RawMessage(meta)
	}
	it.CreatedAt = formatSecRFC3339(createdAt)
	it.UpdatedAt = formatSecRFC3339(updatedAt)
	return it, nil
}

// UpsertInboxItem inserts or updates a Unified Inbox item in org, deduplicating
// by (org, source, source_ref) when SourceRef is non-empty.
func (s *Store) UpsertInboxItem(ctx context.Context, org string, in EmitInboxItemIn, nowSec int64) (UnifiedInboxItem, error) {
	if in.Source == "" {
		in.Source = InboxSourceSystem
	}
	if in.State == "" {
		in.State = InboxStateOpen
	}
	if in.Priority == "" {
		in.Priority = InboxPriorityNormal
	}
	unread := true
	if in.Unread != nil {
		unread = *in.Unread
	}
	meta := normalizeRawJSON(in.Metadata, "{}")

	if err := dialect.Text(org, in.Source, in.SourceRef, in.AccountID, in.ThreadID, in.Title, in.Preview, in.Sender, in.State, in.Priority, in.AssignedTo, meta); err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("upsert inbox item: %w", err)
	}

	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("upsert inbox item begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if in.SourceRef != "" {
		var existingID string
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM automations_inbox_items WHERE org=$1 AND source=$2 AND source_ref=$3`,
			org, in.Source, in.SourceRef,
		).Scan(&existingID)
		if err == nil && existingID != "" {
			if _, err = tx.ExecContext(ctx,
				`UPDATE automations_inbox_items
SET title=$1, preview=$2, sender=$3, priority=$4, unread=$5, metadata=$6, updated_at=$7
WHERE org=$8 AND id=$9`,
				in.Title, in.Preview, in.Sender, in.Priority, boolToInt64(unread), meta, nowSec, org, existingID,
			); err != nil {
				return UnifiedInboxItem{}, fmt.Errorf("update inbox item: %w", err)
			}
			it, err := scanUnifiedInboxItem(tx.QueryRowContext(ctx,
				`SELECT `+unifiedInboxItemCols+` FROM automations_inbox_items WHERE org=$1 AND id=$2`, org, existingID))
			if err != nil {
				return UnifiedInboxItem{}, err
			}
			return it, tx.Commit()
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return UnifiedInboxItem{}, fmt.Errorf("lookup inbox item: %w", err)
		}
	}

	id := mint.ID("inb")
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO automations_inbox_items (`+unifiedInboxItemCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,0,$13,$14,$15,$16)`,
		id, org, in.Source, in.SourceRef, in.AccountID, in.ThreadID,
		in.Title, in.Preview, in.Sender, in.State, in.Priority,
		boolToInt64(unread), in.AssignedTo, meta, nowSec, nowSec,
	); err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("insert inbox item: %w", err)
	}
	it, err := scanUnifiedInboxItem(tx.QueryRowContext(ctx,
		`SELECT `+unifiedInboxItemCols+` FROM automations_inbox_items WHERE org=$1 AND id=$2`, org, id))
	if err != nil {
		return UnifiedInboxItem{}, err
	}
	return it, tx.Commit()
}

// GetInboxItem returns one Unified Inbox item scoped strictly to org.
func (s *Store) GetInboxItem(ctx context.Context, org, id string) (UnifiedInboxItem, error) {
	return scanUnifiedInboxItem(s.db.QueryRowContext(ctx,
		`SELECT `+unifiedInboxItemCols+` FROM automations_inbox_items WHERE org=$1 AND id=$2`, org, id))
}

// ListInboxItems returns filtered, paginated Unified Inbox items for org, newest first.
func (s *Store) ListInboxItems(ctx context.Context, org string, f unifiedItemFilter) ([]UnifiedInboxItem, error) {
	clauses := []string{"org=$1"}
	args := []any{org}
	next := 2
	if f.Source != "" {
		clauses = append(clauses, "source=$"+strconv.Itoa(next))
		args = append(args, f.Source)
		next++
	}
	if f.State != "" {
		clauses = append(clauses, "state=$"+strconv.Itoa(next))
		args = append(args, f.State)
		next++
	}
	if f.Priority != "" {
		clauses = append(clauses, "priority=$"+strconv.Itoa(next))
		args = append(args, f.Priority)
		next++
	}
	if f.Unread != nil {
		clauses = append(clauses, "unread=$"+strconv.Itoa(next))
		args = append(args, boolToInt64(*f.Unread))
		next++
	}
	if q := strings.TrimSpace(strings.ToLower(f.Query)); q != "" {
		pat := "%" + q + "%"
		p1 := "$" + strconv.Itoa(next)
		p2 := "$" + strconv.Itoa(next+1)
		p3 := "$" + strconv.Itoa(next+2)
		clauses = append(clauses, "(LOWER(title) LIKE "+p1+" OR LOWER(preview) LIKE "+p2+" OR LOWER(sender) LIKE "+p3+")")
		args = append(args, pat, pat, pat)
		next += 3
	}

	limit := f.Limit
	if limit <= 0 {
		limit = unifiedInboxDefaultLimit
	}
	if limit > unifiedInboxMaxLimit {
		limit = unifiedInboxMaxLimit
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	q := `SELECT ` + unifiedInboxItemCols + ` FROM automations_inbox_items WHERE ` + strings.Join(clauses, " AND ") +
		` ORDER BY updated_at DESC, id DESC LIMIT $` + strconv.Itoa(next) + ` OFFSET $` + strconv.Itoa(next+1)
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list inbox items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := []UnifiedInboxItem{}
	for rows.Next() {
		it, err := scanUnifiedInboxItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// PatchInboxItem updates mutable fields on a Unified Inbox item.
func (s *Store) PatchInboxItem(ctx context.Context, org, id string, p unifiedItemPatch, nowSec int64) (UnifiedInboxItem, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("patch inbox item begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanUnifiedInboxItem(tx.QueryRowContext(ctx,
		`SELECT `+unifiedInboxItemCols+` FROM automations_inbox_items WHERE org=$1 AND id=$2`, org, id))
	if err != nil {
		return UnifiedInboxItem{}, err
	}
	if p.Title != nil {
		cur.Title = *p.Title
	}
	if p.Preview != nil {
		cur.Preview = *p.Preview
	}
	if p.State != nil {
		cur.State = *p.State
	}
	if p.Priority != nil {
		cur.Priority = *p.Priority
	}
	if p.Unread != nil {
		cur.Unread = *p.Unread
	}
	if p.AssignedTo != nil {
		cur.AssignedTo = *p.AssignedTo
	}
	if err := dialect.Text(cur.Title, cur.Preview, cur.State, cur.Priority, cur.AssignedTo); err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("patch inbox item: %w", err)
	}

	if _, err = tx.ExecContext(ctx,
		`UPDATE automations_inbox_items
SET title=$1, preview=$2, state=$3, priority=$4, unread=$5, assigned_to=$6, updated_at=$7
WHERE org=$8 AND id=$9`,
		cur.Title, cur.Preview, cur.State, cur.Priority, boolToInt64(cur.Unread), cur.AssignedTo, nowSec, org, id,
	); err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("patch inbox item update: %w", err)
	}
	out, err := scanUnifiedInboxItem(tx.QueryRowContext(ctx,
		`SELECT `+unifiedInboxItemCols+` FROM automations_inbox_items WHERE org=$1 AND id=$2`, org, id))
	if err != nil {
		return UnifiedInboxItem{}, err
	}
	return out, tx.Commit()
}

// SnoozeInboxItem marks a Unified Inbox item snoozed until untilSec.
func (s *Store) SnoozeInboxItem(ctx context.Context, org, id string, untilSec, nowSec int64) (UnifiedInboxItem, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE automations_inbox_items SET state=$1, snoozed_until=$2, updated_at=$3 WHERE org=$4 AND id=$5`,
		InboxStateSnoozed, untilSec, nowSec, org, id,
	)
	if err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("snooze inbox item: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return UnifiedInboxItem{}, errNotFound
	}
	return s.GetInboxItem(ctx, org, id)
}

// ResolveInboxItem marks a Unified Inbox item resolved and read.
func (s *Store) ResolveInboxItem(ctx context.Context, org, id string, nowSec int64) (UnifiedInboxItem, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE automations_inbox_items SET state=$1, unread=0, snoozed_until=0, updated_at=$2 WHERE org=$3 AND id=$4`,
		InboxStateResolved, nowSec, org, id,
	)
	if err != nil {
		return UnifiedInboxItem{}, fmt.Errorf("resolve inbox item: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return UnifiedInboxItem{}, errNotFound
	}
	return s.GetInboxItem(ctx, org, id)
}

// ResolveInboxItemBySourceRef resolves any projected item matching (org, source, sourceRef).
func (s *Store) ResolveInboxItemBySourceRef(ctx context.Context, org, source, sourceRef string, nowSec int64) {
	if sourceRef == "" {
		return
	}
	_, _ = s.db.ExecContext(ctx,
		`UPDATE automations_inbox_items SET state=$1, unread=0, snoozed_until=0, updated_at=$2
WHERE org=$3 AND source=$4 AND source_ref=$5`,
		InboxStateResolved, nowSec, org, source, sourceRef,
	)
}

// InboxItemCounts returns unread and urgent counts for org's Unified Inbox items.
func (s *Store) InboxItemCounts(ctx context.Context, org string) (UnifiedInboxCounts, error) {
	var c UnifiedInboxCounts
	if err := s.db.QueryRowContext(ctx, `
SELECT
  COALESCE(SUM(CASE WHEN unread = 1 AND state IN ('open','snoozed') THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN unread = 1 AND source = 'mail' AND state IN ('open','snoozed') THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN unread = 1 AND source = 'transport' AND state IN ('open','snoozed') THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN priority = 'urgent' AND state IN ('open','snoozed') THEN 1 ELSE 0 END), 0)
FROM automations_inbox_items WHERE org=$1`, org).Scan(
		&c.TotalUnread, &c.MailUnread, &c.TransportUnread, &c.Urgent,
	); err != nil {
		return UnifiedInboxCounts{}, fmt.Errorf("inbox item counts: %w", err)
	}
	return c, nil
}

// InboxOverviewCounts returns open and unread item counts for org's Unified Inbox overview.
func (s *Store) InboxOverviewCounts(ctx context.Context, org string) (openItems, unreadItems int, err error) {
	err = s.db.QueryRowContext(ctx, `
SELECT
  COALESCE(SUM(CASE WHEN state = 'open' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN unread = 1 AND state IN ('open','snoozed') THEN 1 ELSE 0 END), 0)
FROM automations_inbox_items WHERE org=$1`, org).Scan(&openItems, &unreadItems)
	return openItems, unreadItems, err
}

// GetInboxCardByApprovalID resolves a decision card by either its card ID or its
// authoritative automations_approvals ID within org.
func (s *Store) GetInboxCardByApprovalID(ctx context.Context, org, id string) (inboxCardRow, error) {
	card, err := s.GetInboxCard(ctx, org, id)
	if err == nil {
		return card, nil
	}
	if !errors.Is(err, errNotFound) {
		return inboxCardRow{}, err
	}
	return scanInboxCard(s.db.QueryRowContext(ctx,
		`SELECT `+inboxCardCols+` FROM automations_inbox_cards WHERE org=$1 AND approval_id=$2 ORDER BY created_at ASC LIMIT 1`,
		org, id))
}

// CancelInboxDecision atomically cancels or supersedes a pending decision in
// automations_approvals, marks its Inbox card held with the given resolution
// ("canceled" or "superseded"), and holds its paused task continuation so the
// prior approval can never be decided or consumed later.
func (s *Store) CancelInboxDecision(ctx context.Context, org, cardID string, appr Approval, who, resolution, note string, nowMs int64) (bool, error) {
	if err := dialect.Text(who, resolution, note); err != nil {
		return false, fmt.Errorf("cancel inbox decision: %w", err)
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, fmt.Errorf("cancel inbox decision begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE automations_approvals SET status='denied', decided_by=$1, decided_at=$2, note=$3
WHERE org=$4 AND id=$5 AND status='pending'`,
		who, nowMs, note, org, appr.ID,
	)
	if err != nil {
		return false, fmt.Errorf("cancel approval update: %w", err)
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return false, nil
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_task_continuations SET status=$1, updated_at=$2 WHERE org=$3 AND card_id=$4`,
		TaskStatusHeld, nowMs, org, cardID,
	); err != nil {
		return false, fmt.Errorf("cancel continuation update: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE automations_inbox_cards SET status=$1, resolution=$2, decided_by=$3, decided_at=$4, priority=$5, updated_at=$4
WHERE org=$6 AND id=$7`,
		CardStatusHeld, resolution, who, nowMs, cardPriority(CardTypeDecision, CardStatusHeld), org, cardID,
	); err != nil {
		return false, fmt.Errorf("cancel card update: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("cancel inbox decision commit: %w", err)
	}
	return true, nil
}
