package content

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// feeds.go serves backend-driven public (spec.Open) feeds for published blog
// posts, published LaTeX papers, and unified per-model Model Cards so hanzo.ai,
// hanzo.blog, papers.hanzo.ai, zenlm.io, and Hugging Face READMEs all render
// from ONE live backend source of truth — zero hardcoded frontend lists.
//
// Security invariant: ONLY status == "Published" records are ever returned.
// Draft, In Review, Approved, and Archived documents are completely invisible
// (404 on single-item lookups), and private/internal fields (emails, cover
// letters, external_ids, source_path) are never serialized.

func init() {
	spec.Open("/v1/content/feed/posts", http.MethodGet)
	spec.Open("/v1/content/feed/posts/:slug", http.MethodGet)
	spec.Open("/v1/content/feed/papers", http.MethodGet)
	spec.Open("/v1/content/feed/papers/:slug", http.MethodGet)
	spec.Open("/v1/content/feed/model-cards/:model_id", http.MethodGet)
}

// FeedPostsQuery filters the public published posts/articles feed.
type FeedPostsQuery struct {
	// Org optionally selects the tenant org to read published posts from;
	// defaults to CONTENT_PUBLIC_ORG or the deployment brand.
	Org string `json:"org,omitempty"`
	// Project optionally filters posts to one brand/site sub-scope.
	Project string `json:"project,omitempty"`
	// Tag optionally filters posts containing a matching tag (case-insensitive).
	Tag string `json:"tag,omitempty"`
	// ZooModel optionally filters posts linked to a specific /v1/zoo/models/{id}.
	ZooModel string `json:"zoo_model,omitempty"`
	// Limit caps the number of returned posts (default 100, max 1000).
	Limit int `json:"limit,omitempty"`
}

// FeedPostQuery addresses one published post or article by slug.
type FeedPostQuery struct {
	// Slug is the published post or article URL slug from the path.
	Slug string `json:"slug"`
	// Org optionally selects the tenant org; defaults to CONTENT_PUBLIC_ORG or brand.
	Org string `json:"org,omitempty"`
}

// FeedPost is the public, sanitized projection of a Published cms.Post or cms.Article.
type FeedPost struct {
	// Slug is the stable public URL slug.
	Slug string `json:"slug"`
	// DocType is "cms.Post" or "cms.Article".
	DocType string `json:"doctype"`
	// Title is the public post headline.
	Title string `json:"title"`
	// Excerpt is the short summary/lead text.
	Excerpt string `json:"excerpt,omitempty"`
	// Body is the published post body (Markdown or rich text).
	Body string `json:"body,omitempty"`
	// Author is the resolved public display name of the author (never email).
	Author string `json:"author,omitempty"`
	// Tags is the normalized list of topical tags.
	Tags []string `json:"tags,omitempty"`
	// Category is the editorial category.
	Category string `json:"category,omitempty"`
	// FeaturedImage is the public hero image URL, when set.
	FeaturedImage string `json:"featured_image,omitempty"`
	// PublishedAt is the publication timestamp.
	PublishedAt string `json:"published_at,omitempty"`
	// ZooModels is the list of linked /v1/zoo/models/{id} slugs.
	ZooModels []string `json:"zoo_models,omitempty"`
	// PaperSlugs is the list of linked cms.Paper slugs.
	PaperSlugs []string `json:"paper_slugs,omitempty"`
	// CanonicalURL is the canonical public URL (https://blog.hanzo.ai/<slug>).
	CanonicalURL string `json:"canonical_url"`
	// SourceRepo is the public source repository URL, when set.
	SourceRepo string `json:"source_repo,omitempty"`
}

// FeedPostList is the public list envelope for GET /v1/content/feed/posts.
type FeedPostList struct {
	// Data is the list of Published posts and articles, newest first.
	Data []FeedPost `json:"data"`
	// Count is the number of published items returned.
	Count int `json:"count"`
}

