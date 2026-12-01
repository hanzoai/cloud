package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/zap-proto/zip"
)

// mover is who calls the move: the org they act in, who they are, the membership
// set the boundary signed for them, and the operator behind them when one is.
type mover struct {
	org, user, orgs, actedBy string
}

// asMover issues one request as m. The membership set and the operator ride the
// headers the boundary mints them in, so the route reads them the way it would in
// production — through sdk/principal.
func asMover(t *testing.T, app *zip.App, method, path string, m mover, body any) (int, []byte) {
	t.Helper()
	var r *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Org-Id", m.org)
	req.Header.Set("X-User-Id", m.user)
	if m.orgs != "" {
		req.Header.Set("X-User-Orgs", m.orgs)
	}
	if m.actedBy != "" {
		req.Header.Set(zip.HeaderActedBy, m.actedBy)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp.StatusCode, out.Bytes()
}

// iam is IAM's answer for the test: who administers which org, and whether it
// answers at all.
type iam struct {
	admins map[string]bool
	down   bool
	asked  []string
}

// answering substitutes IAM for this test and restores it after.
func answering(t *testing.T, admins ...string) *iam {
	t.Helper()
	f := &iam{admins: map[string]bool{}}
	for _, org := range admins {
		f.admins[org] = true
	}
	orig := administers
	administers = func(_ context.Context, org, sub string) (bool, error) {
		f.asked = append(f.asked, org+"/"+sub)
		if f.down {
			return false, errors.New("iam: unreachable")
		}
		return f.admins[org], nil
	}
	t.Cleanup(func() { administers = orig })
	return f
}

// history is the event plane for the test: what each move asked it to copy, and
// what it answers. The first call finds `fresh` facts missing and every later one
// finds none, which is what the anti-join in the real statement does.
type history struct {
	fresh int
	asked []client.EventMoveIn
	fail  error
}

func carrying(t *testing.T, fresh int) *history {
	t.Helper()
	h := &history{fresh: fresh}
	orig := eventMove
	eventMove = func(_ context.Context, in *client.EventMoveIn) (*client.EventMoved, error) {
		h.asked = append(h.asked, *in)
		if h.fail != nil {
			return nil, h.fail
		}
		n := h.fresh
		h.fresh = 0
		return &client.EventMoved{Copied: n}, nil
	}
	t.Cleanup(func() { eventMove = orig })
	return h
}

// both are the callers a move needs: the destination's admin, who holds both orgs.
var both = mover{org: "dest", user: "u-1", orgs: "dest,src"}

// seed creates a project in src through the route and returns its slug and key.
func seed(t *testing.T, app *zip.App, name string) (slug, key string) {
	t.Helper()
	code, body := do(t, app, http.MethodPost, "/v1/project", "src", map[string]any{"name": name})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var p projectsProject
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("create decode: %v (%s)", err, body)
	}
	if p.Key == "" {
		t.Fatalf("a new project has no key: %s", body)
	}
	return p.Slug, p.Key
}

func moveBody(t *testing.T, body []byte) projectsMoved {
	t.Helper()
	var out projectsMoved
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("move decode: %v (%s)", err, body)
	}
	return out
}

// TestMoveKeepsTheKey is the point of the route: a project changes org and its
// site tag keeps working. The key is the project's, not the org's, so after the
// move it resolves to the destination — the next beacon lands there — while the
// source no longer has the project at all.
func TestMoveKeepsTheKey(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		answering(t, "src", "dest")
		h := carrying(t, 4)
		slug, key := seed(t, app, "Carbon District IE")

		code, body := asMover(t, app, http.MethodPost, "/v1/project/"+slug+"/move", both, map[string]any{"from": "src"})
		if code != http.StatusOK {
			t.Fatalf("move: %d %s", code, body)
		}
		got := moveBody(t, body)
		if got.Project.Org != "dest" || got.Project.Slug != slug || got.Project.Namespace != "dest" {
			t.Errorf("moved project reads org %q namespace %q slug %q, want dest/dest/%s", got.Project.Org, got.Project.Namespace, got.Project.Slug, slug)
		}
		if got.Project.Key != key {
			t.Errorf("the key changed across the move: %q -> %q", key, got.Project.Key)
		}
		if got.Events.Copied != 4 {
			t.Errorf("events copied %d, want the 4 the event plane reported", got.Events.Copied)
		}
		if want := (client.EventMoveIn{From: "src", To: "dest", Product: slug}); len(h.asked) != 1 || h.asked[0] != want {
			t.Errorf("event plane asked %+v, want exactly %+v", h.asked, want)
		}

		if code, body := do(t, app, http.MethodGet, "/v1/project/"+slug, "dest", nil); code != http.StatusOK {
			t.Errorf("destination GET: %d %s", code, body)
		}
		if code, _ := do(t, app, http.MethodGet, "/v1/project/"+slug, "src", nil); code != http.StatusNotFound {
			t.Errorf("source GET: %d, want 404 — the project left", code)
		}
		at, ok, err := keyResolver{store: mounted.State.store}.Resolve(t.Context(), key)
		if err != nil || !ok || at.Org != "dest" || at.Project != slug {
			t.Errorf("the key resolves to %+v %v %v, want org dest project %s", at, ok, err, slug)
		}
	})
}

