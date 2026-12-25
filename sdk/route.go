package cloud

// route.go — the routes a delegation may name.
//
// A delegated token is confined (confined.go). Beside ai:inference its scope may
// carry route:<METHOD>:<path> entries (iam LLM.md "Delegation"), and then it
// reaches exactly those, where each is also one of the addresses below. A
// scheduled workflow is what asks for them (apps/flow).

import (
	"slices"
	"strings"
)

const (
	routeScope = "route:"
	// maxRoutePath is IAM's bound on one route entry's path.
	maxRoutePath = 128
)

// Route is one address by the method that reaches it. Path is literal.
type Route struct{ Method, Path string }

func (r Route) scope() string { return routeScope + r.Method + ":" + r.Path }

func (r Route) String() string { return r.Method + " " + r.Path }

// schedulable is every address a route entry may name; "*" is one segment. It is
// a list of what is allowed: nothing here holds a key, a provider credential, a
// member, a wallet, or writes a workflow, an automation or a schedule, and none is
// a door (MCP, the call plane, the graph).
var schedulable = []struct{ method, path string }{
	{"POST", "/v1/chat/completions"},
	{"POST", "/v1/decisions"},
	{"POST", "/v1/images/generations"},
	{"POST", "/v1/audio/speech"},
	{"POST", "/v1/videos/generations"},
	{"POST", "/v1/notify/send"},
	{"POST", "/v1/notify/send/sms"},
	{"POST", "/v1/notify/send/email"},
	{"POST", "/v1/tel/calls"},
	{"POST", "/v1/tel/messages"},
	{"POST", "/v1/email"},
	{"GET", "/v1/social/posts"},
	{"POST", "/v1/social/posts"},
	{"POST", "/v1/content/generate"},
	{"POST", "/v1/campaign"},
	{"GET", "/v1/marketing/campaigns"},
	{"POST", "/v1/marketing/campaigns"},
	{"GET", "/v1/inbox/approvals"},
	{"POST", "/v1/inbox/approvals"},
	{"GET", "/v1/inbox/requests"},
	{"POST", "/v1/inbox/requests"},
	{"GET", "/v1/inbox/items"},
	{"POST", "/v1/inbox/items"},
	{"GET", "/v1/base/collections/*/records"},
	{"POST", "/v1/base/collections/*/records"},
	{"GET", "/v1/base/collections/*/records/*"},
	{"GET", "/v1/crm/contacts"},
	{"GET", "/v1/crm/contacts/*"},
	{"GET", "/v1/crm/companies"},
	{"GET", "/v1/crm/companies/*"},
	{"GET", "/v1/crm/deals"},
	{"GET", "/v1/crm/deals/*"},
	{"GET", "/v1/auto/flows"},
	{"GET", "/v1/auto/flows/*"},
	{"GET", "/v1/auto/runs"},
	{"GET", "/v1/auto/runs/*"},
}

// Schedulable reports whether a delegation may name r. A wildcard segment is
// letters, digits, "-", "~", "." and "_", and starts with neither "." nor "_",
// which is where a store keeps its own collections.
func Schedulable(r Route) bool {
	path := RoutePath(r.Path)
	return len(path) <= maxRoutePath && slices.ContainsFunc(schedulable, func(a struct{ method, path string }) bool {
		return a.method == r.Method && segmentsMatch(a.path, path)
	})
}

func segmentsMatch(pattern, path string) bool {
	p, s := strings.Split(pattern, "/"), strings.Split(path, "/")
	return len(p) == len(s) && slices.EqualFunc(p, s, func(want, got string) bool {
		if want != "*" {
			return want == got
		}
		return got != "" && got[0] != '.' && got[0] != '_' && strings.IndexFunc(got, func(c rune) bool {
			return !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("-~._", c))
		}) < 0
	})
}

// routesOf is the routes scope names, and whether it names any entry at all.
func routesOf(scope string) (routes []Route, named bool) {
	for _, f := range strings.Fields(scope) {
		rest, ok := strings.CutPrefix(f, routeScope)
		if !ok {
			continue
		}
		named = true
		if method, path, ok := strings.Cut(rest, ":"); ok {
			routes = append(routes, Route{Method: method, Path: path})
		}
	}
	return routes, named
}

// routeAllowed is the boundary's answer for a token whose scope names routes: the
// address is one of them and one a delegation may name.
func routeAllowed(routes []Route, path, method string) bool {
	at := Route{Method: method, Path: path}
	return Schedulable(at) && slices.ContainsFunc(routes, func(r Route) bool {
		return r.Method == method && RoutePath(r.Path) == path
	})
}
