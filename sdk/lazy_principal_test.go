// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// facts is everything a typed op can learn about who is calling.
type facts struct {
	Org, Subject, Project, Brand, ActedBy, Caller, User, Route, ID string
	Orgs                                                           []string
	Validated, App, Keyed, Request, OrgAdmin, Super                bool
}

type whoIn struct {
	ID string `json:"id"`
}

func who(ctx context.Context, in *whoIn) (*facts, error) {
	s := &facts{ID: in.ID}
	s.Org, _ = principal.OrgFrom(ctx)
	s.Subject, s.Keyed = principal.SubjectFrom(ctx)
	s.Project = principal.ProjectFrom(ctx)
	s.Brand, _ = principal.BrandFrom(ctx)
	s.ActedBy = principal.ActFrom(ctx).Sub
	s.Orgs = principal.OrgsFrom(ctx)
	s.Validated = principal.ValidatedFrom(ctx)
	s.App = principal.AppFrom(ctx)
	s.Caller = zip.CallerOf(ctx).User
	if c, ok := Request(ctx); ok {
		s.Request, s.User, s.Route = true, c.User(), c.Param("id")
		s.OrgAdmin, s.Super = principal.IsOrgAdmin(c), principal.Super(c)
	}
	return s, nil
}

type twins struct {
	app     *zip.App
	sign    func(owner, sub string) string
	machine string // an application's own token
}

// eagerAndLazy is one app behind the real identity boundary, mounted twice.
func eagerAndLazy(t *testing.T) twins {
	t.Helper()
	_, key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, key.Public().(*mldsa.PublicKey)).URL, 0)
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, DisableStartupMessage: true})
	app.Use(SanitizeIdentity(v))
	app.Use(Bridge())
	plugin := func(name string, lazy bool) Plugin {
		return Plugin{Name: name, Price: Free, Lazy: lazy, Use: func(r Router, _ Deps) error {
			r.Group("/v1/"+name).Get("/who/:id", who)
			return nil
		}}
	}
	if _, err := UseAllWithStats(app, []Plugin{plugin("eagerwho", false), plugin("lazywho", true)},
		&Config{Enable: []string{"eagerwho", "lazywho"}}, Deps{}); err != nil {
		t.Fatal(err)
	}
	if !IsLazy("lazywho") {
		t.Fatal("lazywho did not mount lazily")
	}
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })
	return twins{app: app, machine: appToken(t, key, "acme-bot", "acme"), sign: func(owner, sub string) string {
		c := tokenClaims("hanzo-cli", owner, sub+"@example.com", true, time.Now().Add(time.Hour))
		c.Subject, c.Project = sub, "apollo"
		c.Orgs = []authz.Membership{{Org: owner, Role: authz.Admin}, {Org: owner + "-two", Role: authz.Member}}
		return signWith(t, key, c)
	}}
}

