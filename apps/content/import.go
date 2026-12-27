package content

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// import.go implements POST /v1/content/import — the idempotent bulk importer
// for Markdown/MDX blog posts (cms.Post) and LaTeX research papers (cms.Paper).
//
// Safety and publication defaults:
//   - publish defaults to false ("Draft"): NOTHING is published without explicit
//     opt-in per item.
//   - Re-importing the same slug updates or skips in place; it NEVER creates
//     duplicate documents or duplicate cms.Author records.
//   - Every latex_paper item passes ValidateLatexSafety before touching storage.

const maxImportBatch = 200

// ImportRequest is the batch request body for POST /v1/content/import.
type ImportRequest struct {
	// Items is the ordered list of blog_post and latex_paper entries to validate
	// and idempotently upsert (maximum 200 items per batch).
	Items []ImportItem `json:"items"`
	// DryRun validates and parses every item without writing any CMS documents or
	// firing any publication hooks.
	DryRun bool `json:"dry_run,omitempty"`
}

// ImportItem describes one Markdown/MDX blog post or LaTeX paper to import.
type ImportItem struct {
	// Kind selects the target CMS document type: "blog_post" (cms.Post) or
	// "latex_paper" (cms.Paper). Required.
	Kind string `json:"kind"`
	// Slug is the stable URL identifier and document name. When omitted, it is
	// derived from frontmatter slug, source_path basename, or slugified title.
	Slug string `json:"slug,omitempty"`
	// SourceRepo is the canonical source repository URL (for example
	// "https://git.hanzo.ai/hanzoai/papers").
	SourceRepo string `json:"source_repo,omitempty"`
	// SourcePath is the relative file path within SourceRepo.
	SourcePath string `json:"source_path,omitempty"`
	// SourceSHA is the git commit or blob SHA pinning the imported revision.
	SourceSHA string `json:"source_sha,omitempty"`
	// RawContent is the Markdown/MDX source (with optional YAML frontmatter) for
	// blog_post or the raw LaTeX (.tex) document for latex_paper. Required.
	RawContent string `json:"raw_content"`
	// BibliographyBibtex is optional BibTeX (.bib) source attached to a latex_paper.
	BibliographyBibtex string `json:"bibliography_bibtex,omitempty"`
	// CoverLetterLatex is optional one-page white-on-black Hanzo cover letter
	// LaTeX attached to a latex_paper.
	CoverLetterLatex string `json:"cover_letter_latex,omitempty"`
	// PreambleStyle overrides the default LaTeX preamble style (hanzocover,
	// arxiv-standalone, neurips, icml, iclr, ieee, custom).
	PreambleStyle string `json:"preamble_style,omitempty"`
	// Edition overrides the default paper edition (review-covered, arxiv-preprint, both).
	Edition string `json:"edition,omitempty"`
	// ArxivID is an optional arXiv identifier attached to a latex_paper.
	ArxivID string `json:"arxiv_id,omitempty"`
	// ArxivCategory is an optional primary arXiv category (e.g. "cs.LG", "cs.AI").
	ArxivCategory string `json:"arxiv_category,omitempty"`
	// DOI is an optional Digital Object Identifier attached to a latex_paper.
	DOI string `json:"doi,omitempty"`
	// HIPRefs is a comma-separated list of Hanzo Improvement Proposal references.
	HIPRefs string `json:"hip_refs,omitempty"`
	// Track is the research evaluation track for a latex_paper (architecture,
	// weight_only, adaptive_zen8, efficiency, safety, systems).
	Track string `json:"track,omitempty"`
	// ZooModels is a comma-separated list of /v1/zoo/models/{id} slugs linked to
	// this blog post or paper.
	ZooModels string `json:"zoo_models,omitempty"`
	// PaperSlugs is an optional comma-separated list of linked cms.Paper slugs on
	// a blog_post.
	PaperSlugs string `json:"paper_slugs,omitempty"`
	// Project is the optional brand/site sub-scope within the caller's org.
	Project string `json:"project,omitempty"`
	// Publish opts into publishing the imported document immediately. Defaults to
	// false ("Draft") so nothing goes live without explicit consent.
	Publish bool `json:"publish,omitempty"`
}

