// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package ai

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// TestFilterModelsCatalog_LiveZenLineup proves GET /v1/models removes all
// retired Zen aliases (Flash, Max, Bolt, 125B, fractional generations,
// generation-prefixed specialists, zen6-coder) and private Zen 8 entries while
// keeping finalized public Zen models and all non-Zen models byte-for-byte
// intact.
func TestFilterModelsCatalog_LiveZenLineup(t *testing.T) {
	// Exact 30 Zen IDs previously advertised by /v1/models, plus synthetic
	// fractional / 125B / private Zen 8 entries and non-Zen models.
	rawModels := []map[string]any{
		{"id": "enso", "owned_by": "hanzo", "class": "ours"},
		{"id": "enso-flash", "owned_by": "hanzo", "class": "ours"},
		{"id": "google/gemini-2.5-flash", "owned_by": "google", "class": "premium"},
		{"id": "hanzo/zen", "owned_by": "zenlm", "class": "free"},
		{"id": "kai", "owned_by": "hanzo", "class": "ours"},
		{"id": "openai/gpt-4o", "owned_by": "openai", "class": "premium"},
		{"id": "zen-3d", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-bolt", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-coder", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-director", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-embedding", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen-embedding-3", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen-foley", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-image", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-music", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-musician", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-ocr", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen-relational", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen-scribe", "owned_by": "hanzo", "class": "ours"},
		{"id": "zen-tabular", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen-video", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-vl", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-voice", "owned_by": "zenlm", "class": "free"},
		{"id": "zen-voice-mini", "owned_by": "hanzo", "class": "ours"},
		{"id": "zen3-image", "owned_by": "zenlm", "class": "free"},
		{"id": "zen3-tts", "owned_by": "zenlm", "class": "free"},
		{"id": "zen3.5", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen4.5", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen5.8-coder", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen6", "owned_by": "zenlm", "class": "ours", "context_window": 1048576},
		{"id": "zen6-125b", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen6-coder", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen6-flash", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen6-max", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen7", "owned_by": "zenlm", "class": "ours", "pricing": map[string]any{"input_per_million": 0.75, "output_per_million": 3}},
		{"id": "zen7-coder", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen7-cyber", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen7-flash", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen7-mini", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen8", "owned_by": "zenlm", "class": "ours"},
		{"id": "zen8-adaptive-moe", "owned_by": "zenlm", "class": "ours"},
		{"id": "zenlm/zen6-flash", "owned_by": "zenlm", "class": "ours"},
	}

	app := zip.New(zip.Config{DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	mountCalls(app)

	sub := zip.New(zip.Config{DisableStartupMessage: true})
	sub.Raw(http.MethodGet, "/v1/models", func(c *zip.Ctx) error {
		idsParam := strings.TrimSpace(c.Query("id"))
		var selected []map[string]any
		if idsParam == "" {
			selected = rawModels
		} else {
			want := strings.Split(idsParam, ",")
			for _, m := range rawModels {
				if slices.Contains(want, m["id"].(string)) {
					selected = append(selected, m)
				}
			}
		}
		if selected == nil {
			selected = []map[string]any{}
		}
		body, _ := json.Marshal(map[string]any{
			"object": "list",
			"data":   selected,
			"models": []any{},
		})
		c.SetHeader("Content-Type", "application/json")
		c.Fiber().Response().SetStatusCode(http.StatusOK)
		c.Fiber().Response().SetBody(body)
		return nil
	})
	sub.Raw(http.MethodPost, "/v1/chat/completions", func(c *zip.Ctx) error {
		// Legacy alias inference route stays intact.
		c.SetHeader("Content-Type", "application/json")
		c.Fiber().Response().SetStatusCode(http.StatusOK)
		c.Fiber().Response().SetBody(c.Body())
		return nil
	})

	app.Use(zip.H(filterModelsCatalog()))
	app.Use(sub)

	// 1. GET /v1/models removes retired & private Zen IDs, keeps everything else.
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d, want 200", resp.StatusCode)
	}

	var env struct {
		Object string `json:"object"`
		Data   []struct {
			ID            string         `json:"id"`
			ContextWindow int            `json:"context_window"`
			Pricing       map[string]any `json:"pricing"`
		} `json:"data"`
		Models []any `json:"models"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	if env.Object != "list" || env.Models == nil {
		t.Fatalf("envelope metadata mutated: object=%q models=%v", env.Object, env.Models)
	}

	var gotZen, gotNonZen []string
	var zen7Pricing map[string]any
	for _, m := range env.Data {
		if strings.Contains(strings.ToLower(m.ID), "zen") {
			gotZen = append(gotZen, m.ID)
		} else {
			gotNonZen = append(gotNonZen, m.ID)
		}
		if m.ID == "zen7" {
			zen7Pricing = m.Pricing
		}
	}

	wantZen := []string{
		"hanzo/zen",
		"zen-3d", "zen-coder", "zen-director",
		"zen-embedding", "zen-embedding-3",
		"zen-foley", "zen-image", "zen-music", "zen-musician",
		"zen-ocr", "zen-relational", "zen-scribe", "zen-tabular",
		"zen-video", "zen-vl", "zen-voice", "zen-voice-mini",
		"zen6", "zen7", "zen7-coder", "zen7-cyber", "zen7-mini",
	}
	if !slices.Equal(gotZen, wantZen) {
		t.Fatalf("Zen IDs = %v\nwant    = %v", gotZen, wantZen)
	}
	wantNonZen := []string{"enso", "enso-flash", "google/gemini-2.5-flash", "kai", "openai/gpt-4o"}
	if !slices.Equal(gotNonZen, wantNonZen) {
		t.Fatalf("non-Zen IDs = %v, want %v", gotNonZen, wantNonZen)
	}
	if zen7Pricing == nil || zen7Pricing["input_per_million"] != 0.75 {
		t.Fatalf("zen7 pricing lost during filtering: %+v", zen7Pricing)
	}

	// 2. GET /v1/models?id=zen6-flash returns empty list, never null.
	reqRetired := httptest.NewRequest(http.MethodGet, "/v1/models?id=zen6-flash", nil)
	respRetired, err := app.Test(reqRetired, zip.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("GET /v1/models?id=zen6-flash: %v", err)
	}
	retiredBody, _ := io.ReadAll(respRetired.Body)
	_ = respRetired.Body.Close()
	if !bytes.Contains(retiredBody, []byte(`"data":[]`)) {
		t.Fatalf("retired query must return empty JSON array, got: %s", string(retiredBody))
	}

	// 3. GET /v1/models?id=zen7,zen6-flash,zen7-mini returns only valid IDs.
	reqMixed := httptest.NewRequest(http.MethodGet, "/v1/models?id=zen7,zen6-flash,zen7-mini", nil)
	respMixed, err := app.Test(reqMixed, zip.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("GET /v1/models?id=mixed: %v", err)
	}
	mixedBody, _ := io.ReadAll(respMixed.Body)
	_ = respMixed.Body.Close()
	var mixedEnv struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(mixedBody, &mixedEnv)
	if len(mixedEnv.Data) != 2 || mixedEnv.Data[0].ID != "zen7" || mixedEnv.Data[1].ID != "zen7-mini" {
		t.Fatalf("mixed ?id= query = %+v, want [zen7 zen7-mini]", mixedEnv.Data)
	}

	// 4. Legacy caller POST /v1/chat/completions with zen6-flash passes through untouched.
	reqChat := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"zen6-flash"}`))
	respChat, err := app.Test(reqChat, zip.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	chatBody, _ := io.ReadAll(respChat.Body)
	_ = respChat.Body.Close()
	if respChat.StatusCode != http.StatusOK || string(chatBody) != `{"model":"zen6-flash"}` {
		t.Fatalf("legacy chat route mutated: status=%d body=%s", respChat.StatusCode, string(chatBody))
	}

	// 5. Internal MCP catalog search (/v1/ai/mcp/models) inherits the cleaned catalog.
	var fr fasthttp.Request
	fr.Header.SetMethod(http.MethodGet)
	fr.SetRequestURI("/v1/ai/mcp/models?q=zen&limit=100")
	fresp, err := client.ServeHere(app, &fr)
	if err != nil {
		t.Fatalf("ServeHere /v1/ai/mcp/models: %v", err)
	}
	if fresp.StatusCode() != http.StatusOK {
		t.Fatalf("/v1/ai/mcp/models status = %d body=%s", fresp.StatusCode(), string(fresp.Body()))
	}
	var mcpOut aiModels
	if err := json.Unmarshal(fresp.Body(), &mcpOut); err != nil {
		t.Fatalf("decode /v1/ai/mcp/models: %v", err)
	}
	for _, m := range mcpOut.Models {
		for _, forbidden := range []string{"zen6-flash", "zen7-flash", "zen6-max", "zen6-coder", "zen3-image", "zen3-tts", "zen-bolt", "zen8"} {
			if m.ID == forbidden {
				t.Errorf("/v1/ai/mcp/models leaked forbidden model %q", m.ID)
			}
		}
	}
}

func TestFilterCatalogArray(t *testing.T) {
	in := []byte(`[{"id":"enso-flash"},{"id":"zenlm/zen6"},{"id":"zenlm/zen6-flash"},{"id":"zen7-flash"},{"id":"zen8-adaptive-moe"},{"id":"zen7"}]`)
	got := filterCatalogArray(in)
	var rows []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(got, &rows); err != nil {
		t.Fatalf("unmarshal filtered array: %v", err)
	}
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	want := []string{"enso-flash", "zenlm/zen6", "zen7"}
	if !slices.Equal(ids, want) {
		t.Fatalf("filterCatalogArray IDs = %v, want %v", ids, want)
	}
}