// FeedPapersQuery filters the public published LaTeX papers feed.
type FeedPapersQuery struct {
	// Org optionally selects the tenant org; defaults to CONTENT_PUBLIC_ORG or brand.
	Org string `json:"org,omitempty"`
	// Project optionally filters papers to one brand/site sub-scope.
	Project string `json:"project,omitempty"`
	// Track optionally filters papers by HIP-0311 track (architecture, weight_only,
	// adaptive_zen8, efficiency, safety, systems).
	Track string `json:"track,omitempty"`
	// ZooModel optionally filters papers linked to a specific /v1/zoo/models/{id}.
	ZooModel string `json:"zoo_model,omitempty"`
	// Tag optionally filters papers containing a matching tag.
	Tag string `json:"tag,omitempty"`
	// Limit caps the number of returned papers (default 100, max 1000).
	Limit int `json:"limit,omitempty"`
}

// FeedPaperQuery addresses one published LaTeX paper by slug.
type FeedPaperQuery struct {
	// Slug is the published cms.Paper URL slug from the path.
	Slug string `json:"slug"`
	// Org optionally selects the tenant org; defaults to CONTENT_PUBLIC_ORG or brand.
	Org string `json:"org,omitempty"`
}

// FeedPaper is the public, sanitized projection of a Published cms.Paper.
type FeedPaper struct {
	// Slug is the stable public paper slug.
	Slug string `json:"slug"`
	// Title is the paper title.
	Title string `json:"title"`
	// Abstract is the paper abstract.
	Abstract string `json:"abstract,omitempty"`
	// Authors is the ordered list of public author display names.
	Authors []string `json:"authors,omitempty"`
	// PublishedAt is the publication timestamp.
	PublishedAt string `json:"published_at,omitempty"`
	// ArxivID is the arXiv identifier, when assigned.
	ArxivID string `json:"arxiv_id,omitempty"`
	// ArxivCategory is the primary arXiv subject class, when assigned.
	ArxivCategory string `json:"arxiv_category,omitempty"`
	// DOI is the Digital Object Identifier, when assigned.
	DOI string `json:"doi,omitempty"`
	// HIPRefs is the list of Hanzo Improvement Proposal references.
	HIPRefs []string `json:"hip_refs,omitempty"`
	// ZooModels is the list of linked /v1/zoo/models/{id} slugs.
	ZooModels []string `json:"zoo_models,omitempty"`
	// Track is the HIP-0311 research track.
	Track string `json:"track"`
	// Edition is the publication edition mode (review-covered, arxiv-preprint, both).
	Edition string `json:"edition,omitempty"`
	// PreambleStyle is the LaTeX preamble style.
	PreambleStyle string `json:"preamble_style,omitempty"`
	// BibTeX is copy-ready BibTeX citation metadata for this paper.
	BibTeX string `json:"bibtex"`
	// PreviewHTML is the sanitized KaTeX/MathJax-ready HTML rendering of latex_source.
	PreviewHTML string `json:"preview_html,omitempty"`
	// ReviewPDFURL is the public URL of the compiled review-edition PDF artifact, when linked.
	ReviewPDFURL string `json:"review_pdf_url,omitempty"`
	// PreprintPDFURL is the public URL of the arXiv preprint PDF artifact, when linked.
	PreprintPDFURL string `json:"preprint_pdf_url,omitempty"`
	// CompiledPDFSHA256 is the SHA-256 digest of the compiled PDF artifact, when available.
	CompiledPDFSHA256 string `json:"compiled_pdf_sha256,omitempty"`
	// CanonicalURL is the canonical public paper URL (https://papers.hanzo.ai/papers/<slug>).
	CanonicalURL string `json:"canonical_url"`
	// SourceRepo is the public source repository URL, when set.
	SourceRepo string `json:"source_repo,omitempty"`
	// Tags is the list of topical tags.
	Tags []string `json:"tags,omitempty"`
}

// FeedPaperList is the public list envelope for GET /v1/content/feed/papers.
type FeedPaperList struct {
	// Data is the list of Published papers, newest first.
	Data []FeedPaper `json:"data"`
	// Count is the number of published papers returned.
	Count int `json:"count"`
}

