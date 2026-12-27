package content

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const reviewEditionLatex = `\documentclass[11pt]{article}
\usepackage{hanzocover}
\title{Zen 7: Hybrid Sparse Routing}
\author{Alice Researcher \and Bob Scientist}
\begin{document}
\begin{coverletter}
Confidential review cover letter for reviewers.
\end{coverletter}
\makehanzocover
\begin{abstract}
We present Zen 7 evaluated strictly on the weight\_only track with HMEM=OFF and TTT=OFF.
\end{abstract}
\section{Introduction}
Sparse expert routing improves efficiency \cite{vaswani2017}.
\bibliography{myrefs}
\end{document}`

func TestArxivPackageStandaloneAndTarGz(t *testing.T) {
	const org = "hanzo"
	app := mountWithCMS(t, org)

	// Unauthenticated request rejected 401.
	if code, _ := call(t, app, http.MethodPost, "/v1/content/arxiv/package", org, "", map[string]any{
		"latex_source":     reviewEditionLatex,
		"primary_category": "cs.LG",
	}); code != http.StatusUnauthorized {
		t.Fatalf("forged arxiv package want 401, got %d", code)
	}

	// Unsafe LaTeX fails closed 422.
	if code, _ := req(t, app, http.MethodPost, "/v1/content/arxiv/package", org, map[string]any{
		"latex_source":     `\documentclass{article}\begin{document}\write18{id}\end{document}`,
		"primary_category": "cs.LG",
	}); code != http.StatusUnprocessableEntity {
		t.Fatalf("unsafe arxiv latex want 422, got %d", code)
	}

	// Store a Paper in CMS and package it by slug with include_tar_gz=true.
	code, body := req(t, app, http.MethodPost, "/v1/content/import", org, map[string]any{
		"items": []map[string]any{{
			"kind":                "latex_paper",
			"slug":                "zen7-sparse",
			"raw_content":         reviewEditionLatex,
			"bibliography_bibtex": `@article{vaswani2017,title={Attention Is All You Need}}`,
			"track":               "weight_only",
			"arxiv_category":      "cs.LG",
		}},
	})
	if code != http.StatusOK {
		t.Fatalf("import paper: %d %s", code, body)
	}

	code, body = req(t, app, http.MethodPost, "/v1/content/arxiv/package", org, map[string]any{
		"slug":                 "zen7-sparse",
		"primary_category":     "cs.LG",
		"secondary_categories": []string{"cs.AI", "cs.CL"},
		"include_tar_gz":       true,
	})
	if code != http.StatusOK {
		t.Fatalf("arxiv package want 200, got %d (%s)", code, body)
	}
	var res ArxivPackageResult
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode arxiv package: %v", err)
	}
	if !res.ArxivReady {
		t.Fatalf("expected arxiv_ready=true, checks=%+v audit=%+v", res.Checks, res.Audit)
	}
	if len(res.Files) != 2 || res.Files[0] != "main.tex" || res.Files[1] != "references.bib" {
		t.Fatalf("unexpected files: %v", res.Files)
	}
	if strings.Contains(strings.ToLower(res.StandaloneLatex), "hanzocover") || strings.Contains(res.StandaloneLatex, "coverletter") {
		t.Fatalf("hanzocover/coverletter must be stripped: %s", res.StandaloneLatex)
	}
	if !strings.Contains(res.StandaloneLatex, `\pdfoutput=1`) {
		t.Fatalf("missing \\pdfoutput=1 in standalone latex: %s", res.StandaloneLatex)
	}
	if !strings.Contains(res.StandaloneLatex, `\bibliography{references}`) {
		t.Fatalf("expected rewritten \\bibliography{references}: %s", res.StandaloneLatex)
	}
	if res.TarGzBase64 == "" || len(res.TarGzSHA256) != 64 {
		t.Fatalf("expected tar_gz_base64 and 64-char sha256, got sha=%q", res.TarGzSHA256)
	}

	// Verify tarball unpacks cleanly to main.tex + references.bib.
	rawTarGz, err := base64.StdEncoding.DecodeString(res.TarGzBase64)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(rawTarGz))
	if err != nil {
		t.Fatalf("gzip open: %v", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	unpacked := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read: %v", err)
		}
		b, _ := io.ReadAll(tr)
		unpacked[hdr.Name] = string(b)
	}
	if _, ok := unpacked["main.tex"]; !ok {
		t.Fatalf("main.tex missing from tar.gz: %v", unpacked)
	}
	if !strings.Contains(unpacked["references.bib"], "vaswani2017") {
		t.Fatalf("references.bib missing citation: %v", unpacked)
	}

	// Invalid category or audit violation marks arxiv_ready=false.
	code, body = req(t, app, http.MethodPost, "/v1/content/arxiv/package", org, map[string]any{
		"latex_source":     strings.Replace(reviewEditionLatex, "weight\\_only", "Zen 6.5 with 192.168.1.9", 1),
		"primary_category": "invalid.CAT",
	})
	if code != http.StatusOK {
		t.Fatalf("arxiv check want 200 with arxiv_ready=false, got %d (%s)", code, body)
	}
	var bad ArxivPackageResult
	_ = json.Unmarshal(body, &bad)
	if bad.ArxivReady || bad.Audit.Passed {
		t.Fatalf("expected arxiv_ready=false and audit.passed=false, got %+v", bad)
	}
}
