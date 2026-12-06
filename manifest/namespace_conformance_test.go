// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package manifest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zap-proto.io/zip"
)

// TestCanonicalServiceRouteNamespace is the deterministic CI conformance gate
// for the /v1/<svc> namespace contract.
//
// It walks:
//  1. Every route registered on the live HTTP router built from manifest.Apps
//     plus host operational/discovery routes.
//  2. Every route declared across all plugin/*/openapi.json service subsets.
//  3. Negative test cases proving nonconforming first-party paths (/__local/*,
//     /__cloud/*, /api/*, /v1/identity/*, /v1/secrets/*, flat /v1/<non-svc>
//     outside the explicit external-protocol adapter allowlist) are rejected.
//  4. Live HTTP router placement for canonical first-party services
//     (/v1/platform/health, /v1/node/*, /v1/ai/*, /v1/iam/*, /v1/kms/*) and
//     explicit external-protocol compatibility routes (/v1/models,
//     /v1/chat/completions, /v1/embeddings, /v1/decisions, /v1/messages).
func TestCanonicalServiceRouteNamespace(t *testing.T) {
	// 1. Build the real HTTP router from manifest.Apps + operational routes.
	app := zip.New(zip.Config{AppName: "cloud-conformance", DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}})

	// Operational listener endpoints.
	noop := func(c *zip.Ctx) error { return c.Bytes(http.StatusOK, []byte("ok")) }
	for _, opPath := range []string{"/healthz", "/health", "/readyz", "/metrics"} {
		app.Raw(http.MethodGet, opPath, noop)
	}
	// Host contract endpoints.
	for _, hostPath := range []string{"/v1", "/v1/openapi.json", "/v1/graphql", "/v1/commands"} {
		app.Raw(http.MethodGet, hostPath, noop)
	}
	app.Raw(http.MethodPost, "/v1/mcp", noop)

	// Register every manifest.Apps prefix onto the real HTTP router and record
	// owner placement, mirroring cmd/cloud/host mounting.
	for _, a := range Apps {
		name := a.Name
		handler := func(c *zip.Ctx) error { return c.Bytes(http.StatusOK, []byte(name)) }
		for _, pre := range a.Prefixes {
			if pre == "/v1" {
				// Bare /v1 remainder is mounted as catch-all for ai's canonical
				// /v1/ai/* and explicit external-protocol compat adapter.
				app.Raw(zip.MethodAll, "/v1/*", handler)
				continue
			}
			app.Raw(zip.MethodAll, pre, handler)
			if !strings.Contains(pre, ":") && !strings.HasSuffix(pre, ".json") && !strings.HasSuffix(pre, ".md") {
				app.Raw(zip.MethodAll, pre+"/*", handler)
			}
		}
	}

	// Walk every registered route on both zip.App.Routes() and the materialized
	// Fiber router (app.Fiber().GetRoutes()).
	if len(app.Routes()) == 0 {
		t.Fatal("router registered zero routes")
	}
	for _, r := range app.Routes() {
		p := strings.TrimSuffix(r.Pattern, "/*")
		if p == "/v1" {
			continue // ai remainder catch-all verified at leaf level below
		}
		if err := ValidateServiceRoute(p, ""); err != nil {
			t.Errorf("registered zip route %s %s violates canonical namespace: %v", r.Method, r.Pattern, err)
		}
	}
	for _, fr := range app.Fiber().GetRoutes() {
		if fr.Path == "" || fr.Path == "/" || fr.Path == "/*" {
			continue
		}
		p := strings.TrimSuffix(fr.Path, "/*")
		if p == "/v1" || strings.HasPrefix(p, "/.well-known/zip/") {
			continue
		}
		if err := ValidateServiceRoute(p, ""); err != nil {
			t.Errorf("registered fiber route %s %s violates canonical namespace: %v", fr.Method, fr.Path, err)
		}
	}

	// 2. Walk every manifest.Apps declared prefix with its explicit owner.
	for _, a := range Apps {
		for _, pre := range a.Prefixes {
			if pre == "/v1" && a.Name == "ai" {
				continue
			}
			if err := ValidateServiceRoute(pre, a.Name); err != nil {
				t.Errorf("manifest.Apps[%q] prefix %q violates canonical namespace: %v", a.Name, pre, err)
			}
		}
	}

	// 3. Walk every plugin/*/openapi.json subset on disk.
	subsets, err := filepath.Glob(filepath.Join("..", "plugin", "*", "openapi.json"))
	if err != nil {
		t.Fatalf("glob plugin openapi subsets: %v", err)
	}
	if len(subsets) == 0 {
		t.Fatal("found zero plugin/*/openapi.json subsets")
	}
	checked := 0
	for _, fn := range subsets {
		owner := filepath.Base(filepath.Dir(fn))
		raw, err := os.ReadFile(fn)
		if err != nil {
			t.Fatalf("read %s: %v", fn, err)
		}
		var doc struct {
			Paths map[string]json.RawMessage `json:"paths"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v", fn, err)
		}
		for path := range doc.Paths {
			checked++
			if err := ValidateServiceRoute(path, owner); err != nil {
				t.Errorf("plugin/%s/openapi.json path %q violates canonical namespace: %v", owner, path, err)
			}
		}
	}
	if checked == 0 {
		t.Fatal("validated zero paths across plugin subsets")
	}

	// 4. Verify live HTTP router placement for canonical first-party services
	//    and explicit external-protocol compatibility routes.
	placement := []struct {
		method string
		path   string
		want   string
	}{
		// Operational routes
		{http.MethodGet, "/healthz", "ok"},
		{http.MethodGet, "/readyz", "ok"},
		{http.MethodGet, "/metrics", "ok"},
		// Canonical /v1/<svc>/*
		{http.MethodGet, "/v1/platform/health", "platform"},
		{http.MethodGet, "/v1/node", "node"},
		{http.MethodGet, "/v1/node/connect", "node"},
		{http.MethodPost, "/v1/node/node-1/call", "node"},
		{http.MethodPost, "/v1/node/node-1/invoke", "node"},
		{http.MethodGet, "/v1/ai/models", "ai"},
		{http.MethodPost, "/v1/ai/chat/completions", "ai"},
		{http.MethodPost, "/v1/ai/embeddings", "ai"},
		{http.MethodPost, "/v1/ai/decisions", "ai"},
		{http.MethodPost, "/v1/ai/messages", "ai"},
		{http.MethodPost, "/v1/ai/responses", "ai"},
		{http.MethodGet, "/v1/iam/health", "iam"},
		{http.MethodPost, "/v1/iam/oauth/token", "iam"},
		{http.MethodGet, "/v1/kms/health", "kms"},
		{http.MethodGet, "/v1/kms/secrets", "kms"},
		// Explicit external-protocol compatibility adapter routes -> ai
		{http.MethodGet, "/v1/models", "ai"},
		{http.MethodPost, "/v1/chat/completions", "ai"},
		{http.MethodPost, "/v1/embeddings", "ai"},
		{http.MethodPost, "/v1/decisions", "ai"},
		{http.MethodPost, "/v1/messages", "ai"},
	}
	for _, tc := range placement {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		buf := make([]byte, 64)
		n, _ := resp.Body.Read(buf)
		_ = resp.Body.Close()
		got := string(buf[:n])
		if resp.StatusCode != http.StatusOK || got != tc.want {
			t.Errorf("%s %s routed to status=%d owner=%q, want 200 %q", tc.method, tc.path, resp.StatusCode, got, tc.want)
		}
	}
}

// TestValidateServiceRouteRejectsNonconformingPaths pins every forbidden
// legacy and flat non-service pattern so regressions cannot slip past CI.
func TestValidateServiceRouteRejectsNonconformingPaths(t *testing.T) {
	rejected := []struct {
		path  string
		owner string
		why   string
	}{
		{"/__local/health", "platform", "legacy local health prefix"},
		{"/__local/hanzod/status", "node", "legacy local hanzod prefix"},
		{"/__cloud/status", "platform", "legacy __cloud prefix"},
		{"/api/v1/models", "ai", "forbidden /api prefix"},
		{"/api/health", "", "forbidden /api prefix"},
		{"/v1/identity/me", "iam", "retired /v1/identity namespace (must use /v1/iam)"},
		{"/v1/identity/oauth/token", "", "retired /v1/identity namespace"},
		{"/v1/secrets/db-pass", "kms", "retired /v1/secrets namespace (must use /v1/kms)"},
		{"/v1/secrets", "", "retired /v1/secrets namespace"},
		{"/v1/nonexistent/op", "ai", "flat /v1/<non-svc> outside compat allowlist"},
		{"/v1/foo", "", "unregistered flat /v1 service"},
		{"/v1/chat/completions", "billing", "external-protocol compat route claimed by non-ai service"},
		{"/v1/models", "catalog", "external-protocol compat route claimed by non-ai service"},
		{"/v1/kms/secrets", "iam", "cross-service ownership mismatch"},
		{"/v1/admin/unregistered/op", "admin", "admin route targeting unregistered service"},
		{"/v1/admin/kms/secrets", "admin", "admin route bypassing owning service ownership"},
		{"/v1/mcp", "billing", "MCP protocol endpoint claimed by unrelated service"},
		{"/v1/graphql", "billing", "GraphQL protocol endpoint claimed by unrelated service"},
		{"/custom/endpoint", "platform", "top-level non-/v1 API route"},
	}
	for _, tc := range rejected {
		if err := ValidateServiceRoute(tc.path, tc.owner); err == nil {
			t.Errorf("ValidateServiceRoute(%q, %q) succeeded, want error (%s)", tc.path, tc.owner, tc.why)
		}
	}

	accepted := []struct {
		path  string
		owner string
	}{
		{"/healthz", ""},
		{"/readyz", ""},
		{"/metrics", ""},
		{"/v1", "openapi"},
		{"/v1/openapi.json", "openapi"},
		{"/v1/mcp", "mcp"},
		{"/v1/mcp", "openapi"},
		{"/v1/graphql", "graphql"},
		{"/v1/graphql", "openapi"},
		{"/v1/platform/health", "platform"},
		{"/v1/node/connect", "node"},
		{"/v1/ai/models", "ai"},
		{"/v1/ai/chat/completions", "ai"},
		{"/v1/ai/embeddings", "ai"},
		{"/v1/ai/decisions", "ai"},
		{"/v1/iam/users", "iam"},
		{"/v1/kms/secrets", "kms"},
		{"/v1/models", "ai"},
		{"/v1/chat/completions", "ai"},
		{"/v1/embeddings", "ai"},
		{"/v1/decisions", "ai"},
		{"/v1/messages", "ai"},
		{"/.well-known/openid-configuration", "iam"},
		{"/{org}/.well-known/jwks", "iam"},
		{"/v1/admin/ai/providers", "ai"},
	}
	for _, tc := range accepted {
		if err := ValidateServiceRoute(tc.path, tc.owner); err != nil {
			t.Errorf("ValidateServiceRoute(%q, %q) failed unexpectedly: %v", tc.path, tc.owner, err)
		}
	}
}

// TestExternalCompatMappingSymmetry verifies canonical <-> external-protocol
// path conversion and ensures non-compat /v1/ai/* routes are never rewritten.
func TestExternalCompatMappingSymmetry(t *testing.T) {
	pairs := [][2]string{
		{"/v1/models", "/v1/ai/models"},
		{"/v1/models/vendors/openrouter", "/v1/ai/models/vendors/openrouter"},
		{"/v1/chat/completions", "/v1/ai/chat/completions"},
		{"/v1/embeddings", "/v1/ai/embeddings"},
		{"/v1/decisions", "/v1/ai/decisions"},
		{"/v1/messages", "/v1/ai/messages"},
		{"/v1/messages/count_tokens", "/v1/ai/messages/count_tokens"},
		{"/v1/responses", "/v1/ai/responses"},
		{"/v1/responses/r1/stream", "/v1/ai/responses/r1/stream"},
		{"/v1/rerank", "/v1/ai/rerank"},
		{"/v1/completions", "/v1/ai/completions"},
		{"/v1/images/generations", "/v1/ai/images/generations"},
		{"/v1/audio/transcriptions", "/v1/ai/audio/transcriptions"},
	}
	for _, p := range pairs {
		ext, canon := p[0], p[1]
		gotCanon, ok := ExternalCompatToCanonical(ext)
		if !ok || gotCanon != canon {
			t.Errorf("ExternalCompatToCanonical(%q) = (%q, %v), want (%q, true)", ext, gotCanon, ok, canon)
		}
		gotExt, ok := CanonicalToExternalCompat(canon)
		if !ok || gotExt != ext {
			t.Errorf("CanonicalToExternalCompat(%q) = (%q, %v), want (%q, true)", canon, gotExt, ok, ext)
		}
	}

	// Native /v1/ai/* routes outside external protocol wire must not rewrite.
	for _, native := range []string{
		"/v1/ai/rag/query",
		"/v1/ai/memory/search",
		"/v1/ai/router/stats",
		"/v1/ai/limits",
		"/v1/ai/chats",
		"/v1/ai/mcp/models",
		"/v1/ai/connections",
	} {
		if ext, ok := CanonicalToExternalCompat(native); ok {
			t.Errorf("CanonicalToExternalCompat(%q) = (%q, true), want untouched", native, ext)
		}
	}

	// Non-AI /v1/* routes must never be treated as external compat.
	for _, other := range []string{"/v1/iam/users", "/v1/kms/secrets", "/v1/platform/health", "/v1/node/connect", "/v1/identity/me", "/v1/secrets/foo"} {
		if IsExternalCompatPath(other) {
			t.Errorf("IsExternalCompatPath(%q) = true, want false", other)
		}
	}
}
