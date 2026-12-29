package deploy

// store.go — what CD is told to run, in SQL.
//
// An app is a set of Kubernetes objects in one namespace, and a release is that set
// written down whole under a number that only goes up. The app's current release is what
// CD keeps the cluster at. Nothing else declares it: no repository, no file, no custom
// resource and no process's memory. Any replica answers a read or takes a release from
// these two tables, and whichever replica leads next finds a roll where the last left it.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sjson "k8s.io/apimachinery/pkg/util/json"

	_ "hanzo.ai/sqlite"
)

const subsystem = "deploy"

// The states of a release. It starts pending; the leader makes it rolling, then live or
// failed. A pending one that a newer release overtakes is superseded and never written.
const (
	statePending    = "pending"
	stateRolling    = "rolling"
	stateLive       = "live"
	stateFailed     = "failed"
	stateSuperseded = "superseded"
)

var (
	errNoApp = errors.New("no such app")
	errBusy  = errors.New("a release of it is still rolling out")
)

// ownedError refuses an object that another app already declares.
type ownedError struct{ object, app string }

func (e *ownedError) Error() string { return e.object + " belongs to the app " + e.app }

// App is one app and what the last pass found of it.
type App struct {
	Name      string
	Namespace string
	Probe     []string // addresses that must answer all through a roll
	Current   int64    // the release the cluster is kept at
	Sync      string
	Health    string
	Reason    string
	CheckedAt time.Time // zero until a pass has looked
	CreatedAt time.Time
}

// Cut is one release of an app, without its objects.
type Cut struct {
	App        string
	Number     int64
	Author     string
	Note       string
	Commit     string
	Images     []Used
	State      string
	Baseline   bool // the probes answered before it was written, so they must go on answering
	Reason     string
	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
}

// Used is the image one container of one workload runs.
type Used struct {
	Workload  string `json:"workload"`
	Container string `json:"container"`
	Image     string `json:"image"`
}

// Store is CD's two tables.
type Store struct {
	db *sql.DB
	d  dialect.Dialect
}

func openStore(dir string) (*Store, error) {
	return locus.Use(context.Background(), nil, namespace.System(), subsystem, dir, newStore)
}

