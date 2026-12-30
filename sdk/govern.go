package cloud

// govern.go keeps the host's operation rule where the apps it cannot compose can
// find it. A lazy or recovered app is an app of its own: zip hands a rule down to
// what an app composes, and these are served beside it, so without this their
// operations ran under no rule at all.

import (
	"context"
	"sync"

	"zap-proto.io/zip"
)

type governance struct {
	rule    zip.Authorizer
	outcome func(context.Context, zip.Op, error)
}

var (
	governMu    sync.Mutex
	governances = map[*zip.App]governance{}
)

// Govern is [zip.App.Authorize] over app, its peer, and every app served beside
// it.
func Govern(app *zip.App, rule zip.Authorizer) {
	app.Authorize(rule)
	app.Peer().Authorize(rule)
	remember(app, func(g *governance) { g.rule = rule })
}

// OnOutcome is [zip.App.OnResult] over app and every app served beside it.
func OnOutcome(app *zip.App, fn func(context.Context, zip.Op, error)) {
	app.OnResult(fn)
	remember(app, func(g *governance) { g.outcome = fn })
}

func remember(app *zip.App, set func(*governance)) {
	governMu.Lock()
	g, known := governances[app]
	set(&g)
	governances[app] = g
	governMu.Unlock()
	if !known {
		app.OnShutdown(func(context.Context) error {
			governMu.Lock()
			delete(governances, app)
			governMu.Unlock()
			return nil
		})
	}
}

// govern puts root's rule and outcome hook on def, which serves beside it. Call it
// before def serves anything.
func govern(root, def *zip.App) {
	governMu.Lock()
	g := governances[root]
	governMu.Unlock()
	if g.rule != nil {
		def.Authorize(g.rule)
		def.Peer().Authorize(g.rule)
	}
	if g.outcome != nil {
		def.OnResult(g.outcome)
		def.Peer().OnResult(g.outcome)
	}
}
