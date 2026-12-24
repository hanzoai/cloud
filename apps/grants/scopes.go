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

package grants

import (
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
)

// Canonical scope identifiers accepted by the direct scoped-grant mint API.
const (
	ScopeResearchRead        = "research:read"
	ScopeResearchWrite       = "research:write"
	ScopeResearch            = "research"
	ScopeWorkflowGPUJobsRead = "workflow:gpu-jobs:read"
	ScopeWorkflowGPUJobsSub  = "workflow:gpu-jobs:submit"
	ScopeWorkflowGPU         = "workflow:gpu"
	ScopeAIInference         = "ai:inference"
)

var allowedScopes = map[string]bool{
	ScopeResearchRead:        true,
	ScopeResearchWrite:       true,
	ScopeResearch:            true,
	ScopeWorkflowGPUJobsRead: true,
	ScopeWorkflowGPUJobsSub:  true,
	ScopeWorkflowGPU:         true,
	ScopeAIInference:         true,
}

// ValidateScopes normalizes, deduplicates, and validates a caller-supplied
// scope list against the closed set of permitted scoped-grant scopes.
func ValidateScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("at least one scope is required")
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" {
			return nil, fmt.Errorf("empty scope is not allowed")
		}
		if !allowedScopes[s] {
			return nil, fmt.Errorf("unsupported scope %q", s)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out, nil
}

// CleanRequestPath normalizes an HTTP request path to prevent path-traversal
// bypasses (e.g. /v1/research/../iam/users) before scope prefix evaluation.
func CleanRequestPath(raw string) string {
	if raw == "" {
		return "/"
	}
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	cleaned := path.Clean(raw)
	if strings.HasSuffix(raw, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

func underPrefix(p, prefix string) bool {
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

func isReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func isWriteMethod(method string) bool {
	return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch
}

func hasAnyScope(scopes []string, targets ...string) bool {
	for _, s := range scopes {
		if slices.Contains(targets, s) {
			return true
		}
	}
	return false
}

// ScopeAllows reports whether a grant holding scopes may invoke (method, rawPath).
//
// Security invariants:
//   - Visibility/consent grants (/v1/research/grants) and action authorization
//     (/v1/research/actions/.../authorize) are always denied to scoped grants.
//   - /v1/research/dispatch requires both a research write scope and a gpu-jobs
//     submit scope.
//   - Workflow access is strictly confined to /v1/workflow/namespaces/gpu-jobs/*.
//     Every other workflow namespace, IAM, KMS, billing, and admin route is denied.
func ScopeAllows(scopes []string, method, rawPath string) bool {
	method = strings.ToUpper(strings.TrimSpace(method))
	p := CleanRequestPath(rawPath)

	hasResearchRead := hasAnyScope(scopes, ScopeResearchRead, ScopeResearchWrite, ScopeResearch)
	hasResearchWrite := hasAnyScope(scopes, ScopeResearchWrite, ScopeResearch)
	hasGPURead := hasAnyScope(scopes, ScopeWorkflowGPUJobsRead, ScopeWorkflowGPUJobsSub, ScopeWorkflowGPU)
	hasGPUSubmit := hasAnyScope(scopes, ScopeWorkflowGPUJobsSub, ScopeWorkflowGPU)
	hasWorkflowGPU := hasAnyScope(scopes, ScopeWorkflowGPU)
	hasInference := hasAnyScope(scopes, ScopeAIInference)

	// Model inference routes require ai:inference.
	if hasInference {
		if method == http.MethodPost {
			switch p {
			case "/v1/responses", "/v1/chat/completions", "/v1/messages", "/v1/messages/count_tokens", "/v1/decisions":
				return true
			}
		}
		if underPrefix(p, "/v1/models") && isReadMethod(method) {
			return true
		}
	}

	// Research dispatch requires both research write and gpu-jobs submit.
	if underPrefix(p, "/v1/research/dispatch") {
		return hasResearchWrite && hasGPUSubmit && (isReadMethod(method) || method == http.MethodPost)
	}

	// Research routes: strictly exclude /v1/research/grants and /v1/research/actions/.../authorize.
	if strings.HasPrefix(p, "/v1/research/") {
		if underPrefix(p, "/v1/research/grants") {
			return false
		}
		if strings.HasPrefix(p, "/v1/research/actions/") && strings.HasSuffix(p, "/authorize") {
			return false
		}
		if isReadMethod(method) && hasResearchRead {
			return true
		}
		if isWriteMethod(method) && hasResearchWrite {
			return true
		}
		return false
	}

	// GPU jobs workflow namespace: strictly confined to gpu-jobs.
	if strings.HasPrefix(p, "/v1/workflow/namespaces/gpu-jobs/") || p == "/v1/workflow/namespaces/gpu-jobs" {
		if isReadMethod(method) && hasGPURead {
			return true
		}
		if method == http.MethodPost && hasGPUSubmit {
			return true
		}
		return false
	}

	// Fleet endpoints are only reachable with the broader workflow:gpu scope.
	if hasWorkflowGPU {
		if (p == "/v1/compute/fleet" || p == "/v1/fleet") && isReadMethod(method) {
			return true
		}
		if (strings.HasPrefix(p, "/v1/compute/fleet/") || strings.HasPrefix(p, "/v1/fleet/")) &&
			(isReadMethod(method) || method == http.MethodPost) {
			return true
		}
		if method == http.MethodDelete &&
			(strings.HasPrefix(p, "/v1/compute/fleet/reservations/") || strings.HasPrefix(p, "/v1/fleet/reservations/")) {
			return true
		}
	}

	return false
}
