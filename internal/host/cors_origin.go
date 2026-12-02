package host

// CORS origin predicate — delegates to sdk/edge so the light host router
// (cmd/cloud/host) and per-subsystem EdgeCORS share one canonical policy with
// zero drift.

import (
	"context"
	"sync/atomic"

	sdkedge "github.com/hanzoai/cloud/sdk/edge"
)

type corsOrigins struct {
	declared atomic.Pointer[originMatcher]
}

func (o *corsOrigins) setDeclared(m *originMatcher) { o.declared.Store(m) }

type corsClass = sdkedge.CORSClass

const (
	corsRefused      = sdkedge.CORSRefused
	corsAnonymous    = sdkedge.CORSAnonymous
	corsCredentialed = sdkedge.CORSCredentialed
)

func (o *corsOrigins) allowed(ctx context.Context, origin string) bool {
	return o.admit(ctx, origin) != corsRefused
}

func (o *corsOrigins) admit(_ context.Context, origin string) corsClass {
	var raw *sdkedge.OriginMatcher
	if d := o.declared.Load(); d != nil {
		raw = d.m
	}
	return sdkedge.AdmitOrigin(raw, origin)
}

func webOrigin(origin string) bool            { return sdkedge.WebOrigin(origin) }
func secureHost(origin string) (string, bool) { return sdkedge.SecureHost(origin) }
func devLoopbackAllowed() bool                { return sdkedge.DevLoopbackAllowed() }
func loopbackOrigin(origin string) bool       { return sdkedge.LoopbackOrigin(origin) }
func devOrigin(origin string) bool            { return sdkedge.DevOrigin(origin) }
func devLocalDomainOrigin(origin string) bool { return sdkedge.DevLocalDomainOrigin(origin) }

type originMatcher struct {
	m *sdkedge.OriginMatcher
}

func newOriginMatcher(origins []string) *originMatcher {
	m := sdkedge.NewOriginMatcher(origins)
	if m == nil {
		return nil
	}
	return &originMatcher{m: m}
}

func (m *originMatcher) allowed(origin string) bool {
	if m == nil {
		return false
	}
	return m.m.Allowed(origin)
}

type signIn struct {
	s sdkedge.SignInHosts
}

func newSignIn(hosts []string) signIn   { return signIn{s: sdkedge.NewSignInHosts(hosts)} }
func (s signIn) has(origin string) bool { return s.s.Has(origin) }
func sessionRoute(p string) bool        { return sdkedge.SessionRoute(p) }
func cookieRoute(p string) bool         { return sdkedge.CookieRoute(p) }

func addresses(p string, routes []string) bool { return sdkedge.MatchRoutes(p, routes) }
