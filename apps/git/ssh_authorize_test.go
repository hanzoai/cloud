package git

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
)

func TestSSHAuthorizeCodecRoundTrip(t *testing.T) {
	req := SSHAuthorizeRequest{
		OpCode:  VMOpReceivePack,
		Actor:   "usr_alice",
		KeyID:   "hanzo:acme/alice:usr_alice",
		Org:     "acme",
		Project: "web",
		Repo:    "site",
	}
	raw, err := EncodeSSHAuthorizeRequest(req)
	if err != nil {
		t.Fatalf("EncodeSSHAuthorizeRequest: %v", err)
	}
	got, err := DecodeSSHAuthorizeRequest(raw)
	if err != nil {
		t.Fatalf("DecodeSSHAuthorizeRequest: %v", err)
	}
	if got != req {
		t.Fatalf("decoded request = %+v, want %+v", got, req)
	}

	resp := SSHAuthorizeResponse{
		Allowed:       true,
		RepoKey:       "acme/web/site",
		DefaultBranch: "main",
		S3Endpoint:    "zap+pq://s3.zt:9005",
		RefsBlob:      []byte("0000"),
		PackManifest:  []byte{1, 2, 3},
	}
	rraw, err := EncodeSSHAuthorizeResponse(resp)
	if err != nil {
		t.Fatalf("EncodeSSHAuthorizeResponse: %v", err)
	}
	rgot, err := DecodeSSHAuthorizeResponse(rraw)
	if err != nil {
		t.Fatalf("DecodeSSHAuthorizeResponse: %v", err)
	}
	if !rgot.Allowed || rgot.RepoKey != resp.RepoKey || rgot.DefaultBranch != resp.DefaultBranch ||
		rgot.S3Endpoint != resp.S3Endpoint || !bytes.Equal(rgot.RefsBlob, resp.RefsBlob) ||
		!bytes.Equal(rgot.PackManifest, resp.PackManifest) {
		t.Fatalf("decoded response = %+v, want %+v", rgot, resp)
	}

	// Unsupported op code and truncated frames must fail closed.
	if _, err := EncodeSSHAuthorizeRequest(SSHAuthorizeRequest{OpCode: VMOpRepack}); err == nil {
		t.Fatal("expected error for unsupported op_code VMOpRepack")
	}
	if _, err := DecodeSSHAuthorizeRequest([]byte{VMOpUploadPack}); err == nil {
		t.Fatal("expected error for truncated authorize request")
	}
	if _, err := DecodeSSHAuthorizeResponse([]byte{1}); err == nil {
		t.Fatal("expected error for truncated authorize response")
	}
}