func newStore(db *sql.DB) (*Store, error) {
	s := &Store{db: db, d: dialect.Of(db)}
	ctx := context.Background()
	err := s.d.Migrate(ctx, db, func(tx *sql.Tx) error {
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS deploy_apps (
			  name       TEXT PRIMARY KEY,
			  namespace  TEXT NOT NULL,
			  probe      TEXT NOT NULL DEFAULT '[]',
			  current    BIGINT NOT NULL,
			  sync       TEXT NOT NULL DEFAULT 'Unknown',
			  health     TEXT NOT NULL DEFAULT 'Unknown',
			  reason     TEXT NOT NULL DEFAULT '',
			  checked_at BIGINT NOT NULL DEFAULT 0,
			  created_at BIGINT NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS deploy_releases (
			  app         TEXT NOT NULL,
			  number      BIGINT NOT NULL,
			  objects     TEXT NOT NULL,
			  images      TEXT NOT NULL,
			  author      TEXT NOT NULL,
			  note        TEXT NOT NULL DEFAULT '',
			  revision    TEXT NOT NULL DEFAULT '',
			  state       TEXT NOT NULL,
			  baseline    BIGINT NOT NULL DEFAULT 0,
			  reason      TEXT NOT NULL DEFAULT '',
			  created_at  BIGINT NOT NULL,
			  started_at  BIGINT NOT NULL DEFAULT 0,
			  finished_at BIGINT NOT NULL DEFAULT 0,
			  PRIMARY KEY (app, number)
			)`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("deploy store: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func stamp(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func moment(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

const appColumns = `name, namespace, probe, current, sync, health, reason, checked_at, created_at`

func scanApp(row interface{ Scan(...any) error }) (App, error) {
	var a App
	var probe string
	var checked, created int64
	if err := row.Scan(&a.Name, &a.Namespace, &probe, &a.Current, &a.Sync, &a.Health, &a.Reason, &checked, &created); err != nil {
		return App{}, err
	}
	a.CheckedAt, a.CreatedAt = moment(checked), moment(created)
	return a, json.Unmarshal([]byte(probe), &a.Probe)
}

// apps is every app, by namespace then name.
func (s *Store) apps(ctx context.Context) ([]App, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+appColumns+` FROM deploy_apps ORDER BY namespace, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// app is one app, or errNoApp.
func (s *Store) app(ctx context.Context, name string) (App, error) {
	a, err := scanApp(s.db.QueryRowContext(ctx, `SELECT `+appColumns+` FROM deploy_apps WHERE name = $1`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return App{}, errNoApp
	}
	return a, err
}

const cutColumns = `app, number, images, author, note, revision, state, baseline, reason, created_at, started_at, finished_at`

func scanCut(row interface{ Scan(...any) error }) (Cut, error) {
	var c Cut
	var images string
	var baseline, created, started, finished int64
	if err := row.Scan(&c.App, &c.Number, &images, &c.Author, &c.Note, &c.Commit, &c.State, &baseline, &c.Reason, &created, &started, &finished); err != nil {
		return Cut{}, err
	}
	c.Baseline = baseline != 0
	c.CreatedAt, c.StartedAt, c.FinishedAt = moment(created), moment(started), moment(finished)
	return c, json.Unmarshal([]byte(images), &c.Images)
}

// cuts is an app's newest releases, newest first.
func (s *Store) cuts(ctx context.Context, app string, limit int) ([]Cut, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cutColumns+` FROM deploy_releases WHERE app = $1 ORDER BY number DESC LIMIT $2`, app, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cut
	for rows.Next() {
		c, err := scanCut(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// recent is every app's newest releases, newest first.
func (s *Store) recent(ctx context.Context, each int) (map[string][]Cut, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cutColumns+` FROM deploy_releases r
		WHERE number > (SELECT MAX(m.number) FROM deploy_releases m WHERE m.app = r.app) - $1 ORDER BY app, number DESC`, each)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]Cut{}
	for rows.Next() {
		c, err := scanCut(rows)
		if err != nil {
			return nil, err
		}
		out[c.App] = append(out[c.App], c)
	}
	return out, rows.Err()
}

// objects is what one release declares.
func (s *Store) objects(ctx context.Context, app string, number int64) ([]*unstructured.Unstructured, error) {
	return readObjects(ctx, s.db, app, number)
}

func readObjects(ctx context.Context, q dialect.Querier, app string, number int64) ([]*unstructured.Unstructured, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT objects FROM deploy_releases WHERE app = $1 AND number = $2`, app, number).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%s has no release %d", app, number)
	}
	if err != nil {
		return nil, err
	}
	return decode([]byte(raw))
}

// decode reads objects with whole numbers as int64, as the Kubernetes client does.
func decode(raw []byte) ([]*unstructured.Unstructured, error) {
	var maps []map[string]any
	if err := k8sjson.Unmarshal(raw, &maps); err != nil {
		return nil, err
	}
	out := make([]*unstructured.Unstructured, len(maps))
	for i, m := range maps {
		out[i] = &unstructured.Unstructured{Object: m}
	}
	return out, nil
}

func encode(objs []*unstructured.Unstructured) ([]byte, error) {
	maps := make([]map[string]any, len(objs))
	for i, o := range objs {
		maps[i] = o.Object
	}
	return json.Marshal(maps)
}

// record writes what runs now as the app's current release, making the app when it is
// new. It is refused while a release of the app is waiting or rolling.
func (s *Store) record(ctx context.Context, a App, c Cut, objs []*unstructured.Unstructured) (Cut, error) {
	return s.write(ctx, a.Name, func(tx *sql.Tx, now time.Time, last int64) (Cut, []*unstructured.Unstructured, error) {
		var busy int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM deploy_releases WHERE app = $1 AND state IN ($2, $3)`,
			a.Name, statePending, stateRolling).Scan(&busy); err != nil {
			return Cut{}, nil, err
		}
		if busy > 0 {
			return Cut{}, nil, errBusy
		}
		probe, err := json.Marshal(append([]string{}, a.Probe...))
		if err != nil {
			return Cut{}, nil, err
		}
		c.State, c.StartedAt, c.FinishedAt = stateLive, now, now
		_, err = tx.ExecContext(ctx, `INSERT INTO deploy_apps (name, namespace, probe, current, created_at) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (name) DO UPDATE SET namespace = excluded.namespace, probe = excluded.probe, current = excluded.current`,
			a.Name, a.Namespace, string(probe), last+1, stamp(now))
		return c, objs, err
	})
}

// add queues a release. change is given what the newest release still in play declares,
// so two releases made close together each keep what the other changed.
func (s *Store) add(ctx context.Context, c Cut, change func([]*unstructured.Unstructured) ([]*unstructured.Unstructured, error)) (Cut, error) {
	return s.write(ctx, c.App, func(tx *sql.Tx, _ time.Time, last int64) (Cut, []*unstructured.Unstructured, error) {
		if last == 0 {
			return Cut{}, nil, errNoApp
		}
		var base int64
		err := tx.QueryRowContext(ctx, `SELECT number FROM deploy_releases WHERE app = $1 AND state IN ($2, $3) ORDER BY number DESC LIMIT 1`,
			c.App, statePending, stateRolling).Scan(&base)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `SELECT current FROM deploy_apps WHERE name = $1`, c.App).Scan(&base)
		}
		if err != nil {
			return Cut{}, nil, err
		}
		var was []*unstructured.Unstructured
		if base > 0 {
			if was, err = readObjects(ctx, tx, c.App, base); err != nil {
				return Cut{}, nil, err
			}
		}
		objs, err := change(was)
		if err != nil {
			return Cut{}, nil, err
		}
		c.State = statePending
		_, err = tx.ExecContext(ctx, `UPDATE deploy_releases SET state = $1 WHERE app = $2 AND state = $3`, stateSuperseded, c.App, statePending)
		return c, objs, err
	})
}

// upsert creates the app with current=0 when it is new (or verifies that an
// existing app lives in a.Namespace so no caller can hijack an app in another
// namespace) and queues objs as the next pending release.
func (s *Store) upsert(ctx context.Context, a App, c Cut, objs []*unstructured.Unstructured) (Cut, error) {
	return s.write(ctx, a.Name, func(tx *sql.Tx, now time.Time, last int64) (Cut, []*unstructured.Unstructured, error) {
		probe, err := json.Marshal(append([]string{}, a.Probe...))
		if err != nil {
			return Cut{}, nil, err
		}
		if last == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO deploy_apps (name, namespace, probe, current, created_at) VALUES ($1, $2, $3, 0, $4)`,
				a.Name, a.Namespace, string(probe), stamp(now)); err != nil {
				return Cut{}, nil, err
			}
		} else {
			var existingNS string
			if err := tx.QueryRowContext(ctx, `SELECT namespace FROM deploy_apps WHERE name = $1`, a.Name).Scan(&existingNS); err != nil {
				return Cut{}, nil, err
			}
			if existingNS != a.Namespace {
				return Cut{}, nil, &ownedError{object: "app/" + a.Name, app: existingNS}
			}
			if len(a.Probe) > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE deploy_apps SET probe = $1 WHERE name = $2`, string(probe), a.Name); err != nil {
					return Cut{}, nil, err
				}
			}
		}
		c.State = statePending
		_, err = tx.ExecContext(ctx, `UPDATE deploy_releases SET state = $1 WHERE app = $2 AND state = $3`, stateSuperseded, a.Name, statePending)
		return c, objs, err
	})
}

