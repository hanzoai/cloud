// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// worker_bee.go implements strict Plane-0 (corp-private) vs Plane-1 (community-oss)
// worker-bee isolation, fail-closed job routing, <=15m secret-stripped scoped leases,
// and FIPS 204 ML-DSA-65 2-of-2 deterministic digest quorum verification.
package compute

import (
	"cmp"
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"zap-proto.io/zip"
)

// TrustPlane identifies the hard trust boundary separating corporate/production
// compute (Plane 0) from untrusted community worker bees (Plane 1).
type TrustPlane string

const (
	// TrustPlaneCorpPrivate is Plane 0: IAM-attested corporate and production
	// fleet nodes on the internal .zt fabric with access to private repos,
	// KMS secrets, and production clusters.
	TrustPlaneCorpPrivate TrustPlane = "corp-private"
	// TrustPlaneCommunityOSS is Plane 1: untrusted community hanzod worker bees
	// connecting outbound-only over HTTPS/PQ-ZAP with zero .zt fabric access
	// and zero prod IAM, KMS, or kubeconfig material.
	TrustPlaneCommunityOSS TrustPlane = "community-oss"
)

const (
	// SandboxHanzoVM is the mandatory ephemeral microVM isolation runtime
	// required for Plane-1 community worker bees (no host mounts, wiped on exit).
	SandboxHanzoVM = "hanzo-vm"

	// WorkloadClassOSSCI covers public open-source continuous integration jobs.
	WorkloadClassOSSCI = "oss-ci"
	// WorkloadClassOpenResearch covers public, reproducible open research runs.
	WorkloadClassOpenResearch = "open-research"
	// WorkloadClassFreeSandbox covers public, secret-free community sandbox runs.
	WorkloadClassFreeSandbox = "free-sandbox"

	// PromotionPRCheck allows a single verified run for non-release PR checks.
	PromotionPRCheck = "pr-check"
	// PromotionRelease requires 2-of-2 deterministic digest quorum (or verified TEE)
	// before release promotion or PoAI credit.
	PromotionRelease = "release"
	// PromotionOpenResearch requires 2-of-2 deterministic digest quorum (or verified TEE)
	// before open-research result promotion or PoAI credit.
	PromotionOpenResearch = "open-research"

	// MaxCommunityLeaseTTL is the hard upper bound (15m) on a Plane-1 scoped lease
	// and its pre-signed artifact/log upload targets.
	MaxCommunityLeaseTTL = 15 * time.Minute
	// DefaultCommunityLeaseTTL is the default scoped lease TTL when omitted.
	DefaultCommunityLeaseTTL = 10 * time.Minute
)

var (
	// ErrPlaneIsolationDenied indicates a fail-closed trust-plane routing violation.
	ErrPlaneIsolationDenied = errors.New("compute: trust-plane isolation denied")
	// ErrSandboxIsolationRequired indicates a Plane-1 worker lacks hanzo-vm isolation.
	ErrSandboxIsolationRequired = errors.New("compute: community-oss worker requires ephemeral hanzo-vm sandbox")
	// ErrCommunityLeaseInvalid indicates a scoped community lease violated TTL, URL, or secret-stripping invariants.
	ErrCommunityLeaseInvalid = errors.New("compute: invalid scoped community lease")
	// ErrQuorumDigestMismatch indicates two verified worker receipts disagreed on output_commitment.
	ErrQuorumDigestMismatch = errors.New("compute: deterministic digest quorum mismatch")
	// ErrQuorumInsufficientWorkers indicates fewer than 2 distinct verified workers matched without TEE exemption.
	ErrQuorumInsufficientWorkers = errors.New("compute: 2-of-2 independent worker quorum not met")
	// ErrQuorumInvalidReceipt indicates a missing, malformed, or cryptographically invalid receipt.
	ErrQuorumInvalidReceipt = errors.New("compute: invalid quorum receipt")
)

// ParseTrustPlane normalizes a raw trust-plane string. Returns ("", false) for
// unknown or empty values so callers can fail closed.
func ParseTrustPlane(raw string) (TrustPlane, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(TrustPlaneCorpPrivate), "plane-0", "plane0":
		return TrustPlaneCorpPrivate, true
	case string(TrustPlaneCommunityOSS), "plane-1", "plane1":
		return TrustPlaneCommunityOSS, true
	default:
		return "", false
	}
}

// IsCommunityWorkloadClass reports whether raw is in the closed Plane-1 allowlist:
// {oss-ci, open-research, free-sandbox}.
func IsCommunityWorkloadClass(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case WorkloadClassOSSCI, WorkloadClassOpenResearch, WorkloadClassFreeSandbox:
		return true
	default:
		return false
	}
}