// TestMoveNeedsBothOrgs is the authorisation rule. Every way of lacking it is
// refused with the SAME answer, so a refusal says nothing about which org, which
// project or which check, and the project is where it was.
func TestMoveNeedsBothOrgs(t *testing.T) {
	cases := []struct {
		name   string
		admins []string
		who    mover
		from   string
		down   bool
	}{
		{"admin in the source only", []string{"src"}, both, "src", false},
		{"a member but not an admin in the destination", []string{"src"}, mover{org: "dest", user: "u-1", orgs: "dest,src"}, "src", false},
		{"admin in the destination only", []string{"dest"}, both, "src", false},
		{"the destination is not in the signed set", []string{"src", "dest"}, mover{org: "dest", user: "u-1", orgs: "src"}, "src", false},
		{"the source is not in the signed set", []string{"src", "dest"}, mover{org: "dest", user: "u-1", orgs: "dest"}, "src", false},
		{"no signed set at all", []string{"src", "dest"}, mover{org: "dest", user: "u-1"}, "src", false},
		{"an operator acting as the person", []string{"src", "dest"}, mover{org: "dest", user: "u-1", orgs: "dest,src", actedBy: "admin/z"}, "src", false},
		{"IAM cannot answer", []string{"src", "dest"}, both, "src", true},
		{"the source is the destination", []string{"dest"}, both, "dest", false},
		{"no source named", []string{"src", "dest"}, both, "", false},
	}
	var wantCode int
	var wantBody string
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		h := carrying(t, 4)
		slug, key := seed(t, app, "Shop")
		for i, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				f := answering(t, c.admins...)
				f.down = c.down
				code, body := asMover(t, app, http.MethodPost, "/v1/project/"+slug+"/move", c.who, map[string]any{"from": c.from})
				if code == http.StatusOK || code >= 500 {
					t.Fatalf("a move without both orgs answered %d %s", code, body)
				}
				if i == 0 {
					wantCode, wantBody = code, string(body)
				}
				if code != wantCode || string(body) != wantBody {
					t.Errorf("refused with %d %s, want the one answer every refusal gives: %d %s", code, body, wantCode, wantBody)
				}
				if strings.Contains(string(body), "src") || strings.Contains(string(body), "dest") {
					t.Errorf("the refusal names an org: %s", body)
				}
				if len(h.asked) != 0 {
					t.Errorf("a refused move still asked the event plane: %+v", h.asked)
				}
				if code, _ := do(t, app, http.MethodGet, "/v1/project/"+slug, "src", nil); code != http.StatusOK {
					t.Errorf("source GET: %d, want 200 — the row must not have moved", code)
				}
				if code, _ := do(t, app, http.MethodGet, "/v1/project/"+slug, "dest", nil); code != http.StatusNotFound {
					t.Errorf("destination GET: %d, want 404", code)
				}
				if at, ok, _ := (keyResolver{store: mounted.State.store}).Resolve(t.Context(), key); !ok || at.Org != "src" {
					t.Errorf("the key resolves to %+v, want it still in src", at)
				}
			})
		}
	})
}

