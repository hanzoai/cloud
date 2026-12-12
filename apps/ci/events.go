package ci

// events.go — ci.run.completed: from the forge's completion of a run to Hanzo
// Auto's durable trigger engine, without anyone polling the forge.
//
//	forge ──signed workflow_run──▶ apps/provider (HMAC verified)
//	                                   │ plane: ci_run_record (org = the namespace's org)
//	                                   ▼
//	                       ledger.record  ── key repo#run#attempt, once
//	                                   │
//	                                   ├─▶ Auto: ci.run.completed       (key = event key)
//	                                   └─▶ dependencies: upstream commit qualified?
//	                                          └─▶ Auto: ci.dependency.satisfied (key = dep/commit)
//
// Every arrow is durable in the same way: the row is written first, and delivery
// to Auto is an owed obligation the sweep keeps trying until Auto accepts it.
// Auto's own dedupe (the key becomes the run id) makes the retry safe, so a
// crash between "accepted" and "marked delivered" costs a no-op, never a second
// run. The reconciler reads the forge with the deployment's own IAM identity for
// the repositories the ledger knows, so a delivery lost to an outage is found
// without a human redelivering it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/client"
	autopeer "hanzo.ai/cloud/client/auto"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/namespace"
	"zap-proto.io/zip"
)

// Event names Auto flows subscribe to: provider "ci", trigger "run.completed".
const (
	eventSource    = "ci"
	eventCompleted = "run.completed"
	eventSatisfied = "dependency.satisfied"
)

// sweepEvery is how often owed deliveries are retried; reconcileEvery is how many
// sweeps pass between reads of the forge.
var (
	sweepEvery     = 30 * time.Second
	reconcileEvery = 10
)

const (
	owedBatch   = 100
	ciBudget    = 10 * time.Second
	runsPerRead = 30
)

// service is what the mounted ci app holds beside the dashboard: the per-org
// ledger stores, the forge it reads, and the sweep.
type service struct {
	stores *cloud.OrgStore[*ledger]
	forge  source
	log    luxlog.Logger
	stop   context.CancelFunc
	done   chan struct{}
}

// current is the service the plane op answers from; the plane handler has no
// receiver to carry it.
var current atomic.Pointer[service]

// forgeOf is the forge a new service reads. It is a variable so the one place
// that dials the real forge is the one place a test replaces.
var forgeOf source = forgeSource{}

// source is every read ci makes of the forge, with the deployment's own identity.
type source interface {
	// Merged reports whether sha is reachable from the repository's default branch.
	Merged(ctx context.Context, owner, name, sha string) (bool, error)
	// Smoked returns the commit the pipeline recorded an image digest was built
	// from, refs/tags/smoked/sha256-<hex>, and whether there is such a record.
	Smoked(ctx context.Context, owner, name, digest string) (string, bool, error)
	// Runs lists the newest runs of a repository.
	Runs(ctx context.Context, owner, name string, limit int) ([]forge.Run, error)
}

// the single hand-off to Auto, replaceable by a test.
var deliverToAuto = func(ctx context.Context, org string, ev *client.ProductEvent) error {
	ctx, cancel := context.WithTimeout(cloud.For(ctx, org), ciBudget)
	defer cancel()
	_, err := autopeer.AutoEventDeliver(ctx, ev)
	return err
}

func (s *service) ledger(org string) (*ledger, error) {
	if s == nil || s.stores == nil {
		return nil, zip.Errorf(503, "ci: the ledger is not configured on this deployment")
	}
	// The org's own namespace, not a project's: a restart finds again only the
	// org-level stores the pending marks name, and the ledger is the org's.
	ns, err := principal.OrgOnDisk(org)
	if err != nil {
		return nil, zip.ErrBadRequest("ci: not an org")
	}
	l, err := s.stores.For(ns)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger is unavailable: %v", err)
	}
	return l, nil
}

// plane op: a verified report of one completed run, for the caller's org.
func exposeRunRecord() {
	cloud.Plane().Post("/ci/runs/record", planeRecord,
		zip.WithOperationID(client.CiRunRecord),
		zip.WithSummary("Record a completed forge run in the caller's ledger"))
}

