package ci

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
)

const (
	repo   = "hanzoai/cloud"
	down   = "hanzoai/universe"
	shaA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digest = "sha256:0000000000000000000000000000000000000000000000000000000000000001"
)

// fakeForge is the forge as ci reads it, with every answer settable.
type fakeForge struct {
	mu     sync.Mutex
	merged map[string]bool
	smoked map[string]string // digest -> commit
	runs   map[string][]forge.Run
	down   error // every read fails with it
}

func (f *fakeForge) read() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.down
}

func (f *fakeForge) Merged(_ context.Context, _, _, sha string) (bool, error) {
	if err := f.read(); err != nil {
		return false, err
	}
	return f.merged[sha], nil
}

func (f *fakeForge) Smoked(_ context.Context, _, _, d string) (string, bool, error) {
	if err := f.read(); err != nil {
		return "", false, err
	}
	c, ok := f.smoked[d]
	return c, ok, nil
}

func (f *fakeForge) Runs(_ context.Context, owner, name string, _ int) ([]forge.Run, error) {
	if err := f.read(); err != nil {
		return nil, err
	}
	return f.runs[owner+"/"+name], nil
}

// auto is Hanzo Auto as ci sees it: it records what it accepted and fails on demand.
type auto struct {
	mu       sync.Mutex
	accepted map[string]*client.ProductEvent
	calls    int
	fail     error
}

func (a *auto) deliver(_ context.Context, org string, ev *client.ProductEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if a.fail != nil {
		return a.fail
	}
	if a.accepted == nil {
		a.accepted = map[string]*client.ProductEvent{}
	}
	a.accepted[org+"|"+ev.Source+"."+ev.Name+"|"+ev.Key] = ev
	return nil
}

func (a *auto) names() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for k := range a.accepted {
		out = append(out, k)
	}
	return out
}

func (a *auto) failWith(err error) {
	a.mu.Lock()
	a.fail = err
	a.mu.Unlock()
}

type rig struct {
	app  *zip.App
	svc  *service
	f    *fakeForge
	auto *auto
}

// boot mounts ci over dir with the fakes, as a process start does.
func boot(t *testing.T, dir string, f *fakeForge, a *auto) *rig {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", dir)
	t.Setenv("CI_GIT_BASE", "http://127.0.0.1:1") // the runs board is not under test
	cloud.ResetPlane()
	was, wasEvery, wasForge := deliverToAuto, sweepEvery, forgeOf
	deliverToAuto, forgeOf = a.deliver, f
	sweepEvery = time.Hour // a pass at start, then only when a test asks
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	svc := current.Load()
	if svc == nil {
		t.Fatal("no ledger mounted")
	}
	t.Cleanup(func() {
		_ = Shutdown()
		deliverToAuto, sweepEvery, forgeOf = was, wasEvery, wasForge
	})
	return &rig{app: app, svc: svc, f: f, auto: a}
}

func newRig(t *testing.T) *rig {
	return boot(t, t.TempDir(), &fakeForge{merged: map[string]bool{}, smoked: map[string]string{}, runs: map[string][]forge.Run{}}, &auto{})
}

func (r *rig) ctx() context.Context { return context.Background() }

func (r *rig) ledger(org string) *ledger {
	l, err := r.svc.ledger(org)
	if err != nil {
		panic(err)
	}
	return l
}

func run(id int64, attempt int, workflow, conclusion, sha string) *client.CiRunIn {
	return &client.CiRunIn{Repo: repo, Run: id, Attempt: attempt, Workflow: workflow, Event: "push", Ref: "main",
		Commit: sha, Conclusion: conclusion, Provenance: "webhook", CompletedAt: 1000 + id}
}

var (
	member = map[string]string{"X-User-Id": "u-1", "X-Org-Id": "hanzo"}
	other  = map[string]string{"X-User-Id": "u-2", "X-Org-Id": "lux"}
	super  = map[string]string{"X-User-Id": "u-root", "X-Org-Id": "hanzo", "X-User-IsAdmin": "true"}
	robot  = map[string]string{"X-User-Id": "app:cd", "X-Org-Id": "hanzo"}
)

