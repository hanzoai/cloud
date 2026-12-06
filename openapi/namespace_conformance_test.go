// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package openapi_test

import (
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/openapi"
	"hanzo.ai/cloud/sdk/spec"
	"sigs.k8s.io/yaml"
)

// validateDocumentNamespace walks every path and operation in a generated
// OpenAPI document and rejects any nonconforming first-party route.
func validateDocumentNamespace(d *spec.Document) []string {
	var violations []string
	for path, item := range d.Paths {
		if len(item) == 0 {
			if err := manifest.ValidateServiceRoute(path, ""); err != nil {
				violations = append(violations, err.Error())
			}
			continue
		}
		for method, op := range item {
			owner := ""
			if op != nil {
				owner = op.App
			}
			if err := manifest.ValidateServiceRoute(path, owner); err != nil {
				violations = append(violations, fmt.Sprintf("%s %s (x-app=%q): %v", strings.ToUpper(method), path, owner, err))
			}
		}
	}
	return violations
}

// TestCanonicalServiceRouteNamespaceInOpenAPI is the Generated OpenAPI Gate:
// it inspects the live composed fleet document and the committed openapi.yaml
// and private.yaml artifacts, enforcing that:
//  1. Every generated OpenAPI operation conforms to /v1/<registered-svc>/*,
//     host contract/discovery paths, shrinking legacy ratchet, or ai's explicit
//     external-protocol compatibility adapter.
//  2. Zero forbidden legacy routes (/__local/*, /__cloud/*, /api/*,
//     /v1/identity/*, /v1/secrets/*) exist in the generated OpenAPI specs.
//  3. Canonical first-party endpoints (/v1/platform/health, /v1/node,
//     /v1/ai/models, /v1/ai/chat/completions, /v1/ai/embeddings,
//     /v1/ai/decisions, /v1/iam/*, /v1/kms/*) are published in OpenAPI.
func TestCanonicalServiceRouteNamespaceInOpenAPI(t *testing.T) {
	if !maps.Equal(openapi.Wire, manifest.ExternalProtocolCompatSegments) {
		t.Fatalf("openapi.Wire drifted from manifest.ExternalProtocolCompatSegments:\n  openapi.Wire=%v\n  manifest=%v",
			openapi.Wire, manifest.ExternalProtocolCompatSegments)
	}

	// 1. Live composition from all plugin/*/openapi.json subsets.
	subsets, err := openapi.Subsets(manifest.Names(), fromTree, manifest.StageOf)
	if err != nil {
		t.Fatalf("openapi.Subsets: %v", err)
	}
	composed, err := openapi.Fleet(subsets)
	if err != nil {
		t.Fatalf("openapi.Fleet: %v", err)
	}
	if violations := validateDocumentNamespace(composed); len(violations) > 0 {
		t.Errorf("composed fleet OpenAPI carries %d namespace violation(s):\n  %s",
			len(violations), strings.Join(violations, "\n  "))
	}

	// Required canonical first-party operations in composed OpenAPI.
	required := []string{
		"/v1/platform/health",
		"/v1/node",
		"/v1/ai/models",
		"/v1/ai/chat/completions",
		"/v1/ai/embeddings",
		"/v1/ai/decisions",
		"/v1/ai/messages",
		"/v1/ai/responses",
		"/v1/iam/health",
		"/v1/kms/health",
	}
	for _, want := range required {
		if _, ok := composed.Paths[want]; !ok {
			t.Errorf("composed OpenAPI is missing required canonical path %q", want)
		}
	}

	// Explicit external-protocol compat routes must remain present for zero downtime.
	for _, compat := range []string{"/v1/models", "/v1/chat/completions", "/v1/embeddings", "/v1/decisions", "/v1/messages"} {
		if _, ok := composed.Paths[compat]; !ok {
			t.Errorf("composed OpenAPI is missing explicit external-protocol compat path %q", compat)
		}
	}

	// 2. Check both committed YAML artifacts (openapi.yaml and private.yaml).
	for _, file := range []string{publicPath, privatePath} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		var doc spec.Document
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		if len(doc.Paths) == 0 {
			t.Fatalf("%s carries zero paths", file)
		}
		if violations := validateDocumentNamespace(&doc); len(violations) > 0 {
			t.Errorf("%s carries %d namespace violation(s):\n  %s",
				file, len(violations), strings.Join(violations, "\n  "))
		}
	}
}

// TestGeneratedOpenAPIGateRejectsNonconformingRoutes proves the OpenAPI gate
// deterministically catches injected nonconforming routes without relying on
// naive source-tree grep.
func TestGeneratedOpenAPIGateRejectsNonconformingRoutes(t *testing.T) {
	badPaths := []struct {
		path  string
		owner string
	}{
		{"/__local/health", "platform"},
		{"/__local/hanzod/rpc", "node"},
		{"/__cloud/status", "platform"},
		{"/api/v1/models", "ai"},
		{"/v1/identity/me", "iam"},
		{"/v1/secrets/db", "kms"},
		{"/v1/unregistered/op", "ai"},
		{"/v1/models", "billing"},
	}
	for _, tc := range badPaths {
		doc := &spec.Document{
			Paths: map[string]spec.PathItem{
				tc.path: {"get": &spec.Operation{App: tc.owner}},
			},
		}
		if violations := validateDocumentNamespace(doc); len(violations) == 0 {
			t.Errorf("validateDocumentNamespace accepted nonconforming OpenAPI path %q (owner=%q)", tc.path, tc.owner)
		}
	}
}
