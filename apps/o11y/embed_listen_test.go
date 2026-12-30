package o11y

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/uptrace/bun"
	"hanzo.ai/cloud/sdk/readiness"
	o11ycache "hanzo.ai/o11y/pkg/cache"
	"hanzo.ai/o11y/pkg/factory"
	o11yrt "hanzo.ai/o11y/pkg/o11y"
	"hanzo.ai/o11y/pkg/sqlstore"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/telemetrystore/datastoretelemetrystore"
)

func TestEmbeddedAPIStartsWithoutConsoleFiles(t *testing.T) {
	t.Setenv("CLOUD_STATELESS", "true")
	t.Setenv("O11Y_WEB_ENABLED", "true")
	t.Setenv("O11Y_WEB_DIRECTORY", t.TempDir())
	t.Setenv("O11Y_SQLSTORE_PROVIDER", "postgres")
	t.Setenv("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_ENABLED", "")
	applyEmbedEnvDefaults("")
	cfg, err := embeddedConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SQLStore.Provider != "postgres" || cfg.Prometheus.ActiveQueryTrackerConfig.Enabled {
		t.Fatal("stateless startup requires Hanzo SQL and no disk query tracker")
	}
	web, err := factory.NewProviderFromNamedMap(t.Context(), providerSettings(), cfg.Web,
		o11yrt.NewWebProviderFactories(cfg.Global), cfg.Web.Provider())
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	web.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("standalone console served by Cloud: %d", rec.Code)
	}
}

func TestStartupCauseKeepsDetailsPrivate(t *testing.T) {
	for cause, want := range map[error]string{
		errControlStore:  "o11y control store unavailable",
		errRuntimeConfig: "o11y configuration invalid",
		datastoretelemetrystore.ErrPurePQRequired: "o11y datastore TLS unavailable",
		context.DeadlineExceeded:                  "o11y startup timed out",
		errors.New("unknown"):                     "embedded o11y startup failed",
	} {
		if got := startupCause(fmt.Errorf("private details: %w", cause)).Error(); got != want {
			t.Fatalf("public cause = %q, want %q", got, want)
		}
	}
}

// The embedded runtime starts no profile listener of its own, and one an
// operator turns on stays on loopback.
func TestTheEmbeddedProfileListenerStaysOnLoopback(t *testing.T) {
	t.Setenv("O11Y_PPROF_ENABLED", "")
	applyEmbedEnvDefaults(t.TempDir())
	cfg, err := embeddedConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PProf.Enabled || cfg.PProf.Address != "127.0.0.1:6060" {
		t.Fatalf("by default: enabled=%v at %s", cfg.PProf.Enabled, cfg.PProf.Address)
	}
	for given, want := range map[string]string{
		"0.0.0.0:7070": "127.0.0.1:7070",
		":7070":        "127.0.0.1:7070",
		"[::]:7070":    "127.0.0.1:7070",
		"[::1]:7070":   "[::1]:7070",
		"nonsense":     "127.0.0.1:6060",
	} {
		t.Setenv("O11Y_PPROF_ENABLED", "true")
		t.Setenv("O11Y_PPROF_ADDRESS", given)
		cfg, err := embeddedConfig(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.PProf.Enabled || cfg.PProf.Address != want {
			t.Errorf("%s: enabled=%v at %s, want %s", given, cfg.PProf.Enabled, cfg.PProf.Address, want)
		}
	}
}

func TestEmbeddedStoreRecoversOnDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer stopRuntime(context.Background())
		var attempts atomic.Int32
		resume := make(chan struct{})
		h := startRuntime(func(ctx context.Context) (http.Handler, error) {
			if attempts.Add(1) == 1 {
				return nil, errControlStore
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-resume:
				return http.NotFoundHandler(), nil
			}
		})
		read := func(user string) int {
			req := httptest.NewRequest(http.MethodGet, "/v1/o11y/llm/observations", nil)
			req.Header.Set("X-User-Id", user)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			return w.Code
		}
		synctest.Wait()
		if read("member") != http.StatusServiceUnavailable || readiness.Degradations()["o11y-runtime"] == "" {
			t.Fatal("failed startup was not reported")
		}
		time.Sleep(time.Minute) // virtual time
		read("")
		synctest.Wait()
		if attempts.Load() != 1 {
			t.Fatal("startup retried without an eligible request")
		}
		for range 16 {
			go read("member")
		}
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatalf("got %d attempts, want the initial open and one retry", attempts.Load())
		}
		close(resume)
		synctest.Wait()
		if read("member") != http.StatusNotFound || readiness.Degradations()["o11y-runtime"] != "" {
			t.Fatal("recovered handler did not take over")
		}
	})
}

