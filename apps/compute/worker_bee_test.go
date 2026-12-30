// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package compute

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestWorkerBeeClassifyJobPlaneFailClosed(t *testing.T) {
	cases := []struct {
		name string
		job  JobIsolationSpec
		want TrustPlane
	}{
		{
			name: "public_oss_ci_hanzoai_cloud",
			job: JobIsolationSpec{
				Org: "hanzo", Repo: "hanzoai/cloud", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCommunityOSS,
		},
		{
			name: "public_open_research_zooai",
			job: JobIsolationSpec{
				Org: "zooai", Repo: "zooai/zen-evals", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOpenResearch,
			},
			want: TrustPlaneCommunityOSS,
		},
		{
			name: "public_free_sandbox_community",
			job: JobIsolationSpec{
				Org: "community", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassFreeSandbox,
			},
			want: TrustPlaneCommunityOSS,
		},
		{
			name: "empty_visibility_fails_closed",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "private_visibility_pinned",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "private",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "repo_visibility_private_overrides_public_job",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "public",
				RepoVisibility: "private", HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "public_job_with_secrets_pinned",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "public",
				HasSecrets: true, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "corp_org_hanzo_inc_pinned_even_if_public",
			job: JobIsolationSpec{
				Org: "hanzo-inc", Repo: "hanzo-inc/cloud", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "corp_repo_hanzo_private_namespace_pinned",
			job: JobIsolationSpec{
				Org: "hanzo", Repo: "hanzo/prod-k8s", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "corp_repo_lux_private_namespace_pinned",
			job: JobIsolationSpec{
				Org: "lux", Repo: "lux/validator-ops", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "corp_repo_zoo_private_namespace_pinned",
			job: JobIsolationSpec{
				Org: "zoo", Repo: "zoo/private-weights", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOpenResearch,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "known_private_module_hanzoai_plans_pinned",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/plans", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "workload_class_outside_allowlist_pinned",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "public",
				HasSecrets: false, WorkloadClass: "prod-deploy",
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "empty_workload_class_pinned",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "public",
				HasSecrets: false, WorkloadClass: "",
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "explicit_corp_private_pin_honored",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
				RequestedPlane: TrustPlaneCorpPrivate,
			},
			want: TrustPlaneCorpPrivate,
		},
		{
			name: "confidential_label_pinned",
			job: JobIsolationSpec{
				Org: "hanzoai", Repo: "hanzoai/cloud", Visibility: "public",
				HasSecrets: false, WorkloadClass: WorkloadClassOSSCI,
				Confidentiality: ConfidentialityConfidential,
			},
			want: TrustPlaneCorpPrivate,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyJobPlane(tc.job); got != tc.want {
				t.Fatalf("ClassifyJobPlane(%+v) = %q, want %q", tc.job, got, tc.want)
			}
		})
	}
}

func TestWorkerBeeDispatchGateAndNoSpilloverWhenPlane0Saturated(t *testing.T) {
	publicOSSJob := JobIsolationSpec{
		Org:           "hanzo",
		Repo:          "hanzoai/cloud",
		Visibility:    "public",
		HasSecrets:    false,
		WorkloadClass: WorkloadClassOSSCI,
	}
	privateCorpJob := JobIsolationSpec{
		Org:           "hanzo-inc",
		Repo:          "hanzo-inc/cloud",
		Visibility:    "private",
		HasSecrets:    true,
		WorkloadClass: WorkloadClassOSSCI,
	}
	secretPublicJob := JobIsolationSpec{
		Org:           "hanzoai",
		Repo:          "hanzoai/cloud",
		Visibility:    "public",
		HasSecrets:    true,
		WorkloadClass: WorkloadClassOSSCI,
	}

	goodBee := WorkerIsolationProfile{
		WorkerID:        "bee-1",
		TrustPlane:      TrustPlaneCommunityOSS,
		Sandbox:         SandboxHanzoVM,
		HostMounts:      false,
		ZTAccess:        false,
		Transport:       "https",
		WorkloadClasses: []string{WorkloadClassOSSCI, WorkloadClassOpenResearch},
	}
	unisolatedBee := WorkerIsolationProfile{
		WorkerID:   "bee-docker",
		TrustPlane: TrustPlaneCommunityOSS,
		Sandbox:    "docker",
	}
	noSandboxBee := WorkerIsolationProfile{
		WorkerID:   "bee-bare",
		TrustPlane: TrustPlaneCommunityOSS,
		Sandbox:    "",
	}
	hostMountBee := WorkerIsolationProfile{
		WorkerID:   "bee-mounts",
		TrustPlane: TrustPlaneCommunityOSS,
		Sandbox:    SandboxHanzoVM,
		HostMounts: true,
	}
	ztBee := WorkerIsolationProfile{
		WorkerID:   "bee-zt",
		TrustPlane: TrustPlaneCommunityOSS,
		Sandbox:    SandboxHanzoVM,
		ZTAccess:   true,
	}
	ztTransportBee := WorkerIsolationProfile{
		WorkerID:   "bee-zt-net",
		TrustPlane: TrustPlaneCommunityOSS,
		Sandbox:    SandboxHanzoVM,
		Transport:  "zerotier",
	}
	wrongClassBee := WorkerIsolationProfile{
		WorkerID:        "bee-sandbox-only",
		TrustPlane:      TrustPlaneCommunityOSS,
		Sandbox:         SandboxHanzoVM,
		WorkloadClasses: []string{WorkloadClassFreeSandbox},
	}
	corpWorker := WorkerIsolationProfile{
		WorkerID:   "corp-fleet-01",
		TrustPlane: TrustPlaneCorpPrivate,
		Sandbox:    SandboxHanzoVM,
		ZTAccess:   true,
	}

	// 1. Valid OSS CI job dispatches cleanly to hanzo-vm community worker.
	if err := CheckDispatchToWorker(publicOSSJob, goodBee); err != nil {
		t.Fatalf("expected valid OSS CI dispatch to goodBee, got err: %v", err)
	}
	if !CanDispatchToWorker(publicOSSJob, goodBee) {
		t.Fatal("CanDispatchToWorker = false, want true")
	}

	// 2. Private job rejected from community worker — even when Plane 0 is saturated (zero corp workers).
	if err := CheckDispatchToWorker(privateCorpJob, goodBee); !errors.Is(err, ErrPlaneIsolationDenied) {
		t.Fatalf("private job on community worker err = %v, want ErrPlaneIsolationDenied", err)
	}
	if eligible := SelectEligibleWorkers(privateCorpJob, []WorkerIsolationProfile{goodBee}); len(eligible) != 0 {
		t.Fatalf("corp-private job spilled to community workers when Plane 0 saturated: %+v", eligible)
	}

	// 3. Secret-bearing public job rejected from community worker.
	if err := CheckDispatchToWorker(secretPublicJob, goodBee); !errors.Is(err, ErrPlaneIsolationDenied) {
		t.Fatalf("secret-bearing public job on community worker err = %v, want ErrPlaneIsolationDenied", err)
	}

	// 4. Unisolated / non-hanzo-vm / host-mount / .zt community workers rejected fail-closed.
	for _, bad := range []struct {
		w    WorkerIsolationProfile
		want error
	}{
		{unisolatedBee, ErrSandboxIsolationRequired},
		{noSandboxBee, ErrSandboxIsolationRequired},
		{hostMountBee, ErrSandboxIsolationRequired},
		{ztBee, ErrPlaneIsolationDenied},
		{ztTransportBee, ErrPlaneIsolationDenied},
		{wrongClassBee, ErrPlaneIsolationDenied},
		{WorkerIsolationProfile{WorkerID: "bee-unknown-plane", Sandbox: SandboxHanzoVM}, ErrPlaneIsolationDenied},
	} {
		err := CheckDispatchToWorker(publicOSSJob, bad.w)
		if !errors.Is(err, bad.want) {
			t.Errorf("worker %s err = %v, want %v", bad.w.WorkerID, err, bad.want)
		}
	}

	// 5. Plane-0 corp worker can execute private corp job.
	if err := CheckDispatchToWorker(privateCorpJob, corpWorker); err != nil {
		t.Fatalf("corp worker should accept corp-private job, got: %v", err)
	}
}

func TestScopedCommunityLeaseTTLAndSecretStripping(t *testing.T) {
	now := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	job := JobIsolationSpec{
		Org:           "hanzo",
		Repo:          "hanzoai/cloud",
		Visibility:    "public",
		HasSecrets:    false,
		WorkloadClass: WorkloadClassOSSCI,
	}
	bee := WorkerIsolationProfile{
		WorkerID:   "bee-1",
		TrustPlane: TrustPlaneCommunityOSS,
		Sandbox:    SandboxHanzoVM,
		Transport:  "pq-zap",
	}

	lease, err := BuildScopedCommunityLease(ScopedLeaseRequest{
		Job:          job,
		Worker:       bee,
		JobID:        "oss-ci-100",
		RunID:        "run-100",
		FencingToken: 7,
		LeaseKey:     "/hanzo/ha/compute/orgs/hanzo/jobs/oss-ci-100:bee:bee-1",
		TTL:          15 * time.Minute,
		CloneURL:     "https://token:supersecret@github.com/hanzoai/cloud.git",
		Ref:          "refs/pull/42/head",
		CommitSHA:    strings.Repeat("a", 40),
		ArtifactsURL: "https://uploads.hanzo.ai/presigned/artifacts/oss-ci-100?sig=ok",
		LogsURL:      "https://uploads.hanzo.ai/presigned/logs/oss-ci-100?sig=ok",
		Env: map[string]string{
			"CI":                      "true",
			"GO_VERSION":              "1.26",
			"HANZO_KMS_TOKEN":         "kms-secret",
			"AWS_SECRET_ACCESS_KEY":   "aws-secret",
			"KUBECONFIG":              "/etc/rancher/k3s/k3s.yaml",
			"IAM_CLIENT_SECRET":       "iam-secret",
			"DATABASE_URL":            "postgres://prod",
			"INTERNAL_ENDPOINT":       "https://visor.hanzo.zt/v1",
			"PRIVATE_SIGNING_KEY":     "-----BEGIN PRIVATE KEY-----",
			"SAFE_PUBLIC_FLAG":        "1",
		},
	}, now)
	if err != nil {
		t.Fatalf("BuildScopedCommunityLease: %v", err)
	}
	if lease.LeaseTTLSeconds != 900 {
		t.Fatalf("LeaseTTLSeconds = %d, want 900", lease.LeaseTTLSeconds)
	}
	if lease.Repo == nil || !lease.Repo.ReadOnly {
		t.Fatalf("expected read_only repo descriptor, got %+v", lease.Repo)
	}
	if lease.Repo.CloneURL != "https://github.com/hanzoai/cloud.git" {
		t.Fatalf("credentials not stripped from clone_url: %q", lease.Repo.CloneURL)
	}
	if lease.SandboxPolicy.Runtime != SandboxHanzoVM || !lease.SandboxPolicy.Ephemeral ||
		lease.SandboxPolicy.HostMounts || !lease.SandboxPolicy.WipeOnExit || lease.SandboxPolicy.ZTAccess {
		t.Fatalf("unexpected sandbox_policy: %+v", lease.SandboxPolicy)
	}
	if lease.Env["CI"] != "true" || lease.Env["GO_VERSION"] != "1.26" || lease.Env["SAFE_PUBLIC_FLAG"] != "1" {
		t.Fatalf("safe public env vars dropped: %+v", lease.Env)
	}
	for _, forbidden := range []string{
		"HANZO_KMS_TOKEN", "AWS_SECRET_ACCESS_KEY", "KUBECONFIG",
		"IAM_CLIENT_SECRET", "DATABASE_URL", "INTERNAL_ENDPOINT", "PRIVATE_SIGNING_KEY",
	} {
		if _, leaked := lease.Env[forbidden]; leaked {
			t.Fatalf("secret/internal env var %q leaked into scoped community lease!", forbidden)
		}
	}

	// Lease > 15m MUST fail closed.
	if _, err := BuildScopedCommunityLease(ScopedLeaseRequest{
		Job: job, Worker: bee, JobID: "oss-ci-101", TTL: 16 * time.Minute,
	}, now); !errors.Is(err, ErrCommunityLeaseInvalid) {
		t.Fatalf("TTL > 15m err = %v, want ErrCommunityLeaseInvalid", err)
	}

	// Internal .zt / cluster / RFC1918 / http URLs MUST fail closed.
	for _, badURL := range []string{
		"https://git.hanzo.zt/hanzoai/cloud.git",
		"https://forge.ci.svc.cluster.local/hanzoai/cloud.git",
		"https://10.0.0.5/hanzoai/cloud.git",
		"https://100.64.1.2/hanzoai/cloud.git",
		"https://127.0.0.1/hanzoai/cloud.git",
		"http://github.com/hanzoai/cloud.git",
	} {
		if _, err := BuildScopedCommunityLease(ScopedLeaseRequest{
			Job: job, Worker: bee, JobID: "oss-ci-102", CloneURL: badURL,
		}, now); !errors.Is(err, ErrCommunityLeaseInvalid) {
			t.Errorf("bad clone_url %q err = %v, want ErrCommunityLeaseInvalid", badURL, err)
		}
		if _, err := BuildScopedCommunityLease(ScopedLeaseRequest{
			Job: job, Worker: bee, JobID: "oss-ci-103", ArtifactsURL: badURL,
		}, now); !errors.Is(err, ErrCommunityLeaseInvalid) {
			t.Errorf("bad artifacts_url %q err = %v, want ErrCommunityLeaseInvalid", badURL, err)
		}
	}
}

func makeSignedTestReceipt(t *testing.T, signer *ComputeReceiptSigner, jobID, workerID string, token uint64, outputJSON string) ComputeReceiptEnvelope {
	t.Helper()
	now := time.Date(2026, 12, 30, 8, 15, 0, 0, time.UTC)
	jl := JobLease{
		Org:          "hanzo",
		JobID:        jobID,
		RunID:        jobID,
		WorkerID:     workerID,
		Attempt:      1,
		State:        JobLeaseCompleted,
		FencingToken: token,
		LeaseKey:     "/hanzo/ha/compute/orgs/hanzo/jobs/" + communityLeaseJobID(jobID, workerID),
		CompletedAt:  now,
		ResultDigest: ComputeSHA3Commitment([]byte(outputJSON)),
	}
	env := buildJobCompleteReceipt("test-verifier", jl, 1200, 1.2, []byte(outputJSON))
	signed, _, err := signer.Emit(context.Background(), env)
	if err != nil {
		t.Fatalf("signer.Emit: %v", err)
	}
	return signed
}

func TestWorkerBeeQuorumVerificationMatrix(t *testing.T) {
	signer, err := NewComputeReceiptSigner(nil, "quorum-test-signer")
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, err := NewComputeReceiptSigner(nil, "rogue-signer")
	if err != nil {
		t.Fatal(err)
	}

	// 1. RequireQuorum rules.
	if RequireQuorum(WorkloadClassOSSCI, PromotionPRCheck) {
		t.Fatal("non-release PR check should allow single-run")
	}
	if !RequireQuorum(WorkloadClassOSSCI, PromotionRelease) {
		t.Fatal("release promotion must require quorum")
	}
	if !RequireQuorum(WorkloadClassOpenResearch, "") {
		t.Fatal("open-research must require quorum")
	}
	if !RequireQuorum(WorkloadClassOSSCI, "unknown-promotion") {
		t.Fatal("unknown promotion kind must fail closed to requiring quorum")
	}

	// 2. Non-release PR check passes with single verified receipt.
	rPR := makeSignedTestReceipt(t, signer, "pr-1", "bee-1", 1, `{"exit_code":0,"tests":42}`)
	dec, err := VerifyQuorum(QuorumRequest{
		JobID:            "pr-1",
		WorkloadClass:    WorkloadClassOSSCI,
		PromotionKind:    PromotionPRCheck,
		TrustedPublicKey: signer.PublicKey(),
		Submissions:      []QuorumSubmission{{Receipt: rPR}},
	})
	if err != nil || !dec.Promotable || !dec.PoAICreditEligible || dec.Mode != "single-run" {
		t.Fatalf("PR single-run failed: dec=%+v err=%v", dec, err)
	}

	// 3. Release promotion with 1-of-2 non-TEE worker fails closed.
	rRel1 := makeSignedTestReceipt(t, signer, "rel-1", "bee-1", 1, `{"artifact":"sha256:abc"}`)
	dec, err = VerifyQuorum(QuorumRequest{
		JobID:            "rel-1",
		WorkloadClass:    WorkloadClassOSSCI,
		PromotionKind:    PromotionRelease,
		TrustedPublicKey: signer.PublicKey(),
		Submissions:      []QuorumSubmission{{Receipt: rRel1}},
	})
	if !errors.Is(err, ErrQuorumInsufficientWorkers) || dec.Promotable || dec.PoAICreditEligible {
		t.Fatalf("1-of-2 release should fail closed: dec=%+v err=%v", dec, err)
	}

	// 4. Same worker submitting twice MUST NOT pass 2-of-2 quorum.
	rRel1Dup := makeSignedTestReceipt(t, signer, "rel-1", "bee-1", 2, `{"artifact":"sha256:abc"}`)
	dec, err = VerifyQuorum(QuorumRequest{
		JobID:            "rel-1",
		WorkloadClass:    WorkloadClassOSSCI,
		PromotionKind:    PromotionRelease,
		TrustedPublicKey: signer.PublicKey(),
		Submissions: []QuorumSubmission{
			{Receipt: rRel1},
			{Receipt: rRel1Dup},
		},
	})
	if !errors.Is(err, ErrQuorumInsufficientWorkers) || dec.Promotable || len(dec.DistinctWorkers) != 1 {
		t.Fatalf("same-worker self-quorum must fail closed: dec=%+v err=%v", dec, err)
	}

	// 5. 2-of-2 independent workers with matching digest + valid ML-DSA-65 PASS.
	rRel2 := makeSignedTestReceipt(t, signer, "rel-1", "bee-2", 1, `{"artifact":"sha256:abc"}`)
	dec, err = VerifyQuorum(QuorumRequest{
		JobID:            "rel-1",
		WorkloadClass:    WorkloadClassOSSCI,
		PromotionKind:    PromotionRelease,
		TrustedPublicKey: signer.PublicKey(),
		Submissions: []QuorumSubmission{
			{Receipt: rRel1},
			{Receipt: rRel2},
		},
	})
	if err != nil || !dec.Promotable || !dec.PoAICreditEligible || dec.Mode != "quorum-2-of-2" ||
		!slices.Equal(dec.DistinctWorkers, []string{"bee-1", "bee-2"}) {
		t.Fatalf("2-of-2 matching quorum should pass: dec=%+v err=%v", dec, err)
	}

	// 6. 2-of-2 digest mismatch MUST fail closed with ErrQuorumDigestMismatch.
	rRelBad := makeSignedTestReceipt(t, signer, "rel-1", "bee-3", 1, `{"artifact":"sha256:TAMPERED"}`)
	dec, err = VerifyQuorum(QuorumRequest{
		JobID:            "rel-1",
		WorkloadClass:    WorkloadClassOSSCI,
		PromotionKind:    PromotionRelease,
		TrustedPublicKey: signer.PublicKey(),
		Submissions: []QuorumSubmission{
			{Receipt: rRel1},
			{Receipt: rRelBad},
		},
	})
	if !errors.Is(err, ErrQuorumDigestMismatch) || dec.Promotable || dec.PoAICreditEligible {
		t.Fatalf("digest mismatch must fail closed: dec=%+v err=%v", dec, err)
	}

	// 7. Forged / untrusted ML-DSA-65 signature MUST fail closed.
	rRogue := makeSignedTestReceipt(t, otherSigner, "rel-1", "bee-rogue", 1, `{"artifact":"sha256:abc"}`)
	if _, err := VerifyQuorum(QuorumRequest{
		JobID:            "rel-1",
		WorkloadClass:    WorkloadClassOSSCI,
		PromotionKind:    PromotionRelease,
		TrustedPublicKey: signer.PublicKey(),
		Submissions: []QuorumSubmission{
			{Receipt: rRel1},
			{Receipt: rRogue},
		},
	}); !errors.Is(err, ErrQuorumInvalidReceipt) {
		t.Fatalf("rogue ML-DSA-65 receipt err = %v, want ErrQuorumInvalidReceipt", err)
	}

	// 8. Verified TEE single-run pass (confidential-cc and confidential-tee-io) AND unverified TEE fail-closed.
	for _, tier := range []string{"confidential-cc", "confidential-tee-io"} {
		rTEE := makeSignedTestReceipt(t, signer, "research-1", "tee-bee-1", 1, `{"score":0.95}`)
		dec, err = VerifyQuorum(QuorumRequest{
			JobID:            "research-1",
			WorkloadClass:    WorkloadClassOpenResearch,
			PromotionKind:    PromotionOpenResearch,
			TrustedPublicKey: signer.PublicKey(),
			Submissions: []QuorumSubmission{{
				Receipt:          rTEE,
				TeeTier:          tier,
				AttestationReady: true,
			}},
		})
		if err != nil || !dec.Promotable || !dec.PoAICreditEligible || dec.Mode != "tee-attested" {
			t.Fatalf("verified TEE (%s) single-run should pass: dec=%+v err=%v", tier, dec, err)
		}
		// Unverified quote (AttestationReady=false) MUST fail closed!
		dec, err = VerifyQuorum(QuorumRequest{
			JobID:            "research-1",
			WorkloadClass:    WorkloadClassOpenResearch,
			PromotionKind:    PromotionOpenResearch,
			TrustedPublicKey: signer.PublicKey(),
			Submissions: []QuorumSubmission{{
				Receipt:          rTEE,
				TeeTier:          tier,
				AttestationReady: false,
			}},
		})
		if !errors.Is(err, ErrQuorumInsufficientWorkers) || dec.Promotable {
			t.Fatalf("unverified TEE (%s) must fail closed: dec=%+v err=%v", tier, dec, err)
		}
	}

	// Nil trusted public key MUST fail closed.
	if _, err := VerifyQuorum(QuorumRequest{
		JobID:            "pr-1",
		WorkloadClass:    WorkloadClassOSSCI,
		PromotionKind:    PromotionPRCheck,
		TrustedPublicKey: (*mldsa.PublicKey)(nil),
		Submissions:      []QuorumSubmission{{Receipt: rPR}},
	}); !errors.Is(err, ErrQuorumInvalidReceipt) {
		t.Fatalf("nil trusted pubkey err = %v, want ErrQuorumInvalidReceipt", err)
	}
}

func mountWorkerBeeHTTPApp(t *testing.T, clock func() time.Time) (*zip.App, *ComputeReceiptSigner) {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("COMPUTE_URL", "http://127.0.0.1:1")
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	b := cloud.NewBase(cloud.Deps{}, "visor")
	stores := cloud.NewOrgStore[*computeStore](b, "compute", openComputeStore)
	leases := NewQuasarLeaseAuthority(nil, "worker-bee-test", clock)
	signer, err := NewComputeReceiptSigner(nil, "worker-bee-signer")
	if err != nil {
		t.Fatalf("NewComputeReceiptSigner: %v", err)
	}
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			backend:      newComputeBackend(stores, nil),
			store:        stores,
			bill:         cloud.NewMeter(cloud.Deps{}, "compute"),
			reservations: cloud.NewOrgStore[*reservationStore](b, "compute", openReservationStore),
			leases:       leases,
			receipts:     signer,
			quorum:       newCommunityQuorumTracker(),
			clock:        clock,
		},
	}
	t.Cleanup(func() {
		_ = s.State.store.CloseAll()
		_ = s.State.reservations.CloseAll()
	})
	o := ops{s}
	g := app.Group("/v1/compute")
	g.Post("/worker-bees/claim", o.claimCommunityWork)
	g.Post("/worker-bees/receipts", o.submitCommunityReceipt)
	g.Post("/worker-bees/quorum/verify", o.verifyCommunityQuorum)
	mountGPURoutes(app, o)
	return app, signer
}

func doWorkerBeeJSON(t *testing.T, app *zip.App, method, path, org, user string, payload any) (int, []byte) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Org-Id", org)
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-User-Email", user+"@example.com")
	resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp.StatusCode, out.Bytes()
}

