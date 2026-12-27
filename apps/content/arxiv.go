package content

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// arxiv.go implements the arXiv-native standalone submission packager at
// POST /v1/content/arxiv/package. It cleanly separates standalone arXiv source
// packages from hanzocover review editions, strips cover-letter/hanzocover
// blocks, guarantees \pdfoutput=1, runs LaTeX safety + brand/scientific audits,
// and emits a deterministic .tar.gz bundle ready for direct arXiv upload.

// ArxivPackageInput is the request payload for POST /v1/content/arxiv/package.
type ArxivPackageInput struct {
	// Slug optionally loads a stored cms.Paper from the caller org's CMS. When
	// omitted, inline latex_source must be supplied.
	Slug string `json:"slug,omitempty"`
	// PrimaryCategory is the required primary arXiv subject class (for example
	// "cs.LG", "cs.AI", "cs.CL", "cs.CR", "cs.DC", or "stat.ML").
	PrimaryCategory string `json:"primary_category"`
	// SecondaryCategories is an optional list of additional valid arXiv subject
	// classes distinct from PrimaryCategory.
	SecondaryCategories []string `json:"secondary_categories,omitempty"`
	// IncludeTarGz requests building the deterministic .tar.gz source archive
	// containing main.tex (and references.bib when present).
	IncludeTarGz bool `json:"include_tar_gz,omitempty"`
	// LatexSource optionally provides inline .tex source (overrides stored paper
	// source or stands alone when slug is omitted).
	LatexSource string `json:"latex_source,omitempty"`
	// BibliographyBibtex optionally provides inline .bib citation entries.
	BibliographyBibtex string `json:"bibliography_bibtex,omitempty"`
	// Track optionally supplies the HIP-0311 scientific track when packaging
	// inline LaTeX without a stored cms.Paper record.
	Track string `json:"track,omitempty"`
	// Tags optionally supplies topical tags when packaging inline LaTeX.
	Tags string `json:"tags,omitempty"`
}

// ArxivCheck is one pass/fail verification item in the arXiv readiness report.
type ArxivCheck struct {
	// Name is the stable identifier of the readiness check.
	Name string `json:"name"`
	// Passed reports whether this check succeeded.
	Passed bool `json:"passed"`
	// Message summarizes what passed or what needs attention before upload.
	Message string `json:"message"`
}

// ArxivPackageResult is the response returned by POST /v1/content/arxiv/package.
type ArxivPackageResult struct {
	// Slug echoes the cms.Paper slug when loaded from CMS.
	Slug string `json:"slug,omitempty"`
	// PrimaryCategory is the normalized primary arXiv category.
	PrimaryCategory string `json:"primary_category"`
	// SecondaryCategories is the normalized secondary arXiv categories.
	SecondaryCategories []string `json:"secondary_categories,omitempty"`
	// ArxivReady is true iff every arXiv readiness check and the pre-publish
	// brand, privacy, and scientific audit passed with zero errors.
	ArxivReady bool `json:"arxiv_ready"`
	// Files lists the bundled filenames in archive order (for example main.tex,
	// references.bib).
	Files []string `json:"files,omitempty"`
	// StandaloneLatex is the cleaned arXiv main.tex source with hanzocover
	// stripped and \pdfoutput=1 ensured.
	StandaloneLatex string `json:"standalone_latex,omitempty"`
	// TarGzBase64 is the base64-encoded deterministic .tar.gz archive when
	// include_tar_gz is true.
	TarGzBase64 string `json:"tar_gz_base64,omitempty"`
	// TarGzSHA256 is the lowercase hex SHA-256 digest of the .tar.gz archive.
	TarGzSHA256 string `json:"tar_gz_sha256,omitempty"`
	// Checks is the structured readiness checklist evaluated for this package.
	Checks []ArxivCheck `json:"checks"`
	// Audit is the full pre-publish brand, privacy, and HIP-0311 scientific audit.
	Audit AuditResult `json:"audit"`
}