// ImportItemResult reports the per-item outcome of one bulk import entry.
type ImportItemResult struct {
	// Kind echoes the item kind ("blog_post" or "latex_paper").
	Kind string `json:"kind"`
	// DocType is the resolved CMS DocType ("cms.Post" or "cms.Paper").
	DocType string `json:"doctype,omitempty"`
	// Slug is the resolved document slug.
	Slug string `json:"slug,omitempty"`
	// Title is the extracted document title.
	Title string `json:"title,omitempty"`
	// Status is the stored document status after import ("Draft" or "Published").
	Status string `json:"status,omitempty"`
	// Action is one of "imported", "updated", "skipped", "dry_run", or "error".
	Action string `json:"action"`
	// AuthorID is the upserted cms.Author document ID linked to this item.
	AuthorID string `json:"author_id,omitempty"`
	// Error explains why this item failed when Action is "error".
	Error string `json:"error,omitempty"`
	// Zoo is the /v1/zoo citation bridge outcome when Publish is true and
	// zoo_models is non-empty; absent for Draft items.
	Zoo *ZooBridgeResult `json:"zoo,omitempty"`
}

// ImportResult is the structured batch summary returned by POST /v1/content/import.
type ImportResult struct {
	// Imported is the count of newly created CMS documents.
	Imported int `json:"imported"`
	// Updated is the count of existing CMS documents updated in place.
	Updated int `json:"updated"`
	// Skipped is the count of unchanged or dry-run items requiring no write.
	Skipped int `json:"skipped"`
	// Errors lists per-item validation or write errors for items that did not succeed.
	Errors []string `json:"errors,omitempty"`
	// Items holds the detailed per-item result in input order.
	Items []ImportItemResult `json:"items"`
}

// PostImport idempotently bulk-imports Markdown/MDX blog posts (cms.Post) and
// native LaTeX manuscripts (cms.Paper), auto-upserting cms.Author records and
// enforcing LaTeX safety validation. Items default to Draft unless publish=true
// is explicitly requested.
func (o contentOps) postImport(ctx context.Context, in *ImportRequest) (*ImportResult, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if len(in.Items) == 0 {
		return nil, zip.ErrBadRequest("items is required and must be non-empty")
	}
	if len(in.Items) > maxImportBatch {
		return nil, zip.ErrBadRequest(fmt.Sprintf("batch exceeds maximum of %d items", maxImportBatch))
	}
	res, err := ImportContent(ctx, org, *in)
	if err != nil {
		return nil, opErr(err)
	}
	return &res, nil
}

var errCMSModuleNotInstalled = errors.New("content: cms module not installed for org")

// ImportContent executes an idempotent bulk import for org. Exported so both
// the HTTP handler and in-process automation flows share one implementation.
func ImportContent(ctx context.Context, org string, req ImportRequest) (ImportResult, error) {
	if mounted == nil {
		return ImportResult{}, errNotMounted
	}
	if !req.DryRun {
		if !framework.Installed(ctx, org, DocTypePost) && !framework.Installed(ctx, org, DocTypePaper) {
			return ImportResult{}, errCMSModuleNotInstalled
		}
	}

	out := ImportResult{
		Items: make([]ImportItemResult, 0, len(req.Items)),
	}
	authorCache := make(map[string]string)

	for i, item := range req.Items {
		kind := strings.ToLower(strings.TrimSpace(item.Kind))
		var ir ImportItemResult
		switch kind {
		case "blog_post":
			ir = importBlogPost(ctx, org, item, req.DryRun, authorCache)
		case "latex_paper":
			ir = importLatexPaper(ctx, org, item, req.DryRun, authorCache)
		default:
			ir = ImportItemResult{
				Kind:   item.Kind,
				Slug:   strings.TrimSpace(item.Slug),
				Action: "error",
				Error:  fmt.Sprintf("unsupported import kind %q (want blog_post or latex_paper)", item.Kind),
			}
		}
		switch ir.Action {
		case "imported":
			out.Imported++
		case "updated":
			out.Updated++
		case "skipped", "dry_run":
			out.Skipped++
		case "error":
			label := ir.Slug
			if label == "" {
				label = fmt.Sprintf("item[%d]", i)
			}
			out.Errors = append(out.Errors, fmt.Sprintf("%s: %s", label, ir.Error))
		}
		out.Items = append(out.Items, ir)
	}
	return out, nil
}

