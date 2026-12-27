package auto

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/mint"
)

// migrateApprovals creates the approvals table, inside the store's migration. One
// request per (org, run, step); every index leads with org.
func migrateApprovals(ctx context.Context, d dialect.Dialect, tx *sql.Tx) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS automations_approvals (
  id               TEXT PRIMARY KEY,
  org              TEXT NOT NULL,
  run_id           TEXT NOT NULL,
  step             TEXT NOT NULL,
  operation        TEXT NOT NULL,
  actor            TEXT NOT NULL DEFAULT '',
  target           TEXT NOT NULL,
  params_digest    TEXT NOT NULL,
  policy_version   BIGINT NOT NULL,
  approver         TEXT NOT NULL DEFAULT '',
  reason           TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL DEFAULT 'pending',
  decided_by       TEXT NOT NULL DEFAULT '',
  created          BIGINT NOT NULL,
  expires_at       BIGINT NOT NULL,
  decided_at       BIGINT NOT NULL DEFAULT 0,
  note             TEXT NOT NULL DEFAULT '',
  params           TEXT NOT NULL DEFAULT '',
  consumed_by      TEXT NOT NULL DEFAULT '',
  consumed_at      BIGINT NOT NULL DEFAULT 0,
  consumed_receipt TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_auto_approvals_step ON automations_approvals(org, run_id, step);
CREATE INDEX IF NOT EXISTS ix_auto_approvals_run ON automations_approvals(org, run_id, created);
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("approvals: %w", err)
	}
	for _, col := range []struct{ name, decl string }{
		{"consumed_by", "TEXT NOT NULL DEFAULT ''"},
		{"consumed_at", "BIGINT NOT NULL DEFAULT 0"},
		{"consumed_receipt", "TEXT NOT NULL DEFAULT ''"},
	} {
		has, err := d.HasColumn(ctx, tx, "automations_approvals", col.name)
		if err != nil {
			return fmt.Errorf("approvals add column %s: %w", col.name, err)
		}
		if has {
			continue
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE automations_approvals ADD COLUMN `+col.name+` `+col.decl); err != nil {
			return fmt.Errorf("approvals add column %s: %w", col.name, err)
		}
	}
	return nil
}

const approvalCols = `id,org,run_id,step,operation,actor,target,params_digest,policy_version,approver,reason,status,decided_by,created,expires_at,decided_at,note,params,consumed_by,consumed_at,consumed_receipt`

func scanApproval(row interface{ Scan(...any) error }) (Approval, error) {
	var a Approval
	err := row.Scan(&a.ID, &a.Org, &a.RunID, &a.Step, &a.Operation, &a.Actor, &a.Target, &a.ParamsDigest,
		&a.PolicyVersion, &a.Approver, &a.Reason, &a.Status, &a.DecidedBy, &a.Created, &a.ExpiresAt, &a.DecidedAt, &a.Note, &a.Params,
		&a.ConsumedBy, &a.ConsumedAt, &a.ConsumedReceipt)
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, errNotFound
	}
	if err != nil {
		return Approval{}, fmt.Errorf("approval: %w", err)
	}
	return a, nil
}

// RequestApproval writes a's request for its (org, run, step) and answers the
// request that stands. A retried activity finds the one it wrote and gets it back
// unchanged, so a request is made once however often the step is asked.
func (s *Store) RequestApproval(ctx context.Context, a Approval) (Approval, error) {
	if err := dialect.Text(a.Actor, a.Approver, a.Reason, a.Target, a.Step, a.Params); err != nil {
		return Approval{}, fmt.Errorf("request approval: %w", err)
	}
	if a.ID == "" {
		a.ID = mint.ID("appr")
	}
	a.Status = approvalPending
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO automations_approvals (`+approvalCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
ON CONFLICT DO NOTHING`,
		a.ID, a.Org, a.RunID, a.Step, a.Operation, a.Actor, a.Target, a.ParamsDigest, a.PolicyVersion,
		a.Approver, a.Reason, a.Status, "", a.Created, a.ExpiresAt, int64(0), "", a.Params, "", int64(0), ""); err != nil {
		return Approval{}, fmt.Errorf("request approval: %w", err)
	}
	return scanApproval(s.db.QueryRowContext(ctx,
		`SELECT `+approvalCols+` FROM automations_approvals WHERE org=$1 AND run_id=$2 AND step=$3`, a.Org, a.RunID, a.Step))
}

// Approval reads one request of org by id.
func (s *Store) Approval(ctx context.Context, org, id string) (Approval, error) {
	return scanApproval(s.db.QueryRowContext(ctx,
		`SELECT `+approvalCols+` FROM automations_approvals WHERE org=$1 AND id=$2`, org, id))
}

// ApprovalOf reads the request a run is parked on: its pending one, else its latest.
func (s *Store) ApprovalOf(ctx context.Context, org, runID string) (Approval, error) {
	return scanApproval(s.db.QueryRowContext(ctx,
		`SELECT `+approvalCols+` FROM automations_approvals WHERE org=$1 AND run_id=$2
ORDER BY CASE status WHEN 'pending' THEN 0 ELSE 1 END, created DESC LIMIT 1`, org, runID))
}

// approvalRank ranks candidate rows for digest-bound resolution: an unconsumed
// approved row wins first, then an exact same-key consumed replay, then any
// consumed row (so callers see 409 replay), then any other status.
func approvalRank(a Approval, idemKey string) int {
	switch {
	case a.Status == approvalApproved && a.ConsumedBy == "":
		return 0
	case a.Status == approvalConsumed && idemKey != "" && a.ConsumedBy == idemKey:
		return 1
	case a.Status == approvalConsumed:
		return 2
	default:
		return 3
	}
}

// approvalBindsDigest reports whether row a binds digest either directly via
// a.ParamsDigest or through an intact Inbox ContinuationPayload whose
// metadata.digest / metadata.message_digest equals digest.
func approvalBindsDigest(org string, a Approval, digest string) bool {
	if subtle.ConstantTimeCompare([]byte(a.ParamsDigest), []byte(digest)) == 1 {
		return true
	}
	if strings.TrimSpace(a.Params) == "" {
		return false
	}
	expected := approvalDigest(org, a.Operation, a.Actor, a.Target, a.Params)
	if subtle.ConstantTimeCompare([]byte(expected), []byte(a.ParamsDigest)) != 1 {
		return false
	}
	var cont ContinuationPayload
	if err := json.Unmarshal([]byte(a.Params), &cont); err != nil || len(cont.Metadata) == 0 {
		return false
	}
	for _, k := range []string{"digest", "message_digest"} {
		if v := strings.TrimSpace(cont.Metadata[k]); v != "" && subtle.ConstantTimeCompare([]byte(v), []byte(digest)) == 1 {
			return true
		}
	}
	return false
}

// ApprovalByDigest resolves an approval row in org for (operation, digest) when
// the caller binds by canonical payload digest rather than approval ID. It checks
// both direct params_digest rows and intact Inbox decision cards whose
// continuation metadata carries digest.
func (s *Store) ApprovalByDigest(ctx context.Context, org, operation, expectedTarget, digest, idemKey string) (Approval, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if expectedTarget != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT `+approvalCols+` FROM automations_approvals
WHERE org=$1 AND operation=$2 AND target=$3
ORDER BY created DESC LIMIT 200`, org, operation, expectedTarget)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT `+approvalCols+` FROM automations_approvals
WHERE org=$1 AND operation=$2
ORDER BY created DESC LIMIT 200`, org, operation)
	}
	if err != nil {
		return Approval{}, fmt.Errorf("approval by digest: %w", err)
	}
	defer rows.Close()

	var (
		best     Approval
		bestRank = 99
		found    bool
	)
	for rows.Next() {
		a, serr := scanApproval(rows)
		if serr != nil {
			return Approval{}, serr
		}
		if !approvalBindsDigest(org, a, digest) {
			continue
		}
		r := approvalRank(a, idemKey)
		if !found || r < bestRank {
			best = a
			bestRank = r
			found = true
			if r == 0 {
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return Approval{}, fmt.Errorf("approval by digest: %w", err)
	}
	if !found {
		return Approval{}, errNotFound
	}
	return best, nil
}

// DecideApproval records by's decision on a (status approved or denied) and reports
// whether THIS call made it. It is one guarded update: the request is still pending,
// not past its expiry, still under the policy version in force and the digest the
// approver was shown. Anything else changes nothing and is false, so the first
// decision wins and a late, stale or tampered one decides nothing.
func (s *Store) DecideApproval(ctx context.Context, a Approval, status, by, note string, now int64, policy int64, digest string) (bool, error) {
	if err := dialect.Text(by, note); err != nil {
		return false, fmt.Errorf("decide approval: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE automations_approvals SET status=$1, decided_by=$2, decided_at=$3, note=$4
WHERE org=$5 AND id=$6 AND status='pending' AND expires_at>$7 AND policy_version=$8 AND params_digest=$9`,
		status, by, now, note, a.Org, a.ID, now, policy, digest)
	if err != nil {
		return false, fmt.Errorf("decide approval: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 1 {
		s.events.notifyApproval(a.Org, a.ID)
	}
	return n == 1, nil
}

