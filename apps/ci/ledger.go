package ci

// ledger.go — the durable record of what the forge ran.
//
// A completed run is a FACT the forge states once. It reaches this app by a
// signed delivery (apps/provider verifies the HMAC) or by the reconciler's own
// read with the deployment's IAM identity, and both land on one key, so a run
// reported by either path, or twice by one, is one event. The ledger keeps the
// event, the delivery ids it was reported under, the dependency declarations,
// and the human and machine attestations the Genesis states are computed from.
// Nothing here is a cache of a verdict: states are derived from rows on read.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
)

// eventKey is the idempotency key of a completed run: repository, run id and
// attempt. The forge reuses a run id across re-runs and increments the attempt,
// so all three name one outcome.
func eventKey(repo string, run int64, attempt int) string {
	return repo + "#" + strconv.FormatInt(run, 10) + "#" + strconv.Itoa(max(attempt, 1))
}

// runEvent is one completed run.
type runEvent struct {
	Key         string `json:"key"`
	Org         string `json:"org"`
	Repo        string `json:"repo"`
	Run         int64  `json:"run"`
	Attempt     int    `json:"attempt"`
	Workflow    string `json:"workflow,omitempty"`
	Event       string `json:"event,omitempty"`
	Ref         string `json:"ref,omitempty"`
	Commit      string `json:"commit"`
	Conclusion  string `json:"conclusion"`
	Actor       string `json:"actor,omitempty"`
	URL         string `json:"url,omitempty"`
	CompletedAt int64  `json:"completedAt"`
	Provenance  string `json:"provenance"`
	ReceivedAt  int64  `json:"receivedAt"`
	// DeliveredAt is when Hanzo Auto accepted the event; 0 while it is owed.
	DeliveredAt int64 `json:"deliveredAt"`
	// Tries counts delivery attempts, and LastError is why the last one failed.
	Tries     int    `json:"tries,omitempty"`
	LastError string `json:"lastError,omitempty"`
}

// dependency says repository Downstream's qualification waits for Upstream.
type dependency struct {
	ID            string `json:"id"`
	Org           string `json:"org"`
	Upstream      string `json:"upstream"`
	Downstream    string `json:"downstream"`
	Qualification string `json:"qualification"`
	// Ref keeps only upstream runs started on this branch; empty keeps all.
	Ref       string `json:"ref,omitempty"`
	CreatedBy string `json:"createdBy"`
	CreatedAt int64  `json:"createdAt"`
}

// satisfaction is one upstream commit that satisfied one dependency, and
// whether the event announcing it has been accepted by Auto.
type satisfaction struct {
	Dep         string `json:"dependency"`
	Org         string `json:"org"`
	Upstream    string `json:"upstream"`
	Downstream  string `json:"downstream"`
	Qualify     string `json:"qualification"`
	Commit      string `json:"commit"`
	Key         string `json:"key"`
	FiredAt     int64  `json:"firedAt"`
	DeliveredAt int64  `json:"deliveredAt"`
	Tries       int    `json:"tries,omitempty"`
	LastError   string `json:"lastError,omitempty"`
}

// attestation is a statement a named principal made about one commit.
type attestation struct {
	ID      string `json:"id"`
	Org     string `json:"org"`
	Repo    string `json:"repo"`
	Commit  string `json:"commit"`
	Kind    string `json:"kind"`
	Subject string `json:"subject,omitempty"` // an image digest, for deployed and live
	Service string `json:"service,omitempty"`
	Note    string `json:"note,omitempty"`
	By      string `json:"by"`
	At      int64  `json:"at"`
}

// The attestation kinds. Each is evidence for one Genesis state.
const (
	attestManual     = "manual_qualification"
	attestAuthorized = "release_authorization"
	attestDeployed   = "deployed"
	attestLive       = "live_acceptance"
)

type ledger struct{ db *sql.DB }