func (r *rig) call(t *testing.T, method, path string, h map[string]string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = strings.NewReader(string(b))
	}
	rq := httptest.NewRequest(method, path, rdr)
	rq.Header.Set("Content-Type", "application/json")
	for k, v := range h {
		rq.Header.Set(k, v)
	}
	resp, err := r.app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func must[T any](t *testing.T, code int, body []byte, want int) T {
	t.Helper()
	if code != want {
		t.Fatalf("status %d, want %d: %s", code, want, body)
	}
	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	return v
}

// ── idempotency, provenance, replay ──────────────────────────────────────────

// A completed run is one event under repo, run id and attempt, however many times
// and by whichever path it is reported; a new attempt is a new event.
func TestARunIsOneEventPerRepoRunAndAttempt(t *testing.T) {
	r := newRig(t)
	first, err := r.svc.ingest(r.ctx(), "hanzo", run(7, 1, "ci", "success", shaA))
	if err != nil || !first.Fresh || first.Key != "hanzoai/cloud#7#1" {
		t.Fatalf("first = %+v, %v", first, err)
	}
	again := run(7, 1, "ci", "success", shaA)
	again.Provenance = "reconcile" // the other path reports the same outcome
	second, err := r.svc.ingest(r.ctx(), "hanzo", again)
	if err != nil || second.Fresh || second.Key != first.Key {
		t.Fatalf("second = %+v, %v; the same outcome by the other path must not be a new event", second, err)
	}
	if third, _ := r.svc.ingest(r.ctx(), "hanzo", run(7, 0, "ci", "success", shaA)); third.Fresh {
		t.Fatal("attempt 0 recorded a second event for attempt 1")
	}
	rerun, _ := r.svc.ingest(r.ctx(), "hanzo", run(7, 2, "ci", "failure", shaA))
	if !rerun.Fresh || rerun.Key != "hanzoai/cloud#7#2" {
		t.Fatalf("a re-run attempt = %+v", rerun)
	}
	code, body := r.call(t, "GET", "/v1/ci/events?repo="+repo, member, nil)
	list := must[eventList](t, code, body, 200)
	if len(list.Data) != 2 {
		t.Fatalf("events = %d, want 2: %+v", len(list.Data), list.Data)
	}
	for _, e := range list.Data {
		if e.Key == "hanzoai/cloud#7#1" && e.Provenance != "webhook" {
			t.Fatalf("the first report's provenance was rewritten: %q", e.Provenance)
		}
	}
}

// A delivery id seen before is a replay, whatever its body claims: it changes
// nothing, including an attempt to rewrite an outcome.
func TestAReplayedDeliveryChangesNothing(t *testing.T) {
	r := newRig(t)
	in := run(9, 1, "ci", "success", shaA)
	in.Delivery = "d-1"
	if out, err := r.svc.ingest(r.ctx(), "hanzo", in); err != nil || !out.Fresh || out.Replay {
		t.Fatalf("first delivery = %+v, %v", out, err)
	}
	forged := run(9, 1, "ci", "failure", shaB) // same delivery id, a different story
	forged.Delivery = "d-1"
	out, err := r.svc.ingest(r.ctx(), "hanzo", forged)
	if err != nil || out.Fresh || !out.Replay {
		t.Fatalf("replay = %+v, %v", out, err)
	}
	es, _ := r.ledger("hanzo").listEvents(r.ctx(), repo, "", 10)
	if len(es) != 1 || es[0].Conclusion != "success" || es[0].Commit != shaA {
		t.Fatalf("a replay rewrote the ledger: %+v", es)
	}
}

// An org records only runs of its own namespaces, and a malformed report is
// refused before it is stored.
func TestARunIsRecordedOnlyForTheOrgThatOwnsItsNamespace(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.ingest(r.ctx(), "lux", run(1, 1, "ci", "success", shaA)); err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("a foreign org recorded a run: %v", err)
	}
	for name, in := range map[string]*client.CiRunIn{
		"short sha":  run(1, 1, "ci", "success", "abc123"),
		"no run":     run(0, 1, "ci", "success", shaA),
		"no result":  run(1, 1, "ci", " ", shaA),
		"bad source": {Repo: repo, Run: 1, Commit: shaA, Conclusion: "success", Provenance: "guess"},
		"bad repo":   {Repo: "cloud", Run: 1, Commit: shaA, Conclusion: "success", Provenance: "webhook"},
	} {
		if _, err := r.svc.ingest(r.ctx(), "hanzo", in); err == nil {
			t.Errorf("%s was recorded", name)
		}
	}
	es, _ := r.ledger("hanzo").listEvents(r.ctx(), "", "", 10)
	if len(es) != 0 {
		t.Fatalf("refused reports left %d events", len(es))
	}
}

