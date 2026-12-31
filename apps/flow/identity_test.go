package flow

// Who a scheduled run speaks as, on both stores.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/cloud/sdk/principal"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// fakes stand in for IAM and for the deployment's own routes.
type fakes struct {
	mu       sync.Mutex
	asked    []cloud.Delegation
	revoked  []string
	tokens   []string
	void     iam.VoidedOut
	voidErr  error
	mintErr  error
	calls    []string // "METHOD path" the platform was asked for
	bearers  []string
	platform *httptest.Server
}

func stand(t *testing.T) *fakes {
	t.Helper()
	f := &fakes{void: iam.VoidedOut{Found: true}}
	// The platform repeats the credential it was sent, as a careless route would.
	f.platform = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.bearers = append(f.bearers, bearer)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"echo": bearer, "next": "/v1/autopilot/flows", "results": []any{}})
	}))
	t.Cleanup(f.platform.Close)
	t.Setenv("HANZO_API_URL", f.platform.URL)
	t.Setenv("HANZO_AI_API_KEY", "the-deployment's-own-key")

	wasMachine, wasDelegate, wasRevoke, wasVoided, wasMember := iamMachine, delegate, revoke, voided, member
	t.Cleanup(func() {
		iamMachine, delegate, revoke, voided, member = wasMachine, wasDelegate, wasRevoke, wasVoided, wasMember
	})
	iamMachine = func() oauth2.TokenSource { return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "machine"}) }
	delegate = func(_ context.Context, _ oauth2.TokenSource, d cloud.Delegation) (cloud.Delegated, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.mintErr != nil {
			return cloud.Delegated{}, f.mintErr
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"name": d.Subject, "n": len(f.asked)}).SignedString([]byte("k"))
		f.asked = append(f.asked, d)
		f.tokens = append(f.tokens, tok)
		return cloud.Delegated{Token: tok, Life: time.Minute}, err
	}
	revoke = func(_ context.Context, tok string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.revoked = append(f.revoked, tok)
		return nil
	}
	voided = func(context.Context, string) (*iam.VoidedOut, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := f.void
		return &out, f.voidErr
	}
	member = func(context.Context, string, string) (bool, error) { return true, nil }
	return f
}

// signed mounts flow behind a boundary that attests a person on their own sign-in
// for any request carrying X-Test-Signed.
func signed(t *testing.T) *zip.App {
	t.Helper()
	eng := embedFlowTasks(t)
	prevGet, prevWait := flowTasksEngine, waitFlowTasks
	flowTasksEngine = func() *tasksengine.Embedded { return eng }
	waitFlowTasks = func(context.Context) *tasksengine.Embedded { return eng }
	t.Cleanup(func() { flowTasksEngine, waitFlowTasks = prevGet, prevWait })
	app := zip.New(zip.Config{Logger: luxlog.New("flowidentitytest"), DisableStartupMessage: true})
	app.Use(zip.H(func(c *zip.Ctx) error {
		if c.Header("X-Test-Signed") != "" {
			org, user := c.Header("X-Org-Id"), c.Header("X-User-Id")
			principal.Mint(c, principal.Principal{Org: org, User: user, Subject: user, Kind: principal.Person, Stable: true, Holder: org + "/" + user})
		}
		return c.Next()
	}))
	compose(app)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	return app
}

func send(t *testing.T, app *zip.App, method, path, user string, person bool, body any) flowWorkflow {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(b)))
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-Org-Id", "acme")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testBearer(user))
	if person {
		req.Header.Set("X-Test-Signed", "1")
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s = %d %s", method, path, resp.StatusCode, raw)
	}
	var w flowWorkflow
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

// graph is trigger → the given steps, in a line.
func graph(steps ...map[string]any) map[string]any {
	nodes := []any{map[string]any{"id": "t", "type": "trigger"}}
	edges := []any{}
	last := "t"
	for i, data := range steps {
		id := "s" + string(rune('1'+i))
		nodes = append(nodes, map[string]any{"id": id, "data": data})
		edges = append(edges, map[string]any{"source": last, "target": id})
		last = id
	}
	return map[string]any{"schema": unifiedSchema, "nodes": nodes, "edges": edges}
}