// alwaysPrivateCorpOrgs are corporate namespaces that MUST NEVER dispatch to
// Plane-1 community workers even if mislabeled as public.
var alwaysPrivateCorpOrgs = map[string]bool{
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

// privateEstateRepoOwners are estate-owned private repository namespaces
// (distinct from public OSS orgs hanzoai, luxfi, and zooai).
var privateEstateRepoOwners = map[string]bool{
	"hanzo": true,
	"lux":   true,
	"zoo":   true,
}

// alwaysPrivateRepos are known private repositories under otherwise-public orgs.
var alwaysPrivateRepos = map[string]bool{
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

func isPrivateCorpScope(org, repo, workloadClass string) bool {
	normOrg := strings.ToLower(strings.TrimSpace(org))
	normRepo := strings.ToLower(strings.TrimSpace(repo))
	normClass := strings.ToLower(strings.TrimSpace(workloadClass))

	if alwaysPrivateCorpOrgs[normOrg] {
		return true
	}
	if normRepo != "" {
		if alwaysPrivateRepos[normRepo] {
			return true
		}
		if owner, _, hasSlash := strings.Cut(normRepo, "/"); hasSlash {
			if alwaysPrivateCorpOrgs[owner] || privateEstateRepoOwners[owner] {
				return true
			}
		} else if alwaysPrivateCorpOrgs[normRepo] || privateEstateRepoOwners[normRepo] {
			return true
		}
	} else if privateEstateRepoOwners[normOrg] && normClass == WorkloadClassOSSCI {
		// An oss-ci job owned by a corp estate IAM org without an explicit public
		// owner/repo fails closed to corp-private.
		return true
	}
	return false
}

// JobIsolationSpec states the security and routing attributes used by the
// fail-closed 2-plane admission gate.
type JobIsolationSpec struct {
	// Org is the owning IAM organization slug.
	Org string `json:"org,omitempty"`
	// Repo is the repository slug in "owner/name" form when applicable.
	Repo string `json:"repo,omitempty"`
	// Visibility states the job/repository visibility ("public" is required for Plane 1).
	Visibility string `json:"visibility,omitempty"`
	// RepoVisibility optionally states the underlying repository visibility when distinct from Visibility.
	RepoVisibility string `json:"repo_visibility,omitempty"`
	// HasSecrets is true when the job requires any org, repo, IAM, or KMS secrets.
	HasSecrets bool `json:"has_secrets,omitempty"`
	// WorkloadClass classifies the workload (Plane 1 allows only oss-ci, open-research, free-sandbox).
	WorkloadClass string `json:"workload_class,omitempty"`
	// PromotionKind classifies output promotion ("pr-check", "release", or "open-research").
	PromotionKind string `json:"promotion_kind,omitempty"`
	// RequestedPlane optionally pins a public job to corp-private (never downgrades corp-private to community-oss).
	RequestedPlane TrustPlane `json:"requested_plane,omitempty"`
	// Confidentiality optionally declares the workload confidentiality tier from attestation.go.
	Confidentiality WorkloadConfidentiality `json:"confidentiality,omitempty"`
}

// WorkerIsolationProfile states the trust plane, microVM sandbox posture, and
// hardware attestation capabilities advertised by a compute worker.
type WorkerIsolationProfile struct {
	// WorkerID is the unique worker identifier.
	WorkerID string `json:"worker_id"`
	// TrustPlane is the worker's trust boundary ("corp-private" or "community-oss").
	TrustPlane TrustPlane `json:"trust_plane"`
	// Sandbox names the worker's workload isolation runtime ("hanzo-vm" required for community-oss).
	Sandbox string `json:"sandbox,omitempty"`
	// HostMounts reports whether the worker exposes host filesystem mounts into the workload sandbox (must be false for community-oss).
	HostMounts bool `json:"host_mounts,omitempty"`
	// ZTAccess reports whether the worker has access to the internal .zt ZeroTier fabric (must be false for community-oss).
	ZTAccess bool `json:"zt_access,omitempty"`
	// Transport names the control-plane connection transport (community-oss must use outbound-only "https" or "pq-zap").
	Transport string `json:"transport,omitempty"`
	// TeeTier classifies the worker's hardware confidential-computing attestation tier.
	TeeTier string `json:"tee_tier,omitempty"`
	// AttestationReady reports whether the worker holds a verified hardware attestation quote.
	AttestationReady bool `json:"attestation_ready,omitempty"`
	// WorkloadClasses lists the workload classes this worker accepts when constrained.
	WorkloadClasses []string `json:"workload_classes,omitempty"`
}

// IsolationProfile derives a WorkerIsolationProfile from a registered BYO worker.
// Unspecified trust_plane fails closed to empty (rejected until explicitly classified).
func (w byoWorker) IsolationProfile() WorkerIsolationProfile {
	tp, _ := ParseTrustPlane(w.TrustPlane)
	return WorkerIsolationProfile{
		WorkerID:         strings.TrimSpace(w.ID),
		TrustPlane:       tp,
		Sandbox:          strings.ToLower(strings.TrimSpace(w.Sandbox)),
		TeeTier:          strings.ToLower(strings.TrimSpace(w.TeeTier)),
		AttestationReady: w.AttestationReady,
		WorkloadClasses:  slices.Clone(w.WorkloadClasses),
	}
}

// ClassifyJobPlane determines the mandatory execution trust plane for job.
// Fails closed to TrustPlaneCorpPrivate: only explicitly public, secret-free
// jobs in {oss-ci, open-research, free-sandbox} outside private/corp scopes are
// eligible for TrustPlaneCommunityOSS.
func ClassifyJobPlane(job JobIsolationSpec) TrustPlane {
	if rawReq := strings.TrimSpace(string(job.RequestedPlane)); rawReq != "" {
		parsed, ok := ParseTrustPlane(rawReq)
		if !ok || parsed == TrustPlaneCorpPrivate {
			return TrustPlaneCorpPrivate
		}
	}
	if strings.ToLower(strings.TrimSpace(job.Visibility)) != "public" {
		return TrustPlaneCorpPrivate
	}
	if rv := strings.ToLower(strings.TrimSpace(job.RepoVisibility)); rv != "" && rv != "public" {
		return TrustPlaneCorpPrivate
	}
	if job.HasSecrets {
		return TrustPlaneCorpPrivate
	}
	if job.Confidentiality != "" && job.Confidentiality != ConfidentialityPublic {
		return TrustPlaneCorpPrivate
	}
	if !IsCommunityWorkloadClass(job.WorkloadClass) {
		return TrustPlaneCorpPrivate
	}
	if isPrivateCorpScope(job.Org, job.Repo, job.WorkloadClass) {
		return TrustPlaneCorpPrivate
	}
	return TrustPlaneCommunityOSS
}

func isAllowedCommunityTransport(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "https", "pq-zap", "https+pq-zap":
		return true
	default:
		return false
	}
}

func workerSupportsWorkloadClass(classes []string, want string) bool {
	if len(classes) == 0 {
		return true
	}
	target := strings.ToLower(strings.TrimSpace(want))
	for _, c := range classes {
		if strings.ToLower(strings.TrimSpace(c)) == target {
			return true
		}
	}
	return false
}

// CheckDispatchToWorker enforces the fail-closed 2-plane admission gate and
// returns a structured sentinel-wrapped error on any policy violation.
func CheckDispatchToWorker(job JobIsolationSpec, worker WorkerIsolationProfile) error {
	if strings.TrimSpace(worker.WorkerID) == "" {
		return fmt.Errorf("%w: worker_id is required", ErrPlaneIsolationDenied)
	}
	workerPlane, ok := ParseTrustPlane(string(worker.TrustPlane))
	if !ok {
		return fmt.Errorf("%w: unknown or missing worker trust_plane %q", ErrPlaneIsolationDenied, worker.TrustPlane)
	}
	jobPlane := ClassifyJobPlane(job)

	switch workerPlane {
	case TrustPlaneCommunityOSS:
		if jobPlane != TrustPlaneCommunityOSS {
			return fmt.Errorf("%w: job is pinned to %s and cannot spill to %s",
				ErrPlaneIsolationDenied, jobPlane, TrustPlaneCommunityOSS)
		}
		if job.HasSecrets || strings.ToLower(strings.TrimSpace(job.Visibility)) != "public" || !IsCommunityWorkloadClass(job.WorkloadClass) {
			return fmt.Errorf("%w: job failed Plane-1 public secret-free invariant", ErrPlaneIsolationDenied)
		}
		if strings.ToLower(strings.TrimSpace(worker.Sandbox)) != SandboxHanzoVM {
			return fmt.Errorf("%w: advertised sandbox %q (want %q)",
				ErrSandboxIsolationRequired, worker.Sandbox, SandboxHanzoVM)
		}
		if worker.HostMounts {
			return fmt.Errorf("%w: host mounts are forbidden on %s workers",
				ErrSandboxIsolationRequired, TrustPlaneCommunityOSS)
		}
		if worker.ZTAccess {
			return fmt.Errorf("%w: %s workers must not have .zt fabric access",
				ErrPlaneIsolationDenied, TrustPlaneCommunityOSS)
		}
		if !isAllowedCommunityTransport(worker.Transport) {
			return fmt.Errorf("%w: %s workers require outbound-only https or pq-zap transport (got %q)",
				ErrPlaneIsolationDenied, TrustPlaneCommunityOSS, worker.Transport)
		}
		if !workerSupportsWorkloadClass(worker.WorkloadClasses, job.WorkloadClass) {
			return fmt.Errorf("%w: worker %s does not advertise workload_class %q",
				ErrPlaneIsolationDenied, worker.WorkerID, job.WorkloadClass)
		}
		return nil

	case TrustPlaneCorpPrivate:
		if job.Confidentiality == ConfidentialityConfidential {
			tier := ClassifyWorkerAttestation(worker.TeeTier, worker.AttestationReady)
			if !CanScheduleWithSecrets(tier, ConfidentialityConfidential, job.HasSecrets) {
				return fmt.Errorf("%w: confidential workload requires verified tee-attested worker", ErrPlaneIsolationDenied)
			}
		}
		return nil

	default:
		return fmt.Errorf("%w: unsupported worker trust_plane %q", ErrPlaneIsolationDenied, workerPlane)
	}
}

// CanDispatchToWorker reports whether worker is permitted to execute job under
// the fail-closed 2-plane isolation gate.
func CanDispatchToWorker(job JobIsolationSpec, worker WorkerIsolationProfile) bool {
	return CheckDispatchToWorker(job, worker) == nil
}

// SelectEligibleWorkers filters candidate workers through CheckDispatchToWorker.
// When Plane 0 is saturated (zero corp-private workers provided), a corp-private
// job returns an empty slice and NEVER spills to community-oss workers.
func SelectEligibleWorkers(job JobIsolationSpec, candidates []WorkerIsolationProfile) []WorkerIsolationProfile {
	var eligible []WorkerIsolationProfile
	for _, w := range candidates {
		if CanDispatchToWorker(job, w) {
			eligible = append(eligible, w)
		}
	}
	return eligible
}

// ── Scoped Plane-1 Community Lease (<=15m, read-only public ref, zero secrets) ─

// ScopedRepoDescriptor is the read-only public git clone descriptor handed to a
// Plane-1 community worker bee. It never carries credentials or internal hosts.
type ScopedRepoDescriptor struct {
	// CloneURL is the public HTTPS clone URL with any embedded userinfo stripped.
	CloneURL string `json:"clone_url"`
	// Ref is the git branch, tag, or ref to check out.
	Ref string `json:"ref,omitempty"`
	// CommitSHA is the immutable commit SHA to check out when pinned.
	CommitSHA string `json:"commit_sha,omitempty"`
	// ReadOnly is always true for Plane-1 community leases.
	ReadOnly bool `json:"read_only"`
}

// ScopedUploadTarget holds short-lived pre-signed HTTPS targets for uploading
// job logs and build artifacts without org or KMS credentials.
type ScopedUploadTarget struct {
	// ArtifactsURL is the pre-signed public HTTPS endpoint for uploading job artifacts.
	ArtifactsURL string `json:"artifacts_url,omitempty"`
	// LogsURL is the pre-signed public HTTPS endpoint for uploading job logs.
	LogsURL string `json:"logs_url,omitempty"`
	// ExpiresAt is the RFC3339 UTC timestamp when pre-signed upload targets expire (always <= lease expiry).
	ExpiresAt string `json:"expires_at"`
}

// CommunitySandboxPolicy states the mandatory ephemeral microVM isolation
// contract enforced by hanzod + hanzo-vm on Plane-1 worker bees.
type CommunitySandboxPolicy struct {
	// Runtime is always "hanzo-vm".
	Runtime string `json:"runtime"`
	// Ephemeral is always true (fresh microVM per lease).
	Ephemeral bool `json:"ephemeral"`
	// HostMounts is always false (zero host filesystem mounts).
	HostMounts bool `json:"host_mounts"`
	// WipeOnExit is always true (microVM rootfs and scratch wiped on exit).
	WipeOnExit bool `json:"wipe_on_exit"`
	// NetworkMode is always "outbound-https-only" (no inbound ports, no .zt).
	NetworkMode string `json:"network_mode"`
	// ZTAccess is always false (zero ZeroTier corporate fabric access).
	ZTAccess bool `json:"zt_access"`
}

// ScopedCommunityLease is the secret-stripped, short-lived (<=15m) execution
// lease returned to an outbound-only Plane-1 community worker bee on claim.
type ScopedCommunityLease struct {
	// JobID is the claimed job identifier.
	JobID string `json:"job_id"`
	// RunID identifies this execution of the job.
	RunID string `json:"run_id,omitempty"`
	// WorkerID identifies the community worker bee holding this scoped lease.
	WorkerID string `json:"worker_id"`
	// TrustPlane is always "community-oss".
	TrustPlane TrustPlane `json:"trust_plane"`
	// WorkloadClass is the verified Plane-1 workload class (oss-ci, open-research, or free-sandbox).
	WorkloadClass string `json:"workload_class"`
	// LeaseTTLSeconds is the bounded lease duration in seconds (always <= 900).
	LeaseTTLSeconds int `json:"lease_ttl_seconds"`
	// IssuedAt is the RFC3339 UTC timestamp when this scoped lease was minted.
	IssuedAt string `json:"issued_at"`
	// ExpiresAt is the RFC3339 UTC timestamp when this scoped lease expires (at most 15m after IssuedAt).
	ExpiresAt string `json:"expires_at"`
	// FencingToken is the monotonic Quasar fencing epoch bound to this worker's execution lease.
	FencingToken uint64 `json:"fencing_token"`
	// LeaseKey is the canonical Quasar lease key for this worker's execution attempt.
	LeaseKey string `json:"lease_key"`
	// Repo is the read-only public repository clone descriptor (absent for non-repo free-sandbox jobs).
	Repo *ScopedRepoDescriptor `json:"repo,omitempty"`
	// Upload is the short-lived pre-signed HTTPS upload target for logs and artifacts.
	Upload ScopedUploadTarget `json:"upload"`
	// SandboxPolicy states the mandatory hanzo-vm microVM isolation parameters.
	SandboxPolicy CommunitySandboxPolicy `json:"sandbox_policy"`
	// Env holds sanitized, strictly non-secret public environment variables.
	Env map[string]string `json:"env,omitempty"`
}

// ScopedLeaseRequest collects inputs for constructing a verified Plane-1 lease.
type ScopedLeaseRequest struct {
	Job          JobIsolationSpec
	Worker       WorkerIsolationProfile
	JobID        string
	RunID        string
	FencingToken uint64
	LeaseKey     string
	TTL          time.Duration
	CloneURL     string
	Ref          string
	CommitSHA    string
	ArtifactsURL string
	LogsURL      string
	Env          map[string]string
}

var forbiddenInternalHostSuffixes = []string{
	".zt",
	".internal",
	".local",
	".lan",
	".home.arpa",
	".svc",
	".svc.cluster.local",
	".cluster.local",
}

func isForbiddenInternalHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return true
	}
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	for _, suf := range forbiddenInternalHostSuffixes {
		if strings.HasSuffix(h, suf) {
			return true
		}
	}
	if ip := net.ParseIP(h); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return true
		}
		// Reject CGNAT 100.64.0.0/10 (ZeroTier / Tailscale / internal mesh overlays).
		if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
	}
	return false
}

