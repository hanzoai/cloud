package triage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// THE SETTINGS ARE A SUPERADMIN'S, AND A SWITCH THAT IS ON NAMES WHO ACTS.
func TestOnlyASuperAdminSetsTriage(t *testing.T) {
	each(t, func(t *testing.T) {
		l := newLoop(t, Config{})
		o := ops{&cloud.Service[state]{State: state{store: l.store, log: l.log, now: l.state.now}}}
		person := zip.WithCaller(context.Background(), zip.Caller{Org: "hanzo", User: "u1", OrgAdmin: true})
		if _, err := o.setConfig(person, &Config{}); err == nil {
			t.Fatal("an org admin set the platform's loop")
		}
		if _, err := o.config(person, nil); err == nil {
			t.Fatal("an org admin read it")
		}
		super := zip.WithCaller(context.Background(), zip.Caller{Org: "admin", User: "z", Admin: true, Owner: "admin"})
		for name, bad := range map[string]Config{
			"no actor":          {Enabled: true, Label: "auto"},
			"no label":          {Enabled: true, Actor: "a"},
			"unknown class":     {Threshold: map[string]Limit{"weather": {Count: 1}}},
			"a negative figure": {Runs: Runs{PerDay: -1}},
			"a repository":      {Repos: []Repo{{Org: "hanzo", Repo: "cloud"}}},
		} {
			if _, err := o.setConfig(super, &bad); err == nil || strings.TrimSpace(err.Error()) == "" {
				t.Errorf("%s was saved", name)
			}
		}
		good := config(true, true)
		if _, err := o.setConfig(super, &good); err != nil {
			t.Fatal(err)
		}
		got, _ := o.config(super, nil)
		if !got.Enabled || got.Repos[0].Repo != "hanzo-inc/cloud" {
			t.Fatalf("saved %+v", got)
		}
	})
}

// TURNING THE KILL SWITCH ON IS ONE WRITE AND STOPS WHAT IS RUNNING.
func TestTheSwitchEndsRunsThroughTheEditor(t *testing.T) {
	each(t, func(t *testing.T) {
		l := newLoop(t, config(true, false))
		o := ops{&cloud.Service[state]{State: state{store: l.store, log: l.log, now: l.state.now}}}
		l.see(t, "efefefefefefefef", 3)
		off := config(true, false)
		off.Enabled = false
		super := zip.WithCaller(context.Background(), zip.Caller{Org: "admin", User: "z", Admin: true, Owner: "admin"})
		if _, err := o.setConfig(super, &off); err != nil {
			t.Fatal(err)
		}
		if len(l.w.stops) != 1 {
			t.Fatalf("the live run was not stopped: %+v", l.w.stops)
		}
	})
}

// TestAdminHTTP_OrgAdminForbidden verifies that an org-scoped admin
// (X-User-IsOrgAdmin=true, owner != "admin") is refused 403 Forbidden on every
// /v1/admin/triage/* route over HTTP.
func TestAdminHTTP_OrgAdminForbidden(t *testing.T) {
	each(t, func(t *testing.T) {
		l := newLoop(t, Config{})
		o := ops{&cloud.Service[state]{State: state{store: l.store, log: l.log, now: l.state.now}}}
		app := zip.New(zip.Config{DisableStartupMessage: true})
		app.Use(cloud.Bridge())
		g := app.Group("/v1/admin/triage")
		g.Get("/config", o.config)
		g.Put("/config", o.setConfig)
		g.Get("/faults", o.faults)
		g.Get("/work", o.work)

		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/v1/admin/triage/config"},
			{http.MethodPut, "/v1/admin/triage/config"},
			{http.MethodGet, "/v1/admin/triage/faults"},
			{http.MethodGet, "/v1/admin/triage/work"},
		} {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Org-Id", "acme")
			r.Header.Set("X-User-Id", "u_acme")
			r.Header.Set("X-User-Owner", "acme")
			r.Header.Set("X-User-IsOrgAdmin", "true")
			resp, err := app.Test(r, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatalf("%s %s: %v", tc.method, tc.path, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("org-admin %s %s = %d, want 403", tc.method, tc.path, resp.StatusCode)
			}
		}
	})
}
