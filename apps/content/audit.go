package content

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// audit.go implements the fail-closed pre-publish Brand, Privacy, and HIP-0311
// Scientific Honesty audit gate. It is exposed directly at POST /v1/content/audit
// AND enforced automatically before any content item may transition to Published
// or pass arXiv submission packaging (arxiv_ready).

// errAuditFailed signals that pre-publish audit found one or more blocking
// error-severity violations (mapped to HTTP 422 by opErr).
var errAuditFailed = errors.New("content: pre-publish audit failed")

// AuditInput is the request body for POST /v1/content/audit. Callers may supply
// inline title/content fields OR reference a stored CMS/marketing item via
// doctype + slug.
type AuditInput struct {
	// DocType optionally identifies a stored document type (for example
	// "cms.Paper", "Paper", "cms.Post", or "marketing.SocialPost") when auditing
	// a persisted item by slug.
	DocType string `json:"doctype,omitempty"`
	// Slug optionally names a stored document to load from the caller org when
	// inline content is omitted.
	Slug string `json:"slug,omitempty"`
	// Title is the headline or paper title to audit.
	Title string `json:"title,omitempty"`
	// Content is the body, Markdown, LaTeX, or BibTeX source text to audit.
	Content string `json:"content,omitempty"`
	// Track is the declared HIP-0311 research evaluation track (architecture,
	// weight_only, adaptive_zen8, efficiency, safety, systems).
	Track string `json:"track,omitempty"`
	// ZooModels is the comma-separated list of /v1/zoo/models/{id} slugs linked
	// to this content item.
	ZooModels string `json:"zoo_models,omitempty"`
	// Tags is optional comma-separated topical tags providing domain context
	// (such as "lux" for Lux vocabulary enforcement).
	Tags string `json:"tags,omitempty"`
}

// AuditFinding describes a single policy violation or advisory emitted by the
// pre-publish brand, privacy, and scientific honesty audit.
type AuditFinding struct {
	// Severity is "error" (fail-closed: blocks Published transitions and
	// arxiv_ready) or "warning" (advisory only).
	Severity string `json:"severity"`
	// Code is the stable machine-readable rule identifier (for example
	// "privacy_lan_ip", "brand_leadership_co_ceo", "hip0311_missing_track").
	Code string `json:"code"`
	// Message explains why the rule triggered and how to remediate it.
	Message string `json:"message"`
	// Excerpt is a short, redacted snippet showing the matched text.
	Excerpt string `json:"excerpt,omitempty"`
}

// AuditResult is the structured verdict returned by POST /v1/content/audit and
// embedded in arXiv submission packaging responses.
type AuditResult struct {
	// Passed is true iff zero error-severity findings were detected.
	Passed bool `json:"passed"`
	// Findings lists every privacy, brand, taxonomy, or HIP-0311 issue detected.
	Findings []AuditFinding `json:"findings,omitempty"`
}

// PostAudit runs the fail-closed privacy/ops leak guard, brand & taxonomy guard,
// and HIP-0311 scientific honesty guard on inline text or a stored CMS item.
func (o contentOps) postAudit(ctx context.Context, in *AuditInput) (*AuditResult, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	input := *in
	if strings.TrimSpace(input.Content) == "" && strings.TrimSpace(input.Title) == "" && strings.TrimSpace(input.Slug) != "" {
		dtAddr := strings.TrimSpace(input.DocType)
		if dtAddr == "" {
			dtAddr = DocTypePaper.String()
		}
		id, ok := publishable(dtAddr)
		if !ok {
			return nil, zip.ErrNotFound("unknown content type: " + dtAddr)
		}
		doc, gerr := framework.Get(ctx, org, id, strings.TrimSpace(input.Slug))
		if gerr != nil {
			return nil, opErr(gerr)
		}
		res := AuditDocument(id, doc)
		return &res, nil
	}
	res := AuditContent(input)
	return &res, nil
}

