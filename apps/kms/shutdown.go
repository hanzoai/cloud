package kms

import (
	"context"
	"sync"
)

// mounted is the client Use published the routes on. Shutdown closes it.
var (
	mountedMu sync.Mutex
	mounted   *Client
)

func keep(c *Client) {
	mountedMu.Lock()
	defer mountedMu.Unlock()
	mounted = c
}

// Shutdown closes the mounted client's store, which writes what each org's
// database holds to its file. A host registers it with the mount.
func Shutdown(context.Context) error {
	mountedMu.Lock()
	c := mounted
	mounted = nil
	mountedMu.Unlock()
	return c.Close()
}
