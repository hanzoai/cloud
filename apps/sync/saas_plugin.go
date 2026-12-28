package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"zap-proto.io/zip"
)

// saas_plugin.go registers the four canonical event-driven SaaS SyncPlugin
// adapters on the unified apps/sync engine (HIP-1505):
//
//   - "drive": cloud storage & document drives ⇆ Hanzo Drive
//   - "mail":  mailboxes & message threads ⇆ Hanzo Mail
//   - "crm":   contacts, accounts & pipelines ⇆ Hanzo CRM
//   - "cms":   spaces, collections & entries ⇆ Hanzo CMS
//
// All four share the exact same 3-layer idempotent contract and ZERO polling:
//   1. Cursor deduplication & monotonic advancement (sync.cursor per partition/ref).
//   2. Durable source_event_id + idempotency_key receipt (sync_event_dedupe).
//   3. Durable per-item mapping + content_hash + idempotency_key (saas_item_link).
//
// Triggers are strictly event-driven webhooks (POST /v1/sync/webhook or
// cloud.Sync), manual POST /v1/sync/:id/run, and on-demand singleflight-coalesced
// GET /v1/sync?refresh=true — zero background polling loops.

const (
	kindDrive = "drive"
	kindMail  = "mail"
	kindCRM   = "crm"
	kindCMS   = "cms"
)

func isSaaSKind(kind string) bool {
	switch kind {
	case kindDrive, kindMail, kindCRM, kindCMS:
		return true
	}
	return false
}

// SaaSRecord is one normalized item delta exchanged by a SaaS SyncPlugin
// (a Drive file/folder, Mail message/thread, CRM contact/deal, or CMS entry).
type SaaSRecord struct {
	ID             string         `json:"id"`
	Partition      string         `json:"partition,omitempty"`
	Cursor         string         `json:"cursor,omitempty"`
	Title          string         `json:"title,omitempty"`
	ContentHash    string         `json:"contentHash,omitempty"`
	IdempotencyKey string         `json:"idempotencyKey,omitempty"`
	Data           map[string]any `json:"data,omitempty"`
	Deleted        bool           `json:"deleted,omitempty"`
	UpdatedAt      int64          `json:"updatedAt,omitempty"`
}

// SaaSClient is the pluggable transport for a SaaS SyncPlugin endpoint.
// PullDelta fetches incremental changes since cursor (or extracts them from an
// inbound webhook event); UpsertRecord applies one item idempotently using
// idempotencyKey and returns the destination item ID.
type SaaSClient interface {
	PullDelta(ctx context.Context, sy Sync, cursor string, ev Event) (records []SaaSRecord, nextCursor string, err error)
	UpsertRecord(ctx context.Context, sy Sync, dst Endpoint, idempotencyKey string, rec SaaSRecord) (dstID string, err error)
}

type saasClientFactory func(ctx context.Context, org string, sy Sync, ev Event) (SaaSClient, error)

var (
	saasFactoryMu       sync.RWMutex
	saasFactoryOverride saasClientFactory
)

func setSaaSClientFactory(fn saasClientFactory) {
	saasFactoryMu.Lock()
	saasFactoryOverride = fn
	saasFactoryMu.Unlock()
}

func resolveSaaSClient(ctx context.Context, org string, sy Sync, ev Event) (SaaSClient, error) {
	saasFactoryMu.RLock()
	fn := saasFactoryOverride
	saasFactoryMu.RUnlock()
	if fn != nil {
		return fn(ctx, org, sy, ev)
	}
	return payloadSaaSClient{}, nil
}

// payloadSaaSClient is the default zero-polling event-driven adapter used when
// no external transport override is installed: it decodes normalized records
// directly from inbound webhook payloads and returns a deterministic destination
// identifier.
type payloadSaaSClient struct{}

func (payloadSaaSClient) PullDelta(_ context.Context, sy Sync, _ string, ev Event) ([]SaaSRecord, string, error) {
	if len(ev.Payload) == 0 {
		return nil, ev.After, nil
	}
	var records []SaaSRecord
	if rawItems, ok := ev.Payload["records"]; ok {
		b, _ := json.Marshal(rawItems)
		_ = json.Unmarshal(b, &records)
	}
	if len(records) == 0 {
		id, _ := ev.Payload["id"].(string)
		if id == "" {
			id = ev.SourceEventID
		}
		if id != "" {
			title, _ := ev.Payload["title"].(string)
			hash, _ := ev.Payload["contentHash"].(string)
			records = append(records, SaaSRecord{
				ID:             id,
				Partition:      ev.Ref,
				Cursor:         ev.After,
				Title:          title,
				ContentHash:    hash,
				IdempotencyKey: ev.IdempotencyKey,
				Data:           ev.Payload,
				UpdatedAt:      time.Now().Unix(),
			})
		}
	}
	next := ev.After
	if next == "" {
		for _, r := range records {
			if r.Cursor != "" {
				next = r.Cursor
			}
		}
	}
	return records, next, nil
}

