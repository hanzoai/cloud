package iam

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWrapLocalTransportDispatchesCoResidentIAMInProcess(t *testing.T) {
	var hits atomic.Int32
	RegisterLocalDispatcher(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		if req.URL.Path != "/v1/iam/oauth/token" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":"not_found"}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "X-Hanzo-Transport": {"zap+direct"}},
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"local-zap-token","expires_in":3600,"token_type":"Bearer"}`)),
		}, nil
	})
	t.Cleanup(func() { RegisterLocalDispatcher(nil) })

	for _, base := range []string{"http://cloud:8000", "http://cloud.zt:8000", "http://cloud-http.zt:8000", "http://iam.zt:8000"} {
		tok, err := ClientCredentials(context.Background(), "cid", "csec", base+"/v1/iam/oauth/token", "").Token()
		if err != nil {
			t.Fatalf("ClientCredentials(%s): %v", base, err)
		}
		if tok.AccessToken != "local-zap-token" {
			t.Fatalf("ClientCredentials(%s) token = %q, want local-zap-token", base, tok.AccessToken)
		}
	}
	if got := hits.Load(); got != 4 {
		t.Fatalf("local dispatcher hits = %d, want 4", got)
	}
}

func TestRegisterLocalHostsDispatchesEmbeddedPublicIssuerAndAPIInProcess(t *testing.T) {
	var localHits, networkHits atomic.Int32
	RegisterLocalDispatcher(func(req *http.Request) (*http.Response, error) {
		localHits.Add(1)
		if req.URL.Path == "/v1/iam/oauth/token" && req.Header.Get("X-Test-Redirect") == "1" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {"https://evil.example/token"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})
	RegisterLocalHosts("https://hanzo.ai", "https://hanzo.id", "api.hanzo.ai")
	t.Cleanup(func() {
		RegisterLocalHosts()
		RegisterLocalDispatcher(nil)
	})

	rt := WrapLocalTransport(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		networkHits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"remote":true}`)),
		}, nil
	}))

	for _, target := range []string{
		"https://hanzo.ai/v1/iam/oauth/token",
		"https://hanzo.id/v1/iam/oauth/token",
		"https://api.hanzo.ai/v1/chat/completions",
	} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, strings.NewReader("grant_type=client_credentials"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip(%s): %v", target, err)
		}
		_ = resp.Body.Close()
	}
	if localHits.Load() != 3 || networkHits.Load() != 0 {
		t.Fatalf("hits local=%d network=%d, want local=3 network=0", localHits.Load(), networkHits.Load())
	}

	// Redirects from local token endpoint must be rejected fail-closed.
	redirReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://hanzo.ai/v1/iam/oauth/token", nil)
	redirReq.Header.Set("X-Test-Redirect", "1")
	if resp, err := rt.RoundTrip(redirReq); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected error on redirect from local token endpoint, got nil")
	}

	// Cancelled context must fail immediately without invoking dispatcher.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := localHits.Load()
	creq, _ := http.NewRequestWithContext(cctx, http.MethodPost, "https://hanzo.ai/v1/iam/oauth/token", nil)
	if _, err := rt.RoundTrip(creq); err == nil {
		t.Fatal("expected context canceled error, got nil")
	}
	if localHits.Load() != before {
		t.Fatal("dispatcher was called despite cancelled context")
	}

	// Clearing registered hosts restores fallback to next transport.
	RegisterLocalHosts()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://hanzo.ai/v1/iam/oauth/token", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip after clear: %v", err)
	}
	_ = resp.Body.Close()
	if networkHits.Load() != 1 {
		t.Fatalf("networkHits after clear = %d, want 1", networkHits.Load())
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
