package projects

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/sites"
	"hanzo.ai/cloud/internal/sqltest"
	cloud "hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// The database stops answering without closing its connections. The copy goes on
// answering: its probes at once, a custom domain it has served with the answer it
// had, one it has not with an error, and everything from the database again as
// soon as a new connection reaches it.
func TestTheCopyAnswersWhileTheDatabaseIsSilent(t *testing.T) {
	direct := sqltest.Server(t)
	proxy := sqltest.Silent(t, direct)
	t.Setenv("CLOUD_SQL_DSN", proxy.DSN)
	t.Setenv("CLOUD_SQL_DIAL_TIMEOUT", "") // the bound production runs with
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(sites.New(sites.Config{Apex: "hanzo.app", SelfDomains: []string{"hanzo.ai"}}, luxlog.New("test")).Middleware())
	app.Use(cloud.Bridge())
	ok := func(c *zip.Ctx) error { return c.JSON(http.StatusOK, "passed") }
	app.Raw(http.MethodGet, "/", ok)
	app.Raw(http.MethodGet, "/healthz", ok)
	if err := Use(app, cloud.Deps{MasterKey: testMaster, KMS: testKMS}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Shutdown() })

	now := time.Now().Unix()
	store := mounted.State.store
	if err := store.CreateProject(t.Context(), Project{Org: "acme", Slug: "shop", Name: "shop", Status: "live", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.BindHost(t.Context(), "www.customer.example", "acme", "shop", now); err != nil {
		t.Fatal(err)
	}

	type reply struct {
		status int
		site   string
		took   time.Duration
		err    error
	}
	// A POST to a site is answered 405 once the host has been looked up, so it
	// shows the lookup's answer without an object store behind it.
	ask := func(method, host, path string) reply {
		start := time.Now()
		res, err := app.Test(httptest.NewRequest(method, "http://"+host+path, nil), zip.TestConfig{Timeout: 8 * time.Second, FailOnTimeout: true})
		if err != nil {
			return reply{took: time.Since(start), err: err}
		}
		_ = res.Body.Close()
		return reply{status: res.StatusCode, site: res.Header.Get("X-Hanzo-Site"), took: time.Since(start)}
	}
	many := func(n int, f func() reply) []reply {
		out := make([]reply, n)
		var wg sync.WaitGroup
		for i := range out {
			wg.Add(1)
			go func() { defer wg.Done(); out[i] = f() }()
		}
		wg.Wait()
		return out
	}
	served := func(when string, rs ...reply) (slowest time.Duration) {
		t.Helper()
		bad := 0
		var first reply
		for _, r := range rs {
			slowest = max(slowest, r.took)
			if r.err != nil || r.status != http.StatusMethodNotAllowed || r.site != "shop" {
				if bad == 0 {
					first = r
				}
				bad++
			}
		}
		if bad > 0 {
			t.Errorf("%s: %d of %d requests for the site were not served (first: %d %q %v)", when, bad, len(rs), first.status, first.site, first.err)
		}
		return slowest
	}
	probes := func(when string) {
		t.Helper()
		for _, host := range []string{"10.1.2.3", "www.customer.example"} {
			if r := ask("GET", host, "/healthz"); r.err != nil || r.status != http.StatusOK || r.took > time.Second {
				t.Errorf("%s: /healthz by %s = %d in %v %v", when, host, r.status, r.took, r.err)
			}
		}
	}
	site := func() reply { return ask("POST", "www.customer.example", "/") }

	served("before", many(64, site)...)
	if r := ask("GET", "nobody.example", "/"); r.status != http.StatusOK {
		t.Fatalf("before: an unbound host = %d %v", r.status, r.err)
	}
	probes("before")
	time.Sleep(1500 * time.Millisecond) // idle long enough that reuse pings

	proxy.Hole()
	var during []reply
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); during = many(64, site) }()
	time.Sleep(200 * time.Millisecond)
	probes("during")
	wg.Wait()
	t.Logf("during: slowest site request %v", served("during", during...))
	t.Logf("during, again: slowest site request %v", served("during, again", many(64, site)...))
	if r := ask("GET", "never-asked.example", "/"); r.err != nil || r.status != http.StatusServiceUnavailable {
		t.Errorf("during: a host never looked up = %d %v, want 503 and never a pass-through", r.status, r.err)
	}
	probes("during, after the load")

	// A binding made while the copy cannot see the database: only a fresh read finds it.
	db, err := sql.Open("pgx", direct)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var schema string
	if err := db.QueryRow(`SELECT schema FROM public.cloud_schemas WHERE subsystem = 'projects'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO "`+schema+`".site_hosts (host, org, slug, created_at, updated_at) VALUES ('late.example', 'acme', 'shop', $1, $1)`, now); err != nil {
		t.Fatal(err)
	}

	proxy.Heal()
	healed := time.Now()
	for {
		r := ask("POST", "late.example", "/")
		if r.err == nil && r.status == http.StatusMethodNotAllowed && r.site == "shop" {
			break
		}
		if time.Since(healed) > 20*time.Second {
			t.Fatalf("after: the database is back and the copy has not read it in %v: %d %v", time.Since(healed), r.status, r.err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("after: read from the database again %v after it came back", time.Since(healed).Round(time.Millisecond))
	t.Logf("after: slowest site request %v", served("after", many(64, site)...))
	probes("after")
}
