package trust

//go:generate go run zap-proto.io/zip/cmd/zipdoc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	htrust "github.com/hanzoai/trust"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/spec"
	luxlog "lux.network/log"
)

// prefix is the one address this subsystem answers at. Named once: the routes
// compose off it and manifest.PrefixesFor("trust") must agree with it.
const prefix = "/v1/trust"

// maxBody caps a write. A control, a policy or an FAQ entry is a small
// structured record; anything larger is malformed or hostile.
const maxBody = 1 << 20 // 1 MiB

// state is trust's own data; shared deps live in the embedded cloud.Base.
type state struct {
	host   *tenantStore
	engine *engine
}

// mounted is the active service so Shutdown can release the per-tenant stores.
var mounted *cloud.Service[state]

// Mount wires the /v1/trust/* surface onto app per HIP-0106.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("trust: nil app")
	}
	if cloud.DataDir() == "" {
		return fmt.Errorf("trust.Use:  empty DataDir")
	}
	zapp := app

	// The organization whose inventory is compiled in is the deployment's OWN
	// brand org, so a white-label deployment publishes ITS controls and not
	// ours. Resolved once, here, because which org that is, is deployment
	// configuration.
	home := homeOrg(deps)

	store, err := newTenantStore("trust", cloud.DataDir(), migrate, seed(home, cloud.Brand()))
	if err != nil {
		return fmt.Errorf("trust.Use:  store: %w", err)
	}
	eng := &engine{store: store, home: home, audit: deps.Audit}

	s := &cloud.Service[state]{Base: cloud.NewBase(deps, "trust"), State: state{host: store, engine: eng}}
	mounted = s
	routes(zapp, s)

	s.Log.Info("trust mounted in-process (native Go + per-tenant Base)",
		"prefix", prefix,
		"version", htrust.Version,
		"home", home,
		"trail", deps.Audit != nil,
		"brand", cloud.Brand(),
	)
	return nil
}

// migrate is the NewBase Migrate hook: the bundle's own DDL, in the transaction that
// holds the store's migration lock. The bundle's module owns the schema, beside the SQL
// written against it, and takes the one clause the engines spell differently: how the
// ordered id column compares.
func migrate(ctx context.Context, tx *sql.Tx, d dialect.Dialect) error {
	_, err := tx.ExecContext(ctx, htrust.Schema(d.Bytewise()))
	return err
}

// homeOrg is the organization whose compiled-in inventory this deployment
// serves. It is the brand's own org — "hanzo" on api.hanzo.ai, "lux" on
// api.lux.cloud — so a white-label deployment never publishes another brand's
// controls under its own name.
func homeOrg(deps cloud.Deps) string {
	if b := strings.TrimSpace(cloud.Brand()); b != "" {
		return strings.ToLower(b)
	}
	return "hanzo"
}

// seed gives the deployment's OWN organization a published profile the first
// time its store opens, and every other organization nothing.
//
// The reason is that our inventory is already public — it is compiled into the
// bundle and committed in the open — so a deployment whose own centre answered
// 404 until somebody posted a profile would be withholding something it has
// already published. A customer's centre is the opposite case: theirs is empty
// and unpublished until they decide otherwise, which is why this seeds one
// organization and not all of them.
//
// It runs ONCE, on first open, and never overwrites: an organization that has
// edited its profile keeps what it wrote.
func seed(home, id string) func(context.Context, string, *sql.DB) error {
	return func(ctx context.Context, tenant string, db *sql.DB) error {
		if tenant != home {
			return nil
		}
		name := strings.TrimSpace(id)
		if name == "" {
			name = home
		}
		profile := map[string]any{
			"name":      brand.Display(name),
			"tagline":   "How we run, in public.",
			"summary":   "Every control here names the repository and file where its mechanism lives, and every coverage number is computed from that inventory against each framework's whole published clause list.",
			"published": true,
		}
		body, err := json.Marshal(profile)
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx,
			`INSERT INTO record (kind, id, ord, data, updated) VALUES ('profile', '', 0, $1, $2)
			 ON CONFLICT(kind, id) DO NOTHING`,
			string(body), time.Now().UnixMilli())
		return err
	}
}

// parseStamp parses one RFC 3339 bound. Malformed bounds are rejected before this
// runs; an unparseable value leaves the bound unset rather than guessing.
func parseStamp(s string) (time.Time, bool) {
	if s = strings.TrimSpace(s); s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// routes wires the /v1/trust surface.
//
// Every op is TYPED, which is what makes each one an OpenAPI operation with a
// schema, an MCP tool, a CLI command and a method in eight generated SDKs
// rather than an address and nothing else.
//
// They are declared on the GROUP, so an op's path is the prefix composed with
// its leaf — the identity every projection keys on, and the form cmd/zipdoc
// resolves. cloud.Bridge is absent on purpose: the composer owns that install,
// and it is what parks the validated org a typed op reads off the context.
func routes(zapp cloud.Router, s *cloud.Service[state]) {
	o := ops{s: s}
	g := zapp.Group(prefix)

	// No /health here. The composer registers GET /v1/<name>/health for every app
	// that does not own its own (serve.go), and a second declaration of one
	// address is not a shadowing risk but a REFUSAL — zip will not compose the
	// program at all, so the plugin binary panics at startup. Nothing is lost:
	// which inventory is running rides on every substantive answer as `version`.
	g.Get("/published/:org", o.published)
	g.Get("/profile", o.profile)
	g.Get("/controls", o.listControls)
	g.Get("/controls/:id", o.getControl)
	g.Get("/frameworks", o.listFrameworks)
	g.Get("/coverage", o.coverage)
	g.Get("/coverage/:framework", o.frameworkCoverage)
	g.Get("/documents", o.listDocuments)
	g.Get("/subprocessors", o.listSubprocessors)
	g.Get("/policies", o.listPolicies)
	g.Get("/faq", o.listFaq)
	g.Get("/updates", o.listUpdates)
	g.Get("/risk", o.risk)
	g.Get("/evidence", o.evidence)

	// The caller's own whole centre, one request. Declared on the APP with its
	// absolute path because this op IS the prefix: g.Get("") composes to
	// "/v1/trust/", a different address, which would ship in the document and in
	// every SDK. Same reason apps/plan and apps/pricing declare theirs absolutely.
	g.Get("", o.center)

	// Writes. One address per section, so a caller names the section in the path
	// and the bundle's one write path validates it.
	g.Put("/:kind/:id", o.put)
	g.Delete("/:kind/:id", o.remove)

}

// The published endpoint renders `security: []`. A published trust centre is a
// public document, and requiring a bearer to read one would defeat the point of
// publishing it. It reaches nothing else: the bundle refuses every other route
// without the validated tenant, and this one refuses an organization that has
// not published.
//
// Declared in init() and not in routes(): openapi.Open registers into a
// PROCESS-WIDE table and panics on a duplicate, so a second Mount in one process
// — which is what a test binary does, and what a host that remounts would do —
// would take the program down on a declaration that has not changed.
func init() {
	spec.Open(prefix+"/published/{org}", "GET")
}

// Shutdown closes the per-tenant stores. Idempotent.
func Shutdown(context.Context) error {
	if mounted == nil || mounted.State.host == nil {
		return nil
	}
	err := mounted.State.host.Close()
	mounted = nil
	return err
}

// log is the subsystem logger, for the one failure that is the host's rather
// than the caller's.
func (o ops) log() luxlog.Logger { return o.s.Log }
