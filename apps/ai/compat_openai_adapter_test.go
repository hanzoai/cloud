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

package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/ai/capability"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"
)

type ctxMarkerKey struct{}

// TestCanonicalAIRoutesDelegateToSingleHandler verifies that canonical /v1/ai/*
// routes are derived directly from sub.Routes(), execute the exact same handler
// as external-protocol compat routes with zero duplicated business logic,
// preserve query strings, path params, headers, auth context, and restore the
// canonical URI path for outer middleware (logging/audit/metrics).
func TestCanonicalAIRoutesDelegateToSingleHandler(t *testing.T) {
	type hit struct {
		Method   string `json:"method"`
		Path     string `json:"path"`
		Query    string `json:"query"`
		Param    string `json:"param,omitempty"`
		Auth     string `json:"auth"`
		Org      string `json:"org"`
		Marker   string `json:"marker"`
		Body     string `json:"body,omitempty"`
	}

	sub := zip.New(zip.Config{AppName: "ai-sub", Logger: luxlog.New("aisubtest"), DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}})

	// Auth gate inside sub: refuses calls without Bearer token, proving auth
	// enforcement runs identically on canonical /v1/ai/* and compat /v1/*.
	sub.Use(zip.H(func(c *zip.Ctx) error {
		if c.Path() == "/v1/models" || strings.HasPrefix(c.Path(), "/v1/models/") {
			return c.Continue()
		}
		if !strings.HasPrefix(c.Header("Authorization"), "Bearer ") {
			return c.Bytes(http.StatusUnauthorized, []byte(`{"error":{"code":"unauthorized"}}`))
		}
		return c.Continue()
	}))

	echo := func(paramName string) zip.Handler {
		return func(c *zip.Ctx) error {
			marker, _ := c.Context().Value(ctxMarkerKey{}).(string)
			h := hit{
				Method: c.Method(),
				Path:   c.Path(),
				Query:  string(c.Fiber().RequestCtx().URI().QueryString()),
				Auth:   c.Header("Authorization"),
				Org:    c.Header("X-Org-Id"),
				Marker: marker,
				Body:   string(c.Body()),
			}
			if paramName != "" {
				h.Param = c.Param(paramName)
			}
			raw, _ := json.Marshal(h)
			c.SetHeader("Content-Type", "application/json")
			c.SetHeader("X-Hanzo-Served", "zen5")
			return c.Bytes(http.StatusOK, raw)
		}
	}

	sub.Raw(http.MethodGet, "/v1/models", echo(""))
	sub.Raw(http.MethodGet, "/v1/models/vendors/:vendor", echo("vendor"))
	sub.Raw(http.MethodPost, "/v1/chat/completions", echo(""))
	sub.Raw(http.MethodPost, "/v1/embeddings", echo(""))
	sub.Raw(http.MethodPost, "/v1/decisions", echo(""))
	sub.Raw(http.MethodPost, "/v1/messages", echo(""))
	sub.Raw(http.MethodPost, "/v1/ai/messages", echo("")) // native CRUD AddMessage route on sub
	sub.Raw(http.MethodPost, "/v1/responses", echo(""))
	sub.Raw(http.MethodPost, "/v1/rerank", echo(""))
	// Non-compat sibling routes on sub must NOT be mirrored under /v1/ai/.
	sub.Raw(http.MethodGet, "/v1/metrics", echo(""))
	sub.Raw(http.MethodPost, "/v1/search", echo(""))

	app := zip.New(zip.Config{AppName: "ai", Logger: luxlog.New("aitest"), DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}})
	var outerObservedPath string
	app.Use(zip.H(func(c *zip.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), ctxMarkerKey{}, "verified-principal"))
		err := c.Next()
		outerObservedPath = string(c.Fiber().RequestCtx().URI().Path())
		return err
	}))
	mountCanonicalAIRoutes(app, sub)
	app.Use(sub)

	// OpenAI SDK base URL https://api.hanzo.ai/v1/ai appends /models,
	// /chat/completions, /embeddings, /responses naturally.
	cases := []struct {
		name         string
		method       string
		reqTarget    string
		auth         string
		body         string
		wantStatus   int
		wantSubPath  string
		wantOuter    string
		wantQuery    string
		wantParam    string
	}{
		{
			name:        "canonical models with query",
			method:      http.MethodGet,
			reqTarget:   "/v1/ai/models?free=1&limit=10",
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/models",
			wantOuter:   "/v1/ai/models",
			wantQuery:   "free=1&limit=10",
		},
		{
			name:        "compat models zero downtime",
			method:      http.MethodGet,
			reqTarget:   "/v1/models?free=1",
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/models",
			wantOuter:   "/v1/models",
			wantQuery:   "free=1",
		},
		{
			name:        "canonical models vendor path param",
			method:      http.MethodGet,
			reqTarget:   "/v1/ai/models/vendors/openrouter",
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/models/vendors/openrouter",
			wantOuter:   "/v1/ai/models/vendors/openrouter",
			wantParam:   "openrouter",
		},
		{
			name:        "canonical chat/completions authenticated",
			method:      http.MethodPost,
			reqTarget:   "/v1/ai/chat/completions",
			auth:        "Bearer sk-test-token",
			body:        `{"model":"zen5","messages":[{"role":"user","content":"hi"}]}`,
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/chat/completions",
			wantOuter:   "/v1/ai/chat/completions",
		},
		{
			name:        "canonical chat/completions unauthenticated rejected 401",
			method:      http.MethodPost,
			reqTarget:   "/v1/ai/chat/completions",
			body:        `{"model":"zen5","messages":[]}`,
			wantStatus:  http.StatusUnauthorized,
			wantOuter:   "/v1/ai/chat/completions",
		},
		{
			name:        "compat chat/completions unauthenticated rejected 401",
			method:      http.MethodPost,
			reqTarget:   "/v1/chat/completions",
			body:        `{"model":"zen5","messages":[]}`,
			wantStatus:  http.StatusUnauthorized,
			wantOuter:   "/v1/chat/completions",
		},
		{
			name:        "canonical embeddings authenticated",
			method:      http.MethodPost,
			reqTarget:   "/v1/ai/embeddings",
			auth:        "Bearer sk-test-token",
			body:        `{"model":"zen-embedding","input":"hello"}`,
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/embeddings",
			wantOuter:   "/v1/ai/embeddings",
		},
		{
			name:        "canonical decisions authenticated",
			method:      http.MethodPost,
			reqTarget:   "/v1/ai/decisions",
			auth:        "Bearer sk-test-token",
			body:        `{"model":"kai","state":"x"}`,
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/decisions",
			wantOuter:   "/v1/ai/decisions",
		},
		{
			name:        "native /v1/ai/messages CRUD route is not shadowed by anthropic compat",
			method:      http.MethodPost,
			reqTarget:   "/v1/ai/messages",
			auth:        "Bearer sk-test-token",
			body:        `{"chat":"c1","text":"hi"}`,
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/ai/messages",
			wantOuter:   "/v1/ai/messages",
		},
		{
			name:        "explicit anthropic compat /v1/messages authenticated",
			method:      http.MethodPost,
			reqTarget:   "/v1/messages",
			auth:        "Bearer sk-test-token",
			body:        `{"model":"zen5","messages":[]}`,
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/messages",
			wantOuter:   "/v1/messages",
		},
		{
			name:        "canonical responses authenticated",
			method:      http.MethodPost,
			reqTarget:   "/v1/ai/responses",
			auth:        "Bearer sk-test-token",
			body:        `{"model":"zen5","input":"hi"}`,
			wantStatus:  http.StatusOK,
			wantSubPath: "/v1/responses",
			wantOuter:   "/v1/ai/responses",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outerObservedPath = ""
			req := httptest.NewRequest(tc.method, tc.reqTarget, strings.NewReader(tc.body))
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			req.Header.Set("X-Org-Id", "acme")
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", resp.StatusCode, tc.wantStatus, raw)
			}
			if outerObservedPath != tc.wantOuter {
				t.Errorf("outer observed URI path = %q, want %q (must restore canonical path)", outerObservedPath, tc.wantOuter)
			}
			if tc.wantStatus != http.StatusOK {
				return
			}
			if got := resp.Header.Get("X-Hanzo-Served"); got != "zen5" {
				t.Errorf("X-Hanzo-Served = %q, want zen5", got)
			}
			var h hit
			if err := json.Unmarshal(raw, &h); err != nil {
				t.Fatalf("decode hit: %v (%s)", err, raw)
			}
			if h.Path != tc.wantSubPath {
				t.Errorf("sub saw path %q, want %q", h.Path, tc.wantSubPath)
			}
			if h.Query != tc.wantQuery {
				t.Errorf("sub saw query %q, want %q", h.Query, tc.wantQuery)
			}
			if h.Param != tc.wantParam {
				t.Errorf("sub saw param %q, want %q", h.Param, tc.wantParam)
			}
			if h.Org != "acme" {
				t.Errorf("sub saw X-Org-Id=%q, want acme", h.Org)
			}
			if h.Marker != "verified-principal" {
				t.Errorf("sub lost request context value: got %q, want verified-principal", h.Marker)
			}
			if h.Body != tc.body {
				t.Errorf("sub saw body %q, want %q", h.Body, tc.body)
			}
		})
	}

	// Non-compat routes on sub must NOT be mounted under /v1/ai/.
	for _, forbidden := range []string{"/v1/ai/metrics", "/v1/ai/search"} {
		req := httptest.NewRequest(http.MethodGet, forbidden, nil)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", forbidden, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("non-compat %s answered %d, want 404/405", forbidden, resp.StatusCode)
		}
	}
}

