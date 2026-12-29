package cloud_test

import (
	"net/http"
	"testing"

	"zap-proto.io/zip"
)

// TestMiddlewareOverAnEmptySubtreeIsRefused pins the RULE the three fixes obey,
// against the framework rather than against our memory of it. Without this, a
// future zip that stopped refusing the shape would let the client rot back in and
// every test above would still be green — the subsystems would compose, and the
// middleware would once again never run.
//
// The shape is the exact one that shipped: a group carrying middleware at a
// prefix, and the route registered at that same path on the APP, so it is the
// group's SIBLING and not its child.
func TestMiddlewareOverAnEmptySubtreeIsRefused(t *testing.T) {
	app := newApp()
	app.Group("/v1/thing", func(c *zip.Ctx) error { return c.Continue() })
	app.Raw(http.MethodGet, "/v1/thing", pong)

	if err := app.Build(); err == nil {
		t.Fatal("Build accepted middleware over an empty subtree — the client this " +
			"file exists to catch would run nowhere and nothing would say so")
	}
}

// TestUseIsTheVerbThatComposesBothWays is the positive control for the fix the
// three subsystems took: Use says "wrap what this app serves" and needs no
// second copy of the subtree, so it is correct on a bare app (root middleware is
// live by construction) and correct through a scope (which gates it to the
// grant). The route keeps its exact path — the reason a group with an empty leaf
// was not the answer, since joining "/v1/thing" with "" yields "/v1/thing/" and
// that is what would ship in OpenAPI and the SDK.
func TestUseIsTheVerbThatComposesBothWays(t *testing.T) {
	app := newApp()
	ran := false
	app.Use(zip.H(func(c *zip.Ctx) error { ran = true; return c.Continue() }))
	app.Raw(http.MethodGet, "/v1/thing", pong)

	if err := app.Build(); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if got := get(t, app, "/v1/thing"); got != 200 {
		t.Fatalf("GET /v1/thing = %d, want 200", got)
	}
	if !ran {
		t.Error("the middleware did not run — composing is not the same as running, " +
			"and this test asserts the second")
	}
	for _, r := range app.Declaration().Routes {
		if r.Pattern == "/v1/thing/" {
			t.Errorf("route pattern drifted to %q — the published path must stay /v1/thing", r.Pattern)
		}
	}
}
