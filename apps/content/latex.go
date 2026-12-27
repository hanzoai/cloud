package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// latex.go implements native LaTeX safety validation, metadata extraction,
// sanitized HTML/KaTeX preview rendering, and optional sandboxed tectonic PDF
// compilation behind POST /v1/content/latex/render.

const (
	maxLatexBytes       = 2 << 20 // 2 MiB safety ceiling per render request
	latexCompileTimeout = 30 * time.Second
)

// tectonicBinary names the LaTeX compiler binary looked up on PATH; overridable
// in tests to verify both installed and preview_only fallback behavior.
var tectonicBinary = "tectonic"

// errUnsafeLatex marks a fail-closed safety violation (HTTP 422).
var errUnsafeLatex = errors.New("content: unsafe LaTeX directive blocked")

// LatexRenderInput is the request payload for POST /v1/content/latex/render.
type LatexRenderInput struct {
	// LatexSource is the raw LaTeX document or fragment to validate, parse, and
	// render into a sanitized HTML preview. Required.
	LatexSource string `json:"latex_source"`
	// BibliographyBibtex is optional BibTeX (.bib) citation entries bundled when
	// compiling to PDF.
	BibliographyBibtex string `json:"bibliography_bibtex,omitempty"`
	// CoverLetterLatex is an optional one-page white-on-black Hanzo review cover
	// letter prepended when preamble_style is hanzocover.
	CoverLetterLatex string `json:"cover_letter_latex,omitempty"`
	// PreambleStyle selects the compilation wrapper style: hanzocover,
	// arxiv-standalone, neurips, icml, iclr, ieee, or custom.
	PreambleStyle string `json:"preamble_style,omitempty"`
	// CompilePDF requests optional sandboxed tectonic PDF compilation alongside
	// the HTML preview. Falls back cleanly to compile_status "preview_only" when
	// tectonic is not installed on the host.
	CompilePDF bool `json:"compile_pdf,omitempty"`
}

// LatexSection is one heading extracted from the LaTeX outline.
type LatexSection struct {
	// Level is the heading depth: 1 for section, 2 for subsection, 3 for subsubsection.
	Level int `json:"level"`
	// Title is the plain-text heading title with inline macros stripped.
	Title string `json:"title"`
	// Anchor is the URL-safe slug anchor emitted on the HTML heading element.
	Anchor string `json:"anchor"`
}

// LatexRenderResult is the validated metadata, sanitized HTML preview, and
// optional compiled PDF output from POST /v1/content/latex/render.
type LatexRenderResult struct {
	// Title is the extracted \title{...} value, if present.
	Title string `json:"title,omitempty"`
	// Authors is the extracted \author{...} list split on \and.
	Authors []string `json:"authors,omitempty"`
	// Date is the extracted \date{...} value, if present.
	Date string `json:"date,omitempty"`
	// Abstract is the extracted \begin{abstract}...\end{abstract} text.
	Abstract string `json:"abstract,omitempty"`
	// Sections is the ordered outline of \section, \subsection, and \subsubsection headings.
	Sections []LatexSection `json:"sections,omitempty"`
	// Citations is the deduplicated list of citation keys referenced via \cite{...}.
	Citations []string `json:"citations,omitempty"`
	// CitationCount is the number of unique citation keys referenced in the document.
	CitationCount int `json:"citation_count"`
	// Labels is the deduplicated list of \label{...} anchors declared in the document.
	Labels []string `json:"labels,omitempty"`
	// Refs is the deduplicated list of \ref{...} and \eqref{...} targets referenced.
	Refs []string `json:"refs,omitempty"`
	// MathCount is the number of inline and display math blocks preserved for KaTeX/MathJax.
	MathCount int `json:"math_count"`
	// WordCount is the approximate prose word count excluding preamble and comments.
	WordCount int `json:"word_count"`
	// PreviewHTML is the sanitized HTML preview with KaTeX/MathJax-compatible math delimiters.
	PreviewHTML string `json:"preview_html"`
	// CompileStatus is "preview_only" (no PDF requested or tectonic absent),
	// "compiled" (PDF built cleanly), or "failed" (tectonic reported an error).
	CompileStatus string `json:"compile_status"`
	// Compiler names the compiler binary used ("tectonic") when compilation ran.
	Compiler string `json:"compiler,omitempty"`
	// CompileNote provides a short diagnostic message when compilation was skipped or failed.
	CompileNote string `json:"compile_note,omitempty"`
	// PDFBase64 is the base64-encoded compiled PDF when compile_status is "compiled".
	PDFBase64 string `json:"pdf_base64,omitempty"`
	// PDFSHA256 is the lowercase hex SHA-256 digest of the compiled PDF bytes.
	PDFSHA256 string `json:"pdf_sha256,omitempty"`
}