// AuditDocument audits a stored CMS or marketing document before publication.
func AuditDocument(id framework.ID, doc framework.Document) AuditResult {
	var parts []string
	for _, k := range []string{"title", "abstract", "body", "caption", "brief", "excerpt", "teaser", "latex_source", "cover_letter_latex", "bibliography_bibtex"} {
		if v := strings.TrimSpace(dataString(doc.Data, k)); v != "" {
			parts = append(parts, v)
		}
	}
	return AuditContent(AuditInput{
		DocType:   id.String(),
		Slug:      doc.Name,
		Title:     dataString(doc.Data, "title"),
		Content:   strings.Join(parts, "\n\n"),
		Track:     dataString(doc.Data, "track"),
		ZooModels: dataString(doc.Data, "zoo_models"),
		Tags:      dataString(doc.Data, "tags"),
	})
}

var (
	// Privacy & ops leak patterns.
	rePrivateIP = regexp.MustCompile(`\b(?:10\.0\.0\.\d{1,3}|10\.42\.\d{1,3}\.\d{1,3}|10\.43\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3})\b`)
	reStreet    = regexp.MustCompile(`\b\d{2,5}\s+[A-Z][A-Za-z0-9.\- ]{1,36}\s+(?:Street|St\.|Avenue|Ave\.|Boulevard|Blvd\.|Road|Rd\.|Drive|Dr\.|Lane|Ln\.|Court|Ct\.|Parkway|Pkwy\.|Suite|Ste\.)\b`)
	reZipCode   = regexp.MustCompile(`(?i)(?:,\s*(?:AL|AK|AZ|AR|CA|CO|CT|DE|FL|GA|HI|ID|IL|IN|IA|KS|KY|LA|ME|MD|MA|MI|MN|MS|MO|MT|NE|NV|NH|NJ|NM|NY|NC|ND|OH|OK|OR|PA|RI|SC|SD|TN|TX|UT|VT|VA|WA|WV|WI|WY)\s+\d{5}(?:-\d{4})?\b|\bzip(?:\s+code)?\s*[:#]\s*\d{5}(?:-\d{4})?\b)`)
	reSecret    = regexp.MustCompile(`(?:\bsk-[A-Za-z0-9_-]{20,}\b|\bhz_[A-Za-z0-9_-]{16,}\b|\bghp_[A-Za-z0-9]{20,}\b|\bhf_[A-Za-z0-9]{20,}\b|\bAKIA[0-9A-Z]{16}\b|-----BEGIN [A-Z ]*PRIVATE KEY-----)`)
	reInternal  = regexp.MustCompile(`(?i)(?:\b[a-z0-9-]+\.hanzo\.zt\b|\b[a-z0-9-]+\.svc\.cluster\.local\b|\b(?:dgx|evo|van|isis|spark|halo|ra)\.(?:local|lan|internal|zt)\b|\b127\.0\.0\.1:2224\b)`)

	// Brand & taxonomy patterns.
	reCoCEO      = regexp.MustCompile(`(?i)\bco[\s-]?ceo\b`)
	reZachCEO    = regexp.MustCompile(`(?i)(?:\bzach(?:ary)?\s+kelling\s*(?:,|\(|—|-|\bis\b|\bas\b)\s*(?:the\s+)?(?:co[\s-]?)?ceo\b|\b(?:co[\s-]?)?ceo\s*[:,\-–—]?\s*zach(?:ary)?\s+kelling\b)`)
	reDroppedZen = regexp.MustCompile(`(?i)(?:\bzen[\s-]*6\.5\b|\bzen[\s-]*6[\s-]+flash\b|\bzen[\s-]*6[\s-]+125b\b|\b125b[\s-]*a6b\b)`)
	reLuxContext = regexp.MustCompile(`(?i)\b(?:lux|luxdao|luxfi|luxd|lux\.network)\b`)
	reLuxSubnet  = regexp.MustCompile(`(?i)\bsubnets?\b`)

	// HIP-0311 scientific honesty patterns.
	reZen78Ref       = regexp.MustCompile(`(?i)\bzen[\s-]*[78]\b`)
	reBenchmarkClaim = regexp.MustCompile(`(?i)\b(?:mmlu|gsm8k|humaneval|swe-bench|livecodebench|gpqa|aime|math-?500|benchmark|eval(?:uation)?\s+score|pass@1|accuracy\s*(?:of|:|=|\d)|hanzo-gate)\b`)
	reExplicitTrack  = regexp.MustCompile(`(?i)\b(?:weight_only|adaptive_zen8)\b`)
	reAdaptiveFlag   = regexp.MustCompile(`(?i)\b(?:HMEM\s*=\s*ON|TTT\s*=\s*ON)\b`)
)

