// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package manifest

import "testing"

// TestRegistryRoutesOCIV2AndPackagePrefixes proves the host manifest routes
// every embedded OCI Distribution v2 (/v2/*) and multi-ecosystem package
// registry (/v1/pkg/*, /v1/packages/*, /-/*, /go/*, /cargo/*, /pypi/*,
// /generic/*) address to the embedded registry capability without colliding
// with any sibling app.
func TestRegistryRoutesOCIV2AndPackagePrefixes(t *testing.T) {
	app := router(t)
	cases := []string{
		"/v1/registry/status",
		"/v1/registry/images",
		"/v2",
		"/v2/",
		"/v2/hanzoai/runner/tags/list",
		"/v2/hanzo-inc/cloud/manifests/v8.6.7",
		"/v1/pkg/healthz",
		"/v1/pkg/go/hanzo.ai/cloud/@v/list",
		"/v1/packages/hanzoai/go/hanzo.ai/cloud/@v/list",
		"/v1/packages/hanzoai/cargo/config.json",
		"/v1/packages/hanzoai/pypi/simple/hanzo/",
		"/v1/packages/hanzoai/generic/cli/1.0.0/hanzo.tar.gz",
		"/v1/packages/hanzoai/npm/-/ping",
		"/-/ping",
		"/-/v1/search",
		"/go/hanzo.ai/cloud/@v/list",
		"/cargo/config.json",
		"/pypi/simple/",
		"/generic/acme/cli/1.0.0/hanzo.tar.gz",
	}
	for _, p := range cases {
		if got := OwnerOf(p); got != "registry" {
			t.Errorf("OwnerOf(%q) = %q, want %q", p, got, "registry")
		}
		if got := destination(t, app, p); got != "registry" {
			t.Errorf("router destination(%q) = %q, want %q", p, got, "registry")
		}
	}
}
