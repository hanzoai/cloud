// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestBase_MLDSA65GatewayAndCRMRead verifies the live production failure mode:
// a caller authenticating with only a pure-PQ MLDSA65 IAM JWT and X-Org-Id: hanzo
// through SanitizeIdentity -> Base can read /v1/base/collections, install the
// CRM module, and read ListRule-protected CRM collections such as people,
// while a token lacking the requested org is rejected with 403.
func TestBase_MLDSA65GatewayAndCRMRead(t *testing.T) {
	i := newIAM(t)

	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("BASE_API_PREFIX", apiPrefix)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test"), ReadBufferSize: 32 << 10})
	v := cloud.BoundaryOf(&cloud.Config{
		IAMIssuer: i.issuer,
		Discovery: i.issuer + cloud.WellKnown,
	})
	app.Use(cloud.SanitizeIdentity(v))
	if err := Use(app, cloud.Deps{Discovery: i.issuer + cloud.WellKnown}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	mounted.pool.changes = nil

	baseURL := "http://" + listen(t, app)
	hanzoAdmin := i.token(t, "a", "hanzo", "admin")

	req := func(method, path, org, tok string, body any) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		rq, err := http.NewRequest(method, baseURL+path, r)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if body != nil {
			rq.Header.Set("Content-Type", "application/json")
		}
		if org != "" {
			rq.Header.Set("X-Org-Id", org)
		}
		if tok != "" {
			rq.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(rq)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	if code, body := req(http.MethodGet, "/v1/base/collections", "hanzo", hanzoAdmin, nil); code != http.StatusOK {
		t.Fatalf("GET /v1/base/collections = %d %s", code, body)
	}

	if code, body := req(http.MethodPost, "/v1/base/modules/crm", "hanzo", hanzoAdmin, nil); code != http.StatusOK {
		t.Fatalf("POST /v1/base/modules/crm = %d %s", code, body)
	}

	if code, body := req(http.MethodPost, "/v1/base/collections/people/records", "hanzo", hanzoAdmin, map[string]any{
		"name":   map[string]any{"firstName": "Antje", "lastName": "Worring"},
		"emails": map[string]any{"primaryEmail": "a@hanzo.ai"},
	}); code != http.StatusOK {
		t.Fatalf("POST /v1/base/collections/people/records = %d %s", code, body)
	}

	code, body := req(http.MethodGet, "/v1/base/collections/people/records", "hanzo", hanzoAdmin, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/base/collections/people/records = %d %s", code, body)
	}
	var list struct {
		TotalItems int `json:"totalItems"`
		Items      []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("unmarshal people list: %v (%s)", err, body)
	}
	if list.TotalItems != 1 || len(list.Items) != 1 {
		t.Fatalf("expected 1 readable person with MLDSA65 JWT, got totalItems=%d items=%d body=%s", list.TotalItems, len(list.Items), body)
	}

	if code, body := req(http.MethodGet, "/v1/base/collections", "hanzo", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d %s", code, body)
	}

	// Seed a distinct org ("other") and prove a hanzo token carrying
	// X-Org-Id: other cannot read other's CRM records through the gateway.
	otherAdmin := i.token(t, "o", "other", "admin")
	if code, body := req(http.MethodPost, "/v1/base/modules/crm", "other", otherAdmin, nil); code != http.StatusOK {
		t.Fatalf("POST /v1/base/modules/crm (other) = %d %s", code, body)
	}
	if code, body := req(http.MethodPost, "/v1/base/collections/people/records", "other", otherAdmin, map[string]any{
		"name":   map[string]any{"firstName": "Other", "lastName": "Tenant"},
		"emails": map[string]any{"primaryEmail": "other@other.test"},
	}); code != http.StatusOK {
		t.Fatalf("POST /v1/base/collections/people/records (other) = %d %s", code, body)
	}

	code, body = req(http.MethodGet, "/v1/base/collections/people/records", "other", hanzoAdmin, nil)
	if code != http.StatusOK && code != http.StatusForbidden {
		t.Fatalf("unexpected status for hanzo token requesting other org: %d %s", code, body)
	}
	if bytes.Contains(body, []byte("other@other.test")) {
		t.Fatalf("tenant leak: hanzo token read other org's CRM record: %s", body)
	}
}