// The plane op is the door apps/provider uses: the org is the caller's identity.
func TestThePlaneOpRecordsForTheCallersOrg(t *testing.T) {
	r := newRig(t)
	out, err := planeRecord(cloud.For(r.ctx(), "hanzo"), run(3, 1, "ci", "success", shaA))
	if err != nil || !out.Fresh {
		t.Fatalf("plane record = %+v, %v", out, err)
	}
	if _, err := planeRecord(r.ctx(), run(4, 1, "ci", "success", shaA)); err == nil {
		t.Fatal("a call with no org recorded a run")
	}
}

// ── delivery to Auto, restart recovery ───────────────────────────────────────

// Every recorded run reaches Auto as ci.run.completed under its event key, once.
func TestACompletedRunReachesAutoUnderItsKeyOnce(t *testing.T) {
	r := newRig(t)
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(5, 1, "ci", "success", shaA))
	r.svc.settle(r.ctx(), r.ledger("hanzo"), "")
	if got := r.auto.names(); len(got) != 1 || got[0] != "hanzo|ci.run.completed|hanzoai/cloud#5#1" {
		t.Fatalf("auto accepted %v", got)
	}
	ev := r.auto.accepted["hanzo|ci.run.completed|hanzoai/cloud#5#1"]
	var payload map[string]any
	_ = json.Unmarshal(ev.Payload, &payload)
	if payload["commit"] != shaA || payload["conclusion"] != "success" || payload["provenance"] != "webhook" {
		t.Fatalf("payload = %v", payload)
	}
	before := r.auto.calls
	r.svc.settle(r.ctx(), r.ledger("hanzo"), "") // a second sweep owes nothing
	if r.auto.calls != before {
		t.Fatalf("a delivered event was sent again (%d calls)", r.auto.calls-before)
	}
}

// Auto being down loses nothing: the event is owed, counted and retried until it
// is accepted, and the failure is visible on the event.
func TestAnEventAutoRefusedIsOwedUntilAccepted(t *testing.T) {
	r := newRig(t)
	r.auto.failWith(errors.New("auto is down"))
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(6, 1, "ci", "success", shaA))
	r.svc.settle(r.ctx(), r.ledger("hanzo"), "")
	code, body := r.call(t, "GET", "/v1/ci/events?repo="+repo, member, nil)
	list := must[eventList](t, code, body, 200)
	if list.Owed != 1 || list.Data[0].DeliveredAt != 0 || list.Data[0].Tries < 1 || !strings.Contains(list.Data[0].LastError, "auto is down") {
		t.Fatalf("an undelivered event reads %+v owed=%d", list.Data[0], list.Owed)
	}
	r.auto.failWith(nil)
	r.svc.settle(r.ctx(), r.ledger("hanzo"), "")
	code, body = r.call(t, "GET", "/v1/ci/events?repo="+repo, member, nil)
	list = must[eventList](t, code, body, 200)
	if list.Owed != 0 || list.Data[0].DeliveredAt == 0 || len(r.auto.names()) != 1 {
		t.Fatalf("after recovery: owed=%d delivered=%d accepted=%v", list.Owed, list.Data[0].DeliveredAt, r.auto.names())
	}
}

// A process that dies with events owed pays them when the next one starts: the
// debt is in the ledger, not in memory.
func TestRestartPaysWhatTheLastProcessOwed(t *testing.T) {
	dir := t.TempDir()
	f := &fakeForge{merged: map[string]bool{}, smoked: map[string]string{}, runs: map[string][]forge.Run{}}
	downAuto := &auto{fail: errors.New("auto is down")}
	r := boot(t, dir, f, downAuto)
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(11, 1, "ci", "success", shaA))
	r.svc.settle(r.ctx(), r.ledger("hanzo"), "")
	if len(downAuto.names()) != 0 {
		t.Fatal("auto accepted while down")
	}
	_ = Shutdown() // the process dies

	upAuto := &auto{}
	r2 := boot(t, dir, f, upAuto)
	deadline := time.Now().Add(10 * time.Second)
	for len(upAuto.names()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := upAuto.names(); len(got) != 1 || got[0] != "hanzo|ci.run.completed|hanzoai/cloud#11#1" {
		t.Fatalf("the restarted process delivered %v", got)
	}
	es, _ := r2.ledger("hanzo").listEvents(r2.ctx(), repo, "", 10)
	if len(es) != 1 || es[0].DeliveredAt == 0 {
		t.Fatalf("the event was not marked delivered: %+v", es)
	}
}

