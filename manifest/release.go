// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package manifest

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/hanzoai/cloud/internal/pin"
	"github.com/zap-proto/zip"
)

// SetPluginsLock overrides the embedded plugins.lock content used by the light
// host when resolving digest-pinned remote plugin artifacts, without linking
// internal/host or runtime drivers into cmd/cloud.
func SetPluginsLock(raw string) error {
	return pin.SetCurrent(raw)
}

// remote resolves this app to the artifact plugins.lock pins for the running
// platform. False when the lock has no stanza for it, none for this os/arch, or
// the lock does not parse; the caller then falls through to the on-disk failure.
// A plugin the lock does not name is the default deployment: its binary ships
// beside the host.
func (a App) remote() (zip.Plugin, bool) {
	f, err := pin.Current()
	if err != nil {
		return zip.Plugin{}, false
	}
	return a.Locked(f)
}

// Locked resolves this app against a lock the caller already holds.
func (a App) Locked(f pin.File) (zip.Plugin, bool) {
	e, ok := f.Find(a.Name)
	if !ok {
		return zip.Plugin{}, false
	}
	b, ok := e.Binaries[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		return zip.Plugin{}, false
	}
	// Sum is what makes fetching code safe to execute: the lock parser refuses a
	// binary without one, zip verifies before chmod, and zip caches by digest, so
	// restart and rollback touch no network.
	dir := strings.TrimSpace(os.Getenv("CLOUD_PLUGIN_CACHE_DIR"))
	if dir == "" {
		if data := strings.TrimSpace(os.Getenv("CLOUD_DATA_DIR")); data != "" {
			dir = filepath.Join(data, "plugins")
		} else if run := strings.TrimSpace(os.Getenv("ZIP_RUNTIME_DIR")); run != "" {
			dir = run
		}
	}
	if dir != "" {
		// A fresh PVC mounted at CLOUD_DATA_DIR shadows the image rootfs and
		// lacks the plugins subdir; ensure it exists before zip calls MkdirTemp.
		_ = os.MkdirAll(dir, 0o700)
	}
	return zip.Plugin{
		Name:      a.Name,
		URL:       b.URL,
		Sum:       b.Sum,
		Dir:       dir,
		Env:       []string{"CLOUD_PLUGIN=" + a.Name},
		Lazy:      !a.Pinned(),
		IdleAfter: a.idleAfter(),
	}, true
}