func (m twins) ask(t *testing.T, plugin, token string, headers map[string]string) (int, facts) {
	r := httptest.NewRequest(http.MethodGet, "/v1/"+plugin+"/who/7", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	resp, err := m.app.Test(r, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Errorf("%s: %v", plugin, err)
		return 0, facts{}
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var s facts
	if err := json.Unmarshal(b, &s); err != nil {
		t.Errorf("%s: %d %s", plugin, resp.StatusCode, b)
	}
	return resp.StatusCode, s
}

var claimed = map[string]string{
	"X-Org-Id": "victim", "X-User-Id": "victim/root", "X-User-IsAdmin": "true", "X-User-IsOrgAdmin": "true",
	"X-User-IsApp": "true", "X-User-Orgs": "victim", "X-User-Owner": "admin", "X-Acted-By": "victim",
}

func TestALazyAppSeesTheCallerAnEagerOneDoes(t *testing.T) {
	m := eagerAndLazy(t)
	for _, tc := range []struct {
		name, token, project string
		app                  bool
	}{
		{"a person", m.sign("acme", "alice"), "apollo", false},
		{"an application", m.machine, "default", true},
	} {
		for _, h := range []map[string]string{nil, claimed} {
			code, eager := m.ask(t, "eagerwho", tc.token, h)
			lazyCode, lazy := m.ask(t, "lazywho", tc.token, h)
			if code != http.StatusOK || !eager.Request || !eager.Validated || eager.Org != "acme" ||
				eager.Project != tc.project || eager.App != tc.app {
				t.Fatalf("%s, eager %v = %d %+v", tc.name, h, code, eager)
			}
			if lazyCode != code || !reflect.DeepEqual(lazy, eager) {
				t.Errorf("%s, headers %v:\n eager %d %+v\n lazy  %d %+v", tc.name, h, code, eager, lazyCode, lazy)
			}
		}
	}
}

func TestALazyAppTakesNoIdentityFromTheClient(t *testing.T) {
	m := eagerAndLazy(t)
	for _, h := range []map[string]string{nil, claimed} {
		for _, tok := range []string{"", "not-a-token"} {
			_, eager := m.ask(t, "eagerwho", tok, h)
			_, lazy := m.ask(t, "lazywho", tok, h)
			if lazy.Org != "" || lazy.Validated || lazy.Caller != "" || lazy.User != "" || lazy.OrgAdmin || lazy.Super || lazy.App || len(lazy.Orgs) != 0 {
				t.Errorf("token %q headers %v gave a lazy app a principal: %+v", tok, h, lazy)
			}
			if !reflect.DeepEqual(lazy, eager) {
				t.Errorf("token %q headers %v: eager %+v lazy %+v", tok, h, eager, lazy)
			}
		}
	}
}

func TestOneLazySlotKeepsConcurrentCallersApart(t *testing.T) {
	m := eagerAndLazy(t)
	toks := map[string]string{"acme": m.sign("acme", "alice"), "globex": m.sign("globex", "bob"), "": ""}
	var wg sync.WaitGroup
	for range 20 {
		for org, tok := range toks {
			wg.Go(func() {
				_, s := m.ask(t, "lazywho", tok, nil)
				if s.Org != org || (org != "" && (!s.Request || s.User != s.Caller || s.Subject != s.User || len(s.Orgs) == 0 || s.Orgs[0] != org)) {
					t.Errorf("%q saw %+v", org, s)
				}
			})
		}
	}
	wg.Wait()
}

// A subsystem that recovers after boot is served the same way a lazy one is.
func TestARecoveredAppSeesTheCaller(t *testing.T) {
	old := PluginRetryInitial
	PluginRetryInitial = 10 * time.Millisecond
	t.Cleanup(func() { PluginRetryInitial = old })
	_, key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, key.Public().(*mldsa.PublicKey)).URL, 0)
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, DisableStartupMessage: true})
	app.Use(SanitizeIdentity(v))
	app.Use(Bridge())
	// What the outer middleware still holds after the inner app has answered.
	app.Use(zip.H(func(c *zip.Ctx) error {
		err := c.Continue()
		if _, ok := Request(c.Context()); ok {
			c.SetHeader("X-Kept", "yes")
		}
		return err
	}))
	Degrade(app, Plugin{Name: "latewho", Price: Free, Use: func(r Router, _ Deps) error {
		r.Group("/v1/latewho").Get("/who/:id", who)
		return nil
	}}, Deps{}, context.DeadlineExceeded)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })

	c := tokenClaims("hanzo-cli", "acme", "alice@example.com", false, time.Now().Add(time.Hour))
	tok := signWith(t, key, c)
	deadline := time.Now().Add(10 * time.Second)
	for {
		r := httptest.NewRequest(http.MethodGet, "/v1/latewho/who/7", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		resp, err := app.Test(r)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusServiceUnavailable && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		var s facts
		if json.Unmarshal(b, &s) != nil || !s.Request || s.Org != "acme" || s.Route != "7" {
			t.Fatalf("recovered app saw %d %s", resp.StatusCode, b)
		}
		if resp.Header.Get("X-Kept") != "yes" {
			t.Fatal("the outer middleware lost its context")
		}
		return
	}
}

// A plugin with no routes (plane ops, a background loop) composes however it is
// mounted, and leaves the lazy app beside it seeing the caller.
func TestARoutelessPluginComposes(t *testing.T) {
	noop := func(Router, Deps) error { return nil }
	for _, lazy := range []bool{false, true} {
		app := zip.New(zip.Config{DisableStartupMessage: true})
		app.Use(Bridge())
		if _, err := UseAllWithStats(app, []Plugin{{Name: "quiet", Price: Free, Lazy: lazy, Use: noop}},
			&Config{Enable: []string{"quiet"}}, Deps{}); err != nil {
			t.Fatalf("lazy=%v: %v", lazy, err)
		}
		if err := app.Build(); err != nil {
			t.Fatalf("lazy=%v: %v", lazy, err)
		}
		if err := WakeLazy(context.Background(), "quiet"); err != nil {
			t.Fatalf("wake: %v", err)
		}
		_ = app.Shutdown()
	}
	m := eagerAndLazy(t)
	if code, s := m.ask(t, "lazywho", m.sign("acme", "alice"), nil); code != http.StatusOK || !s.Request || s.Org != "acme" {
		t.Fatalf("a lazy app with routes saw %d %+v", code, s)
	}
}
