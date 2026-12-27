package cms

import (
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/harness/planetest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestPaperDocTypeSpec(t *testing.T) {
	var found *framework.DocType
	for _, dt := range DocTypes() {
		if dt.Name == "Paper" {
			cp := dt
			found = &cp
			break
		}
	}
	if found == nil {
		t.Fatal("missing CMS DocType Paper")
	}
	if found.Module != Module || found.Autoname != "field:slug" || found.TitleField != "title" {
		t.Fatalf("unexpected Paper header: %+v", found)
	}

	checks := []struct {
		name string
		typ  string
		opts string
		def  string
		reqd bool
		uniq bool
	}{
		{"title", framework.FieldData, "", "", true, false},
		{"slug", framework.FieldData, "", "", true, true},
		{"status", framework.FieldSelect, "Draft\nIn Review\nApproved\nPublished", "Draft", false, false},
		{"author", framework.FieldLink, dtAuthor.String(), "", false, false},
		{"co_authors", framework.FieldSmall, "", "", false, false},
		{"published_at", framework.FieldDatetime, "", "", false, false},
		{"abstract", framework.FieldText, "", "", false, false},
		{"latex_source", framework.FieldLong, "", "", false, false},
		{"cover_letter_latex", framework.FieldLong, "", "", false, false},
		{"bibliography_bibtex", framework.FieldLong, "", "", false, false},
		{"preamble_style", framework.FieldSelect, "hanzocover\narxiv-standalone\nneurips\nicml\niclr\nieee\ncustom", "hanzocover", false, false},
		{"edition", framework.FieldSelect, "review-covered\narxiv-preprint\nboth", "both", false, false},
		{"pdf_artifact", framework.FieldLink, dtMedia.String(), "", false, false},
		{"preprint_pdf", framework.FieldLink, dtMedia.String(), "", false, false},
		{"compiled_pdf_sha256", framework.FieldData, "", "", false, false},
		{"compile_status", framework.FieldSelect, "Pending\nCompiled\nFailed", "Pending", false, false},
		{"arxiv_id", framework.FieldData, "", "", false, false},
		{"doi", framework.FieldData, "", "", false, false},
		{"hip_refs", framework.FieldData, "", "", false, false},
		{"zoo_models", framework.FieldData, "", "", false, false},
		{"track", framework.FieldSelect, "architecture\nweight_only\nadaptive_zen8\nefficiency\nsafety\nsystems", "architecture", false, false},
		{"source_repo", framework.FieldData, "", "", false, false},
		{"source_path", framework.FieldData, "", "", false, false},
		{"source_sha", framework.FieldData, "", "", false, false},
		{"tags", framework.FieldData, "", "", false, false},
	}
	for _, tc := range checks {
		f, ok := fieldOf(*found, tc.name)
		if !ok {
			t.Fatalf("Paper missing field %q", tc.name)
		}
		if f.Fieldtype != tc.typ {
			t.Errorf("Paper.%s fieldtype = %q, want %q", tc.name, f.Fieldtype, tc.typ)
		}
		if tc.opts != "" && f.Options != tc.opts {
			t.Errorf("Paper.%s options = %q, want %q", tc.name, f.Options, tc.opts)
		}
		if tc.def != "" && f.Default != tc.def {
			t.Errorf("Paper.%s default = %q, want %q", tc.name, f.Default, tc.def)
		}
		if f.Reqd != tc.reqd {
			t.Errorf("Paper.%s reqd = %v, want %v", tc.name, f.Reqd, tc.reqd)
		}
		if f.Unique != tc.uniq {
			t.Errorf("Paper.%s unique = %v, want %v", tc.name, f.Unique, tc.uniq)
		}
	}

	// Verify RoleContentEditor has full editorial rights (same RBAC as Post/Article).
	var hasEditor bool
	for _, p := range found.Perms {
		if p.Role == RoleContentEditor && p.Read && p.Write && p.Create && p.Delete {
			hasEditor = true
		}
	}
	if !hasEditor {
		t.Fatalf("Paper must grant %q read/write/create/delete, got %+v", RoleContentEditor, found.Perms)
	}
}

func TestPaperInstallAndRoundTrip(t *testing.T) {
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	planetest.Manager(t)
	planetest.Entitled(t, func(_, product string) bool { return product == Module })
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := framework.Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("mount framework: %v", err)
	}
	t.Cleanup(func() { _ = framework.Shutdown() })
	const org = "research"

	if code, body := call(t, app, http.MethodPost, "/v1/framework/modules/cms/install", org, nil); code != http.StatusOK {
		t.Fatalf("install cms want 200, got %d (%s)", code, body)
	}

	// Author + Media records for Link integrity.
	code, body := call(t, app, http.MethodPost, "/v1/framework/"+dtAuthor.String(), org, map[string]any{"name": "Zen Research Team"})
	if code != http.StatusCreated {
		t.Fatalf("create author want 201, got %d (%s)", code, body)
	}
	var author map[string]any
	_ = json.Unmarshal(body, &author)
	authorID, _ := author["name"].(string)

	code, body = call(t, app, http.MethodPost, "/v1/framework/"+dtMedia.String(), org, map[string]any{
		"title": "zen7-paper.pdf", "file": "https://s3.hanzo.ai/papers/zen7.pdf", "mime": "application/pdf",
	})
	if code != http.StatusCreated {
		t.Fatalf("create media want 201, got %d (%s)", code, body)
	}
	var media map[string]any
	_ = json.Unmarshal(body, &media)
	mediaID, _ := media["name"].(string)

	// Create Paper linked to Author and Media; verify defaults and autoname=field:slug.
	code, body = call(t, app, http.MethodPost, "/v1/framework/"+dtPaper.String(), org, map[string]any{
		"title":        "Zen 7: Hybrid Memory-Augmented MoE",
		"slug":         "zen7-hybrid-moe",
		"author":       authorID,
		"pdf_artifact": mediaID,
		"latex_source": `\documentclass{article}\begin{document}Hello $E=mc^2$\end{document}`,
		"zoo_models":   "zen7-35b-a3b,zen7-mini-35b-a3b",
		"hip_refs":     "HIP-0311",
		"source_repo":  "https://git.hanzo.ai/hanzoai/papers",
	})
	if code != http.StatusCreated {
		t.Fatalf("create paper want 201, got %d (%s)", code, body)
	}
	var p map[string]any
	_ = json.Unmarshal(body, &p)
	if p["name"] != "zen7-hybrid-moe" || p["status"] != "Draft" || p["preamble_style"] != "hanzocover" ||
		p["edition"] != "both" || p["compile_status"] != "Pending" || p["track"] != "architecture" {
		t.Fatalf("unexpected paper defaults: %s", body)
	}

	// Duplicate slug fails closed (400 unique-field validation error).
	if code, _ := call(t, app, http.MethodPost, "/v1/framework/"+dtPaper.String(), org, map[string]any{
		"title": "Duplicate", "slug": "zen7-hybrid-moe",
	}); code != http.StatusBadRequest && code != http.StatusConflict {
		t.Fatalf("duplicate paper slug want 400/409, got %d", code)
	}

	// Dangling pdf_artifact link fails closed (422).
	if code, _ := call(t, app, http.MethodPost, "/v1/framework/"+dtPaper.String(), org, map[string]any{
		"title": "Bad Media", "slug": "bad-media", "pdf_artifact": "missing-media",
	}); code != http.StatusUnprocessableEntity {
		t.Fatalf("dangling pdf_artifact link want 422, got %d", code)
	}
}