// TestCanonicalAIMiddlewareParity verifies that rate limiting (Paced),
// capability dialect screening (capability.DialectOf), and x402 payment
// resource mapping (inferenceResource) apply identically to canonical /v1/ai/*
// and explicit external-protocol /v1/* routes.
func TestCanonicalAIMiddlewareParity(t *testing.T) {
	// 1. Paced / public parity
	for _, p := range []string{"/v1/ai/chat/completions", "/v1/ai/decisions", "/v1/ai/messages", "/v1/ai/responses"} {
		if !paced(p) {
			t.Errorf("paced(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"/v1/ai/embeddings", "/v1/ai/rerank", "/v1/embeddings", "/v1/rerank"} {
		if paced(p) {
			t.Errorf("paced(%q) = true, want false (retrieval exempt)", p)
		}
	}
	for _, p := range []string{"/v1/ai/chat/public", "/v1/ai/audio/transcriptions/public", "/v1/chat/public", "/v1/audio/transcriptions/public"} {
		if !public(p) {
			t.Errorf("public(%q) = false, want true", p)
		}
	}

	// Live Paced middleware enforces identical RPM cap on /v1/ai/chat/completions.
	lim := payer(t, "", "", 0, 0)
	if err := lim.SetRate(context.Background(), "acme", 1, "z@acme.test"); err != nil {
		t.Fatal(err)
	}

	app := zip.New(zip.Config{AppName: "ai-rate-parity", DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}})
	app.Use(cloud.Bridge())
	app.Use(zip.H(cloud.Under("/v1", Paced(lim))))
	app.Raw(http.MethodPost, "/v1/ai/chat/completions", func(c *zip.Ctx) error {
		return c.Bytes(http.StatusOK, []byte(`{"ok":true}`))
	})
	app.Raw(http.MethodPost, "/v1/ai/embeddings", func(c *zip.Ctx) error {
		return c.Bytes(http.StatusOK, []byte(`{"ok":true}`))
	})

	call := func(path string) *http.Response {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"zen5","messages":[]}`))
		req.Header.Set("X-Org-Id", "acme")
		req.Header.Set("X-User-Id", "u-alice")
		req.Header.Set("X-User-Name", "alice")
		resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		return resp
	}

	r1 := call("/v1/ai/chat/completions")
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusOK || r1.Header.Get("x-ratelimit-limit-requests") != "1" {
		t.Fatalf("first canonical chat = %d (limit=%q), want 200 with limit=1", r1.StatusCode, r1.Header.Get("x-ratelimit-limit-requests"))
	}
	r2 := call("/v1/ai/chat/completions")
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second canonical chat = %d, want 429", r2.StatusCode)
	}
	emb := call("/v1/ai/embeddings")
	_ = emb.Body.Close()
	if emb.StatusCode != http.StatusOK || emb.Header.Get("x-ratelimit-limit-requests") != "" {
		t.Fatalf("canonical embeddings = %d (limit=%q), want 200 uncounted", emb.StatusCode, emb.Header.Get("x-ratelimit-limit-requests"))
	}

	// 2. Capability DialectOf parity
	dialectCases := []struct {
		path string
		want capability.Dialect
	}{
		{"/v1/ai/chat/completions", capability.OpenAI},
		{"/v1/chat/completions", capability.OpenAI},
		{"/v1/ai/responses", capability.OpenAI},
		{"/v1/responses", capability.OpenAI},
		{"/v1/messages", capability.Anthropic},
	}
	for _, tc := range dialectCases {
		got, ok := capability.DialectOf(tc.path)
		if !ok || got != tc.want {
			t.Errorf("DialectOf(%q) = (%v, %v), want (%v, true)", tc.path, got, ok, tc.want)
		}
	}

	// 3. x402 inferenceResource parity
	x402Cases := []struct {
		path string
		want string
	}{
		{"/v1/ai/chat/completions", client.ChatCompletion.Resource()},
		{"/v1/chat/completions", client.ChatCompletion.Resource()},
		{"/v1/ai/responses", client.ResponsesCall.Resource()},
		{"/v1/responses", client.ResponsesCall.Resource()},
	}
	for _, tc := range x402Cases {
		got, ok := inferenceResource(http.MethodPost, tc.path)
		if !ok || got != tc.want {
			t.Errorf("inferenceResource(POST, %q) = (%q, %v), want (%q, true)", tc.path, got, ok, tc.want)
		}
	}
}
