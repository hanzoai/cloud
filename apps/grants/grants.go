// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package grants

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const (
	routePrefix = "/v1/grants"
	// maxTTLSeconds caps minted grant lifetimes at 30 days.
	maxTTLSeconds = 30 * 24 * 3600
	maxLabelLen   = 128
	maxSubjectLen = 128
)

// service owns the durable store and injectable clock for /v1/grants.
type service struct {
	storeMu sync.Mutex
	store   *Store
	dataDir string
	log     luxlog.Logger
	now     func() time.Time
}

func (s *service) clock() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *service) getStore() (*Store, error) {
	s.storeMu.Lock()
	defer s.storeMu.Unlock()
	if s.store != nil {
		return s.store, nil
	}
	if s.dataDir == "" {
		return nil, errors.New("grants: store not configured")
	}
	st, err := openStore(s.dataDir)
	if err != nil {
		return nil, err
	}
	s.store = st
	return st, nil
}

func (s *service) close() error {
	s.storeMu.Lock()
	defer s.storeMu.Unlock()
	if s.store == nil {
		return nil
	}
	err := s.store.Close()
	s.store = nil
	return err
}

var mounted *service

// Use mounts the direct scoped-grant mint, management, and enforcement API
// under /v1/grants.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("grants: nil app")
	}
	log := luxlog.Default().New("subsystem", "grants")
	dataDir := cloud.DataDir()
	if dataDir == "" {
		return fmt.Errorf("grants.Use: empty DataDir")
	}
	s := &service{dataDir: dataDir, log: log, now: time.Now}
	mounted = s
	routes(app, s)
	log.Info("scoped grants surface mounted", "prefix", routePrefix, "brand", cloud.Brand())
	return nil
}

// Shutdown closes the durable grants store on graceful process exit.
func Shutdown(_ context.Context) error {
	if mounted == nil {
		return nil
	}
	err := mounted.close()
	mounted = nil
	return err
}

type ops struct{ s *service }

func routes(app cloud.Router, s *service) {
	o := ops{s: s}
	g := app.Group(routePrefix)
	g.Post("", o.mint, zip.WithStatus(http.StatusCreated))
	g.Get("", o.list)
	g.Post("/authorize", o.authorize)
	g.Get("/:id", o.get)
	g.Post("/:id/revoke", o.revoke)
	g.Delete("/:id", o.revoke)
	g.Post("/:id/meter", o.meterByID)
	g.Get("/:id/usage", o.listUsage)
}

// requireOrgAdmin enforces that the request carries a validated caller who is
// either an admin of their own org (principal.IsOrgAdmin) or a platform
// SuperAdmin (principal.Super). Machine/app tokens and non-admin org members
// are refused with 403; unauthenticated callers are refused with 401.
func requireOrgAdmin(ctx context.Context) (org, actor string, err error) {
	c, ok := cloud.Request(ctx)
	if !ok || !principal.Validated(c) {
		return "", "", zip.Errorf(http.StatusUnauthorized, "authentication required")
	}
	if principal.IsApp(c) {
		return "", "", zip.Errorf(http.StatusForbidden, "org admin human credential required")
	}
	if !principal.Super(c) && !principal.IsOrgAdmin(c) {
		return "", "", zip.Errorf(http.StatusForbidden, "org admin role required to manage scoped grants")
	}
	org, hasOrg := principal.Org(c)
	if !hasOrg || org == "" {
		return "", "", zip.Errorf(http.StatusBadRequest, "org context required")
	}
	return org, strings.TrimSpace(c.User()), nil
}

type mintRequest struct {
	Scopes     []string `json:"scopes"`
	BudgetCap  int64    `json:"budget_cap"`
	BudgetUnit string   `json:"budget_unit,omitempty"`
	ExpiresAt  string   `json:"expires_at,omitempty"`
	TTLSeconds int64    `json:"ttl_seconds,omitempty"`
	Label      string   `json:"label,omitempty"`
	Subject    string   `json:"subject,omitempty"`
}

type mintResponse struct {
	Grant Grant  `json:"grant"`
	Token string `json:"token"`
}

