package content

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const sampleLatexPaper = `\documentclass[11pt]{article}
\title{Zen 7: \textbf{Hybrid} Memory-Augmented MoE}
\author{Alice Researcher\thanks{Hanzo AI} \and Bob Scientist \\ Hanzo AI, Inc.}
\date{December 2026}
\begin{document}
\maketitle
\begin{abstract}
We introduce \textbf{Zen 7}, achieving $O(N)$ memory routing with $\alpha = 0.85$ across sparse experts.
\end{abstract}
\section{Introduction}\label{sec:intro}
Sparse routing builds on prior work \cite{vaswani2017,shazeer2017} and connects to Section~\ref{sec:method}.
Inline script check: <script>alert(1)</script> must be escaped.
\subsection{Routing Objective}\label{sec:method}
The gating objective satisfies:
\begin{equation}
\mathcal{L} = \sum_{i=1}^{N} p_i \log q_i
\end{equation}
Display check:
\[
E = mc^2
\]
\begin{itemize}
\item First contribution in \texttt{bf16}
\item Second contribution with \emph{paired} evaluation \cite{vaswani2017}
\end{itemize}
\end{document}`

func TestLatexRenderEndpointAndMetadata(t *testing.T) {
	app := mountContent(t)
	const org = "acme"

	// Unauthenticated request refused 401.
	if code, _ := call(t, app, http.MethodPost, "/v1/content/latex/render", org, "", map[string]any{
		"latex_source": sampleLatexPaper,
	}); code != http.StatusUnauthorized {
		t.Fatalf("forged latex render want 401, got %d", code)
	}

	// Empty latex_source refused 400.
	if code, _ := req(t, app, http.MethodPost, "/v1/content/latex/render", org, map[string]any{
		"latex_source": "   ",
	}); code != http.StatusBadRequest {
		t.Fatalf("empty latex_source want 400, got %d", code)
	}

	// Valid document renders metadata, outline, KaTeX math, escaped HTML.
	code, body := req(t, app, http.MethodPost, "/v1/content/latex/render", org, map[string]any{
		"latex_source": sampleLatexPaper,
	})
	if code != http.StatusOK {
		t.Fatalf("latex render want 200, got %d (%s)", code, body)
	}
	var res LatexRenderResult
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode latex render: %v (%s)", err, body)
	}
	if res.Title != "Zen 7: Hybrid Memory-Augmented MoE" {
		t.Errorf("title = %q", res.Title)
	}
	if len(res.Authors) != 2 || res.Authors[0] != "Alice Researcher" || res.Authors[1] != "Bob Scientist" {
		t.Errorf("authors = %#v", res.Authors)
	}
	if res.Date != "December 2026" {
		t.Errorf("date = %q", res.Date)
	}
	if !strings.Contains(res.Abstract, "Zen 7") {
		t.Errorf("abstract = %q", res.Abstract)
	}
	if len(res.Sections) != 2 || res.Sections[0].Level != 1 || res.Sections[1].Level != 2 {
		t.Errorf("sections = %#v", res.Sections)
	}
	if res.CitationCount != 2 {
		t.Errorf("citation_count = %d, want 2 (%v)", res.CitationCount, res.Citations)
	}
	if len(res.Labels) != 2 || len(res.Refs) != 1 || res.Refs[0] != "sec:method" {
		t.Errorf("labels=%v refs=%v", res.Labels, res.Refs)
	}
	if res.MathCount < 4 {
		t.Errorf("math_count = %d, want >= 4", res.MathCount)
	}
	if res.WordCount < 20 {
		t.Errorf("word_count = %d, want >= 20", res.WordCount)
	}
	if res.CompileStatus != "preview_only" {
		t.Errorf("compile_status = %q, want preview_only", res.CompileStatus)
	}
	if strings.Contains(res.PreviewHTML, "<script>") {
		t.Fatalf("XSS vulnerability: raw <script> survived preview_html: %s", res.PreviewHTML)
	}
	if !strings.Contains(res.PreviewHTML, "&lt;script&gt;") {
		t.Errorf("expected escaped script text in preview_html: %s", res.PreviewHTML)
	}
	if !strings.Contains(res.PreviewHTML, `\[E = mc^2\]`) || !strings.Contains(res.PreviewHTML, `\(O(N)\)`) {
		t.Errorf("expected KaTeX/MathJax math delimiters in preview_html: %s", res.PreviewHTML)
	}
}

func TestLatexSafetyBlocksDangerousDirectives(t *testing.T) {
	app := mountContent(t)
	const org = "acme"

	hostile := []struct {
		name string
		src  string
	}{
		{"write18", `\documentclass{article}\begin{document}\write18{id}\end{document}`},
		{"immediate-write", `\immediate\write18{cat /etc/passwd}`},
		{"immediate-write-stream", `\immediate\write0{pwn}`},
		{"input-etc", `\input{/etc/passwd}`},
		{"include-traversal", `\include{../../etc/shadow}`},
		{"input-pipe", `\input{|"uname -a"}`},
		{"openin", `\openin1=/etc/passwd`},
		{"openout", `\openout1=evil.sh`},
		{"directlua", `\directlua{os.execute("id")}`},
		{"catcode", `\catcode64=11`},
		{"line-continuation-bypass", "\\write%\n18{id}"},
	}

	for _, tc := range hostile {
		t.Run(tc.name, func(t *testing.T) {
			code, body := req(t, app, http.MethodPost, "/v1/content/latex/render", org, map[string]any{
				"latex_source": tc.src,
			})
			if code != http.StatusUnprocessableEntity {
				t.Fatalf("%s: want fail-closed 422, got %d (%s)", tc.name, code, body)
			}
		})
	}
}

func TestLatexCompileGracefulPreviewOnlyWhenTectonicMissing(t *testing.T) {
	app := mountContent(t)
	const org = "acme"

	orig := tectonicBinary
	tectonicBinary = "nonexistent-tectonic-binary-for-test"
	t.Cleanup(func() { tectonicBinary = orig })

	code, body := req(t, app, http.MethodPost, "/v1/content/latex/render", org, map[string]any{
		"latex_source":   sampleLatexPaper,
		"preamble_style": "hanzocover",
		"compile_pdf":    true,
	})
	if code != http.StatusOK {
		t.Fatalf("compile_pdf without tectonic must degrade gracefully to 200 preview_only, got %d (%s)", code, body)
	}
	var res LatexRenderResult
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.CompileStatus != "preview_only" || res.PreviewHTML == "" {
		t.Fatalf("unexpected fallback result: %+v", res)
	}
}
