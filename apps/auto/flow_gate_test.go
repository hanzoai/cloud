package auto

// flow_gate_test.go — POST /v1/flow/runs against the REAL auto approval store and
// the REAL flow app, mounted in one process on one router, with only the product's
// upstream service faked (the wire measured in apps/flow/typed_wire_test.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"

	flowapp "hanzo.ai/cloud/apps/flow"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
)

// upstream is the flow product, reduced to what a gated run touches.
type upstream struct {
	mu    sync.Mutex
	next  int
	proj  map[string]string
	flows map[string]map[string]any
	runs  atomic.Int32
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	js := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	body, _ := io.ReadAll(r.Body)
	id := func() string { u.next++; return fmt.Sprintf("00000000-0000-4000-8000-%012x", u.next) }
	scope := r.Header.Get("Authorization")
	switch {
	case r.URL.Path == "/v1/projects/" && r.Method == http.MethodGet:
		rows := []map[string]any{}
		for k, v := range u.proj {
			if name, ok := strings.CutPrefix(k, scope+"|"); ok {
				rows = append(rows, map[string]any{"id": v, "name": name})
			}
		}
		js(200, rows)
	case r.URL.Path == "/v1/projects/":
		var in struct{ Name string }
		_ = json.Unmarshal(body, &in)
		pid := id()
		u.proj[scope+"|"+in.Name] = pid
		js(201, map[string]any{"id": pid, "name": in.Name})
	case r.URL.Path == "/v1/flows/" && r.Method == http.MethodPost:
		var in map[string]any
		_ = json.Unmarshal(body, &in)
		in["id"] = id()
		u.flows[in["id"].(string)] = in
		js(201, in)
	case strings.HasPrefix(r.URL.Path, "/v1/flows/"):
		rec, ok := u.flows[strings.TrimPrefix(r.URL.Path, "/v1/flows/")]
		if !ok {
			js(404, map[string]string{"detail": "Flow not found"})
			return
		}
		js(200, rec)
	case strings.HasPrefix(r.URL.Path, "/v1/run/"):
		n := u.runs.Add(1)
		js(200, map[string]any{"session_id": fmt.Sprintf("sess-%d", n), "outputs": []any{}})
	default:
		js(404, map[string]string{"detail": "Not Found"})
	}
}

type gateRig struct {
	t    *testing.T
	app  *zip.App
	up   *upstream
	dir  string
	wf   map[string]string // org → workflow id
	stop func() error      // closes auto's plane socket
}

func newGateRig(t *testing.T) *gateRig {
	t.Helper()
	cloud.ResetPlane()
	t.Cleanup(cloud.ResetPlane)
	up := &upstream{proj: map[string]string{}, flows: map[string]map[string]any{}}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	t.Setenv("FLOW_UPSTREAM", srv.URL)
	t.Setenv("FLOW_API_KEY", "svc-key-test")
	dir := t.TempDir()
	t.Setenv("CLOUD_DATA_DIR", dir)
	// A unix socket path is short: the run dir cannot sit under the test's long temp name.
	run, err := os.MkdirTemp("", "gz")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	t.Setenv("ZIP_RUNTIME_DIR", run)
	plane.Unbind()
	g := &gateRig{t: t, up: up, dir: dir, wf: map[string]string{}}
	g.mount()
	for _, org := range []string{"acme", "globex"} {
		code, body := g.post(org, "/v1/flow/workflows", `{"name":"lead-to-pto"}`, nil)
		if code != 200 && code != 201 {
			t.Fatalf("create workflow %s = %d %s", org, code, body)
		}
		var w struct{ ID string }
		_ = json.Unmarshal([]byte(body), &w)
		g.wf[org] = w.ID
	}
	return g
}

// mount builds a fresh router over the same data dir: a process restart.
func (g *gateRig) mount() {
	g.t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("gate"), DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	if err := Use(app, cloud.Deps{}); err != nil {
		g.t.Fatalf("auto.Use: %v", err)
	}
	if err := flowapp.Use(app, cloud.Deps{}); err != nil {
		g.t.Fatalf("flow.Use: %v", err)
	}
	// flow reaches auto the way it does in production: over auto's plane socket.
	stop, err := cloud.ServePlane("auto", luxlog.New("gate"))
	if err != nil {
		g.t.Fatalf("ServePlane: %v", err)
	}
	g.stop = stop
	g.t.Cleanup(func() { _ = stop(); _ = Shutdown(context.Background()); _ = flowapp.Shutdown(context.Background()) })
	g.app = app
}

// restart is a process restart: the plane and both apps go down and come up over the same data dir.
func (g *gateRig) restart() {
	g.t.Helper()
	_ = g.stop()
	_ = Shutdown(context.Background())
	_ = flowapp.Shutdown(context.Background())
	cloud.ResetPlane()
	g.mount()
}

