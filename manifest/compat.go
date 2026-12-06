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

package manifest

import (
	"fmt"
	"strings"
)

// ExternalProtocolCompatSegments is the explicit, isolated allowlist of
// third-party protocol first segments under /v1/ served ONLY by the "ai"
// external-protocol compatibility adapter (OpenAI, Anthropic, Cohere/Jina,
// Decisions, Hyperframe, Threads, Voice).
//
// First-party callers MUST use the canonical /v1/ai/* namespace (for example
// /v1/ai/models, /v1/ai/chat/completions, /v1/ai/embeddings, /v1/ai/decisions).
// Flat /v1/<segment> addresses in this table exist strictly so unmodified
// third-party SDKs (OpenAI, Anthropic, etc.) keep working with zero downtime,
// delegating straight to the canonical /v1/ai/* implementation.
var ExternalProtocolCompatSegments = map[string]bool{
	"chat":        true, // OpenAI /v1/chat, /v1/chat/completions, /v1/chat/public
	"completions": true, // OpenAI /v1/completions
	"embeddings":  true, // OpenAI /v1/embeddings
	"messages":    true, // Anthropic /v1/messages, /v1/messages/count_tokens
	"models":      true, // OpenAI /v1/models, /v1/models/*
	"images":      true, // OpenAI /v1/images/generations
	"audio":       true, // OpenAI /v1/audio/*
	"videos":      true, // OpenAI /v1/videos/*
	"music":       true, // Media /v1/music/generations
	"foley":       true, // Media /v1/foley/generations
	"3d":          true, // Media /v1/3d/generations
	"frame":       true, // Hyperframe /v1/frame, /v1/frame/generations, /v1/frame/edits
	"frames":      true, // Hyperframe /v1/frames/*
	"responses":   true, // OpenAI /v1/responses, /v1/responses/:id/stream
	"threads":     true, // OpenAI /v1/threads/*
	"rerank":      true, // Cohere/Jina /v1/rerank
	"decisions":   true, // Decisions wire /v1/decisions, /v1/decisions/:decision/corrections
	"voice":       true, // Realtime voice /v1/voice, /v1/voice/session, /v1/voice/health
}

// IsExternalCompatPath reports whether path is an explicit external-protocol
// compatibility path under /v1/<segment> (e.g. /v1/models, /v1/chat/completions,
// /v1/embeddings, /v1/decisions, /v1/messages).
func IsExternalCompatPath(path string) bool {
	rest, ok := strings.CutPrefix(cleanRoutePath(path), "/v1/")
	if !ok || rest == "" {
		return false
	}
	seg, _, _ := strings.Cut(rest, "/")
	return ExternalProtocolCompatSegments[seg]
}

// ExternalCompatToCanonical maps an external-protocol compatibility path
// (/v1/<ext>[/...]) to its canonical first-party service path
// (/v1/ai/<ext>[/...]). Returns ("", false) for paths outside the explicit
// external-protocol allowlist.
func ExternalCompatToCanonical(path string) (string, bool) {
	cleaned := cleanRoutePath(path)
	if !IsExternalCompatPath(cleaned) {
		return "", false
	}
	rest := strings.TrimPrefix(cleaned, "/v1/")
	return "/v1/ai/" + rest, true
}

// CanonicalToExternalCompat maps a canonical AI inference/decisions path
// (/v1/ai/<ext>[/...]) to its upstream external-protocol path
// (/v1/<ext>[/...]) when <ext> is in ExternalProtocolCompatSegments.
// Returns ("", false) for all other paths (including native /v1/ai/rag/*,
// /v1/ai/memory/*, /v1/ai/router/*, /v1/ai/mcp/*, /v1/ai/limits*).
func CanonicalToExternalCompat(path string) (string, bool) {
	cleaned := cleanRoutePath(path)
	rest, ok := strings.CutPrefix(cleaned, "/v1/ai/")
	if !ok || rest == "" {
		return "", false
	}
	seg, _, _ := strings.Cut(rest, "/")
	if !ExternalProtocolCompatSegments[seg] {
		return "", false
	}
	return "/v1/" + rest, true
}