func (payloadSaaSClient) UpsertRecord(_ context.Context, sy Sync, dst Endpoint, _ string, rec SaaSRecord) (string, error) {
	return dst.Provider + ":" + sy.Kind + ":" + rec.ID, nil
}

// ── Shared DRY SaaS SyncPlugin implementation ────────────────────────────────

type saasSyncPlugin struct {
	kind          string
	nativeTarget  string
	providers     []string
	defaultPrefix string
}

func newDriveSyncPlugin() SyncPlugin {
	return &saasSyncPlugin{
		kind:          kindDrive,
		nativeTarget:  "hanzo-drive",
		providers:     []string{"google-drive", "onedrive", "dropbox", "box", "webdav", "s3", "hanzo-drive"},
		defaultPrefix: "drive/",
	}
}

func newMailSyncPlugin() SyncPlugin {
	return &saasSyncPlugin{
		kind:          kindMail,
		nativeTarget:  "hanzo-mail",
		providers:     []string{"gmail", "outlook", "imap", "smtp", "jmap", "hanzo-mail"},
		defaultPrefix: "mail/",
	}
}

func newCRMSyncPlugin() SyncPlugin {
	return &saasSyncPlugin{
		kind:          kindCRM,
		nativeTarget:  "hanzo-crm",
		providers:     []string{"hubspot", "salesforce", "pipedrive", "attio", "carddav", "hanzo-crm"},
		defaultPrefix: "crm/",
	}
}

func newCMSSyncPlugin() SyncPlugin {
	return &saasSyncPlugin{
		kind:          kindCMS,
		nativeTarget:  "hanzo-cms",
		providers:     []string{"notion", "contentful", "sanity", "wordpress", "ghost", "markdown", "hanzo-cms"},
		defaultPrefix: "cms/",
	}
}

func (p *saasSyncPlugin) Kind() string { return p.kind }

func (p *saasSyncPlugin) Providers() []string { return slices.Clone(p.providers) }

func (p *saasSyncPlugin) DefaultTarget(src Endpoint) Endpoint {
	loc := strings.TrimSpace(src.Locator)
	loc = strings.TrimPrefix(loc, "https://")
	loc = strings.TrimPrefix(loc, "http://")
	loc = strings.Trim(loc, "/")
	if loc == "" {
		loc = p.kind
	}
	return Endpoint{
		Provider: p.nativeTarget,
		Locator:  p.defaultPrefix + loc,
	}
}

func (p *saasSyncPlugin) admitsProvider(prov string) bool {
	return slices.Contains(p.providers, strings.ToLower(strings.TrimSpace(prov)))
}

// Reconcile executes the 3-layer idempotent SaaS sync contract for one event,
// manual /run, or on-demand ?refresh=true coalesce:
//   - Respects sync direction (pull/push/both/off) and locator scoping.
//   - Pulls delta from the active cursor position for the event's partition.
//   - Deduplicates every record against durable saas_item_link (content_hash +
//     idempotency_key) so replays perform 0 duplicate writes.
//   - Advances the sync cursor atomically whenever a newer cursor token arrives.
func (p *saasSyncPlugin) Reconcile(ctx context.Context, sy Sync, ev Event) (bool, error) {
	s := mounted.Load()
	if s == nil {
		return false, fmt.Errorf("sync %s: not mounted", p.kind)
	}
	st, err := storeFor(s, sy.Org)
	if err != nil {
		return false, err
	}

	// Locator match: when an event names a specific locator, only reconcile
	// syncs that bind that locator on either endpoint.
	if ev.Locator != "" &&
		!strings.EqualFold(ev.Locator, sy.Source.Locator) &&
		!strings.EqualFold(ev.Locator, sy.Target.Locator) {
		return false, nil
	}

	// Determine direction of flow for this event.
	src, dst := sy.Source, sy.Target
	switch {
	case ev.Manual:
		if !dirPulls(sy.Direction) && dirPushes(sy.Direction) {
			src, dst = sy.Target, sy.Source
		}
	case strings.EqualFold(ev.Provider, sy.Target.Provider) &&
		(ev.Locator == "" || strings.EqualFold(ev.Locator, sy.Target.Locator)):
		if !dirPushes(sy.Direction) {
			return false, nil
		}
		src, dst = sy.Target, sy.Source
	default:
		if !dirPulls(sy.Direction) {
			return false, nil
		}
	}

	client, err := resolveSaaSClient(ctx, sy.Org, sy, ev)
	if err != nil {
		return false, err
	}

	partition := strings.TrimSpace(ev.Ref)
	if partition == "" {
		partition = p.kind
	}
	cur := parseCursor(sy.Cursor)
	curToken := cur[partition]

	records, nextCursor, err := client.PullDelta(ctx, sy, curToken, ev)
	if err != nil {
		return false, err
	}

	var wrote bool
	now := time.Now().Unix()
	for _, rec := range records {
		recID := strings.TrimSpace(rec.ID)
		if recID == "" {
			continue
		}
		hash := rec.ContentHash
		if hash == "" {
			hash = hashSaaSRecord(rec)
		}
		idemKey := strings.TrimSpace(rec.IdempotencyKey)
		if idemKey == "" {
			idemKey = deriveSaaSIdempotencyKey(sy.ID, p.kind, src.Provider, recID, hash)
		}

		// Layer 3: check durable saas_item_link (content_hash & idempotency_key).
		existing, found, err := st.GetSaaSItemLink(ctx, sy.ID, p.kind, src.Provider, recID, dst.Provider)
		if err != nil {
			return wrote, err
		}
		if found && (existing.ContentHash == hash || existing.IdempotencyKey == idemKey) {
			continue // identical content or idempotency key -> 0 duplicate writes
		}

		dstID, err := client.UpsertRecord(ctx, sy, dst, idemKey, rec)
		if err != nil {
			return wrote, err
		}
		if err := st.UpsertSaaSItemLink(ctx, SaaSItemLink{
			SyncID:         sy.ID,
			Kind:           p.kind,
			SrcProvider:    src.Provider,
			SrcID:          recID,
			DstProvider:    dst.Provider,
			DstID:          dstID,
			IdempotencyKey: idemKey,
			ContentHash:    hash,
			UpdatedAt:      now,
		}); err != nil {
			return wrote, err
		}
		wrote = true
	}

	// Advance cursor when the delta supplied a newer token even if records were
	// filtered or empty, or when records were written.
	if nextCursor != "" && nextCursor != curToken {
		advanceCursor(ctx, st, s, sy, cur, Event{Ref: partition, After: nextCursor})
		return true, nil
	}
	return wrote, nil
}