// PostLatexRender validates a LaTeX manuscript for safety (fail-closed 422 on
// shell-escape or filesystem-traversal primitives), extracts structured metadata
// and outline, produces a sanitized KaTeX/MathJax-ready HTML preview, and
// optionally compiles a sandboxed PDF with tectonic when installed.
func (o contentOps) postLatexRender(ctx context.Context, in *LatexRenderInput) (*LatexRenderResult, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.LatexSource) == "" {
		return nil, zip.ErrBadRequest("latex_source is required")
	}
	res, err := RenderLatex(ctx, *in)
	if err != nil {
		if errors.Is(err, errUnsafeLatex) {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "%v", err)
		}
		return nil, zip.ErrBadRequest(err.Error())
	}
	return &res, nil
}

// unsafeLatexRules blocks shell execution, arbitrary file I/O, path traversal,
// and Lua/TeX escape hatches before any parsing or compilation runs.
// Note: TeX control sequence names are letters-only, so boundaries use (?:[^a-zA-Z]|$)
// rather than \b (which would miss \write0, \openin1, \catcode64).
var unsafeLatexRules = []struct {
	name string
	re   *regexp.Regexp
}{
	{`write18`, regexp.MustCompile(`(?i)\\write\s*18(?:[^0-9]|$)`)},
	{`immediate\write`, regexp.MustCompile(`(?i)\\immediate\s*\\write(?:[^a-zA-Z]|$)`)},
	{`openin/openout`, regexp.MustCompile(`(?i)\\(?:openin|openout|closein|closeout)(?:[^a-zA-Z]|$)`)},
	{`read-stream`, regexp.MustCompile(`(?i)\\(?:read|readline)\s*\\`)},
	{`shell-escape`, regexp.MustCompile(`(?i)\\(?:pdfshellescape|ShellEscape|directlua|latelua|luaexec|luadirect)(?:[^a-zA-Z]|$)`)},
	{`catcode`, regexp.MustCompile(`(?i)\\catcode(?:[^a-zA-Z]|$)`)},
	{`input-pipe`, regexp.MustCompile(`(?i)\\(?:input|include)\s*\{?\s*\|`)},
	{`input-abs-path`, regexp.MustCompile(`(?i)\\(?:input|include|verbatiminput|lstinputlisting|includegraphics)\s*(?:\[[^\]]*\])?\s*\{\s*(?:/|~|[a-zA-Z]:[\\/])`)},
	{`input-traversal`, regexp.MustCompile(`(?i)\\(?:input|include|verbatiminput|lstinputlisting|includegraphics)\s*(?:\[[^\]]*\])?\s*\{[^}]*\.\.[/\\]`)},
	{`input-bare-abs`, regexp.MustCompile(`(?i)\\(?:input|include)\s+(?:/|~|\.\.[/\\]|[a-zA-Z]:[\\/])`)},
}

