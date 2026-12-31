package social

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

const (
	// maxContent caps a post body so an unbounded request can't amplify the shared
	// DB or a list response. Comfortably above every network's own limit.
	maxContent = 8192
	// maxField caps a single short label field (handle, ids, one media URL).
	maxField = 1024
	// maxMedia caps how many media URLs one post can carry.
	maxMedia = 10
	// defaultLimit / maxLimit bound list responses.
	defaultLimit = 200
	maxLimit     = 1000
)

// providers is the validation set for both an account's provider and a post's target
// channel — a create/update with an unknown provider is rejected; empty defaults to x.
// It is DERIVED from the ONE ordered vocabulary (providerOrder in publish.go), so adding
// a network in one place makes it valid, ordered, and cred-checkable everywhere.
var providers = providerSet()

// accountStatuses is the account connection lifecycle. Empty defaults to connected.
var accountStatuses = map[string]bool{
	"connected": true, "disconnected": true, "error": true,
}

// Post lifecycle states, one set for every surface that makes a post:
//
//	draft → scheduled → (publishing) → published
//	                                 ↘ failed (retryable) | rejected (edit to retry)
//
// A caller sets only draft and scheduled (postStatuses). submitted, published, failed
// and rejected are the provider's answer, recorded by the publish path. 'publishing'
// is the transient claim (store.ClaimForPublish).
const (
	statusDraft     = "draft"
	statusScheduled = "scheduled"
	statusPublished = "published"
	statusFailed    = "failed"
	statusSubmitted = "submitted"
	statusRejected  = "rejected"
)

// postStatuses is the CALLER-settable post lifecycle: a caller drafts a post or
// schedules it. Every later state — submitted, published, failed, rejected — is the
// provider's answer, recorded only by the publish path; no request can claim it.
// Empty defaults to draft.
var postStatuses = map[string]bool{
	statusDraft: true, statusScheduled: true,
}

// state is social's own data: the per-org store, the publish edge, and the
// per-(org,postID) in-process single-flight guard. Shared deps (logger, brand)
// live in the embedded cloud.Base, reached as s.Log / s.Brand.
type state struct {
	store  *Store
	pub    Publisher
	flight *publishFlight
}

var (
	mountMu       sync.Mutex
	mountRefs     int
	mounted       *cloud.Service[state]
	stopScheduler = func() {}
)

func ensureMounted(deps cloud.Deps, name string) (*cloud.Service[state], error) {
	mountMu.Lock()
	defer mountMu.Unlock()
	if mounted != nil {
		mountRefs++
		return mounted, nil
	}
	if cloud.DataDir() == "" {
		return nil, fmt.Errorf("social: empty DataDir")
	}
	store, err := openStore(cloud.DataDir(), deps.MasterKey, deps.KMS)
	if err != nil {
		return nil, fmt.Errorf("social: open store: %w", err)
	}
	b := cloud.NewBase(deps, name)
	s := &cloud.Service[state]{
		Base:  b,
		State: state{store: store, pub: newPublisher(deps), flight: newPublishFlight()},
	}
	// Reset any post a process that is gone left mid-publish (→ failed, retryable)
	// BEFORE the scheduler starts, so a stuck claim never wedges a scheduled post.
	// On stateless serving replicas (CLOUD_SKIP_BOOT_MIGRATE=1), startScheduler runs
	// recoverStale asynchronously once at startup before arming timers.
	if !locus.BootMigrateDisabled() {
		if err := recoverStale(s); err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("social: recover: %w", err)
		}
	}
	mounted = s
	mountRefs = 1
	stopScheduler = startScheduler(s)
	exposeTarget()
	exposePlane()
	return s, nil
}

// Use wires the social surface (/v1/social) onto app per HIP-0106. It shares
// its store, scheduler, and internal plane with MountPost so social and post
// plugins can be enabled independently or together.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("social: nil app")
	}
	s, err := ensureMounted(deps, "social")
	if err != nil {
		return err
	}
	routes(app, s)
	s.Log.Info("social mounted", "brand", cloud.Brand())
	return nil
}

// MountPost wires the unified post & channel plugin (/v1/post, /v1/channel)
// onto app while sharing the social store, durable scheduler, and KMS plane.
func MountPost(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("post: nil app")
	}
	s, err := ensureMounted(deps, "post")
	if err != nil {
		return err
	}
	mountChannelRoutes(app, s)
	mountPostRoutes(app, s)
	s.Log.Info("post mounted", "brand", cloud.Brand())
	return nil
}

