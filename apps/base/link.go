// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

// link.go — A LINK GRANT: one record, opened by a person with no account.
//
// A member who may read and update a record mints a grant for that record alone:
// the fields its holder reads, the fields its holder writes, an expiry and,
// optionally, how many writes it takes. The answer carries a token once; the
// org's Base keeps its SHA-384.
//
//	POST   /v1/base/link                 create (member of the org)
//	GET    /v1/base/link                 list (owner or admin)
//	GET    /v1/base/link/{grant}         show (owner or admin)
//	DELETE /v1/base/link/{grant}         revoke (owner or admin)
//	GET    /v1/base/link/{org}/{grant}   read the record (X-Link-Token)
//	PATCH  /v1/base/link/{org}/{grant}   write the record (X-Link-Token)
//
// No collection rule is opened to anonymous callers. The holder reaches the two
// routes above and nothing else: no list, query, expansion or file download. A
// link never does more than its maker: the maker's view and update rules are
// asked again on every use, with the holder's own body.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"hanzo.ai/dbx"
	"zap-proto.io/zip"

	"hanzo.ai/base/apis"
	"hanzo.ai/base/core"
	"hanzo.ai/base/tools/types"
	"hanzo.ai/cloud/client"
	iampeer "hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/geo"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
)

const (
	// linkHeader carries the token. It is never read from the address.
	linkHeader = "X-Link-Token"
	// linkCollection holds an org's grants. It is a system collection with no
	// rules, so the records API answers nobody for it.
	linkCollection = "_links"
	maxLinkLife    = 90 * 24 * time.Hour
	maxLinkBody    = 16 << 10
	maxLinkFields  = 64
	// linkRate is per minute, per address and per grant: a person opening a
	// page, not a crawler.
	linkRate = 30
)

// A link's holder has no credential but the link: these two are declared by
// method, as a public form is.
func init() {
	for method, doc := range map[string][2]string{
		http.MethodGet: {"Read one record by a link",
			"Answers the fields the link names, of the one record it names, to whoever sends its token in " + linkHeader +
				". An unknown, revoked or expired link and a wrong token all answer the same 404."},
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
	linkAddresses = cloud.NewWindow("base-link-address", linkRate, time.Minute)
	linkGrants    = cloud.NewWindow("base-link-grant", linkRate, time.Minute)
)

// errLinkUsed is a grant whose writes are spent.
var errLinkUsed = errors.New("base: this link has been used")

// errNoLink is every refusal a holder may not tell apart.
var errNoLink = errors.New("base: no such link")

// writableTypes are the field types a holder may write. A relation or a file
// would reach past the one record; the rest the server owns.
const passwordType = "password"

var writableTypes = []string{core.FieldTypeText, core.FieldTypeEmail, core.FieldTypeURL, core.FieldTypeEditor,
	core.FieldTypeSelect, core.FieldTypeDate, core.FieldTypeNumber, core.FieldTypeBool, core.FieldTypeJSON}

// maker is who made a grant, as the rules saw them.
type maker struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Role  string `json:"role"`
	Org   string `json:"org"`
	Admin bool   `json:"admin"`
	Name  string `json:"collection"` // the auth collection they were read into
}

// grantView is a grant as its org's staff see it. The token is not in it, and
// cannot be: only its hash is kept.
type grantView struct {
	ID         string   `json:"id"`
	Collection string   `json:"collection"`
	Record     string   `json:"record"`
	Read       []string `json:"read"`
	Write      []string `json:"write"`
	Expires    string   `json:"expires"`
	MaxWrites  int      `json:"maxWrites"`
	Writes     int      `json:"writes"`
	Revoked    bool     `json:"revoked"`
	By         string   `json:"by"`
	Created    string   `json:"created"`
}

func viewOf(g *core.Record) grantView {
	var by maker
	_ = g.UnmarshalJSONField("maker", &by)
	return grantView{ID: g.Id, Collection: g.GetString("collection"), Record: g.GetString("record"),
		Read: g.GetStringSlice("read"), Write: g.GetStringSlice("write"), Expires: g.GetDateTime("expires").String(),
		MaxWrites: g.GetInt("maxWrites"), Writes: g.GetInt("writes"), Revoked: g.GetBool("revoked"),
		By: by.Email, Created: g.GetDateTime("created").String()}
}

// ── the org's side, inside the org's Base ───────────────────────────────────