func TestWorkerBeeHTTPFlowAndGPUBoundaryEnforcement(t *testing.T) {
	now := time.Date(2026, 12, 30, 8, 30, 0, 0, time.UTC)
	app, signer := mountWorkerBeeHTTPApp(t, func() time.Time { return now })

	// 1. Private corp job rejected with 403.
	code, _ := doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/claim", "hanzo", "bee-1", map[string]any{
		"job_id": "priv-1", "worker_id": "bee-1", "sandbox": "hanzo-vm",
		"org": "hanzo-inc", "repo": "hanzo-inc/cloud", "visibility": "private",
		"workload_class": "oss-ci",
	})
	if code != http.StatusForbidden {
		t.Fatalf("private job claim status = %d, want 403", code)
	}

	// 2. Secret-bearing public job rejected with 403.
	code, _ = doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/claim", "hanzo", "bee-1", map[string]any{
		"job_id": "sec-1", "worker_id": "bee-1", "sandbox": "hanzo-vm",
		"org": "hanzo", "repo": "hanzoai/cloud", "visibility": "public",
		"has_secrets": true, "workload_class": "oss-ci",
	})
	if code != http.StatusForbidden {
		t.Fatalf("secret-bearing public job claim status = %d, want 403", code)
	}

	// 3. Unisolated non-hanzo-vm worker rejected with 403.
	code, _ = doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/claim", "hanzo", "bee-1", map[string]any{
		"job_id": "oss-1", "worker_id": "bee-1", "sandbox": "docker",
		"org": "hanzo", "repo": "hanzoai/cloud", "visibility": "public",
		"workload_class": "oss-ci",
	})
	if code != http.StatusForbidden {
		t.Fatalf("non-hanzo-vm worker claim status = %d, want 403", code)
	}

	// 4. Lease > 15m rejected with 400.
	code, _ = doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/claim", "hanzo", "bee-1", map[string]any{
		"job_id": "oss-1", "worker_id": "bee-1", "sandbox": "hanzo-vm",
		"org": "hanzo", "repo": "hanzoai/cloud", "visibility": "public",
		"workload_class": "oss-ci", "lease_seconds": 901,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("lease > 15m status = %d, want 400", code)
	}

	// 5. Two independent hanzo-vm bees claim & complete a release job -> 2-of-2 quorum met!
	var token1, token2 uint64
	for i, bee := range []string{"bee-1", "bee-2"} {
		code, raw := doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/claim", "hanzo", bee, map[string]any{
			"job_id": "rel-42", "worker_id": bee, "sandbox": "hanzo-vm",
			"org": "hanzo", "repo": "hanzoai/cloud", "visibility": "public",
			"workload_class": "oss-ci", "promotion_kind": "release",
			"clone_url":     "https://user:leak@github.com/hanzoai/cloud.git",
			"ref":           "v1.0.0",
			"artifacts_url": "https://uploads.hanzo.ai/artifacts/rel-42",
			"logs_url":      "https://uploads.hanzo.ai/logs/rel-42",
			"env":           map[string]string{"CI": "true", "KMS_SECRET": "nope"},
			"lease_seconds": 600,
		})
		if code != http.StatusOK {
			t.Fatalf("claim %s status = %d body = %s", bee, code, string(raw))
		}
		var out communityClaimOut
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if out.Lease.LeaseTTLSeconds > 900 || !out.QuorumRequired {
			t.Fatalf("unexpected claim out: %+v", out)
		}
		if out.Lease.Repo == nil || !out.Lease.Repo.ReadOnly || strings.Contains(out.Lease.Repo.CloneURL, "leak") {
			t.Fatalf("repo descriptor not sanitized: %+v", out.Lease.Repo)
		}
		if _, leaked := out.Lease.Env["KMS_SECRET"]; leaked {
			t.Fatalf("KMS_SECRET leaked into HTTP claim lease: %+v", out.Lease.Env)
		}
		if out.Receipt == nil || out.Receipt.VerifyMLDSA65(signer.PublicKey()) != nil {
			t.Fatalf("claim receipt missing or invalid ML-DSA-65 signature")
		}
		if i == 0 {
			token1 = out.Lease.FencingToken
		} else {
			token2 = out.Lease.FencingToken
		}
	}

	// Bee 1 submits -> 1-of-2 pending (NOT promotable yet).
	code, raw1 := doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/receipts", "hanzo", "bee-1", map[string]any{
		"job_id": "rel-42", "worker_id": "bee-1", "fencing_token": token1,
		"status": "succeeded", "result": map[string]any{"digest": "sha256:deadbeef"},
		"workload_class": "oss-ci", "promotion_kind": "release",
	})
	if code != http.StatusOK {
		t.Fatalf("bee-1 receipt status = %d body = %s", code, string(raw1))
	}
	var rcpt1 communityReceiptOut
	if err := json.Unmarshal(raw1, &rcpt1); err != nil {
		t.Fatal(err)
	}
	if rcpt1.Quorum.Promotable || rcpt1.Quorum.PoAICreditEligible {
		t.Fatalf("1-of-2 release must not be promotable: %+v", rcpt1.Quorum)
	}

	// Bee 2 submits matching output -> 2-of-2 quorum met!
	code, raw2 := doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/receipts", "hanzo", "bee-2", map[string]any{
		"job_id": "rel-42", "worker_id": "bee-2", "fencing_token": token2,
		"status": "succeeded", "result": map[string]any{"digest": "sha256:deadbeef"},
		"workload_class": "oss-ci", "promotion_kind": "release",
	})
	if code != http.StatusOK {
		t.Fatalf("bee-2 receipt status = %d body = %s", code, string(raw2))
	}
	var rcpt2 communityReceiptOut
	if err := json.Unmarshal(raw2, &rcpt2); err != nil {
		t.Fatal(err)
	}
	if !rcpt2.Quorum.Promotable || !rcpt2.Quorum.PoAICreditEligible || rcpt2.Quorum.Mode != "quorum-2-of-2" {
		t.Fatalf("2-of-2 release should promote: %+v", rcpt2.Quorum)
	}

	// Offline verify endpoint confirms 2-of-2 quorum.
	code, rawV := doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/quorum/verify", "hanzo", "ci-gate", map[string]any{
		"job_id": "rel-42", "workload_class": "oss-ci", "promotion_kind": "release",
		"submissions": []QuorumSubmission{
			{Receipt: rcpt1.Receipt},
			{Receipt: rcpt2.Receipt},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("quorum/verify status = %d body = %s", code, string(rawV))
	}
	var verified QuorumDecision
	if err := json.Unmarshal(rawV, &verified); err != nil {
		t.Fatal(err)
	}
	if !verified.Promotable || verified.Mode != "quorum-2-of-2" {
		t.Fatalf("quorum/verify unexpected decision: %+v", verified)
	}

	// 6. Community worker attempting to claim a corp-private GPU queue job via /v1/gpus/queue/:id/claim is rejected 403.
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {{
			Execution: tasks.ExecutionRef{WorkflowId: "gpu-priv-1", RunId: "gpu-priv-1"},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: "gpu",
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}},
	})
	code, _ = doWorkerBeeJSON(t, app, http.MethodPost, "/v1/gpus/queue/gpu-priv-1/claim", "hanzo", "bee-1", map[string]any{
		"worker_id": "bee-1", "trust_plane": "community-oss", "sandbox": "hanzo-vm",
	})
	if code != http.StatusForbidden {
		t.Fatalf("community worker claiming /v1/gpus/queue job status = %d, want 403", code)
	}
}

