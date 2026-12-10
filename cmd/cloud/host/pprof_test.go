package host

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestStartPprofLoopbackValidation(t *testing.T) {
	for _, bad := range []string{"0.0.0.0:6060", ":6060", "10.0.0.19:6060", "[::]:6060"} {
		if _, err := startPprof(context.Background(), bad, nil); err == nil {
			t.Fatalf("startPprof(%q) succeeded, want loopback rejection", bad)
		}
	}
	stop, err := startPprof(context.Background(), "", nil)
	if err != nil || stop != nil {
		t.Fatalf("startPprof(\"\") = (%v, %v), want (nil, nil)", stop != nil, err)
	}
}

func TestStartPprofServesAndStopsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stop, bound, err := startPprofListen(ctx, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatalf("startPprofListen(127.0.0.1:0): %v", err)
	}
	defer stop(context.Background())

	resp, err := http.Get("http://" + bound + "/debug/pprof/goroutine?debug=1")
	if err != nil {
		t.Fatalf("GET /debug/pprof/goroutine: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /debug/pprof/goroutine = %d, want 200: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "goroutine profile") {
		t.Fatalf("unexpected goroutine profile body: %q", string(body)[:min(len(body), 120)])
	}

	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, err := http.Get("http://" + bound + "/debug/pprof/")
		if err != nil {
			return
		}
		_ = r.Body.Close()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pprof server %s did not shut down after context cancellation", bound)
}
