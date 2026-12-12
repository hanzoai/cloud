package ci

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// Cold or stale upstream poller MUST fail closed with 503 Service Unavailable
// instead of silently returning 200 OK with empty runs:[] (eliminates 0 vs 115 replica drift).
func TestRunsReturns503InsteadOfSilentEmptyWhenPollerColdOrStale(t *testing.T) {
	origWait := coldWait
	coldWait = 120 * time.Millisecond
	t.Cleanup(func() { coldWait = origWait })

	t.Run("cold poller zero FetchedAt returns 503", func(t *testing.T) {
		coldHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"runs":[],"fetchedAt":"0001-01-01T00:00:00Z","stale":false}`)
		})
		app := zip.New(zip.Config{Logger: luxlog.New("test")})
		app.Use(cloud.Bridge())
		routes(app, &cloud.Service[state]{State: state{h: coldHandler}})

		code, body := get(t, app, "/v1/ci/runs", map[string]string{"X-User-IsAdmin": "true"})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("cold /v1/ci/runs = %d (%s), want 503", code, body)
		}
		if !strings.Contains(body, "cache cold") {
			t.Fatalf("expected explicit cold-cache diagnostic, got: %s", body)
		}
	})

	t.Run("stale poller with empty runs returns 503", func(t *testing.T) {
		staleHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"runs":[],"fetchedAt":"2026-12-12T07:00:00Z","stale":true}`)
		})
		app := zip.New(zip.Config{Logger: luxlog.New("test")})
		app.Use(cloud.Bridge())
		routes(app, &cloud.Service[state]{State: state{h: staleHandler}})

		code, body := get(t, app, "/v1/ci/runs", map[string]string{"X-User-IsAdmin": "true"})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("stale empty /v1/ci/runs = %d (%s), want 503", code, body)
		}
	})
}

