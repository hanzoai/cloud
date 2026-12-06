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

package ai

// compat_openai_adapter.go — Explicit, isolated external-protocol compatibility
// adapter and canonical /v1/ai/* inference & decisions route registration.
//
// Canonical first-party namespace (Wave 1 / HIP-0139):
//   - GET  /v1/ai/models (and /v1/ai/models/*)
//   - POST /v1/ai/chat/completions (and /v1/ai/chat, /v1/ai/chat/public, /v1/ai/completions)
//   - POST /v1/ai/embeddings
//   - POST /v1/ai/decisions (and /v1/ai/decisions/:decision/corrections)
//   - POST /v1/ai/messages, /v1/ai/messages/count_tokens
//   - POST /v1/ai/responses, GET /v1/ai/responses/:id/stream
//   - POST /v1/ai/rerank
//   - POST /v1/ai/frame, /v1/ai/frame/generations, /v1/ai/frame/edits
//   - Media, audio, images, videos, threads, and voice routes under /v1/ai/*
//
// This enables https://api.hanzo.ai/v1/ai to serve directly as an OpenAI-
// compatible base URL so standard SDK-relative paths (/chat/completions,
// /models, /embeddings, /responses) resolve naturally to /v1/ai/*.
//
// External protocol compatibility (OpenAI /v1/models, /v1/chat/completions,
// /v1/embeddings, Anthropic /v1/messages, Cohere /v1/rerank, Decisions
// /v1/decisions, Hyperframe /v1/frame*) is preserved ONLY through this explicit
// adapter with ZERO duplicated handler logic: canonical and compatibility
// addresses execute the exact same underlying handler, filters, auth/authz,
// billing, capability screening, rate limiting, and x402 settlement.

import (
	"strings"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

// compatPath maps canonical /v1/ai/<ext>[/...] to the external-protocol wire
// spelling /v1/<ext>[/...] when <ext> is in manifest.ExternalProtocolCompatSegments.
// Paths outside that set are returned unchanged.
func compatPath(path string) string {
	if ext, ok := manifest.CanonicalToExternalCompat(path); ok {
		return ext
	}
	return path
}

// mountCanonicalAIRoutes walks the routes registered on sub (the embedded
// hanzo.ai/ai router) and registers every external-protocol inference/decisions
// route as a first-class canonical route under /v1/ai/* directly on app.
//
// Routes are derived directly from sub.Routes() (zero hand-copied route table)
// and delegate straight to sub with zero duplicated business logic.
func mountCanonicalAIRoutes(app, sub *zip.App) {
	if app == nil || sub == nil {
		return
	}
	delegate := delegateCanonicalToAI()
	seen := map[string]bool{}
	for _, r := range sub.Routes() {
		canonical, ok := manifest.ExternalCompatToCanonical(r.Pattern)
		if !ok {
			continue
		}
		key := r.Method + " " + canonical
		if seen[key] || app.Declares(r.Method, canonical) || sub.Declares(r.Method, canonical) {
			continue
		}
		seen[key] = true
		app.Raw(r.Method, canonical, delegate)
	}
}

// delegateCanonicalToAI dispatches a canonical /v1/ai/<ext>[/...] request
// straight into the subsequent sub-router (hanzo.ai/ai) on the upstream
// /v1/<ext>[/...] path on the SAME Fiber context (preserving headers, body,
// query params, streaming body writers, and every context.Context value such as
// authenticated principal, wallet, and x402 payment holder) and restores the
// canonical URI path on return so outer audit, metrics, and tracing record the
// exact canonical address requested.
func delegateCanonicalToAI() zip.Handler {
	return func(c *zip.Ctx) error {
		origPath := c.Path()
		upstreamPath, ok := manifest.CanonicalToExternalCompat(origPath)
		if !ok {
			return zip.ErrNotFound("route not found")
		}
		c.Fiber().Path(upstreamPath)
		defer c.Fiber().Path(origPath)
		return c.Next()
	}
}

// mountFrameCompatRoutes exposes the explicit external-protocol compatibility
// routes (/v1/frame, /v1/frame/generations, /v1/frame/edits) delegating straight
// to the canonical /v1/ai/frame* handlers with zero duplicated business logic.
func mountFrameCompatRoutes(app *zip.App, o callOps) {
	app.Post("/v1/frame", o.frameAlias, zip.WithOperationID("compatAiFrame"))
	app.Post("/v1/frame/generations", o.frameGenerate, zip.WithOperationID("compatAiFrameGenerate"))
	app.Post("/v1/frame/edits", o.frameEdit, zip.WithOperationID("compatAiFrameEdit"))
}

// mountDecisionsCorrectionsCompatRoutes exposes the explicit external-protocol
// compatibility routes (/v1/decisions/:decision/corrections*) delegating straight
// to the canonical /v1/ai/decisions/:decision/corrections* handlers with zero
// duplicated business logic.
func mountDecisionsCorrectionsCompatRoutes(app *zip.App) {
	g := app.Group("/v1/decisions/:decision/corrections")
	g.Post("", correct, zip.WithOperationID("compatDecisionsCorrect"), zip.WithStatus(201))
	g.Get("", corrections, zip.WithOperationID("compatDecisionsCorrections"))
	g.Delete("/:id", uncorrect, zip.WithOperationID("compatDecisionsUncorrect"))
}

// describeCanonicalRoute mirrors prose, schemas, parameters, and responses from
// an external-protocol route (e.g. /v1/chat/completions) onto its canonical
// /v1/ai/* counterpart (e.g. /v1/ai/chat/completions) so the generated OpenAPI
// specification carries complete documentation on every canonical AI route.
// Skips any (canonical, verb) already declared natively in paths (e.g. CRUD
// POST /v1/ai/messages vs Anthropic POST /v1/messages).
func describeCanonicalRoute(paths map[string]any, docPath, route, verb, summary, description string, op map[string]any) {
	canonical, ok := manifest.ExternalCompatToCanonical(route)
	if !ok {
		return
	}
	if canonicalDocPath, ok := manifest.ExternalCompatToCanonical(docPath); ok {
		if existing, exists := paths[canonicalDocPath].(map[string]any); exists {
			if _, hasVerb := existing[strings.ToLower(verb)]; hasVerb {
				return
			}
		}
	}
	v := strings.ToUpper(verb)
	spec.Describe(canonical, v, summary, description)
	spec.Answers(canonical, v, op["responses"])
	spec.Takes(canonical, v, op["requestBody"])
	spec.Params(canonical, v, op["parameters"])
}
