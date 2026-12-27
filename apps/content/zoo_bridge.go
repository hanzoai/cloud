package content

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/sdk"
)

// zoo_bridge.go bridges explicitly published cms.Paper and cms.Post documents
// carrying non-empty zoo_models into the /v1/zoo curated citation claims flow.
//
// Privacy / explicit-publish invariant: claims are ONLY formatted and dispatched
// when the document's stored status is Published. Draft, In Review, Approved, and
// Archived documents NEVER fire a Zoo publish hook.

// ZooCitationClaim is one verified publication citation claim formatted for
// /v1/zoo/models/{id}/publish when a linked cms.Paper or cms.Post is published.
type ZooCitationClaim struct {
	// ID is the stable citation claim identifier ("paper-<slug>" or "post-<slug>").
	ID string `json:"id"`
	// ModelID is the target /v1/zoo/models/{id} slug this claim attaches to.
	ModelID string `json:"model_id"`
	// DocType is the source CMS document type ("cms.Paper" or "cms.Post").
	DocType string `json:"doctype"`
	// Slug is the source CMS document slug.
	Slug string `json:"slug"`
	// Track is the research evaluation track (architecture, weight_only,
	// adaptive_zen8, efficiency, safety, systems, or research for blog posts).
	Track string `json:"track"`
	// Label is the human-readable publication title shown on the model card.
	Label string `json:"label"`
	// Value is the canonical public citation URL or DOI for the publication.
	Value string `json:"value"`
	// ReceiptRef is the content digest pinning the publication artifact
	// (compiled_pdf_sha256 when present, otherwise source_sha).
	ReceiptRef string `json:"receipt_ref,omitempty"`
	// PublishedAt is the RFC3339 timestamp when the publication went live.
	PublishedAt string `json:"published_at,omitempty"`
	// Endpoint is the canonical Zoo API route targeted by this claim
	// ("/v1/zoo/models/{id}/publish").
	Endpoint string `json:"endpoint"`
}

// ZooBridgeResult reports the outcome of dispatching published paper/post claims
// to /v1/zoo/models/{id}/publish. It is best-effort and never rolls back a CMS
// status transition.
type ZooBridgeResult struct {
	// Status is one of "dispatched" (all claims delivered to a hook or Zoo plane
	// peer), "partial" (some claims delivered and some errored), "not_configured"
	// (claims formatted cleanly with no Zoo hook/peer wired yet), or "failed"
	// (every claim delivery attempt errored).
	Status string `json:"status"`
	// Claims is the list of verified citation claims formatted from the published
	// document's zoo_models list.
	Claims []ZooCitationClaim `json:"claims,omitempty"`
	// Dispatched is the number of claims accepted by the Zoo bridge hook or plane.
	Dispatched int `json:"dispatched"`
	// Errors lists per-claim delivery errors when a hook or peer returned one.
	Errors []string `json:"errors,omitempty"`
}

// ZooPublishHook receives a formatted citation claim when a cms.Paper or cms.Post
// with zoo_models is explicitly published. Register one in-process with
// RegisterZooPublishHook to wire /v1/zoo without cross-app import cycles.
type ZooPublishHook func(ctx context.Context, org string, claim ZooCitationClaim) error

type registeredZooHook struct {
	id uint64
	fn ZooPublishHook
}

var (
	zooHooksMu     sync.RWMutex
	zooHooksNextID uint64
	zooHooks       []registeredZooHook
)

// RegisterZooPublishHook registers an in-process Zoo claim dispatcher invoked
// whenever an explicitly published cms.Paper or cms.Post carries zoo_models.
// Returns an idempotent unregister function (useful in tests and graceful shutdown).
func RegisterZooPublishHook(fn ZooPublishHook) func() {
	if fn == nil {
		return func() {}
	}
	zooHooksMu.Lock()
	zooHooksNextID++
	id := zooHooksNextID
	zooHooks = append(zooHooks, registeredZooHook{id: id, fn: fn})
	zooHooksMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			zooHooksMu.Lock()
			defer zooHooksMu.Unlock()
			for i := range zooHooks {
				if zooHooks[i].id == id {
					zooHooks = append(zooHooks[:i], zooHooks[i+1:]...)
					return
				}
			}
		})
	}
}

func snapshotZooHooks() []ZooPublishHook {
	zooHooksMu.RLock()
	defer zooHooksMu.RUnlock()
	if len(zooHooks) == 0 {
		return nil
	}
	out := make([]ZooPublishHook, len(zooHooks))
	for i, h := range zooHooks {
		out[i] = h.fn
	}
	return out
}

// isDocPublished reports whether doc is explicitly in its live/published state.
// Draft, In Review, Approved, Queued, and Archived all return false.
func isDocPublished(id framework.ID, doc framework.Document) bool {
	st := statusOf(&doc)
	if id == DocTypePaper || id == DocTypePost {
		return st == PaperStatusPublished
	}
	return IsLive(st)
}

