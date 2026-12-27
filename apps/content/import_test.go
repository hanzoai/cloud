package content

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/harness/planetest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// mountWithCMS mounts framework + content and installs minimal cms DocType
// fixtures (Author, Media, Post, Paper) without importing apps/cms (respecting
// apps/imports_test.go plugin-isolation rules).
func mountWithCMS(t *testing.T, org string) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	planetest.Manager(t)
	planetest.Entitled(t, func(_, product string) bool { return product == Module || product == cmsModule })
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := framework.Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("framework.Use: %v", err)
	}
	t.Setenv("CLOUD_DOMAIN", "api.test")
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("content.Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(); _ = framework.Shutdown() })

	// Ensure cms fixtures are registered in the test process if apps/cms was not linked.
	framework.RegisterModule(cmsModule, testCMSDocTypes())
	if code, b := req(t, app, http.MethodPost, "/v1/framework/modules/cms/install", org, nil); code != http.StatusOK {
		t.Fatalf("install cms: %d %s", code, b)
	}
	return app
}

func testCMSDocTypes() []framework.DocType {
	dtMedia := framework.ID{Module: cmsModule, Name: "Media"}
	return []framework.DocType{
		{
			Name: DocTypeAuthor.Name, Module: cmsModule, TitleField: "name",
			Fields: []framework.DocField{
				{Fieldname: "name", Fieldtype: framework.FieldData, Label: "Name", Reqd: true},
				{Fieldname: "email", Fieldtype: framework.FieldData, Label: "Email"},
			},
			Perms: contentPerms(),
		},
		{
			Name: dtMedia.Name, Module: cmsModule, TitleField: "title",
			Fields: []framework.DocField{
				{Fieldname: "title", Fieldtype: framework.FieldData, Label: "Title", Reqd: true},
				{Fieldname: "file", Fieldtype: framework.FieldAttach, Label: "File", Reqd: true},
			},
			Perms: contentPerms(),
		},
		{
			Name: DocTypePost.Name, Module: cmsModule, Autoname: "field:slug", TitleField: "title",
			Fields: []framework.DocField{
				{Fieldname: "title", Fieldtype: framework.FieldData, Label: "Title", Reqd: true},
				{Fieldname: "slug", Fieldtype: framework.FieldData, Label: "Slug", Reqd: true},
				{Fieldname: "body", Fieldtype: framework.FieldRichText, Label: "Body"},
				{Fieldname: "excerpt", Fieldtype: framework.FieldSmall, Label: "Excerpt"},
				{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status", Options: "Draft\nPublished", Default: "Draft"},
				{Fieldname: "author", Fieldtype: framework.FieldLink, Label: "Author", Options: DocTypeAuthor.String()},
				{Fieldname: "featured_image", Fieldtype: framework.FieldAttach, Label: "Featured Image"},
				{Fieldname: "tags", Fieldtype: framework.FieldData, Label: "Tags"},
				{Fieldname: "category", Fieldtype: framework.FieldData, Label: "Category"},
				{Fieldname: "project", Fieldtype: framework.FieldData, Label: "Project"},
				{Fieldname: "published_at", Fieldtype: framework.FieldDatetime, Label: "Published At"},
				{Fieldname: "zoo_models", Fieldtype: framework.FieldData, Label: "Zoo Models"},
				{Fieldname: "paper_slugs", Fieldtype: framework.FieldData, Label: "Paper Slugs"},
				{Fieldname: "source_repo", Fieldtype: framework.FieldData, Label: "Source Repo"},
				{Fieldname: "source_path", Fieldtype: framework.FieldData, Label: "Source Path"},
				{Fieldname: "source_sha", Fieldtype: framework.FieldData, Label: "Source SHA"},
				{Fieldname: "channels", Fieldtype: framework.FieldData, Label: "Channels"},
				{Fieldname: "external_ids", Fieldtype: framework.FieldJSON, Label: "External IDs", ReadOnly: true},
			},
			Perms: contentPerms(),
		},
		{
			Name: DocTypePaper.Name, Module: cmsModule, Autoname: "field:slug", TitleField: "title",
			Fields: []framework.DocField{
				{Fieldname: "title", Fieldtype: framework.FieldData, Label: "Title", Reqd: true},
				{Fieldname: "slug", Fieldtype: framework.FieldData, Label: "Slug", Reqd: true, Unique: true},
				{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status", Options: "Draft\nIn Review\nApproved\nPublished", Default: "Draft"},
				{Fieldname: "author", Fieldtype: framework.FieldLink, Label: "Author", Options: DocTypeAuthor.String()},
				{Fieldname: "co_authors", Fieldtype: framework.FieldSmall, Label: "Co-Authors"},
				{Fieldname: "published_at", Fieldtype: framework.FieldDatetime, Label: "Published At"},
				{Fieldname: "abstract", Fieldtype: framework.FieldText, Label: "Abstract"},
				{Fieldname: "latex_source", Fieldtype: framework.FieldLong, Label: "LaTeX Source"},
				{Fieldname: "cover_letter_latex", Fieldtype: framework.FieldLong, Label: "Cover Letter LaTeX"},
				{Fieldname: "bibliography_bibtex", Fieldtype: framework.FieldLong, Label: "Bibliography BibTeX"},
				{Fieldname: "preamble_style", Fieldtype: framework.FieldSelect, Label: "Preamble Style", Options: "hanzocover\narxiv-standalone\nneurips\nicml\niclr\nieee\ncustom", Default: "hanzocover"},
				{Fieldname: "edition", Fieldtype: framework.FieldSelect, Label: "Edition", Options: "review-covered\narxiv-preprint\nboth", Default: "both"},
				{Fieldname: "pdf_artifact", Fieldtype: framework.FieldLink, Label: "PDF Artifact", Options: dtMedia.String()},
				{Fieldname: "preprint_pdf", Fieldtype: framework.FieldLink, Label: "Preprint PDF", Options: dtMedia.String()},
				{Fieldname: "compiled_pdf_sha256", Fieldtype: framework.FieldData, Label: "Compiled PDF SHA-256"},
				{Fieldname: "compile_status", Fieldtype: framework.FieldSelect, Label: "Compile Status", Options: "Pending\nCompiled\nFailed", Default: "Pending"},
				{Fieldname: "arxiv_id", Fieldtype: framework.FieldData, Label: "arXiv ID"},
				{Fieldname: "arxiv_category", Fieldtype: framework.FieldData, Label: "arXiv Category"},
				{Fieldname: "doi", Fieldtype: framework.FieldData, Label: "DOI"},
				{Fieldname: "hip_refs", Fieldtype: framework.FieldData, Label: "HIP References"},
				{Fieldname: "zoo_models", Fieldtype: framework.FieldData, Label: "Zoo Models"},
				{Fieldname: "track", Fieldtype: framework.FieldSelect, Label: "Track", Options: "architecture\nweight_only\nadaptive_zen8\nefficiency\nsafety\nsystems", Default: "architecture"},
				{Fieldname: "source_repo", Fieldtype: framework.FieldData, Label: "Source Repo"},
				{Fieldname: "source_path", Fieldtype: framework.FieldData, Label: "Source Path"},
				{Fieldname: "source_sha", Fieldtype: framework.FieldData, Label: "Source SHA"},
				{Fieldname: "tags", Fieldtype: framework.FieldData, Label: "Tags"},
				{Fieldname: "project", Fieldtype: framework.FieldData, Label: "Project"},
				{Fieldname: "channels", Fieldtype: framework.FieldData, Label: "Channels"},
				{Fieldname: "external_ids", Fieldtype: framework.FieldJSON, Label: "External IDs", ReadOnly: true},
			},
			Perms: contentPerms(),
		},
	}
}

const sampleBlogMDX = `---
title: "Introducing Zen 7 Mini"
description: "True ternary 1.75 bpw weights with native Apple MLX parity."
date: "2026-12-27"
author: "Hanzo Research"
tags: [zen7, ternary, mlx]
slug: "introducing-zen7-mini"
image: "https://s3.hanzo.ai/blog/zen7-mini.png"
---

# Introducing Zen 7 Mini

Zen 7 Mini quantizes directly from the canonical 16-bit BF16 master.
`

func TestBulkImportIdempotentAndSafeDefaults(t *testing.T) {
	const org = "hanzo"
	app := mountWithCMS(t, org)

	// Record any Zoo hook invocations — MUST stay 0 for Draft imports!
	var mu sync.Mutex
	var captured []ZooCitationClaim
	unreg := RegisterZooPublishHook(func(_ context.Context, _ string, c ZooCitationClaim) error {
		mu.Lock()
		captured = append(captured, c)
		mu.Unlock()
		return nil
	})
	t.Cleanup(unreg)

	// Unauthenticated request rejected 401.
	if code, _ := call(t, app, http.MethodPost, "/v1/content/import", org, "", map[string]any{
		"items": []map[string]any{{"kind": "blog_post", "raw_content": sampleBlogMDX}},
	}); code != http.StatusUnauthorized {
		t.Fatalf("forged import want 401, got %d", code)
	}

	batch := map[string]any{
		"items": []map[string]any{
			{
				"kind":        "blog_post",
				"source_repo": "https://git.hanzo.ai/hanzoai/blog",
				"source_path": "posts/zen7-mini.mdx",
				"source_sha":  "sha-blog-1",
				"raw_content": sampleBlogMDX,
				"zoo_models":  "zen7-mini-35b-a3b",
			},
			{
				"kind":                "latex_paper",
				"slug":                "zen7-hybrid-moe",
				"source_repo":         "https://git.hanzo.ai/hanzoai/papers",
				"source_path":         "zen7/main.tex",
				"source_sha":          "sha-paper-1",
				"raw_content":         sampleLatexPaper,
				"bibliography_bibtex": `@article{vaswani2017,title={Attention Is All You Need}}`,
				"zoo_models":          "zen7-35b-a3b,zen7-mini-35b-a3b",
				"track":               "weight_only",
				"hip_refs":            "HIP-0311",
			},
			{
				"kind":        "latex_paper",
				"slug":        "hostile-paper",
				"raw_content": `\documentclass{article}\begin{document}\write18{id}\end{document}`,
			},
		},
	}

	// First import: 2 imported (both Draft!), 1 hostile LaTeX rejected.
	code, body := req(t, app, http.MethodPost, "/v1/content/import", org, batch)
	if code != http.StatusOK {
		t.Fatalf("import #1 want 200, got %d (%s)", code, body)
	}
	var res1 ImportResult
	if err := json.Unmarshal(body, &res1); err != nil {
		t.Fatalf("decode import #1: %v", err)
	}
	if res1.Imported != 2 || res1.Updated != 0 || res1.Skipped != 0 || len(res1.Errors) != 1 {
		t.Fatalf("import #1 counts wrong: %+v", res1)
	}
	if res1.Items[0].Status != PaperStatusDraft || res1.Items[1].Status != PaperStatusDraft {
		t.Fatalf("default publish=false must stay Draft: %+v", res1.Items)
	}
	if res1.Items[0].AuthorID == "" || res1.Items[1].AuthorID == "" {
		t.Fatalf("expected auto-upserted cms.Author IDs: %+v", res1.Items)
	}
	mu.Lock()
	if len(captured) != 0 {
		t.Fatalf("Draft import must NEVER fire Zoo publish hook, got %+v", captured)
	}
	mu.Unlock()

	// Second import of identical valid items: 0 imported, 0 updated, 2 skipped (idempotent!).
	validOnly := map[string]any{"items": batch["items"].([]map[string]any)[:2]}
	code, body = req(t, app, http.MethodPost, "/v1/content/import", org, validOnly)
	if code != http.StatusOK {
		t.Fatalf("import #2 want 200, got %d (%s)", code, body)
	}
	var res2 ImportResult
	_ = json.Unmarshal(body, &res2)
	if res2.Imported != 0 || res2.Updated != 0 || res2.Skipped != 2 {
		t.Fatalf("idempotent re-import must skip unchanged items: %+v", res2)
	}

	// Verify authors were not duplicated.
	authors, err := framework.Search(context.Background(), org, DocTypeAuthor, nil, 50)
	if err != nil || len(authors) != 2 {
		t.Fatalf("expected exactly 2 deduplicated authors, got %d (err=%v)", len(authors), err)
	}

	// Third import with updated content: updates in place without duplicating!
	updatedItem := map[string]any{
		"items": []map[string]any{
			{
				"kind":        "blog_post",
				"slug":        "introducing-zen7-mini",
				"source_sha":  "sha-blog-2",
				"raw_content": strings.Replace(sampleBlogMDX, "1.75 bpw", "1.75 bpw (QAT)", 1),
				"zoo_models":  "zen7-mini-35b-a3b",
			},
		},
	}
	code, body = req(t, app, http.MethodPost, "/v1/content/import", org, updatedItem)
	if code != http.StatusOK {
		t.Fatalf("import #3 want 200, got %d (%s)", code, body)
	}
	var res3 ImportResult
	_ = json.Unmarshal(body, &res3)
	if res3.Updated != 1 || res3.Imported != 0 {
		t.Fatalf("expected 1 in-place update, got %+v", res3)
	}
}

func TestPaperLifecycleBoardPublishAndZooBridge(t *testing.T) {
	const org = "hanzo"
	app := mountWithCMS(t, org)

	var mu sync.Mutex
	var claims []ZooCitationClaim
	unreg := RegisterZooPublishHook(func(_ context.Context, _ string, c ZooCitationClaim) error {
		mu.Lock()
		claims = append(claims, c)
		mu.Unlock()
		return nil
	})
	t.Cleanup(unreg)

	// Import paper as Draft.
	code, body := req(t, app, http.MethodPost, "/v1/content/import", org, map[string]any{
		"items": []map[string]any{{
			"kind":        "latex_paper",
			"slug":        "zen7-report",
			"raw_content": sampleLatexPaper,
			"source_sha":  "abc123receipt",
			"zoo_models":  "zen7-35b-a3b,zen7-mini-35b-a3b",
			"track":       "weight_only",
			"doi":         "10.5555/hanzo.zen7",
		}},
	})
	if code != http.StatusOK {
		t.Fatalf("import paper: %d %s", code, body)
	}

	// Lifecycle endpoint includes Paper state graph.
	code, body = req(t, app, http.MethodGet, "/v1/content/lifecycle", org, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"In Review"`) {
		t.Fatalf("lifecycle must expose Paper states: %d %s", code, body)
	}

	// Board includes cms.Paper natively and filters by doctype=Paper & status=Draft.
	code, body = req(t, app, http.MethodGet, "/v1/content/board?doctype=Paper&status=Draft", org, nil)
	if code != http.StatusOK || !strings.Contains(string(body), "zen7-report") {
		t.Fatalf("board must list cms.Paper: %d %s", code, body)
	}

	tpath := "/v1/content/Paper/zen7-report/transition"

	// Illegal jump Draft → Published MUST fail 409 and NEVER fire Zoo hook!
	if code, b := req(t, app, http.MethodPost, tpath, org, map[string]any{"to": PaperStatusPublished}); code != http.StatusConflict {
		t.Fatalf("Draft→Published must be 409, got %d %s", code, b)
	}

	// Legal walk: Draft → In Review → Approved (still zero Zoo claims!).
	for _, step := range []string{PaperStatusInReview, PaperStatusApproved} {
		code, b := req(t, app, http.MethodPost, tpath, org, map[string]any{"to": step})
		if code != http.StatusOK {
			t.Fatalf("transition →%s want 200, got %d %s", step, code, b)
		}
		mu.Lock()
		if len(claims) != 0 {
			t.Fatalf("status %q must NOT dispatch Zoo claims, got %+v", step, claims)
		}
		mu.Unlock()
	}

	// Final transition Approved → Published dispatches verified Zoo claims ONCE per model!
	code, body = req(t, app, http.MethodPost, tpath, org, map[string]any{"to": PaperStatusPublished})
	if code != http.StatusOK {
		t.Fatalf("transition →Published want 200, got %d (%s)", code, body)
	}
	var tr TransitionResult
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("decode transition: %v", err)
	}
	if tr.To != PaperStatusPublished || tr.Zoo == nil || tr.Zoo.Status != "dispatched" || tr.Zoo.Dispatched != 2 {
		t.Fatalf("expected 2 dispatched Zoo claims on publish, got %+v (%s)", tr.Zoo, body)
	}
	mu.Lock()
	if len(claims) != 2 {
		t.Fatalf("hook should fire once per zoo_model (2), got %d: %+v", len(claims), claims)
	}
	c0 := claims[0]
	mu.Unlock()
	if c0.ID != "paper-zen7-report" || c0.Track != "weight_only" || c0.Value != "https://doi.org/10.5555/hanzo.zen7" ||
		c0.ReceiptRef != "abc123receipt" || c0.Endpoint != "/v1/zoo/models/zen7-35b-a3b/publish" {
		t.Fatalf("unexpected Zoo claim shape: %+v", c0)
	}

	// POST /v1/content/publish on Published Paper distributes to research channels cleanly.
	code, body = req(t, app, http.MethodPost, "/v1/content/publish", org, map[string]any{
		"doctype": "Paper",
		"name":    "zen7-report",
	})
	if code != http.StatusOK {
		t.Fatalf("publish Paper want 200, got %d (%s)", code, body)
	}
	var pr PublishResult
	_ = json.Unmarshal(body, &pr)
	if pr.Status != "distributed" || pr.ExternalIDs["papers.hanzo.ai"] != "https://papers.hanzo.ai/papers/zen7-report" {
		t.Fatalf("unexpected Paper publish result: %+v", pr)
	}

	// Explicit publish=true on blog_post import publishes and dispatches post-<slug> Zoo claim.
	code, body = req(t, app, http.MethodPost, "/v1/content/import", org, map[string]any{
		"items": []map[string]any{{
			"kind":        "blog_post",
			"raw_content": sampleBlogMDX,
			"zoo_models":  "zen7-mini-35b-a3b",
			"source_sha":  "blog-sha-99",
			"publish":     true,
		}},
	})
	if code != http.StatusOK {
		t.Fatalf("publish blog import want 200, got %d (%s)", code, body)
	}
	var impRes ImportResult
	_ = json.Unmarshal(body, &impRes)
	if impRes.Imported != 1 || impRes.Items[0].Status != PaperStatusPublished || impRes.Items[0].Zoo == nil || impRes.Items[0].Zoo.Dispatched != 1 {
		t.Fatalf("expected published blog_post with Zoo dispatch, got %+v", impRes)
	}
	if impRes.Items[0].Zoo.Claims[0].ID != "post-introducing-zen7-mini" {
		t.Fatalf("unexpected blog Zoo claim ID: %+v", impRes.Items[0].Zoo.Claims[0])
	}
}