// bindLinks serves the signed-in routes on an org's Base, so who the caller is
// and what the rules allow are Base's own answer.
func bindLinks(e *core.ServeEvent) {
	at := apis.Prefix() + "/link"
	e.Router.POST(at, createLink).Bind(apis.RequireAuth())
	e.Router.GET(at, staff(listLinks))
	e.Router.GET(at+"/{grant}", staff(showLink))
	e.Router.DELETE(at+"/{grant}", staff(revokeLink))
}

// staff admits the org's owners and admins.
func staff(next func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth == nil {
			return e.UnauthorizedError("Sign in.", nil)
		}
		if admin, _ := e.Get(apis.RequestEventKeyOrgAdmin).(bool); !admin && !e.HasSuperuserAuth() {
			return e.ForbiddenError("An organization's links are its admins' to see.", nil)
		}
		return next(e)
	}
}

type linkRequest struct {
	Collection string   `json:"collection"`
	Record     string   `json:"record"`
	Read       []string `json:"read"`
	Write      []string `json:"write"`
	Expires    string   `json:"expires"`
	MaxWrites  int      `json:"maxWrites"`
}

func createLink(e *core.RequestEvent) error {
	// Read before the body is: what the rules see of this request.
	info, err := e.RequestInfo()
	if err != nil {
		return e.BadRequestError("The request could not be read.", nil)
	}
	var in linkRequest
	dec := json.NewDecoder(io.LimitReader(e.Request.Body, maxLinkBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return e.BadRequestError("A link is {collection, record, read, write, expires, maxWrites}.", nil)
	}
	expires, err := time.Parse(time.RFC3339, in.Expires)
	if err != nil || !expires.After(time.Now()) || time.Until(expires) > maxLinkLife {
		return e.BadRequestError(fmt.Sprintf("expires is required: an RFC 3339 time within %d days.", int(maxLinkLife.Hours()/24)), nil)
	}
	if in.MaxWrites < 0 || len(in.Read) == 0 || len(in.Read) > maxLinkFields || len(in.Write) > maxLinkFields {
		return e.BadRequestError("A link names the fields it reads, at most 64 of each.", nil)
	}
	c, err := e.App.FindCachedCollectionByNameOrId(in.Collection)
	if err != nil || c.System || strings.HasPrefix(c.Name, "_") || !c.IsBase() {
		return e.NotFoundError("No such record.", nil)
	}
	for _, name := range in.Read {
		if f := c.Fields.GetByName(name); f == nil || f.GetHidden() || f.Type() == passwordType {
			return e.BadRequestError(fmt.Sprintf("%q is not a field a link reads.", name), nil)
		}
	}
	for _, name := range in.Write {
		f := c.Fields.GetByName(name)
		if f == nil || f.GetHidden() || f.GetSystem() || name == "id" || name == "org_id" || !slices.Contains(writableTypes, f.Type()) {
			return e.BadRequestError(fmt.Sprintf("%q is not a field a link writes.", name), nil)
		}
	}

	r, err := e.App.FindRecordById(c, in.Record)
	if err != nil {
		return e.NotFoundError("No such record.", nil)
	}
	// Read AND update, whatever the link asks for: a link is made by somebody who
	// answers for the record.
	ask := info.Clone()
	ask.Body = map[string]any{}
	for method, rule := range map[string]*string{http.MethodGet: c.ViewRule, http.MethodPatch: c.UpdateRule} {
		ask.Method = method
		if ok, err := e.App.CanAccessRecord(r, ask, rule); err != nil || !ok {
			return e.NotFoundError("No such record.", nil)
		}
	}

	grants, err := linksOf(e.App)
	if err != nil {
		return e.InternalServerError("Links are unavailable.", err)
	}
	token, hash := mint.Secret()
	g := core.NewRecord(grants)
	g.Set("hash", hash)
	g.Set("collection", c.Name)
	g.Set("record", r.Id)
	g.Set("read", in.Read)
	g.Set("write", in.Write)
	g.Set("expires", expires.UTC())
	g.Set("maxWrites", in.MaxWrites)
	org, _ := e.Get(apis.RequestEventKeyOrg).(string)
	admin, _ := e.Get(apis.RequestEventKeyOrgAdmin).(bool)
	g.Set("maker", maker{ID: e.Auth.Id, Email: e.Auth.Email(), Role: e.Auth.GetString(core.FieldNameAuthRole),
		Org: org, Admin: admin, Name: e.Auth.Collection().Name})
	if err := e.App.Save(g); err != nil {
		return e.InternalServerError("The link was not made.", err)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(http.StatusOK, map[string]string{"id": g.Id, "token": token, "expires": g.GetDateTime("expires").String()})
}

// linksOf is the org's grant collection, made the first time a link is.
func linksOf(app core.App) (*core.Collection, error) {
	if c, err := app.FindCollectionByNameOrId(linkCollection); err == nil {
		return c, nil
	}
	c := core.NewBaseCollection(linkCollection)
	c.System = true
	c.Fields.Add(
		&core.TextField{Name: "hash", Required: true, Hidden: true},
		&core.TextField{Name: "collection", Required: true},
		&core.TextField{Name: "record", Required: true},
		&core.JSONField{Name: "read"},
		&core.JSONField{Name: "write"},
		&core.DateField{Name: "expires", Required: true},
		&core.NumberField{Name: "maxWrites", OnlyInt: true},
		&core.NumberField{Name: "writes", OnlyInt: true},
		&core.BoolField{Name: "revoked"},
		&core.JSONField{Name: "maker"},
		&core.AutodateField{Name: "created", OnCreate: true},
	)
	if err := app.Save(c); err != nil {
		return nil, fmt.Errorf("base: links: %w", err)
	}
	return c, nil
}

func listLinks(e *core.RequestEvent) error {
	out := []grantView{}
	if _, err := e.App.FindCollectionByNameOrId(linkCollection); errors.Is(err, sql.ErrNoRows) {
		return e.JSON(http.StatusOK, out) // no link was ever made
	}
	grants, err := e.App.FindAllRecords(linkCollection)
	if err != nil {
		return e.InternalServerError("Links are unavailable.", err)
	}
	for _, g := range grants {
		out = append(out, viewOf(g))
	}
	return e.JSON(http.StatusOK, out)
}

func showLink(e *core.RequestEvent) error {
	g, err := e.App.FindRecordById(linkCollection, e.Request.PathValue("grant"))
	if err != nil {
		return e.NotFoundError("No such link.", nil)
	}
	return e.JSON(http.StatusOK, viewOf(g))
}

func revokeLink(e *core.RequestEvent) error {
	g, err := e.App.FindRecordById(linkCollection, e.Request.PathValue("grant"))
	if err != nil {
		return e.NotFoundError("No such link.", nil)
	}
	g.Set("revoked", true)
	if err := e.App.Save(g); err != nil {
		return e.InternalServerError("The link was not revoked.", err)
	}
	return e.JSON(http.StatusOK, viewOf(g))
}

// ── the holder's side, signed out ───────────────────────────────────────────

// exists reports whether org has a Base already, so a signed-out caller never
// makes one by naming an org.
func (p *pool) exists(org string) bool {
	if _, err := os.Stat(filepath.Join(p.dir, tenantSegment(org), "data.db")); err == nil {
		return true
	}
	if locus.DSN() == "" {
		return false
	}
	ns, err := namespaceOf(org)
	if err != nil {
		return false
	}
	ok, err := locus.Exists(ns, dataSub)
	return err == nil && ok
}

// linkOrigins are the origins of the org's registered applications, as IAM holds
// them. Unanswered is none.
func linkOrigins(ctx context.Context, org string) []string {
	out, err := iampeer.IAMAppOrigins(cloud.For(context.WithoutCancel(ctx), org), &client.AppOriginsIn{})
	if err != nil || out == nil {
		return nil
	}
	return out.Origins
}

// cors answers a page on one of the org's applications, and no other.
func (s *subsystem) cors(c *zip.Ctx, org string) {
	origin := c.Header("Origin")
	if origin == "" {
		return
	}
	c.Fiber().Vary("Origin")
	if !slices.Contains(s.origins(c.Context(), org), origin) {
		return
	}
	c.SetHeader("Access-Control-Allow-Origin", origin)
	c.SetHeader("Access-Control-Allow-Methods", "GET, PATCH")
	c.SetHeader("Access-Control-Allow-Headers", linkHeader+", Content-Type")
	c.SetHeader("Access-Control-Max-Age", "600")
}

func noLink() error { return zip.ErrNotFound(errNoLink.Error()) }

// useLink serves the holder of a link.
func useLink(c *zip.Ctx) error {
	s := mounted
	if s == nil || s.pool == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "base: hosted Bases are not embedded in this deployment")
	}
	return s.serveLink(c)
}