// ValidateLatexSafety fails closed if src exceeds size bounds or contains any
// disallowed shell-escape, file I/O, or path-traversal directive.
func ValidateLatexSafety(src string) error {
	if len(src) > maxLatexBytes {
		return fmt.Errorf("%w: input exceeds %d bytes", errUnsafeLatex, maxLatexBytes)
	}
	// Inspect both raw source and comment-stripped source so tricks using % line
	// continuations cannot split tokens past detection.
	joined := joinLatexLineContinuations(src)
	for _, rule := range unsafeLatexRules {
		if rule.re.MatchString(src) || rule.re.MatchString(joined) {
			return fmt.Errorf("%w: %s", errUnsafeLatex, rule.name)
		}
	}
	return nil
}

var lineContinuationRe = regexp.MustCompile(`(?m)%[^\n]*\r?\n[ \t]*`)

func joinLatexLineContinuations(src string) string {
	return lineContinuationRe.ReplaceAllString(src, "")
}

// RenderLatex validates, parses, renders sanitized preview HTML, and optionally
// compiles a LaTeX document via sandboxed tectonic.
func RenderLatex(ctx context.Context, in LatexRenderInput) (LatexRenderResult, error) {
	if err := ValidateLatexSafety(in.LatexSource); err != nil {
		return LatexRenderResult{}, err
	}
	if strings.TrimSpace(in.CoverLetterLatex) != "" {
		if err := ValidateLatexSafety(in.CoverLetterLatex); err != nil {
			return LatexRenderResult{}, err
		}
	}
	if len(in.BibliographyBibtex) > maxLatexBytes {
		return LatexRenderResult{}, fmt.Errorf("%w: bibliography exceeds %d bytes", errUnsafeLatex, maxLatexBytes)
	}

	parsed := ParseLatex(in.LatexSource)
	res := LatexRenderResult{
		Title:         parsed.Title,
		Authors:       parsed.Authors,
		Date:          parsed.Date,
		Abstract:      parsed.Abstract,
		Sections:      parsed.Sections,
		Citations:     parsed.Citations,
		CitationCount: len(parsed.Citations),
		Labels:        parsed.Labels,
		Refs:          parsed.Refs,
		MathCount:     parsed.MathCount,
		WordCount:     parsed.WordCount,
		PreviewHTML:   parsed.PreviewHTML,
		CompileStatus: "preview_only",
	}

	if !in.CompilePDF {
		return res, nil
	}

	pdfBytes, compiler, note, status := compileLatexSandboxed(ctx, in)
	res.CompileStatus = status
	res.Compiler = compiler
	res.CompileNote = note
	if status == "compiled" && len(pdfBytes) > 0 {
		sum := sha256.Sum256(pdfBytes)
		res.PDFSHA256 = hex.EncodeToString(sum[:])
		res.PDFBase64 = base64.StdEncoding.EncodeToString(pdfBytes)
	}
	return res, nil
}

// ParsedLatex holds structured metadata and sanitized HTML preview extracted
// from a LaTeX source document.
type ParsedLatex struct {
	Title       string
	Authors     []string
	Date        string
	Abstract    string
	Sections    []LatexSection
	Citations   []string
	Labels      []string
	Refs        []string
	MathCount   int
	WordCount   int
	PreviewHTML string
}

