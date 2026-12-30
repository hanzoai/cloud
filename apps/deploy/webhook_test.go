package deploy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func signWebhookBody(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func drainedWake(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestGitWebhookHMACBranchAndWake(t *testing.T) {
	const secret = "test-cd-gitops-hmac-secret"

	t.Run("valid HMAC on main triggers reconcile wake immediately", func(t *testing.T) {
		s := fakeService()
		s.State.webhookSecret = func(context.Context) (string, error) { return secret, nil }
		body := `{"ref":"refs/heads/main","after":"620fb4936bf254d7ce98b26663f5c840d3311acd","repository":{"full_name":"hanzo-inc/universe"}}`
		code, raw := call(t, s, http.MethodPost, "/v1/cd/webhook/git", body, map[string]string{
			"X-Hub-Signature-256": signWebhookBody(secret, body),
			"X-Hanzo-Timestamp":   strconv.FormatInt(time.Now().Unix(), 10),
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /v1/cd/webhook/git = %d %s, want 200", code, raw)
		}
		var rep gitWebhookReply
		if err := json.Unmarshal([]byte(raw), &rep); err != nil {
			t.Fatalf("decode reply: %v (%s)", err, raw)
		}
		if rep.Status != "triggered" || rep.Branch != "main" || rep.Repo != "hanzo-inc/universe" {
			t.Fatalf("reply = %+v, want triggered on main", rep)
		}
		if !drainedWake(s.State.engine.wake) {
			t.Fatal("expected engine.wake to be signaled on target branch push")
		}
	})

	t.Run("valid X-Git-Signature without sha256 prefix also works", func(t *testing.T) {
		s := fakeService()
		s.State.webhookSecret = func(context.Context) (string, error) { return secret, nil }
		body := `{"ref":"refs/heads/main","after":"abcdef123456","repository":{"full_name":"hanzo-inc/universe"}}`
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(body))
		sig := hex.EncodeToString(mac.Sum(nil))

		code, raw := call(t, s, http.MethodPost, "/v1/cd/webhook/git", body, map[string]string{
			"X-Git-Signature": sig,
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /v1/cd/webhook/git = %d %s, want 200", code, raw)
		}
		if !drainedWake(s.State.engine.wake) {
			t.Fatal("expected engine.wake signal")
		}
	})

	t.Run("non-target branch returns 200 ignored and does not wake engine", func(t *testing.T) {
		s := fakeService()
		s.State.webhookSecret = func(context.Context) (string, error) { return secret, nil }
		body := `{"ref":"refs/heads/feat/experiment","after":"deadbeef","repository":{"full_name":"hanzo-inc/universe"}}`
		code, raw := call(t, s, http.MethodPost, "/v1/cd/webhook/git", body, map[string]string{
			"X-Hub-Signature-256": signWebhookBody(secret, body),
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /v1/cd/webhook/git = %d %s, want 200", code, raw)
		}
		var rep gitWebhookReply
		if err := json.Unmarshal([]byte(raw), &rep); err != nil {
			t.Fatalf("decode reply: %v", err)
		}
		if rep.Status != "ignored" || rep.Reason != "non-target branch" {
			t.Fatalf("reply = %+v, want ignored non-target branch", rep)
		}
		if drainedWake(s.State.engine.wake) {
			t.Fatal("non-target branch must not wake reconcile engine")
		}
	})

	t.Run("invalid HMAC fails closed 401 and does not wake engine", func(t *testing.T) {
		s := fakeService()
		s.State.webhookSecret = func(context.Context) (string, error) { return secret, nil }
		body := `{"ref":"refs/heads/main","after":"620fb4936b"}`
		code, raw := call(t, s, http.MethodPost, "/v1/cd/webhook/git", body, map[string]string{
			"X-Hub-Signature-256": signWebhookBody("wrong-secret", body),
		}, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("invalid HMAC = %d %s, want 401", code, raw)
		}
		if drainedWake(s.State.engine.wake) {
			t.Fatal("invalid HMAC must not wake engine")
		}
	})

	t.Run("missing signature header fails closed 401", func(t *testing.T) {
		s := fakeService()
		s.State.webhookSecret = func(context.Context) (string, error) { return secret, nil }
		body := `{"ref":"refs/heads/main"}`
		code, _ := call(t, s, http.MethodPost, "/v1/cd/webhook/git", body, nil, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("missing signature = %d, want 401", code)
		}
	})

	t.Run("unset or unavailable secret fails closed 401", func(t *testing.T) {
		s := fakeService()
		s.State.webhookSecret = func(context.Context) (string, error) { return "", errors.New("kms unreachable") }
		body := `{"ref":"refs/heads/main"}`
		code, _ := call(t, s, http.MethodPost, "/v1/cd/webhook/git", body, map[string]string{
			"X-Hub-Signature-256": signWebhookBody(secret, body),
		}, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("unavailable secret = %d, want 401", code)
		}
		if drainedWake(s.State.engine.wake) {
			t.Fatal("unavailable secret must not wake engine")
		}
	})

	t.Run("expired webhook timestamp rejected 401", func(t *testing.T) {
		s := fakeService()
		s.State.webhookSecret = func(context.Context) (string, error) { return secret, nil }
		body := `{"ref":"refs/heads/main"}`
		staleTS := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
		code, _ := call(t, s, http.MethodPost, "/v1/cd/webhook/git", body, map[string]string{
			"X-Hub-Signature-256": signWebhookBody(secret, body),
			"X-Hanzo-Timestamp":   staleTS,
		}, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("stale timestamp = %d, want 401", code)
		}
	})
}
