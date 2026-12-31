package reference

// override.go is a tenant's own say over the shared baseline: the entries this
// organisation allows or denies whatever the published data says.
//
// ISOLATION IS SCOPED + FORCED RLS (locus.Tenants). Every override lives in the
// shared reference schema on hanzo-sql (or one encrypted SQLite file off-cluster)
// with leading org_id on the primary key and forced PostgreSQL row-level security.
// Every statement acts for the validated org parked on its context via scoped().
//
// The wire agrees with the store: no In struct carries a scope, an org or a
// tenant field, so a caller cannot even NAME another organisation. The
// org scope is minted from the validated principal and from nothing else.
//
// THE BOUND IS PER TENANT, AND IT IS IN BYTES. An organisation may occupy
// ownBudget on the shared volume; maxOverrides is that budget divided by what a
// row actually costs, so the count IS the byte bound rather than a number
// standing next to one. The write past it is refused. A shared cap would let one
// organisation's list quietly evict another's; a per-tenant cap means a tenant
// can only ever degrade itself.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/orm/tenant"
)

// orgKey parks the org a statement acts for. Unexported: only scoped sets it.
type orgKey struct{}

// scoped binds ctx to org for every statement made with it.
func scoped(ctx context.Context, org string) context.Context {
	return context.WithValue(ctx, orgKey{}, org)
}

// tenantOf is the resolver orm/tenant asks.
func tenantOf(ctx context.Context) (string, bool) {
	org, ok := ctx.Value(orgKey{}).(string)
	return org, ok && org != ""
}

var tables = []tenant.Table{{
	Name: "override",
	Fields: []tenant.Field{
		{Name: "set", Type: tenant.Text},
		{Name: "key", Type: tenant.Text},
		{Name: "verdict", Type: tenant.Text},
		{Name: "note", Type: tenant.Text, Default: ""},
		{Name: "at", Type: tenant.Text},
		{Name: "by", Type: tenant.Text, Default: ""},
	},
	Key: []string{"set", "key"},
}}

type overrideRow struct {
	Set     string `db:"set"`
	Key     string `db:"key"`
	Verdict string `db:"verdict"`
	Note    string `db:"note"`
	At      string `db:"at"`
	By      string `db:"by"`
}

func (r overrideRow) toOverride() ReferenceOverride {
	return ReferenceOverride{
		Key:     r.Key,
		Verdict: r.Verdict,
		Note:    r.Note,
		At:      r.At,
		By:      r.By,
	}
}

// ownBudget is THE per-organisation bound, and it is in BYTES because bytes are
// the dimension that binds: every org's SQLite file sits on the ONE volume this
// deployment mounts, and what that volume runs out of is space, not rows.
//
// It is the PRIMARY figure and [maxOverrides] is its quotient. The other way
// round — a chosen row count with a byte figure computed beside it — is how the
// ceiling came to understate the truth by 1.69x: the count was picked, the
// per-row cost was asserted rather than measured, and nothing compared either to
// a real store.
const ownBudget = 128 << 20 // 128 MiB

// rowBytes is what ONE worst-case override costs on a real store: every column
// at its own bound, the implicit index over the primary key, page slack and the
// encryption. It is MEASURED and then published here, in that order —
// [TestOneOrgsOverridesCostWhatTheyArePublishedToCost] fills a real store with
// worst-case rows and fails if one costs more than this.
//
// The measurement is 1,952 bytes; 2,048 leaves a page of room for a schema that
// gains a bounded column before the figure has to be restated.
const rowBytes = 2048

// maxOverrides is how many entries one organisation may hold in one set, and it
// is DERIVED: the budget divided by what a row costs, across the sets the
// catalog publishes. Adding a set lowers it, which is the honest consequence —
// the alternative is a per-set count that quietly multiplies into more volume
// every time the catalog grows.
func maxOverrides() int { return ownBudget / (len(Catalog()) * rowBytes) }

