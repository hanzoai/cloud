// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

// linkuse.go — the holder's side of a link (link.go), signed out.
//
// EVERY REFUSAL IS ONE ANSWER. An org that does not exist, a grant that does
// not, a wrong token, an expired or revoked link, a maker who may no longer do
// this and a page of nobody's applications get the same status, headers and
// body. Up to the token matching, each costs the same too: the address window,
// one index read and one hash. Nothing of an org is opened, written to the
// audit trail or counted against its limits before that.
//
// CORS says nothing about an org. A preflight is answered alike for every path,
// and every answer reflects the asking page's origin, so none of them tells
// whether an org exists or who its applications are. What an origin decides is
// kept on the server: a link is used from a page of the org's registered
// applications, or by a caller that is no page at all.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"hanzo.ai/dbx"
	"zap-proto.io/zip"

	"hanzo.ai/account"
	"hanzo.ai/base/core"
	"hanzo.ai/base/tools/types"
	"hanzo.ai/cloud/client"
	iampeer "hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/edge"
	"hanzo.ai/cloud/sdk/geo"
	"hanzo.ai/cloud/sdk/meter"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/spec"
)

const (
	// linkHeader carries the token. It is never read from the address.
	linkHeader = "X-Link-Token"
	// Per minute. A person opening a page, not a crawler; and one org's links,
	// leaked or busy, do not spend another's.
	linkAddressRate = 30
	linkGrantRate   = 30
	linkOrgRate     = 300
	// linkRemembered is how long IAM's answer about a maker or an org's pages is
	// reused. A maker who leaves is refused within it.
	linkRemembered = 5 * time.Second
)

var (
	linkAddresses = cloud.NewWindow("base-link-address", linkAddressRate, time.Minute)
	linkGrants    = cloud.NewWindow("base-link-grant", linkGrantRate, time.Minute)
	linkOrgs      = cloud.NewWindow("base-link-org", linkOrgRate, time.Minute)
)

// A link's holder has no credential but the link: these two are declared by
// method, as a public form is.
func init() {
	for method, doc := range map[string][2]string{
		http.MethodGet: {"Read one record by a link",
			"Answers the fields the link names, of the one record it names, to whoever sends its token in " + linkHeader +
				". Every refusal is the same 404."},
		http.MethodPatch: {"Write one record by a link",
			"Writes fields the link names, and only those, to the one record it names. Any other field in the body is a 400; " +
				"a link whose writes are spent answers 409."},
	} {
		at := "/v1/base/link/:org/:grant"
		spec.Open(at, method)
		spec.Describe(at, method, doc[0], doc[1])
	}
}

var (
	// errLinkUsed is a grant whose writes are spent.
	errLinkUsed = errors.New("base: this link has been used")
	// errNoLink is every refusal a holder may not tell apart.
	errNoLink = errors.New("base: no such link")
)

func noLink() error { return zip.ErrNotFound(errNoLink.Error()) }

// links is what using a link asks of the deployment.
type links struct {
	index *linkIndex
	// audit takes every use of a link, and meter attributes it to the org.
	audit *audit.Recorder
	meter *cloud.Meter
	// ask is IAM's answer about a member, and pages its answer about which
	// origins are the org's applications.
	ask   func(ctx context.Context, org, sub string) (client.MemberStanding, error)
	pages func(ctx context.Context, org string) ([]string, error)

	standings remembered[client.MemberStanding]
	origins   remembered[[]string]
	// refused counts signed-out requests that did not hold a link: a number, so
	// guessing fills nothing.
	refused atomic.Int64
}

func newLinks(index *linkIndex, rec *audit.Recorder, m *cloud.Meter) *links {
	return &links{index: index, audit: rec, meter: m,
		ask: func(ctx context.Context, org, sub string) (client.MemberStanding, error) {
			out, err := iampeer.IAMStanding(cloud.For(context.WithoutCancel(ctx), org), &client.SubjectIn{Subject: sub})
			if err != nil || out == nil {
				return client.MemberStanding{}, fmt.Errorf("base: ask IAM about a link's maker: %w", err)
			}
			return *out, nil
		},
		pages: func(ctx context.Context, org string) ([]string, error) {
			out, err := iampeer.IAMAppOrigins(cloud.For(context.WithoutCancel(ctx), org), &client.AppOriginsIn{})
			if err != nil || out == nil {
				return nil, fmt.Errorf("base: ask IAM for an org's origins: %w", err)
			}
			return out.Origins, nil
		},
	}
}

