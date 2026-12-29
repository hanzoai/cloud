package o11y

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/o11y/pkg/factory"
	o11yrt "hanzo.ai/o11y/pkg/o11y"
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