func TestEmbeddedStartupDoesNotRestartPartialRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer stopRuntime(context.Background())
		var attempts atomic.Int32
		h := startRuntime(func(context.Context) (http.Handler, error) {
			attempts.Add(1)
			return nil, errors.New("partial initialization")
		})
		synctest.Wait()
		time.Sleep(time.Minute)
		r := httptest.NewRequest(http.MethodGet, "/v1/o11y/logs", nil)
		r.Header.Set("X-User-Id", "member")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		synctest.Wait()
		if w.Code != http.StatusServiceUnavailable || attempts.Load() != 1 {
			t.Fatalf("got status %d and %d attempts", w.Code, attempts.Load())
		}
	})
}

func TestEmbeddedServerInitAutoRecoversInBackground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer stopRuntime(context.Background())
		var attempts atomic.Int32
		h := startRuntime(func(context.Context) (http.Handler, error) {
			if attempts.Add(1) <= 2 {
				return nil, errEmbeddedServerInit
			}
			return http.NotFoundHandler(), nil
		})
		synctest.Wait()
		if got := readiness.Degradations()["o11y-runtime"]; got == "" {
			t.Fatal("initial errEmbeddedServerInit was not reported as degraded")
		}
		if attempts.Load() != 1 {
			t.Fatalf("got %d attempts after initial fail, want 1", attempts.Load())
		}

		// First background recovery fires after embeddedRecoveryInterval (15s).
		time.Sleep(embeddedRecoveryInterval)
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatalf("got %d attempts after first recovery window, want 2", attempts.Load())
		}
		if got := readiness.Degradations()["o11y-runtime"]; got == "" {
			t.Fatal("expected o11y-runtime still degraded after second failure")
		}

		// Second background recovery backs off to 2*embeddedRecoveryInterval (30s) and succeeds.
		time.Sleep(2 * embeddedRecoveryInterval)
		synctest.Wait()
		if attempts.Load() != 3 {
			t.Fatalf("got %d attempts after second recovery window, want 3", attempts.Load())
		}
		if got := readiness.Degradations()["o11y-runtime"]; got != "" {
			t.Fatalf("o11y-runtime remained degraded after recovery: %q", got)
		}

		req := httptest.NewRequest(http.MethodGet, "/v1/o11y/logs", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("recovered handler returned %d, want 404", w.Code)
		}
	})
}

func TestRetryEmbeddedStep(t *testing.T) {
	orig := embeddedInitBackoffs
	embeddedInitBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { embeddedInitBackoffs = orig })

	t.Run("recovers within retry budget", func(t *testing.T) {
		var n int
		err := retryEmbeddedStep(context.Background(), func(context.Context) error {
			n++
			if n < 3 {
				return errors.New("transient")
			}
			return nil
		})
		if err != nil || n != 3 {
			t.Fatalf("retryEmbeddedStep = (err=%v, attempts=%d), want (nil, 3)", err, n)
		}
	})

	t.Run("stops on context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var n int
		err := retryEmbeddedStep(ctx, func(context.Context) error {
			n++
			cancel()
			return errors.New("transient")
		})
		if err == nil || n != 1 {
			t.Fatalf("canceled retryEmbeddedStep = (err=%v, attempts=%d), want (err, 1)", err, n)
		}
	})
}

type fakeCloserTelemetryStore struct {
	telemetrystore.TelemetryStore
	closed atomic.Int32
}

func (f *fakeCloserTelemetryStore) Close() error {
	f.closed.Add(1)
	return nil
}

type fakeCloserCache struct {
	o11ycache.Cache
	closed atomic.Int32
}

func (f *fakeCloserCache) Close() error {
	f.closed.Add(1)
	return nil
}

type fakeSQLStore struct {
	sqlstore.SQLStore
	db *sql.DB
}

func (f *fakeSQLStore) SQLDB() *sql.DB { return f.db }
func (f *fakeSQLStore) BunDB() *bun.DB { return nil }

func TestCloseEmbeddedO11yPreservesHostPool(t *testing.T) {
	ts := &fakeCloserTelemetryStore{}
	c := &fakeCloserCache{}
	hostDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer hostDB.Close()

	prev := controlStorePool.Swap(hostDB)
	t.Cleanup(func() { controlStorePool.Store(prev) })

	closeEmbeddedO11y(&o11yrt.O11y{
		TelemetryStore: ts,
		Cache:          c,
		SQLStore:       &fakeSQLStore{db: hostDB},
	})
	if ts.closed.Load() != 1 || c.closed.Load() != 1 {
		t.Fatalf("expected TelemetryStore and Cache closed once, got ts=%d cache=%d", ts.closed.Load(), c.closed.Load())
	}
	if err := hostDB.Ping(); err != nil {
		t.Fatalf("host-owned controlStorePool was closed unexpectedly: %v", err)
	}

	// An unshared per-attempt DB IS closed.
	ownedDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	closeEmbeddedO11y(&o11yrt.O11y{
		SQLStore: &fakeSQLStore{db: ownedDB},
	})
	if err := ownedDB.Ping(); err == nil {
		t.Fatal("expected unshared SQLStore DB to be closed")
	}
}
