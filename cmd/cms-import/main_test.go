package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestScanDirsAndPostBatch(t *testing.T) {
	tmp := t.TempDir()
	blogDir := filepath.Join(tmp, "blog")
	papersDir := filepath.Join(tmp, "papers", "zen7")
	if err := os.MkdirAll(blogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(papersDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(blogDir, "hello.mdx"), []byte("---\ntitle: Hello\n---\nBody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(papersDir, "main.tex"), []byte(`\documentclass{article}\title{Zen 7}\begin{document}Hi\end{document}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(papersDir, "refs.bib"), []byte(`@article{a,title={A}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(papersDir, "cover_letter.tex"), []byte(`Cover letter`), 0o600); err != nil {
		t.Fatal(err)
	}

	blogs, err := scanBlogDir(blogDir, "https://git.hanzo.ai/hanzoai/blog", "", "", false)
	if err != nil || len(blogs) != 1 || blogs[0].Kind != "blog_post" || blogs[0].Publish {
		t.Fatalf("scanBlogDir = %+v, err=%v", blogs, err)
	}

	papers, err := scanPapersDir(filepath.Join(tmp, "papers"), "https://git.hanzo.ai/hanzoai/papers", "", "zen7-35b-a3b", false)
	if err != nil || len(papers) != 1 || papers[0].Kind != "latex_paper" || papers[0].BibliographyBibtex == "" || papers[0].CoverLetterLatex == "" {
		t.Fatalf("scanPapersDir = %+v, err=%v", papers, err)
	}

	var gotAuth string
	var gotReq importRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(importResponse{Imported: len(gotReq.Items)})
	}))
	defer srv.Close()

	resp, err := postBatch(srv.Client(), srv.URL+"/v1/content/import", "tok-test", "hanzo", importRequest{
		Items:  append(blogs, papers...),
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("postBatch: %v", err)
	}
	if gotAuth != "Bearer tok-test" || !gotReq.DryRun || resp.Imported != 2 {
		t.Fatalf("unexpected batch round-trip: auth=%q req=%+v resp=%+v", gotAuth, gotReq, resp)
	}
}