func (g *gateRig) post(org, path, body string, hdr map[string]string) (int, string) {
	g.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-Id", "u-"+org)
	req.Header.Set("X-Org-Id", org)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := g.app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		g.t.Fatalf("POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// run posts one gated run as org.
func (g *gateRig) run(org, key string, fields map[string]any) (int, string) {
	g.t.Helper()
	fields["workflow"] = g.wf[org]
	b, _ := json.Marshal(fields)
	hdr := map[string]string{}
	if key != "" {
		hdr["Idempotency-Key"] = key
	}
	return g.post(org, "/v1/flow/runs", string(b), hdr)
}

// approval writes a request and decides it approved, bound to the stage's target.
func (g *gateRig) approval(org, run, stage, objType, objID, digest string, expires time.Time) string {
	g.t.Helper()
	st := mounted.State.store
	ctx := context.Background()
	a, err := st.RequestApproval(ctx, Approval{
		Org: org, RunID: run, Step: stage, Operation: "flow.run", Actor: "rep",
		Target:       "flows/" + g.wf[org] + "/stages/" + stage + "/objects/" + objType + "/" + objID,
		ParamsDigest: digest, PolicyVersion: approvalPolicyVersion, Created: time.Now().UnixMilli(), ExpiresAt: expires.UnixMilli(),
	})
	if err != nil {
		g.t.Fatalf("request: %v", err)
	}
	if ok, err := st.DecideApproval(ctx, a, approvalApproved, "owner", "", time.Now().UnixMilli(), approvalPolicyVersion, digest); err != nil || !ok {
		g.t.Fatalf("decide: %v %v", ok, err)
	}
	return a.ID
}

func (g *gateRig) status(org, id string) string {
	g.t.Helper()
	a, err := mounted.State.store.Approval(context.Background(), org, id)
	if err != nil {
		g.t.Fatalf("approval %s: %v", id, err)
	}
	return a.Status
}

func gated(stage, approval, objID, digest string) map[string]any {
	return map[string]any{"input": "go", "stage": stage, "approval": approval, "payload_hash": digest,
		"object": map[string]any{"type": "opportunities", "id": objID}}
}

func TestFlowRunGate(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		soon := time.Now().Add(time.Hour)

		t.Run("an approved stage runs once and replays by key", func(t *testing.T) {
			g := newGateRig(t)
			a := g.approval("acme", "r1", "contract", "opportunities", "opp-1", "h1", soon)
			code, first := g.run("acme", "k1", gated("contract", a, "opp-1", "h1"))
			if code != 200 || g.up.runs.Load() != 1 || g.status("acme", a) != approvalConsumed {
				t.Fatalf("first = %d %s runs=%d status=%s", code, first, g.up.runs.Load(), g.status("acme", a))
			}
			code, again := g.run("acme", "k1", gated("contract", a, "opp-1", "h1"))
			if code != 200 || again != first || g.up.runs.Load() != 1 {
				t.Fatalf("replay = %d %s runs=%d, want the stored answer and no second run", code, again, g.up.runs.Load())
			}
		})

		t.Run("a new key for the same stage is the same event", func(t *testing.T) {
			g := newGateRig(t)
			a := g.approval("acme", "r1", "contract", "opportunities", "opp-1", "h1", soon)
			g.run("acme", "k1", gated("contract", a, "opp-1", "h1"))
			if code, body := g.run("acme", "k2", map[string]any{"input": "go", "stage": "contract"}); code != 409 || g.up.runs.Load() != 1 {
				t.Fatalf("second key = %d %s runs=%d", code, body, g.up.runs.Load())
			}
			if code, _ := g.run("acme", "", map[string]any{"input": "go", "stage": "contract"}); code != 409 {
				t.Fatalf("no key at all = %d, want 409", code)
			}
		})

		t.Run("a key names one request", func(t *testing.T) {
			g := newGateRig(t)
			g.run("acme", "k1", map[string]any{"input": "a", "stage": "qualification"})
			if code, _ := g.run("acme", "k1", map[string]any{"input": "b", "stage": "qualification"}); code != 409 {
				t.Fatalf("same key, other request = %d, want 409", code)
			}
			if code, _ := g.run("acme", "k1", map[string]any{"input": "a", "stage": "proposal"}); code != 409 {
				t.Fatalf("same key, other stage = %d, want 409", code)
			}
			if g.up.runs.Load() != 1 {
				t.Fatalf("runs = %d, want 1", g.up.runs.Load())
			}
		})

		t.Run("a forged, rewritten or misbound approval runs nothing and frees the stage", func(t *testing.T) {
			g := newGateRig(t)
			a := g.approval("acme", "r1", "contract", "opportunities", "opp-1", "h1", soon)
			for name, c := range map[string]struct {
				f    map[string]any
				want int
			}{
				"forged id":    {gated("contract", "appr-forged", "opp-1", "h1"), 404},
				"other object": {gated("contract", a, "opp-2", "h1"), 403},
				"other digest": {gated("contract", a, "opp-1", "h2"), 403},
				"other stage":  {gated("pto", a, "opp-1", "h1"), 403},
				"no object":    {map[string]any{"input": "go", "stage": "contract", "approval": a, "payload_hash": "h1"}, 400},
				"no stage":     {map[string]any{"input": "go", "approval": a, "payload_hash": "h1", "object": map[string]any{"type": "opportunities", "id": "opp-1"}}, 400},
			} {
				if code, body := g.run("acme", "k-"+name, c.f); code != c.want {
					t.Fatalf("%s = %d %s, want %d", name, code, body, c.want)
				}
			}
			if g.up.runs.Load() != 0 || g.status("acme", a) != approvalApproved {
				t.Fatalf("refusals ran %d times and left the approval %s", g.up.runs.Load(), g.status("acme", a))
			}
			if code, body := g.run("acme", "k-ok", gated("contract", a, "opp-1", "h1")); code != 200 {
				t.Fatalf("the right request after the refusals = %d %s", code, body)
			}
		})

		t.Run("expiry is the server's", func(t *testing.T) {
			g := newGateRig(t)
			a := g.approval("acme", "r1", "contract", "opportunities", "opp-1", "h1", time.Now().Add(150*time.Millisecond))
			time.Sleep(300 * time.Millisecond)
			if code, _ := g.run("acme", "k1", gated("contract", a, "opp-1", "h1")); code != 410 || g.up.runs.Load() != 0 {
				t.Fatalf("expired = %d runs=%d, want 410 and none", code, g.up.runs.Load())
			}
		})

		t.Run("concurrent events for one stage run it once", func(t *testing.T) {
			g := newGateRig(t)
			a := g.approval("acme", "r1", "contract", "opportunities", "opp-1", "h1", soon)
			var ok atomic.Int32
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if code, _ := g.run("acme", fmt.Sprintf("k%d", i), gated("contract", a, "opp-1", "h1")); code == 200 {
						ok.Add(1)
					}
				}()
			}
			wg.Wait()
			if ok.Load() != 1 || g.up.runs.Load() != 1 || g.status("acme", a) != approvalConsumed {
				t.Fatalf("ok=%d runs=%d status=%s", ok.Load(), g.up.runs.Load(), g.status("acme", a))
			}
		})

		t.Run("the org is the principal's, never the body", func(t *testing.T) {
			g := newGateRig(t)
			a := g.approval("acme", "r1", "contract", "opportunities", "opp-1", "h1", soon)
			// globex cannot run acme's workflow, nor spend acme's approval on its own.
			f := gated("contract", a, "opp-1", "h1")
			f["workflow"] = g.wf["acme"]
			b, _ := json.Marshal(f)
			if code, _ := g.post("globex", "/v1/flow/runs", string(b), map[string]string{"Idempotency-Key": "x"}); code != 404 {
				t.Fatalf("foreign workflow = %d, want 404", code)
			}
			g2 := gated("contract", a, "opp-1", "h1")
			g2["org_id"], g2["org"] = "globex", "globex"
			if code, _ := g.run("globex", "y", g2); code != 404 {
				t.Fatalf("foreign approval on own workflow = %d, want 404", code)
			}
			if g.up.runs.Load() != 0 || g.status("acme", a) != approvalApproved {
				t.Fatalf("runs=%d status=%s", g.up.runs.Load(), g.status("acme", a))
			}
			// acme naming globex in the body still acts as acme.
			g3 := gated("contract", a, "opp-1", "h1")
			g3["org_id"] = "globex"
			if code, body := g.run("acme", "z", g3); code != 200 {
				t.Fatalf("acme with a body org = %d %s", code, body)
			}
		})

		t.Run("the ledger survives a restart", func(t *testing.T) {
			g := newGateRig(t)
			a := g.approval("acme", "r1", "contract", "opportunities", "opp-1", "h1", soon)
			_, first := g.run("acme", "k1", gated("contract", a, "opp-1", "h1"))
			g.restart()
			code, again := g.run("acme", "k1", gated("contract", a, "opp-1", "h1"))
			if code != 200 || again != first || g.up.runs.Load() != 1 {
				t.Fatalf("after restart = %d %s runs=%d", code, again, g.up.runs.Load())
			}
			if code, _ := g.run("acme", "k2", map[string]any{"input": "go", "stage": "contract"}); code != 409 {
				t.Fatalf("a new key after restart = %d, want 409", code)
			}
		})

		t.Run("a plain run is unchanged", func(t *testing.T) {
			g := newGateRig(t)
			g.run("acme", "", map[string]any{"input": "a"})
			g.run("acme", "", map[string]any{"input": "a"})
			if g.up.runs.Load() != 2 {
				t.Fatalf("plain runs = %d, want 2", g.up.runs.Load())
			}
		})
	})
}