// forbiddenFirstPartyPrefixes are legacy or nonconforming prefixes that MUST
// NEVER be registered on the HTTP router or published in OpenAPI.
var forbiddenFirstPartyPrefixes = []string{
	"/__local",
	"/__cloud",
	"/api",
	"/v1/identity",
	"/v1/secrets",
}

// operationalRoutes are the host liveness, readiness, and Prometheus metrics
// endpoints permitted outside /v1/<svc>.
var operationalRoutes = map[string]bool{
	"/healthz": true,
	"/health":  true,
	"/readyz":  true,
	"/livez":   true,
	"/metrics": true,
}

// hostDiscoveryRoutes are root/discovery endpoints owned by the host router
// itself (x-app="openapi"), never by a domain service.
var hostDiscoveryRoutes = map[string]bool{
	"/":            true,
	"/auth.md":     true,
	"/llms.txt":    true,
	"/robots.txt":  true,
	"/sitemap.xml": true,
	"/skill.md":    true,
	"/v1":          true,
	"/v1/{name}":   true,
	"/v1/commands": true,
}

// contractDiscoveryRoutes are OpenAPI contract discovery endpoints owned by the
// host contract publisher ("openapi").
var contractDiscoveryRoutes = map[string]bool{
	"/v1/openapi.json":     true,
	"/v1/openapi/commands": true,
}

// protocolBoundaryRoutes are explicit protocol boundary endpoints outside
// domain CRUD: GraphQL (/v1/graphql) and MCP (/mcp, /v1/mcp).
var protocolBoundaryRoutes = map[string]string{
	"/v1/graphql": "graphql",
	"/mcp":        "mcp",
	"/v1/mcp":     "mcp",
}

// legacyMigrationRoots are the ONLY non-self-named /v1/<root> routes still
// undergoing shrinking migration to /v1/<app> (Wave 3 retirement). This set
// MUST ONLY SHRINK — never add new entries here.
var legacyMigrationRoots = map[string]string{
	"/v1/ads":          "ad",
	"/v1/build":        "platform",
	"/v1/capabilities": "train",
	"/v1/channel":      "social",
	"/v1/connection":   "provider",
	"/v1/dev":          "sandbox",
	"/v1/post":         "social",
	"/v1/runner":       "git",
	"/v1/waitlist":     "base",
}

