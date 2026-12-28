package sync

import (
	"context"
	"sync"
)

// provider.go defines the engine↔SyncPlugin contract. The engine (engine.go) is
// generic: it resolves Syncs, guards loops, dedupes by cursor + source_event_id +
// idempotency_key, and propagates chains — it knows NOTHING about git, drive,
// mail, crm, or cms semantics. A Provider / SyncPlugin per kind supplies the
// semantics through Reconcile, which is idempotent by construction.

// Event is the provider-agnostic trigger the engine hands a provider. Ref/After
// are the generic cursor position (git: branch + tip SHA; SaaS: partition + change
// token / historyId / revision). SourceEventID and IdempotencyKey drive durable
// 3-layer webhook deduplication.
type Event struct {
	Provider       string // endpoint the event came from: "github" | "gitlab" | "hanzo-git" | "google-drive" | "gmail" | "hubspot" | "notion" | ...
	Org            string
	Locator        string // source resource locator (clone URL, folder/mailbox/pipeline/space locator, or "<org>/<repo>")
	Repo           string // short repo name (git)
	Ref            string // partition / FULL ref: refs/heads/<branch>, refs/tags/<tag>, or SaaS partition stream
	Before         string
	After          string // cursor position value (git: tip SHA; SaaS: change token / historyId / revision)
	Actor          string // who made the upstream change (loop guard compares to Sync.Actor)
	Token          string // OPTIONAL pre-minted credential (never logged)
	Manual         bool   // manual /run or on-demand ?refresh=true reconcile
	Hop            int
	SourceEventID  string         // upstream webhook/event delivery id for durable dedupe
	IdempotencyKey string         // explicit or derived idempotency key
	Payload        map[string]any // optional event-driven SaaS webhook payload
}

// Provider reconciles one Sync's endpoints toward agreement for a kind. ONE method
// — Reconcile converges (drives source→target, or ensures the mirror, per the
// Sync's direction) and returns whether it CHANGED the target, so the engine
// advances the cursor and fires the chain. Stateless: every call carries the full
// Sync + event, so one registered value serves every org.
type Provider interface {
	Kind() string
	Reconcile(ctx context.Context, sy Sync, ev Event) (changed bool, err error)
}

// SyncPlugin is the canonical HIP-1505 event-driven adapter contract for SaaS
// and native sync kinds (drive, mail, crm, cms). It embeds Provider and declares
// its admitted providers and canonical native Hanzo target derivation.
type SyncPlugin interface {
	Provider
	Providers() []string
	DefaultTarget(src Endpoint) Endpoint
}

// providers is the kind→Provider registry, guarded by providersMu so parallel
// tests and Mount remain race-free under -race.
var (
	providersMu sync.RWMutex
	providers   = map[string]Provider{}
)

// registerProvider installs a provider (or SyncPlugin) for its kind.
func registerProvider(p Provider) {
	providersMu.Lock()
	providers[p.Kind()] = p
	providersMu.Unlock()
}

// providerFor returns the provider for kind, or nil when none is registered (the
// engine then skips the sync fail-closed rather than guess).
func providerFor(kind string) Provider {
	providersMu.RLock()
	p := providers[kind]
	providersMu.RUnlock()
	return p
}

// syncPluginFor returns the registered SyncPlugin for kind, or nil when kind is
// not a registered SyncPlugin.
func syncPluginFor(kind string) SyncPlugin {
	p, _ := providerFor(kind).(SyncPlugin)
	return p
}
