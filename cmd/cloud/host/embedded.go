// Copyright © 2026 Hanzo AI. MIT License.

package host

import (
	"sync"

	"hanzo.ai/cloud/apps/commerce"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
)

var (
	embeddedMu       sync.RWMutex
	embeddedRegistry = map[string]cloud.Plugin{
		// Commerce is natively statically linked into the single Cloud binary,
		// initialized once through commerce.Use, organization-agnostic in
		// execution and organization-aware in authorization and data isolation.
		// Setting CLOUD_COMMERCE_ADDR or CLOUD_COMMERCE_BIN opts into an
		// external/distributed Commerce process instead.
		"commerce": {
			Name:       "commerce",
			Price:      cloud.Free,
			Root:       commerce.Use,
			OwnsHealth: true,
		},
	}
)

// RegisterEmbedded registers a native in-process plugin spec onto the Cloud
// host so any manifest.App marked Embedded: true (and not externally overridden
// via CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN) mounts directly inside the single
// /cloud process without spawning a child OS process.
func RegisterEmbedded(p cloud.Plugin) {
	if p.Name == "" {
		panic("host.RegisterEmbedded: empty plugin name")
	}
	embeddedMu.Lock()
	defer embeddedMu.Unlock()
	embeddedRegistry[p.Name] = p
}

// activeEmbedded resolves which manifest rows run natively in-process for this
// process launch. Returns the name set and ordered plugin slice (in manifest
// mount order). Rows with CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN set are
// excluded so explicit distributed hosted topologies continue to mount via
// zip.Load.
func activeEmbedded(apps []manifest.App) (map[string]bool, []cloud.Plugin) {
	embeddedMu.RLock()
	defer embeddedMu.RUnlock()

	names := make(map[string]bool)
	var specs []cloud.Plugin
	for _, a := range apps {
		if a.Coresident || !a.InProcess() {
			continue
		}
		spec, ok := embeddedRegistry[a.Name]
		if !ok {
			continue
		}
		names[a.Name] = true
		specs = append(specs, spec)
	}
	return names, specs
}