// ValidateServiceRoute enforces the canonical /v1/<svc> namespace contract on a
// registered HTTP route or OpenAPI path. owner is the owning service name when
// known (e.g. from manifest.Apps or OpenAPI x-app), or "" when validating a
// standalone path.
//
// Permitted classes:
//  1. Operational endpoints: /healthz, /health, /readyz, /livez, /metrics.
//  2. Host & contract discovery endpoints: /, /v1, /v1/{name}, /v1/commands,
//     /v1/openapi.json, /v1/openapi/commands, /llms.txt, /robots.txt.
//  3. Explicit protocol boundaries: /v1/mcp, /mcp (mcp/host), /v1/graphql
//     (graphql/host), /.well-known/*, /{org}/.well-known/*, /login/oauth/*.
//  4. Canonical service routes: /v1/<svc>, /v1/<svc>/*, /v1/admin/<svc>,
//     /v1/admin/<svc>/* where <svc> is a registered app in manifest.Apps and
//     ownership matches <svc>.
//  5. Explicit external-protocol compatibility adapter routes under "ai":
//     /v1/<ext>/* where <ext> is in ExternalProtocolCompatSegments.
//  6. Shrinking legacy migration roots in legacyMigrationRoots.
//
// Everything else — including /__local/*, /__cloud/*, /api/*, /v1/identity/*,
// /v1/secrets/*, and any unregistered flat /v1/<non-svc> — is rejected.
func ValidateServiceRoute(path, owner string) error {
	p := cleanRoutePath(path)
	if p == "" {
		return fmt.Errorf("empty route path (owner=%q)", owner)
	}

	// 1. Explicitly reject forbidden legacy/nonconforming prefixes first.
	for _, bad := range forbiddenFirstPartyPrefixes {
		if p == bad || strings.HasPrefix(p, bad+"/") {
			return fmt.Errorf("forbidden nonconforming first-party route %q (owner=%q): matches %s/*", p, owner, bad)
		}
	}

	// 2. Operational endpoints.
	if operationalRoutes[p] {
		return nil
	}

	// 3. Host discovery & contract discovery endpoints (owned only by host/openapi).
	if hostDiscoveryRoutes[p] || contractDiscoveryRoutes[p] {
		if owner != "" && owner != "openapi" {
			return fmt.Errorf("discovery route %q may only be owned by openapi/host, not %q", p, owner)
		}
		return nil
	}

	// 3b. Explicit protocol boundary endpoints (/v1/mcp, /mcp, /v1/graphql).
	if wantProto, ok := protocolBoundaryRoutes[p]; ok {
		if owner != "" && owner != wantProto && owner != "openapi" {
			return fmt.Errorf("protocol endpoint %q belongs to %q (or host openapi projection), not %q", p, wantProto, owner)
		}
		return nil
	}

	// 4. Standard RFC 8615 / OIDC /.well-known/* and OAuth /login/oauth/* routes.
	if strings.HasPrefix(p, "/.well-known/") || isOrgWellKnown(p) {
		return nil
	}
	if p == "/login/oauth" || strings.HasPrefix(p, "/login/oauth/") {
		if owner != "" && owner != "iam" {
			return fmt.Errorf("route %q belongs to iam, not %q", p, owner)
		}
		return nil
	}

	// 5. Everything else MUST live under /v1/<segment>.
	rest, ok := strings.CutPrefix(p, "/v1/")
	if !ok || rest == "" {
		return fmt.Errorf("nonconforming route %q (owner=%q): first-party API routes must use /v1/<svc>/*", p, owner)
	}
	seg, tail, _ := strings.Cut(rest, "/")
	if seg == "" || strings.ContainsAny(seg, ":*{}") {
		return fmt.Errorf("nonconforming wildcard/parameterized /v1 root %q (owner=%q)", p, owner)
	}

	registered := registeredServiceNames()

	// 5a. Operator view: /v1/admin/<svc>[/*].
	// Must name a registered service and must not bypass the owning service's authorization/ownership.
	if seg == "admin" {
		if tail == "" {
			if owner == "" || owner == "admin" {
				return nil
			}
			return fmt.Errorf("nonconforming route %q (owner=%q): bare /v1/admin belongs to admin", p, owner)
		}
		sub, _, _ := strings.Cut(tail, "/")
		if registered[sub] && (owner == "" || owner == sub) {
			return nil
		}
		return fmt.Errorf("nonconforming admin route %q (owner=%q): /v1/admin/<svc> must name a registered service owned by %q", p, owner, sub)
	}

	// 5b. Canonical /v1/<registered-svc>[/*].
	if registered[seg] {
		if owner != "" && owner != seg && owner != "openapi" {
			return fmt.Errorf("route %q is under service %q but registered by %q", p, seg, owner)
		}
		return nil
	}

	// 5c. Explicit external-protocol compatibility adapter routes (ONLY ai).
	if ExternalProtocolCompatSegments[seg] {
		if owner != "" && owner != "ai" {
			return fmt.Errorf("external-protocol compat route %q may only be served by ai, not %q", p, owner)
		}
		return nil
	}

	// 5d. Shrinking legacy migration roots (Wave 3 retirement).
	if wantOwner, ok := legacyMigrationRoots["/v1/"+seg]; ok {
		if owner == "" || owner == wantOwner {
			return nil
		}
		return fmt.Errorf("legacy migration route %q belongs to %q, not %q", p, wantOwner, owner)
	}

	return fmt.Errorf("nonconforming flat /v1 route %q (owner=%q): %q is neither a registered service in manifest.Apps nor in the explicit external-protocol compat allowlist", p, owner, seg)
}

func cleanRoutePath(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	if p != "/" {
		p = strings.TrimRight(p, "/")
	}
	return p
}

func isOrgWellKnown(p string) bool {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	if len(segs) < 3 {
		return false
	}
	return (strings.HasPrefix(segs[0], ":") || strings.HasPrefix(segs[0], "{")) && segs[1] == ".well-known"
}

func registeredServiceNames() map[string]bool {
	out := make(map[string]bool, len(Apps))
	for _, a := range Apps {
		out[a.Name] = true
	}
	return out
}
