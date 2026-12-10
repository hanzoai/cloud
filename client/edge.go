// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"sync"

	"zap-proto.io/zip"
)

// embeddedEdges maps an embedded subsystem name to its in-process EDGE *zip.App
// (carrying the full SanitizeIdentity, AuditTrail, RateLimit, and SpendGate
// chain). Kept distinct from zip.Serving(name), which holds the internal plane
// app (cloud.Plane()), so external /v1/mcp and /v1/graphql hops always pass
// through the edge security boundary while internal plane RPCs and plane MCP
// hops still reach cloud.Plane() directly in memory.
var embeddedEdges sync.Map // name -> *zip.App

// RegisterEdge binds name to app for in-process edge dispatch (external MCP
// tools/call and GraphQL root fields). The returned undo function removes the
// binding if it still points to app.
func RegisterEdge(name string, app *zip.App) func() {
	if name == "" || app == nil {
		return func() {}
	}
	embeddedEdges.Store(name, app)
	return func() {
		embeddedEdges.CompareAndDelete(name, app)
	}
}

// ServingEdge returns the in-process edge *zip.App registered for name, or nil
// when name is served out-of-process or remotely.
func ServingEdge(name string) *zip.App {
	if v, ok := embeddedEdges.Load(name); ok {
		return v.(*zip.App)
	}
	return nil
}
