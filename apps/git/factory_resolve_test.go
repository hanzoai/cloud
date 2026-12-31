package git

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
)

func TestFactoryNamespaceSmartHTTPSSHAndVersion(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		svc := mounted.Load()
		if svc == nil {
			t.Fatal("mounted service is nil")
		}
		ctx := context.Background()

		store, err := storeFor(svc, "hanzo")
		if err != nil {
			t.Fatalf("storeFor(hanzo): %v", err)
		}
		objs, err := objectsFor(svc, "hanzo")
		if err != nil {
			t.Fatalf("objectsFor(hanzo): %v", err)
		}
		now := time.Now().Unix()
		for _, tc := range []struct {
			owner, name string
			public      bool
		}{
			{"hanzo-inc", "universe", false},
			{"hanzoai", "ui", true},
		} {
			id := tc.owner + "/" + tc.name
			if err := objs.Create(ctx, id, "main"); err != nil {
				t.Fatalf("objs.Create(%s): %v", id, err)
			}
			if err := store.UpsertFactoryRepo(ctx, Repo{
				ID:            id,
				Org:           "hanzo",
				Project:       tc.owner,
				Name:          tc.name,
				DefaultBranch: "main",
				Public:        tc.public,
				CreatedAt:     now,
				UpdatedAt:     now,
			}); err != nil {
				t.Fatalf("UpsertFactoryRepo(%s): %v", id, err)
			}
		}

		// Objects-only entry without a repos row tests transitional authed access
		// while still refusing anonymous reads.
		if err := objs.Create(ctx, "zenlm/models", "main"); err != nil {
			t.Fatalf("objs.Create(zenlm/models): %v", err)
		}

		reqInfo := func(path, orgHeader string) int {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if orgHeader != "" {
				req.Header.Set("X-Org-Id", orgHeader)
				req.Header.Set("X-User-Id", "usr_alice")
			}
			resp, err := app.Test(req, testCfg)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}

		if got := reqInfo("/v1/git/hanzoai/ui.git/info/refs?service=git-upload-pack", ""); got != http.StatusOK {
			t.Fatalf("anonymous public factory upload-pack = %d, want 200", got)
		}
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-upload-pack", ""); got != http.StatusNotFound {
			t.Fatalf("anonymous private factory upload-pack = %d, want 404", got)
		}
		if got := reqInfo("/v1/git/hanzoai/ui.git/info/refs?service=git-receive-pack", ""); got != http.StatusUnauthorized {
			t.Fatalf("anonymous push advertisement = %d, want 401", got)
		}
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-upload-pack", "hanzo"); got != http.StatusOK {
			t.Fatalf("authed hanzo factory upload-pack = %d, want 200", got)
		}
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-receive-pack", "hanzo"); got != http.StatusOK {
			t.Fatalf("authed hanzo factory receive-pack = %d, want 200", got)
		}
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-upload-pack", "other"); got != http.StatusForbidden {
			t.Fatalf("cross-tenant factory upload-pack = %d, want 403", got)
		}
		if got := reqInfo("/v1/git/zenlm/models.git/info/refs?service=git-upload-pack", ""); got != http.StatusNotFound {
			t.Fatalf("anonymous objects-only factory fallback = %d, want 404", got)
		}
		if got := reqInfo("/v1/git/zenlm/models.git/info/refs?service=git-upload-pack", "hanzo"); got != http.StatusOK {
			t.Fatalf("authed objects-only factory fallback = %d, want 200", got)
		}

		// SSH authorize across Factory namespace owned by caller's IAM org.
		callSSH := func(orgHeader, targetOrg, targetRepo string) (int, SSHAuthorizeResponse) {
			payload, err := EncodeSSHAuthorizeRequest(SSHAuthorizeRequest{
				OpCode: VMOpReceivePack,
				Actor:  "usr_alice",
				KeyID:  "hanzo:hanzo/alice:usr_alice",
				Org:    targetOrg,
				Repo:   targetRepo,
			})
			if err != nil {
				t.Fatalf("EncodeSSHAuthorizeRequest: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/ssh/authorize", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("X-Org-Id", orgHeader)
			req.Header.Set("X-User-Id", "usr_alice")
			req.Header.Set("X-Git-Orgs", orgHeader)
			resp, err := app.Test(req, testCfg)
			if err != nil {
				t.Fatalf("POST /v1/ssh/authorize: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			raw, _ := io.ReadAll(resp.Body)
			decoded, err := DecodeSSHAuthorizeResponse(raw)
			if err != nil {
				t.Fatalf("DecodeSSHAuthorizeResponse: %v", err)
			}
			return resp.StatusCode, decoded
		}

		st, authResp := callSSH("hanzo", "hanzo-inc", "universe.git")
		if st != http.StatusOK || !authResp.Allowed || authResp.RepoKey != "hanzo/hanzo-inc/universe" || authResp.DefaultBranch != "main" {
			t.Fatalf("SSH authorize hanzo-inc/universe = (%d, %+v), want (200, Allowed=true, hanzo/hanzo-inc/universe)", st, authResp)
		}
		st, authResp = callSSH("other", "hanzo-inc", "universe.git")
		if st != http.StatusForbidden || authResp.Allowed {
			t.Fatalf("cross-tenant SSH authorize = (%d, %+v), want (403, Allowed=false)", st, authResp)
		}

		// GET /v1/git/version must respond unauthenticated with a non-empty JSON version.
		verResp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/git/version", nil), testCfg)
		if err != nil {
			t.Fatalf("GET /v1/git/version: %v", err)
		}
		defer func() { _ = verResp.Body.Close() }()
		if verResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/git/version status = %d, want 200", verResp.StatusCode)
		}
		var verBody struct {
			Version string `json:"version"`
		}
		if err := json.NewDecoder(verResp.Body).Decode(&verBody); err != nil || verBody.Version == "" {
			t.Fatalf("GET /v1/git/version body invalid: %+v, err=%v", verBody, err)
		}
	})
}