func importBlogPost(ctx context.Context, org string, item ImportItem, dryRun bool, authorCache map[string]string) ImportItemResult {
	res := ImportItemResult{Kind: "blog_post", DocType: DocTypePost.String()}
	if strings.TrimSpace(item.RawContent) == "" {
		res.Action = "error"
		res.Error = "raw_content is required"
		return res
	}

	fm, body := parseMarkdownFrontmatter(item.RawContent)
	title := firstNonEmpty(fm.Title, titleFromPath(item.SourcePath), item.Slug)
	if title == "" {
		res.Action = "error"
		res.Error = "blog_post requires a title in frontmatter, slug, or source_path"
		return res
	}
	slug := deriveSlug(item.Slug, fm.Slug, item.SourcePath, title)
	if slug == "" {
		res.Action = "error"
		res.Error = "could not derive valid slug"
		return res
	}
	res.Slug = slug
	res.Title = title

	targetStatus := PaperStatusDraft
	if item.Publish {
		targetStatus = PaperStatusPublished
	}
	if dryRun {
		res.Status = targetStatus
		res.Action = "dry_run"
		return res
	}
	if !framework.Installed(ctx, org, DocTypePost) {
		res.Action = "error"
		res.Error = "cms.Post DocType not installed for org"
		return res
	}

	var authorID string
	if len(fm.Authors) > 0 {
		id, err := upsertCMSAuthor(ctx, org, fm.Authors[0], authorCache)
		if err != nil {
			res.Action = "error"
			res.Error = "upsert author: " + err.Error()
			return res
		}
		authorID = id
		res.AuthorID = authorID
	}

	zooModels := firstNonEmpty(strings.TrimSpace(item.ZooModels), fm.ZooModels)
	tags := strings.Join(fm.Tags, ", ")
	excerpt := firstNonEmpty(fm.Excerpt, fm.Description)
	publishedAt := normalizeDateField(fm.Date)
	if item.Publish && publishedAt == "" {
		publishedAt = time.Now().UTC().Format(time.RFC3339)
	}

	fields := map[string]any{
		"title": title,
		"slug":  slug,
		"body":  strings.TrimSpace(body),
	}
	setIfNonEmpty(fields, "excerpt", excerpt)
	setIfNonEmpty(fields, "author", authorID)
	setIfNonEmpty(fields, "featured_image", fm.Image)
	setIfNonEmpty(fields, "tags", tags)
	setIfNonEmpty(fields, "category", fm.Category)
	setIfNonEmpty(fields, "project", strings.TrimSpace(item.Project))
	setIfNonEmpty(fields, "zoo_models", zooModels)
	setIfNonEmpty(fields, "paper_slugs", firstNonEmpty(strings.TrimSpace(item.PaperSlugs), fm.PaperSlugs))
	setIfNonEmpty(fields, "source_repo", strings.TrimSpace(item.SourceRepo))
	setIfNonEmpty(fields, "source_path", strings.TrimSpace(item.SourcePath))
	setIfNonEmpty(fields, "source_sha", strings.TrimSpace(item.SourceSHA))
	setIfNonEmpty(fields, "published_at", publishedAt)

	if item.Publish {
		auditRes := AuditContent(AuditInput{
			DocType:   DocTypePost.String(),
			Slug:      slug,
			Title:     title,
			Content:   strings.TrimSpace(body) + "\n" + excerpt,
			ZooModels: zooModels,
			Tags:      tags,
		})
		if !auditRes.Passed {
			res.Action = "error"
			res.Error = formatAuditError(auditRes).Error()
			return res
		}
	}

	existing, err := framework.Get(ctx, org, DocTypePost, slug)
	if errors.Is(err, framework.ErrNotFound) {
		fields[StatusField] = targetStatus
		saved, ierr := framework.Ingest(ctx, org, DocTypePost, fields, "")
		if ierr != nil {
			res.Action = "error"
			res.Error = ierr.Error()
			return res
		}
		res.Status = targetStatus
		res.Action = "imported"
		if item.Publish {
			if doc, gerr := framework.Get(ctx, org, DocTypePost, saved.Name); gerr == nil {
				res.Zoo = DispatchZooClaims(ctx, org, DocTypePost, doc)
			}
		}
		return res
	}
	if err != nil {
		res.Action = "error"
		res.Error = err.Error()
		return res
	}

	curStatus := statusOf(&existing)
	if curStatus == "" {
		curStatus = PaperStatusDraft
	}
	nextStatus := curStatus
	if item.Publish {
		nextStatus = PaperStatusPublished
	}
	fields[StatusField] = nextStatus

	if importedFieldsEqual(existing.Data, fields) {
		res.Status = curStatus
		res.Action = "skipped"
		return res
	}

	merged := cloneData(existing.Data)
	for k, v := range fields {
		merged[k] = v
	}
	if uerr := framework.UpdateData(withTrustedWrite(ctx), org, DocTypePost, slug, merged); uerr != nil {
		res.Action = "error"
		res.Error = uerr.Error()
		return res
	}
	res.Status = nextStatus
	res.Action = "updated"
	if item.Publish && nextStatus == PaperStatusPublished {
		if doc, gerr := framework.Get(ctx, org, DocTypePost, slug); gerr == nil {
			res.Zoo = DispatchZooClaims(ctx, org, DocTypePost, doc)
		}
	}
	return res
}