func TestRunDetailAndLogsExposeJobsArtifactsAndExplicit503(t *testing.T) {
	origForge := ciForge
	t.Cleanup(func() { ciForge = origForge })

	sha := "f7c626844e156cd264c24a62db3823fa77518dad"
	digest := "c5118cfa8c90f30e90bb387b036f7e13c16b93d3737ec0d59e527355dc484635"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, forge.API)
		switch p {
		case "/repos/hanzoai/node/actions/runs/20573":
			_, _ = io.WriteString(w, `{"id":20573,"run_number":2,"head_branch":"ci/native-factory","head_sha":"`+sha+`","event":"workflow_dispatch","path":".hanzo/workflows/cicd.yml","status":"completed","conclusion":"failure","html_url":"https://git.hanzo.ai/hanzoai/node/actions/runs/20573"}`)
		case "/repos/hanzoai/node/actions/runs/20573/jobs":
			_, _ = io.WriteString(w, `{"jobs":[{"id":9001,"name":"build linux-amd64","status":"completed","conclusion":"success","runner_name":"amd64-1","labels":["linux-amd64"]},{"id":9002,"name":"build linux-arm64","status":"completed","conclusion":"failure","runner_name":"arm64-1","labels":["linux-arm64"],"steps":[{"number":1,"name":"Build","status":"completed","conclusion":"failure"}]}]}`)
		case "/repos/hanzoai/node/git/refs/tags/smoked/sha256-":
			_, _ = io.WriteString(w, `[{"ref":"refs/tags/smoked/sha256-`+digest+`","object":{"type":"commit","sha":"`+sha+`"}}]`)
		case "/repos/hanzoai/node/actions/jobs/9002/logs":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "compiling hanzod\n::error::zccache exit 125\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	ciForge = func(context.Context) (*forge.Client, error) {
		c, err := forge.New(srv.URL, "test-tok")
		if err != nil {
			return nil, err
		}
		return c.Machine(), nil
	}

	var eventHits atomic.Int32
	eventSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/auto/events" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer evt-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Idempotency-Key") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		eventHits.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(eventSrv.Close)

	pub, err := NewEventPublisher(eventSrv.URL, "evt-secret", eventSrv.Client(), nil)
	if err != nil {
		t.Fatalf("NewEventPublisher: %v", err)
	}

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	routes(app, &cloud.Service[state]{State: state{h: unconfigured(errors.New("unused")), events: pub}})

	// Cross-tenant isolation: acme cannot read hanzoai/node.
	code, _ := get(t, app, "/v1/ci/runs/20573?repo=hanzoai/node", map[string]string{"X-User-Id": "u1", "X-Org-Id": "acme"})
	if code != http.StatusForbidden {
		t.Fatalf("cross-tenant /v1/ci/runs/20573 = %d, want 403", code)
	}

	// Authorized hanzo caller gets jobs, steps, and immutable smoked artifact digest.
	code, body := get(t, app, "/v1/ci/runs/20573?repo=hanzoai/node", map[string]string{"X-User-Id": "u1", "X-Org-Id": "hanzo"})
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/20573 = %d: %s", code, body)
	}
	var detail RunDetail
	if err := json.Unmarshal([]byte(body), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.ID != 20573 || len(detail.Jobs) != 2 || len(detail.Artifacts) != 1 || detail.Artifacts[0] != "sha256:"+digest {
		t.Fatalf("unexpected detail: %+v", detail)
	}

	// Logs endpoint extracts failing job log cleanly.
	code, body = get(t, app, "/v1/ci/runs/20573/logs?repo=hanzoai/node", map[string]string{"X-User-Id": "u1", "X-Org-Id": "hanzo"})
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/20573/logs = %d: %s", code, body)
	}
	var logs RunLogsResult
	if err := json.Unmarshal([]byte(body), &logs); err != nil {
		t.Fatalf("decode logs: %v", err)
	}
	if len(logs.Jobs) != 1 || logs.Jobs[0].ID != 9002 || !strings.Contains(logs.Jobs[0].Log, "zccache exit 125") {
		t.Fatalf("unexpected logs: %+v", logs)
	}

	// Idempotency: both detail + logs observed the same completed run, but event published strictly ONCE.
	if got := eventHits.Load(); got != 1 {
		t.Fatalf("ci.run.completed emitted %d times, want strictly 1", got)
	}

	// Explicit 503 with REQUIRE_SIGNIN_VIEW diagnostic when forge returns 403.
	ciForge = func(context.Context) (*forge.Client, error) {
		return nil, forgeUnavailable(errors.New("forge: native authority answered HTTP 403"))
	}
	code, body = get(t, app, "/v1/ci/runs/20573?repo=hanzoai/node", map[string]string{"X-User-IsAdmin": "true"})
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "REQUIRE_SIGNIN_VIEW") {
		t.Fatalf("forge 403 detail = %d (%s), want 503 with REQUIRE_SIGNIN_VIEW hint", code, body)
	}
}

func TestEventPublisherConcurrentIdempotencyAndAuth(t *testing.T) {
	if _, err := NewEventPublisher("https://api.hanzo.ai", "", nil, nil); err == nil {
		t.Fatal("expected error when bearer token is empty")
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	pub, err := NewEventPublisher(srv.URL, "tok-123", srv.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}

	ev := RunCompletedEvent{
		Org:        "hanzo-inc",
		Repo:       "solar-crm",
		RunID:      20570,
		SHA:        "219c8b139d",
		Workflow:   "cicd.yml",
		Conclusion: "success",
	}

	var wg sync.WaitGroup
	var published atomic.Int32
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := pub.Publish(context.Background(), ev)
			if err != nil {
				t.Errorf("Publish: %v", err)
			}
			if ok {
				published.Add(1)
			}
		}()
	}
	wg.Wait()

	if calls.Load() != 1 || published.Load() != 1 {
		t.Fatalf("concurrent Publish calls=%d published=%d, want 1 and 1", calls.Load(), published.Load())
	}
}