func TestWorkerBeeConcurrentQuorumRace(t *testing.T) {
	now := time.Date(2026, 12, 30, 8, 45, 0, 0, time.UTC)
	app, _ := mountWorkerBeeHTTPApp(t, func() time.Time { return now })

	const workers = 8
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		promoted   int
		errs       []string
	)
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			bee := fmt.Sprintf("bee-%d", idx)
			code, raw := doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/claim", "hanzo", bee, map[string]any{
				"job_id": "race-open-research-1", "worker_id": bee, "sandbox": "hanzo-vm",
				"org": "zooai", "repo": "zooai/zen-evals", "visibility": "public",
				"workload_class": "open-research", "promotion_kind": "open-research",
				"lease_seconds": 300,
			})
			if code != http.StatusOK {
				mu.Lock()
				errs = append(errs, fmt.Sprintf("claim %s: %d %s", bee, code, string(raw)))
				mu.Unlock()
				return
			}
			var claim communityClaimOut
			if err := json.Unmarshal(raw, &claim); err != nil {
				mu.Lock()
				errs = append(errs, err.Error())
				mu.Unlock()
				return
			}
			code, raw = doWorkerBeeJSON(t, app, http.MethodPost, "/v1/compute/worker-bees/receipts", "hanzo", bee, map[string]any{
				"job_id": "race-open-research-1", "worker_id": bee, "fencing_token": claim.Lease.FencingToken,
				"status": "succeeded", "result": map[string]any{"loss": 0.42},
				"workload_class": "open-research", "promotion_kind": "open-research",
			})
			if code != http.StatusOK {
				mu.Lock()
				errs = append(errs, fmt.Sprintf("receipt %s: %d %s", bee, code, string(raw)))
				mu.Unlock()
				return
			}
			var rcpt communityReceiptOut
			if err := json.Unmarshal(raw, &rcpt); err == nil && rcpt.Quorum.Promotable {
				mu.Lock()
				promoted++
				mu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("concurrent worker-bee errors: %v", errs)
	}
	// First worker is 1-of-2 pending; all subsequent 7 workers see >=2-of-2 promoted.
	if promoted != workers-1 {
		t.Fatalf("promoted count = %d, want %d (first worker pending, remaining %d meet >=2-of-2)", promoted, workers-1, workers-1)
	}
}

func TestByoWorkerIsolationProfileRoundTrip(t *testing.T) {
	w := byoWorker{
		ID:              "bee-home-01",
		Hostname:        "bee-home-01",
		Provider:        "byo",
		Status:          "online",
		TrustPlane:      string(TrustPlaneCommunityOSS),
		Sandbox:         SandboxHanzoVM,
		WorkloadClasses: []string{WorkloadClassOSSCI},
	}
	prof := w.IsolationProfile()
	if prof.TrustPlane != TrustPlaneCommunityOSS || prof.Sandbox != SandboxHanzoVM {
		t.Fatalf("unexpected IsolationProfile: %+v", prof)
	}
	u := byoUnit(w)
	if u.Spec == nil || u.Spec.TrustPlane != string(TrustPlaneCommunityOSS) || u.Spec.Sandbox != SandboxHanzoVM {
		t.Fatalf("byoUnit dropped trust_plane/sandbox: %+v", u.Spec)
	}
}