// remembered keeps an answer for linkRemembered.
type remembered[T any] struct {
	mu   sync.Mutex
	seen map[string]struct {
		at time.Time
		v  T
	}
}

func (r *remembered[T]) get(key string, ask func() (T, error)) (T, error) {
	r.mu.Lock()
	e, ok := r.seen[key]
	r.mu.Unlock()
	if ok && time.Since(e.at) < linkRemembered {
		return e.v, nil
	}
	v, err := ask()
	if err != nil {
		return v, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil || len(r.seen) > 10_000 {
		r.seen = map[string]struct {
			at time.Time
			v  T
		}{}
	}
	r.seen[key] = struct {
		at time.Time
		v  T
	}{time.Now(), v}
	return v, nil
}

func (l *links) standing(ctx context.Context, org, sub string) (client.MemberStanding, error) {
	return l.standings.get(org+"\x00"+sub, func() (client.MemberStanding, error) { return l.ask(ctx, org, sub) })
}

func (l *links) turnedAway(ctx context.Context) error {
	l.refused.Add(1)
	if c, err := otel.Meter("hanzo.ai/cloud/apps/base").Int64Counter("hanzo_base_link_refused_total",
		metric.WithDescription("Signed-out requests that held no link")); err == nil {
		c.Add(ctx, 1)
	}
	return noLink()
}

// linkHeaders are every holder answer's, the refusals' included.
func linkHeaders(c *zip.Ctx) {
	c.SetHeader("Cache-Control", "no-store")
	c.Fiber().Vary("Origin")
	if origin := c.Header("Origin"); edge.WebOrigin(origin) {
		c.SetHeader("Access-Control-Allow-Origin", origin)
	}
}

func tooMany(c *zip.Ctx) error {
	c.SetHeader("Retry-After", "60")
	return zip.Errorf(http.StatusTooManyRequests, "too many requests; retry later")
}

// useLink serves the holder of a link.
func useLink(c *zip.Ctx) error {
	s := mounted
	if s == nil || s.pool == nil || s.links == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "base: hosted Bases are not embedded in this deployment")
	}
	linkHeaders(c)
	if !linkAddresses.Take(geo.IP(c)) {
		return tooMany(c)
	}
	if c.Method() == http.MethodOptions {
		c.SetHeader("Access-Control-Allow-Methods", "GET, PATCH")
		c.SetHeader("Access-Control-Allow-Headers", linkHeader+", Content-Type")
		c.SetHeader("Access-Control-Max-Age", "600")
		return c.NoContent(http.StatusNoContent)
	}
	return s.serveLink(c)
}

