package deploy

// webhook.go — POST /v1/cd/webhook/git: sub-second event-driven GitOps push
// webhook that wakes the native CD leader (deploy.reconcile.trigger) on pushes
// to the configured GitOps branch (default: main).
//
// Security (fail-closed, mirroring apps/ci/events.go):
//   - Requires a valid HMAC-SHA256 signature in X-Git-Signature or
//     X-Hub-Signature-256 verified via constant-time hmac.Equal.
//   - Optional replay-window enforcement (±5m) when X-Hanzo-Timestamp or
//     X-Webhook-Timestamp is present.
//   - Fails closed (401 Unauthorized) when the webhook secret is unset/empty or
//     when the signature header is missing/invalid.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

const (
	defaultGitOpsBranch  = "main"
	maxWebhookReplaySkew = 5 * time.Minute
)

var gitWebhookSigHeaders = []string{"X-Git-Signature", "X-Hub-Signature-256"}

type gitPushPayload struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type gitWebhookReply struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	Branch string `json:"branch"`
	Ref    string `json:"ref,omitempty"`
	After  string `json:"after,omitempty"`
	Repo   string `json:"repo,omitempty"`
}

// gitWebhook handles POST /v1/cd/webhook/git from Hanzo Factory / Git.
func gitWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	ctx := c.Context()
	if err := verifyGitWebhookSignature(ctx, s, c); err != nil {
		return err
	}

	var payload gitPushPayload
	if body := c.Body(); len(bytesTrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			return zip.ErrBadRequest("invalid git webhook JSON payload")
		}
	}

	target := targetGitOpsBranch(s)
	if !matchesGitOpsBranch(payload.Ref, target) {
		return c.JSON(http.StatusOK, gitWebhookReply{
			Status: "ignored",
			Reason: "non-target branch",
			Branch: target,
			Ref:    payload.Ref,
			After:  payload.After,
			Repo:   payload.Repository.FullName,
		})
	}

	if s != nil && s.State.engine != nil {
		s.State.engine.nudge(s.Coord)
	}
	if s != nil && s.Log != nil {
		s.Log.Info("cd: git webhook reconcile triggered",
			"repo", payload.Repository.FullName,
			"ref", payload.Ref,
			"after", payload.After,
			"branch", target,
		)
	}
	return c.JSON(http.StatusOK, gitWebhookReply{
		Status: "triggered",
		Branch: target,
		Ref:    payload.Ref,
		After:  payload.After,
		Repo:   payload.Repository.FullName,
	})
}

func verifyGitWebhookSignature(ctx context.Context, s *cloud.Service[state], c *zip.Ctx) error {
	if tsRaw := strings.TrimSpace(firstWebhookHeader(c, "X-Hanzo-Timestamp", "X-Webhook-Timestamp")); tsRaw != "" {
		ts, err := strconv.ParseInt(tsRaw, 10, 64)
		if err != nil {
			return zip.Errorf(http.StatusUnauthorized, "invalid webhook timestamp")
		}
		delta := time.Now().UTC().Sub(time.Unix(ts, 0).UTC())
		if delta < -maxWebhookReplaySkew || delta > maxWebhookReplaySkew {
			return zip.Errorf(http.StatusUnauthorized, "webhook timestamp outside replay window")
		}
	}

	secret, err := readCDWebhookSecret(ctx, s)
	if err != nil || strings.TrimSpace(secret) == "" {
		return zip.Errorf(http.StatusUnauthorized, "cd webhook secret unavailable or unset")
	}

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(c.Body())
	want := mac.Sum(nil)

	for _, hdr := range gitWebhookSigHeaders {
		raw := strings.TrimSpace(c.Header(hdr))
		if raw == "" {
			continue
		}
		raw = strings.TrimPrefix(raw, "sha256=")
		got, err := hex.DecodeString(raw)
		if err == nil && hmac.Equal(want, got) {
			return nil
		}
	}
	return zip.Errorf(http.StatusUnauthorized, "invalid webhook HMAC signature")
}

func readCDWebhookSecret(ctx context.Context, s *cloud.Service[state]) (string, error) {
	if s != nil && s.State.webhookSecret != nil {
		return s.State.webhookSecret(ctx)
	}
	if envSec := strings.TrimSpace(os.Getenv("CD_WEBHOOK_SECRET")); envSec != "" {
		return envSec, nil
	}
	if envSec := strings.TrimSpace(os.Getenv("CI_WEBHOOK_SECRET")); envSec != "" {
		return envSec, nil
	}
	var kms factory.Secrets
	if s != nil {
		kms = s.State.kms
	}
	if kms == nil {
		kms = cloud.KMSPeer{}
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b, err := kms.GetSecret(rctx, factory.WebhookRef)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", factory.WebhookRef, err)
	}
	sec := strings.TrimSpace(string(b))
	if sec == "" {
		return "", fmt.Errorf("%s is empty", factory.WebhookRef)
	}
	return sec, nil
}

func targetGitOpsBranch(s *cloud.Service[state]) string {
	if s != nil && strings.TrimSpace(s.State.gitopsBranch) != "" {
		return strings.TrimSpace(s.State.gitopsBranch)
	}
	if envBranch := strings.TrimSpace(os.Getenv("CD_GITOPS_BRANCH")); envBranch != "" {
		return envBranch
	}
	return defaultGitOpsBranch
}

func matchesGitOpsBranch(ref, branch string) bool {
	ref = strings.TrimSpace(ref)
	branch = strings.TrimSpace(branch)
	if ref == "" || branch == "" {
		return false
	}
	return ref == "refs/heads/"+branch || ref == branch
}

func firstWebhookHeader(c *zip.Ctx, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(c.Header(n)); v != "" {
			return v
		}
	}
	return ""
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