func hashSaaSRecord(rec SaaSRecord) string {
	b, _ := json.Marshal(struct {
		ID      string         `json:"id"`
		Title   string         `json:"title,omitempty"`
		Deleted bool           `json:"deleted,omitempty"`
		Data    map[string]any `json:"data,omitempty"`
	}{
		ID:      rec.ID,
		Title:   rec.Title,
		Deleted: rec.Deleted,
		Data:    rec.Data,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

func deriveSaaSIdempotencyKey(syncID, kind, srcProvider, recID, contentHash string) string {
	sum := sha256.Sum256([]byte(syncID + "\x00" + kind + "\x00" + srcProvider + "\x00" + recID + "\x00" + contentHash))
	return kind + ":" + hex.EncodeToString(sum[:16])
}

// ── Endpoint validation for SaaS SyncPlugin kinds ────────────────────────────

func validateSaaSEndpoint(kind string, e endpointReq, field string) (Endpoint, error) {
	plug := syncPluginFor(kind)
	if plug == nil {
		return Endpoint{}, zip.ErrBadRequest("no sync plugin registered for kind " + kind)
	}
	prov := strings.ToLower(strings.TrimSpace(e.Provider))
	if prov == "" {
		return Endpoint{}, zip.ErrBadRequest(field + ".provider is required")
	}
	if !slices.Contains(plug.Providers(), prov) {
		return Endpoint{}, zip.ErrBadRequest(fmt.Sprintf("%s.provider %q is not supported for kind %q (allowed: %s)",
			field, prov, kind, strings.Join(plug.Providers(), ", ")))
	}
	loc := strings.TrimSpace(e.Locator)
	if loc == "" {
		return Endpoint{}, zip.ErrBadRequest(field + ".locator is required")
	}
	if strings.Contains(loc, "@") && strings.Contains(loc, "://") {
		return Endpoint{}, zip.ErrBadRequest(field + ".locator must not embed credentials")
	}
	return Endpoint{
		Connector: strings.TrimSpace(e.Connector),
		Provider:  prov,
		Locator:   loc,
	}, nil
}

func deriveSaaSTarget(kind string, e endpointReq, src Endpoint) (Endpoint, error) {
	plug := syncPluginFor(kind)
	if plug == nil {
		return Endpoint{}, zip.ErrBadRequest("no sync plugin registered for kind " + kind)
	}
	if strings.TrimSpace(e.Provider) == "" && strings.TrimSpace(e.Locator) == "" {
		return plug.DefaultTarget(src), nil
	}
	tgt, err := validateSaaSEndpoint(kind, e, "target")
	if err != nil {
		return Endpoint{}, err
	}
	if strings.EqualFold(tgt.Provider, src.Provider) && strings.EqualFold(tgt.Locator, src.Locator) {
		return Endpoint{}, zip.ErrBadRequest("source and target endpoints must differ")
	}
	return tgt, nil
}
