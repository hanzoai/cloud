package platform

import (
	"context"
	"net/http"
	"sync"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/openapi"
	"hanzo.ai/cloud/plugin"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

func init() {
	spec.Open(openapi.CapabilitiesPath, http.MethodGet)
}

var fleetCapabilitiesDoc = sync.OnceValues(func() (*spec.Document, error) {
	parts, err := openapi.Subsets(manifest.Names(), plugin.Spec, manifest.StageOf)
	if err != nil {
		return nil, err
	}
	return openapi.Fleet(parts)
})

// Reports the capabilities available in this Hanzo Cloud deployment and its
// active placement mode.
//
// Availability and streaming support are derived dynamically from the
// authoritative operation registry and mounted apps, honoring HANZO_PLACEMENT,
// HANZO_AIRGAPPED, and HANZO_LOCAL_ONLY. Internal ports, backend URLs,
// hostnames, credentials, and infrastructure topology are never exposed.
// Unauthenticated so clients and desktop/CLI onboarding can discover available
// capabilities before sign-in.
func (o ops) capabilities(_ context.Context, _ *cloud.Unit) (*openapi.CapabilitiesDocument, error) {
	doc, err := fleetCapabilitiesDoc()
	if err != nil {
		return nil, zip.ErrInternal("capabilities unavailable")
	}
	out := openapi.Capabilities(doc, openapi.CapabilitiesOptions{
		Placement: openapi.PlacementFromEnv(),
		Known:     manifest.Names(),
	})
	return &out, nil
}