// Mint creates a new org-scoped bearer grant with explicit scopes, budget cap, and expiry.
func (o ops) mint(ctx context.Context, req *mintRequest) (*mintResponse, error) {
	org, actor, err := requireOrgAdmin(ctx)
	if err != nil {
		return nil, err
	}
	scopes, err := ValidateScopes(req.Scopes)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadRequest, "%v", err)
	}
	if req.BudgetCap <= 0 {
		return nil, zip.Errorf(http.StatusBadRequest, "budget_cap must be greater than zero")
	}
	label := strings.TrimSpace(req.Label)
	if len(label) > maxLabelLen {
		return nil, zip.Errorf(http.StatusBadRequest, "label exceeds %d characters", maxLabelLen)
	}
	subject := strings.TrimSpace(req.Subject)
	if len(subject) > maxSubjectLen {
		return nil, zip.Errorf(http.StatusBadRequest, "subject exceeds %d characters", maxSubjectLen)
	}
	unit := strings.TrimSpace(req.BudgetUnit)
	if unit == "" {
		unit = "units"
	}

	now := o.s.clock()
	var exp time.Time
	switch {
	case strings.TrimSpace(req.ExpiresAt) != "":
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(req.ExpiresAt))
		if err != nil {
			return nil, zip.Errorf(http.StatusBadRequest, "expires_at must be RFC3339: %v", err)
		}
		exp = parsed.UTC()
	case req.TTLSeconds > 0:
		if req.TTLSeconds > maxTTLSeconds {
			return nil, zip.Errorf(http.StatusBadRequest, "ttl_seconds exceeds maximum of %d", maxTTLSeconds)
		}
		exp = now.Add(time.Duration(req.TTLSeconds) * time.Second)
	default:
		return nil, zip.Errorf(http.StatusBadRequest, "expires_at or ttl_seconds is required")
	}
	if !exp.After(now) {
		return nil, zip.Errorf(http.StatusBadRequest, "expiry must be in the future")
	}
	if exp.Sub(now) > time.Duration(maxTTLSeconds)*time.Second {
		return nil, zip.Errorf(http.StatusBadRequest, "expiry exceeds maximum lifetime of %d seconds", maxTTLSeconds)
	}

	st, err := o.s.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "grants store unavailable")
	}
	grant, rawToken, err := st.Mint(ctx, MintParams{
		Org:        org,
		CreatedBy:  actor,
		Label:      label,
		Subject:    subject,
		Scopes:     scopes,
		BudgetCap:  req.BudgetCap,
		BudgetUnit: unit,
		Now:        now,
		ExpiresAt:  exp,
	})
	if err != nil {
		o.s.log.Error("mint scoped grant failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to mint grant")
	}
	return &mintResponse{Grant: grant, Token: rawToken}, nil
}

type listRequest struct {
	Status string `query:"status"`
	Scope  string `query:"scope"`
}

type listResponse struct {
	Data  []Grant `json:"data"`
	Count int     `json:"count"`
}

// List returns the caller org's scoped grants newest-first, optionally filtered by status or scope.
func (o ops) list(ctx context.Context, req *listRequest) (*listResponse, error) {
	org, _, err := requireOrgAdmin(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.s.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "grants store unavailable")
	}
	grants, err := st.List(ctx, org, strings.TrimSpace(req.Status), strings.TrimSpace(req.Scope), o.s.clock())
	if err != nil {
		o.s.log.Error("list scoped grants failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to list grants")
	}
	return &listResponse{Data: grants, Count: len(grants)}, nil
}

type idRequest struct {
	ID string `json:"-" url:"id"`
}

// Get returns a single scoped grant belonging to the caller org.
func (o ops) get(ctx context.Context, req *idRequest) (*Grant, error) {
	org, _, err := requireOrgAdmin(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.s.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "grants store unavailable")
	}
	g, err := st.Get(ctx, org, req.ID, o.s.clock())
	if errors.Is(err, ErrNotFound) {
		return nil, zip.Errorf(http.StatusNotFound, "grant not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to load grant")
	}
	return &g, nil
}

// Revoke marks an org's scoped grant revoked, immediately denying further use.
func (o ops) revoke(ctx context.Context, req *idRequest) (*Grant, error) {
	org, actor, err := requireOrgAdmin(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.s.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "grants store unavailable")
	}
	g, err := st.Revoke(ctx, org, req.ID, actor, o.s.clock())
	if errors.Is(err, ErrNotFound) {
		return nil, zip.Errorf(http.StatusNotFound, "grant not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to revoke grant")
	}
	return &g, nil
}

type authorizeRequest struct {
	Token  string `json:"token,omitempty"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Cost   int64  `json:"cost,omitempty"`
}

type meterByIDRequest struct {
	ID     string `json:"-" url:"id"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Cost   int64  `json:"cost,omitempty"`
}

type authorizeResponse struct {
	Allowed bool  `json:"allowed"`
	Grant   Grant `json:"grant"`
}

func extractGrantToken(c *zip.Ctx, bodyToken string) string {
	if c != nil {
		if t := strings.TrimSpace(c.Header("X-Grant-Token")); t != "" {
			return t
		}
		auth := strings.TrimSpace(c.Header("Authorization"))
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			tok := strings.TrimSpace(auth[7:])
			if strings.HasPrefix(tok, "hsg_") {
				return tok
			}
		}
	}
	return strings.TrimSpace(bodyToken)
}

