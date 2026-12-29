// Package livecatalog is the read-only link between catalog and site publication.
// Search needs public site metadata without linking the project deployment stack.
package livecatalog

import (
	"context"
	"sync/atomic"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/project"
)

type source struct {
	ready func() bool
	read  func(context.Context, *client.LiveSitesIn) (*client.LiveSitesOut, error)
}

var local atomic.Pointer[source]

// RegisterLocal binds the projects handler once at initialization. Check readiness
// on every read because stores can mount and shut down after registration.
func RegisterLocal(ready func() bool, read func(context.Context, *client.LiveSitesIn) (*client.LiveSitesOut, error)) {
	if ready == nil || read == nil || !local.CompareAndSwap(nil, &source{ready, read}) {
		panic("invalid or duplicate live catalog source")
	}
}

// Sites uses the same visibility-filtered query locally and over the peer plane.
// Only an absent local store selects the remote peer. A local error is final.
func Sites(ctx context.Context) ([]client.LiveSite, error) {
	read := project.SitesLive
	if s := local.Load(); s != nil && s.ready() {
		read = s.read
	}
	out, err := read(ctx, &client.LiveSitesIn{})
	if err != nil || out == nil {
		return nil, err
	}
	return out.Sites, nil
}
