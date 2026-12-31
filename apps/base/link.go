// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

// link.go — A LINK GRANT: one record, opened by a person with no account.
//
// A member who may read and update a record mints a grant for that record alone:
// the fields its holder reads, the fields its holder writes, an expiry and,
// optionally, how many writes it takes. The answer carries a token once; only
// its SHA-384 is kept (sdk/mint).
//
//	POST   /v1/base/link                 create (member of the org)
//	GET    /v1/base/link                 list (owner or admin)
//	GET    /v1/base/link/{grant}         show (owner or admin)
//	DELETE /v1/base/link/{grant}         revoke (owner or admin)
//	GET    /v1/base/link/{org}/{grant}   read the record (X-Link-Token)
//	PATCH  /v1/base/link/{org}/{grant}   write the record (X-Link-Token)
//
// No collection rule is opened to anonymous callers. The holder reaches the two
// routes above and nothing else: no list, query, expansion or file download
// (linkuse.go).
//
// A grant names its collection and fields by their ids, so a rename carries a
// field with it and an old name taken by a new field grants nothing. The token's
// hash, expiry and revocation are kept in an index of their own (linkindex.go),
// so no org's Base is opened for a caller who does not hold a link.
//
// A link never does more than its maker does NOW: each use asks IAM whether the
// maker is still a member, and asks the record's view and update rules again
// with the maker's current role and address and the holder's own body.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"hanzo.ai/base/apis"
	"hanzo.ai/base/core"
	"hanzo.ai/cloud/sdk/mint"
)

const (
	// linkCollection holds an org's grants. It is a system collection with no
	// rules, so the records API answers nobody for it.
	linkCollection = "_links"
	maxLinkLife    = 90 * 24 * time.Hour
	maxLinkFields  = 64
	maxLinkBody    = 16 << 10
	// passwordType is a field no link reads.
	passwordType = "password"
)

// writableTypes are the field types a holder may write. A relation or a file
// would reach past the one record; the rest the server owns.
var writableTypes = []string{core.FieldTypeText, core.FieldTypeEmail, core.FieldTypeURL, core.FieldTypeEditor,
	core.FieldTypeSelect, core.FieldTypeDate, core.FieldTypeNumber, core.FieldTypeBool, core.FieldTypeJSON}

// shown reports whether a link may read f, and written whether it may write it.
func shown(f core.Field) bool { return !f.GetHidden() && f.Type() != passwordType }

func written(f core.Field) bool {
	return !f.GetHidden() && !f.GetSystem() && f.GetName() != "id" && f.GetName() != "org_id" &&
		slices.Contains(writableTypes, f.Type())
}

// maker is who made a grant. What they may do is asked again at every use.
type maker struct {
	Sub   string `json:"sub"`
	ID    string `json:"id"`
	Email string `json:"email"`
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

// viewOf names a grant's collection and fields as they are called now. A field
// since deleted is not among them.
func viewOf(app core.App, g *core.Record) grantView {
	var by maker
	_ = g.UnmarshalJSONField("maker", &by)
	v := grantView{ID: g.Id, Record: g.GetString("record"), Read: []string{}, Write: []string{},
		Expires: g.GetDateTime("expires").String(), MaxWrites: g.GetInt("maxWrites"), Writes: g.GetInt("writes"),
		Revoked: g.GetBool("revoked"), By: by.Email, Created: g.GetDateTime("created").String()}
	if c, err := app.FindCachedCollectionByNameOrId(g.GetString("collection")); err == nil {
		v.Collection, v.Read, v.Write = c.Name, namesOfFields(c, g.GetStringSlice("read")), namesOfFields(c, g.GetStringSlice("write"))
	}
	return v
}

func namesOfFields(c *core.Collection, ids []string) []string {
	out := []string{}
	for _, id := range ids {
		if f := c.Fields.GetById(id); f != nil {
			out = append(out, f.GetName())
		}
	}
	return out
}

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
	if mounted == nil || mounted.links == nil {
		return e.InternalServerError("Links are unavailable.", nil)
	}
	links := mounted.links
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
	read, write := []string{}, []string{}
	for _, name := range in.Read {
		f := c.Fields.GetByName(name)
		if f == nil || !shown(f) {
			return e.BadRequestError(fmt.Sprintf("%q is not a field a link reads.", name), nil)
		}
		read = append(read, f.GetId())
	}
	for _, name := range in.Write {
		f := c.Fields.GetByName(name)
		if f == nil || !written(f) {
			return e.BadRequestError(fmt.Sprintf("%q is not a field a link writes.", name), nil)
		}
		write = append(write, f.GetId())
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
	// And a member IAM still holds, which is what every use asks again.
	org, _ := e.Get(apis.RequestEventKeyOrg).(string)
	sub, _ := e.Get(apis.RequestEventKeySub).(string)
	if st, err := links.standing(e.Request.Context(), org, sub); err != nil || !st.Member {
		return e.ForbiddenError("A link is made by a member of the organization.", nil)
	}

	grants, err := linksOf(e.App)
	if err != nil {
		return e.InternalServerError("Links are unavailable.", err)
	}
	token, hash := mint.Secret()
	g := core.NewRecord(grants)
	g.Set("collection", c.Id)
	g.Set("record", r.Id)
	g.Set("read", read)
	g.Set("write", write)
	g.Set("expires", expires.UTC())
	g.Set("maxWrites", in.MaxWrites)
	g.Set("maker", maker{Sub: sub, ID: e.Auth.Id, Email: e.Auth.Email(), Name: e.Auth.Collection().Name})
	if err := e.App.Save(g); err != nil {
		return e.InternalServerError("The link was not made.", err)
	}
	if err := links.index.put(e.Request.Context(), org, g.Id, hash, expires); err != nil {
		_ = e.App.Delete(g)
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
		out = append(out, viewOf(e.App, g))
	}
	return e.JSON(http.StatusOK, out)
}

func showLink(e *core.RequestEvent) error {
	g, err := e.App.FindRecordById(linkCollection, e.Request.PathValue("grant"))
	if err != nil {
		return e.NotFoundError("No such link.", nil)
	}
	return e.JSON(http.StatusOK, viewOf(e.App, g))
}

func revokeLink(e *core.RequestEvent) error {
	g, err := e.App.FindRecordById(linkCollection, e.Request.PathValue("grant"))
	if err != nil || mounted == nil || mounted.links == nil {
		return e.NotFoundError("No such link.", nil)
	}
	// The index first: it is what a holder is checked against.
	org, _ := e.Get(apis.RequestEventKeyOrg).(string)
	if err := mounted.links.index.revoke(e.Request.Context(), org, g.Id); err != nil {
		return e.InternalServerError("The link was not revoked.", err)
	}
	g.Set("revoked", true)
	if err := e.App.Save(g); err != nil {
		return e.InternalServerError("The link was not revoked.", err)
	}
	return e.JSON(http.StatusOK, viewOf(e.App, g))
}
