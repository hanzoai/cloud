package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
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
