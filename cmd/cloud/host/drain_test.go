package host

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/readiness"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// A host told to stop by a signal keeps its listener open for drainGrace (15s
// default, configurable via CLOUD_DRAIN_DELAY) after /readyz flips, so an edge
// and kubelet polling for readiness stop sending before connections are
// refused. Every other reason is a host with nobody to wait for: one that never
// served, one whose listener is gone, and one that lost its deployment to
// another coordinator.
func TestLingersWhenServing(t *testing.T) {
	t.Setenv(drainDelayEnv, "")
	for _, c := range []struct {
		reason string
		want   time.Duration
	}{
		{"signal:terminated", drainGrace},
		{"signal:interrupt", drainGrace},
		{"deployment_coordinator", 0},
		{"listener_error", 0},
		{"listener_return", 0},
		{"boot_failure", 0},
		{"run_return", 0},
		{"unspecified", 0},
	} {
		if got := lingers(c.reason); got != c.want {
			t.Errorf("lingers(%q) = %v, want %v", c.reason, got, c.want)
		}
	}

	t.Setenv(drainDelayEnv, "250ms")
	if got := lingers("signal:terminated"); got != 250*time.Millisecond {
		t.Fatalf("CLOUD_DRAIN_DELAY=250ms: lingers = %v, want 250ms", got)
	}
	t.Setenv(drainDelayEnv, "0s")
	if got := lingers("signal:terminated"); got != 0 {
		t.Fatalf("CLOUD_DRAIN_DELAY=0s: lingers = %v, want 0", got)
	}
	for _, bad := range []string{"-5s", "not-a-duration"} {
		t.Setenv(drainDelayEnv, bad)
		if got := lingers("signal:terminated"); got != drainGrace {
			t.Fatalf("CLOUD_DRAIN_DELAY=%q: lingers = %v, want default %v", bad, got, drainGrace)
		}
	}
}

// The wait must cover both the edge probe cadence (hanzo-ingress: 2s interval +
// 1s timeout) and the K8s kubelet readiness probe on sts/cloud (5s period x
// failureThreshold 3 = 15s) plus EndpointSlice propagation.
func TestDrainGraceCoversEdgeAndKubeletReadiness(t *testing.T) {
	const (
		edgeInterval, edgeTimeout = 2 * time.Second, 1 * time.Second
		kubePeriod, kubeThreshold = 5 * time.Second, 3
	)
	if drainGrace < 2*(edgeInterval+edgeTimeout) {
		t.Fatalf("drainGrace %v is under two edge polls (%v)", drainGrace, 2*(edgeInterval+edgeTimeout))
	}
	if want := kubePeriod * kubeThreshold; drainGrace < want {
		t.Fatalf("drainGrace %v is under kubelet readiness window (%v)", drainGrace, want)
	}
}