func importLatexPaper(ctx context.Context, org string, item ImportItem, dryRun bool, authorCache map[string]string) ImportItemResult {
	res := ImportItemResult{Kind: "latex_paper", DocType: DocTypePaper.String()}
	if strings.TrimSpace(item.RawContent) == "" {
		res.Action = "error"
		res.Error = "raw_content is required"
		return res
	}
	if err := ValidateLatexSafety(item.RawContent); err != nil {
		res.Action = "error"
		res.Error = err.Error()
		return res
	}
	if strings.TrimSpace(item.CoverLetterLatex) != "" {
		if err := ValidateLatexSafety(item.CoverLetterLatex); err != nil {
			res.Action = "error"
			res.Error = err.Error()
			return res
		}
	}

	parsed := ParseLatex(item.RawContent)
	title := firstNonEmpty(parsed.Title, titleFromPath(item.SourcePath), item.Slug)
	if title == "" {
		res.Action = "error"
		res.Error = "latex_paper requires \\title{...}, slug, or source_path"
		return res
	}
	slug := deriveSlug(item.Slug, "", item.SourcePath, title)
	if slug == "" {
		res.Action = "error"
		res.Error = "could not derive valid slug"
		return res
	}
	res.Slug = slug
	res.Title = title

	targetStatus := PaperStatusDraft
	if item.Publish {
		targetStatus = PaperStatusPublished
	}
	if dryRun {
		res.Status = targetStatus
		res.Action = "dry_run"
		return res
	}
	if !framework.Installed(ctx, org, DocTypePaper) {
		res.Action = "error"
		res.Error = "cms.Paper DocType not installed for org"
		return res
	}

	var authorID, coAuthors string
	if len(parsed.Authors) > 0 {
		id, err := upsertCMSAuthor(ctx, org, parsed.Authors[0], authorCache)
		if err != nil {
			res.Action = "error"
			res.Error = "upsert author: " + err.Error()
			return res
		}
		authorID = id
		res.AuthorID = authorID
		if len(parsed.Authors) > 1 {
			coAuthors = strings.Join(parsed.Authors[1:], ", ")
		}
	}

	fields := map[string]any{
		"title":        title,
		"slug":         slug,
		"latex_source": item.RawContent,
	}
	setIfNonEmpty(fields, "author", authorID)
	setIfNonEmpty(fields, "co_authors", coAuthors)
	setIfNonEmpty(fields, "abstract", parsed.Abstract)
	setIfNonEmpty(fields, "cover_letter_latex", item.CoverLetterLatex)
	setIfNonEmpty(fields, "bibliography_bibtex", item.BibliographyBibtex)
	setIfNonEmpty(fields, "preamble_style", strings.TrimSpace(item.PreambleStyle))
	setIfNonEmpty(fields, "edition", strings.TrimSpace(item.Edition))
	setIfNonEmpty(fields, "arxiv_id", strings.TrimSpace(item.ArxivID))
	setIfNonEmpty(fields, "arxiv_category", strings.TrimSpace(item.ArxivCategory))
	setIfNonEmpty(fields, "doi", strings.TrimSpace(item.DOI))
	setIfNonEmpty(fields, "hip_refs", strings.TrimSpace(item.HIPRefs))
	setIfNonEmpty(fields, "zoo_models", strings.TrimSpace(item.ZooModels))
	setIfNonEmpty(fields, "track", strings.TrimSpace(item.Track))
	setIfNonEmpty(fields, "source_repo", strings.TrimSpace(item.SourceRepo))
	setIfNonEmpty(fields, "source_path", strings.TrimSpace(item.SourcePath))
	setIfNonEmpty(fields, "source_sha", strings.TrimSpace(item.SourceSHA))
	setIfNonEmpty(fields, "project", strings.TrimSpace(item.Project))

	existing, err := framework.Get(ctx, org, DocTypePaper, slug)
	if errors.Is(err, framework.ErrNotFound) {
		fields[StatusField] = PaperStatusDraft
		if _, ierr := framework.Ingest(ctx, org, DocTypePaper, fields, ""); ierr != nil {
			res.Action = "error"
			res.Error = ierr.Error()
			return res
		}
		res.Status = PaperStatusDraft
		res.Action = "imported"
		if item.Publish {
			zooRes, perr := promotePaperToPublished(ctx, org, slug)
			if perr != nil {
				res.Action = "error"
				res.Error = "publish paper: " + perr.Error()
				return res
			}
			res.Status = PaperStatusPublished
			res.Zoo = zooRes
		}
		return res
	}
	if err != nil {
		res.Action = "error"
		res.Error = err.Error()
		return res
	}

	curStatus := statusOf(&existing)
	if curStatus == "" {
		curStatus = PaperStatusDraft
	}
	contentUnchanged := importedFieldsEqual(existing.Data, fields)
	needsPublish := item.Publish && curStatus != PaperStatusPublished

	if contentUnchanged && !needsPublish {
		res.Status = curStatus
		res.Action = "skipped"
		return res
	}

	if !contentUnchanged {
		merged := cloneData(existing.Data)
		for k, v := range fields {
			merged[k] = v
		}
		merged[StatusField] = curStatus
		if uerr := framework.UpdateData(withTrustedWrite(ctx), org, DocTypePaper, slug, merged); uerr != nil {
			res.Action = "error"
			res.Error = uerr.Error()
			return res
		}
	}

	res.Status = curStatus
	res.Action = "updated"
	if needsPublish {
		zooRes, perr := promotePaperToPublished(ctx, org, slug)
		if perr != nil {
			res.Action = "error"
			res.Error = "publish paper: " + perr.Error()
			return res
		}
		res.Status = PaperStatusPublished
		res.Zoo = zooRes
	}
	return res
}

