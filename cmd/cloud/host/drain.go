package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// drainGrace is the default delay a host stays up and NotReady after
	// readiness flips before closing listeners. It covers both the edge probe
	// cadence (hanzo-ingress: 2s interval, 1s timeout) and the K8s kubelet
	// readiness probe on sts/cloud (5s period x failureThreshold 3 = 15s) plus
	// EndpointSlice propagation. Override with CLOUD_DRAIN_DELAY (e.g. "15s").
	drainGrace = 15 * time.Second

	drainDelayEnv   = "CLOUD_DRAIN_DELAY"
	drainSocketEnv  = "CLOUD_DRAIN_SOCK"
	drainSocketName = "cloud-drain.sock"
)

// drainingSince records the UnixNano timestamp of the first transition into
// draining (whether triggered at t=0 by preStop via cloud-ready --drain or by
// SIGTERM). Tracking the transition timestamp ensures SIGTERM sleeps only the
// remaining portion of CLOUD_DRAIN_DELAY when preStop already flipped
// readiness, while still waiting the full window on a direct SIGTERM.
var drainingSince atomic.Int64

// drainDelay returns the configured drain delay (CLOUD_DRAIN_DELAY) or
// drainGrace (15s) when unset or invalid. An explicit "0s" is honored for
// fast unit tests or intentional immediate teardown.
func drainDelay() time.Duration {
	raw := strings.TrimSpace(os.Getenv(drainDelayEnv))
	if raw == "" {
		return drainGrace
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return drainGrace
	}
	return d
}

// lingers is how long halt keeps the listener open after readiness flips:
// drainDelay() for a host that was told to stop by a signal while it served,
// nothing for any other reason. A host that never served (a boot that failed)
// or whose listener is gone has nobody to wait for, and one that lost its
// deployment to another coordinator must not answer requests beside the host
// that replaced it.
func lingers(reason string) time.Duration {
	if strings.HasPrefix(reason, "signal:") {
		return drainDelay()
	}
	return 0
}

// beginDrain flips readiness to NotReady immediately and runs leave once on the
// first transition so peers remove this pod from membership before teardown.
func beginDrain(now time.Time, leave func()) {
	draining.Store(true)
	if drainingSince.CompareAndSwap(0, now.UnixNano()) && leave != nil {
		leave()
	}
}

// remainingDrain returns how much of the drain window remains for reason at
// now. If preStop already called beginDrain earlier, only the unelapsed
// remainder is returned so SIGTERM does not double-wait.
func remainingDrain(reason string, now time.Time) time.Duration {
	want := lingers(reason)
	if want <= 0 {
		return 0
	}
	if since := drainingSince.Load(); since > 0 {
		elapsed := now.Sub(time.Unix(0, since))
		if elapsed >= want {
			return 0
		}
		if elapsed > 0 {
			return want - elapsed
		}
	}
	return want
}

func resetDrainStateForTest() {
	draining.Store(false)
	drainingSince.Store(0)
}

func drainSocketPath() string {
	if p := strings.TrimSpace(os.Getenv(drainSocketEnv)); p != "" {
		return p
	}
	if dir := strings.TrimSpace(os.Getenv("ZIP_RUNTIME_DIR")); dir != "" {
		return filepath.Join(dir, drainSocketName)
	}
	return filepath.Join(os.TempDir(), drainSocketName)
}

// serveDrainControl exposes a container-local 0600 Unix domain socket for
// preStop hooks (`/meta/cloud-ready --drain`) to flip readiness to 503 at t=0
// without exposing any unauthenticated remote drain trigger on :9653.
func serveDrainControl(ctx context.Context, sockPath string, onDrain func()) (func(), error) {
	if strings.TrimSpace(sockPath) == "" {
		return nil, errors.New("drain control: empty socket path")
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return nil, fmt.Errorf("drain control: mkdir: %w", err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("drain control: listen %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("drain control: chmod %s: %w", sockPath, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/drain", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if onDrain != nil {
			onDrain()
		}
		rem := remainingDrain("signal:terminated", time.Now())
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":         "draining",
			"drain_delay_ms": rem.Milliseconds(),
		})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 2 * time.Second,
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ln)
	}()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
			<-served
			_ = os.Remove(sockPath)
		})
	}
	if ctx != nil {
		go func() {
			select {
			case <-ctx.Done():
				stop()
			case <-served:
			}
		}()
	}
	return stop, nil
}