// ModelCardQuery addresses a unified public Model Card by /v1/zoo model_id.
type ModelCardQuery struct {
	// ModelID is the /v1/zoo/models/{id} model slug from the path.
	ModelID string `json:"model_id"`
	// Org optionally selects the tenant org; defaults to CONTENT_PUBLIC_ORG or brand.
	Org string `json:"org,omitempty"`
}

// FeedModelCard is the unified backend-driven Model Card combining published
// citation claims, linked Published papers, linked Published blog posts,
// copy-ready BibTeX, and canonical Git/Hugging Face metadata.
type FeedModelCard struct {
	// ModelID is the canonical /v1/zoo model identifier.
	ModelID string `json:"model_id"`
	// CanonicalOrg is the official publisher attribution string.
	CanonicalOrg string `json:"canonical_org"`
	// HuggingFaceURL is the canonical Hugging Face repository URL for this model.
	HuggingFaceURL string `json:"huggingface_url"`
	// GitURL is the canonical Hanzo Factory repository URL for this model.
	GitURL string `json:"git_url"`
	// ZooURL is the canonical /v1/zoo API path for this model.
	ZooURL string `json:"zoo_url"`
	// Claims is the list of verified citation claims derived from linked Published
	// papers and blog posts.
	Claims []ZooCitationClaim `json:"claims,omitempty"`
	// Papers is the list of Published cms.Paper records linked to ModelID.
	Papers []FeedPaper `json:"papers,omitempty"`
	// Posts is the list of Published cms.Post records linked to ModelID.
	Posts []FeedPost `json:"posts,omitempty"`
	// BibTeX is the concatenated copy-ready BibTeX for all linked Published papers.
	BibTeX string `json:"bibtex,omitempty"`
	// GeneratedAt is the RFC3339 timestamp when this live Model Card was assembled.
	GeneratedAt string `json:"generated_at"`
}

// GetFeedPosts serves the public feed of Published cms.Post and cms.Article
// documents (spec.Open). Drafts and internal fields are strictly excluded.
func (o contentOps) getFeedPosts(ctx context.Context, in *FeedPostsQuery) (*FeedPostList, error) {
	org := o.feedOrg(in.Org)
	limit := limitOf(in.Limit, 100)
	project := strings.TrimSpace(in.Project)
	tag := strings.ToLower(strings.TrimSpace(in.Tag))
	zooModel := strings.ToLower(strings.TrimSpace(in.ZooModel))

	authors := loadPublicAuthorMap(ctx, org)
	var items []FeedPost

	for _, dt := range []framework.ID{DocTypePost, DocTypeArticle} {
		if !framework.Installed(ctx, org, dt) {
			continue
		}
		filters := map[string]string{StatusField: PaperStatusPublished}
		if project != "" {
			filters["project"] = project
		}
		docs, err := framework.Search(ctx, org, dt, filters, limit)
		if err != nil {
			continue
		}
		for _, d := range docs {
			if statusOf(&d) != PaperStatusPublished {
				continue // defense in depth
			}
			fp := feedPostFromDoc(dt, d, authors)
			if tag != "" && !containsFold(fp.Tags, tag) {
				continue
			}
			if zooModel != "" && !containsFold(fp.ZooModels, zooModel) {
				continue
			}
			items = append(items, fp)
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].PublishedAt > items[j].PublishedAt })
	if len(items) > limit {
		items = items[:limit]
	}
	return &FeedPostList{Data: items, Count: len(items)}, nil
}