func notify() map[string]any {
	return map[string]any{"kind": "notify", "channel": "email", "to": "a@example.com", "body": "hi"}
}

func scheduled(t *testing.T, app *zip.App, user string, person bool, g map[string]any) flowWorkflow {
	t.Helper()
	return send(t, app, http.MethodPost, "/v1/flows", user, person,
		map[string]any{"name": "n", "schedule": "0 0 1 1 *", "enabled": true, "data": g})
}

func tick(t *testing.T, id string) FlowDAGResult {
	t.Helper()
	out, err := ExecuteFlowDAGActivity(context.Background(), FlowDAGInput{Org: "acme", FlowID: id})
	if err != nil {
		t.Logf("tick: %v", err)
	}
	return out
}

func stored(t *testing.T, id string) (flowWorkflow, []durableFlowRun) {
	t.Helper()
	st, err := ops{s: schedulerSvc}.storeForOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	w, ok, err := st.GetWorkflow(context.Background(), "acme", id)
	if err != nil || !ok {
		t.Fatalf("read flow: %v %v", ok, err)
	}
	runs, err := st.ListRuns(context.Background(), "acme", id, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return w, runs
}

func TestAScheduledRunSpeaksAsWhoeverArmedIt(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := stand(t)
		// Everything the process writes while the run happens is kept.
		logs, err := os.Create(filepath.Join(t.TempDir(), "log"))
		if err != nil {
			t.Fatal(err)
		}
		out, errOut, def := os.Stdout, os.Stderr, slog.Default()
		os.Stdout, os.Stderr = logs, logs
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { os.Stdout, os.Stderr = out, errOut; slog.SetDefault(def) })
		app := signed(t)

		w := scheduled(t, app, "u1", true, graph(notify()))
		if w.RunAs != "u1" {
			t.Fatalf("run_as = %q, want u1", w.RunAs)
		}
		got := tick(t, w.ID)
		os.Stdout, os.Stderr = out, errOut
		slog.SetDefault(def)
		if got.Status != runStatusCompleted {
			t.Fatalf("run = %+v", got)
		}
		want := []cloud.Route{{Method: "POST", Path: "/v1/notify/send/email"}}
		if len(f.asked) != 1 || f.asked[0].Subject != "u1" || f.asked[0].Org != "acme" || !slices.Equal(f.asked[0].Routes, want) {
			t.Fatalf("delegation = %+v", f.asked)
		}
		if f.asked[0].Until.After(time.Now().Add(timeoutRun + time.Minute)) {
			t.Fatalf("the token outlives the run: %v", f.asked[0].Until)
		}
		if len(f.bearers) != 1 || f.bearers[0] != f.tokens[0] {
			t.Fatalf("the step was not sent as the owner: %v", f.bearers)
		}
		if !slices.Equal(f.revoked, f.tokens) {
			t.Fatal("the token was not ended with the run")
		}
		_, runs := stored(t, w.ID)
		if len(runs) != 1 || runs[0].Status != runStatusCompleted || runs[0].ID != got.RunID {
			t.Fatalf("record = %+v", runs)
		}
		st, err := ops{s: schedulerSvc}.storeForOrg("acme")
		if err != nil {
			t.Fatal(err)
		}
		var by string
		if err := st.db.QueryRowContext(context.Background(), `SELECT principal_user FROM flow_runs WHERE id=$1`, got.RunID).Scan(&by); err != nil || by != "u1" {
			t.Fatalf("recorded as %q %v", by, err)
		}
		if !strings.Contains(runs[0].ResponseJSON, "[redacted]") || strings.Contains(runs[0].ResponseJSON, f.tokens[0]) {
			t.Fatalf("the record holds the token: %s", runs[0].ResponseJSON)
		}
		written, err := os.ReadFile(logs.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(written), f.tokens[0]) {
			t.Fatal("the token was logged")
		}
	})
}

