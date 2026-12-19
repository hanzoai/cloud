package workflow

import (
	"context"
	"encoding/json"
	tasksauth "hanzo.ai/tasks/pkg/auth"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/plane"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestReservationGateBlocksWorkerClaimAndDirectEnqueue(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "wfresgate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	t.Cleanup(plane.Unbind)

	var dgxReserved atomic.Bool
	dgxReserved.Store(true)
	const activeLeaseID = "res-dgx-1"
	const expiresAt = "2026-12-19T10:15:00Z"

	peer := zip.New(zip.Config{Logger: luxlog.New("test")})
	peer.Post("/compute/reservation-check", func(_ context.Context, in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
		if !dgxReserved.Load() {
			return &client.FleetReservationCheckOut{Reserved: false}, nil
		}
		if in.Target == "dgx" || (in.Target == "" && in.WhenIdleOnly) {
			if in.ReservationID == activeLeaseID {
				return &client.FleetReservationCheckOut{Reserved: false}, nil
			}
			return &client.FleetReservationCheckOut{
				Reserved:            true,
				BlockingIDs:         []string{activeLeaseID},
				Targets:             []string{"dgx"},
				EarliestAvailableAt: expiresAt,
				RetryAfterSeconds:   900,
			}, nil
		}
		return &client.FleetReservationCheckOut{Reserved: false}, nil
	}, zip.WithOperationID(client.ComputeReservationCheck))
	sock := zip.SocketPath("compute")
	go func() { _ = peer.Listen(sock) }()
	t.Cleanup(func() { _ = peer.Shutdown() })
	for range 300 {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	srv := linked(t)
	// Pre-queue one background job on the shared gpu-jobs lane BEFORE reservation.
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "bg-job-1", "bg-job-1",
		tasks.TypeRef{Name: "research.bench"}, "gpu-jobs", json.RawMessage(`{"class":"p3"}`),
		&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-bob", "bg-job-1"); err != nil {
		t.Fatalf("pre-queue bg-job-1: %v", err)
	}

	mux := httpMux(srv)

	// 1. Direct enqueue targeting reserved dgx without reservation_id is refused 409.
	code, body := req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities", "acme", map[string]any{
		"activityId":   "direct-1",
		"runId":        "direct-1",
		"activityType": map[string]any{"name": "hanzod.run"},
		"taskQueue":    "queue:dgx.p2",
		"input":        map[string]any{"target": "dgx", "class": "p2"},
	})
	if code != http.StatusConflict {
		t.Fatalf("direct enqueue to reserved dgx = %d (%s), want 409", code, body)
	}

	// 2. Worker on reserved dgx polling shared gpu-jobs lane gets 204 No Content (cannot steal pre-queued bg-job-1).
	code, body = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue":    "gpu-jobs",
		"identity":     "dgx",
		"leaseSeconds": 60,
	})
	if code != http.StatusNoContent {
		t.Fatalf("reserved worker dgx claim = %d (%s), want 204", code, body)
	}

	// 3. Unreserved worker spark CAN claim from gpu-jobs immediately.
	code, body = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue":    "gpu-jobs",
		"identity":     "spark",
		"leaseSeconds": 60,
	})
	if code != http.StatusOK {
		t.Fatalf("unreserved worker spark claim = %d (%s), want 200", code, body)
	}

	// 4. Pre-queue a job pinned to gpu:dgx; worker dgx WITHOUT reservation_id gets 204, WITH reservation_id gets 200.
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "pinned-1", "pinned-1",
		tasks.TypeRef{Name: "research.bench"}, "gpu:dgx", json.RawMessage(`{"class":"p1"}`),
		&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-alice", "pinned-1"); err != nil {
		t.Fatalf("queue pinned-1: %v", err)
	}
	code, _ = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue": "gpu:dgx",
		"identity":  "dgx",
	})
	if code != http.StatusNoContent {
		t.Fatalf("dgx claim without reservation_id = %d, want 204", code)
	}
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "held", "held", tasks.TypeRef{Name: "research.bench"}, "gpu:dgx@"+activeLeaseID, json.RawMessage(`{}`), &tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-alice", "held"); err != nil {
		t.Fatal(err)
	}
	code, body = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue":      "gpu:dgx",
		"identity":       "dgx",
		"reservation_id": activeLeaseID,
	})
	if code != http.StatusOK {
		t.Fatalf("dgx claim with matching reservation_id = %d (%s), want 200", code, body)
	}

	// 5. Once reservation releases, worker dgx claims queued work normally without reservation_id.
	if _, err := srv.View(tasks.Org("acme")).StartActivity("gpu-jobs", "after-1", "after-1",
		tasks.TypeRef{Name: "research.bench"}, "gpu:dgx", json.RawMessage(`{}`),
		&tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "10m", "2m", "u-bob", "after-1"); err != nil {
		t.Fatalf("queue after-1: %v", err)
	}
	dgxReserved.Store(false)
	code, body = req(t, mux, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/activities/claim", "acme", map[string]any{
		"taskQueue": "gpu:dgx",
		"identity":  "dgx",
	})
	if code != http.StatusOK {
		t.Fatalf("dgx claim after release = %d (%s), want 200", code, body)
	}
}

// Existing engine tests have no compute peer. Model an empty reservation store.
func unreservedMux(srv *tasks.Embedded) http.Handler {
	return fleetMux(srv, func(next http.Handler) http.Handler {
		return checkedFleetRequests(next, func(context.Context, *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
			return &client.FleetReservationCheckOut{}, nil
		})
	})
}

func TestFleetClaimDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, queue, worker, lease string
		want                       int
	}{
		{"shared", "gpu-jobs", "dgx", "res-active", 204},
		{"alternate", "gpu:evo", "dgx", "", 204},
		{"host", "hanzod:dgx", "evo", "", 204},
		{"pinned", "gpu:dgx", "dgx", "", 200},
		{"stale", "gpu:dgx", "dgx", "res-old", 204},
		{"internal", "gpu:dgx@res-active", "dgx", "", 400},
		{"authorized", "gpu:dgx", "dgx", "res-active", 200},
		{"available", "gpu:evo", "evo", "", 200},
		{"unavailable", "gpu:offline", "offline", "", 503},
		{"empty", "gpu-jobs", "", "", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := checkedFleetRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got struct {
					TaskQueue   string
					WaitSeconds int
				}
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Fatal(err)
				}
				if got.WaitSeconds != 0 {
					t.Fatal("claim retained long poll across lease change")
				}
				if tc.worker == "dgx" && got.TaskQueue != "gpu:dgx@res-active" {
					t.Fatalf("unsafe claim on %s", got.TaskQueue)
				}
				w.WriteHeader(200)
			}), func(ctx context.Context, in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
				if in.Target == "offline" {
					return nil, context.DeadlineExceeded
				}
				return &client.FleetReservationCheckOut{Reserved: in.Target == "dgx", BlockingIDs: []string{"res-active"}}, nil
			})
			b, _ := json.Marshal(map[string]any{"waitSeconds": 30, "taskQueue": tc.queue, "identity": tc.worker, "reservation_id": tc.lease})
			req := httptest.NewRequest("POST", gpuJobsClaimPath, strings.NewReader(string(b)))
			req = req.WithContext(tasksauth.WithIdentity(req.Context(), "acme", "", "user", ""))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("got %d want %d", w.Code, tc.want)
			}
		})
	}
}