// planeRecord records a completed run reported by apps/provider after it verified
// the forge's signature, or by the reconciler. The org is the caller's plane
// identity and must be the org the repository's forge namespace maps to, so one
// org's report can never write another's ledger.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func planeRecord(ctx context.Context, in *client.CiRunIn) (*client.CiRunRecorded, error) {
	org := cloud.Who(ctx).Org
	if org == "" {
		return nil, zip.ErrForbidden("ci: org required")
	}
	return current.Load().ingest(ctx, org, in)
}

// ingest validates and records one completed run, then tries the deliveries it
// owes. A delivery that fails is not an error of the report: the event is
// durable and the sweep owes it.
func (s *service) ingest(ctx context.Context, org string, in *client.CiRunIn) (*client.CiRunRecorded, error) {
	owner, name, ok := splitRepo(in.Repo)
	if !ok {
		return nil, zip.ErrBadRequest("ci: repo is owner/name")
	}
	if want, err := forge.Org(owner); err != nil || want != org {
		return nil, zip.ErrForbidden("ci: this namespace is not this org's")
	}
	if !fullSHA(in.Commit) {
		return nil, zip.ErrBadRequest("ci: commit must be a full 40-character sha")
	}
	if in.Run <= 0 || strings.TrimSpace(in.Conclusion) == "" {
		return nil, zip.ErrBadRequest("ci: a completed run names its id and its conclusion")
	}
	switch in.Provenance {
	case "webhook", "reconcile":
	default:
		return nil, zip.ErrBadRequest("ci: provenance is webhook or reconcile")
	}
	l, err := s.ledger(org)
	if err != nil {
		return nil, err
	}
	attempt := max(in.Attempt, 1)
	e := runEvent{
		Key: eventKey(owner+"/"+name, in.Run, attempt), Org: org, Repo: owner + "/" + name, Run: in.Run, Attempt: attempt,
		Workflow: in.Workflow, Event: in.Event, Ref: in.Ref, Commit: strings.ToLower(in.Commit), Conclusion: strings.ToLower(in.Conclusion),
		Actor: in.Actor, URL: in.URL, CompletedAt: in.CompletedAt, Provenance: in.Provenance,
	}
	fresh, replay, err := l.record(ctx, e, in.Delivery, time.Now())
	if err != nil {
		return nil, zip.Errorf(503, "ci: the run could not be recorded: %v", err)
	}
	if fresh {
		s.settle(ctx, l, e.Repo)
	}
	return &client.CiRunRecorded{Key: e.Key, Fresh: fresh, Replay: replay}, nil
}

// settle evaluates the dependencies of a repository and pays what is owed, in one
// bounded pass. It is what ingest runs after a new event and what the sweep runs
// for every ledger; both are the same function so the two cannot disagree.
func (s *service) settle(ctx context.Context, l *ledger, repo string) {
	if err := s.fire(ctx, l, repo); err != nil {
		s.warn("dependency evaluation failed", err)
	}
	s.pay(ctx, l)
}

func (s *service) warn(msg string, err error) {
	if s.log != nil {
		s.log.Warn("ci: "+msg, "err", err)
	}
}

// fire marks every dependency whose upstream commit has qualified. repo "" means
// every dependency in the ledger (the reconcile pass).
func (s *service) fire(ctx context.Context, l *ledger, repo string) error {
	deps, err := l.deps(ctx, repo)
	if err != nil {
		return err
	}
	for _, d := range deps {
		evs, err := l.events(ctx, `WHERE repo=$1 ORDER BY completed_at DESC, run_id DESC LIMIT 200`, d.Upstream)
		if err != nil {
			return err
		}
		busy, err := s.inflight(ctx, d.Upstream)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, e := range evs {
			if seen[e.Commit] || d.Ref != "" && e.Ref != d.Ref {
				continue
			}
			seen[e.Commit] = true
			if busy[strings.ToLower(e.Commit)] {
				continue // a workflow of this commit is still running: it has not qualified yet
			}
			onCommit, err := l.onCommit(ctx, d.Upstream, e.Commit)
			if err != nil {
				return err
			}
			if ok, _ := qualified(onCommit); !ok {
				continue
			}
			if _, err := l.satisfy(ctx, d, e.Commit, time.Now()); err != nil {
				return err
			}
		}
	}
	return nil
}

