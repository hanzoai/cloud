package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/readiness"
)

type probeReply func(*http.Request) (*http.Response, error)

func (f probeReply) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestNativeReadiness(t *testing.T) {
	yes, no := string(readiness.Verdict(true)), string(readiness.Verdict(false))
	for _, tc := range []struct {
		name string
		code int
		body string
		ok   bool
	}{
		{"ready", 200, yes, true},
		{"negative", 200, no, false},
		{"draining", 503, no, false},
		{"contradictory", 503, yes, false},
		{"redirect", 302, yes, false},
		{"legacy", 200, `{"status":"ok"}`, false},
		{"media", 200, yes, false},
		{"oversize", 200, yes + "x", false},
		{"truncated", 200, yes[:len(yes)-1], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkReady(t.Context(), probeReply(func(req *http.Request) (*http.Response, error) {
				if req.Method != "GET" || req.URL.String() != "zap://127.0.0.1:9653/readyz" {
					t.Errorf("bad target %s %s", req.Method, req.URL)
				}
				if req.Header.Get("Accept") != readiness.VerdictMedia {
					t.Error("native verdict not requested")
				}
				media := readiness.VerdictMedia
				if tc.name == "media" {
					media = "application/json"
				}
				return &http.Response{StatusCode: tc.code, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}), false)
			if (err == nil) != tc.ok {
				t.Fatalf("result %v, want success %t", err, tc.ok)
			}
		})
	}
}

func TestNativeReadinessBoundsStalledPeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	err := checkReady(ctx, probeReply(func(*http.Request) (*http.Response, error) {
		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
		return nil, errors.New("stalled peer")
	}), false)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("want timeout, got %v", err)
	}
}

func TestNativeCanary(t *testing.T) {
	paths := []string{"/readyz", "/v1/health", "/v1/zoo/health"}
	for _, fail := range []int{-1, 0, 1, 2} {
		calls := 0
		err := checkReady(t.Context(), probeReply(func(req *http.Request) (*http.Response, error) {
			if calls >= len(paths) || req.Method != "GET" || req.URL.String() != target+paths[calls] {
				t.Errorf("unexpected call %s %s", req.Method, req.URL)
			}
			if (req.Header.Get("Accept") == readiness.VerdictMedia) != (calls < 2) {
				t.Error("wrong media request")
			}
			code := 200
			if calls == fail {
				code = 503
			}
			calls++
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {readiness.VerdictMedia}}, Body: io.NopCloser(strings.NewReader(string(readiness.Verdict(true))))}, nil
		}), true)
		if fail < 0 && (err != nil || calls != len(paths)) {
			t.Errorf("healthy: calls=%d err=%v", calls, err)
		}
		if fail >= 0 && (err == nil || calls != fail+1) {
			t.Errorf("failure %d: calls=%d err=%v", fail, calls, err)
		}
	}
}

func TestCanaryRejectsFalseHealthVerdictWithOKStatus(t *testing.T) {
	calls := 0
	err := checkReady(t.Context(), probeReply(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {readiness.VerdictMedia}}, Body: io.NopCloser(strings.NewReader(string(readiness.Verdict(calls != 2))))}, nil
	}), true)
	if err == nil || calls != 2 {
		t.Fatalf("calls %d error %v", calls, err)
	}
}

func TestParseArgs(t *testing.T) {
	if mode, wait, ok := parseArgs(nil); !ok || mode != modeReady || wait != nil {
		t.Fatalf("no args = (%v, %v, %v)", mode, wait, ok)
	}
	if mode, wait, ok := parseArgs([]string{"--canary"}); !ok || mode != modeCanary || wait != nil {
		t.Fatalf("--canary = (%v, %v, %v)", mode, wait, ok)
	}
	if mode, wait, ok := parseArgs([]string{"--drain"}); !ok || mode != modeDrain || wait != nil {
		t.Fatalf("--drain = (%v, %v, %v)", mode, wait, ok)
	}
	if mode, wait, ok := parseArgs([]string{"--drain", "--wait=250ms"}); !ok || mode != modeDrain || wait == nil || *wait != 250*time.Millisecond {
		t.Fatalf("--drain --wait=250ms = (%v, %v, %v)", mode, wait, ok)
	}
	if mode, wait, ok := parseArgs([]string{"--drain", "--wait", "0s"}); !ok || mode != modeDrain || wait == nil || *wait != 0 {
		t.Fatalf("--drain --wait 0s = (%v, %v, %v)", mode, wait, ok)
	}
	for _, bad := range [][]string{{"--bogus"}, {"--canary", "--drain"}, {"--drain", "--wait=-1s"}, {"--drain", "--wait"}} {
		if _, _, ok := parseArgs(bad); ok {
			t.Fatalf("parseArgs(%v) succeeded, want invalid", bad)
		}
	}
}

func TestDrainHost(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "cloud-drain.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	var calls atomic.Int32
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/drain" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":         "draining",
				"drain_delay_ms": 60,
			})
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	start := time.Now()
	if err := drainHost(t.Context(), sock, nil); err != nil {
		t.Fatalf("drainHost default wait: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Fatalf("drainHost returned after %v, want >= 50ms (server drain_delay_ms=60)", elapsed)
	}
	if calls.Load() != 1 {
		t.Fatalf("POST /drain calls = %d, want 1", calls.Load())
	}

	zero := time.Duration(0)
	start = time.Now()
	if err := drainHost(t.Context(), sock, &zero); err != nil {
		t.Fatalf("drainHost --wait=0s: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("drainHost --wait=0s took %v, want immediate return", elapsed)
	}
	if calls.Load() != 2 {
		t.Fatalf("POST /drain calls = %d, want 2", calls.Load())
	}
}