// routes registers the /v1/social surface: account + post CRUD, publish
// action, org app credentials, and summary/provider roll-ups.
func routes(app cloud.Router, s *cloud.Service[state]) {
	g := app.Group("/v1/social")
	// Bridge FIRST. A typed op receives only a context, so the validated org
	// reaches it by being parked there — never as an In field, which is
	// caller-supplied and would be a cross-tenant read the caller asserted for
	// itself. fiber runs middleware in registration order, so one installed after
	// the leaves below would never run. Serve installs this binary-wide too, but
	// this package's own tests do not run Serve, so a typed op relying on that
	// would 403 in every test here and work only in production.
	g.Use(cloud.Bridge())

	// Declared on the GROUP, so each op's path is the prefix composed with its
	// leaf — the same composition the router does, and the identity every
	// projection keys on. cmd/zipdoc resolves the prefix the same way, so the doc
	// comments reach the document and the tool list.
	o := ops{s: s}
	g.Get("/summary", o.summary)
	g.Get("/providers", o.providers)
	g.Get("/credentials", o.credentials)
	g.Put("/credentials", o.putCredentials)

	g.Get("/accounts", o.listAccounts)
	g.Post("/accounts", o.createAccount, zip.WithStatus(http.StatusCreated))
	g.Get("/accounts/:id", o.getAccount)
	g.Put("/accounts/:id", o.updateAccount)
	g.Delete("/accounts/:id", o.deleteAccount)

	g.Get("/posts", o.listPosts)
	g.Post("/posts", o.createPost, zip.WithStatus(http.StatusCreated))
	g.Get("/posts/:id", o.getPost)
	g.Put("/posts/:id", o.updatePost)
	g.Delete("/posts/:id", o.deletePost)
	g.Post("/posts/:id/publish", o.publish)
}

// limitOf reads the caller's ?limit token. It TRIMS before parsing and falls back
// to the default on anything it cannot read, which is why the field carrying it is
// a string: zip's own setScalar (typed.go:407) parses with strconv.ParseInt and no
// trim, and leaves an unreadable value at the field's ZERO — so an int field would
// refuse `?limit=%2050`, which is a page of fifty here, and could not tell
// `?limit=0` from `?limit=abc`. One value, one parse rule.
func limitOf(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return defaultLimit
	}
	if n > maxLimit {
		return maxLimit
	}
	return n
}

// normProvider lower-cases + defaults (empty → x) and validates against the fixed
// provider vocabulary.
func normProvider(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "x", true
	}
	return v, providers[v]
}

// normAccountStatus lower-cases + defaults (empty → connected) and validates.
func normAccountStatus(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "connected", true
	}
	return v, accountStatuses[v]
}

// normPostStatus lower-cases + defaults (empty → draft) and validates.
func normPostStatus(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "draft", true
	}
	return v, postStatuses[v]
}

// nonNeg clamps a signed amount to >= 0 (schedule timestamps are never negative).
func nonNeg(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

// normMedia trims each media URL, drops empties, bounds each to maxField and the
// whole list to maxMedia, and returns a non-nil slice. This is the ONE place a
// post's media is sanitized on write (create + update), mirroring how content and
// channel are normalized — the store just persists what this returns.
func normMedia(in []string) []string {
	out := make([]string, 0, len(in))
	for _, u := range in {
		if u = text.Trim(u, maxField); u == "" {
			continue
		}
		out = append(out, u)
		if len(out) >= maxMedia {
			break
		}
	}
	return out
}

// mapErr maps a store sentinel error to the right HTTP error. Non-sentinel errors
// become a 500 with the wrapped message.
func mapErr(err error, notFoundMsg string) error {
	if errors.Is(err, dialect.ErrText) {
		return zip.ErrBadRequest(err.Error())
	}
	switch err {
	case errNotFound:
		return zip.ErrNotFound(notFoundMsg)
	case errConflict:
		return zip.ErrConflict("already exists")
	case errSent:
		return zip.ErrConflict("this post has already been sent; create a new post instead")
	default:
		return zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
}

// mapPublishErr maps a publishPost control error to an honest HTTP status: not-found →
// 404, provider-not-configured → 503 (with the missing-credentials detail), else 500.
// Each is a returned zip error, which is what the untyped handler returned too — so
// typing moved no refusal: zip renders the same RFC 9457 problem members it already
// did (zip problem.go).
func mapPublishErr(err error) error {
	switch {
	case errors.Is(err, errNotFound):
		return zip.ErrNotFound("post not found")
	case errors.Is(err, errProviderNotConfigured):
		return zip.Errorf(http.StatusServiceUnavailable, "%v", err)
	default:
		return zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
}

// Shutdown stops the scheduler and closes the social store once all active
// social/post mounts have released it. Idempotent.
func Shutdown() error {
	mountMu.Lock()
	defer mountMu.Unlock()
	if mountRefs > 1 {
		mountRefs--
		return nil
	}
	mountRefs = 0
	stopScheduler()
	stopScheduler = func() {}
	if mounted == nil || mounted.State.store == nil {
		mounted = nil
		return nil
	}
	err := mounted.State.store.Close()
	mounted = nil
	return err
}