// inflight is the commits of repo that have a run the forge has not finished. The
// ledger holds only completed runs, so without this the first workflow of a push
// to finish would qualify a commit whose other workflows are still running. A
// forge that cannot be read is an error: the commit waits for the next pass.
func (s *service) inflight(ctx context.Context, repo string) (map[string]bool, error) {
	busy := map[string]bool{}
	if s.forge == nil {
		return busy, nil
	}
	owner, name, ok := splitRepo(repo)
	if !ok {
		return busy, nil
	}
	runs, err := s.forge.Runs(ctx, owner, name, runsPerRead)
	if err != nil {
		return nil, fmt.Errorf("read runs of %s: %w", repo, err)
	}
	for _, r := range runs {
		if r.Status != "completed" {
			busy[strings.ToLower(r.SHA)] = true
		}
	}
	return busy, nil
}

// pay delivers everything the ledger owes Auto, oldest first. Auto accepting an
// event it has already seen is success, which is what makes a retry after a lost
// acknowledgement harmless.
func (s *service) pay(ctx context.Context, l *ledger) (delivered int) {
	events, err := l.owed(ctx, owedBatch)
	if err == nil {
		for _, e := range events {
			err := deliverToAuto(ctx, e.Org, completedEvent(e))
			_ = l.delivered(ctx, e.Key, err, time.Now())
			if err == nil {
				delivered++
			}
		}
	}
	sats, err := l.owedSatisfactions(ctx, owedBatch)
	if err == nil {
		for _, st := range sats {
			err := deliverToAuto(ctx, st.Org, satisfiedEvent(st))
			_ = l.satisfactionDelivered(ctx, st, err, time.Now())
			if err == nil {
				delivered++
			}
		}
	}
	return delivered
}

func completedEvent(e runEvent) *client.ProductEvent {
	payload, _ := json.Marshal(map[string]any{
		"repo": e.Repo, "run": e.Run, "attempt": e.Attempt, "workflow": e.Workflow, "event": e.Event,
		"ref": e.Ref, "commit": e.Commit, "conclusion": e.Conclusion, "actor": e.Actor, "url": e.URL,
		"completedAt": e.CompletedAt, "provenance": e.Provenance,
	})
	return &client.ProductEvent{Source: eventSource, Name: eventCompleted, Key: e.Key, Payload: payload}
}

func satisfiedEvent(s satisfaction) *client.ProductEvent {
	payload, _ := json.Marshal(map[string]any{
		"dependency": s.Dep, "upstream": s.Upstream, "downstream": s.Downstream,
		"qualification": s.Qualify, "commit": s.Commit,
	})
	return &client.ProductEvent{Source: eventSource, Name: eventSatisfied, Key: s.Key, Payload: payload}
}

// reconcile reads the forge for the repositories the ledger knows and records any
// completed run it has not been told of. It is the recovery path for a delivery
// the forge never made or this service never received.
func (s *service) reconcile(ctx context.Context, l *ledger, org string) (recorded int, err error) {
	repos, err := l.repos(ctx)
	if err != nil {
		return 0, err
	}
	var failed []string
	for _, repo := range repos {
		owner, name, ok := splitRepo(repo)
		if !ok {
			continue
		}
		if want, werr := forge.Org(owner); werr != nil || want != org {
			continue
		}
		runs, rerr := s.forge.Runs(ctx, owner, name, runsPerRead)
		if rerr != nil {
			failed = append(failed, repo+": "+rerr.Error())
			continue
		}
		for _, r := range runs {
			if r.Status != "completed" || r.Conclusion == "" || !fullSHA(r.SHA) {
				continue
			}
			out, ierr := s.ingest(ctx, org, &client.CiRunIn{
				Repo: repo, Run: r.ID, Attempt: r.Attempt, Workflow: r.Workflow, Event: r.Event, Ref: r.Ref,
				Commit: r.SHA, Conclusion: r.Conclusion, Actor: r.Actor, URL: r.URL,
				CompletedAt: r.EndedAt.Unix(), Provenance: "reconcile",
			})
			if ierr != nil {
				return recorded, ierr
			}
			if out.Fresh {
				recorded++
			}
		}
	}
	if len(failed) > 0 {
		// Every repository that could be read was, and what could not is said.
		return recorded, fmt.Errorf("the forge could not be read for: %s", strings.Join(failed, "; "))
	}
	return recorded, nil
}

