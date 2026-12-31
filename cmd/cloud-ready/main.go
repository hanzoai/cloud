package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk/readiness"
)

const defaultDrainDelay = 15 * time.Second

// probeReady is the exec probe for the ZAP-only deployment. Always contact
// this pod, never another replica behind a service name. RoundTrip goes
// directly over ZAP, without proxy settings, redirect following or plaintext.
func probeReady(ctx context.Context, canary bool) error {
	timeout := 3 * time.Second
	if canary {
		// Zoo checks its own dependencies for up to two more seconds.
		timeout = 6 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tr := factory.NewZAPProbeTransport()
	defer tr.Close()
	return checkReady(ctx, tr, canary)
}

func checkReady(ctx context.Context, tr http.RoundTripper, canary bool) error {
	// The stream client half-closes sends on cancellation. A stuck peer can
	// still leave Recv blocked. Bound this one-shot command independently
	// and let the owner close the transport on return.
	done := make(chan error, 1)
	go func() { done <- readReady(ctx, tr, canary) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

const target = "zap://127.0.0.1:9653"

func readReady(ctx context.Context, tr http.RoundTripper, canary bool) error {
	if err := readVerdict(ctx, tr, "/readyz"); err != nil || !canary {
		return err
	}
	if err := readVerdict(ctx, tr, "/v1/health"); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target+"/v1/zoo/health", nil)
	if err != nil {
		return err
	}
	reply, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK {
		return errors.New("canary route failed")
	}
	return ctx.Err()
}

func readVerdict(ctx context.Context, tr http.RoundTripper, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", readiness.VerdictMedia)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("unsuccessful readiness response")
	}
	if resp.Header.Get("Content-Type") != readiness.VerdictMedia {
		return errors.New("missing native readiness verdict")
	}
	want := readiness.Verdict(true)
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(want)+1)))
	if err != nil || !bytes.Equal(body, want) {
		return errors.New("invalid or unready host")
	}
	return ctx.Err()
}

func drainSocketPath() string {
	if p := strings.TrimSpace(os.Getenv("CLOUD_DRAIN_SOCK")); p != "" {
		return p
	}
	if dir := strings.TrimSpace(os.Getenv("ZIP_RUNTIME_DIR")); dir != "" {
		return filepath.Join(dir, "cloud-drain.sock")
	}
	return filepath.Join(os.TempDir(), "cloud-drain.sock")
}

func envDrainDelay() time.Duration {
	raw := strings.TrimSpace(os.Getenv("CLOUD_DRAIN_DELAY"))
	if raw == "" {
		return defaultDrainDelay
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return defaultDrainDelay
	}
	return d
}

// drainHost triggers container-local preStop draining over the host's 0600 UDS
// so /readyz flips to 503 at t=0 before SIGTERM, then waits for the configured
// drain window so kubelet/edge stop routing to this pod while it stays up.
func drainHost(ctx context.Context, sockPath string, waitOverride *time.Duration) error {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(dctx, "unix", sockPath)
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://unix/drain", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("drain endpoint rejected request")
	}
	var payload struct {
		Status       string `json:"status"`
		DrainDelayMS *int64 `json:"drain_delay_ms"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&payload)

	wait := envDrainDelay()
	if payload.DrainDelayMS != nil && *payload.DrainDelayMS >= 0 {
		wait = time.Duration(*payload.DrainDelayMS) * time.Millisecond
	}
	if waitOverride != nil {
		wait = *waitOverride
		if wait < 0 {
			wait = 0
		}
	}
	if wait == 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type cliMode int

const (
	modeReady cliMode = iota
	modeCanary
	modeDrain
)

func parseArgs(args []string) (cliMode, *time.Duration, bool) {
	if len(args) == 0 {
		return modeReady, nil, true
	}
	if len(args) == 1 && args[0] == "--canary" {
		return modeCanary, nil, true
	}
	if args[0] != "--drain" {
		return 0, nil, false
	}
	var wait *time.Duration
	for i := 1; i < len(args); i++ {
		arg := args[i]
		var raw string
		switch {
		case strings.HasPrefix(arg, "--wait="):
			raw = strings.TrimPrefix(arg, "--wait=")
		case arg == "--wait" && i+1 < len(args):
			i++
			raw = args[i]
		default:
			return 0, nil, false
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return 0, nil, false
		}
		wait = &d
	}
	return modeDrain, wait, true
}

// Keep the exec path independent of the full Cloud plugin registry and init.
// No response body, identity or transport details belong in kubelet events.
func main() {
	mode, wait, ok := parseArgs(os.Args[1:])
	if !ok {
		os.Exit(1)
	}
	switch mode {
	case modeReady:
		if probeReady(context.Background(), false) != nil {
			os.Exit(1)
		}
	case modeCanary:
		if probeReady(context.Background(), true) != nil {
			os.Exit(1)
		}
	case modeDrain:
		if drainHost(context.Background(), drainSocketPath(), wait) != nil {
			os.Exit(1)
		}
	}
}