var (
	reAbstractEnv = regexp.MustCompile(`(?s)\\begin\{abstract\}(.*?)\\end\{abstract\}`)
	reDocEnv      = regexp.MustCompile(`(?s)\\begin\{document\}(.*?)\\end\{document\}`)
	reCiteCmd     = regexp.MustCompile(`\\cite[a-zA-Z*]*\s*(?:\[[^\]]*\]\s*)*\{([^}]*)\}`)
	reLabelCmd    = regexp.MustCompile(`\\label\s*\{([^}]*)\}`)
	reRefCmd      = regexp.MustCompile(`\\(?:eq|page|auto|c|C)?ref\s*\{([^}]*)\}`)
	reHeadingCmd  = regexp.MustCompile(`\\(sub)?(sub)?section\*?\s*(?:\[[^\]]*\]\s*)?\{`)
	reMathBlocks  = []*regexp.Regexp{
		regexp.MustCompile(`(?s)\\begin\{equation\*?\}(.*?)\\end\{equation\*?\}`),
		regexp.MustCompile(`(?s)\\begin\{align\*?\}(.*?)\\end\{align\*?\}`),
		regexp.MustCompile(`(?s)\\begin\{gather\*?\}(.*?)\\end\{gather\*?\}`),
		regexp.MustCompile(`(?s)\\begin\{multline\*?\}(.*?)\\end\{multline\*?\}`),
		regexp.MustCompile(`(?s)\\\[(.*?)\\\]`),
		regexp.MustCompile(`(?s)\$\$(.+?)\$\$`),
		regexp.MustCompile(`(?s)\\\((.*?)\\\)`),
		regexp.MustCompile(`(?s)(?:^|[^\\])\$([^$\n]+?)\$`),
	}
)

// ParseLatex extracts metadata, outline, citations, labels, refs, math/word
// counts, and a sanitized KaTeX/MathJax-ready HTML preview from src.
func ParseLatex(src string) ParsedLatex {
	clean := stripLatexComments(src)
	out := ParsedLatex{}

	if rawTitle, ok := extractMacroArg(clean, "title"); ok {
		out.Title = cleanLatexInlineText(rawTitle)
	}
	if rawAuthor, ok := extractMacroArg(clean, "author"); ok {
		out.Authors = parseLatexAuthors(rawAuthor)
	}
	if rawDate, ok := extractMacroArg(clean, "date"); ok {
		out.Date = cleanLatexInlineText(rawDate)
	}
	if m := reAbstractEnv.FindStringSubmatch(clean); len(m) == 2 {
		out.Abstract = cleanLatexInlineText(m[1])
	}

	body := clean
	if m := reDocEnv.FindStringSubmatch(clean); len(m) == 2 {
		body = m[1]
	}

	out.Citations = extractUniqueKeys(reCiteCmd, body, true)
	out.Labels = extractUniqueKeys(reLabelCmd, body, false)
	out.Refs = extractUniqueKeys(reRefCmd, body, false)
	out.Sections = extractLatexSections(body)
	out.PreviewHTML, out.MathCount = renderLatexPreviewHTML(out, body)
	out.WordCount = countLatexWords(body)
	return out
}

// stripLatexComments removes unescaped % comments line by line.
func stripLatexComments(src string) string {
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		for j := 0; j < len(line); j++ {
			if line[j] == '\\' {
				j++
				continue
			}
			if line[j] == '%' {
				lines[i] = line[:j]
				break
			}
		}
	}
	return strings.Join(lines, "\n")
}