// GetFeedPost serves one Published cms.Post or cms.Article by slug (spec.Open).
// Unpublished or missing items answer 404.
func (o contentOps) getFeedPost(ctx context.Context, in *FeedPostQuery) (*FeedPost, error) {
	org := o.feedOrg(in.Org)
	slug := decodeSeg(in.Slug)
	if slug == "" {
		return nil, zip.ErrBadRequest("slug is required")
	}
	authors := loadPublicAuthorMap(ctx, org)
	for _, dt := range []framework.ID{DocTypePost, DocTypeArticle} {
		if !framework.Installed(ctx, org, dt) {
			continue
		}
		doc, err := framework.Get(ctx, org, dt, slug)
		if err != nil {
			continue
		}
		if statusOf(&doc) != PaperStatusPublished {
			return nil, zip.ErrNotFound("post not found")
		}
		fp := feedPostFromDoc(dt, doc, authors)
		return &fp, nil
	}
	return nil, zip.ErrNotFound("post not found")
}

// GetFeedPapers serves the public feed of Published cms.Paper manuscripts
// (spec.Open). Draft, In Review, and Approved manuscripts are strictly excluded.
func (o contentOps) getFeedPapers(ctx context.Context, in *FeedPapersQuery) (*FeedPaperList, error) {
	org := o.feedOrg(in.Org)
	limit := limitOf(in.Limit, 100)
	project := strings.TrimSpace(in.Project)
	track := strings.ToLower(strings.TrimSpace(in.Track))
	tag := strings.ToLower(strings.TrimSpace(in.Tag))
	zooModel := strings.ToLower(strings.TrimSpace(in.ZooModel))

	var items []FeedPaper
	if framework.Installed(ctx, org, DocTypePaper) {
		filters := map[string]string{StatusField: PaperStatusPublished}
		if project != "" {
			filters["project"] = project
		}
		docs, err := framework.Search(ctx, org, DocTypePaper, filters, limit)
		if err == nil {
			authors := loadPublicAuthorMap(ctx, org)
			media := loadPublicMediaMap(ctx, org)
			for _, d := range docs {
				if statusOf(&d) != PaperStatusPublished {
					continue
				}
				fp := feedPaperFromDoc(d, authors, media)
				if track != "" && strings.ToLower(fp.Track) != track {
					continue
				}
				if tag != "" && !containsFold(fp.Tags, tag) {
					continue
				}
				if zooModel != "" && !containsFold(fp.ZooModels, zooModel) {
					continue
				}
				items = append(items, fp)
			}
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].PublishedAt > items[j].PublishedAt })
	if len(items) > limit {
		items = items[:limit]
	}
	return &FeedPaperList{Data: items, Count: len(items)}, nil
}

// GetFeedPaper serves one Published cms.Paper by slug (spec.Open). Unpublished
// or missing manuscripts answer 404.
func (o contentOps) getFeedPaper(ctx context.Context, in *FeedPaperQuery) (*FeedPaper, error) {
	org := o.feedOrg(in.Org)
	slug := decodeSeg(in.Slug)
	if slug == "" {
		return nil, zip.ErrBadRequest("slug is required")
	}
	if !framework.Installed(ctx, org, DocTypePaper) {
		return nil, zip.ErrNotFound("paper not found")
	}
	doc, err := framework.Get(ctx, org, DocTypePaper, slug)
	if err != nil || statusOf(&doc) != PaperStatusPublished {
		return nil, zip.ErrNotFound("paper not found")
	}
	authors := loadPublicAuthorMap(ctx, org)
	media := loadPublicMediaMap(ctx, org)
	fp := feedPaperFromDoc(doc, authors, media)
	return &fp, nil
}