// ── dependencies ─────────────────────────────────────────────────────────────

func declare(t *testing.T, r *rig, ref string) dependency {
	t.Helper()
	code, body := r.call(t, "POST", "/v1/ci/dependencies", member,
		map[string]any{"upstream": repo, "downstream": down, "qualification": "integration", "ref": ref})
	return must[dependency](t, code, body, 201)
}

// A downstream qualification is triggered when an upstream commit qualifies —
// every workflow's latest attempt succeeded — once per commit, not on a failure,
// not on a re-report, and a fixing re-run releases a commit a failure held back.
func TestADownstreamQualificationTriggersWhenTheUpstreamCommitQualifies(t *testing.T) {
	r := newRig(t)
	d := declare(t, r, "main")
	satisfied := func() []string {
		var out []string
		for _, k := range r.auto.names() {
			if strings.Contains(k, "dependency.satisfied") {
				out = append(out, k)
			}
		}
		return out
	}
	ingest := func(in *client.CiRunIn) {
		t.Helper()
		if _, err := r.svc.ingest(r.ctx(), "hanzo", in); err != nil {
			t.Fatal(err)
		}
		r.svc.settle(r.ctx(), r.ledger("hanzo"), "")
	}

	// the push started two workflows; the forge still shows "test" running
	r.f.mu.Lock()
	r.f.runs[repo] = []forge.Run{{ID: 21, Attempt: 1, Workflow: "test", SHA: shaA, Status: "in_progress"}}
	r.f.mu.Unlock()
	ingest(run(20, 1, "build", "success", shaA))
	if len(satisfied()) != 0 {
		t.Fatalf("a commit with a workflow still running satisfied the dependency: %v", satisfied())
	}
	r.f.mu.Lock()
	r.f.runs[repo] = nil
	r.f.mu.Unlock()
	ingest(run(21, 1, "test", "failure", shaA))
	if len(satisfied()) != 0 {
		t.Fatalf("a commit with a failing workflow satisfied the dependency: %v", satisfied())
	}
	ingest(run(21, 2, "test", "success", shaA)) // the re-run fixes it
	want := "hanzo|ci.dependency.satisfied|dep/" + d.ID + "/" + shaA
	if got := satisfied(); len(got) != 1 || got[0] != want {
		t.Fatalf("satisfied = %v, want [%s]", got, want)
	}
	var p map[string]any
	_ = json.Unmarshal(r.auto.accepted[want].Payload, &p)
	if p["downstream"] != down || p["qualification"] != "integration" || p["upstream"] != repo || p["commit"] != shaA {
		t.Fatalf("the trigger names %v", p)
	}
	ingest(run(21, 2, "test", "success", shaA)) // reported again
	ingest(run(22, 1, "build", "success", shaA))
	if len(satisfied()) != 1 {
		t.Fatalf("a commit fired %d times: %v", len(satisfied()), satisfied())
	}
	feature := run(30, 1, "build", "success", shaB) // a different branch is not this dependency's
	feature.Ref = "feature"
	ingest(feature)
	if len(satisfied()) != 1 {
		t.Fatal("a run on another branch satisfied a main-only dependency")
	}
}

// Declaring a dependency after the upstream already qualified a commit triggers it
// now: reconciliation looks at what the ledger already holds.
func TestADependencyDeclaredLateIsReconciledAgainstWhatHasHappened(t *testing.T) {
	r := newRig(t)
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(40, 1, "ci", "success", shaA))
	d := declare(t, r, "")
	if _, ok := r.auto.accepted["hanzo|ci.dependency.satisfied|dep/"+d.ID+"/"+shaA]; !ok {
		t.Fatalf("a commit that had already qualified did not trigger the new dependency: %v", r.auto.names())
	}
	code, _ := r.call(t, "POST", "/v1/ci/dependencies", member,
		map[string]any{"upstream": repo, "downstream": down, "qualification": "integration"})
	if code != 409 {
		t.Fatalf("declaring the same dependency twice = %d, want 409", code)
	}
}

