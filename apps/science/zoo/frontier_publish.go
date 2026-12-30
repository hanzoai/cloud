package zoo

// frontier_publish.go — Editorial Publication Gate for /v1/zoo models:
// POST /v1/zoo/models/:id/publish and DELETE /v1/zoo/models/:id/publish/:claim_id,
// strict public claim sanitization, and fail-closed dual-format 12/12 receipt gating.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"zap-proto.io/zip"
)

func isPublicAnnouncementKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "announcement", "release", "published":
		return true
	default:
		return false
	}
}

func sanitizePublicClaims(claims []PublishedClaim) []PublishedClaim {
	if len(claims) == 0 {
		return nil
	}
	out := make([]PublishedClaim, 0, len(claims))
	for _, c := range claims {
		track := strings.ToLower(strings.TrimSpace(c.Track))
		if !ValidClaimTracks[track] {
			continue
		}
		out = append(out, PublishedClaim{
			ID:          strings.TrimSpace(c.ID),
			Label:       sanitizePublicText(c.Label),
			Value:       sanitizePublicText(c.Value),
			Track:       track,
			Methodology: sanitizePublicText(c.Methodology),
			ReceiptRef:  sanitizePublicText(c.ReceiptRef),
			PublishedAt: c.PublishedAt,
			PublishedBy: sanitizePublicCreator(c.PublishedBy, "hanzo-research"),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// certifiedPublicFormats returns ONLY fully certified 12/12 formats when the
// model has cleared dual-format certification AND editorial PublishGateReceipts
// is explicitly enabled. Unpublished, WIP, pending, running, blocked, or failing
// gates are NEVER returned to public callers.
func certifiedPublicFormats(m ZooModelRecord) ([]ZooModelFormat, *ZooGatesSummary) {
	if isPrivateRecord(m) || !m.Certified || !m.Publication.PublishGateReceipts {
		return nil, nil
	}
	fmts := make([]ZooModelFormat, 0, len(m.Formats))
	for _, f := range m.Formats {
		if !f.Certified || f.GatesPassed != len(CanonicalOneGates) || len(f.Gates) != len(CanonicalOneGates) {
			continue
		}
		allPass := true
		cleanGates := make([]ZooGateResult, 0, len(f.Gates))
		for _, g := range f.Gates {
			if g.Status != "pass" {
				allPass = false
				break
			}
			gc := g
			gc.Detail = sanitizePublicText(gc.Detail)
			gc.ReceiptRef = sanitizePublicText(gc.ReceiptRef)
			cleanGates = append(cleanGates, gc)
		}
		if !allPass {
			continue
		}
		fc := f
		fc.Gates = cleanGates
		fmts = append(fmts, fc)
	}
	if len(fmts) == 0 {
		return nil, nil
	}
	var gs *ZooGatesSummary
	if m.GatesSummary != nil {
		cp := *m.GatesSummary
		cp.FormatsTotal = len(fmts)
		cp.FormatsCertified = len(fmts)
		gs = &cp
	}
	return fmts, gs
}

func publicPublicationEventPayload(rec ZooModelRecord, action, retractedID string) map[string]any {
	pub := toPublicSafeZooModel(rec, true)
	payload := map[string]any{
		"action":                action,
		"model_id":              rec.ID,
		"family_slug":           rec.FamilySlug,
		"visibility":            rec.Visibility,
		"availability":          pub.Availability,
		"published_summary":     pub.PublishedSummary,
		"published_claims":      pub.PublishedClaims,
		"publish_gate_receipts": pub.PublishGateReceipts,
		"updated_at":            rec.Publication.UpdatedAt,
		"model":                 pub,
	}
	if retractedID != "" {
		payload["retracted_claim_id"] = retractedID
	}
	return payload
}

func slugifyClaimID(label string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(label)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s != "" {
		return s
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return "claim-" + hex.EncodeToString(rnd[:])
}

// publishModelClaims upserts curated editorial claims, sets the public summary,
// or toggles publish_gate_receipts (strictly requiring dual-format 12/12
// certification before gate receipts may be published). Persists durably and
// broadcasts a live publication_updated event via /v1/zap and /v1/ws.
func (o ops) publishModelClaims(ctx context.Context, in *ZooPublishUpdateIn) (*ModelDetailOut, error) {
	actor, org, err := requireFrontierWriter(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("model slug is required")
	}
	if in.PublishedSummary == nil && len(in.PublishedClaims) == 0 && in.PublishGateReceipts == nil {
		return nil, zip.ErrBadRequest("published_summary, published_claims, or publish_gate_receipts is required")
	}

	slug := strings.ToLower(strings.TrimSpace(in.ID))
	if decoded, derr := url.PathUnescape(slug); derr == nil && decoded != "" {
		slug = strings.ToLower(strings.TrimSpace(decoded))
	}
	rec, ok, err := o.s.State.tracker.getModel(ctx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load model: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("model not found in Zoo catalog")
	}
	recomputeModelCertification(&rec)

	// Hard fail-closed guard: refuse publish_gate_receipts=true unless dual-format 12/12 certified.
	if in.PublishGateReceipts != nil && *in.PublishGateReceipts {
		hasFull12 := rec.Certified && rec.GatesSummary != nil && rec.GatesSummary.PairedCertified &&
			rec.GatesSummary.MasterPassed >= len(CanonicalOneGates) &&
			(!rec.PairedRequired || rec.GatesSummary.QuantPassed >= len(CanonicalOneGates))
		if !hasFull12 || isPrivateRecord(rec) {
			return nil, zip.Errorf(http.StatusUnprocessableEntity,
				"cannot enable publish_gate_receipts: model %q has not cleared dual-format 12/12 certification", rec.ID)
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	validated := make([]PublishedClaim, 0, len(in.PublishedClaims))
	for _, c := range in.PublishedClaims {
		track := strings.ToLower(strings.TrimSpace(c.Track))
		if !ValidClaimTracks[track] {
			return nil, zip.Errorf(http.StatusUnprocessableEntity,
				"invalid claim track %q: must be one of weight_only, adaptive_zen8, architecture, efficiency, safety", c.Track)
		}
		label := sanitizePublicText(c.Label)
		val := sanitizePublicText(c.Value)
		if label == "" || val == "" {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "label and value are required for each published claim")
		}
		cid := strings.TrimSpace(c.ID)
		if cid == "" {
			cid = slugifyClaimID(label)
		}
		validated = append(validated, PublishedClaim{
			ID:          cid,
			Label:       label,
			Value:       val,
			Track:       track,
			Methodology: sanitizePublicText(c.Methodology),
			ReceiptRef:  sanitizePublicText(c.ReceiptRef),
			PublishedAt: now,
			PublishedBy: actor,
		})
	}

	if in.PublishedSummary != nil {
		rec.Publication.PublishedSummary = sanitizePublicText(*in.PublishedSummary)
	}
	if in.PublishGateReceipts != nil {
		rec.Publication.PublishGateReceipts = *in.PublishGateReceipts
	}
	if len(validated) > 0 {
		claims := slices.Clone(rec.Publication.PublishedClaims)
		for _, nc := range validated {
			replaced := false
			for i := range claims {
				if strings.EqualFold(claims[i].ID, nc.ID) {
					claims[i] = nc
					replaced = true
					break
				}
			}
			if !replaced {
				claims = append(claims, nc)
			}
		}
		rec.Publication.PublishedClaims = claims
	}
	rec.Publication.UpdatedAt = now
	rec.UpdatedAt = now

	if err := o.s.State.tracker.saveModel(ctx, rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save publication state: %v", err)
	}

	_, _ = o.s.State.tracker.appendUpdate(ctx, ZooUpdateEntry{
		Family: rec.FamilySlug, ModelSlug: rec.ID, Kind: "status",
		Title:      rec.Name + " editorial publication updated",
		Message:    "Published editorial state updated (" + actor + ")",
		Actor:      actor,
		Visibility: "private",
	})

	evVis := "public"
	if isPrivateRecord(rec) {
		evVis = "private"
	}
	o.publishFrontierEvent("publication_updated", org, rec.FamilySlug, rec.ID, evVis,
		publicPublicationEventPayload(rec, "published", ""))

	updates, _ := o.s.State.tracker.listUpdates(ctx, "", rec.ID, true, 30)
	return &ModelDetailOut{
		Visibility: "private_included",
		Model:      toPublicSafeZooModel(rec, false),
		Provenance: buildProvenance(rec, false),
		Updates:    updates,
	}, nil
}

// retractPublishedClaim immediately removes a published claim by ID from a
// model's editorial publication state, persists the retraction, and broadcasts
// publication_updated via /v1/zap and /v1/ws.
func (o ops) retractPublishedClaim(ctx context.Context, in *ZooPublishDeleteIn) (*ModelDetailOut, error) {
	actor, org, err := requireFrontierWriter(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.ClaimID) == "" {
		return nil, zip.ErrBadRequest("model slug and claim_id are required")
	}

	slug := strings.ToLower(strings.TrimSpace(in.ID))
	if decoded, derr := url.PathUnescape(slug); derr == nil && decoded != "" {
		slug = strings.ToLower(strings.TrimSpace(decoded))
	}
	claimID := strings.TrimSpace(in.ClaimID)
	if decoded, derr := url.PathUnescape(claimID); derr == nil && decoded != "" {
		claimID = strings.TrimSpace(decoded)
	}

	rec, ok, err := o.s.State.tracker.getModel(ctx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load model: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("model not found in Zoo catalog")
	}

	idx := -1
	for i, c := range rec.Publication.PublishedClaims {
		if c.ID == claimID || strings.EqualFold(c.ID, claimID) {
			idx = i
			claimID = c.ID
			break
		}
	}
	if idx < 0 {
		return nil, zip.ErrNotFound("published claim not found")
	}

	now := time.Now().UTC().Format(time.RFC3339)
	rec.Publication.PublishedClaims = append(
		slices.Clone(rec.Publication.PublishedClaims[:idx]),
		rec.Publication.PublishedClaims[idx+1:]...,
	)
	rec.Publication.UpdatedAt = now
	rec.UpdatedAt = now

	if err := o.s.State.tracker.saveModel(ctx, rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save publication retraction: %v", err)
	}

	_, _ = o.s.State.tracker.appendUpdate(ctx, ZooUpdateEntry{
		Family: rec.FamilySlug, ModelSlug: rec.ID, Kind: "status",
		Title:      rec.Name + " published claim retracted",
		Message:    "Retracted published claim " + claimID,
		Actor:      actor,
		Visibility: "private",
	})

	evVis := "public"
	if isPrivateRecord(rec) {
		evVis = "private"
	}
	o.publishFrontierEvent("publication_updated", org, rec.FamilySlug, rec.ID, evVis,
		publicPublicationEventPayload(rec, "retracted", claimID))

	updates, _ := o.s.State.tracker.listUpdates(ctx, "", rec.ID, true, 30)
	return &ModelDetailOut{
		Visibility: "private_included",
		Model:      toPublicSafeZooModel(rec, false),
		Provenance: buildProvenance(rec, false),
		Updates:    updates,
	}, nil
}