func (s *subsystem) serveLink(c *zip.Ctx) error {
	c.SetHeader("Cache-Control", "no-store")
	address := geo.IP(c)
	if !linkAddresses.Take(address) {
		c.SetHeader("Retry-After", "60")
		return zip.Errorf(http.StatusTooManyRequests, "too many requests; retry later")
	}
	org, id := c.Param("org"), c.Param("grant")
	if org == "" || principal.OrgHasUnsafeRune(org) || !s.pool.exists(org) {
		return noLink()
	}
	s.cors(c, org)
	if c.Method() == http.MethodOptions {
		return c.NoContent(http.StatusNoContent)
	}
	if !linkGrants.Take(org + "/" + id) {
		c.SetHeader("Retry-After", "60")
		return zip.Errorf(http.StatusTooManyRequests, "too many requests; retry later")
	}
	app, release, err := s.pool.pin(org)
	if err != nil {
		c.SetHeader("Retry-After", "5")
		return zip.Errorf(http.StatusServiceUnavailable, "try again")
	}
	defer release()

	// The same work whether or not the grant exists: look it up, hash what was
	// presented, compare in constant time.
	g, _ := app.FindRecordById(linkCollection, id)
	stored := mint.Hash("")
	if g != nil {
		stored = g.GetString("hash")
	}
	token := c.Header(linkHeader)
	valid := mint.Matches(token, stored) && g != nil && !g.GetBool("revoked") && g.GetDateTime("expires").Time().After(time.Now())

	write := c.Method() == http.MethodPatch
	action, result := "base.link.read", "success"
	if write {
		action, result = "base.link.write", "begun"
	}
	if !valid {
		result = "denied"
	}
	// Recorded before it is done: a use the trail cannot hold is not made.
	if err := s.record(c, org, id, action, result); err != nil {
		return err
	}
	if !valid {
		return noLink()
	}
	out, err := s.apply(c, app, g, write)
	if write {
		outcome := "success"
		if err != nil {
			outcome = "failure"
		}
		if rerr := s.record(c, org, id, action, outcome); rerr != nil && err == nil {
			c.Log().Error("base: a link's write stands; its outcome was not recorded", "org", org, "grant", id, "err", rerr)
		}
	}
	switch {
	case errors.Is(err, errNoLink):
		return noLink()
	case errors.Is(err, errLinkUsed):
		return zip.Errorf(http.StatusConflict, "%s", errLinkUsed.Error())
	case err != nil:
		return err
	}
	return c.JSON(http.StatusOK, out)
}

