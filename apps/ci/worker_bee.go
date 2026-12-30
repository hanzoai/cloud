// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// worker_bee.go enforces Plane-0 (corp-private) vs Plane-1 (community-oss)
// runner classification and fail-closed CI dispatch routing for apps/ci.
package ci

import "strings"

const (
	// TrustPlaneCorpPrivate is Plane 0: IAM-attested corporate CI runners on .zt.
	TrustPlaneCorpPrivate = "corp-private"
	// TrustPlaneCommunityOSS is Plane 1: untrusted community hanzod worker bees
	// running ephemeral hanzo-vm microVMs with outbound-only HTTPS/PQ-ZAP.
	TrustPlaneCommunityOSS = "community-oss"
	// SandboxHanzoVM is the mandatory ephemeral microVM isolation runtime for
	// Plane-1 community CI runners.
	SandboxHanzoVM = "hanzo-vm"
)

var alwaysPrivateCICorpOrgs = map[string]bool{
	"hanzo-inc":   true,
	"hanzo-corp":  true,
	"lux-private": true,
	"lux-corp":    true,
	"zoo-private": true,
	"zoo-corp":    true,
	"corp":        true,
	"internal":    true,
	"prod":        true,
}

var privateEstateCIOwners = map[string]bool{
	"hanzo": true,
	"lux":   true,
	"zoo":   true,
}

var alwaysPrivateCIRepos = map[string]bool{
	"hanzoai/plans":      true,
	"hanzoai/pricing":    true,
	"hanzoai/licensing":  true,
	"hanzoai/newsletter": true,
	"hanzoai/git":        true,
	"luxdao/aml":         true,
	"luxdao/private":     true,
	"luxfi/aml":          true,
	"luxfi/private":      true,
}

// CIRunIsolationSpec describes the security attributes of a CI workflow run
// used to decide whether Plane-1 community-oss runners may execute it.
type CIRunIsolationSpec struct {
	// Org is the owning IAM organization slug.
	Org string
	// Repo is the repository slug in "owner/name" form.
	Repo string
	// Visibility is the repository/job visibility ("public" required for Plane 1).
	Visibility string
	// HasSecrets is true when the workflow accesses any org, repo, IAM, or KMS secrets.
	HasSecrets bool
	// WorkloadClass classifies the CI job ("oss-ci", "open-research", or "free-sandbox" for Plane 1).
	WorkloadClass string
	// PromotionKind classifies promotion target ("pr-check", "release", or "open-research").
	PromotionKind string
}

// ClassifyRunnerPlane derives a Factory runner's canonical trust plane and
// advertised sandbox isolation from its labels and ephemeral posture.
// Runners without explicit community-oss labels default to corp-private.
func ClassifyRunnerPlane(labels []string, ephemeral bool) (plane string, sandbox string) {
	plane = TrustPlaneCorpPrivate
	for _, raw := range labels {
		low := strings.ToLower(strings.TrimSpace(raw))
		switch low {
		case TrustPlaneCommunityOSS, "plane:community-oss", "plane=community-oss", "worker-bee", "community-bee":
			plane = TrustPlaneCommunityOSS
		case SandboxHanzoVM, "sandbox:hanzo-vm", "sandbox=hanzo-vm":
			sandbox = SandboxHanzoVM
		}
	}
	// Community runners MUST be ephemeral microVMs; a non-ephemeral runner cannot
	// claim hanzo-vm community isolation.
	if plane == TrustPlaneCommunityOSS && !ephemeral {
		sandbox = ""
	}
	return plane, sandbox
}

// ClassifyCIRunPlane returns the mandatory trust plane for a CI workflow run.
// Fails closed to corp-private whenever visibility != "public", has_secrets is
// true, the org/repo belongs to a private/corp scope, or workload_class is
// outside {oss-ci, open-research, free-sandbox}.
func ClassifyCIRunPlane(spec CIRunIsolationSpec) string {
	if strings.ToLower(strings.TrimSpace(spec.Visibility)) != "public" {
		return TrustPlaneCorpPrivate
	}
	if spec.HasSecrets {
		return TrustPlaneCorpPrivate
	}
	switch strings.ToLower(strings.TrimSpace(spec.WorkloadClass)) {
	case "oss-ci", "open-research", "free-sandbox":
	default:
		return TrustPlaneCorpPrivate
	}
	normOrg := strings.ToLower(strings.TrimSpace(spec.Org))
	normRepo := strings.ToLower(strings.TrimSpace(spec.Repo))
	if alwaysPrivateCICorpOrgs[normOrg] {
		return TrustPlaneCorpPrivate
	}
	if normRepo != "" {
		if alwaysPrivateCIRepos[normRepo] {
			return TrustPlaneCorpPrivate
		}
		if owner, _, ok := strings.Cut(normRepo, "/"); ok {
			if alwaysPrivateCICorpOrgs[owner] || privateEstateCIOwners[owner] {
				return TrustPlaneCorpPrivate
			}
		} else if alwaysPrivateCICorpOrgs[normRepo] || privateEstateCIOwners[normRepo] {
			return TrustPlaneCorpPrivate
		}
	} else if privateEstateCIOwners[normOrg] {
		return TrustPlaneCorpPrivate
	}
	return TrustPlaneCommunityOSS
}

// CanRunnerExecuteCIJob enforces fail-closed 2-plane CI routing. A corp-private
// job NEVER spills to a community-oss runner even when Plane 0 is saturated,
// and a community-oss runner MUST be ephemeral with sandbox="hanzo-vm".
func CanRunnerExecuteCIJob(spec CIRunIsolationSpec, runner RunnerDetail) (bool, string) {
	runnerPlane := strings.ToLower(strings.TrimSpace(runner.TrustPlane))
	sandbox := strings.ToLower(strings.TrimSpace(runner.Sandbox))
	if runnerPlane == "" {
		runnerPlane, sandbox = ClassifyRunnerPlane(runner.Labels, runner.Ephemeral)
	}
	jobPlane := ClassifyCIRunPlane(spec)

	if runnerPlane == TrustPlaneCommunityOSS {
		if jobPlane != TrustPlaneCommunityOSS {
			return false, "corp-private CI job cannot spill to community-oss runner"
		}
		if !runner.Ephemeral || sandbox != SandboxHanzoVM {
			return false, "community-oss runner requires ephemeral hanzo-vm sandbox"
		}
		return true, ""
	}
	if runnerPlane == TrustPlaneCorpPrivate {
		return true, ""
	}
	return false, "unknown runner trust plane"
}

// RequireCIQuorum reports whether a CI run executed on Plane-1 community
// runners requires 2-of-2 deterministic digest quorum (or verified TEE
// attestation) before promotion (true for release / open-research, false for
// non-release PR checks).
func RequireCIQuorum(workloadClass, promotionKind string) bool {
	kind := strings.ToLower(strings.TrimSpace(promotionKind))
	class := strings.ToLower(strings.TrimSpace(workloadClass))
	switch kind {
	case "release", "open-research":
		return true
	case "pr-check", "":
		return class == "open-research"
	default:
		return true
	}
}