// TestMoveRefusesAPublishedSite: a project with a site footprint keeps its bytes,
// releases and hosts under the source's prefix, which the move does not carry. It
// is refused whole, 409, before anything changes.
func TestMoveRefusesAPublishedSite(t *testing.T) {
	cases := map[string]func(t *testing.T, st *Store, slug string){
		"live": func(t *testing.T, st *Store, slug string) {
			p, err := st.GetProject(t.Context(), "src", slug)
			if err != nil {
				t.Fatal(err)
			}
			p.Status = "live"
			if err := st.UpdateProject(t.Context(), p); err != nil {
				t.Fatal(err)
			}
		},
		"a release": func(t *testing.T, st *Store, slug string) {
			if err := st.PutRelease(t.Context(), Release{ID: "rel_1", Org: "src", Slug: slug, Prefix: "src/.releases/" + slug + "/rel_1/", CreatedAt: 1}); err != nil {
				t.Fatal(err)
			}
		},
		"a custom host": func(t *testing.T, st *Store, slug string) {
			if err := st.BindHost(t.Context(), "shop.example.com", "src", slug, 1); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, publish := range cases {
		t.Run(name, func(t *testing.T) {
			sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
				app := mountApp(t)
				answering(t, "src", "dest")
				h := carrying(t, 4)
				slug, _ := seed(t, app, "Published")
				publish(t, mounted.State.store, slug)

				code, body := asMover(t, app, http.MethodPost, "/v1/project/"+slug+"/move", both, map[string]any{"from": "src"})
				if code != http.StatusConflict {
					t.Fatalf("move of a published site: %d %s, want 409", code, body)
				}
				if len(h.asked) != 0 {
					t.Errorf("a refused move asked the event plane: %+v", h.asked)
				}
				if code, _ := do(t, app, http.MethodGet, "/v1/project/"+slug, "src", nil); code != http.StatusOK {
					t.Errorf("source GET: %d, want 200 — nothing moved", code)
				}
			})
		})
	}
}

// TestMoveRefusesATakenSlug: the destination already holds the slug, so there is
// nothing to re-home it as.
func TestMoveRefusesATakenSlug(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		answering(t, "src", "dest")
		carrying(t, 4)
		slug, _ := seed(t, app, "Shop")
		other := mkProject("dest", slug, "Squatter")
		if err := mounted.State.store.CreateProject(t.Context(), other); err != nil {
			t.Fatal(err)
		}
		code, body := asMover(t, app, http.MethodPost, "/v1/project/"+slug+"/move", both, map[string]any{"from": "src"})
		if code != http.StatusConflict {
			t.Fatalf("move onto a held slug: %d %s, want 409", code, body)
		}
	})
}

// TestMoveTwiceIsOneMove: the same call again moves nothing and copies nothing
// more. The project is where the first call put it, under the same key.
func TestMoveTwiceIsOneMove(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		answering(t, "src", "dest")
		h := carrying(t, 4)
		slug, key := seed(t, app, "Shop")

		path := "/v1/project/" + slug + "/move"
		code, body := asMover(t, app, http.MethodPost, path, both, map[string]any{"from": "src"})
		if code != http.StatusOK || moveBody(t, body).Events.Copied != 4 {
			t.Fatalf("first move: %d %s", code, body)
		}
		code, body = asMover(t, app, http.MethodPost, path, both, map[string]any{"from": "src"})
		if code != http.StatusOK {
			t.Fatalf("second move: %d %s", code, body)
		}
		again := moveBody(t, body)
		if again.Events.Copied != 0 {
			t.Errorf("the second move copied %d events, want none", again.Events.Copied)
		}
		if again.Project.Org != "dest" || again.Project.Key != key {
			t.Errorf("the second move answered org %q key %q, want dest and the same key", again.Project.Org, again.Project.Key)
		}
		if len(h.asked) != 2 || h.asked[0] != h.asked[1] {
			t.Errorf("event plane asked %+v, want the same question twice", h.asked)
		}
		code, body = do(t, app, http.MethodGet, "/v1/project", "dest", nil)
		var list []projectsProject
		if err := json.Unmarshal(body, &list); code != http.StatusOK || err != nil || len(list) != 1 {
			t.Errorf("destination holds %d projects (%d %v), want 1", len(list), code, err)
		}
	})
}

// TestMoveFinishesAfterTheCopyFails: the rows moved and the event plane did not
// answer, so the call is a 502 — and the same call again finishes the copy.
func TestMoveFinishesAfterTheCopyFails(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		answering(t, "src", "dest")
		h := carrying(t, 4)
		slug, _ := seed(t, app, "Shop")
		path := "/v1/project/" + slug + "/move"

		h.fail = zip.Errorf(http.StatusServiceUnavailable, "warehouse down")
		code, body := asMover(t, app, http.MethodPost, path, both, map[string]any{"from": "src"})
		if code != http.StatusBadGateway {
			t.Fatalf("move with the copy down: %d %s, want 502", code, body)
		}
		if code, _ := do(t, app, http.MethodGet, "/v1/project/"+slug, "dest", nil); code != http.StatusOK {
			t.Errorf("destination GET: %d, want 200 — the project moved", code)
		}

		h.fail = nil
		code, body = asMover(t, app, http.MethodPost, path, both, map[string]any{"from": "src"})
		if code != http.StatusOK || moveBody(t, body).Events.Copied != 4 {
			t.Fatalf("retry: %d %s, want the copy finished", code, body)
		}
	})
}
