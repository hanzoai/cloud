package projects

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hanzoai/cloud/client"
	eventpeer "github.com/hanzoai/cloud/client/event"
	iampeer "github.com/hanzoai/cloud/client/iam"
	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/cloud/sdk/dialect"
	"github.com/hanzoai/cloud/sdk/principal"
	"github.com/zap-proto/zip"
)

// errMoveBlocked is a project that cannot be re-homed as it stands: the
// destination holds its slug, another org holds its name, or it has a site
// footprint the move does not carry. The wrapped text says which.
var errMoveBlocked = errors.New("projects: project cannot move")

// Move re-homes the project (from, slug) under org to, in one transaction: the row,
// the bare host that claims its name, and its stars. Nothing else about a project
// names its org, and the key column is never written, so the site tag already on
// the page keeps working and the next beacon resolves to the destination.
//
// A project with a site footprint is refused (errMoveBlocked): its bytes live under
// the source's prefix and its releases, deployments and custom hosts are keyed to
// the source's org, and none of that moves with a row. Neither does a slug the
// destination already holds. The checks and the writes share the transaction, so a
// project that passes is the project that moves. errNotFound when from holds no
// such project.
func (s *Store) Move(ctx context.Context, from, to, slug string, now int64) (Project, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return Project{}, fmt.Errorf("move: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	p, err := scanProject(tx.QueryRowContext(ctx, `SELECT `+projectCols+` FROM projects WHERE org=$1 AND slug=$2`, from, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, errNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("move: read: %w", err)
	}
	if err := movable(ctx, tx, p, to); err != nil {
		return Project{}, err
	}
	for _, w := range []struct {
		what, stmt string
		args       []any
	}{
		{"project", `UPDATE projects SET org=$1, namespace=$1, updated_at=$2 WHERE id=$3`, []any{to, now, p.ID}},
		{"host", `UPDATE site_hosts SET org=$1, updated_at=$2 WHERE host=$3 AND org=$4`, []any{to, now, p.Slug, from}},
		{"stars", `UPDATE project_stars SET org=$1 WHERE project_id=$2 AND org=$3`, []any{to, p.ID, from}},
	} {
		if _, err := tx.ExecContext(ctx, w.stmt, w.args...); err != nil {
			return Project{}, fmt.Errorf("move: %s: %w", w.what, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Project{}, fmt.Errorf("move: commit: %w", err)
	}
	p.Org, p.Namespace, p.UpdatedAt = to, to, now
	return p, nil
}

// movable is the footprint check Move makes inside its transaction. It answers nil
// or an errMoveBlocked naming the first thing in the way.
func movable(ctx context.Context, tx *sql.Tx, p Project, to string) error {
	switch {
	case p.Namespace != "" && p.Namespace != p.Org:
		return fmt.Errorf("%w: its site is kept under the namespace %s", errMoveBlocked, p.Namespace)
	case p.Status == "live" || p.CurrentDeploy != "" || p.CurrentRelease != "":
		return fmt.Errorf("%w: it has been published", errMoveBlocked)
	}
	for _, c := range []struct {
		why, query string
		args       []any
	}{
		{"the destination already holds the slug", `SELECT COUNT(*) FROM projects WHERE org=$1 AND slug=$2`, []any{to, p.Slug}},
		{"another org holds the name", `SELECT COUNT(*) FROM site_hosts WHERE host=$1 AND org<>$2`, []any{p.Slug, p.Org}},
		{"it has releases", `SELECT COUNT(*) FROM releases WHERE org=$1 AND slug=$2`, []any{p.Org, p.Slug}},
		{"it has deployments", `SELECT COUNT(*) FROM deployments WHERE project_id=$1`, []any{p.ID}},
		{"it has custom hosts", `SELECT COUNT(*) FROM site_hosts WHERE org=$1 AND slug=$2 AND host<>$2`, []any{p.Org, p.Slug}},
	} {
		var n int
		if err := tx.QueryRowContext(ctx, c.query, c.args...).Scan(&n); err != nil {
			return fmt.Errorf("move: check: %w", err)
		}
		if n > 0 {
			return fmt.Errorf("%w: %s", errMoveBlocked, c.why)
		}
	}
	return nil
}

// The two answers the move asks of other apps, held as values on the terms of
// apps/auto's member: production reaches IAM and the event plane over the plane,
// and a test substitutes both.
var (
	// administers reports whether sub administers org right now, as IAM answers it:
	// an owner or admin membership, or an admin at home (client.Roles.Admin). The
	// bit a token carries is not read; it may predate a demotion.
	administers = func(ctx context.Context, org, sub string) (bool, error) {
		got, err := iampeer.IAMRoles(zip.WithCaller(cloud.For(ctx, org), zip.Caller{Org: org, User: sub}))
		if err != nil {
			return false, err
		}
		return got != nil && got.Admin, nil
	}
	// eventMove copies one product's facts into the org the call acts for.
	eventMove = eventpeer.EventMove
)

// iamWait bounds each of the two questions a move asks IAM.
const iamWait = 5 * time.Second

// errMoveRefused is the one answer to every call that lacks the authority to move
// a project. It names no org and no project, so a refusal cannot be read for which
// check failed or whether the project exists.
var errMoveRefused = zip.ErrForbidden("a project moves only for a person who is an admin of both orgs")

// projectsMove names the project to take, from the path, and the org it comes from.
type projectsMove struct {
	// Slug is the project to move, from the path: the slug it holds in the org it
	// is leaving, and keeps in the one it joins.
	Slug string `json:"slug"`
	// From is the org the project leaves. The org the call acts in is the one it
	// joins; you pull a project in, you do not push it out.
	From string `json:"from"`
}

// projectsCopied is what the event copy found missing and added.
type projectsCopied struct {
	// Copied is how many of the project's events were added to the new org's
	// history. Zero on a repeat: everything was already there.
	Copied int `json:"copied"`
}

// projectsMoved is the project as it now stands and what came with it.
type projectsMoved struct {
	// Project is the project in its new org, under the same slug and the same key.
	Project projectsProject `json:"project"`
	// Events is the history that came across with it.
	Events projectsCopied `json:"events"`
}

// MoveProject takes a project from another org into yours, with its key and its
// event history.
//
// The key does not change, so the site tag already on the page keeps working and
// its next event lands in your org. Events the site sent before the move are copied
// into your org's history under the same project; the originals stay in the org
// the project left. The copy only adds, so calling again copies whatever has
// arrived since and nothing twice. If the copy fails after the project moved the
// answer is 502 and the project is already yours: call again to finish.
//
// You must be an admin of both orgs, asked of IAM now, with both in the
// organisations your sign-in carries, and acting as yourself rather than as an
// operator. Anything less is one refusal that says nothing about which. A project
// that has been published (releases, deployments, a live site or a custom domain)
// answers 409: its files stay under its old org's prefix, and that does not move. So
// does a slug your org already holds.
func (o ops) move(ctx context.Context, in *projectsMove) (*projectsMoved, error) {
	_, to, err := o.callerOf(ctx)
	if err != nil {
		return nil, err
	}
	from := strings.TrimSpace(in.From)
	if !o.mayMove(ctx, from, to) {
		return nil, errMoveRefused
	}
	slug := slugOf(in.Slug)
	p, err := o.s.State.store.Move(ctx, from, to, slug, time.Now().Unix())
	switch {
	case errors.Is(err, errNotFound):
		// The source holds nothing under the slug: an earlier call already moved it,
		// or it was never there. The destination's own row says which.
		if p, err = loadProject(o.s, ctx, to, slug); err != nil {
			return nil, err
		}
	case errors.Is(err, errMoveBlocked):
		return nil, zip.Errorf(http.StatusConflict, "%s", strings.TrimPrefix(err.Error(), "projects: "))
	case err != nil:
		return nil, zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
	moved, err := eventMove(cloud.For(ctx, to), &client.EventMoveIn{From: from, To: to, Product: p.Slug})
	if err != nil {
		o.s.Log.Warn("project moved; its events did not finish copying", "slug", p.Slug, "from", from, "to", to, "err", err)
		return nil, zip.Errorf(http.StatusBadGateway, "the project moved but its events did not finish copying: %v; call again to finish", err)
	}
	o.s.Log.Info("project moved", "slug", p.Slug, "from", from, "to", to, "copied", moved.Copied)
	return &projectsMoved{Project: toProject(p), Events: projectsCopied{Copied: moved.Copied}}, nil
}

// mayMove is the authority to move from one org to another: a validated person
// acting as themselves, both orgs in the membership set the boundary signed for
// them, and IAM saying right now that they administer each. Every doubt is a no,
// including an IAM that does not answer.
func (o ops) mayMove(ctx context.Context, from, to string) bool {
	sub, ok := principal.SubjectFrom(ctx)
	set := principal.OrgsFrom(ctx)
	switch {
	case !ok || sub == "" || from == "" || from == to || !orgPathSafe(from):
		return false
	case principal.ActFrom(ctx).Sub != "":
		return false
	case !slices.Contains(set, from) || !slices.Contains(set, to):
		return false
	}
	for _, org := range []string{to, from} {
		ictx, cancel := context.WithTimeout(ctx, iamWait)
		admin, err := administers(ictx, org, sub)
		cancel()
		if err != nil {
			o.s.Log.Warn("IAM did not say whether the caller administers the org; no project moved", "org", org, "err", err)
			return false
		}
		if !admin {
			return false
		}
	}
	return true
}