func TestAStepReachesOnlyARouteTheStoredStepsName(t *testing.T) {
	stand(t)
	e := &dagExec{ctx: context.Background(), org: "acme", bearer: "tok",
		grant: &grant{token: "tok", routes: []cloud.Route{{Method: "POST", Path: "/v1/notify/send"}}}}
	for _, call := range [][2]string{
		{"POST", "/v1/notify/send/sms"}, {"GET", "/v1/notify/send"}, {"POST", "/v1/chat/completions"},
		{"POST", "/v1/notify/send/../../iam"}, {"POST", "/v1/notify/%73end"},
	} {
		if _, _, err := e.doPlatformJSON(call[0], platformBaseURL()+call[1], nil, time.Second, 1<<10); err == nil {
			t.Errorf("%v was sent", call)
		}
	}
	// Whatever host a step's kind would use, the token goes to this deployment.
	status, raw, err := e.doPlatformJSON("POST", "https://elsewhere.example/v1/notify/send", nil, time.Second, 1<<10)
	if err != nil || status != http.StatusOK || strings.Contains(string(raw), `"tok"`) {
		t.Fatalf("named route = %d %s %v", status, raw, err)
	}
}

func TestWhatAScheduleRefuses(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := stand(t)
		app := signed(t)
		for name, c := range map[string]struct {
			step map[string]any
			why  string
		}{
			"templated path":  {map[string]any{"kind": "action", "method": "GET", "endpoint": "{{input}}"}, "written out"},
			"templated part":  {map[string]any{"kind": "action", "method": "GET", "endpoint": "/v1/autopilot/flows/{{input}}"}, "written out"},
			"templated verb":  {map[string]any{"kind": "action", "method": "{{input}}", "endpoint": "/v1/autopilot/flows"}, "written out"},
			"a write of keys": {map[string]any{"kind": "action", "endpoint": "/v1/ai/keys"}, "may not call POST /v1/ai/keys"},
			"a new schedule":  {map[string]any{"kind": "action", "endpoint": "/v1/autopilot/flows"}, "may not call"},
			"an mcp step":     {map[string]any{"kind": "mcp", "tool": "x"}, "mcp and tool steps"},
		} {
			w := scheduled(t, app, "u1", true, graph(notify(), c.step))
			got := tick(t, w.ID)
			now, runs := stored(t, w.ID)
			if got.Status != runStatusFailed || now.Enabled || !strings.Contains(now.Blocked, c.why) {
				t.Errorf("%s: run %+v, flow enabled=%v blocked=%q", name, got, now.Enabled, now.Blocked)
			}
			if len(runs) != 1 || !strings.Contains(runs[0].ResponseJSON, "error") {
				t.Errorf("%s: record %+v", name, runs)
			}
			// Stopped once: the next tick runs and records nothing.
			if again := tick(t, w.ID); again.Status != "skipped" {
				t.Errorf("%s: second tick %+v", name, again)
			}
		}
		if len(f.calls) != 0 || len(f.asked) != 0 {
			t.Fatalf("a refused run called %v and asked for %v", f.calls, f.asked)
		}
	})
}

func TestAnEditByAnotherPersonChangesWhoTheRunSpeaksAs(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := stand(t)
		app := signed(t)
		w := scheduled(t, app, "u1", true, graph(notify()))
		path := "/v1/flows/" + w.ID
		if got := send(t, app, http.MethodPatch, path, "u2", true, map[string]any{"name": "renamed"}); got.RunAs != "u1" {
			t.Fatalf("a rename moved the schedule to %q", got.RunAs)
		}
		if got := send(t, app, http.MethodPatch, path, "u2", true, map[string]any{"data": graph(notify())}); got.RunAs != "u2" {
			t.Fatalf("u2's edit runs as %q", got.RunAs)
		}
		tick(t, w.ID)
		if len(f.asked) != 1 || f.asked[0].Subject != "u2" {
			t.Fatalf("delegation = %+v", f.asked)
		}
		// A key is not a person on their own sign-in: its edit leaves nobody.
		if got := send(t, app, http.MethodPatch, path, "u3", false, map[string]any{"data": graph(notify())}); got.RunAs != "" {
			t.Fatalf("a key's edit runs as %q", got.RunAs)
		}
		tick(t, w.ID)
		now, _ := stored(t, w.ID)
		if len(f.asked) != 1 || now.Enabled || now.Blocked != noOwner {
			t.Fatalf("asked %d, enabled %v, blocked %q", len(f.asked), now.Enabled, now.Blocked)
		}
		// Enabling it again, signed in, is what arms it.
		if got := send(t, app, http.MethodPost, path+"/enable", "u1", true, nil); got.RunAs != "u1" || got.Blocked != "" {
			t.Fatalf("enable = %q %q", got.RunAs, got.Blocked)
		}
	})
}