// GetFeedModelCard assembles a unified live Model Card for model_id (spec.Open)
// combining all Published cms.Paper manuscripts, Published cms.Post articles,
// verified citation claims, BibTeX entries, and canonical repository links.
func (o contentOps) getFeedModelCard(ctx context.Context, in *ModelCardQuery) (*FeedModelCard, error) {
	org := o.feedOrg(in.Org)
	modelID := decodeSeg(in.ModelID)
	if modelID == "" {
		return nil, zip.ErrBadRequest("model_id is required")
	}

	authors := loadPublicAuthorMap(ctx, org)
	media := loadPublicMediaMap(ctx, org)

	var papers []FeedPaper
	var posts []FeedPost
	var claims []ZooCitationClaim
	var bibEntries []string

	if framework.Installed(ctx, org, DocTypePaper) {
		docs, err := framework.Search(ctx, org, DocTypePaper, map[string]string{StatusField: PaperStatusPublished}, 200)
		if err == nil {
			for _, d := range docs {
				if statusOf(&d) != PaperStatusPublished {
					continue
				}
				fp := feedPaperFromDoc(d, authors, media)
				if !containsFold(fp.ZooModels, modelID) {
					continue
				}
				papers = append(papers, fp)
				if strings.TrimSpace(fp.BibTeX) != "" {
					bibEntries = append(bibEntries, strings.TrimSpace(fp.BibTeX))
				}
				for _, c := range FormatZooClaims(DocTypePaper, d) {
					if strings.EqualFold(c.ModelID, modelID) {
						claims = append(claims, c)
					}
				}
			}
		}
	}

	if framework.Installed(ctx, org, DocTypePost) {
		docs, err := framework.Search(ctx, org, DocTypePost, map[string]string{StatusField: PaperStatusPublished}, 200)
		if err == nil {
			for _, d := range docs {
				if statusOf(&d) != PaperStatusPublished {
					continue
				}
				fp := feedPostFromDoc(DocTypePost, d, authors)
				if !containsFold(fp.ZooModels, modelID) {
					continue
				}
				posts = append(posts, fp)
				for _, c := range FormatZooClaims(DocTypePost, d) {
					if strings.EqualFold(c.ModelID, modelID) {
						claims = append(claims, c)
					}
				}
			}
		}
	}

	return &FeedModelCard{
		ModelID:        modelID,
		CanonicalOrg:   "Hanzo AI, Inc. · San Francisco, CA",
		HuggingFaceURL: "https://huggingface.co/zenlm/" + modelID,
		GitURL:         "https://git.hanzo.ai/zenlm/" + modelID,
		ZooURL:         "/v1/zoo/models/" + modelID,
		Claims:         claims,
		Papers:         papers,
		Posts:          posts,
		BibTeX:         strings.Join(bibEntries, "\n\n"),
		GeneratedAt:    time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (o contentOps) feedOrg(requested string) string {
	if s := strings.TrimSpace(requested); s != "" {
		return s
	}
	if s := strings.TrimSpace(env.Or("CONTENT_PUBLIC_ORG", "")); s != "" {
		return s
	}
	if o.s != nil && strings.TrimSpace(o.s.Brand) != "" {
		return strings.TrimSpace(o.s.Brand)
	}
	return "hanzo"
}

func loadPublicAuthorMap(ctx context.Context, org string) map[string]string {
	out := map[string]string{}
	if !framework.Installed(ctx, org, DocTypeAuthor) {
		return out
	}
	docs, err := framework.Search(ctx, org, DocTypeAuthor, nil, 500)
	if err != nil {
		return out
	}
	for _, d := range docs {
		if name := strings.TrimSpace(dataString(d.Data, "name")); name != "" {
			out[d.Name] = name
		}
	}
	return out
}

func loadPublicMediaMap(ctx context.Context, org string) map[string]string {
	out := map[string]string{}
	if !framework.Installed(ctx, org, DocTypeMedia) {
		return out
	}
	docs, err := framework.Search(ctx, org, DocTypeMedia, nil, 500)
	if err != nil {
		return out
	}
	for _, d := range docs {
		if fileURL := strings.TrimSpace(dataString(d.Data, "file")); fileURL != "" {
			out[d.Name] = fileURL
		}
	}
	return out
}

func feedPostFromDoc(dt framework.ID, d framework.Document, authors map[string]string) FeedPost {
	slug := firstNonEmpty(dataString(d.Data, "slug"), d.Name)
	authorName := authors[dataString(d.Data, "author")]
	return FeedPost{
		Slug:          slug,
		DocType:       dt.String(),
		Title:         dataString(d.Data, "title"),
		Excerpt:       dataString(d.Data, "excerpt"),
		Body:          dataString(d.Data, "body"),
		Author:        authorName,
		Tags:          splitCSV(dataString(d.Data, "tags")),
		Category:      dataString(d.Data, "category"),
		FeaturedImage: dataString(d.Data, "featured_image"),
		PublishedAt:   dataString(d.Data, "published_at"),
		ZooModels:     splitCSV(dataString(d.Data, "zoo_models")),
		PaperSlugs:    splitCSV(dataString(d.Data, "paper_slugs")),
		CanonicalURL:  "https://blog.hanzo.ai/" + slug,
		SourceRepo:    dataString(d.Data, "source_repo"),
	}
}

func feedPaperFromDoc(d framework.Document, authors, media map[string]string) FeedPaper {
	slug := firstNonEmpty(dataString(d.Data, "slug"), d.Name)
	var authorList []string
	if primary := authors[dataString(d.Data, "author")]; primary != "" {
		authorList = append(authorList, primary)
	}
	for _, co := range splitCSV(dataString(d.Data, "co_authors")) {
		authorList = append(authorList, co)
	}
	latexSrc := dataString(d.Data, "latex_source")
	previewHTML := ""
	if strings.TrimSpace(latexSrc) != "" {
		previewHTML = ParseLatex(latexSrc).PreviewHTML
	}
	track := firstNonEmpty(dataString(d.Data, "track"), "architecture")
	canonicalURL := "https://papers.hanzo.ai/papers/" + slug
	bibtex := buildPaperBibTeX(slug, dataString(d.Data, "title"), authorList, dataString(d.Data, "published_at"), dataString(d.Data, "arxiv_id"), dataString(d.Data, "doi"), canonicalURL)

	return FeedPaper{
		Slug:              slug,
		Title:             dataString(d.Data, "title"),
		Abstract:          dataString(d.Data, "abstract"),
		Authors:           authorList,
		PublishedAt:       dataString(d.Data, "published_at"),
		ArxivID:           dataString(d.Data, "arxiv_id"),
		ArxivCategory:     dataString(d.Data, "arxiv_category"),
		DOI:               dataString(d.Data, "doi"),
		HIPRefs:           splitCSV(dataString(d.Data, "hip_refs")),
		ZooModels:         splitCSV(dataString(d.Data, "zoo_models")),
		Track:             track,
		Edition:           dataString(d.Data, "edition"),
		PreambleStyle:     dataString(d.Data, "preamble_style"),
		BibTeX:            bibtex,
		PreviewHTML:       previewHTML,
		ReviewPDFURL:      media[dataString(d.Data, "pdf_artifact")],
		PreprintPDFURL:    media[dataString(d.Data, "preprint_pdf")],
		CompiledPDFSHA256: dataString(d.Data, "compiled_pdf_sha256"),
		CanonicalURL:      canonicalURL,
		SourceRepo:        dataString(d.Data, "source_repo"),
		Tags:              splitCSV(dataString(d.Data, "tags")),
	}
}

func buildPaperBibTeX(slug, title string, authors []string, publishedAt, arxivID, doi, url string) string {
	year := "2026"
	if len(publishedAt) >= 4 {
		year = publishedAt[:4]
	}
	authorStr := "Hanzo AI Research"
	if len(authors) > 0 {
		authorStr = strings.Join(authors, " and ")
	}
	key := strings.ReplaceAll(slugify(slug), "-", "_")
	if key == "" {
		key = "hanzo_paper"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "@article{%s,\n", key)
	fmt.Fprintf(&b, "  title={%s},\n", title)
	fmt.Fprintf(&b, "  author={%s},\n", authorStr)
	fmt.Fprintf(&b, "  year={%s},\n", year)
	if arxivID != "" {
		fmt.Fprintf(&b, "  eprint={%s},\n  archivePrefix={arXiv},\n", arxivID)
	}
	if doi != "" {
		fmt.Fprintf(&b, "  doi={%s},\n", doi)
	}
	fmt.Fprintf(&b, "  url={%s}\n}", url)
	return b.String()
}

func containsFold(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}
