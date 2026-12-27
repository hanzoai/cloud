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