// record puts one use on the audit trail. It names the grant, the action and the
// caller's address, and never the token.
func (s *subsystem) record(c *zip.Ctx, org, grant, action, result string) error {
	if s.audit == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "links need the audit trail, which this deployment does not hold")
	}
	_, err := s.audit.Append(c.Context(), audit.Record{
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
func (s *subsystem) apply(c *zip.Ctx, app core.App, g *core.Record, write bool) (map[string]any, error) {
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

	var by maker
	if err := g.UnmarshalJSONField("maker", &by); err != nil {
		return nil, errNoLink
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
		auth, err := authOf(tx, by)
		if err != nil {
			return errNoLink
		}
		// The maker's rules, asked now: a link never outreaches the person who made it.
		info := &core.RequestInfo{Method: http.MethodGet, Context: core.RequestInfoContextDefault, Auth: auth,
			Body: map[string]any{}, Query: map[string]string{}, Headers: map[string]string{}}
		if ok, err := tx.CanAccessRecord(r, info, col.ViewRule); err != nil || !ok {
			return errNoLink
		}
		if write {
			allowed := g.GetStringSlice("write")
			for name, v := range patch {
				f := col.Fields.GetByName(name)
				if !slices.Contains(allowed, name) || f == nil || f.GetHidden() || !slices.Contains(writableTypes, f.Type()) {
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
		// Only what the grant names. A field added later is not named.
		out = map[string]any{}
		for _, name := range g.GetStringSlice("read") {
			if f := col.Fields.GetByName(name); f != nil && !f.GetHidden() {
				out[name] = r.Get(name)
			}
		}
		return nil
	})
	return out, err
}

// authOf is the maker as the rules read them.
func authOf(app core.App, by maker) (*core.Record, error) {
	users, err := app.FindCachedCollectionByNameOrId(by.Name)
	if err != nil {
		return nil, err
	}
	auth := core.NewRecord(users)
	auth.Id = by.ID
	auth.SetEmail(by.Email)
	for name, v := range map[string]any{core.FieldNameAuthRole: by.Role, "org_id": by.Org, core.FieldNameAuthAdmin: by.Admin} {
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
