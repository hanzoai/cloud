package coding

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"hanzo.ai/cloud/sdk"
)

// iamThatDrops stands in for IAM: it drops the connection, without an answer, on
// the first `drops` delegation asks and answers status on the rest (0 is a token).
func iamThatDrops(t *testing.T, drops int32, status int) *atomic.Int32 {
	t.Helper()
	var asks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("grant_type") == "client_credentials" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "machine", "token_type": "Bearer", "expires_in": 3600})
			return
		}
		if n := asks.Add(1); n <= drops {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "access_denied", "error_description": "a reserved-org identity is never delegated"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": jwtWith("ai:inference", "after-a-drop"), "token_type": "Bearer", "expires_in": 600, "scope": "ai:inference",
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("IAM_URL", srv.URL)
	t.Setenv("IAM_CLIENT_ID", "hanzo-cloud")
	t.Setenv("IAM_CLIENT_SECRET", "cloud-secret")
	prev := delegateWaits
	delegateWaits = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { delegateWaits = prev })
	return &asks
}

func aDelegation() cloud.Delegation {
	return cloud.Delegation{Subject: "hanzo/alice", Org: "acme", Until: time.Now().Add(10 * time.Minute), Run: "r-1"}
}

var machine = oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "machine"})

// hanzo-inc/cloud#1202: an ask whose answer never came (IAM restarting) failed the
// run at once. It is asked again, and the run gets its person's token.
func TestADelegationIAMNeverAnsweredIsAskedAgain(t *testing.T) {
	asks := iamThatDrops(t, 2, 0)
	got, err := delegateForLoan(context.Background(), machine, aDelegation())
	if err != nil {
		t.Fatalf("delegate after two dropped answers: %v", err)
	}
	if got.Token == "" || asks.Load() != 3 {
		t.Fatalf("token %q after %d asks, want a token after 3", got.Token, asks.Load())
	}
}

// The retries are bounded: an IAM that never answers fails the run, after three asks.
func TestADelegationIAMNeverAnswersFailsAfterThreeAsks(t *testing.T) {
	asks := iamThatDrops(t, 100, 0)
	if _, err := delegateForLoan(context.Background(), machine, aDelegation()); err == nil {
		t.Fatal("delegate with IAM never answering: want an error")
	}
	if n := asks.Load(); n != 3 {
		t.Fatalf("asks = %d, want 3", n)
	}
}

// IAM's own refusal is final: it is never asked again.
func TestADelegationIAMRefusedIsNotAskedAgain(t *testing.T) {
	asks := iamThatDrops(t, 0, http.StatusForbidden)
	if _, err := delegateForLoan(context.Background(), machine, aDelegation()); err == nil {
		t.Fatal("delegate refused: want an error")
	}
	if n := asks.Load(); n != 1 {
		t.Fatalf("asks = %d, want 1", n)
	}
}