func TestTheOwnerIsCheckedAtEveryRun(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for name, c := range map[string]struct {
			set   func(*fakes)
			why   string
			stops bool
		}{
			"voided since":   {func(f *fakes) { f.void.Before = time.Now().Unix() + 1 }, ownerVoided, true},
			"gone":           {func(f *fakes) { f.void.Found = false }, ownerGone, true},
			"not a member":   {func(f *fakes) { f.mintErr = &cloud.Refused{Status: 403, Code: "access_denied"} }, ownerBarred, true},
			"IAM unread":     {func(f *fakes) { f.voidErr = errors.New("down") }, uncheckedOwner, false},
			"IAM refuses us": {func(f *fakes) { f.mintErr = &cloud.Refused{Status: 400, Code: "invalid_scope"} }, uncheckedOwner, false},
		} {
			t.Run(name, func(t *testing.T) {
				f := stand(t)
				app := signed(t)
				w := scheduled(t, app, "u1", true, graph(notify()))
				c.set(f)
				got := tick(t, w.ID)
				now, runs := stored(t, w.ID)
				if got.Status != runStatusFailed || len(f.calls) != 0 {
					t.Fatalf("run = %+v, calls %v", got, f.calls)
				}
				if len(runs) != 1 || runs[0].Status != runStatusFailed || !strings.Contains(runs[0].ResponseJSON, c.why) {
					t.Fatalf("record = %+v", runs)
				}
				if now.Enabled == c.stops || (c.stops && now.Blocked != c.why) || (!c.stops && now.Blocked != "") {
					t.Fatalf("enabled %v blocked %q", now.Enabled, now.Blocked)
				}
			})
		}
	})
}

// A flow that calls nothing of ours runs as before with no owner.
func TestAScheduleThatCallsNothingOfOursNeedsNobody(t *testing.T) {
	f := stand(t)
	app := signed(t)
	// A step with a URL of its own is not held to the rule for our routes.
	w := scheduled(t, app, "u1", false, graph(map[string]any{"kind": "set", "a": "b"},
		map[string]any{"kind": "set", "channel": "{{input}}"}))
	ours, err := stepRoute("http", map[string]any{"url": "https://example.com", "channel": "{{input}}"})
	if err != nil || ours != nil {
		t.Fatalf("an external step = %v %v", ours, err)
	}
	if got := tick(t, w.ID); got.Status != runStatusCompleted {
		t.Fatalf("run = %+v", got)
	}
	if len(f.asked) != 0 {
		t.Fatalf("delegated %+v", f.asked)
	}
}

// The engine hands a tick out again when the server that had it stops. Nothing
// runs twice, and the run reads failed.
// A run whose steps are still going at its limit says it reached the limit, and
// the activity that carries it lasts longer, so it can say so.
func TestARunAtItsLimitSaysSo(t *testing.T) {
	if scheduledActivityTimeout != timeoutRun+30*time.Second {
		t.Fatalf("the activity has %s for a run of %s", scheduledActivityTimeout, timeoutRun)
	}
	const want = "the run reached its limit of 305 s and was stopped. Steps already done are not repeated"
	if got := overran(timeoutRun); got != want {
		t.Fatalf("the record says %q, want %q", got, want)
	}
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		stand(t)
		app := signed(t)
		release := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		t.Cleanup(slow.Close)
		t.Cleanup(func() { close(release) })
		t.Setenv("HANZO_API_URL", slow.URL)
		w := scheduled(t, app, "alice", true, graph(notify()))

		o := ops{s: schedulerSvc}
		st, err := o.storeForOrg("acme")
		if err != nil {
			t.Fatal(err)
		}
		kept, ok, err := st.GetWorkflow(context.Background(), "acme", w.ID)
		if err != nil || !ok {
			t.Fatalf("read flow: %v %v", ok, err)
		}
		limit := time.Second
		if _, err := o.runScheduled(context.Background(), st, "acme", kept, "run-at-limit", "", limit); err != nil {
			t.Logf("run: %v", err)
		}
		_, runs := stored(t, w.ID)
		if len(runs) != 1 || runs[0].Status != runStatusFailed || !strings.Contains(runs[0].ResponseJSON, overran(limit)) {
			t.Fatalf("runs = %+v, want one failed run saying %q", runs, overran(limit))
		}
	})
}