// ConsumeApproval atomically transitions an approved, unconsumed, unexpired,
// non-self-approved approval to status='consumed', binding the exact org,
// operation, target (when expectedTarget is non-empty), params_digest, and
// policy version. Linked Inbox cards and task continuations are marked consumed
// in the same write transaction. Returns true only for the single winning call.
func (s *Store) ConsumeApproval(ctx context.Context, org, id, operation, expectedTarget, digest, consumedBy, receiptJSON string, policy, now int64) (bool, error) {
	if err := dialect.Text(org, id, operation, expectedTarget, digest, consumedBy, receiptJSON); err != nil {
		return false, fmt.Errorf("consume approval: %w", err)
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return false, fmt.Errorf("consume approval begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var res sql.Result
	if expectedTarget != "" {
		res, err = tx.ExecContext(ctx,
			`UPDATE automations_approvals
SET status='consumed', consumed_by=$1, consumed_at=$2, consumed_receipt=$3
WHERE org=$4 AND id=$5 AND status='approved' AND consumed_by=''
  AND decided_by<>'' AND LOWER(decided_by)<>LOWER(actor)
  AND LOWER(decided_by)<>LOWER(REPLACE(actor, 'human:', ''))
  AND operation=$6 AND target=$7 AND params_digest=$8
  AND policy_version=$9 AND expires_at>$10`,
			consumedBy, now, receiptJSON, org, id, operation, expectedTarget, digest, policy, now)
	} else {
		res, err = tx.ExecContext(ctx,
			`UPDATE automations_approvals
SET status='consumed', consumed_by=$1, consumed_at=$2, consumed_receipt=$3
WHERE org=$4 AND id=$5 AND status='approved' AND consumed_by=''
  AND decided_by<>'' AND LOWER(decided_by)<>LOWER(actor)
  AND LOWER(decided_by)<>LOWER(REPLACE(actor, 'human:', ''))
  AND operation=$6 AND params_digest=$7
  AND policy_version=$8 AND expires_at>$9`,
			consumedBy, now, receiptJSON, org, id, operation, digest, policy, now)
	}
	if err != nil {
		return false, fmt.Errorf("consume approval: %w", err)
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return false, nil
	}

	// Keep any linked Inbox card and task continuation synchronized in the same tx.
	var cardID string
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM automations_inbox_cards WHERE org=$1 AND approval_id=$2 ORDER BY created_at ASC LIMIT 1`,
		org, id).Scan(&cardID); err == nil && cardID != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE automations_inbox_cards SET resolution=$1, updated_at=$2 WHERE org=$3 AND id=$4`,
			approvalConsumed, now, org, cardID); err != nil {
			return false, fmt.Errorf("consume approval card sync: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE automations_task_continuations SET status=$1, updated_at=$2
WHERE org=$3 AND card_id=$4 AND status IN ('resuming','resumed','dispatched')`,
			TaskStatusCompleted, now, org, cardID); err != nil {
			return false, fmt.Errorf("consume approval continuation sync: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("consume approval commit: %w", err)
	}
	return true, nil
}

// ExpireApproval closes a request nobody decided in time.
func (s *Store) ExpireApproval(ctx context.Context, org, id string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE automations_approvals SET status='expired', decided_at=$1 WHERE org=$2 AND id=$3 AND status='pending'`,
		time.Now().UnixMilli(), org, id)
	if err != nil {
		return fmt.Errorf("expire approval: %w", err)
	}
	s.events.notifyApproval(org, id)
	return nil
}
