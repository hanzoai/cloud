package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

func forgeEventPost(t *testing.T, app *zip.App, secret, event string, body map[string]any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rq := httptest.NewRequest(http.MethodPost, factoryWebhookPath, bytes.NewReader(raw))
	rq.Header.Set("Content-Type", "application/json")
	if event != "" {
		rq.Header.Set("X-Git-Event", event)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	rq.Header.Set("X-Git-Signature", hex.EncodeToString(mac.Sum(nil)))
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("forge %s: %v", event, err)
	}
	return resp
}

// TestForgeWebhooksEmitTridirectionalCollabAndCISync proves that Factory
// issues, pull_request, issue_comment, pull_request_comment, workflow_job, and
// status webhooks immediately emit cloud.Sync events so GitHub and GitLab stay
// synced without polling.
func TestForgeWebhooksEmitTridirectionalCollabAndCISync(t *testing.T) {
	app := forgeApp(t, "s3cret")
	engine := useSyncEngine(t)

	wantOrg, err := factory.AccountOrg("hanzoai")
	if err != nil {
		t.Fatal(err)
	}
	repo := map[string]any{
		"name":     "widgets",
		"html_url": "https://factory.hanzo.ai/hanzoai/widgets",
		"owner":    map[string]any{"login": "hanzoai"},
	}

	deliver := func(event string, body map[string]any) {
		t.Helper()
		resp := forgeEventPost(t, app, "s3cret", event, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("forge %s: status = %d, want 200", event, resp.StatusCode)
		}
	}

	deliver("issues", map[string]any{
		"action": "opened", "repository": repo,
		"sender": map[string]any{"login": "alice"},
		"issue":  map[string]any{"number": 4, "title": "Bug", "state": "open"},
	})
	deliver("pull_request", map[string]any{
		"action": "opened", "number": 7, "repository": repo,
		"sender": map[string]any{"login": "alice"},
		"pull_request": map[string]any{
			"number": 7, "title": "Fix", "state": "open",
			"head": map[string]any{"ref": "fix/1", "sha": "prsha111"},
			"base": map[string]any{"ref": "main"},
		},
	})
	deliver("issue_comment", map[string]any{
		"action": "created", "repository": repo,
		"sender":  map[string]any{"login": "bob"},
		"issue":   map[string]any{"number": 4, "title": "Bug", "state": "open"},
		"comment": map[string]any{"id": 101, "body": "LGTM"},
	})
	deliver("pull_request_comment", map[string]any{
		"action": "created", "repository": repo,
		"sender":       map[string]any{"login": "bob"},
		"pull_request": map[string]any{"number": 7, "title": "Fix", "state": "open"},
		"comment":      map[string]any{"id": 102, "body": "Nice diff"},
	})
	deliver("workflow_job", map[string]any{
		"action": "completed", "repository": repo,
		"workflow_job": map[string]any{"id": 55, "run_id": 12, "name": "test", "head_sha": "jobsha222"},
	})
	deliver("status", map[string]any{
		"sha": "statsha333", "state": "success", "context": "hanzo/ci",
		"repository": repo, "sender": map[string]any{"login": "ci"},
	})

	syncWG.Wait()

	engine.mu.Lock()
	got := append([]cloud.SyncEvent(nil), engine.events...)
	engine.mu.Unlock()

	// 4 collab (issues, PR, issue_comment, PR comment) + 2 ci/collab (workflow_job) + 2 ci/collab (status) = 8.
	if len(got) != 8 {
		t.Fatalf("forge emitted %d sync events, want 8: %+v", len(got), got)
	}
	has := func(kind, sha string) bool {
		for _, e := range got {
			if e.Org == wantOrg && e.Provider == "factory" && e.Locator == "https://factory.hanzo.ai/hanzoai/widgets" && e.Repo == "widgets" && e.Kind == kind && e.After == sha {
				return true
			}
		}
		return false
	}
	if !has("collab", "prsha111") || !has("ci", "jobsha222") || !has("collab", "jobsha222") || !has("ci", "statsha333") || !has("collab", "statsha333") {
		t.Fatalf("missing expected forge sync events: %+v", got)
	}
}

func githubEventPost(t *testing.T, app *zip.App, secret, event string, body map[string]any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rq := httptest.NewRequest(http.MethodPost, "/v1/provider/github/webhook", bytes.NewReader(raw))
	rq.Header.Set("Content-Type", "application/json")
	rq.Header.Set("X-GitHub-Event", event)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	rq.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("github %s: %v", event, err)
	}
	return resp
}