// FormatZooClaims constructs verified citation claims for an explicitly published
// cms.Paper or cms.Post carrying non-empty zoo_models. Returns nil for unpublished
// documents, other DocTypes, or documents with no zoo_models.
func FormatZooClaims(id framework.ID, doc framework.Document) []ZooCitationClaim {
	if id != DocTypePaper && id != DocTypePost {
		return nil
	}
	if !isDocPublished(id, doc) {
		return nil
	}
	models := splitCSV(dataString(doc.Data, "zoo_models"))
	if len(models) == 0 {
		return nil
	}

	slug := strings.TrimSpace(dataString(doc.Data, "slug"))
	if slug == "" {
		slug = strings.TrimSpace(doc.Name)
	}
	title := strings.TrimSpace(dataString(doc.Data, "title"))
	if title == "" {
		title = slug
	}
	prefix := "paper-"
	track := strings.TrimSpace(dataString(doc.Data, "track"))
	if id == DocTypePost {
		prefix = "post-"
		if track == "" {
			track = "research"
		}
	} else if track == "" {
		track = "architecture"
	}

	value := canonicalCitationValue(id, slug, doc.Data)
	receiptRef := strings.TrimSpace(dataString(doc.Data, "compiled_pdf_sha256"))
	if receiptRef == "" {
		receiptRef = strings.TrimSpace(dataString(doc.Data, "source_sha"))
	}
	publishedAt := strings.TrimSpace(dataString(doc.Data, "published_at"))

	seen := make(map[string]bool, len(models))
	claims := make([]ZooCitationClaim, 0, len(models))
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		claims = append(claims, ZooCitationClaim{
			ID:          prefix + slug,
			ModelID:     m,
			DocType:     id.String(),
			Slug:        slug,
			Track:       track,
			Label:       title,
			Value:       value,
			ReceiptRef:  receiptRef,
			PublishedAt: publishedAt,
			Endpoint:    "/v1/zoo/models/" + m + "/publish",
		})
	}
	return claims
}

func canonicalCitationValue(id framework.ID, slug string, data map[string]any) string {
	if doi := strings.TrimSpace(dataString(data, "doi")); doi != "" {
		if strings.HasPrefix(doi, "http://") || strings.HasPrefix(doi, "https://") {
			return doi
		}
		return "https://doi.org/" + strings.TrimPrefix(doi, "doi:")
	}
	if arxiv := strings.TrimSpace(dataString(data, "arxiv_id")); arxiv != "" {
		if strings.HasPrefix(arxiv, "http://") || strings.HasPrefix(arxiv, "https://") {
			return arxiv
		}
		return "https://arxiv.org/abs/" + strings.TrimPrefix(arxiv, "arXiv:")
	}
	if id == DocTypePost {
		return "https://blog.hanzo.ai/" + slug
	}
	return "https://papers.hanzo.ai/papers/" + slug
}

// DispatchZooClaims formats and dispatches /v1/zoo citation claims for an
// explicitly published cms.Paper or cms.Post with non-empty zoo_models. Returns
// nil when the document is not eligible (not Paper/Post, not Published, or no
// zoo_models). Never fails a transition or panics.
func DispatchZooClaims(ctx context.Context, org string, id framework.ID, doc framework.Document) *ZooBridgeResult {
	claims := FormatZooClaims(id, doc)
	if len(claims) == 0 {
		return nil
	}

	res := &ZooBridgeResult{
		Claims: claims,
	}

	hooks := snapshotZooHooks()
	if len(hooks) > 0 {
		for _, claim := range claims {
			claimOK := false
			for _, h := range hooks {
				if err := h(ctx, org, claim); err != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("%s (%s): %s", claim.ModelID, claim.ID, shortErr(err)))
				} else {
					claimOK = true
				}
			}
			if claimOK {
				res.Dispatched++
			}
		}
		res.Status = zooBridgeStatus(len(claims), res.Dispatched, len(res.Errors))
		return res
	}

	// No in-process hook registered: attempt optional in-process plane dispatch to
	// the "zoo" peer if mounted; fail closed as "not_configured" when absent.
	planeMissing := true
	for _, claim := range claims {
		_, err := cloud.Ask[ZooCitationClaim, map[string]any](
			cloud.For(ctx, org), "zoo", "zoo_model_publish_claim", &claim)
		if err == nil {
			planeMissing = false
			res.Dispatched++
			continue
		}
		if errors.Is(err, cloud.ErrNoPeer) {
			continue
		}
		planeMissing = false
		res.Errors = append(res.Errors, fmt.Sprintf("%s (%s): %s", claim.ModelID, claim.ID, shortErr(err)))
	}
	if planeMissing && res.Dispatched == 0 && len(res.Errors) == 0 {
		res.Status = "not_configured"
		return res
	}
	res.Status = zooBridgeStatus(len(claims), res.Dispatched, len(res.Errors))
	return res
}

func zooBridgeStatus(total, dispatched, errCount int) string {
	switch {
	case dispatched == total && errCount == 0:
		return "dispatched"
	case dispatched > 0:
		return "partial"
	default:
		return "failed"
	}
}