// PostArxivPackage builds a clean, standalone arXiv source bundle (.tar.gz)
// separated from hanzocover review editions, running LaTeX safety checks, arXiv
// category validation, required metadata checks, and the pre-publish audit gate.
func (o contentOps) postArxivPackage(ctx context.Context, in *ArxivPackageInput) (*ArxivPackageResult, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	req := *in
	if strings.TrimSpace(req.Slug) != "" && strings.TrimSpace(req.LatexSource) == "" {
		doc, gerr := framework.Get(ctx, org, DocTypePaper, strings.TrimSpace(req.Slug))
		if gerr != nil {
			return nil, opErr(gerr)
		}
		req.LatexSource = dataString(doc.Data, "latex_source")
		if strings.TrimSpace(req.BibliographyBibtex) == "" {
			req.BibliographyBibtex = dataString(doc.Data, "bibliography_bibtex")
		}
		if strings.TrimSpace(req.Track) == "" {
			req.Track = dataString(doc.Data, "track")
		}
		if strings.TrimSpace(req.Tags) == "" {
			req.Tags = dataString(doc.Data, "tags")
		}
		if strings.TrimSpace(req.PrimaryCategory) == "" {
			req.PrimaryCategory = dataString(doc.Data, "arxiv_category")
		}
	}
	if strings.TrimSpace(req.LatexSource) == "" {
		return nil, zip.ErrBadRequest("latex_source or a cms.Paper slug with latex_source is required")
	}

	res, err := PackageForArxiv(req)
	if err != nil {
		if errors.Is(err, errUnsafeLatex) {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "%v", err)
		}
		return nil, zip.ErrBadRequest(err.Error())
	}
	return &res, nil
}

var (
	reArxivCat      = regexp.MustCompile(`^(?:cs\.[A-Z]{2}|stat\.[A-Z]{2}|math\.[A-Z]{2}|eess\.[A-Z]{2}|econ\.[A-Z]{2}|q-bio\.[A-Z]{2}|q-fin\.[A-Z]{2}|physics\.[a-z-]+|quant-ph|hep-(?:th|ph|ex|lat)|gr-qc|cond-mat(?:\.[a-z-]+)?|astro-ph(?:\.[A-Z]{2})?|nlin\.[A-Z]{2})$`)
	reHanzoCoverUse = regexp.MustCompile(`(?m)^[ \t]*\\usepackage(?:\[[^\]]*\])?\{[^}]*hanzocover[^}]*\}[ \t]*\r?\n?`)
	reHanzoCoverEnv = regexp.MustCompile(`(?s)\\begin\{(?:hanzocover|coverletter)\}.*?\\end\{(?:hanzocover|coverletter)\}\s*`)
	reHanzoCoverCmd = regexp.MustCompile(`(?m)^[ \t]*\\(?:makehanzocover|hanzocovertitle|hanzocoverletter)\b[^\n]*\r?\n?`)
	reCoverInput    = regexp.MustCompile(`(?m)^[ \t]*\\input\{[^}]*(?:hanzocover|cover[_-]?letter)[^}]*\}[ \t]*\r?\n?`)
	reDocClassLine  = regexp.MustCompile(`(?m)^[ \t]*\\documentclass(?:\[[^\]]*\])?\{[^}]+\}[ \t]*$`)
	rePDFOutput     = regexp.MustCompile(`\\pdfoutput\s*=\s*1\b`)
	reBibRewrite    = regexp.MustCompile(`\\bibliography\{[^}]+\}`)
)

