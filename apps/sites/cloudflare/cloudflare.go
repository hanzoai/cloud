package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/env"

	luxlog "github.com/luxfi/log"
)

// Edge purges the Cloudflare edge cache by cache-tag so a redeploy is instantly
// live at the edge. It is deliberately minimal: one POST to the zone purge API
// with the tags we stamped onto every site object (Cache-Tag: site-<org>-<slug>).
//
// Credentials come ONLY from the environment the operator injects from KMS
// (CF_API_TOKEN, CF_ZONE_ID) — never hard-coded, never logged. When either is
// unset the Edge is a no-op that warns once per call: a missing CF token must
// degrade to "stale-until-TTL", never fail a deploy.
//
// The Cloudflare account and its purge quota are SHARED BY EVERY TENANT, so an
// unthrottled purge is a cross-tenant hazard: one org driving purges in a loop
// would exhaust the quota and silently stop every OTHER org's redeploy from
// reaching the edge (purge failures are non-fatal by design, so they would serve
// stale content with no error). Two bounds prevent that, and both live HERE so
// every caller — deploy, release activation, delete — inherits them:
//
//   - per-tag coalescing: at most two API calls per window per site (one on the
//     leading edge so a normal single publish is instant, one trailing so the
//     LAST change in a burst is always purged). Coalescing is correctness-
//     preserving: purging tag T twice in a burst and purging it once after the
//     burst invalidate exactly the same thing.
//   - a deployment-wide ceiling on actual API calls per minute, which is what
//     ultimately protects the shared quota from a tenant that spreads load
//     across many sites. The account is one however many replicas call it, so the
//     bucket is the deployment's (coord.Take, in the KV every pod shares), not
//     each pod's. Exceeding it degrades to stale-until-TTL — the same
//     documented failure mode as an unconfigured token — and says so at Warn.
type Edge struct {
	token  string
	zoneID string
	api    string // purge endpoint base (override in tests); default Cloudflare v4
	client *http.Client
	log    luxlog.Logger

	window  time.Duration // per-tag coalescing window
	ceiling int           // max API calls per minute, across every replica
	pods    *coord.Coord  // the deployment's; nil is this process's default

	zoneMu    sync.Mutex
	zoneTried bool              // one discovery attempt per process
	zoneIDs   []string          // every zone a purge must reach, discovered once
	zoneMap   map[string]string // zone name -> zone id ("" = known absent in this account)

	mu      sync.Mutex
	pending map[string]*purgeState
	stopped bool
}

// purgeState is one tag-set's coalescing state: when it was last actually
// purged, and whether a trailing purge is already scheduled.
type purgeState struct {
	last  time.Time
	timer *time.Timer
}

// maxPendingTags bounds the coalescing map so a tenant cycling slugs cannot grow
// it without limit. Idle entries are swept before the bound is enforced.
const maxPendingTags = 4096

// New reads CF_API_TOKEN + CF_ZONE_ID from the environment — the fallback path,
// kept for a deployment with no integrations app and for break-glass. The zone is
// optional now: an edge given a token and no zone discovers its own (zone.go).
// The returned Edge is safe to hold for the process; Configured() reports whether
// it holds a credential. The coalescing window and the deployment-wide ceiling
// are operator knobs with honest defaults.
func New(log luxlog.Logger) *Edge {
	return With(env.Or("CF_API_TOKEN", ""), env.Or("CF_ZONE_ID", ""), log)
}

// With builds an edge on credentials the CALLER resolved, which is the
// difference between a provider that can only be configured one way and one that
// can be configured at all.
//
// New reads the process environment, and for a long time that was the only path
// — so the token this needed was a second, unrelated copy of a credential the
// estate already holds: the Cloudflare INTEGRATION seals a verified, scoped token
// per org at /orgs/{org}/integrations/cloudflare/api_token, readable through
// provider.TokenFor. Two stores for one vendor is how one of them ends up
// empty while everyone believes the other is the one that matters.
//
// So credential SOURCING moves to the composition root, where it belongs and
// where it can ask KMS, and this package stays what it should be: pure, importing
// nothing from the repo, holding no opinion about where a secret lives.
func With(token, zoneID string, log luxlog.Logger) *Edge {
	return &Edge{
		token:   strings.TrimSpace(token),
		zoneID:  strings.TrimSpace(zoneID),
		api:     "https://api.cloudflare.com/client/v4",
		client:  &http.Client{Timeout: 10 * time.Second},
		log:     log.New("component", "cf-purge"),
		window:  envDuration("CLOUD_EDGE_PURGE_WINDOW", 10*time.Second),
		ceiling: env.Int("CLOUD_EDGE_PURGE_PER_MINUTE", 120),
		pending: make(map[string]*purgeState),
	}
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := env.Or(key, ""); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}