// maxActor bounds, IN BYTES, the writer recorded on a row.
//
// It is a term of [stated], and leaving it unbounded meant the widest row a
// caller could write had no width at all: the writer is [actor]'s reading of the
// X-User-Id the request carries, so it was a caller-sized value stored
// [maxOverrides] times in every set the catalog publishes, on the ONE volume
// every organisation's file sits on. A count over caller-sized values is not a
// byte bound, so neither [rowBytes] nor anything derived from it meant anything
// until this bound existed.
//
// The bound is at the store rather than at the wire op because the row is
// what the budget is about: bounded where a row is written, it holds for every
// path that reaches the store and not only the one a reviewer happened to read.
// 128 bytes is three times the UUID IAM mints.
const maxActor = 128

// errActor separates the two refusals [put] can produce. The row cap is a
// CONFLICT — the organisation already holds what it holds — and an over-long
// writer is a BAD REQUEST, because it is a value that arrived on this call.
var errActor = errors.New("the writer on this row is past its bound")

// stated is the sum of the bounded terms one row carries on the wire. It is NOT
// what a row costs on disk — [rowBytes] is, and it is larger, because a store
// adds an index, page slack and encryption to the bytes a caller sent. Keeping
// both, named apart, is what stops the wire figure from being mistaken for the
// storage figure again.
const stated = maxKey + maxNote + maxActor

// ownVolume is what one organisation may actually occupy: the derived count,
// times the sets, times the measured row cost. By construction it is at or under
// [ownBudget] — the count is that division — so this is a restatement of the
// budget and never a second, disagreeing figure.
func ownVolume() int64 { return int64(maxOverrides()) * int64(len(Catalog())) * rowBytes }

// The two verdicts an override can carry. An override is a DECISION, unlike a
// baseline entry, which carries facts and leaves the decision to policy — the
// tenant is the only party entitled to say "for us, this one is fine".
const (
	Allow = "allow"
	Deny  = "deny"
)

// verdictOK is the closed vocabulary. Anything else is refused on arrival: a
// free-text verdict cannot be counted, tested or acted on.
func verdictOK(v string) bool { return v == Allow || v == Deny }

// overrides is the shared locus.Tenants override store for all organisations.
type overrides struct {
	db      *tenant.DB
	closeFn func() error
}

// orgOverrides pairs the shared override store with one org's scoped context so
// answer() can consult it without carrying a separate context parameter.
type orgOverrides struct {
	store *overrides
	ctx   context.Context
}

func (o *orgOverrides) pick(set string, candidates []string) (ReferenceOverride, bool, error) {
	return o.store.pick(o.ctx, set, candidates)
}

// openOverrides opens and migrates the shared locus.Tenants override database.
func openOverrides(ctx context.Context, dataDir string) (*overrides, error) {
	db, closeFn, err := locus.Tenants(ctx, locus.Tenancy{
		Name:    subsystem,
		DataDir: dataDir,
		Tables:  tables,
		Tenant:  tenantOf,
	})
	if err != nil {
		return nil, fmt.Errorf("reference: open overrides: %w", err)
	}
	return &overrides{db: db, closeFn: closeFn}, nil
}

func (o *overrides) Close() error {
	if o == nil || o.closeFn == nil {
		return nil
	}
	return o.closeFn()
}

// ReferenceOverride is one entry a tenant laid over the baseline.
type ReferenceOverride struct {
	// Key is the member this organisation is speaking about.
	Key string `json:"key"`
	// Verdict is allow or deny.
	Verdict string `json:"verdict"`
	// Note is why, in the operator's own words. Optional, and bounded.
	Note string `json:"note,omitempty"`
	// At is when it was written, RFC 3339.
	At string `json:"at"`
	// By is who wrote it.
	By string `json:"by,omitempty"`
}

// count is how many entries the scoped organisation holds in one set.
func (o *overrides) count(ctx context.Context, set string) (int, error) {
	n, err := o.db.Select[overrideRow]("override").Where(tenant.Eq("set", set)).Count(ctx)
	return int(n), err
}