// PackageForArxiv strips Hanzo review-cover directives, ensures \pdfoutput=1,
// validates arXiv metadata + category + LaTeX safety + brand/scientific audit,
// and optionally produces a deterministic .tar.gz archive.
func PackageForArxiv(in ArxivPackageInput) (ArxivPackageResult, error) {
	if err := ValidateLatexSafety(in.LatexSource); err != nil {
		return ArxivPackageResult{}, err
	}
	if len(in.BibliographyBibtex) > maxLatexBytes {
		return ArxivPackageResult{}, errUnsafeLatex
	}

	primary := strings.TrimSpace(in.PrimaryCategory)
	secondaries := make([]string, 0, len(in.SecondaryCategories))
	for _, s := range in.SecondaryCategories {
		if s = strings.TrimSpace(s); s != "" {
			secondaries = append(secondaries, s)
		}
	}

	hasBib := strings.TrimSpace(in.BibliographyBibtex) != ""
	standalone := StripHanzoCoverForArxiv(in.LatexSource, hasBib)
	parsed := ParseLatex(standalone)

	audit := AuditContent(AuditInput{
		DocType: DocTypePaper.String(),
		Slug:    in.Slug,
		Title:   parsed.Title,
		Content: standalone + "\n" + in.BibliographyBibtex,
		Track:   in.Track,
		Tags:    in.Tags,
	})

	checks := make([]ArxivCheck, 0, 9)
	addCheck := func(name string, ok bool, msg string) {
		checks = append(checks, ArxivCheck{Name: name, Passed: ok, Message: msg})
	}

	addCheck("latex_safety", true, "Zero shell-escape, write18, or path-traversal directives.")

	primaryOK := isValidArxivCategory(primary)
	if primaryOK {
		addCheck("primary_category", true, "Valid arXiv primary category: "+primary)
	} else {
		addCheck("primary_category", false, "Invalid or missing primary arXiv category (expected e.g. cs.LG, cs.AI, cs.CL, cs.CR, cs.DC).")
	}

	secOK := true
	secMsg := "All secondary categories valid."
	seenCat := map[string]bool{primary: true}
	for _, sc := range secondaries {
		if !isValidArxivCategory(sc) {
			secOK = false
			secMsg = "Invalid secondary arXiv category: " + sc
			break
		}
		if seenCat[sc] {
			secOK = false
			secMsg = "Duplicate arXiv category: " + sc
			break
		}
		seenCat[sc] = true
	}
	if len(secondaries) > 0 {
		addCheck("secondary_categories", secOK, secMsg)
	}

	addCheck("title_present", parsed.Title != "", checkMsg(parsed.Title != "", "Extracted \\title{...}.", "Missing \\title{...} in LaTeX source."))
	addCheck("author_present", len(parsed.Authors) > 0, checkMsg(len(parsed.Authors) > 0, "Extracted \\author{...}.", "Missing \\author{...} in LaTeX source."))
	addCheck("abstract_present", parsed.Abstract != "", checkMsg(parsed.Abstract != "", "Extracted \\begin{abstract}...\\end{abstract}.", "Missing \\begin{abstract}...\\end{abstract} environment."))

	noCover := !strings.Contains(strings.ToLower(standalone), "hanzocover")
	addCheck("hanzocover_stripped", noCover, checkMsg(noCover, "Review cover directives cleanly stripped for standalone arXiv edition.", "Remaining hanzocover references detected in standalone source."))

	hasPDFOut := rePDFOutput.MatchString(standalone)
	addCheck("pdfoutput_present", hasPDFOut, checkMsg(hasPDFOut, "\\pdfoutput=1 ensured for arXiv pdflatex.", "Missing \\pdfoutput=1."))

	addCheck("brand_scientific_audit", audit.Passed, checkMsg(audit.Passed, "Passed privacy, brand, taxonomy, and HIP-0311 scientific honesty audit.", "Failed pre-publish brand/privacy/scientific audit; see audit.findings."))

	ready := true
	for _, c := range checks {
		if !c.Passed {
			ready = false
			break
		}
	}

	filesMap := map[string][]byte{
		"main.tex": []byte(standalone),
	}
	if hasBib {
		filesMap["references.bib"] = []byte(strings.TrimSpace(in.BibliographyBibtex) + "\n")
	}
	fileNames := make([]string, 0, len(filesMap))
	for name := range filesMap {
		fileNames = append(fileNames, name)
	}
	sort.Strings(fileNames)

	res := ArxivPackageResult{
		Slug:                strings.TrimSpace(in.Slug),
		PrimaryCategory:     primary,
		SecondaryCategories: secondaries,
		ArxivReady:          ready,
		Files:               fileNames,
		StandaloneLatex:     standalone,
		Checks:              checks,
		Audit:               audit,
	}

	if in.IncludeTarGz {
		tarGz, err := buildDeterministicTarGz(fileNames, filesMap)
		if err != nil {
			return ArxivPackageResult{}, err
		}
		sum := sha256.Sum256(tarGz)
		res.TarGzSHA256 = hex.EncodeToString(sum[:])
		res.TarGzBase64 = base64.StdEncoding.EncodeToString(tarGz)
	}
	return res, nil
}

// StripHanzoCoverForArxiv converts a review-edition manuscript into a clean
// standalone arXiv main.tex: removes hanzocover packages/blocks/inputs, ensures
// \pdfoutput=1, and normalizes \bibliography{references} when bundled.
func StripHanzoCoverForArxiv(src string, hasBib bool) string {
	out := reHanzoCoverUse.ReplaceAllString(src, "")
	out = reHanzoCoverEnv.ReplaceAllString(out, "")
	out = reHanzoCoverCmd.ReplaceAllString(out, "")
	out = reCoverInput.ReplaceAllString(out, "")

	if hasBib {
		out = reBibRewrite.ReplaceAllString(out, `\bibliography{references}`)
	}

	if !rePDFOutput.MatchString(out) {
		if loc := reDocClassLine.FindStringIndex(out); loc != nil {
			out = out[:loc[1]] + "\n\\pdfoutput=1" + out[loc[1]:]
		} else {
			out = "\\pdfoutput=1\n" + out
		}
	}
	return strings.TrimSpace(out) + "\n"
}

func isValidArxivCategory(cat string) bool {
	return reArxivCat.MatchString(strings.TrimSpace(cat))
}

func checkMsg(ok bool, passMsg, failMsg string) string {
	if ok {
		return passMsg
	}
	return failMsg
}

func buildDeterministicTarGz(names []string, files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Unix(0, 0).UTC()
	tw := tar.NewWriter(gz)
	for _, name := range names {
		data := files[name]
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o644,
			Size:    int64(len(data)),
			ModTime: time.Unix(0, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