func (s *subsystem) serveLink(c *zip.Ctx) error {
	l := s.links
	org, id := c.Param("org"), c.Param("grant")

	// The same work whether or not the grant exists: one read, one hash, one
	// comparison in constant time.
	h, err := l.index.get(c.Context(), org, id)
	if err != nil {
		c.Log().Error("base: link index", "err", err)
		return zip.Errorf(http.StatusServiceUnavailable, "try again")
	}
	stored := h.hash
	if stored == "" {
		stored = mint.Hash("")
	}
	match := mint.Matches(c.Header(linkHeader), stored)
	if !match || h.revoked || time.Now().Unix() >= h.expires {
		return l.turnedAway(c.Context())
	}

	// The token is this grant's. Only now is anything of the org's spent.
	if !linkGrants.Take(org+"/"+id) || !linkOrgs.Take(org) {
		return tooMany(c)
	}
	app, release, err := s.pool.pin(org)
	if err != nil {
		c.SetHeader("Retry-After", "5")
		return zip.Errorf(http.StatusServiceUnavailable, "try again")
	}
	defer release()
	g, err := app.FindRecordById(linkCollection, id)
	if err != nil {
		return l.turnedAway(c.Context())
	}
	if origin := c.Header("Origin"); origin != "" {
		pages, err := l.origins.get(org, func() ([]string, error) { return l.pages(c.Context(), org) })
		if err != nil || !slices.Contains(pages, origin) {
			return l.turnedAway(c.Context())
		}
	}
	var by maker
	if err := g.UnmarshalJSONField("maker", &by); err != nil {
		return l.turnedAway(c.Context())
	}
	now, err := l.standing(c.Context(), org, by.Sub)
	if err != nil {
		c.Log().Error("base: a link's maker could not be checked", "org", org, "grant", id, "err", err)
		return zip.Errorf(http.StatusServiceUnavailable, "try again")
	}
	if !now.Member {
		return l.turnedAway(c.Context())
	}

	write := c.Method() == http.MethodPatch
	action, result := "base.link.read", "success"
	if write {
		action, result = "base.link.write", "begun"
	}
	// Recorded before it is done: a use the trail cannot hold is not made.
	if err := l.record(c, org, id, action, result); err != nil {
		return err
	}
	// Signed-out use is the org's that made the link.
	l.meter.Record(account.Org(org), "base.link", meter.Usage{RequestID: c.RequestID()})

	out, err := apply(c, app, g, org, by, now, write)
	if write {
		outcome := "success"
		if err != nil {
			outcome = "failure"
		}
		if rerr := l.record(c, org, id, action, outcome); rerr != nil && err == nil {
			c.Log().Error("base: a link's write stands; its outcome was not recorded", "org", org, "grant", id, "err", rerr)
		}
	}
	switch {
	case errors.Is(err, errNoLink):
		return l.turnedAway(c.Context())
	case errors.Is(err, errLinkUsed):
		return zip.Errorf(http.StatusConflict, "%s", errLinkUsed.Error())
	case err != nil:
		return err
	}
	return c.JSON(http.StatusOK, out)
}

// record puts one use on the audit trail. It names the grant, the action and the
// caller's address, and never the token.
func (l *links) record(c *zip.Ctx, org, grant, action, result string) error {
	if l.audit == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "links need the audit trail, which this deployment does not hold")
	}
	_, err := l.audit.Append(c.Context(), audit.Record{
		Actor:     audit.Actor{Org: org, Sub: "link:" + grant},
		Action:    action,
		Resource:  audit.Resource{Type: "base.link", ID: grant},
		Auth:      audit.AuthContext{Method: "link"},
		Outcome:   audit.Outcome{Result: result},
		SourceIP:  geo.IP(c),
		RequestID: c.RequestID(),
		Method:    c.Method(),
	})
	if err != nil {
		c.Log().Error("base: a link's use was not recorded, so it was refused", "org", org, "grant", grant, "err", err)
		return zip.Errorf(http.StatusServiceUnavailable, "try again")
	}
	return nil
}

