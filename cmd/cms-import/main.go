package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type importItem struct {
	Kind               string `json:"kind"`
	SourceRepo         string `json:"source_repo,omitempty"`
	SourcePath         string `json:"source_path,omitempty"`
	SourceSHA          string `json:"source_sha,omitempty"`
	RawContent         string `json:"raw_content"`
	BibliographyBibtex string `json:"bibliography_bibtex,omitempty"`
	CoverLetterLatex   string `json:"cover_letter_latex,omitempty"`
	ZooModels          string `json:"zoo_models,omitempty"`
	Project            string `json:"project,omitempty"`
	Publish            bool   `json:"publish,omitempty"`
}

type importRequest struct {
	Items  []importItem `json:"items"`
	DryRun bool         `json:"dry_run,omitempty"`
}

type importResponse struct {
	Imported int      `json:"imported"`
	Updated  int      `json:"updated"`
	Skipped  int      `json:"skipped"`
	Errors   []string `json:"errors"`
}

func main() {
	blogDir := flag.String("blog-dir", "", "Directory of Markdown/MDX blog posts")
	papersDir := flag.String("papers-dir", "", "Directory of LaTeX (.tex) papers + sibling .bib files")
	apiBase := flag.String("api", envOr("HANZO_API_URL", "https://api.hanzo.ai"), "Hanzo Cloud API base URL")
	org := flag.String("org", os.Getenv("HANZO_ORG"), "Optional X-Org-Id header")
	repo := flag.String("repo", "", "Optional source_repo metadata URL")
	project := flag.String("project", "", "Optional project sub-scope")
	zooModels := flag.String("zoo-models", "", "Optional comma-separated /v1/zoo/models/{id} slugs")
	batchSize := flag.Int("batch-size", 25, "Items per POST /v1/content/import batch (1..200)")
	dryRun := flag.Bool("dry-run", false, "Validate and parse without writing to CMS")
	publish := flag.Bool("publish", false, "Publish imported items (default false -> Draft)")
	flag.Parse()

	if *blogDir == "" && *papersDir == "" {
		fmt.Fprintln(os.Stderr, "usage: cms-import [--blog-dir DIR] [--papers-dir DIR] [--dry-run] [--publish]")
		os.Exit(2)
	}
	if *batchSize <= 0 || *batchSize > 200 {
		*batchSize = 25
	}

	var items []importItem
	if *blogDir != "" {
		found, err := scanBlogDir(*blogDir, *repo, *project, *zooModels, *publish)
		must(err, "scan blog-dir")
		items = append(items, found...)
	}
	if *papersDir != "" {
		found, err := scanPapersDir(*papersDir, *repo, *project, *zooModels, *publish)
		must(err, "scan papers-dir")
		items = append(items, found...)
	}
	if len(items) == 0 {
		fmt.Println("No matching blog posts or LaTeX papers found.")
		return
	}

	token, err := resolveToken()
	must(err, "auth")

	endpoint := strings.TrimRight(*apiBase, "/") + "/v1/content/import"
	client := &http.Client{Timeout: 60 * time.Second}
	var total importResponse
	for start := 0; start < len(items); start += *batchSize {
		end := min(start+*batchSize, len(items))
		resp, err := postBatch(client, endpoint, token, *org, importRequest{Items: items[start:end], DryRun: *dryRun})
		must(err, fmt.Sprintf("batch %d..%d", start, end))
		total.Imported += resp.Imported
		total.Updated += resp.Updated
		total.Skipped += resp.Skipped
		total.Errors = append(total.Errors, resp.Errors...)
	}

	fmt.Printf("cms-import complete: scanned=%d imported=%d updated=%d skipped=%d errors=%d dry_run=%v publish=%v\n",
		len(items), total.Imported, total.Updated, total.Skipped, len(total.Errors), *dryRun, *publish)
	for _, e := range total.Errors {
		fmt.Fprintf(os.Stderr, "  error: %s\n", e)
	}
	if len(total.Errors) > 0 {
		os.Exit(1)
	}
}

func scanBlogDir(root, repo, project, zooModels string, publish bool) ([]importItem, error) {
	return scanDir(root, "blog_post", repo, project, zooModels, publish)
}

func scanPapersDir(root, repo, project, zooModels string, publish bool) ([]importItem, error) {
	return scanDir(root, "latex_paper", repo, project, zooModels, publish)
}

func scanDir(root, kind, repo, project, zooModels string, publish bool) ([]importItem, error) {
	var paths []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		n := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(n, ".") || n == "node_modules" || n == "vendor" || n == "dist" || n == "build" || (kind == "latex_paper" && n == "shared") {
				return filepath.SkipDir
			}
			return nil
		}
		low := strings.ToLower(n)
		ext := filepath.Ext(low)
		if (kind == "blog_post" && (ext == ".md" || ext == ".mdx")) || (kind == "latex_paper" && ext == ".tex" && !strings.HasPrefix(low, "cover")) {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)

	out := make([]importItem, 0, len(paths))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		if kind == "latex_paper" && !bytes.Contains(raw, []byte(`\begin{document}`)) && !bytes.Contains(raw, []byte(`\title{`)) {
			continue
		}
		rel, _ := filepath.Rel(root, p)
		sum := sha256.Sum256(raw)
		it := importItem{
			Kind: kind, SourceRepo: repo, SourcePath: filepath.ToSlash(rel),
			SourceSHA: hex.EncodeToString(sum[:]), RawContent: string(raw),
			ZooModels: zooModels, Project: project, Publish: publish,
		}
		if kind == "latex_paper" {
			dir := filepath.Dir(p)
			it.BibliographyBibtex = readSibling(dir, ".bib", "")
			it.CoverLetterLatex = readSibling(dir, ".tex", "cover")
		}
		out = append(out, it)
	}
	return out, nil
}

func readSibling(dir, ext, prefix string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if !e.IsDir() && filepath.Ext(name) == ext && (prefix == "" || strings.HasPrefix(name, prefix)) {
			if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
				return string(b)
			}
		}
	}
	return ""
}

func postBatch(client *http.Client, endpoint, token, org string, reqBody importRequest) (importResponse, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return importResponse{}, err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return importResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if o := strings.TrimSpace(org); o != "" {
		req.Header.Set("X-Org-Id", o)
	}
	resp, err := client.Do(req)
	if err != nil {
		return importResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return importResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return importResponse{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out importResponse
	return out, json.Unmarshal(body, &out)
}

func resolveToken() (string, error) {
	if tok := strings.TrimSpace(os.Getenv("HANZO_API_TOKEN")); tok != "" {
		return tok, nil
	}
	out, err := exec.Command("hanzo", "auth", "token").Output()
	if err != nil {
		return "", fmt.Errorf("set HANZO_API_TOKEN or run `hanzo auth login`: %w", err)
	}
	if tok := strings.TrimSpace(string(out)); tok != "" {
		return tok, nil
	}
	return "", fmt.Errorf("empty token from `hanzo auth token`")
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func must(err error, msg string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "cms-import: %s: %v\n", msg, err)
		os.Exit(1)
	}
}
