// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ci

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/factory"
)

func TestCIRunnerPlaneClassificationAndFailClosedRouting(t *testing.T) {
	// 1. Runner classification from labels + ephemeral posture.
	if plane, sandbox := ClassifyRunnerPlane([]string{"self-hosted", "linux", "hanzo-vm"}, true); plane != TrustPlaneCorpPrivate || sandbox != SandboxHanzoVM {
		t.Fatalf("default runner = (%q, %q), want (corp-private, hanzo-vm)", plane, sandbox)
	}
	if plane, sandbox := ClassifyRunnerPlane([]string{"community-oss", "hanzo-vm"}, true); plane != TrustPlaneCommunityOSS || sandbox != SandboxHanzoVM {
		t.Fatalf("ephemeral community bee = (%q, %q), want (community-oss, hanzo-vm)", plane, sandbox)
	}
	// Non-ephemeral community runner MUST NOT claim hanzo-vm isolation.
	if plane, sandbox := ClassifyRunnerPlane([]string{"community-oss", "hanzo-vm"}, false); plane != TrustPlaneCommunityOSS || sandbox != "" {
		t.Fatalf("non-ephemeral community bee = (%q, %q), want (community-oss, \"\")", plane, sandbox)
	}

	// 2. CI run plane classification & dispatch boundaries.
	beeRunner := RunnerDetail{
		ID: 1, Name: "bee-1", Online: true, Ephemeral: true,
		Labels: []string{"community-oss", "hanzo-vm"},
	}
	nonEphemeralBee := RunnerDetail{
		ID: 2, Name: "bee-sticky", Online: true, Ephemeral: false,
		Labels: []string{"community-oss", "hanzo-vm"},
	}
	unisolatedBee := RunnerDetail{
		ID: 3, Name: "bee-docker", Online: true, Ephemeral: true,
		Labels: []string{"community-oss", "docker"},
	}
	corpRunner := RunnerDetail{
		ID: 4, Name: "corp-1", Online: true, Ephemeral: true,
		Labels: []string{"self-hosted", "linux"},
	}

	publicOSS := CIRunIsolationSpec{
		Org: "hanzo", Repo: "hanzoai/cloud", Visibility: "public",
		HasSecrets: false, WorkloadClass: "oss-ci", PromotionKind: "pr-check",
	}
	privateCorp := CIRunIsolationSpec{
		Org: "hanzo-inc", Repo: "hanzo-inc/cloud", Visibility: "private",
		HasSecrets: true, WorkloadClass: "oss-ci",
	}
	secretPublic := CIRunIsolationSpec{
		Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "public",
		HasSecrets: true, WorkloadClass: "oss-ci",
	}

	if ok, reason := CanRunnerExecuteCIJob(publicOSS, beeRunner); !ok {
		t.Fatalf("public OSS CI rejected from ephemeral hanzo-vm bee: %s", reason)
	}
	if ok, _ := CanRunnerExecuteCIJob(privateCorp, beeRunner); ok {
		t.Fatal("private corp CI job must NEVER spill to community-oss runner")
	}
	if ok, _ := CanRunnerExecuteCIJob(secretPublic, beeRunner); ok {
		t.Fatal("secret-bearing public CI job must NEVER dispatch to community-oss runner")
	}
	if ok, _ := CanRunnerExecuteCIJob(publicOSS, nonEphemeralBee); ok {
		t.Fatal("non-ephemeral community runner must be rejected fail-closed")
	}
	if ok, _ := CanRunnerExecuteCIJob(publicOSS, unisolatedBee); ok {
		t.Fatal("non-hanzo-vm community runner must be rejected fail-closed")
	}
	if ok, reason := CanRunnerExecuteCIJob(privateCorp, corpRunner); !ok {
		t.Fatalf("corp runner should accept corp-private CI job: %s", reason)
	}

	// 3. Quorum rules.
	if RequireCIQuorum("oss-ci", "pr-check") {
		t.Fatal("non-release PR check should allow single-run")
	}
	if !RequireCIQuorum("oss-ci", "release") {
		t.Fatal("release promotion must require 2-of-2 quorum")
	}
	if !RequireCIQuorum("open-research", "") {
		t.Fatal("open-research must require 2-of-2 quorum")
	}
}

func TestCIRunnersEndpointSurfacesAndFiltersTrustPlane(t *testing.T) {
	fc := newMockFactoryAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 2,
			"runners": []map[string]any{
				{
					"id": 10, "name": "corp-runner-1", "status": "online", "busy": false, "ephemeral": true,
					"labels": []map[string]any{{"name": "self-hosted"}, {"name": "linux"}},
				},
				{
					"id": 11, "name": "bee-runner-1", "status": "online", "busy": false, "ephemeral": true,
					"labels": []map[string]any{{"name": "community-oss"}, {"name": "hanzo-vm"}},
				},
			},
		})
	})

	app := testCIApp(t, state{
		now:         time.Now,
		dialFactory: func(context.Context) (*factory.Client, error) { return fc, nil },
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/ci/runners?plane=community-oss", nil)
	req.Header.Set("X-Org-Id", "hanzo")
	req.Header.Set("X-User-Id", "u-1")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("GET /v1/ci/runners: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out RunnersResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Runners) != 1 || out.Runners[0].Name != "bee-runner-1" ||
		out.Runners[0].TrustPlane != TrustPlaneCommunityOSS || out.Runners[0].Sandbox != SandboxHanzoVM {
		t.Fatalf("unexpected filtered runners: %+v (fetched %v)", out.Runners, out.FetchedAt.Format(time.RFC3339))
	}
}
