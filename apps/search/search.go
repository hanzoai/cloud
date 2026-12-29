package search

import (
	"context"
	"errors"

	"hanzo.ai/cloud/apps/search/ask"
	"hanzo.ai/cloud/apps/search/catalog"
	"hanzo.ai/cloud/apps/search/seo"
	"hanzo.ai/cloud/apps/search/taxonomy"
	retrieval "hanzo.ai/cloud/client/search"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// The typed search route and Team use one request and response contract.
const (
	BackendIndex   = retrieval.BackendIndex
	BackendVector  = retrieval.BackendVector
	BackendCode    = retrieval.BackendCode
	BackendFiles   = retrieval.BackendFiles
	BackendRerank  = retrieval.BackendRerank
	StatusOK       = retrieval.StatusOK
	StatusDegraded = retrieval.StatusDegraded
	StatusDisabled = retrieval.StatusDisabled
	StatusSkipped  = retrieval.StatusSkipped
	ModeAuto       = retrieval.ModeAuto
	ModeText       = retrieval.ModeText
	ModeSemantic   = retrieval.ModeSemantic
	ModeHybrid     = retrieval.ModeHybrid
)

// Keep the aliases for Go callers. Query names the retrieval types directly
// because zipdoc v1.37.54 reads field comments from named types but skips aliases.
type Request = retrieval.Request
type Provenance = retrieval.Provenance
type Hit = retrieval.Hit
type BackendStatus = retrieval.BackendStatus
type Fusion = retrieval.Fusion

// Mount wires the surface. Every route is a typed op, so it projects to OpenAPI,
// MCP tools and the generated CLI from the SAME registration — a Router without
// the op registry cannot carry it, and the mount fails loudly rather than
// registering routes no projection would know about.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("search: nil app")
	}
	b := cloud.NewBase(deps, "search")
	log = b.Log
	retrieval.Configure(log, deps.Embed)
	search := app.Group("/v1/search")
	search.Post("", Query,
		zip.WithOperationID("search"),
		zip.WithSummary("Hybrid search over the org's own corpora"),
		zip.WithTags("search"))
	mountInventory(app, deps)
	// Folded seo, taxonomy, catalog, and ask surfaces share the /v1/search owner.
	if err := seo.Use(app, deps); err != nil {
		return err
	}
	if err := taxonomy.Use(app, deps); err != nil {
		return err
	}
	if err := catalog.Use(app, deps); err != nil {
		return err
	}
	if err := ask.Use(app, deps); err != nil {
		return err
	}
	b.Log.Info("search surface mounted")
	return nil
}

// Shutdown stops the folded taxonomy surface cleanly.
func Shutdown(ctx context.Context) error {
	return taxonomy.Shutdown(ctx)
}

// log is the surface's logger, set at mount. Degradation is logged as well as
// returned: the response tells the CALLER, the log tells the OPERATOR, and the
// five-day outage happened because neither was told.
var log luxlog.Logger

// Query is the typed op behind POST /v1/search. It does exactly two things the
// in-process entry point must not do: resolve the tenant from the validated
// principal, and refuse when there is none. Everything else is ForOrg.
func Query(ctx context.Context, in *retrieval.Request) (*retrieval.Fusion, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, zip.ErrForbidden("valid principal required")
	}
	org, ok := principal.Org(c)
	if !ok {
		return nil, principal.Refused(c)
	}
	// The documents a person owns are keyed on SubjectOf, as knowledge keys
	// them (apps/knowledge hooks.go subject), never on the token's `sub`: a
	// member's key and an application named after them share that.
	p, _ := principal.Minted(c)
	subject, _ := principal.SubjectOf(p)
	return ForOrg(ctx, org, subject, in)
}

// ForOrg is the composition itself, for callers that have ALREADY established the
// tenant by some other means than an HTTP principal — notably the Team transactor,
// which runs in this same binary and holds a session whose space is its org.
// Such a caller gets the identical fused answer with no HTTP hop and no second
// retrieval path.
//
// org MUST be a tenant the caller has authenticated. This function does not and
// cannot check that; it is the caller's boundary, exactly as it is for every other
// in-process store API in the codebase.
//
// subject is the asking person, or "" for a caller that is the org itself; it
// decides whose owned knowledge documents are in reach and nothing else.
func ForOrg(ctx context.Context, org, subject string, in *Request) (*Fusion, error) {
	return retrieval.ForOrg(ctx, org, subject, in)
}