// A dependency stays inside one org, and a caller declares only its own.
func TestDependenciesAreOrgScoped(t *testing.T) {
	r := newRig(t)
	for name, c := range map[string]struct {
		h    map[string]string
		body map[string]any
		want int
	}{
		"another org's repo":   {other, map[string]any{"upstream": repo, "downstream": down, "qualification": "q"}, 403},
		"downstream elsewhere": {member, map[string]any{"upstream": repo, "downstream": "luxfi/node", "qualification": "q"}, 403},
		"self":                 {member, map[string]any{"upstream": repo, "downstream": repo, "qualification": "q"}, 400},
		"bad qualification":    {member, map[string]any{"upstream": repo, "downstream": down, "qualification": "Bad Name"}, 400},
		"no identity":          {nil, map[string]any{"upstream": repo, "downstream": down, "qualification": "q"}, 401},
	} {
		if code, body := r.call(t, "POST", "/v1/ci/dependencies", c.h, c.body); code != c.want {
			t.Errorf("%s = %d %s, want %d", name, code, body, c.want)
		}
	}
}

// ── reconciliation against the forge ─────────────────────────────────────────

// A run whose delivery was lost is found by reading the forge with the
// deployment's own identity, recorded as such, and an unreadable forge is an
// error, never an empty reconciliation.
func TestReconcileFindsAMissedRunAndSaysWhenTheForgeCannotBeRead(t *testing.T) {
	r := newRig(t)
	declare(t, r, "")
	r.f.runs[repo] = []forge.Run{
		{ID: 50, Attempt: 1, Workflow: "ci", Event: "push", Ref: "main", SHA: shaA, Status: "completed", Conclusion: "success", EndedAt: time.Unix(5000, 0)},
		{ID: 51, Attempt: 1, Workflow: "ci", Event: "push", Ref: "main", SHA: shaB, Status: "in_progress"},
	}
	code, body := r.call(t, "POST", "/v1/ci/reconcile", member, map[string]any{})
	out := must[reconciled](t, code, body, 200)
	if out.Recorded != 1 {
		t.Fatalf("reconcile = %+v; want the completed run recorded", out)
	}
	es, _ := r.ledger("hanzo").listEvents(r.ctx(), repo, "", 10)
	if len(es) != 1 || es[0].Provenance != "reconcile" || es[0].Key != "hanzoai/cloud#50#1" || es[0].DeliveredAt == 0 {
		t.Fatalf("events = %+v; a running run is not an event, and the found one is delivered", es)
	}
	code, body = r.call(t, "POST", "/v1/ci/reconcile", member, map[string]any{})
	if again := must[reconciled](t, code, body, 200); again.Recorded != 0 {
		t.Fatalf("a second reconcile recorded %d", again.Recorded)
	}
	r.f.mu.Lock()
	r.f.down = errors.New("502 from the forge")
	r.f.mu.Unlock()
	code, body = r.call(t, "POST", "/v1/ci/reconcile", member, map[string]any{})
	if code != 502 || !strings.Contains(string(body), "hanzoai/cloud") {
		t.Fatalf("an unreadable forge reconciled as %d %s; want 502 naming the repository", code, body)
	}
}

// ── the Genesis ledger ───────────────────────────────────────────────────────

func ledgerOf(t *testing.T, r *rig, h map[string]string) *genesis {
	t.Helper()
	code, body := r.call(t, "GET", "/v1/ci/ledger?repo="+repo+"&commit="+shaA, h, nil)
	return must[*genesis](t, code, body, 200)
}

func attest(t *testing.T, r *rig, h map[string]string, kind, dig, service string) (int, string) {
	t.Helper()
	code, body := r.call(t, "POST", "/v1/ci/attestations", h,
		map[string]any{"repo": repo, "commit": shaA, "kind": kind, "digest": dig, "service": service, "note": "n"})
	return code, string(body)
}

