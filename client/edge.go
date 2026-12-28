// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package client

import (
	"sync"

	"zap-proto.io/zip"
)

type edgeEntry struct {
	app     *zip.App
	ensure  func() error
	resolve func() (*zip.App, error)
}

// embeddedEdges maps an embedded subsystem name to its in-process EDGE *zip.App
// (carrying the full SanitizeIdentity, AuditTrail, RateLimit, and SpendGate
// chain). Kept distinct from zip.Serving(name), which holds the internal plane
// app (cloud.Plane()), so external /v1/mcp and /v1/graphql hops always pass
// through the edge security boundary while internal plane RPCs and plane MCP
// hops still reach cloud.Plane() directly in memory.
var embeddedEdges sync.Map // name -> *edgeEntry

// RegisterEdge binds name to app for in-process edge dispatch (external MCP
// tools/call and GraphQL root fields). The returned undo function removes the
// binding if it still points to app.
func RegisterEdge(name string, app *zip.App) func() {
	return RegisterEdgeLazy(name, app, nil)
}

// RegisterEdgeLazy binds name to app with an optional idempotent ensure hook
// invoked before first in-process edge dispatch so heavy edge MCP/GraphQL
// builds can be deferred past listener bind without affecting first-request
// correctness.
func RegisterEdgeLazy(name string, app *zip.App, ensure func() error) func() {
	if name == "" || app == nil {
		return func() {}
	}
	entry := &edgeEntry{app: app, ensure: ensure}
	embeddedEdges.Store(name, entry)
	return func() {
		embeddedEdges.CompareAndDelete(name, entry)
	}
}

// RegisterEdgeDynamic binds name to placeholder for non-waking [ServingEdge]
// checks and invokes resolve on first [ServingEdgeReady] dispatch (used by
// lazy-embedded plugins that materialize their edge MCP/GraphQL wrapper on
// first tool/field call).
func RegisterEdgeDynamic(name string, placeholder *zip.App, resolve func() (*zip.App, error)) func() {
	if name == "" || placeholder == nil {
		return func() {}
	}
	entry := &edgeEntry{app: placeholder, resolve: resolve}
	embeddedEdges.Store(name, entry)
	return func() {
		embeddedEdges.CompareAndDelete(name, entry)
	}
}

// ServingEdge returns the in-process edge *zip.App registered for name, or nil
// when name is served out-of-process or remotely. It does not force a deferred
// build; request dispatchers use [ServingEdgeReady].
func ServingEdge(name string) *zip.App {
	if v, ok := embeddedEdges.Load(name); ok {
		return v.(*edgeEntry).app
	}
	return nil
}

// ServingEdgeReady returns the in-process edge *zip.App registered for name
// after ensuring any deferred build has completed. Returns (nil, nil) when
// name is not served in-process.
func ServingEdgeReady(name string) (*zip.App, error) {
	v, ok := embeddedEdges.Load(name)
	if !ok {
		return nil, nil
	}
	entry := v.(*edgeEntry)
	if entry.resolve != nil {
		return entry.resolve()
	}
	if entry.ensure != nil {
		if err := entry.ensure(); err != nil {
			return nil, err
		}
	}
	return entry.app, nil
}