// put writes entries, replacing an existing key. Idempotent on (set, key): the
// same entry written twice is one entry.
//
// The whole batch is one transaction, so a batch that would cross the per-set
// bound writes nothing rather than half of itself — a half-applied deny list is
// worse than a refused one, because nobody can tell which half applied.
func (o *overrides) put(ctx context.Context, set string, in []ReferenceOverride, by string, now time.Time) (int, error) {
	if len(in) == 0 {
		return 0, nil
	}
	// Refused rather than shortened: the writer is who an adverse action is
	// attributed to, and a truncated identity names someone who does not exist.
	if len(by) > maxActor {
		return 0, fmt.Errorf("%w: it is %d bytes and the bound is %d; a stored writer is a term of the %d MiB every organisation may hold",
			errActor, len(by), maxActor, ownVolume()>>20)
	}
	// A key, a note or a writer that PostgreSQL cannot keep (a NUL, bytes that are not
	// UTF-8) is refused here on both engines, as the wire refuses it first.
	if dialect.Text(by) != nil {
		return 0, fmt.Errorf("%w: it is not text", errActor)
	}
	for _, e := range in {
		if err := dialect.Text(e.Key, e.Verdict, e.Note); err != nil {
			return 0, fmt.Errorf("an override's key and note: %w", err)
		}
	}
	stamp := now.UTC().Format(time.RFC3339)
	err := o.db.Tx(ctx, func(tx *tenant.DB) error {
		held, err := tx.Select[overrideRow]("override").Where(tenant.Eq("set", set)).Count(ctx)
		if err != nil {
			return err
		}
		var fresh int
		for _, e := range in {
			exists, err := tx.Select[overrideRow]("override").
				Where(tenant.And(tenant.Eq("set", set), tenant.Eq("key", e.Key))).
				Exists(ctx)
			if err != nil {
				return err
			}
			if !exists {
				fresh++
			}
		}
		if int(held)+fresh > maxOverrides() {
			return fmt.Errorf("this org already holds %d overrides in %q and the bound is %d", held, set, maxOverrides())
		}
		for _, e := range in {
			if err := tx.Upsert(ctx, "override", overrideRow{
				Set:     set,
				Key:     e.Key,
				Verdict: e.Verdict,
				Note:    e.Note,
				At:      stamp,
				By:      by,
			}, "set", "key"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(in), nil
}

// clear removes one entry, reporting whether there was one.
func (o *overrides) clear(ctx context.Context, set, key string) (bool, error) {
	if dialect.Text(key) != nil {
		return false, nil // no such key can be stored, so there is none to remove
	}
	n, err := o.db.Delete(ctx, "override", tenant.And(tenant.Eq("set", set), tenant.Eq("key", key)))
	return n > 0, err
}

// list pages one set's entries in key order.
func (o *overrides) list(ctx context.Context, set, after string, limit int) ([]ReferenceOverride, error) {
	if dialect.Text(after) != nil {
		return []ReferenceOverride{}, nil // nothing is stored past a cursor that is not text
	}
	rows, err := o.db.Select[overrideRow]("override").
		Where(tenant.And(tenant.Eq("set", set), tenant.Gt("key", after))).
		OrderBy("key").
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ReferenceOverride, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toOverride())
	}
	return out, nil
}

// pick resolves the MOST SPECIFIC override among a bounded candidate list.
//
// The candidates come from the SAME function the baseline lookup uses
// (candidates, in resolve.go), most specific first, so an override and a
// baseline entry are matched by one rule. Two matchers would mean a tenant's
// deny of tempbox.example covering mail.tempbox.example in the baseline's sense
// but not in their own, which is a surprise nobody can debug.
//
// One query with a bounded IN list, never a scan of the tenant's whole set.
func (o *overrides) pick(ctx context.Context, set string, candidates []string) (ReferenceOverride, bool, error) {
	if len(candidates) == 0 {
		return ReferenceOverride{}, false, nil
	}
	valid := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if dialect.Text(c) != nil {
			continue // no such key can be stored, so it cannot be the answer
		}
		valid = append(valid, c)
	}
	if len(valid) == 0 {
		return ReferenceOverride{}, false, nil
	}
	rows, err := o.db.Select[overrideRow]("override").
		Where(tenant.And(tenant.Eq("set", set), tenant.In("key", valid...))).
		All(ctx)
	if err != nil {
		return ReferenceOverride{}, false, err
	}
	found := make(map[string]ReferenceOverride, len(rows))
	for _, r := range rows {
		found[r.Key] = r.toOverride()
	}
	// candidates is ordered most specific first, so the first hit is the answer.
	for _, c := range candidates {
		if e, ok := found[c]; ok {
			return e, true, nil
		}
	}
	return ReferenceOverride{}, false, nil
}