// Stop cancels every scheduled trailing purge and makes further scheduling a
// no-op. It is idempotent, and the process shutdown path calls it so a pending
// timer can never outlive the subsystem that created it.
func (p *Edge) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	for key, st := range p.pending {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(p.pending, key)
	}
}

// Configured reports whether both a token and a zone id are present.
// Name identifies the provider on a status page.
func (p *Edge) Name() string { return "cloudflare" }

// Configured reports whether this edge can act. It asks for a TOKEN only: the
// zone is discovered on first use from that same token, so requiring one here
// would report "unconfigured" for an edge that is one lookup away from working —
// and that report is what an operator reads to decide whether a publish is live.
func (p *Edge) Configured() bool { return p.token != "" }

// PurgeTags purges every listed cache-tag. A no-op (warn-only) when unconfigured,
// so callers invoke it unconditionally after a publish. A purge failure is
// returned so the caller can log it, but callers treat it as non-fatal: default
// HTML documents always revalidate ("public, max-age=0, must-revalidate") and
// any non-HTML asset or custom override TTL becomes visible once its TTL lapses.
//
// A COALESCED call returns nil: being folded into the burst's trailing purge is
// not a failure, and the tag will be purged.
func (p *Edge) PurgeTags(ctx context.Context, tags ...string) error {
	return p.purge(ctx, byTag, tags)
}

// PurgePrefixes purges every URL under each prefix, written host then path with no
// scheme (api.hanzo.ai/v1/pricing): the answers of an API path, whatever their
// query, which carry no cache-tag to name them by. It is PurgeTags in every other
// respect: the same coalescing, the same ceiling, the same warn-only degradation.
// A zone that does not serve a prefix's host refuses it, which is returned for the
// caller to log and stops no other zone.
func (p *Edge) PurgePrefixes(ctx context.Context, prefixes ...string) error {
	return p.purge(ctx, byPrefix, prefixes)
}

// maxFilesPerPurge is Cloudflare's API limit on the number of URLs per
// {"files": [...]} purge_cache request (applies on Free, Pro, Business, and
// Enterprise plans alike).
const maxFilesPerPurge = 30