func sanitizePublicHTTPSURL(raw string, field string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("%w: invalid %s: %v", ErrCommunityLeaseInvalid, field, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%w: %s must use https scheme (got %q)", ErrCommunityLeaseInvalid, field, u.Scheme)
	}
	if isForbiddenInternalHost(u.Hostname()) {
		return "", fmt.Errorf("%w: %s host %q is internal or non-public", ErrCommunityLeaseInvalid, field, u.Hostname())
	}
	// Strip any embedded credentials (user:pass@) so secrets can never leak in URLs.
	u.User = nil
	return u.String(), nil
}

var secretEnvSubstrings = []string{
	"SECRET",
	"TOKEN",
	"KEY",
	"PASS",
	"PWD",
	"CRED",
	"KMS",
	"IAM",
	"KUBE",
	"AUTH",
	"ZT_",
	"ZEROTIER",
	"AWS_",
	"GCP_",
	"GOOGLE_APPLICATION",
	"AZURE_",
	"DATABASE",
	"DB_",
	"POSTGRES",
	"PGPASS",
	"REDIS",
	"PRIVATE",
	"SIGNING",
	"BEARER",
	"COOKIE",
	"SESSION",
	"VAULT",
}

func isSecretEnvKey(k string) bool {
	up := strings.ToUpper(strings.TrimSpace(k))
	if up == "" {
		return true
	}
	for _, sub := range secretEnvSubstrings {
		if strings.Contains(up, sub) {
			return true
		}
	}
	return false
}

func containsInternalOrSecretValue(v string) bool {
	low := strings.ToLower(strings.TrimSpace(v))
	if strings.Contains(low, "-----begin") {
		return true
	}
	for _, suf := range forbiddenInternalHostSuffixes {
		if strings.Contains(low, suf) {
			return true
		}
	}
	return false
}