// extractMacroArg extracts the balanced {...} argument of \name[...]{...}.
func extractMacroArg(src, name string) (string, bool) {
	needle := `\` + name
	idx := 0
	for {
		pos := strings.Index(src[idx:], needle)
		if pos < 0 {
			return "", false
		}
		abs := idx + pos + len(needle)
		// Ensure exact macro boundary (next char not an ASCII letter).
		if abs < len(src) && isASCIILetter(src[abs]) {
			idx = abs
			continue
		}
		// Skip optional star and whitespace and [...] optional argument.
		p := abs
		if p < len(src) && src[p] == '*' {
			p++
		}
		for p < len(src) && (src[p] == ' ' || src[p] == '\t' || src[p] == '\r' || src[p] == '\n') {
			p++
		}
		if p < len(src) && src[p] == '[' {
			end := findMatchingDelim(src, p, '[', ']')
			if end < 0 {
				return "", false
			}
			p = end + 1
			for p < len(src) && (src[p] == ' ' || src[p] == '\t' || src[p] == '\r' || src[p] == '\n') {
				p++
			}
		}
		if p < len(src) && src[p] == '{' {
			end := findMatchingDelim(src, p, '{', '}')
			if end >= 0 {
				return src[p+1 : end], true
			}
		}
		idx = abs
	}
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func findMatchingDelim(s string, openIdx int, openCh, closeCh byte) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == openCh {
			depth++
		} else if s[i] == closeCh {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

var reThanks = regexp.MustCompile(`(?s)\\(thanks|footnote|affil|email|orcid)\s*\{[^}]*\}`)

func parseLatexAuthors(raw string) []string {
	cleaned := reThanks.ReplaceAllString(raw, "")
	parts := regexp.MustCompile(`\\and\b`).Split(cleaned, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		// Often authors put affiliation after \\ on the same \author block.
		if idx := strings.Index(p, `\\`); idx >= 0 {
			p = p[:idx]
		}
		name := cleanLatexInlineText(p)
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func extractUniqueKeys(re *regexp.Regexp, src string, splitComma bool) []string {
	matches := re.FindAllStringSubmatch(src, -1)
	seen := make(map[string]bool)
	var out []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		parts := []string{m[1]}
		if splitComma {
			parts = strings.Split(m[1], ",")
		}
		for _, p := range parts {
			k := strings.TrimSpace(p)
			if k != "" && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

func extractLatexSections(body string) []LatexSection {
	locs := reHeadingCmd.FindAllStringSubmatchIndex(body, -1)
	sections := make([]LatexSection, 0, len(locs))
	for _, loc := range locs {
		openBrace := loc[1] - 1
		endBrace := findMatchingDelim(body, openBrace, '{', '}')
		if endBrace < 0 {
			continue
		}
		level := 1
		if loc[2] >= 0 {
			level++
		}
		if loc[4] >= 0 {
			level++
		}
		title := cleanLatexInlineText(body[openBrace+1 : endBrace])
		if title == "" {
			continue
		}
		sections = append(sections, LatexSection{
			Level:  level,
			Title:  title,
			Anchor: slugify(title),
		})
	}
	return sections
}

var (
	reInlineCmd    = regexp.MustCompile(`\\(?:textbf|textit|emph|texttt|textsc|textrm|underline|mathrm|mathbf|mathit)\s*\{([^{}]*)\}`)
	reStripCmd     = regexp.MustCompile(`\\[a-zA-Z@]+\*?(?:\[[^\]]*\])?`)
	reMultiSpace   = regexp.MustCompile(`\s+`)
	reItemizeEnv   = regexp.MustCompile(`(?s)\\begin\{itemize\}(.*?)\\end\{itemize\}`)
	reEnumerateEnv = regexp.MustCompile(`(?s)\\begin\{enumerate\}(.*?)\\end\{enumerate\}`)
	reMakeTitle    = regexp.MustCompile(`\\(maketitle|tableofcontents|newpage|clearpage|pagebreak|noindent)\b`)
	reBibCmd       = regexp.MustCompile(`\\(bibliography|bibliographystyle)\s*\{[^}]*\}`)
)

func cleanLatexInlineText(s string) string {
	// Unwrap nested formatting commands up to 4 levels deep.
	for range 4 {
		next := reInlineCmd.ReplaceAllString(s, "$1")
		if next == s {
			break
		}
		s = next
	}
	s = strings.ReplaceAll(s, `\\`, " ")
	s = strings.ReplaceAll(s, `~`, " ")
	s = strings.ReplaceAll(s, `\&`, "&")
	s = strings.ReplaceAll(s, `\%`, "%")
	s = strings.ReplaceAll(s, `\_`, "_")
	s = reStripCmd.ReplaceAllString(s, "")
	s = strings.NewReplacer("{", "", "}", "").Replace(s)
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(s, " "))
}

func renderLatexPreviewHTML(meta ParsedLatex, body string) (string, int) {
	// Capture raw abstract before stripping so inline math inside the abstract
	// is counted and rendered with KaTeX/MathJax delimiters too.
	rawAbstract := ""
	if m := reAbstractEnv.FindStringSubmatch(body); len(m) == 2 {
		rawAbstract = strings.TrimSpace(m[1])
	}
	work := reAbstractEnv.ReplaceAllString(body, "")
	work = reMakeTitle.ReplaceAllString(work, "")
	work = reBibCmd.ReplaceAllString(work, "")

	// Extract and protect math expressions BEFORE HTML escaping so KaTeX/MathJax
	// delimiters survive untouched while all user text is strictly HTML-escaped.
	type mathSlot struct {
		token   string
		display bool
		inner   string
	}
	var slots []mathSlot
	addSlot := func(display bool, inner string) string {
		tok := fmt.Sprintf("HANZOMATHSLOT%dEND", len(slots))
		slots = append(slots, mathSlot{token: tok, display: display, inner: strings.TrimSpace(inner)})
		return tok
	}
	protectMath := func(in string) string {
		for _, re := range reMathBlocks[:4] {
			in = re.ReplaceAllStringFunc(in, func(m string) string {
				return "\n\n" + addSlot(true, m) + "\n\n"
			})
		}
		in = reMathBlocks[4].ReplaceAllStringFunc(in, func(m string) string {
			sub := reMathBlocks[4].FindStringSubmatch(m)
			return "\n\n" + addSlot(true, sub[1]) + "\n\n"
		})
		in = reMathBlocks[5].ReplaceAllStringFunc(in, func(m string) string {
			sub := reMathBlocks[5].FindStringSubmatch(m)
			return "\n\n" + addSlot(true, sub[1]) + "\n\n"
		})
		in = reMathBlocks[6].ReplaceAllStringFunc(in, func(m string) string {
			sub := reMathBlocks[6].FindStringSubmatch(m)
			return addSlot(false, sub[1])
		})
		in = reMathBlocks[7].ReplaceAllStringFunc(in, func(m string) string {
			prefix := ""
			if !strings.HasPrefix(m, "$") {
				prefix = m[:1]
				m = m[1:]
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(m, "$"), "$")
			return prefix + addSlot(false, inner)
		})
		return in
	}

	absProtected := ""
	if rawAbstract != "" {
		absProtected = formatInlineHTML(html.EscapeString(protectMath(rawAbstract)))
	}
	work = protectMath(work)

	// Escape ALL raw HTML in the remaining LaTeX body (XSS-proof).
	safe := html.EscapeString(work)

	// Convert headings with balanced braces.
	safe = replaceLatexHeadingsHTML(safe)

	// Convert itemize / enumerate lists.
	renderList := func(re *regexp.Regexp, tag string) {
		safe = re.ReplaceAllStringFunc(safe, func(m string) string {
			sub := re.FindStringSubmatch(m)
			items := regexp.MustCompile(`\\item\b`).Split(sub[1], -1)
			var b strings.Builder
			b.WriteString("\n\n<" + tag + ">")
			for _, it := range items {
				it = strings.TrimSpace(it)
				if it == "" {
					continue
				}
				b.WriteString("<li>" + formatInlineHTML(it) + "</li>")
			}
			b.WriteString("</" + tag + ">\n\n")
			return b.String()
		})
	}
	renderList(reItemizeEnv, "ul")
	renderList(reEnumerateEnv, "ol")

	// Format inline macros, citations, labels, and refs.
	safe = formatInlineHTML(safe)

	// Wrap paragraphs cleanly.
	var out strings.Builder
	out.WriteString(`<article class="latex-preview">`)
	if meta.Title != "" || len(meta.Authors) > 0 || meta.Date != "" {
		out.WriteString(`<header class="latex-header">`)
		if meta.Title != "" {
			out.WriteString(`<h1>` + html.EscapeString(meta.Title) + `</h1>`)
		}
		if len(meta.Authors) > 0 {
			out.WriteString(`<p class="latex-authors">` + html.EscapeString(strings.Join(meta.Authors, ", ")) + `</p>`)
		}
		if meta.Date != "" {
			out.WriteString(`<p class="latex-date">` + html.EscapeString(meta.Date) + `</p>`)
		}
		out.WriteString(`</header>`)
	}
	if absProtected != "" {
		out.WriteString(`<section class="latex-abstract"><h2>Abstract</h2><p>` + absProtected + `</p></section>`)
	} else if meta.Abstract != "" {
		out.WriteString(`<section class="latex-abstract"><h2>Abstract</h2><p>` + html.EscapeString(meta.Abstract) + `</p></section>`)
	}

	blocks := regexp.MustCompile(`\n\s*\n`).Split(strings.TrimSpace(safe), -1)
	for _, blk := range blocks {
		blk = strings.TrimSpace(blk)
		if blk == "" {
			continue
		}
		if strings.HasPrefix(blk, "<h") || strings.HasPrefix(blk, "<ul") || strings.HasPrefix(blk, "<ol") || strings.HasPrefix(blk, "HANZOMATHSLOT") {
			out.WriteString(blk)
		} else {
			out.WriteString("<p>" + blk + "</p>")
		}
	}
	out.WriteString(`</article>`)

	rendered := out.String()
	// Restore KaTeX/MathJax math delimiters (escaped so raw HTML tags inside math
	// cannot break out into XSS).
	for _, s := range slots {
		esc := html.EscapeString(s.inner)
		var repl string
		if s.display {
			repl = `<div class="math-display">\[` + esc + `\]</div>`
		} else {
			repl = `<span class="math-inline">\(` + esc + `\)</span>`
		}
		rendered = strings.ReplaceAll(rendered, s.token, repl)
	}
	return rendered, len(slots)
}

func replaceLatexHeadingsHTML(s string) string {
	var b strings.Builder
	pos := 0
	for {
		loc := reHeadingCmd.FindStringSubmatchIndex(s[pos:])
		if loc == nil {
			b.WriteString(s[pos:])
			break
		}
		start := pos + loc[0]
		openBrace := pos + loc[1] - 1
		endBrace := findMatchingDelim(s, openBrace, '{', '}')
		if endBrace < 0 {
			b.WriteString(s[pos:])
			break
		}
		b.WriteString(s[pos:start])
		level := 2
		if loc[2] >= 0 {
			level++
		}
		if loc[4] >= 0 {
			level++
		}
		rawTitle := s[openBrace+1 : endBrace]
		plain := cleanLatexInlineText(rawTitle)
		anchor := slugify(plain)
		fmt.Fprintf(&b, "\n\n<h%d id=%q>%s</h%d>\n\n", level, anchor, formatInlineHTML(rawTitle), level)
		pos = endBrace + 1
	}
	return b.String()
}

var (
	reHTMLBold   = regexp.MustCompile(`\\textbf\s*\{([^{}]*)\}`)
	reHTMLItalic = regexp.MustCompile(`\\(?:textit|emph)\s*\{([^{}]*)\}`)
	reHTMLCode   = regexp.MustCompile(`\\texttt\s*\{([^{}]*)\}`)
)

func formatInlineHTML(s string) string {
	for range 3 {
		s = reHTMLBold.ReplaceAllString(s, "<strong>$1</strong>")
		s = reHTMLItalic.ReplaceAllString(s, "<em>$1</em>")
		s = reHTMLCode.ReplaceAllString(s, "<code>$1</code>")
	}
	s = reCiteCmd.ReplaceAllStringFunc(s, func(m string) string {
		sub := reCiteCmd.FindStringSubmatch(m)
		keys := strings.TrimSpace(sub[1])
		return fmt.Sprintf(`<cite class="latex-cite" data-cite=%q>[%s]</cite>`, keys, keys)
	})
	s = reLabelCmd.ReplaceAllStringFunc(s, func(m string) string {
		sub := reLabelCmd.FindStringSubmatch(m)
		lbl := slugify(sub[1])
		return fmt.Sprintf(`<span id=%q class="latex-label"></span>`, lbl)
	})
	s = reRefCmd.ReplaceAllStringFunc(s, func(m string) string {
		sub := reRefCmd.FindStringSubmatch(m)
		ref := strings.TrimSpace(sub[1])
		return fmt.Sprintf(`<a class="latex-ref" href="#%s">%s</a>`, slugify(ref), ref)
	})
	s = strings.ReplaceAll(s, `\\`, "<br/>")
	s = strings.ReplaceAll(s, `\&`, "&amp;")
	s = strings.ReplaceAll(s, `\%`, "%")
	s = strings.ReplaceAll(s, `\_`, "_")
	return s
}

func countLatexWords(body string) int {
	plain := cleanLatexInlineText(body)
	if plain == "" {
		return 0
	}
	return len(strings.Fields(plain))
}

func compileLatexSandboxed(ctx context.Context, in LatexRenderInput) ([]byte, string, string, string) {
	bin, err := exec.LookPath(tectonicBinary)
	if err != nil {
		return nil, "", "tectonic compiler not installed; returning sanitized preview_only", "preview_only"
	}
	tmpDir, err := os.MkdirTemp("", "hanzo-latex-*")
	if err != nil {
		return nil, "tectonic", shortErr(err), "failed"
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	texSrc := prepareCompileSource(in)
	texPath := filepath.Join(tmpDir, "paper.tex")
	if err := os.WriteFile(texPath, []byte(texSrc), 0o600); err != nil {
		return nil, "tectonic", shortErr(err), "failed"
	}
	if strings.TrimSpace(in.BibliographyBibtex) != "" {
		bibPath := filepath.Join(tmpDir, "references.bib")
		if err := os.WriteFile(bibPath, []byte(in.BibliographyBibtex), 0o600); err != nil {
			return nil, "tectonic", shortErr(err), "failed"
		}
	}

	cctx, cancel := context.WithTimeout(ctx, latexCompileTimeout)
	defer cancel()
	// Zero shell-escape: tectonic never enables -shell-escape by default; pass
	// strict outdir and restricted environment rooted in the temp sandbox.
	cmd := exec.CommandContext(cctx, bin, "--outdir", tmpDir, "--chatter", "minimal", texPath)
	cmd.Dir = tmpDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmpDir,
		"TMPDIR=" + tmpDir,
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = shortErr(err)
		} else if len(msg) > 240 {
			msg = msg[:240]
		}
		return nil, "tectonic", msg, "failed"
	}

	pdfPath := filepath.Join(tmpDir, "paper.pdf")
	pdfBytes, err := os.ReadFile(pdfPath)
	if err != nil {
		return nil, "tectonic", shortErr(err), "failed"
	}
	return pdfBytes, "tectonic", "", "compiled"
}

func prepareCompileSource(in LatexRenderInput) string {
	src := in.LatexSource
	if !strings.Contains(src, `\documentclass`) {
		src = "\\documentclass[11pt]{article}\n\\usepackage{amsmath,amssymb}\n\\begin{document}\n" + src + "\n\\end{document}\n"
	}
	if strings.TrimSpace(in.CoverLetterLatex) != "" && (in.PreambleStyle == "" || in.PreambleStyle == "hanzocover") {
		if idx := strings.Index(src, `\begin{document}`); idx >= 0 {
			insertAt := idx + len(`\begin{document}`)
			src = src[:insertAt] + "\n" + in.CoverLetterLatex + "\n\\clearpage\n" + src[insertAt:]
		}
	}
	return src
}

// slugify converts arbitrary text into a lowercase URL/anchor slug.
func slugify(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case unicode.IsSpace(r) || r == '-' || r == '_' || r == '/' || r == ':' || r == '.':
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