// latestObjects returns the objects declared by an app's newest release in play
// (pending or rolling), falling back to its current live release.
func (s *Store) latestObjects(ctx context.Context, app string) ([]*unstructured.Unstructured, error) {
	var base int64
	err := s.db.QueryRowContext(ctx, `SELECT number FROM deploy_releases WHERE app = $1 AND state IN ($2, $3) ORDER BY number DESC LIMIT 1`,
		app, statePending, stateRolling).Scan(&base)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.db.QueryRowContext(ctx, `SELECT current FROM deploy_apps WHERE name = $1`, app).Scan(&base)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoApp
	}
	if err != nil {
		return nil, err
	}
	if base == 0 {
		err = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(number), 0) FROM deploy_releases WHERE app = $1`, app).Scan(&base)
		if err != nil || base == 0 {
			return nil, err
		}
	}
	return readObjects(ctx, s.db, app, base)
}

// remove deletes an app and its releases ONLY when the app lives in namespace,
// returning its latest declared objects so the caller can tear down owned cluster
// workloads. Returns found=false when absent or in a different namespace.
func (s *Store) remove(ctx context.Context, name, namespace string) ([]*unstructured.Unstructured, bool, error) {
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var existingNS string
	var current int64
	err = tx.QueryRowContext(ctx, `SELECT namespace, current FROM deploy_apps WHERE name = $1`, name).Scan(&existingNS, &current)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && existingNS != namespace) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	num := current
	if num == 0 {
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(number), 0) FROM deploy_releases WHERE app = $1`, name).Scan(&num)
	}
	var objs []*unstructured.Unstructured
	if num > 0 {
		if objs, err = readObjects(ctx, tx, name, num); err != nil {
			return nil, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM deploy_releases WHERE app = $1`, name); err != nil {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM deploy_apps WHERE name = $1`, name); err != nil {
		return nil, false, err
	}
	return objs, true, tx.Commit()
}