// sanitizeCommunityEnv strips every secret, credential, KMS/IAM/kubeconfig, and
// internal-fabric environment variable, keeping only safe public config keys.
func sanitizeCommunityEnv(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		key := strings.TrimSpace(k)
		if isSecretEnvKey(key) || containsInternalOrSecretValue(v) {
			continue
		}
		out[key] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// BuildScopedCommunityLease enforces Plane-1 isolation, caps TTL to <=15m,
// strips credentials and internal endpoints, and returns a validated
// ScopedCommunityLease.
func BuildScopedCommunityLease(req ScopedLeaseRequest, now time.Time) (ScopedCommunityLease, error) {
	if err := CheckDispatchToWorker(req.Job, req.Worker); err != nil {
		return ScopedCommunityLease{}, err
	}
	if workerPlane, _ := ParseTrustPlane(string(req.Worker.TrustPlane)); workerPlane != TrustPlaneCommunityOSS {
		return ScopedCommunityLease{}, fmt.Errorf("%w: scoped community lease requires %s worker", ErrPlaneIsolationDenied, TrustPlaneCommunityOSS)
	}
	jobID := strings.TrimSpace(req.JobID)
	if jobID == "" {
		return ScopedCommunityLease{}, fmt.Errorf("%w: job_id is required", ErrCommunityLeaseInvalid)
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = DefaultCommunityLeaseTTL
	}
	if ttl > MaxCommunityLeaseTTL {
		return ScopedCommunityLease{}, fmt.Errorf("%w: lease ttl %s exceeds maximum %s", ErrCommunityLeaseInvalid, ttl, MaxCommunityLeaseTTL)
	}
	issued := now.UTC()
	if issued.IsZero() {
		issued = time.Now().UTC()
	}
	expires := issued.Add(ttl)

	var repoDesc *ScopedRepoDescriptor
	if strings.TrimSpace(req.CloneURL) != "" {
		cloneURL, err := sanitizePublicHTTPSURL(req.CloneURL, "clone_url")
		if err != nil {
			return ScopedCommunityLease{}, err
		}
		repoDesc = &ScopedRepoDescriptor{
			CloneURL:  cloneURL,
			Ref:       strings.TrimSpace(req.Ref),
			CommitSHA: strings.TrimSpace(req.CommitSHA),
			ReadOnly:  true,
		}
	}
	artifactsURL, err := sanitizePublicHTTPSURL(req.ArtifactsURL, "artifacts_url")
	if err != nil {
		return ScopedCommunityLease{}, err
	}
	logsURL, err := sanitizePublicHTTPSURL(req.LogsURL, "logs_url")
	if err != nil {
		return ScopedCommunityLease{}, err
	}

	lease := ScopedCommunityLease{
		JobID:           jobID,
		RunID:           strings.TrimSpace(req.RunID),
		WorkerID:        strings.TrimSpace(req.Worker.WorkerID),
		TrustPlane:      TrustPlaneCommunityOSS,
		WorkloadClass:   strings.ToLower(strings.TrimSpace(req.Job.WorkloadClass)),
		LeaseTTLSeconds: int(ttl / time.Second),
		IssuedAt:        issued.Format(time.RFC3339),
		ExpiresAt:       expires.Format(time.RFC3339),
		FencingToken:    req.FencingToken,
		LeaseKey:        strings.TrimSpace(req.LeaseKey),
		Repo:            repoDesc,
		Upload: ScopedUploadTarget{
			ArtifactsURL: artifactsURL,
			LogsURL:      logsURL,
			ExpiresAt:    expires.Format(time.RFC3339),
		},
		SandboxPolicy: CommunitySandboxPolicy{
			Runtime:     SandboxHanzoVM,
			Ephemeral:   true,
			HostMounts:  false,
			WipeOnExit:  true,
			NetworkMode: "outbound-https-only",
			ZTAccess:    false,
		},
		Env: sanitizeCommunityEnv(req.Env),
	}
	if err := ValidateScopedCommunityLease(lease, issued); err != nil {
		return ScopedCommunityLease{}, err
	}
	return lease, nil
}

// ValidateScopedCommunityLease verifies every fail-closed invariant of a
// Plane-1 community lease payload (TTL <= 15m, read-only public URLs, no
// secrets or internal endpoints, and ephemeral hanzo-vm sandbox policy).
func ValidateScopedCommunityLease(lease ScopedCommunityLease, now time.Time) error {
	if lease.TrustPlane != TrustPlaneCommunityOSS {
		return fmt.Errorf("%w: trust_plane must be %s", ErrCommunityLeaseInvalid, TrustPlaneCommunityOSS)
	}
	if !IsCommunityWorkloadClass(lease.WorkloadClass) {
		return fmt.Errorf("%w: invalid workload_class %q", ErrCommunityLeaseInvalid, lease.WorkloadClass)
	}
	if lease.LeaseTTLSeconds <= 0 || time.Duration(lease.LeaseTTLSeconds)*time.Second > MaxCommunityLeaseTTL {
		return fmt.Errorf("%w: lease_ttl_seconds %d exceeds %d", ErrCommunityLeaseInvalid, lease.LeaseTTLSeconds, int(MaxCommunityLeaseTTL/time.Second))
	}
	issued, err := time.Parse(time.RFC3339, lease.IssuedAt)
	if err != nil {
		return fmt.Errorf("%w: invalid issued_at: %v", ErrCommunityLeaseInvalid, err)
	}
	expires, err := time.Parse(time.RFC3339, lease.ExpiresAt)
	if err != nil {
		return fmt.Errorf("%w: invalid expires_at: %v", ErrCommunityLeaseInvalid, err)
	}
	if !expires.After(issued) || expires.Sub(issued) > MaxCommunityLeaseTTL {
		return fmt.Errorf("%w: lease window exceeds %s", ErrCommunityLeaseInvalid, MaxCommunityLeaseTTL)
	}
	if !now.IsZero() && now.After(expires) {
		return fmt.Errorf("%w: scoped community lease expired", ErrCommunityLeaseInvalid)
	}
	if lease.SandboxPolicy.Runtime != SandboxHanzoVM || !lease.SandboxPolicy.Ephemeral ||
		lease.SandboxPolicy.HostMounts || !lease.SandboxPolicy.WipeOnExit || lease.SandboxPolicy.ZTAccess {
		return fmt.Errorf("%w: sandbox_policy violates hanzo-vm isolation", ErrSandboxIsolationRequired)
	}
	if lease.Repo != nil {
		if !lease.Repo.ReadOnly {
			return fmt.Errorf("%w: repo descriptor must be read_only", ErrCommunityLeaseInvalid)
		}
		if _, err := sanitizePublicHTTPSURL(lease.Repo.CloneURL, "clone_url"); err != nil {
			return err
		}
		if u, err := url.Parse(lease.Repo.CloneURL); err == nil && u.User != nil {
			return fmt.Errorf("%w: clone_url must not contain credentials", ErrCommunityLeaseInvalid)
		}
	}
	if lease.Upload.ArtifactsURL != "" {
		if _, err := sanitizePublicHTTPSURL(lease.Upload.ArtifactsURL, "artifacts_url"); err != nil {
			return err
		}
	}
	if lease.Upload.LogsURL != "" {
		if _, err := sanitizePublicHTTPSURL(lease.Upload.LogsURL, "logs_url"); err != nil {
			return err
		}
	}
	if lease.Upload.ExpiresAt != "" {
		uexp, err := time.Parse(time.RFC3339, lease.Upload.ExpiresAt)
		if err != nil || uexp.After(expires) {
			return fmt.Errorf("%w: upload expires_at exceeds lease expiry", ErrCommunityLeaseInvalid)
		}
	}
	for k, v := range lease.Env {
		if isSecretEnvKey(k) || containsInternalOrSecretValue(v) {
			return fmt.Errorf("%w: secret or internal env var %q forbidden in community lease", ErrCommunityLeaseInvalid, k)
		}
	}
	return nil
}

// ── 2-of-2 Deterministic Digest Quorum & TEE-Attested Verification ────────────

// RequireQuorum reports whether a Plane-1 workload requires 2-of-2 independent
// worker digest agreement (or verified confidential-cc / confidential-tee-io TEE
// attestation) before promotion or PoAI credit.
//   - Non-release PR checks (oss-ci / free-sandbox with promotion_kind "" or "pr-check"): single-run allowed (false).
//   - Release promotion ("release") or open-research promotion ("open-research"): quorum required (true).
//   - Any unknown non-empty promotion_kind fails closed (true).
func RequireQuorum(workloadClass, promotionKind string) bool {
	kind := strings.ToLower(strings.TrimSpace(promotionKind))
	class := strings.ToLower(strings.TrimSpace(workloadClass))

	switch kind {
	case PromotionRelease, PromotionOpenResearch:
		return true
	case PromotionPRCheck:
		return class == WorkloadClassOpenResearch
	case "":
		return class == WorkloadClassOpenResearch
	default:
		// Unknown promotion target fails closed to requiring quorum.
		return true
	}
}

// IsQuorumExemptTEE reports whether a worker holds verified hardware TEE
// attestation at confidential-cc or confidential-tee-io, allowing single-run
// promotion without 2-of-2 replication. Unverified quotes always fail closed.
func IsQuorumExemptTEE(teeTier string, attestationReady bool) bool {
	if !attestationReady {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(teeTier)) {
	case "confidential-cc", "confidential-tee-io":
		return true
	default:
		return false
	}
}

// QuorumSubmission pairs one FIPS 204 ML-DSA-65 signed execution receipt with
// the worker's verified TEE attestation posture.
type QuorumSubmission struct {
	// Receipt is the FIPS 204 ML-DSA-65 signed execution receipt envelope.
	Receipt ComputeReceiptEnvelope `json:"receipt"`
	// TeeTier is the executing worker's advertised hardware TEE tier (e.g. "confidential-cc", "confidential-tee-io").
	TeeTier string `json:"tee_tier,omitempty"`
	// AttestationReady reports whether the executing worker holds a verified hardware attestation quote.
	AttestationReady bool `json:"attestation_ready,omitempty"`
	// TrustedPublicKey optionally overrides the trusted ML-DSA-65 key used to verify this receipt in Go callers.
	TrustedPublicKey *mldsa.PublicKey `json:"-"`
}

// QuorumRequest configures offline deterministic digest quorum verification.
type QuorumRequest struct {
	// JobID is the expected job identifier across all receipts.
	JobID string
	// WorkloadClass is the workload class (oss-ci, open-research, free-sandbox).
	WorkloadClass string
	// PromotionKind is the promotion target ("pr-check", "release", or "open-research").
	PromotionKind string
	// TrustedPublicKey is the externally anchored ML-DSA-65 public key verifying receipts when per-submission keys are unset.
	TrustedPublicKey *mldsa.PublicKey
	// Submissions are the candidate execution receipts to verify.
	Submissions []QuorumSubmission
}

// QuorumDecision is the deterministic result of VerifyQuorum.
type QuorumDecision struct {
	// JobID is the verified job identifier.
	JobID string `json:"job_id"`
	// OutputDigest is the agreed 64-hex SHA3-256 output_commitment across all verified receipts.
	OutputDigest string `json:"output_digest,omitempty"`
	// QuorumRequired reports whether 2-of-2 independent workers (or TEE) was required for promotion.
	QuorumRequired bool `json:"quorum_required"`
	// QuorumMet reports whether the verification threshold was satisfied.
	QuorumMet bool `json:"quorum_met"`
	// Promotable reports whether the job result may be promoted (release / open-research).
	Promotable bool `json:"promotable"`
	// PoAICreditEligible reports whether the submitting workers are eligible for PoAI credit.
	PoAICreditEligible bool `json:"poai_credit_eligible"`
	// Mode records how verification succeeded: "single-run", "tee-attested", "quorum-2-of-2", or "pending".
	Mode string `json:"mode"`
	// DistinctWorkers lists the sorted unique verified worker IDs that produced matching digests.
	DistinctWorkers []string `json:"distinct_workers"`
	// ReceiptIDs lists the verified receipt IDs contributing to this decision.
	ReceiptIDs []string `json:"receipt_ids"`
	// Reason explains why promotion is blocked when Promotable is false.
	Reason string `json:"reason,omitempty"`
}

// VerifyQuorum cryptographically validates every submission's FIPS 204 ML-DSA-65
// ComputeReceiptEnvelope offline (fail-closed on nil/untrusted public key),
// enforces strict output_commitment equality across all submissions, deduplicates
// by distinct worker ID (preventing single-worker Sybil self-quorum), and checks
// whether 2-of-2 independent workers or verified confidential-cc/confidential-tee-io
// TEE attestation satisfies promotion and PoAI credit rules.
func VerifyQuorum(req QuorumRequest) (*QuorumDecision, error) {
	jobID := strings.TrimSpace(req.JobID)
	required := RequireQuorum(req.WorkloadClass, req.PromotionKind)
	decision := &QuorumDecision{
		JobID:           jobID,
		QuorumRequired:  required,
		Mode:            "pending",
		DistinctWorkers: []string{},
		ReceiptIDs:      []string{},
	}
	if jobID == "" {
		return decision, fmt.Errorf("%w: job_id is required", ErrQuorumInvalidReceipt)
	}
	if len(req.Submissions) == 0 {
		decision.Reason = "no verified execution receipts submitted"
		return decision, fmt.Errorf("%w: %s", ErrQuorumInsufficientWorkers, decision.Reason)
	}

	var (
		agreedDigest string
		workers      = make(map[string]struct{}, len(req.Submissions))
		receiptsSeen = make(map[string]struct{}, len(req.Submissions))
		teeVerified  bool
	)

	for i, sub := range req.Submissions {
		pub := sub.TrustedPublicKey
		if pub == nil {
			pub = req.TrustedPublicKey
		}
		if err := sub.Receipt.VerifyMLDSA65(pub); err != nil {
			return decision, fmt.Errorf("%w: submission[%d]: %v", ErrQuorumInvalidReceipt, i, err)
		}
		if strings.TrimSpace(sub.Receipt.JobID) != jobID {
			return decision, fmt.Errorf("%w: submission[%d] job_id %q != %q",
				ErrQuorumInvalidReceipt, i, sub.Receipt.JobID, jobID)
		}
		if sub.Receipt.Outcome != ReceiptOutcomeSucceeded {
			return decision, fmt.Errorf("%w: submission[%d] outcome %q is not succeeded",
				ErrQuorumInvalidReceipt, i, sub.Receipt.Outcome)
		}
		workerID := strings.ToLower(strings.TrimSpace(sub.Receipt.WorkerID))
		if workerID == "" {
			return decision, fmt.Errorf("%w: submission[%d] missing worker_id", ErrQuorumInvalidReceipt, i)
		}
		digest := strings.ToLower(strings.TrimSpace(sub.Receipt.OutputCommitment))
		if !isComputeHexSHA3(digest) {
			return decision, fmt.Errorf("%w: submission[%d] invalid output_commitment", ErrQuorumInvalidReceipt, i)
		}
		if agreedDigest == "" {
			agreedDigest = digest
		} else if agreedDigest != digest {
			decision.OutputDigest = ""
			decision.Reason = fmt.Sprintf("output digest mismatch between workers (%s != %s)", agreedDigest[:16], digest[:16])
			return decision, fmt.Errorf("%w: %s", ErrQuorumDigestMismatch, decision.Reason)
		}
		workers[workerID] = struct{}{}
		if _, dup := receiptsSeen[sub.Receipt.ReceiptID]; !dup {
			receiptsSeen[sub.Receipt.ReceiptID] = struct{}{}
			decision.ReceiptIDs = append(decision.ReceiptIDs, sub.Receipt.ReceiptID)
		}
		if IsQuorumExemptTEE(sub.TeeTier, sub.AttestationReady) {
			teeVerified = true
		}
	}

	distinct := make([]string, 0, len(workers))
	for w := range workers {
		distinct = append(distinct, w)
	}
	slices.Sort(distinct)
	slices.Sort(decision.ReceiptIDs)
	decision.DistinctWorkers = distinct
	decision.OutputDigest = agreedDigest

	if !required {
		decision.QuorumMet = true
		decision.Promotable = true
		decision.PoAICreditEligible = true
		decision.Mode = "single-run"
		return decision, nil
	}
	if teeVerified {
		decision.QuorumMet = true
		decision.Promotable = true
		decision.PoAICreditEligible = true
		decision.Mode = "tee-attested"
		return decision, nil
	}
	if len(distinct) >= 2 {
		decision.QuorumMet = true
		decision.Promotable = true
		decision.PoAICreditEligible = true
		decision.Mode = "quorum-2-of-2"
		return decision, nil
	}

	decision.Reason = fmt.Sprintf("need 2 independent workers with matching digest (have %d: %s) or verified confidential-cc/confidential-tee-io TEE",
		len(distinct), strings.Join(distinct, ","))
	return decision, fmt.Errorf("%w: %s", ErrQuorumInsufficientWorkers, decision.Reason)
}

// communityQuorumTracker accumulates verified Plane-1 execution receipts per
// (org, job_id) so independent community workers converge to 2-of-2 quorum.
type communityQuorumTracker struct {
	mu   sync.Mutex
	subs map[string][]QuorumSubmission
}

func newCommunityQuorumTracker() *communityQuorumTracker {
	return &communityQuorumTracker{subs: make(map[string][]QuorumSubmission)}
}

func (t *communityQuorumTracker) recordAndVerify(org, jobID, workloadClass, promotionKind string, sub QuorumSubmission, trustedPub *mldsa.PublicKey) (*QuorumDecision, error) {
	key := strings.ToLower(strings.TrimSpace(org)) + "\x00" + strings.TrimSpace(jobID)
	t.mu.Lock()
	existing := slices.Clone(t.subs[key])
	candidate := append(existing, sub)
	decision, err := VerifyQuorum(QuorumRequest{
		JobID:            jobID,
		WorkloadClass:    workloadClass,
		PromotionKind:    promotionKind,
		TrustedPublicKey: trustedPub,
		Submissions:      candidate,
	})
	if errors.Is(err, ErrQuorumInvalidReceipt) {
		t.mu.Unlock()
		return decision, err
	}
	// Record cryptographically valid submissions even when 1-of-2 pending or
	// mismatched so subsequent audits observe all signed worker claims.
	t.subs[key] = candidate
	t.mu.Unlock()
	return decision, err
}

// ── Outbound-only HTTP/ZAP Worker-Bee Endpoints ──────────────────────────────

// communityClaimReq is the request body for POST /v1/compute/worker-bees/claim.
// Community hanzod workers dial outbound-only over HTTPS or PQ-ZAP to claim an
// eligible Plane-1 job and receive a <=15m secret-stripped scoped lease.
type communityClaimReq struct {
	// JobID is the job identifier to claim.
	JobID string `json:"job_id"`
	// RunID optionally identifies the workflow run execution; defaults to JobID.
	RunID string `json:"run_id,omitempty"`
	// WorkerID identifies the claiming community worker bee; defaults to the authenticated principal.
	WorkerID string `json:"worker_id,omitempty"`
	// TrustPlane declares the worker's trust plane (defaults to "community-oss" on this endpoint).
	TrustPlane string `json:"trust_plane,omitempty"`
	// Sandbox names the worker's isolation runtime ("hanzo-vm" is required for Plane-1 claims).
	Sandbox string `json:"sandbox"`
	// HostMounts reports whether host mounts are enabled on the worker (must be false).
	HostMounts bool `json:"host_mounts,omitempty"`
	// ZTAccess reports whether the worker has .zt corporate fabric access (must be false).
	ZTAccess bool `json:"zt_access,omitempty"`
	// Transport declares the worker's outbound transport ("https" or "pq-zap").
	Transport string `json:"transport,omitempty"`
	// TeeTier optionally advertises the worker's hardware TEE tier.
	TeeTier string `json:"tee_tier,omitempty"`
	// AttestationReady reports whether the worker holds a verified hardware attestation quote.
	AttestationReady bool `json:"attestation_ready,omitempty"`
	// WorkloadClasses lists the workload classes this worker supports.
	WorkloadClasses []string `json:"workload_classes,omitempty"`
	// Org is the owning organization slug of the target job (defaults to the caller's org).
	Org string `json:"org,omitempty"`
	// Repo is the public repository slug ("owner/name") for OSS CI or research jobs.
	Repo string `json:"repo,omitempty"`
	// Visibility states the job visibility ("public" required for Plane-1 admission).
	Visibility string `json:"visibility"`
	// RepoVisibility optionally states the repository visibility ("public" required when set).
	RepoVisibility string `json:"repo_visibility,omitempty"`
	// HasSecrets is true if the job carries any org, repo, IAM, or KMS secrets (always rejected on Plane 1).
	HasSecrets bool `json:"has_secrets,omitempty"`
	// WorkloadClass classifies the job ("oss-ci", "open-research", or "free-sandbox" required on Plane 1).
	WorkloadClass string `json:"workload_class"`
	// PromotionKind classifies output promotion ("pr-check", "release", or "open-research").
	PromotionKind string `json:"promotion_kind,omitempty"`
	// RequestedPlane optionally pins the job to "corp-private" (never downgrades to community-oss).
	RequestedPlane string `json:"requested_plane,omitempty"`
	// LeaseSeconds requests a scoped lease duration in seconds (default 600, hard max 900 / 15m).
	LeaseSeconds int `json:"lease_seconds,omitempty"`
	// CloneURL is the public HTTPS clone URL for the target repository.
	CloneURL string `json:"clone_url,omitempty"`
	// Ref is the git branch or tag ref to check out.
	Ref string `json:"ref,omitempty"`
	// CommitSHA is the immutable commit SHA to check out.
	CommitSHA string `json:"commit_sha,omitempty"`
	// ArtifactsURL is the pre-signed public HTTPS upload URL for job artifacts.
	ArtifactsURL string `json:"artifacts_url,omitempty"`
	// LogsURL is the pre-signed public HTTPS upload URL for job logs.
	LogsURL string `json:"logs_url,omitempty"`
	// Env carries optional public job environment variables (all secret/internal keys are stripped).
	Env map[string]string `json:"env,omitempty"`
	// IdempotencyKey makes duplicate claim retries by the same worker idempotent.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// communityClaimOut returns the <=15m secret-stripped scoped lease and signed
// FIPS 204 ML-DSA-65 claim receipt for a Plane-1 worker bee.
type communityClaimOut struct {
	// Lease is the short-lived (<=15m), read-only, secret-stripped execution lease.
	Lease ScopedCommunityLease `json:"lease"`
	// QuorumRequired reports whether 2-of-2 independent workers (or verified TEE) is required for promotion.
	QuorumRequired bool `json:"quorum_required"`
	// Receipt is the FIPS 204 ML-DSA-65 signed claim receipt envelope.
	Receipt *ComputeReceiptEnvelope `json:"receipt,omitempty"`
}

// communityReceiptReq submits a Plane-1 worker bee's execution output to mint a
// FIPS 204 ML-DSA-65 signed receipt and evaluate deterministic digest quorum.
type communityReceiptReq struct {
	// JobID is the executed job identifier.
	JobID string `json:"job_id"`
	// WorkerID identifies the submitting community worker bee; defaults to the authenticated principal.
	WorkerID string `json:"worker_id,omitempty"`
	// FencingToken is the monotonic Quasar fencing token issued on claim.
	FencingToken uint64 `json:"fencing_token" validate:"required"`
	// Status is the execution outcome ("succeeded" or "failed").
	Status string `json:"status,omitempty"`
	// Result is the canonical JSON execution output hashed into SHA3-256 output_commitment.
	Result json.RawMessage `json:"result,omitempty"`
	// ErrorMessage records the failure reason when Status is "failed".
	ErrorMessage string `json:"error_message,omitempty"`
	// DurationMS is the measured execution duration in milliseconds.
	DurationMS int64 `json:"duration_ms,omitempty"`
	// GPUSeconds is the measured accelerator runtime in GPU-seconds.
	GPUSeconds float64 `json:"gpu_seconds,omitempty"`
	// WorkloadClass is the Plane-1 workload class ("oss-ci", "open-research", or "free-sandbox").
	WorkloadClass string `json:"workload_class,omitempty"`
	// PromotionKind classifies output promotion ("pr-check", "release", or "open-research").
	PromotionKind string `json:"promotion_kind,omitempty"`
	// TeeTier optionally states the worker's hardware TEE tier.
	TeeTier string `json:"tee_tier,omitempty"`
	// AttestationReady reports whether the worker holds a verified hardware attestation quote.
	AttestationReady bool `json:"attestation_ready,omitempty"`
	// IdempotencyKey makes duplicate completion retries idempotent.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// communityReceiptOut returns the signed ML-DSA-65 execution receipt and live
// deterministic digest quorum status.
type communityReceiptOut struct {
	// Receipt is the FIPS 204 ML-DSA-65 signed execution receipt envelope.
	Receipt ComputeReceiptEnvelope `json:"receipt"`
	// Quorum is the evaluated deterministic digest quorum decision for this job.
	Quorum QuorumDecision `json:"quorum"`
}

// communityQuorumVerifyReq verifies a batch of signed ML-DSA-65 execution
// receipts against the compute plane's trusted public key.
type communityQuorumVerifyReq struct {
	// JobID is the job identifier expected across all submitted receipts.
	JobID string `json:"job_id"`
	// WorkloadClass is the workload class ("oss-ci", "open-research", or "free-sandbox").
	WorkloadClass string `json:"workload_class,omitempty"`
	// PromotionKind classifies output promotion ("pr-check", "release", or "open-research").
	PromotionKind string `json:"promotion_kind,omitempty"`
	// Submissions lists the signed execution receipts and optional TEE posture to verify.
	Submissions []QuorumSubmission `json:"submissions"`
}

func communityLeaseJobID(jobID, workerID string) string {
	return strings.TrimSpace(jobID) + ":bee:" + strings.ToLower(strings.TrimSpace(workerID))
}

func mapWorkerBeeError(err error) error {
	switch {
	case errors.Is(err, ErrSandboxIsolationRequired):
		return &zip.HTTPError{Status: http.StatusForbidden, Code: "sandbox_isolation_required", Msg: err.Error()}
	case errors.Is(err, ErrPlaneIsolationDenied):
		return &zip.HTTPError{Status: http.StatusForbidden, Code: "plane_isolation_denied", Msg: err.Error()}
	case errors.Is(err, ErrCommunityLeaseInvalid):
		return zip.ErrBadRequest(err.Error())
	case errors.Is(err, ErrQuorumDigestMismatch):
		return &zip.HTTPError{Status: http.StatusConflict, Code: "quorum_digest_mismatch", Msg: err.Error()}
	case errors.Is(err, ErrQuorumInvalidReceipt):
		return &zip.HTTPError{Status: http.StatusUnprocessableEntity, Code: "invalid_quorum_receipt", Msg: err.Error()}
	default:
		return err
	}
}

// claimCommunityWork admits an outbound-only Plane-1 community hanzod worker bee
// to execute an explicitly public, secret-free job in {oss-ci, open-research,
// free-sandbox}. Rejects private/corp jobs, secret-bearing jobs, and workers
// lacking ephemeral hanzo-vm isolation fail-closed with 403 Forbidden, caps the
// lease to <=15m, and returns a strictly stripped read-only scoped lease plus a
// FIPS 204 ML-DSA-65 claim receipt.
//
// Example: {"job_id":"oss-ci-42","worker_id":"bee-1","sandbox":"hanzo-vm","visibility":"public","workload_class":"oss-ci","repo":"hanzoai/cloud","clone_url":"https://github.com/hanzoai/cloud.git","ref":"main","lease_seconds":600}
// Response: {"lease":{"job_id":"oss-ci-42","worker_id":"bee-1","trust_plane":"community-oss","workload_class":"oss-ci","lease_ttl_seconds":600,"fencing_token":1},"quorum_required":false}
func (o ops) claimCommunityWork(ctx context.Context, in *communityClaimReq) (*communityClaimOut, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	jobID := strings.TrimSpace(in.JobID)
	if jobID == "" || !fleetJobRE.MatchString(jobID) {
		return nil, zip.ErrBadRequest("invalid job_id")
	}
	workerID, err := resolveWorkerID(c, in.WorkerID)
	if err != nil {
		return nil, err
	}
	var ttl time.Duration
	if in.LeaseSeconds < 0 {
		return nil, zip.ErrBadRequest("lease_seconds must be positive")
	}
	if in.LeaseSeconds == 0 {
		ttl = DefaultCommunityLeaseTTL
	} else {
		ttl = time.Duration(in.LeaseSeconds) * time.Second
	}
	if ttl > MaxCommunityLeaseTTL {
		return nil, zip.Errorf(http.StatusBadRequest, "community lease_seconds must be <= %d (15m)", int(MaxCommunityLeaseTTL/time.Second))
	}

	workerPlane := TrustPlaneCommunityOSS
	if rawTP := strings.TrimSpace(in.TrustPlane); rawTP != "" {
		parsed, ok := ParseTrustPlane(rawTP)
		if !ok {
			return nil, mapWorkerBeeError(fmt.Errorf("%w: unknown trust_plane %q", ErrPlaneIsolationDenied, rawTP))
		}
		workerPlane = parsed
	}
	jobSpec := JobIsolationSpec{
		Org:            cmp.Or(strings.TrimSpace(in.Org), org),
		Repo:           strings.TrimSpace(in.Repo),
		Visibility:     in.Visibility,
		RepoVisibility: in.RepoVisibility,
		HasSecrets:     in.HasSecrets,
		WorkloadClass:  in.WorkloadClass,
		PromotionKind:  in.PromotionKind,
		RequestedPlane: TrustPlane(strings.TrimSpace(in.RequestedPlane)),
	}
	workerProfile := WorkerIsolationProfile{
		WorkerID:         workerID,
		TrustPlane:       workerPlane,
		Sandbox:          in.Sandbox,
		HostMounts:       in.HostMounts,
		ZTAccess:         in.ZTAccess,
		Transport:        in.Transport,
		TeeTier:          in.TeeTier,
		AttestationReady: in.AttestationReady,
		WorkloadClasses:  in.WorkloadClasses,
	}

	// Fail-closed gate BEFORE touching Quasar or emitting any lease metadata.
	if err := CheckDispatchToWorker(jobSpec, workerProfile); err != nil {
		return nil, mapWorkerBeeError(err)
	}
	if workerPlane != TrustPlaneCommunityOSS {
		return nil, mapWorkerBeeError(fmt.Errorf("%w: endpoint accepts only %s workers", ErrPlaneIsolationDenied, TrustPlaneCommunityOSS))
	}

	// Validate scoped lease invariants before acquiring Quasar state so malformed
	// URLs or internal endpoints fail fast with zero side effects.
	if _, err := BuildScopedCommunityLease(ScopedLeaseRequest{
		Job:          jobSpec,
		Worker:       workerProfile,
		JobID:        jobID,
		RunID:        cmp.Or(strings.TrimSpace(in.RunID), jobID),
		FencingToken: 1,
		LeaseKey:     "preflight",
		TTL:          ttl,
		CloneURL:     in.CloneURL,
		Ref:          in.Ref,
		CommitSHA:    in.CommitSHA,
		ArtifactsURL: in.ArtifactsURL,
		LogsURL:      in.LogsURL,
		Env:          in.Env,
	}, o.now()); err != nil {
		return nil, mapWorkerBeeError(err)
	}

	callerUser, _ := reservationHolder(c)
	idem := cmp.Or(strings.TrimSpace(in.IdempotencyKey), strings.TrimSpace(c.Header("Idempotency-Key")))
	leaseJobID := communityLeaseJobID(jobID, workerID)

	jl, _, qerr := o.State.leases.ClaimJobLease(ctx, JobClaimRequest{
		Org:            org,
		JobID:          leaseJobID,
		RunID:          cmp.Or(strings.TrimSpace(in.RunID), jobID),
		Holder:         callerUser,
		WorkerID:       workerID,
		TTL:            ttl,
		IdempotencyKey: idem,
	})
	if qerr != nil {
		return nil, mapJobLeaseError(c, o.now(), qerr)
	}

	lease, err := BuildScopedCommunityLease(ScopedLeaseRequest{
		Job:          jobSpec,
		Worker:       workerProfile,
		JobID:        jobID,
		RunID:        jl.RunID,
		FencingToken: jl.FencingToken,
		LeaseKey:     jl.LeaseKey,
		TTL:          ttl,
		CloneURL:     in.CloneURL,
		Ref:          in.Ref,
		CommitSHA:    in.CommitSHA,
		ArtifactsURL: in.ArtifactsURL,
		LogsURL:      in.LogsURL,
		Env:          in.Env,
	}, jl.ClaimedAt)
	if err != nil {
		return nil, mapWorkerBeeError(err)
	}

	// Emit signed claim receipt bound to logical JobID.
	receiptLease := jl
	receiptLease.JobID = jobID
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	rcpt, rerr := o.emitComputeReceipt(ctx, st, buildJobClaimReceipt(o.verifierID(), receiptLease))
	if rerr != nil {
		if he, ok := errors.AsType[*zip.HTTPError](rerr); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "sign community claim receipt: %v", rerr)
	}
	return &communityClaimOut{
		Lease:          lease,
		QuorumRequired: RequireQuorum(jobSpec.WorkloadClass, jobSpec.PromotionKind),
		Receipt:        rcpt,
	}, nil
}

// submitCommunityReceipt commits a Plane-1 worker bee's execution result gated
// by its Quasar fencing token, mints a FIPS 204 ML-DSA-65 ComputeReceiptEnvelope,
// and evaluates 2-of-2 deterministic digest quorum (or verified TEE exemption)
// before granting promotion or PoAI credit eligibility.
//
// Example: {"job_id":"oss-ci-42","worker_id":"bee-1","fencing_token":1,"status":"succeeded","result":{"exit_code":0,"artifact_sha256":"abc"}}
// Response: {"receipt":{"protocol_version":"hanzo.receipt/v1","job_id":"oss-ci-42","outcome":"succeeded"},"quorum":{"job_id":"oss-ci-42","quorum_met":true,"promotable":true,"mode":"single-run"}}
func (o ops) submitCommunityReceipt(ctx context.Context, in *communityReceiptReq) (*communityReceiptOut, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	if o.State.receipts == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "compute receipt signer unavailable (fail-closed)")
	}
	jobID := strings.TrimSpace(in.JobID)
	if jobID == "" || !fleetJobRE.MatchString(jobID) {
		return nil, zip.ErrBadRequest("invalid job_id")
	}
	workerID, err := resolveWorkerID(c, in.WorkerID)
	if err != nil {
		return nil, err
	}
	var failed bool
	switch strings.ToLower(strings.TrimSpace(in.Status)) {
	case "", "succeeded", "completed":
		failed = false
	case "failed":
		failed = true
	default:
		return nil, zip.ErrBadRequest("status must be succeeded or failed")
	}

	outputBytes := []byte(strings.TrimSpace(string(in.Result)))
	if len(outputBytes) > 0 && !json.Valid(outputBytes) {
		return nil, zip.ErrBadRequest("result must be valid JSON")
	}
	if len(outputBytes) == 0 {
		if failed && strings.TrimSpace(in.ErrorMessage) != "" {
			outputBytes, _ = json.Marshal(map[string]string{"error": strings.TrimSpace(in.ErrorMessage)})
		} else {
			outputBytes = []byte("{}")
		}
	}
	var canonicalAny any
	if json.Unmarshal(outputBytes, &canonicalAny) == nil {
		if canon, merr := json.Marshal(canonicalAny); merr == nil {
			outputBytes = canon
		}
	}
	resultDigest := ComputeSHA3Commitment(outputBytes)
	idem := cmp.Or(strings.TrimSpace(in.IdempotencyKey), strings.TrimSpace(c.Header("Idempotency-Key")))
	leaseJobID := communityLeaseJobID(jobID, workerID)

	jl, _, qerr := o.State.leases.CompleteJobLease(ctx, JobCompleteRequest{
		Org:            org,
		JobID:          leaseJobID,
		WorkerID:       workerID,
		PresentedToken: in.FencingToken,
		Failed:         failed,
		ResultDigest:   resultDigest,
		Reason:         strings.TrimSpace(in.ErrorMessage),
		IdempotencyKey: idem,
	})
	if qerr != nil {
		return nil, mapJobLeaseError(c, o.now(), qerr)
	}

	receiptLease := jl
	receiptLease.JobID = jobID
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	rcpt, rerr := o.emitComputeReceipt(ctx, st, buildJobCompleteReceipt(o.verifierID(), receiptLease, in.DurationMS, in.GPUSeconds, outputBytes))
	if rerr != nil {
		if he, ok := errors.AsType[*zip.HTTPError](rerr); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "sign community completion receipt: %v", rerr)
	}

	workloadClass := cmp.Or(strings.ToLower(strings.TrimSpace(in.WorkloadClass)), WorkloadClassOSSCI)
	if failed {
		return &communityReceiptOut{
			Receipt: *rcpt,
			Quorum: QuorumDecision{
				JobID:              jobID,
				QuorumRequired:     RequireQuorum(workloadClass, in.PromotionKind),
				QuorumMet:          false,
				Promotable:         false,
				PoAICreditEligible: false,
				Mode:               "pending",
				DistinctWorkers:    []string{},
				ReceiptIDs:         []string{rcpt.ReceiptID},
				Reason:             "execution outcome is failed",
			},
		}, nil
	}

	tracker := o.State.quorum
	if tracker == nil {
		tracker = newCommunityQuorumTracker()
	}
	decision, qverr := tracker.recordAndVerify(org, jobID, workloadClass, in.PromotionKind, QuorumSubmission{
		Receipt:          *rcpt,
		TeeTier:          in.TeeTier,
		AttestationReady: in.AttestationReady,
	}, o.State.receipts.PublicKey())
	if qverr != nil && !errors.Is(qverr, ErrQuorumInsufficientWorkers) {
		return nil, mapWorkerBeeError(qverr)
	}
	return &communityReceiptOut{
		Receipt: *rcpt,
		Quorum:  *decision,
	}, nil
}