// promotePaperToPublished walks a cms.Paper cleanly through the remaining legal
// editorial stages (Draft → In Review → Approved → Published) via Transition so
// every lifecycle hook, published_at stamp, and Zoo bridge runs identically.
func promotePaperToPublished(ctx context.Context, org, slug string) (*ZooBridgeResult, error) {
	doc, err := framework.Get(ctx, org, DocTypePaper, slug)
	if err != nil {
		return nil, err
	}
	cur := statusOf(&doc)
	if cur == "" {
		cur = PaperStatusDraft
	}
	var pathSteps []string
	switch cur {
	case PaperStatusDraft:
		pathSteps = []string{PaperStatusInReview, PaperStatusApproved, PaperStatusPublished}
	case PaperStatusInReview:
		pathSteps = []string{PaperStatusApproved, PaperStatusPublished}
	case PaperStatusApproved:
		pathSteps = []string{PaperStatusPublished}
	case PaperStatusPublished:
		return DispatchZooClaims(ctx, org, DocTypePaper, doc), nil
	default:
		return nil, fmt.Errorf("cannot promote paper from status %q", cur)
	}
	var last TransitionResult
	for _, step := range pathSteps {
		tr, terr := Transition(ctx, org, DocTypePaper.String(), slug, step, "")
		if terr != nil {
			return nil, terr
		}
		last = tr
	}
	return last.Zoo, nil
}

// upsertCMSAuthor finds an existing cms.Author by display name or creates one.
func upsertCMSAuthor(ctx context.Context, org, name string, cache map[string]string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	if id, ok := cache[name]; ok {
		return id, nil
	}
	if !framework.Installed(ctx, org, DocTypeAuthor) {
		return "", nil
	}
	docs, err := framework.Search(ctx, org, DocTypeAuthor, nil, 500)
	if err == nil {
		for _, d := range docs {
			if strings.EqualFold(strings.TrimSpace(dataString(d.Data, "name")), name) {
				cache[name] = d.Name
				return d.Name, nil
			}
		}
	}
	saved, err := framework.Ingest(ctx, org, DocTypeAuthor, map[string]any{"name": name}, "")
	if err != nil {
		return "", err
	}
	cache[name] = saved.Name
	return saved.Name, nil
}