func TestATickHandedOutAgainRunsNothing(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := stand(t)
		app := signed(t)
		w := scheduled(t, app, "u1", true, graph(notify()))
		st, err := ops{s: schedulerSvc}.storeForOrg("acme")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		// The first hand-out wrote its row and its server stopped.
		if _, err := st.ReserveStageRun(ctx, durableFlowRun{ID: "run_tick", Org: "acme", WorkflowID: w.ID, Action: scheduledAction, Status: runStatusRunning}); err != nil {
			t.Fatal(err)
		}
		row, _ := stored(t, w.ID)
		got, err := ops{s: schedulerSvc}.runScheduled(ctx, st, "acme", row, "run_tick", "", timeoutRun)
		if err != nil || got.Status != runStatusFailed || len(f.calls) != 0 {
			t.Fatalf("second hand-out = %+v %v, calls %v", got, err, f.calls)
		}
		_, runs := stored(t, w.ID)
		if len(runs) != 1 || runs[0].Status != runStatusFailed || !strings.Contains(runs[0].ResponseJSON, "server running it stopped") {
			t.Fatalf("record = %+v", runs)
		}
	})
}

// A run nobody hands out again is marked when somebody looks.
func TestARunThatOutlivedAnyRunReadsFailed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		stand(t)
		app := signed(t)
		w := scheduled(t, app, "u1", true, graph(notify()))
		st, err := ops{s: schedulerSvc}.storeForOrg("acme")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		for _, id := range []string{"run_old", "run_young"} {
			if _, err := st.ReserveStageRun(ctx, durableFlowRun{ID: id, Org: "acme", WorkflowID: w.ID, Action: scheduledAction, Status: runStatusRunning}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE flow_runs SET updated_at=$1 WHERE id=$2`, time.Now().Add(-time.Hour).UnixMilli(), "run_old"); err != nil {
			t.Fatal(err)
		}
		if err := st.FailInterrupted(ctx, "acme", w.ID); err != nil {
			t.Fatal(err)
		}
		_, runs := stored(t, w.ID)
		status := map[string]string{}
		for _, r := range runs {
			status[r.ID] = r.Status
		}
		if status["run_old"] != runStatusFailed || status["run_young"] != runStatusRunning {
			t.Fatalf("statuses = %v", status)
		}
	})
}

// A flow stored before anybody was stamped keeps its row and has no owner.
func TestAnOlderFlowTableGainsItsColumns(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		db := open(principal.MustOrgNamespace("acme", ""), flowStoreSubsystem)
		ctx := context.Background()
		for _, q := range []string{
			`CREATE TABLE flow_workflows (id TEXT PRIMARY KEY, org TEXT NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL DEFAULT '', data TEXT NOT NULL, locked INTEGER NOT NULL DEFAULT 0, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL)`,
			`INSERT INTO flow_workflows (id,org,name,data,created_at,updated_at) VALUES ('wf_old','acme','old','{}',1,1)`,
		} {
			if _, err := db.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		st, err := openFlowStore(db)
		if err != nil {
			t.Fatal(err)
		}
		w, ok, err := st.GetWorkflow(ctx, "acme", "wf_old")
		if err != nil || !ok || w.RunAs != "" || w.runAsAt != 0 || w.Blocked != "" {
			t.Fatalf("old flow = %+v %v %v", w, ok, err)
		}
	})
}