// Each of the six states is computed from its own evidence and becomes met only
// when that evidence exists.
func TestTheGenesisLedgerIsComputedFromEvidenceStateByState(t *testing.T) {
	r := newRig(t)
	g := ledgerOf(t, r, member)
	names := []string{"source_merged", "manual_qualification", "native_ci_qualified", "release_authorization", "deployed", "live_acceptance_verified"}
	if len(g.States) != 6 {
		t.Fatalf("%d states", len(g.States))
	}
	for i, s := range g.States {
		if s.State != names[i] || s.Met || s.Why == "" {
			t.Fatalf("state %d = %+v, want %s unmet with a reason", i, s, names[i])
		}
	}
	if g.Reached != "" {
		t.Fatalf("reached %q with no evidence", g.Reached)
	}

	r.f.merged[shaA] = true // 1. the forge says merged
	if g = ledgerOf(t, r, member); !g.States[0].Met || g.Reached != "source_merged" || len(g.States[0].Evidence) != 1 {
		t.Fatalf("merged = %+v reached %q", g.States[0], g.Reached)
	}

	// 3. native CI: a failing workflow holds it, the fixing re-run releases it
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(60, 1, "ci", "failure", shaA))
	if g = ledgerOf(t, r, member); g.States[2].Met || !strings.Contains(g.States[2].Why, "ci (failure)") {
		t.Fatalf("a failed run qualified the commit: %+v", g.States[2])
	}
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(60, 2, "ci", "success", shaA))
	if g = ledgerOf(t, r, member); !g.States[2].Met || g.States[2].Evidence[0].Ref != "hanzoai/cloud#60#2" {
		t.Fatalf("native CI = %+v", g.States[2])
	}
	if g.Reached != "source_merged" {
		t.Fatalf("reached %q across an unmet manual qualification", g.Reached)
	}

	// 2. a person qualifies by hand; a machine cannot
	if code, body := attest(t, r, robot, "manual_qualification", "", ""); code != 403 {
		t.Fatalf("a machine qualified by hand: %d %s", code, body)
	}
	if code, body := attest(t, r, member, "manual_qualification", "", ""); code != 201 {
		t.Fatalf("manual qualification = %d %s", code, body)
	}
	if g = ledgerOf(t, r, member); !g.States[1].Met || g.States[1].Evidence[0].By != "u-1" || g.Reached != "native_ci_qualified" {
		t.Fatalf("manual = %+v reached %q", g.States[1], g.Reached)
	}

	// 4. release authorization is a SuperAdmin's
	if code, _ := attest(t, r, member, "release_authorization", "", ""); code != 403 {
		t.Fatalf("a member authorized a release: %d", code)
	}
	if code, body := attest(t, r, super, "release_authorization", "", ""); code != 201 {
		t.Fatalf("authorization = %d %s", code, body)
	}
	if g = ledgerOf(t, r, member); !g.States[3].Met || g.Reached != "release_authorization" {
		t.Fatalf("authorization = %+v reached %q", g.States[3], g.Reached)
	}

	// 5. deployed: the digest must be the forge's record of this commit
	if code, _ := attest(t, r, super, "deployed", digest, "hanzo-cloud"); code != 409 {
		t.Fatalf("a digest the forge does not record was accepted: %d", code)
	}
	r.f.smoked[digest] = shaB // built from another commit
	if code, _ := attest(t, r, super, "deployed", digest, "hanzo-cloud"); code != 409 {
		t.Fatalf("a digest built from another commit was accepted: %d", code)
	}
	r.f.smoked[digest] = shaA
	if code, _ := attest(t, r, member, "deployed", digest, "hanzo-cloud"); code != 403 {
		t.Fatalf("a member reported a deployment: %d", code)
	}
	if code, body := attest(t, r, super, "deployed", digest, "hanzo-cloud"); code != 201 {
		t.Fatalf("deployed = %d %s", code, body)
	}
	if g = ledgerOf(t, r, member); !g.States[4].Met || g.Reached != "deployed" || !strings.Contains(g.States[4].Evidence[0].Detail, "hanzo-cloud") {
		t.Fatalf("deployed = %+v reached %q", g.States[4], g.Reached)
	}

	// 6. live acceptance of a digest that was reported deployed
	if code, _ := attest(t, r, super, "live_acceptance", "sha256:"+strings.Repeat("9", 64), ""); code != 409 {
		t.Fatalf("acceptance of a digest never deployed = %d", code)
	}
	if code, body := attest(t, r, super, "live_acceptance", digest, ""); code != 201 {
		t.Fatalf("live acceptance = %d %s", code, body)
	}
	g = ledgerOf(t, r, member)
	if g.Reached != "live_acceptance_verified" {
		t.Fatalf("reached %q", g.Reached)
	}
	for i, s := range g.States {
		if !s.Met {
			t.Fatalf("state %d unmet at the end: %+v", i, s)
		}
	}
}

