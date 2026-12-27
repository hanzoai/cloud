package content

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAuditContentGuards(t *testing.T) {
	cases := []struct {
		name     string
		in       AuditInput
		wantCode string
	}{
		{
			name:     "lan_ip",
			in:       AuditInput{Title: "Cluster Note", Content: "Connect to 192.168.1.42 or 10.42.0.9."},
			wantCode: "privacy_lan_ip",
		},
		{
			name:     "street_address",
			in:       AuditInput{Title: "Office", Content: "Visit 123 Example Street, San Francisco, CA."},
			wantCode: "privacy_street_address",
		},
		{
			name:     "zip_code",
			in:       AuditInput{Title: "Footer", Content: "Hanzo AI, Inc., San Francisco, CA 94105"},
			wantCode: "privacy_zip_code",
		},
		{
			name:     "secret_token",
			in:       AuditInput{Title: "Config", Content: "Authorization: Bearer sk-test0000000000000000000000"},
			wantCode: "privacy_secret_token",
		},
		{
			name:     "internal_hostname",
			in:       AuditInput{Title: "Git", Content: "Push to node01.hanzo.zt or api.default.svc.cluster.local"},
			wantCode: "privacy_internal_hostname",
		},
		{
			name:     "co_ceo_violation",
			in:       AuditInput{Title: "Team", Content: "Our Co-CEO announced the release today."},
			wantCode: "brand_leadership_co_ceo",
		},
		{
			name:     "zach_ceo_violation",
			in:       AuditInput{Title: "Bio", Content: "Zach Kelling, CEO of Hanzo AI, presented Zen 7."},
			wantCode: "brand_leadership_title",
		},
		{
			name:     "dropped_zen_taxonomy",
			in:       AuditInput{Title: "Release", Content: "Benchmarking Zen 6.5 and Zen 6 Flash (125B-A6B)."},
			wantCode: "brand_dropped_taxonomy",
		},
		{
			name:     "lux_subnet_violation",
			in:       AuditInput{Title: "Lux Architecture", Content: "Each Lux subnet validates blocks.", Tags: "lux"},
			wantCode: "brand_lux_subnet",
		},
		{
			name:     "hip0311_missing_track",
			in:       AuditInput{Title: "Zen 7 Eval", Content: "Zen 7 scores 88.2% on MMLU and passes hanzo-gate."},
			wantCode: "hip0311_missing_track",
		},
		{
			name:     "hip0311_weight_only_mixing",
			in:       AuditInput{Title: "Zen 7 Eval", Track: "weight_only", Content: "Zen 7 MMLU with HMEM=ON enabled."},
			wantCode: "hip0311_track_mixing",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := AuditContent(tc.in)
			if res.Passed {
				t.Fatalf("%s: expected audit failure (%s), got passed=true", tc.name, tc.wantCode)
			}
			found := false
			for _, f := range res.Findings {
				if f.Code == tc.wantCode && f.Severity == "error" {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s: expected finding %q, got %+v", tc.name, tc.wantCode, res.Findings)
			}
		})
	}

	// Clean publication adhering to brand, privacy, Lux vocabulary, and HIP-0311 passes.
	clean := AuditContent(AuditInput{
		Title:   "Zen 7 Architecture & Lux L1 Chain Verification",
		Track:   "weight_only",
		Tags:    "lux,zen7",
		Content: "Hanzo AI, Inc. · San Francisco, CA. CEO Antje Worring and Founding CTO Zach Kelling present Zen 7 evaluated on weight_only (HMEM=OFF, TTT=OFF) MMLU benchmarks on a Lux sovereign L1 chain.",
	})
	if !clean.Passed || len(clean.Findings) != 0 {
		t.Fatalf("clean content must pass audit, got %+v", clean)
	}
}

func TestAuditEndpointAndFailClosedPublishGate(t *testing.T) {
	const org = "hanzo"
	app := mountWithCMS(t, org)

	// Unauthenticated audit rejected 401.
	if code, _ := call(t, app, http.MethodPost, "/v1/content/audit", org, "", map[string]any{
		"content": "hello",
	}); code != http.StatusUnauthorized {
		t.Fatalf("forged audit want 401, got %d", code)
	}

	// Authenticated audit returns structured findings.
	code, body := req(t, app, http.MethodPost, "/v1/content/audit", org, map[string]any{
		"title":   "Leak Draft",
		"content": "Internal host dgx.local and Zen 6.5 preview.",
	})
	if code != http.StatusOK {
		t.Fatalf("audit endpoint want 200, got %d (%s)", code, body)
	}
	var ar AuditResult
	if err := json.Unmarshal(body, &ar); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	if ar.Passed || len(ar.Findings) < 2 {
		t.Fatalf("expected >= 2 audit findings, got %+v", ar)
	}

	// Import a Paper containing a brand/privacy violation as Draft, walk Draft → In Review → Approved,
	// and prove Approved → Published is BLOCKED fail-closed with 422!
	badLatex := `\documentclass{article}
\title{Zen 6.5 Internal Report}
\author{Hanzo Research}
\begin{document}
\begin{abstract}Draft mentioning 10.42.1.5 and Co-CEO.\end{abstract}
\section{Notes}Internal details.
\end{document}`

	code, body = req(t, app, http.MethodPost, "/v1/content/import", org, map[string]any{
		"items": []map[string]any{{
			"kind":        "latex_paper",
			"slug":        "leaky-paper",
			"raw_content": badLatex,
		}},
	})
	if code != http.StatusOK {
		t.Fatalf("import draft want 200, got %d (%s)", code, body)
	}

	tpath := "/v1/content/Paper/leaky-paper/transition"
	for _, step := range []string{PaperStatusInReview, PaperStatusApproved} {
		if code, b := req(t, app, http.MethodPost, tpath, org, map[string]any{"to": step}); code != http.StatusOK {
			t.Fatalf("transition →%s want 200, got %d (%s)", step, code, b)
		}
	}

	// Transition to Published MUST fail closed with 422!
	code, body = req(t, app, http.MethodPost, tpath, org, map[string]any{"to": PaperStatusPublished})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("violating Paper → Published must fail closed with 422, got %d (%s)", code, body)
	}
	if !strings.Contains(string(body), "privacy_lan_ip") || !strings.Contains(string(body), "brand_dropped_taxonomy") {
		t.Fatalf("422 error should cite audit findings, got: %s", body)
	}
}
