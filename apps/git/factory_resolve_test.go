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

func TestIAMOrgSmartHTTPSSHAndVersion(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		svc := mounted.Load()
		if svc == nil {
			t.Fatal("mounted service is nil")
		}
		ctx := context.Background()

		now := time.Now().Unix()
		for _, tc := range []struct {
			org, name string
			public    bool
		}{
			{"hanzo-inc", "universe", false},
			{"hanzoai", "ui", true},
		} {
			store, err := storeFor(svc, tc.org)
			if err != nil {
				t.Fatalf("storeFor(%s): %v", tc.org, err)
			}
			objs, err := objectsFor(svc, tc.org)
			if err != nil {
				t.Fatalf("objectsFor(%s): %v", tc.org, err)
			}
			id := tc.org + "/" + tc.name
			if err := objs.Create(ctx, id, "main"); err != nil {
				t.Fatalf("objs.Create(%s): %v", id, err)
			}
			if err := store.UpsertFactoryRepo(ctx, Repo{
				ID:            id,
				Org:           tc.org,
				Project:       "",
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
		// within the caller's IAM org while refusing anonymous reads.
		zenObjs, err := objectsFor(svc, "zenlm")
		if err != nil {
			t.Fatalf("objectsFor(zenlm): %v", err)
		}
		if err := zenObjs.Create(ctx, "zenlm/models", "main"); err != nil {
			t.Fatalf("objs.Create(zenlm/models): %v", err)
		}

		reqInfo := func(path, orgHeader, orgsHeader string) int {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if orgHeader != "" {
				req.Header.Set("X-Org-Id", orgHeader)
				req.Header.Set("X-User-Id", "usr_alice")
			}
			if orgsHeader != "" {
				req.Header.Set("X-User-Orgs", orgsHeader)
			}
			resp, err := app.Test(req, testCfg)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}

		if got := reqInfo("/v1/git/hanzoai/ui.git/info/refs?service=git-upload-pack", "", ""); got != http.StatusOK {
			t.Fatalf("anonymous public upload-pack = %d, want 200", got)
		}
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-upload-pack", "", ""); got != http.StatusNotFound {
			t.Fatalf("anonymous private upload-pack = %d, want 404", got)
		}
		if got := reqInfo("/v1/git/hanzoai/ui.git/info/refs?service=git-receive-pack", "", ""); got != http.StatusUnauthorized {
			t.Fatalf("anonymous push advertisement = %d, want 401", got)
		}
		// Multi-org IAM membership grants access; primary org alone without IAM membership is refused.
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-upload-pack", "hanzo", ""); got != http.StatusForbidden {
			t.Fatalf("unlisted IAM org upload-pack = %d, want 403", got)
		}
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-upload-pack", "hanzo", "hanzo,hanzo-inc,zenlm"); got != http.StatusOK {
			t.Fatalf("IAM member upload-pack = %d, want 200", got)
		}
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-receive-pack", "hanzo", "hanzo,hanzo-inc"); got != http.StatusOK {
			t.Fatalf("IAM member receive-pack = %d, want 200", got)
		}
		if got := reqInfo("/v1/git/hanzo-inc/universe.git/info/refs?service=git-upload-pack", "other", "other"); got != http.StatusForbidden {
			t.Fatalf("cross-tenant upload-pack = %d, want 403", got)
		}
		if got := reqInfo("/v1/git/zenlm/models.git/info/refs?service=git-upload-pack", "", ""); got != http.StatusNotFound {
			t.Fatalf("anonymous objects-only fallback = %d, want 404", got)
		}
		if got := reqInfo("/v1/git/zenlm/models.git/info/refs?service=git-upload-pack", "hanzo", "hanzo,zenlm"); got != http.StatusOK {
			t.Fatalf("IAM member objects-only fallback = %d, want 200", got)
		}

		// SSH authorize strictly against Hanzo IAM org membership + SSH cert orgs.
		callSSH := func(orgHeader, userOrgs, certOrgs, targetOrg, targetRepo string) (int, SSHAuthorizeResponse) {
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
			if userOrgs != "" {
				req.Header.Set("X-User-Orgs", userOrgs)
			}
			if certOrgs != "" {
				req.Header.Set("X-Git-Orgs", certOrgs)
			}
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

		st, authResp := callSSH("hanzo", "hanzo,hanzo-inc", "hanzo,hanzo-inc", "hanzo-inc", "universe.git")
		if st != http.StatusOK || !authResp.Allowed || authResp.RepoKey != "hanzo-inc/universe" || authResp.DefaultBranch != "main" {
			t.Fatalf("SSH authorize hanzo-inc/universe = (%d, %+v), want (200, Allowed=true, hanzo-inc/universe)", st, authResp)
		}
		st, authResp = callSSH("other", "other", "other", "hanzo-inc", "universe.git")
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