// write appends one release under the next number, after checking that no other app
// declares any of its objects.
func (s *Store) write(ctx context.Context, app string, build func(tx *sql.Tx, now time.Time, last int64) (Cut, []*unstructured.Unstructured, error)) (Cut, error) {
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return Cut{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var last int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(number), 0) FROM deploy_releases WHERE app = $1`, app).Scan(&last); err != nil {
		return Cut{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	c, objs, err := build(tx, now, last)
	if err != nil {
		return Cut{}, err
	}
	if err := unowned(ctx, tx, app, objs); err != nil {
		return Cut{}, err
	}
	c.App, c.Number, c.CreatedAt, c.Images = app, last+1, now, used(objs)
	raw, err := encode(objs)
	if err != nil {
		return Cut{}, err
	}
	images, err := json.Marshal(c.Images)
	if err != nil {
		return Cut{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO deploy_releases (app, number, objects, images, author, note, revision, state, created_at, started_at, finished_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		c.App, c.Number, string(raw), string(images), c.Author, c.Note, c.Commit, c.State, stamp(c.CreatedAt), stamp(c.StartedAt), stamp(c.FinishedAt)); err != nil {
		return Cut{}, err
	}
	return c, tx.Commit()
}

// unowned refuses objs when another app declares one of them, in its current release or
// in one on its way.
func unowned(ctx context.Context, tx *sql.Tx, app string, objs []*unstructured.Unstructured) error {
	mine := map[string]bool{}
	for _, o := range objs {
		mine[o.GetNamespace()+"/"+id(o)] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.app, r.objects FROM deploy_releases r JOIN deploy_apps a ON a.name = r.app
		WHERE r.app <> $1 AND (r.number = a.current OR r.state IN ($2, $3))`, app, statePending, stateRolling)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var other, raw string
		if err := rows.Scan(&other, &raw); err != nil {
			return err
		}
		theirs, err := decode([]byte(raw))
		if err != nil {
			return err
		}
		for _, o := range theirs {
			if mine[o.GetNamespace()+"/"+id(o)] {
				return &ownedError{object: id(o), app: other}
			}
		}
	}
	return rows.Err()
}

// next is the release the leader must work on: the one already rolling, else the one
// waiting. False is none.
func (s *Store) next(ctx context.Context, app string) (Cut, bool, error) {
	c, err := scanCut(s.db.QueryRowContext(ctx, `SELECT `+cutColumns+` FROM deploy_releases WHERE app = $1 AND state IN ($2, $3) ORDER BY number LIMIT 1`,
		app, statePending, stateRolling))
	if errors.Is(err, sql.ErrNoRows) {
		return Cut{}, false, nil
	}
	return c, err == nil, err
}

// start marks a waiting release rolling. False is one that was superseded first.
func (s *Store) start(ctx context.Context, c *Cut, baseline bool) (bool, error) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	was := 0
	if baseline {
		was = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE deploy_releases SET state = $1, baseline = $2, started_at = $3 WHERE app = $4 AND number = $5 AND state = $6`,
		stateRolling, was, stamp(at), c.App, c.Number, statePending)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	c.State, c.Baseline, c.StartedAt = stateRolling, baseline, at
	return true, nil
}

// finish ends a release as live, which makes it the current one, or as failed.
func (s *Store) finish(ctx context.Context, c Cut, state, reason string) error {
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE deploy_releases SET state = $1, reason = $2, finished_at = $3 WHERE app = $4 AND number = $5 AND state IN ($6, $7)`,
		state, reason, stamp(time.Now()), c.App, c.Number, statePending, stateRolling)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, fmt.Errorf("release %d of %s was already finished", c.Number, c.App))
	}
	if state == stateLive {
		if _, err := tx.ExecContext(ctx, `UPDATE deploy_apps SET current = $1 WHERE name = $2`, c.Number, c.App); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// observe records what a pass found.
func (s *Store) observe(ctx context.Context, app, sync, health, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploy_apps SET sync = $1, health = $2, reason = $3, checked_at = $4 WHERE name = $5`,
		sync, health, reason, stamp(time.Now()), app)
	return err
}