func openLedger(db *sql.DB) (*ledger, error) {
	l := &ledger{db: db}
	d := dialect.Of(db)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := d.Migrate(ctx, db, func(tx *sql.Tx) error {
		const ddl = `
CREATE TABLE IF NOT EXISTS ci_events (
  key          TEXT PRIMARY KEY,
  org          TEXT NOT NULL,
  repo         TEXT NOT NULL,
  run_id       BIGINT NOT NULL,
  attempt      INTEGER NOT NULL,
  workflow     TEXT NOT NULL DEFAULT '',
  event        TEXT NOT NULL DEFAULT '',
  ref          TEXT NOT NULL DEFAULT '',
  commit_sha   TEXT NOT NULL,
  conclusion   TEXT NOT NULL,
  actor        TEXT NOT NULL DEFAULT '',
  url          TEXT NOT NULL DEFAULT '',
  completed_at BIGINT NOT NULL DEFAULT 0,
  provenance   TEXT NOT NULL,
  received_at  BIGINT NOT NULL,
  delivered_at BIGINT NOT NULL DEFAULT 0,
  tries        INTEGER NOT NULL DEFAULT 0,
  last_error   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS ix_ci_events_commit ON ci_events(repo, commit_sha);
CREATE INDEX IF NOT EXISTS ix_ci_events_owed ON ci_events(delivered_at, received_at);

CREATE TABLE IF NOT EXISTS ci_deliveries (
  delivery TEXT PRIMARY KEY,
  key      TEXT NOT NULL,
  at       BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS ci_deps (
  id            TEXT PRIMARY KEY,
  org           TEXT NOT NULL,
  upstream      TEXT NOT NULL,
  downstream    TEXT NOT NULL,
  qualification TEXT NOT NULL,
  ref           TEXT NOT NULL DEFAULT '',
  created_by    TEXT NOT NULL,
  created_at    BIGINT NOT NULL,
  UNIQUE (upstream, downstream, qualification)
);

CREATE TABLE IF NOT EXISTS ci_satisfied (
  dep          TEXT NOT NULL,
  commit_sha   TEXT NOT NULL,
  key          TEXT NOT NULL,
  fired_at     BIGINT NOT NULL,
  delivered_at BIGINT NOT NULL DEFAULT 0,
  tries        INTEGER NOT NULL DEFAULT 0,
  last_error   TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (dep, commit_sha)
);

CREATE TABLE IF NOT EXISTS ci_attestations (
  id         TEXT PRIMARY KEY,
  org        TEXT NOT NULL,
  repo       TEXT NOT NULL,
  commit_sha TEXT NOT NULL,
  kind       TEXT NOT NULL,
  subject    TEXT NOT NULL DEFAULT '',
  service    TEXT NOT NULL DEFAULT '',
  note       TEXT NOT NULL DEFAULT '',
  by_user    TEXT NOT NULL,
  at         BIGINT NOT NULL,
  UNIQUE (repo, commit_sha, kind, subject)
);
`
		_, err := tx.ExecContext(ctx, ddl)
		return err
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ci migrate: %w", err)
	}
	return l, nil
}

func (l *ledger) Close() error { return l.db.Close() }

// record stores a completed run under its key. fresh is false when the key was
// already held; replay is true when the delivery id had been seen. Both leave the
// stored event untouched: the first report of an outcome is the one kept, so a
// later report cannot rewrite what a downstream already acted on.
func (l *ledger) record(ctx context.Context, e runEvent, delivery string, now time.Time) (fresh, replay bool, err error) {
	if err := dialect.Text(e.Org, e.Repo, e.Commit, e.Conclusion, e.Workflow, e.Ref, e.Actor, e.URL, delivery); err != nil {
		return false, false, fmt.Errorf("record run: %w", err)
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if delivery != "" {
		res, err := tx.ExecContext(ctx, `INSERT INTO ci_deliveries (delivery,key,at) VALUES ($1,$2,$3) ON CONFLICT(delivery) DO NOTHING`,
			delivery, e.Key, now.Unix())
		if err != nil {
			return false, false, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			replay = true
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO ci_events
(key,org,repo,run_id,attempt,workflow,event,ref,commit_sha,conclusion,actor,url,completed_at,provenance,received_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) ON CONFLICT(key) DO NOTHING`,
		e.Key, e.Org, e.Repo, e.Run, e.Attempt, e.Workflow, e.Event, e.Ref, e.Commit, e.Conclusion, e.Actor, e.URL,
		e.CompletedAt, e.Provenance, now.Unix())
	if err != nil {
		return false, false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, replay, tx.Commit()
}

const eventCols = `key,org,repo,run_id,attempt,workflow,event,ref,commit_sha,conclusion,actor,url,completed_at,provenance,received_at,delivered_at,tries,last_error`

func scanEvent(sc interface{ Scan(...any) error }) (runEvent, error) {
	var e runEvent
	err := sc.Scan(&e.Key, &e.Org, &e.Repo, &e.Run, &e.Attempt, &e.Workflow, &e.Event, &e.Ref, &e.Commit, &e.Conclusion,
		&e.Actor, &e.URL, &e.CompletedAt, &e.Provenance, &e.ReceivedAt, &e.DeliveredAt, &e.Tries, &e.LastError)
	return e, err
}

func (l *ledger) events(ctx context.Context, q string, args ...any) ([]runEvent, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT `+eventCols+` FROM ci_events `+q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []runEvent
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// owed lists events Auto has not accepted, oldest first.
func (l *ledger) owed(ctx context.Context, limit int) ([]runEvent, error) {
	return l.events(ctx, `WHERE delivered_at=0 ORDER BY received_at, key LIMIT $1`, limit)
}

// listEvents is the newest events, optionally of one repository or commit.
func (l *ledger) listEvents(ctx context.Context, repo, commit string, limit int) ([]runEvent, error) {
	q, args := `WHERE 1=1`, []any{}
	if repo != "" {
		args = append(args, repo)
		q += ` AND repo=$` + strconv.Itoa(len(args))
	}
	if commit != "" {
		args = append(args, commit)
		q += ` AND commit_sha=$` + strconv.Itoa(len(args))
	}
	args = append(args, limit)
	return l.events(ctx, q+` ORDER BY completed_at DESC, key DESC LIMIT $`+strconv.Itoa(len(args)), args...)
}

// onCommit is every event of one commit, newest first.
func (l *ledger) onCommit(ctx context.Context, repo, commit string) ([]runEvent, error) {
	return l.events(ctx, `WHERE repo=$1 AND commit_sha=$2 ORDER BY run_id DESC, attempt DESC`, repo, commit)
}

func (l *ledger) repos(ctx context.Context) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT repo FROM ci_events UNION SELECT upstream FROM ci_deps`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// delivered marks an event accepted, or counts the failed attempt.
func (l *ledger) delivered(ctx context.Context, key string, cause error, now time.Time) error {
	if cause == nil {
		_, err := l.db.ExecContext(ctx, `UPDATE ci_events SET delivered_at=$1, last_error='' WHERE key=$2`, now.Unix(), key)
		return err
	}
	_, err := l.db.ExecContext(ctx, `UPDATE ci_events SET tries=tries+1, last_error=$1 WHERE key=$2`, clip(cause.Error()), key)
	return err
}

func clip(s string) string {
	if len(s) > 500 {
		return s[:500]
	}
	return s
}

// ── dependencies ─────────────────────────────────────────────────────────────

var errExists = errors.New("ci: that dependency is already declared")

func (l *ledger) declare(ctx context.Context, d dependency) error {
	if err := dialect.Text(d.ID, d.Org, d.Upstream, d.Downstream, d.Qualification, d.Ref, d.CreatedBy); err != nil {
		return fmt.Errorf("declare dependency: %w", err)
	}
	res, err := l.db.ExecContext(ctx, `INSERT INTO ci_deps (id,org,upstream,downstream,qualification,ref,created_by,created_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(upstream,downstream,qualification) DO NOTHING`,
		d.ID, d.Org, d.Upstream, d.Downstream, d.Qualification, d.Ref, d.CreatedBy, d.CreatedAt)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errExists
	}
	return nil
}

func (l *ledger) deps(ctx context.Context, upstream string) ([]dependency, error) {
	q, args := `SELECT id,org,upstream,downstream,qualification,ref,created_by,created_at FROM ci_deps`, []any{}
	if upstream != "" {
		q += ` WHERE upstream=$1`
		args = append(args, upstream)
	}
	rows, err := l.db.QueryContext(ctx, q+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []dependency
	for rows.Next() {
		var d dependency
		if err := rows.Scan(&d.ID, &d.Org, &d.Upstream, &d.Downstream, &d.Qualification, &d.Ref, &d.CreatedBy, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// satisfy records that an upstream commit satisfied a dependency. It reports
// whether this call was the first: the primary key is the whole of "fire once".
func (l *ledger) satisfy(ctx context.Context, d dependency, commit string, now time.Time) (bool, error) {
	key := "dep/" + d.ID + "/" + commit
	res, err := l.db.ExecContext(ctx, `INSERT INTO ci_satisfied (dep,commit_sha,key,fired_at) VALUES ($1,$2,$3,$4) ON CONFLICT(dep,commit_sha) DO NOTHING`,
		d.ID, commit, key, now.Unix())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// owedSatisfactions are satisfied dependencies Auto has not been told of.
func (l *ledger) owedSatisfactions(ctx context.Context, limit int) ([]satisfaction, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT s.dep,d.org,d.upstream,d.downstream,d.qualification,s.commit_sha,s.key,s.fired_at,s.delivered_at,s.tries,s.last_error
FROM ci_satisfied s JOIN ci_deps d ON d.id=s.dep WHERE s.delivered_at=0 ORDER BY s.fired_at, s.key LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []satisfaction
	for rows.Next() {
		var s satisfaction
		if err := rows.Scan(&s.Dep, &s.Org, &s.Upstream, &s.Downstream, &s.Qualify, &s.Commit, &s.Key, &s.FiredAt, &s.DeliveredAt, &s.Tries, &s.LastError); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (l *ledger) satisfactionDelivered(ctx context.Context, s satisfaction, cause error, now time.Time) error {
	if cause == nil {
		_, err := l.db.ExecContext(ctx, `UPDATE ci_satisfied SET delivered_at=$1, last_error='' WHERE dep=$2 AND commit_sha=$3`, now.Unix(), s.Dep, s.Commit)
		return err
	}
	_, err := l.db.ExecContext(ctx, `UPDATE ci_satisfied SET tries=tries+1, last_error=$1 WHERE dep=$2 AND commit_sha=$3`, clip(cause.Error()), s.Dep, s.Commit)
	return err
}

// ── attestations ─────────────────────────────────────────────────────────────

// attest records a statement once. A second statement of the same kind about the
// same commit and subject returns the first: evidence is not rewritten.
func (l *ledger) attest(ctx context.Context, a attestation) (attestation, bool, error) {
	if err := dialect.Text(a.ID, a.Org, a.Repo, a.Commit, a.Kind, a.Subject, a.Service, a.Note, a.By); err != nil {
		return attestation{}, false, fmt.Errorf("attest: %w", err)
	}
	res, err := l.db.ExecContext(ctx, `INSERT INTO ci_attestations (id,org,repo,commit_sha,kind,subject,service,note,by_user,at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT(repo,commit_sha,kind,subject) DO NOTHING`,
		a.ID, a.Org, a.Repo, a.Commit, a.Kind, a.Subject, a.Service, a.Note, a.By, a.At)
	if err != nil {
		return attestation{}, false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return a, true, nil
	}
	prior, err := l.attestations(ctx, a.Repo, a.Commit, a.Kind)
	if err != nil || len(prior) == 0 {
		return attestation{}, false, fmt.Errorf("read prior attestation: %v", err)
	}
	for _, p := range prior {
		if p.Subject == a.Subject {
			return p, false, nil
		}
	}
	return prior[0], false, nil
}

func (l *ledger) attestations(ctx context.Context, repo, commit, kind string) ([]attestation, error) {
	q, args := `SELECT id,org,repo,commit_sha,kind,subject,service,note,by_user,at FROM ci_attestations WHERE repo=$1 AND commit_sha=$2`, []any{repo, commit}
	if kind != "" {
		q += ` AND kind=$3`
		args = append(args, kind)
	}
	rows, err := l.db.QueryContext(ctx, q+` ORDER BY at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []attestation
	for rows.Next() {
		var a attestation
		if err := rows.Scan(&a.ID, &a.Org, &a.Repo, &a.Commit, &a.Kind, &a.Subject, &a.Service, &a.Note, &a.By, &a.At); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ── qualification ────────────────────────────────────────────────────────────

// qualified reads a commit's runs and says whether the commit passed native CI:
// the LATEST attempt of each (workflow, event) completed with success, and at
// least one run exists. A superseded attempt is history; an earlier failure that
// a re-run fixed does not hold the commit red, and a re-run that failed does.
// Cancelled and skipped are not success: a commit nothing proved is not qualified.
func qualified(events []runEvent) (ok bool, latest []runEvent) {
	best := map[string]runEvent{}
	for _, e := range events {
		k := e.Workflow + "\x00" + e.Event
		if b, seen := best[k]; !seen || e.Run > b.Run || e.Run == b.Run && e.Attempt > b.Attempt {
			best[k] = e
		}
	}
	for _, e := range best {
		latest = append(latest, e)
	}
	if len(latest) == 0 {
		return false, nil
	}
	for _, e := range latest {
		if !strings.EqualFold(e.Conclusion, "success") {
			return false, latest
		}
	}
	return true, latest
}

// org is the org this ledger belongs to, read from its own rows. A ledger with
// no rows has nothing to sweep and answers false.
func (l *ledger) org(ctx context.Context) (string, bool) {
	var org string
	err := l.db.QueryRowContext(ctx, `SELECT org FROM ci_events UNION SELECT org FROM ci_deps LIMIT 1`).Scan(&org)
	return org, err == nil && org != ""
}

// idle says a sweep has nothing to come back for: no delivery owed and no
// dependency waiting on the forge. An idle org is let go until a request opens it.
func (l *ledger) idle(ctx context.Context) bool {
	var n int
	err := l.db.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM ci_events WHERE delivered_at=0) +
 (SELECT COUNT(*) FROM ci_satisfied WHERE delivered_at=0) +
 (SELECT COUNT(*) FROM ci_deps)`).Scan(&n)
	return err == nil && n == 0
}