// verifyCommunityQuorum validates a set of FIPS 204 ML-DSA-65 signed execution
// receipts offline against the compute plane's trusted public key and reports
// whether 2-of-2 deterministic digest agreement (or verified TEE exemption) is
// satisfied for promotion and PoAI credit.
//
// Example: {"job_id":"rel-1","workload_class":"oss-ci","promotion_kind":"release","submissions":[]}
// Response: {"job_id":"rel-1","quorum_required":true,"quorum_met":true,"promotable":true,"poai_credit_eligible":true,"mode":"quorum-2-of-2","distinct_workers":["bee-1","bee-2"],"receipt_ids":["rcpt-1","rcpt-2"]}
func (o ops) verifyCommunityQuorum(ctx context.Context, in *communityQuorumVerifyReq) (*QuorumDecision, error) {
	if _, _, err := scope(ctx); err != nil {
		return nil, err
	}
	if o.State.receipts == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "compute receipt signer unavailable (fail-closed)")
	}
	decision, err := VerifyQuorum(QuorumRequest{
		JobID:            in.JobID,
		WorkloadClass:    cmp.Or(strings.TrimSpace(in.WorkloadClass), WorkloadClassOSSCI),
		PromotionKind:    in.PromotionKind,
		TrustedPublicKey: o.State.receipts.PublicKey(),
		Submissions:      in.Submissions,
	})
	if err != nil && !errors.Is(err, ErrQuorumInsufficientWorkers) {
		return nil, mapWorkerBeeError(err)
	}
	return decision, nil
}