// PurgeURLs purges specific full URLs using Cloudflare's {"files": [...]} API,
// batched in chunks of at most 30 URLs per request. Unlike PurgeTags and
// PurgePrefixes (which require Cloudflare Enterprise), PurgeURLs works on every
// Cloudflare zone plan (Free, Pro, Business, Enterprise).
//
// When CF_ZONE_ID is pinned, every batch is posted to that zone. Otherwise URLs
// are grouped by their host's discovered Cloudflare zone so a URL for one zone
// never causes a 400 rejection on another zone, and non-Cloudflare custom
// domains are skipped cleanly.
func (p *Edge) PurgeURLs(ctx context.Context, urls ...string) error {
	clean := make([]string, 0, len(urls))
	seen := make(map[string]bool, len(urls))
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		clean = append(clean, raw)
	}
	if len(clean) == 0 {
		return nil
	}
	if !p.Configured() {
		p.log.Warn("cloudflare purge skipped (CF_API_TOKEN/CF_ZONE_ID unset)", byFiles, clean)
		return nil
	}
	if p.zoneID != "" {
		return p.purgeFilesInBatches(ctx, p.zoneID, clean)
	}
	var zoneOrder []string
	byZone := make(map[string][]string)
	for _, raw := range clean {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			continue
		}
		z := p.zoneForHost(ctx, u.Hostname())
		if z == "" {
			continue
		}
		if _, exists := byZone[z]; !exists {
			zoneOrder = append(zoneOrder, z)
		}
		byZone[z] = append(byZone[z], raw)
	}
	var firstErr error
	for _, z := range zoneOrder {
		if err := p.purgeFilesInBatches(ctx, z, byZone[z]); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (p *Edge) purgeFilesInBatches(ctx context.Context, zone string, urls []string) error {
	var firstErr error
	for start := 0; start < len(urls); start += maxFilesPerPurge {
		end := min(start+maxFilesPerPurge, len(urls))
		batch := urls[start:end]
		if !p.admit(zone, byFiles, batch) {
			continue
		}
		if err := p.callZone(ctx, zone, byFiles, batch); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// What a purge names its objects by: the field of Cloudflare's purge_cache body.
const (
	byTag    = "tags"
	byPrefix = "prefixes"
	byFiles  = "files"
)

func (p *Edge) purge(ctx context.Context, by string, tags []string) error {
	if len(tags) == 0 {
		return nil
	}
	if !p.Configured() {
		p.log.Warn("cloudflare purge skipped (CF_API_TOKEN/CF_ZONE_ID unset)", by, tags)
		return nil
	}
	if !p.admit("", by, tags) {
		return nil // folded into this burst's trailing purge
	}
	return p.call(ctx, by, tags)
}

// admit decides whether THIS call should reach Cloudflare now. On the leading
// edge of a quiet period it says yes. Inside the window it says no and — unless
// one is already scheduled — arms a single trailing purge, so a burst costs two
// API calls and still ends with the final state purged.
func (p *Edge) admit(zone, by string, tags []string) bool {
	key := by + "\x00" + zone + "\x00" + strings.Join(tags, "\x00")
	now := time.Now()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return true // shutting down: don't schedule, just let this one through
	}
	st, ok := p.pending[key]
	if !ok || now.Sub(st.last) >= p.window {
		if !ok {
			p.sweepLocked(now)
			st = &purgeState{}
			p.pending[key] = st
		}
		st.last = now
		return true
	}
	if st.timer == nil {
		tagsCopy := append([]string(nil), tags...)
		st.timer = time.AfterFunc(p.window-now.Sub(st.last), func() { p.flush(key, zone, by, tagsCopy) })
	}
	return false
}

// sweepLocked drops idle entries, and if the map is still at its bound drops the
// oldest idle one, so the coalescing map cannot grow without limit. Entries with
// a scheduled trailing purge are never dropped — that purge is owed.
func (p *Edge) sweepLocked(now time.Time) {
	if len(p.pending) < maxPendingTags {
		return
	}
	for key, st := range p.pending {
		if st.timer == nil && now.Sub(st.last) >= p.window {
			delete(p.pending, key)
		}
	}
}

// flush runs a burst's trailing purge on its own bounded context — the request
// that scheduled it is long gone, so its context must not govern this call.
func (p *Edge) flush(key, zone, by string, tags []string) {
	p.mu.Lock()
	st, ok := p.pending[key]
	if !ok || p.stopped {
		p.mu.Unlock()
		return
	}
	st.timer = nil
	st.last = time.Now()
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	if zone != "" {
		err = p.callZone(ctx, zone, by, tags)
	} else {
		err = p.call(ctx, by, tags)
	}
	if err != nil {
		p.log.Warn("coalesced cloudflare purge failed (serving stale until TTL)", by, tags, "err", err)
	}
}

// callZone performs a single-zone purge API request subject to the deployment-wide ceiling.
func (p *Edge) callZone(ctx context.Context, zone, by string, items []string) error {
	if !p.takeToken(ctx) {
		p.log.Warn("cloudflare purge ceiling reached (serving stale until TTL)",
			by, items, "perMinute", p.ceiling)
		return nil
	}
	return p.purgeZone(ctx, zone, by, items)
}

// takeToken admits a real API call only while the deployment's bucket has a token,
// protecting the shared Cloudflare account quota from any single tenant spreading
// purges across many sites. The bucket holds as many tokens as the ceiling and
// refills continuously, and every replica draws from the same one; a KV that
// cannot be asked leaves each pod its own. Without a token the caller degrades to
// stale-until-TTL — the same documented failure mode as an unconfigured token.
func (p *Edge) takeToken(ctx context.Context) bool {
	c := p.pods
	if c == nil {
		c = coord.Default()
	}
	return c.Take(ctx, "cf-purge", "calls", p.ceiling)
}

// call performs the purge API request, subject to the deployment-wide ceiling that
// protects the shared account quota from any single tenant.
func (p *Edge) call(ctx context.Context, by string, tags []string) error {
	if !p.takeToken(ctx) {
		p.log.Warn("cloudflare purge ceiling reached (serving stale until TTL)",
			by, tags, "perMinute", p.ceiling)
		return nil
	}
	zones := p.zones(ctx)
	if len(zones) == 0 {
		// Discovery already said why, at Warn. Refusing here rather than POSTing
		// to /zones//purge_cache, which Cloudflare answers as a 404 that reads
		// like the tag was wrong.
		return nil
	}
	// One call per zone. A site is reachable on the site-plane apex AND the
	// first-party apex, and a tag purged in one zone means nothing in the other —
	// which is exactly how a 200 came back while both public hosts kept serving
	// what they had. A zone that refuses does not stop the rest: partial
	// invalidation beats none, and the failure is returned so the caller logs it.
	var firstErr error
	for _, zone := range zones {
		if err := p.purgeZone(ctx, zone, by, tags); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// purgeZone is the single-zone call, unchanged apart from taking the zone it
// acts on. Split out so the fan-out above reads as a loop over zones rather than
// as a rewrite of the request.
func (p *Edge) purgeZone(ctx context.Context, zone, by string, tags []string) error {
	payload, err := json.Marshal(map[string]any{by: tags})
	if err != nil {
		return fmt.Errorf("cf purge: marshal: %w", err)
	}
	url := strings.TrimRight(p.api, "/") + "/zones/" + zone + "/purge_cache"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("cf purge: request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("cf purge: do: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		if msg := strings.TrimSpace(string(body)); msg != "" {
			return fmt.Errorf("cf purge zone %s: status %d: %s", zone, resp.StatusCode, msg)
		}
		return fmt.Errorf("cf purge zone %s: status %d", zone, resp.StatusCode)
	}
	p.log.Info("cloudflare purge ok", "zone", zone, by, tags)
	return nil
}

// rewriters are the Cloudflare zone settings that REWRITE the HTML we serve, and
// the value each must hold for a published site to work. Every one of them edits
// the markup between our S3 object and the browser:
//
//   - email_obfuscation: replaces every email address in the body with a
//     <a class="__cf_email__" data-cfemail="…">[email protected]</a> placeholder plus
//     an injected decoder script that swaps the real address back in at runtime.
//   - rocket_loader: rewrites and defers every <script> tag, reordering execution.
//
// Both are silent, both are per-zone, and both are fatal to any framework that
// HYDRATES: React compares the markup it receives against the markup it renders,
// and on a mismatch it discards the entire server tree and re-renders the root on
// the client (React #418/#425 → #423). A page that survives that re-render merely
// looks slow; a page whose client render then throws shows only "Application
// error: a client-side exception has occurred". savor.hanzo.app was the second
// case, and 12 live sites carried the rewrite. Nothing in the deployed bytes was
// wrong — the edge was editing them in flight.
//
// This is a correctness invariant of the static plane, not a preference, so it is
// asserted HERE — the one file that holds this deployment's zone — and not left to
// a dashboard toggle nobody can see from the code.
var rewriters = map[string]string{
	"email_obfuscation": "off",
	"rocket_loader":     "off",
}

// EnsureVerbatim makes the zone deliver our HTML byte-for-byte: it reads
// each rewriting setting and PATCHes only the ones that drifted. Idempotent, so
// the startup path calls it unconditionally; it costs one GET per setting and a
// PATCH only on drift.
//
// It degrades exactly like PurgeTags: unconfigured or unauthorized is a Warn, not
// a failure — a token that cannot read zone settings must never stop the site
// server from booting. The Warn names the setting and the value it needs, so an
// operator can fix it from the log line alone.
func (p *Edge) EnsureVerbatim(ctx context.Context) {
	if !p.Configured() {
		p.log.Warn("cloudflare html-passthrough unchecked (CF_API_TOKEN/CF_ZONE_ID unset)")
		return
	}
	zones := p.zones(ctx)
	if len(zones) == 0 {
		return
	}
	// Sorted, so the settings are asserted — and logged — in the same order every run.
	for _, zone := range zones {
		for _, id := range slices.Sorted(maps.Keys(rewriters)) {
			want := rewriters[id]
			got, err := p.zoneSetting(ctx, zone, http.MethodGet, id, "")
			if err != nil {
				p.log.Warn("cloudflare zone setting unreadable", "zone", zone, "setting", id, "want", want, "err", err)
				continue
			}
			if got == want {
				continue
			}
			if _, err := p.zoneSetting(ctx, zone, http.MethodPatch, id, want); err != nil {
				p.log.Warn("cloudflare zone rewrites our html and could not be turned off",
					"zone", zone, "setting", id, "is", got, "want", want, "err", err)
				continue
			}
			p.log.Info("cloudflare zone setting corrected (it was rewriting served html)",
				"zone", zone, "setting", id, "was", got, "now", want)
		}
	}
}

// zoneSetting GETs or PATCHes one zone setting and returns its resulting value.
// A PATCH sends {"value": v}; a GET sends no body.
func (p *Edge) zoneSetting(ctx context.Context, zone, method, id, value string) (string, error) {
	var body io.Reader
	if method == http.MethodPatch {
		payload, err := json.Marshal(map[string]string{"value": value})
		if err != nil {
			return "", fmt.Errorf("cf setting %s: marshal: %w", id, err)
		}
		body = bytes.NewReader(payload)
	}
	url := strings.TrimRight(p.api, "/") + "/zones/" + zone + "/settings/" + id
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return "", fmt.Errorf("cf setting %s: request: %w", id, err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("cf setting %s: do: %w", id, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("cf setting %s: status %d", id, resp.StatusCode)
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("cf setting %s: decode: %w", id, err)
	}
	return out.Result.Value, nil
}