func mapAuthzError(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return zip.Errorf(http.StatusUnauthorized, "invalid grant token")
	case errors.Is(err, ErrRevoked):
		return zip.Errorf(http.StatusForbidden, "grant has been revoked")
	case errors.Is(err, ErrExpired):
		return zip.Errorf(http.StatusUnauthorized, "grant has expired")
	case errors.Is(err, ErrScopeDenied):
		return zip.Errorf(http.StatusForbidden, "grant scope does not permit this operation")
	case errors.Is(err, ErrBudgetExhausted):
		return zip.Errorf(http.StatusPaymentRequired, "grant budget exhausted")
	default:
		return zip.Errorf(http.StatusInternalServerError, "grant authorization failed")
	}
}

// Authorize validates a presented scoped grant token against scope, expiry, revocation, and budget cap, atomically metering cost.
func (o ops) authorize(ctx context.Context, req *authorizeRequest) (*authorizeResponse, error) {
	c, _ := cloud.Request(ctx)
	tok := extractGrantToken(c, req.Token)
	if tok == "" {
		return nil, zip.Errorf(http.StatusUnauthorized, "grant token required")
	}
	if strings.TrimSpace(req.Method) == "" || strings.TrimSpace(req.Path) == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "method and path are required")
	}
	if req.Cost < 0 {
		return nil, zip.Errorf(http.StatusBadRequest, "cost must be non-negative")
	}
	st, err := o.s.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "grants store unavailable")
	}
	g, err := st.AuthorizeAndMeter(ctx, tok, "", "", req.Method, req.Path, req.Cost, o.s.clock())
	if err != nil {
		return nil, mapAuthzError(err)
	}
	return &authorizeResponse{Allowed: true, Grant: g}, nil
}

// MeterByID allows an org admin to atomically meter usage against a specific grant ID.
func (o ops) meterByID(ctx context.Context, req *meterByIDRequest) (*authorizeResponse, error) {
	org, _, err := requireOrgAdmin(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Method) == "" || strings.TrimSpace(req.Path) == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "method and path are required")
	}
	if req.Cost < 0 {
		return nil, zip.Errorf(http.StatusBadRequest, "cost must be non-negative")
	}
	st, err := o.s.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "grants store unavailable")
	}
	g, err := st.AuthorizeAndMeter(ctx, "", org, req.ID, req.Method, req.Path, req.Cost, o.s.clock())
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, zip.Errorf(http.StatusNotFound, "grant not found")
		}
		return nil, mapAuthzError(err)
	}
	return &authorizeResponse{Allowed: true, Grant: g}, nil
}

type listUsageRequest struct {
	ID    string `json:"-" url:"id"`
	Limit int    `query:"limit"`
}

type listUsageResponse struct {
	Data  []UsageRecord `json:"data"`
	Count int           `json:"count"`
}

// ListUsage returns the metered usage ledger for an org's grant.
func (o ops) listUsage(ctx context.Context, req *listUsageRequest) (*listUsageResponse, error) {
	org, _, err := requireOrgAdmin(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.s.getStore()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "grants store unavailable")
	}
	records, err := st.ListUsage(ctx, org, req.ID, req.Limit)
	if errors.Is(err, ErrNotFound) {
		return nil, zip.Errorf(http.StatusNotFound, "grant not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to load usage")
	}
	return &listUsageResponse{Data: records, Count: len(records)}, nil
}

type grantContextKey struct{}

// FromContext returns the authorized Grant attached by EnforceMiddleware.
func FromContext(ctx context.Context) (Grant, bool) {
	g, ok := ctx.Value(grantContextKey{}).(Grant)
	return g, ok
}

// EnforceMiddleware returns a zip.Handler that enforces a presented hsg_*
// bearer token (via Authorization: Bearer or X-Grant-Token) on protected
// routes such as /v1/research/* and /v1/workflow/namespaces/gpu-jobs/*.
// Requests that do not carry a grant token pass through untouched so standard
// IAM authentication continues to operate normally.
func EnforceMiddleware(st *Store, costFn func(*zip.Ctx) int64, nowFn func() time.Time) zip.Handler {
	return func(c *zip.Ctx) error {
		tok := extractGrantToken(c, "")
		if tok == "" {
			return c.Next()
		}
		cost := int64(1)
		if costFn != nil {
			cost = costFn(c)
		}
		now := time.Now().UTC()
		if nowFn != nil {
			now = nowFn().UTC()
		}
		g, err := st.AuthorizeAndMeter(c.Context(), tok, "", "", c.Method(), c.Path(), cost, now)
		if err != nil {
			return mapAuthzError(err)
		}
		c.SetContext(context.WithValue(c.Context(), grantContextKey{}, g))
		return c.Next()
	}
}