// TestGracefulDrain_FlipsReadinessImmediatelyAndServesInFlightAndTail proves:
//  1. /readyz (JSON + native VerdictMedia) and /v1/health (native VerdictMedia)
//     return 200 while serving.
//  2. Triggering drain via the container-local 0600 UDS (used by preStop
//     `/meta/cloud-ready --drain`) or SIGTERM IMMEDIATELY flips /readyz and
//     /v1/health readiness verdicts to 503 while keeping /healthz and plain
//     /v1/health liveness at 200.
//  3. Active in-flight requests and tail requests arriving during CLOUD_DRAIN_DELAY
//     continue succeeding with 200 on the live listener until the drain window
//     completes and graceful Shutdown closes the listener.
//  4. When preStop already flipped readiness via UDS, SIGTERM waits only the
//     remaining portion of CLOUD_DRAIN_DELAY (no double-sleep).
func TestGracefulDrain_FlipsReadinessImmediatelyAndServesInFlightAndTail(t *testing.T) {
	resetDrainStateForTest()
	t.Cleanup(resetDrainStateForTest)

	dir := kit.Sockets(t)
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	const delay = 250 * time.Millisecond
	t.Setenv(drainDelayEnv, delay.String())
	drainSock := filepath.Join(dir, drainSocketName)
	t.Setenv(drainSocketEnv, drainSock)

	app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true, Logger: luxlog.NewNoOpLogger()})
	health(app)

	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})
	app.Raw(http.MethodGet, "/v1/work/slow", func(c *zip.Ctx) error {
		close(slowEntered)
		<-slowRelease
		return c.JSON(http.StatusOK, map[string]string{"ok": "slow"})
	})
	app.Raw(http.MethodGet, "/v1/work/tail", func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]string{"ok": "tail"})
	})

	var leftCount atomic.Int32
	triggerDrain := func() {
		beginDrain(time.Now(), func() {
			leftCount.Add(1)
		})
	}

	hostCtx, stopHost := context.WithCancel(context.Background())
	defer stopHost()

	stopDrainCtl, err := serveDrainControl(hostCtx, drainSock, triggerDrain)
	if err != nil {
		t.Fatalf("serveDrainControl: %v", err)
	}
	defer stopDrainCtl()

	// Verify 0600 permissions on container-local drain UDS.
	info, err := os.Stat(drainSock)
	if err != nil {
		t.Fatalf("stat drain sock: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("drain socket perm = %o, want 0600", perm)
	}

	// Bind both a ZAP Unix listener and an HTTP Unix listener on the same app,
	// matching how the host runs its listeners.
	httpSock := filepath.Join(dir, "drain-http.sock")
	zapSock := filepath.Join(dir, "drain-zap.sock")
	listenDone := make(chan error, 1)
	go func() {
		listenDone <- app.Listen(zapSock, "http://"+httpSock)
	}()
	waitFor(t, httpSock)
	waitFor(t, zapSock)

	hc := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", httpSock)
			},
		},
	}
	get := func(path, accept string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://cloud"+path, nil)
		if err != nil {
			t.Fatalf("new req %s: %v", path, err)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	// 1. Healthy baseline: /readyz (JSON + native) and /v1/health (native) are 200.
	if code, _ := get("/readyz", ""); code != http.StatusOK {
		t.Fatalf("baseline /readyz = %d, want 200", code)
	}
	if code, body := get("/readyz", readiness.VerdictMedia); code != http.StatusOK || !bytes.Equal(body, readiness.Verdict(true)) {
		t.Fatalf("baseline native /readyz = %d %x, want 200 true", code, body)
	}
	if code, body := get("/v1/health", readiness.VerdictMedia); code != http.StatusOK || !bytes.Equal(body, readiness.Verdict(true)) {
		t.Fatalf("baseline native /v1/health = %d %x, want 200 true", code, body)
	}

	// 2. Start an active in-flight request that stays open across drain start.
	slowStatus := make(chan int, 1)
	go func() {
		code, _ := get("/v1/work/slow", "")
		slowStatus <- code
	}()
	select {
	case <-slowEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight slow request never entered handler")
	}

	// 3. Trigger preStop drain via the local UDS (simulating `/meta/cloud-ready --drain`).
	drainClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", drainSock)
			},
		},
	}
	drainResp, err := drainClient.Post("http://unix/drain", "", nil)
	if err != nil {
		t.Fatalf("POST /drain: %v", err)
	}
	var drainOut struct {
		Status       string `json:"status"`
		DrainDelayMS int64  `json:"drain_delay_ms"`
	}
	if err := json.NewDecoder(drainResp.Body).Decode(&drainOut); err != nil {
		drainResp.Body.Close()
		t.Fatalf("decode /drain response: %v", err)
	}
	drainResp.Body.Close()
	if drainResp.StatusCode != http.StatusOK || drainOut.Status != "draining" || drainOut.DrainDelayMS <= 0 {
		t.Fatalf("POST /drain = %d %+v, want 200 draining with positive drain_delay_ms", drainResp.StatusCode, drainOut)
	}
	if leftCount.Load() != 1 {
		t.Fatalf("leave callback called %d times, want 1", leftCount.Load())
	}

	// 4. Readiness MUST flip to 503 IMMEDIATELY while liveness stays 200.
	if code, body := get("/readyz", ""); code != http.StatusServiceUnavailable || !bytes.Contains(body, []byte(`"draining"`)) {
		t.Fatalf("draining /readyz = %d %s, want 503 draining", code, body)
	}
	if code, body := get("/readyz", readiness.VerdictMedia); code != http.StatusServiceUnavailable || !bytes.Equal(body, readiness.Verdict(false)) {
		t.Fatalf("draining native /readyz = %d %x, want 503 false", code, body)
	}
	if code, body := get("/v1/health", readiness.VerdictMedia); code != http.StatusServiceUnavailable || !bytes.Equal(body, readiness.Verdict(false)) {
		t.Fatalf("draining native /v1/health = %d %x, want 503 false", code, body)
	}
	if code, _ := get("/healthz", ""); code != http.StatusOK {
		t.Fatalf("draining /healthz = %d, want 200 (liveness stays alive)", code)
	}
	if code, _ := get("/v1/health", ""); code != http.StatusOK {
		t.Fatalf("draining public /v1/health = %d, want 200 (liveness stays alive)", code)
	}

	// 5. Tail requests arriving during the drain delay MUST continue succeeding with 200.
	for range 3 {
		if code, _ := get("/v1/work/tail", ""); code != http.StatusOK {
			t.Fatalf("tail request during drain window = %d, want 200", code)
		}
	}

	// 6. Simulate SIGTERM arriving midway through the drain window: halt waits
	//    only the remaining portion of CLOUD_DRAIN_DELAY, serves tail traffic
	//    until the window ends, then drains the in-flight slow request cleanly.
	haltDone := make(chan struct{})
	haltStart := time.Now()
	halt := haltOnce(luxlog.NewNoOpLogger(), func(reason string, _ error) {
		stopHost()
		triggerDrain()
		if wait := remainingDrain(reason, time.Now()); wait > 0 {
			time.Sleep(wait)
		}
		shutdownWithRuntime(app, nil, 2*time.Second)
		close(haltDone)
	})
	go halt("signal:terminated", nil)

	// Immediately after SIGTERM, another tail request still succeeds during the remaining window.
	if code, _ := get("/v1/work/tail", ""); code != http.StatusOK {
		t.Fatalf("tail request during remaining SIGTERM drain window = %d, want 200", code)
	}
	// Release the in-flight slow request so graceful Shutdown completes cleanly.
	close(slowRelease)
	select {
	case code := <-slowStatus:
		if code != http.StatusOK {
			t.Fatalf("in-flight slow request = %d, want 200", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight slow request did not finish")
	}

	select {
	case <-haltDone:
	case <-time.After(5 * time.Second):
		t.Fatal("halt did not complete")
	}
	if elapsed := time.Since(haltStart); elapsed > delay+time.Second {
		t.Fatalf("halt took %v (double-slept past delay=%v)", elapsed, delay)
	}
	if leftCount.Load() != 1 {
		t.Fatalf("leave callback called %d times across preStop+SIGTERM, want 1 (idempotent)", leftCount.Load())
	}

	select {
	case <-listenDone:
	case <-time.After(3 * time.Second):
		t.Fatal("app.Listen did not return after graceful shutdown")
	}
}

func TestRemainingDrain_AvoidsDoubleWaitAfterPreStop(t *testing.T) {
	resetDrainStateForTest()
	t.Cleanup(resetDrainStateForTest)
	t.Setenv(drainDelayEnv, "15s")

	t0 := time.Now()
	if got := remainingDrain("signal:terminated", t0); got != 15*time.Second {
		t.Fatalf("before drain: remaining = %v, want 15s", got)
	}
	beginDrain(t0, nil)
	if got := remainingDrain("signal:terminated", t0.Add(10*time.Second)); got != 5*time.Second {
		t.Fatalf("10s after preStop: remaining = %v, want 5s", got)
	}
	if got := remainingDrain("signal:terminated", t0.Add(15*time.Second)); got != 0 {
		t.Fatalf("15s after preStop: remaining = %v, want 0", got)
	}
	if got := remainingDrain("deployment_coordinator", t0); got != 0 {
		t.Fatalf("non-signal reason: remaining = %v, want 0", got)
	}
}