// apply reads, and for a PATCH first writes, the grant's one record.
func apply(c *zip.Ctx, app core.App, g *core.Record, org string, by maker, now client.MemberStanding, write bool) (map[string]any, error) {
	var patch map[string]any
	if write {
		body := c.Body()
		if len(body) > maxLinkBody {
			return nil, zip.Errorf(http.StatusRequestEntityTooLarge, "at most %d bytes", maxLinkBody)
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		if err := dec.Decode(&patch); err != nil || len(patch) == 0 {
			return nil, zip.ErrBadRequest("the body is an object of the fields to write")
		}
		if _, err := dec.Token(); err != io.EOF {
			return nil, zip.ErrBadRequest("the body is one object")
		}
	}
	actor := types.Actor{Source: core.ActorApplication, Id: "link:" + g.Id, Name: "link"}
	ctx := core.WithActor(context.WithoutCancel(c.Context()), actor)

	var out map[string]any
	err := app.RunInTransaction(func(tx core.App) error {
		col, err := tx.FindCachedCollectionByNameOrId(g.GetString("collection"))
		if err != nil {
			return errNoLink
		}
		r, err := tx.FindRecordById(col, g.GetString("record"))
		if err != nil {
			return errNoLink
		}
		auth, err := authOf(tx, org, by, now)
		if err != nil {
			return errNoLink
		}
		// The maker's rules, asked now, of the maker as they are now.
		info := &core.RequestInfo{Method: http.MethodGet, Context: core.RequestInfoContextDefault, Auth: auth,
			Body: map[string]any{}, Query: map[string]string{}, Headers: map[string]string{}}
		for _, ask := range []struct {
			method string
			rule   *string
		}{{http.MethodGet, col.ViewRule}, {http.MethodPatch, col.UpdateRule}} {
			info.Method = ask.method
			if ok, err := tx.CanAccessRecord(r, info, ask.rule); err != nil || !ok {
				// A body-conditional update rule is asked of the holder's own body
				// below; asked of nothing it must still hold.
				return errNoLink
			}
		}
		if write {
			allowed := g.GetStringSlice("write")
			for name, v := range patch {
				f := col.Fields.GetByName(name)
				if f == nil || !slices.Contains(allowed, f.GetId()) || !written(f) {
					return zip.ErrBadRequest(fmt.Sprintf("%q is not a field this link writes", name))
				}
				if !typed(f, v) {
					return zip.ErrBadRequest(fmt.Sprintf("%q takes a %s", name, f.Type()))
				}
			}
			info.Method, info.Body = http.MethodPatch, patch
			if ok, err := tx.CanAccessRecord(r, info, col.UpdateRule); err != nil || !ok {
				return errNoLink
			}
			// Spend one write. The condition is the count's own, so two requests
			// cannot both take the last one.
			res, err := tx.DB().NewQuery("UPDATE {{" + linkCollection + "}} SET [[writes]] = [[writes]] + 1 WHERE [[id]] = {:id} AND [[revoked]] = {:no} AND ([[maxWrites]] = 0 OR [[writes]] < [[maxWrites]])").
				Bind(dbx.Params{"id": g.Id, "no": false}).Execute()
			if err != nil {
				return fmt.Errorf("base: link: %w", err)
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return errLinkUsed
			}
			for name, v := range patch {
				r.Set(name, v)
			}
			if err := tx.SaveWithContext(ctx, r); err != nil {
				return zip.ErrBadRequest("the record does not take that: " + err.Error())
			}
		}
		// Only the fields granted, under the names they have now.
		out = map[string]any{}
		for _, id := range g.GetStringSlice("read") {
			if f := col.Fields.GetById(id); f != nil && shown(f) {
				out[f.GetName()] = r.Get(f.GetName())
			}
		}
		return nil
	})
	return out, err
}

// authOf is the maker as the rules read them today.
func authOf(app core.App, org string, by maker, now client.MemberStanding) (*core.Record, error) {
	users, err := app.FindCachedCollectionByNameOrId(by.Name)
	if err != nil {
		return nil, err
	}
	auth := core.NewRecord(users)
	auth.Id = by.ID
	auth.SetEmail(now.Email)
	for name, v := range map[string]any{core.FieldNameAuthRole: now.Role, "org_id": org, "name": now.Name,
		core.FieldNameAuthAdmin: now.Role == "owner" || now.Role == "admin"} {
		if users.Fields.GetByName(name) != nil {
			auth.Set(name, v)
		}
	}
	return auth, nil
}

// typed reports whether v is what f holds, so nothing is quietly cast.
func typed(f core.Field, v any) bool {
	switch f.Type() {
	case core.FieldTypeNumber:
		_, ok := v.(float64)
		return ok
	case core.FieldTypeBool:
		_, ok := v.(bool)
		return ok
	case core.FieldTypeJSON:
		return true
	case core.FieldTypeSelect:
		if list, ok := v.([]any); ok {
			for _, x := range list {
				if _, ok := x.(string); !ok {
					return false
				}
			}
			return true
		}
	}
	_, ok := v.(string)
	return ok
}