// TestGitHubWebhooksEmitTridirectionalCollabAndCISync proves that GitHub
// pull_request, issue_comment (PR), pull_request_review_comment, status,
// check_run, and workflow_job webhooks immediately emit cloud.Sync events so
// Factory and GitLab stay synced without polling.
func TestGitHubWebhooksEmitTridirectionalCollabAndCISync(t *testing.T) {
	t.Setenv(githubWebhookSecretEnv, "gh-tridir-secret")
	app := newApp(t, newKMS(t))

	if err := mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "github", ExternalID: "9001",
	}); err != nil {
		t.Fatalf("upsert github conn: %v", err)
	}
	engine := useSyncEngine(t)

	inst := map[string]any{"id": 9001}
	repo := map[string]any{"name": "widgets", "full_name": "acme-gh/widgets"}
	deliver := func(event string, body map[string]any) {
		t.Helper()
		resp := githubEventPost(t, app, "gh-tridir-secret", event, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("github %s: status = %d, want 200", event, resp.StatusCode)
		}
	}

	// 1. PR opened -> collab sync with PR head SHA.
	deliver("pull_request", map[string]any{
		"action": "edited", "installation": inst, "repository": repo,
		"sender": map[string]any{"login": "alice"},
		"pull_request": map[string]any{
			"number": 5, "title": "PR", "state": "open",
			"head": map[string]any{"ref": "feat", "sha": "ghprsha1"},
			"base": map[string]any{"ref": "main"},
		},
	})
	// 2. PR conversation comment (issue_comment with pull_request) -> collab sync.
	deliver("issue_comment", map[string]any{
		"action": "created", "installation": inst, "repository": repo,
		"sender":  map[string]any{"login": "bob"},
		"issue":   map[string]any{"number": 5, "title": "PR", "state": "open", "pull_request": map[string]any{"url": "https://api.github.com/repos/acme-gh/widgets/pulls/5"}},
		"comment": map[string]any{"id": 301, "body": "Looks good"},
	})
	// 3. Inline PR review comment -> collab sync.
	deliver("pull_request_review_comment", map[string]any{
		"action": "edited", "installation": inst, "repository": repo,
		"sender":       map[string]any{"login": "carol"},
		"pull_request": map[string]any{"number": 5, "title": "PR", "head": map[string]any{"ref": "feat", "sha": "ghprsha1"}},
		"comment":      map[string]any{"id": 401, "body": "Nit", "path": "main.go", "line": 12, "user": map[string]any{"login": "carol"}},
	})
	// 4. Commit status -> ci + collab sync.
	deliver("status", map[string]any{
		"sha": "ghstatsha2", "state": "success", "context": "ci/unit",
		"installation": inst, "repository": repo, "sender": map[string]any{"login": "ci"},
	})
	// 5. Check run -> ci + collab sync.
	deliver("check_run", map[string]any{
		"action": "completed", "installation": inst, "repository": repo,
		"check_run": map[string]any{"name": "lint", "head_sha": "ghchksha3", "status": "completed", "conclusion": "success"},
	})
	// 6. Workflow job completed -> ci + collab sync.
	deliver("workflow_job", map[string]any{
		"action": "completed", "installation": inst, "repository": repo,
		"workflow_job": map[string]any{"id": 88, "head_sha": "ghjobsha4", "labels": []string{"ubuntu-latest"}},
	})

	syncWG.Wait()

	engine.mu.Lock()
	got := append([]cloud.SyncEvent(nil), engine.events...)
	engine.mu.Unlock()

	// 3 collab (PR, PR comment, review comment) + 6 ci/collab (status, check_run, workflow_job) = 9.
	if len(got) != 9 {
		t.Fatalf("github emitted %d sync events, want 9: %+v", len(got), got)
	}
	has := func(kind, sha string) bool {
		for _, e := range got {
			if e.Org == "acme" && e.Provider == "github" && e.Locator == "https://github.com/acme-gh/widgets" && e.Repo == "widgets" && e.Kind == kind && e.After == sha {
				return true
			}
		}
		return false
	}
	if !has("collab", "ghprsha1") ||
		!has("ci", "ghstatsha2") || !has("collab", "ghstatsha2") ||
		!has("ci", "ghchksha3") || !has("collab", "ghchksha3") ||
		!has("ci", "ghjobsha4") || !has("collab", "ghjobsha4") {
		t.Fatalf("missing expected github sync events: %+v", got)
	}
}