// Evidence is read each time: when the CI that qualified a commit is superseded by
// a failing re-run, the authorization that rested on it stops counting.
func TestAnAuthorizationDoesNotOutliveTheQualificationItRestedOn(t *testing.T) {
	r := newRig(t)
	r.f.merged[shaA] = true
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(70, 1, "ci", "success", shaA))
	if code, body := attest(t, r, super, "release_authorization", "", ""); code != 201 {
		t.Fatalf("authorization = %d %s", code, body)
	}
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(70, 2, "ci", "failure", shaA))
	g := ledgerOf(t, r, member)
	if g.States[3].Met || !strings.Contains(g.States[3].Why, "no longer natively qualified") {
		t.Fatalf("a stale authorization still counts: %+v", g.States[3])
	}
}

func TestAuthorizingACommitCIDidNotQualifyIsRefused(t *testing.T) {
	r := newRig(t)
	if code, body := attest(t, r, super, "release_authorization", "", ""); code != 409 {
		t.Fatalf("authorized with no CI: %d %s", code, body)
	}
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(80, 1, "ci", "cancelled", shaA))
	if code, _ := attest(t, r, super, "release_authorization", "", ""); code != 409 {
		t.Fatalf("authorized over a cancelled run: %d", code)
	}
}

// "Could not find out" is not "not merged": a forge that cannot be read fails the
// ledger read with a status that says so, and a stranger reads nothing.
func TestALedgerReadOverAnUnreadableForgeIsAnErrorNotAnUnmetState(t *testing.T) {
	r := newRig(t)
	r.f.mu.Lock()
	r.f.down = errors.New("connection refused")
	r.f.mu.Unlock()
	code, body := r.call(t, "GET", "/v1/ci/ledger?repo="+repo+"&commit="+shaA, member, nil)
	if code != 502 {
		t.Fatalf("an unreadable forge answered %d %s, want 502", code, body)
	}
	r.f.mu.Lock()
	r.f.down = nil
	r.f.mu.Unlock()
	if code, _ := r.call(t, "GET", "/v1/ci/ledger?repo="+repo+"&commit="+shaA, other, nil); code != 403 {
		t.Fatalf("another org read the ledger: %d", code)
	}
	if code, _ := r.call(t, "GET", "/v1/ci/ledger?repo="+repo+"&commit=main", member, nil); code != 400 {
		t.Fatalf("a branch name was accepted as a commit: %d", code)
	}
	if code, _ := r.call(t, "GET", "/v1/ci/ledger?repo="+repo+"&commit="+shaA, nil, nil); code != 401 {
		t.Fatalf("an anonymous read = %d", code)
	}
}

// ── provenance ───────────────────────────────────────────────────────────────

func TestAnImageDigestResolvesToTheCommitAndRunsThatBuiltIt(t *testing.T) {
	r := newRig(t)
	r.f.smoked[digest] = shaA
	_, _ = r.svc.ingest(r.ctx(), "hanzo", run(90, 1, "ci", "success", shaA))
	if code, body := attest(t, r, super, "deployed", digest, "hanzo-cloud"); code != 201 {
		t.Fatalf("deployed = %d %s", code, body)
	}
	code, body := r.call(t, "GET", "/v1/ci/provenance?repo="+repo+"&digest="+digest, member, nil)
	p := must[provenance](t, code, body, 200)
	if p.Commit != shaA || !p.Qualified || len(p.Runs) != 1 || p.Runs[0].Key != "hanzoai/cloud#90#1" || len(p.Deployments) != 1 {
		t.Fatalf("provenance = %+v", p)
	}
	unknown := "sha256:" + strings.Repeat("e", 64)
	if code, _ := r.call(t, "GET", "/v1/ci/provenance?repo="+repo+"&digest="+unknown, member, nil); code != 404 {
		t.Fatalf("a digest nothing built = %d, want 404", code)
	}
	if code, _ := r.call(t, "GET", "/v1/ci/provenance?repo="+repo+"&digest=latest", member, nil); code != 400 {
		t.Fatalf("a tag was accepted as a digest: %d", code)
	}
}
