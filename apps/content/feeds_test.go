package content

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestPublicFeedsOnlyExposePublishedAndBuildModelCard(t *testing.T) {
	const org = "hanzo"
	app := mountWithCMS(t, org)

	// Import 1 Draft paper + 1 Published paper, and 1 Draft post + 1 Published post.
	code, body := req(t, app, http.MethodPost, "/v1/content/import", org, map[string]any{
		"items": []map[string]any{
			{
				"kind":           "latex_paper",
				"slug":           "zen7-draft-secret",
				"raw_content":    sampleLatexPaper,
				"zoo_models":     "zen7-35b-a3b",
				"track":          "weight_only",
				"arxiv_category": "cs.LG",
				"publish":        false,
			},
			{
				"kind":           "latex_paper",
				"slug":           "zen7-published-paper",
				"raw_content":    sampleLatexPaper,
				"zoo_models":     "zen7-35b-a3b,zen7-mini-35b-a3b",
				"track":          "weight_only",
				"arxiv_id":       "2612.01234",
				"arxiv_category": "cs.LG",
				"doi":            "10.5555/hanzo.zen7.pub",
				"hip_refs":       "HIP-0311",
				"source_sha":     "deadbeef01",
				"publish":        true,
			},
			{
				"kind":        "blog_post",
				"slug":        "draft-post-hidden",
				"raw_content": sampleBlogMDX,
				"zoo_models":  "zen7-35b-a3b",
				"publish":     false,
			},
			{
				"kind":        "blog_post",
				"slug":        "zen7-launch-blog",
				"raw_content": sampleBlogMDX,
				"zoo_models":  "zen7-35b-a3b",
				"paper_slugs": "zen7-published-paper",
				"source_sha":  "blogsha02",
				"publish":     true,
			},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("seed import want 200, got %d (%s)", code, body)
	}

	// Anonymous (no org/user headers -> spec.Open!) GET /v1/content/feed/posts returns ONLY Published post.
	code, body = call(t, app, http.MethodGet, "/v1/content/feed/posts?org="+org, "", "", nil)
	if code != http.StatusOK {
		t.Fatalf("feed/posts want 200, got %d (%s)", code, body)
	}
	var posts FeedPostList
	if err := json.Unmarshal(body, &posts); err != nil {
		t.Fatalf("decode feed/posts: %v", err)
	}
	if posts.Count != 1 || posts.Data[0].Slug != "zen7-launch-blog" {
		t.Fatalf("feed/posts must return ONLY Published posts, got %+v", posts)
	}
	if posts.Data[0].Author != "Hanzo Research" || len(posts.Data[0].PaperSlugs) != 1 || posts.Data[0].PaperSlugs[0] != "zen7-published-paper" {
		t.Fatalf("unexpected feed post fields: %+v", posts.Data[0])
	}

	// Draft post returns 404 on single-item feed; Published post returns 200.
	if code, _ := call(t, app, http.MethodGet, "/v1/content/feed/posts/draft-post-hidden?org="+org, "", "", nil); code != http.StatusNotFound {
		t.Fatalf("draft post feed must be 404, got %d", code)
	}
	if code, _ := call(t, app, http.MethodGet, "/v1/content/feed/posts/zen7-launch-blog?org="+org, "", "", nil); code != http.StatusOK {
		t.Fatalf("published post feed want 200, got %d", code)
	}

	// Anonymous GET /v1/content/feed/papers returns ONLY Published paper with preview_html & BibTeX.
	code, body = call(t, app, http.MethodGet, "/v1/content/feed/papers?org="+org, "", "", nil)
	if code != http.StatusOK {
		t.Fatalf("feed/papers want 200, got %d (%s)", code, body)
	}
	var papers FeedPaperList
	if err := json.Unmarshal(body, &papers); err != nil {
		t.Fatalf("decode feed/papers: %v", err)
	}
	if papers.Count != 1 || papers.Data[0].Slug != "zen7-published-paper" {
		t.Fatalf("feed/papers must return ONLY Published papers, got %+v", papers)
	}
	p0 := papers.Data[0]
	if p0.ArxivID != "2612.01234" || p0.ArxivCategory != "cs.LG" || p0.Track != "weight_only" ||
		!strings.Contains(p0.BibTeX, "@article{") || !strings.Contains(p0.PreviewHTML, "latex-preview") {
		t.Fatalf("unexpected feed paper projection: %+v", p0)
	}

	// Draft paper returns 404 on single-item feed.
	if code, _ := call(t, app, http.MethodGet, "/v1/content/feed/papers/zen7-draft-secret?org="+org, "", "", nil); code != http.StatusNotFound {
		t.Fatalf("draft paper feed must be 404, got %d", code)
	}

	// Anonymous unified Model Card endpoint aggregates claims + Published papers + Published posts + BibTeX.
	code, body = call(t, app, http.MethodGet, "/v1/content/feed/model-cards/zen7-35b-a3b?org="+org, "", "", nil)
	if code != http.StatusOK {
		t.Fatalf("feed/model-cards want 200, got %d (%s)", code, body)
	}
	var mc FeedModelCard
	if err := json.Unmarshal(body, &mc); err != nil {
		t.Fatalf("decode model card: %v", err)
	}
	if mc.ModelID != "zen7-35b-a3b" || len(mc.Papers) != 1 || len(mc.Posts) != 1 || len(mc.Claims) != 2 {
		t.Fatalf("unexpected model card aggregation: %+v", mc)
	}
	if !strings.Contains(mc.BibTeX, "@article{zen7_published_paper") || mc.HuggingFaceURL != "https://huggingface.co/zenlm/zen7-35b-a3b" || mc.GitURL != "https://git.hanzo.ai/zenlm/zen7-35b-a3b" {
		t.Fatalf("unexpected model card metadata: %+v", mc)
	}
}