// AuditContent evaluates text against all privacy, brand, taxonomy, and
// HIP-0311 scientific honesty rules. Pure function — zero I/O.
func AuditContent(in AuditInput) AuditResult {
	combined := strings.TrimSpace(strings.Join([]string{in.Title, in.Content}, "\n"))
	meta := strings.TrimSpace(strings.Join([]string{in.Title, in.Slug, in.Tags, in.ZooModels, in.Content}, "\n"))
	var findings []AuditFinding
	addErr := func(code, msg, excerpt string) {
		findings = append(findings, AuditFinding{
			Severity: "error",
			Code:     code,
			Message:  msg,
			Excerpt:  boundExcerpt(excerpt),
		})
	}

	// 1. Privacy & ops leak guard.
	if m := rePrivateIP.FindString(combined); m != "" {
		addErr("privacy_lan_ip", "Private LAN or cluster IP address must not appear in published content.", m)
	}
	if m := reStreet.FindString(combined); m != "" {
		addErr("privacy_street_address", "Street address detected; use canonical city/state only (Hanzo AI, Inc. · San Francisco, CA).", m)
	}
	if m := reZipCode.FindString(combined); m != "" {
		addErr("privacy_zip_code", "Postal/ZIP code detected; street addresses and ZIP codes are forbidden in published content.", m)
	}
	if m := reSecret.FindString(combined); m != "" {
		addErr("privacy_secret_token", "Potential API token, credential, or private key detected in content.", redactSecret(m))
	}
	if m := reInternal.FindString(combined); m != "" {
		addErr("privacy_internal_hostname", "Internal lab, ZT, or cluster hostname must not leak into published content.", m)
	}

	// 2. Brand & taxonomy guard.
	if m := reCoCEO.FindString(combined); m != "" {
		addErr("brand_leadership_co_ceo", "Leadership rule violation: Antje Worring is sole CEO; Zach Kelling is Founding CTO (no co-CEO).", m)
	}
	if m := reZachCEO.FindString(combined); m != "" {
		addErr("brand_leadership_title", "Leadership rule violation: Zach Kelling is Founding CTO; Antje Worring is sole CEO.", m)
	}
	if m := reDroppedZen.FindString(combined); m != "" {
		addErr("brand_dropped_taxonomy", "Dropped model taxonomy detected (Zen 6.5 / Zen 6 Flash / Zen 6 125B / 125B-A6B must not be published).", m)
	}
	if reLuxContext.MatchString(meta) {
		if m := reLuxSubnet.FindString(combined); m != "" {
			addErr("brand_lux_subnet", "Lux vocabulary rule: use 'chain' or 'L1' instead of forbidden 'subnet' terminology.", m)
		}
	}

	// 3. HIP-0311 scientific honesty guard.
	track := strings.ToLower(strings.TrimSpace(in.Track))
	if reZen78Ref.MatchString(meta) && reBenchmarkClaim.MatchString(combined) {
		if track == "" && !reExplicitTrack.MatchString(combined) {
			addErr("hip0311_missing_track", "HIP-0311 requires an explicit evaluation track (weight_only vs adaptive_zen8 vs architecture) when reporting Zen 7/8 benchmark results.", reBenchmarkClaim.FindString(combined))
		}
	}
	if track == "weight_only" {
		if m := reAdaptiveFlag.FindString(combined); m != "" {
			addErr("hip0311_track_mixing", "HIP-0311 violation: weight_only track must keep HMEM=OFF and TTT=OFF (never mix adaptive_zen8 flags into weight_only).", m)
		}
	}

	passed := true
	for _, f := range findings {
		if f.Severity == "error" {
			passed = false
			break
		}
	}
	return AuditResult{Passed: passed, Findings: findings}
}

func formatAuditError(res AuditResult) error {
	var parts []string
	for _, f := range res.Findings {
		if f.Severity == "error" {
			parts = append(parts, fmt.Sprintf("%s: %s", f.Code, f.Message))
		}
	}
	return fmt.Errorf("%w: %s", errAuditFailed, strings.Join(parts, "; "))
}

func boundExcerpt(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 80 {
		return s[:77] + "..."
	}
	return s
}

func redactSecret(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 8 {
		return "[redacted]"
	}
	return s[:4] + "..." + s[len(s)-4:]
}