// start begins the sweep. The first pass runs at once, which is restart
// recovery: whatever was owed when the last process died is paid before the
// first tick.
func (s *service) start() {
	ctx, cancel := context.WithCancel(context.Background())
	s.stop, s.done = cancel, make(chan struct{})
	go func() {
		defer close(s.done)
		for n := 0; ; n++ {
			s.sweep(ctx, n%reconcileEvery == 0)
			select {
			case <-ctx.Done():
				return
			case <-time.After(sweepEvery):
			}
		}
	}()
}

// sweep visits every ledger this process holds.
func (s *service) sweep(ctx context.Context, read bool) {
	started := time.Now()
	_ = s.stores.Each(func(ns namespace.Namespace, l *ledger, err error) {
		if err != nil || l == nil || ctx.Err() != nil {
			return
		}
		org, ok := l.org(ctx)
		if !ok {
			return
		}
		s.settle(ctx, l, "") // what is owed goes out before a slow forge is asked anything
		if read && s.forge != nil {
			if _, err := s.reconcile(ctx, l, org); err == nil {
				s.settle(ctx, l, "")
			}
		}
		if l.idle(ctx) {
			s.stores.Settle(ns, started)
		}
	})
}

// Shutdown stops the sweep and closes the stores.
func (s *service) shutdown() {
	if s == nil {
		return
	}
	if s.stop != nil {
		s.stop()
		<-s.done
	}
	if s.stores != nil {
		_ = s.stores.CloseAll()
	}
}

// splitRepo parses owner/name.
func splitRepo(repo string) (owner, name string, ok bool) {
	owner, name, ok = strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" || strings.ContainsAny(name, "/ \t\n") || strings.ContainsAny(owner, " \t\n") {
		return "", "", false
	}
	return owner, name, true
}

// fullSHA is a 40-hex commit name. A short sha or a branch is refused rather than
// matched loosely: "nothing ran" must never be an answer to a wrong question.
func fullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range strings.ToLower(s) {
		if c < '0' || c > '9' && c < 'a' || c > 'f' {
			return false
		}
	}
	return true
}

var errNoForge = errors.New("ci: the forge is not configured on this deployment")

// forgeSource reads the forge with the deployment's own IAM identity.
type forgeSource struct{}

func (forgeSource) machine(ctx context.Context) (*forge.Client, error) {
	c, err := forge.Dial(ctx, cloud.KMSPeer{})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errNoForge, err)
	}
	return c.Machine(), nil
}

func (f forgeSource) Merged(ctx context.Context, owner, name, sha string) (bool, error) {
	c, err := f.machine(ctx)
	if err != nil {
		return false, err
	}
	repo, err := c.Repo(ctx, owner, name)
	if err != nil {
		return false, err
	}
	if repo.Branch == "" {
		return false, fmt.Errorf("forge: %s/%s names no default branch", owner, name)
	}
	if _, err := c.Resolve(ctx, owner, name, sha); err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return false, nil // the forge has no such commit: it is not merged
		}
		return false, err
	}
	beyond, _, err := c.Compare(ctx, owner, name, repo.Branch, sha)
	if err != nil {
		return false, err
	}
	return len(beyond) == 0, nil
}

func (f forgeSource) Smoked(ctx context.Context, owner, name, digest string) (string, bool, error) {
	c, err := f.machine(ctx)
	if err != nil {
		return "", false, err
	}
	hex := strings.TrimPrefix(digest, "sha256:")
	refs, err := c.Refs(ctx, owner, name, "tags/smoked/sha256-"+hex)
	if err != nil {
		return "", false, err
	}
	for _, r := range refs {
		if r.Name == "refs/tags/smoked/sha256-"+hex && !r.Annotated {
			return r.SHA, true, nil
		}
	}
	return "", false, nil
}

func (f forgeSource) Runs(ctx context.Context, owner, name string, limit int) ([]forge.Run, error) {
	c, err := f.machine(ctx)
	if err != nil {
		return nil, err
	}
	return c.Runs(ctx, owner, name, forge.RunQuery{Limit: limit})
}