func TestSSHAuthorizeEndpointEnforcesTenantAndRepo(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)

		// Create acme/widgets repo.
		code, body := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "widgets"})
		if code != http.StatusCreated {
			t.Fatalf("create repo = %d (%s), want 201", code, body)
		}

		callAuth := func(req SSHAuthorizeRequest, hdrOrg, hdrUser, hdrOrgs string) (int, SSHAuthorizeResponse) {
			payload, err := EncodeSSHAuthorizeRequest(req)
			if err != nil {
				t.Fatalf("encode auth req: %v", err)
			}
			httpReq := httptest.NewRequest(http.MethodPost, "/v1/ssh/authorize", bytes.NewReader(payload))
			httpReq.Header.Set("Content-Type", "application/octet-stream")
			if hdrOrg != "" {
				httpReq.Header.Set("X-Org-Id", hdrOrg)
			}
			if hdrUser != "" {
				httpReq.Header.Set("X-User-Id", hdrUser)
			}
			if hdrOrgs != "" {
				httpReq.Header.Set("X-Git-Orgs", hdrOrgs)
			}
			res, err := app.Test(httpReq, testCfg)
			if err != nil {
				t.Fatalf("app.Test: %v", err)
			}
			defer func() { _ = res.Body.Close() }()
			raw, _ := io.ReadAll(res.Body)
			decoded, err := DecodeSSHAuthorizeResponse(raw)
			if err != nil {
				t.Fatalf("decode response (status=%d, raw=%q): %v", res.StatusCode, raw, err)
			}
			return res.StatusCode, decoded
		}

		// 1. Authorized upload-pack for acme/widgets succeeds.
		st, resp := callAuth(SSHAuthorizeRequest{
			OpCode: VMOpUploadPack,
			Actor:  "usr_alice",
			KeyID:  "hanzo:acme/alice:usr_alice",
			Org:    "acme",
			Repo:   "widgets.git",
		}, "acme", "usr_alice", "acme,hanzo")
		if st != http.StatusOK || !resp.Allowed || resp.RepoKey != "acme/_/widgets" || resp.DefaultBranch != "main" {
			t.Fatalf("authorized call = (%d, %+v), want (200, Allowed=true, acme/_/widgets)", st, resp)
		}

		// 2. Cross-tenant org mismatch fails closed with 403.
		st, resp = callAuth(SSHAuthorizeRequest{
			OpCode: VMOpUploadPack,
			Actor:  "usr_alice",
			KeyID:  "hanzo:acme/alice:usr_alice",
			Org:    "acme",
			Repo:   "widgets",
		}, "other", "usr_alice", "other")
		if st != http.StatusForbidden || resp.Allowed {
			t.Fatalf("cross-tenant call = (%d, %+v), want (403, Allowed=false)", st, resp)
		}

		// 3. Unknown repository fails closed with 404.
		st, resp = callAuth(SSHAuthorizeRequest{
			OpCode: VMOpReceivePack,
			Actor:  "usr_alice",
			KeyID:  "hanzo:acme/alice:usr_alice",
			Org:    "acme",
			Repo:   "missing",
		}, "acme", "usr_alice", "acme")
		if st != http.StatusNotFound || resp.Allowed {
			t.Fatalf("missing repo call = (%d, %+v), want (404, Allowed=false)", st, resp)
		}

		// 4. Unauthenticated request (no identity headers) fails closed with 403.
		st, resp = callAuth(SSHAuthorizeRequest{
			OpCode: VMOpUploadPack,
			Actor:  "usr_alice",
			KeyID:  "hanzo:acme/alice:usr_alice",
			Org:    "acme",
			Repo:   "widgets",
		}, "", "", "")
		if st != http.StatusForbidden || resp.Allowed {
			t.Fatalf("unauthenticated call = (%d, %+v), want (403, Allowed=false)", st, resp)
		}

		// 5. Forged X-Org-Id without X-User-Id fails closed with 403.
		st, resp = callAuth(SSHAuthorizeRequest{
			OpCode: VMOpUploadPack,
			Actor:  "usr_alice",
			KeyID:  "hanzo:acme/alice:usr_alice",
			Org:    "acme",
			Repo:   "widgets",
		}, "acme", "", "acme")
		if st != http.StatusForbidden || resp.Allowed {
			t.Fatalf("org-only unauthenticated call = (%d, %+v), want (403, Allowed=false)", st, resp)
		}

		// 6. Actor mismatch (X-User-Id != req.Actor) fails closed with 403.
		st, resp = callAuth(SSHAuthorizeRequest{
			OpCode: VMOpUploadPack,
			Actor:  "usr_alice",
			KeyID:  "hanzo:acme/alice:usr_alice",
			Org:    "acme",
			Repo:   "widgets",
		}, "acme", "usr_bob", "acme")
		if st != http.StatusForbidden || resp.Allowed {
			t.Fatalf("actor mismatch call = (%d, %+v), want (403, Allowed=false)", st, resp)
		}

		// 7. Certificate org-claims mismatch (X-Git-Orgs excludes target org) fails closed with 403.
		st, resp = callAuth(SSHAuthorizeRequest{
			OpCode: VMOpUploadPack,
			Actor:  "usr_alice",
			KeyID:  "hanzo:acme/alice:usr_alice",
			Org:    "acme",
			Repo:   "widgets",
		}, "acme", "usr_alice", "other")
		if st != http.StatusForbidden || resp.Allowed {
			t.Fatalf("cert org claims mismatch call = (%d, %+v), want (403, Allowed=false)", st, resp)
		}
	})
}