// ---- zero-dependency Markdown YAML frontmatter parser ----

type frontmatter struct {
	Title       string
	Description string
	Excerpt     string
	Date        string
	Authors     []string
	Tags        []string
	Slug        string
	Image       string
	Category    string
	ZooModels   string
	PaperSlugs  string
}

func parseMarkdownFrontmatter(raw string) (frontmatter, string) {
	var fm frontmatter
	trimmed := strings.TrimPrefix(raw, "\uFEFF")
	if !strings.HasPrefix(trimmed, "---\n") && !strings.HasPrefix(trimmed, "---\r\n") {
		return fm, raw
	}
	rest := trimmed[4:]
	if strings.HasPrefix(trimmed, "---\r\n") {
		rest = trimmed[5:]
	}
	lines := strings.Split(rest, "\n")
	endIdx := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" || strings.TrimSpace(line) == "..." {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return fm, raw
	}

	yamlLines := lines[:endIdx]
	body := strings.Join(lines[endIdx+1:], "\n")

	var activeListKey string
	for _, line := range yamlLines {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "- ") && activeListKey != "" {
			val := unquoteYAML(strings.TrimSpace(t[2:]))
			appendFrontmatterList(&fm, activeListKey, val)
			continue
		}
		colon := strings.IndexByte(t, ':')
		if colon <= 0 {
			activeListKey = ""
			continue
		}
		key := strings.ToLower(strings.TrimSpace(t[:colon]))
		val := strings.TrimSpace(t[colon+1:])
		if val == "" {
			activeListKey = key
			continue
		}
		activeListKey = ""
		if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
			inner := strings.TrimSpace(val[1 : len(val)-1])
			for _, part := range strings.Split(inner, ",") {
				if v := unquoteYAML(strings.TrimSpace(part)); v != "" {
					appendFrontmatterList(&fm, key, v)
				}
			}
			continue
		}
		val = unquoteYAML(val)
		switch key {
		case "title":
			fm.Title = val
		case "description":
			fm.Description = val
		case "excerpt", "summary":
			fm.Excerpt = val
		case "date", "published_at", "publishedat":
			fm.Date = val
		case "author":
			if val != "" {
				fm.Authors = append(fm.Authors, val)
			}
		case "authors":
			for _, p := range splitCSV(val) {
				fm.Authors = append(fm.Authors, p)
			}
		case "tags":
			for _, p := range splitCSV(val) {
				fm.Tags = append(fm.Tags, p)
			}
		case "slug":
			fm.Slug = val
		case "image", "cover", "featured_image", "ogimage":
			fm.Image = val
		case "category":
			fm.Category = val
		case "zoo_models", "zoomodels":
			fm.ZooModels = val
		case "paper_slugs", "papers":
			fm.PaperSlugs = val
		}
	}
	return fm, body
}

func appendFrontmatterList(fm *frontmatter, key, val string) {
	if val == "" {
		return
	}
	switch key {
	case "author", "authors":
		fm.Authors = append(fm.Authors, val)
	case "tags":
		fm.Tags = append(fm.Tags, val)
	case "zoo_models", "zoomodels":
		if fm.ZooModels == "" {
			fm.ZooModels = val
		} else {
			fm.ZooModels += "," + val
		}
	}
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func deriveSlug(explicit, fmSlug, sourcePath, title string) string {
	if s := slugify(explicit); s != "" {
		return s
	}
	if s := slugify(fmSlug); s != "" {
		return s
	}
	if base := titleFromPath(sourcePath); base != "" {
		if s := slugify(base); s != "" {
			return s
		}
	}
	return slugify(title)
}

func titleFromPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	base := path.Base(strings.ReplaceAll(p, `\`, `/`))
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "main" || stem == "index" || stem == "paper" {
		dir := path.Base(path.Dir(strings.ReplaceAll(p, `\`, `/`)))
		if dir != "" && dir != "." && dir != "/" {
			return dir
		}
	}
	return stem
}

func normalizeDateField(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format("2006-01-02 15:04:05")
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func setIfNonEmpty(m map[string]any, key, val string) {
	if strings.TrimSpace(val) != "" {
		m[key] = val
	}
}

func importedFieldsEqual(existing, incoming map[string]any) bool {
	for k, v := range incoming {
		if strings.TrimSpace(dataString(existing, k)) != strings.TrimSpace(fmt.Sprint(v)) {
			return false
		}
	}
	return true
}
