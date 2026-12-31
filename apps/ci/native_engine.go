// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ci

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	upstream "hanzo.ai/ci"
	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/orm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	zaplib "lux.network/zap"
)

const (
	ciRunKind = "ci-run"
	ciJobKind = "ci-job"

	// DefaultRunnerNamespace is the isolated Kubernetes namespace where ephemeral
	// native CI hanzo-vm runner Jobs execute (overridable via CLOUD_PLATFORM_RUNNER_NS).
	DefaultRunnerNamespace = "hanzo-ci"
	// EnvPlatformRunnerNamespace overrides the Kubernetes namespace for CI runner Jobs.
	EnvPlatformRunnerNamespace = "CLOUD_PLATFORM_RUNNER_NS"
	// NativeVMRuntimeClass is the single canonical native Hanzo VM RuntimeClass
	// (handler "hanzo-vm" on KVM-qualified nodes).
	NativeVMRuntimeClass = "vm"
	// NativeVMNodeLabel selects KVM-qualified nodes for hanzo-vm runner pods.
	NativeVMNodeLabel = "hanzo.ai/kvm"
	// DefaultNativeRunnerImage is the unified Native Hanzo OS Runner image.
	DefaultNativeRunnerImage = "oci.hanzo.ai/hanzoai/runner:1.0.2"
	// DefaultNativeCallbackZAPURL is the Pure-PQ binary ZAP callback address
	// advertised to ephemeral hanzo-vm CI runners.
	DefaultNativeCallbackZAPURL = "zap+pq://cloud.hanzo.zt:9651"
	// NativeCIStatusCallbackOpID is the Pure-PQ ZAP 0x82 OpRequest op identifier
	// for ephemeral runner status/exit/log-key callbacks.
	NativeCIStatusCallbackOpID = "POST /v1/ci/native/callback"
	// NativeCILogStreamOpID is the Pure-PQ ZAP 0x82/0x84 stream op identifier
	// for incremental runner log frames.
	NativeCILogStreamOpID = "POST /v1/ci/native/logs"

	// Canonical CI run and job lifecycle statuses.
	StatusQueued     = "queued"
	StatusWaiting    = "waiting"
	StatusInProgress = "in_progress"
	StatusCompleted  = "completed"

	// Canonical CI terminal conclusions.
	ConclusionSuccess   = "success"
	ConclusionFailure   = "failure"
	ConclusionCancelled = "cancelled"
	ConclusionSkipped   = "skipped"

	nativeRunnerUID      = int64(1000)
	nativeRunnerGID      = int64(1000)
	nativeRunnerDeadline = int64(3 * 60 * 60)
	nativeRunnerTTL      = int64(600)
	maxNativeLogTail     = 64 << 10
)

var (
	// ErrRunNotFound is returned when a native CIRun does not exist within the caller's org.
	ErrRunNotFound = errors.New("ci native: run not found")
	// ErrJobNotFound is returned when a native CIJob does not exist within the caller's org.
	ErrJobNotFound = errors.New("ci native: job not found")
	// ErrCrossOrgAccess is returned fail-closed when an operation attempts to read
	// or mutate another org's CI run or job state.
	ErrCrossOrgAccess = errors.New("ci native: cross-org access refused")
	// ErrInvalidNativeRuntime is returned fail-closed when a retired or non-vm
	// RuntimeClass is requested for an ephemeral CI runner Job.
	ErrInvalidNativeRuntime = errors.New("ci native: runtimeClassName must be canonical \"vm\" (hanzo-vm)")
	// ErrInvalidZAPCallback is returned fail-closed when a runner callback URL uses
	// legacy ZAP-HTTP/1.0 or any non-Pure-PQ ZAP scheme.
	ErrInvalidZAPCallback = errors.New("ci native: callback URL must use Pure-PQ binary ZAP (zap+pq://)")
)

func init() {
	orm.Register[CIRun](ciRunKind, orm.WithStringKey[CIRun]())
	orm.Register[CIJob](ciJobKind, orm.WithStringKey[CIJob]())
}

// CIRun is one native workflow execution stored via hanzo.ai/orm and keyed
// deterministically by (org, repo, commit_sha, run_number).
type CIRun struct {
	orm.Model[CIRun]

	RunID       int64     `json:"runId" orm:"index"`
	RunNumber   int       `json:"runNumber"`
	Attempt     int       `json:"attempt"`
	Org         string    `json:"org" orm:"index"`
	Repo        string    `json:"repo" orm:"index"`
	Workflow    string    `json:"workflow"`
	WorkflowKey string    `json:"workflowKey,omitempty"`
	Title       string    `json:"title,omitempty"`
	Event       string    `json:"event"`
	Ref         string    `json:"ref" orm:"index"`
	CommitSHA   string    `json:"commitSha" orm:"index"`
	Actor       string    `json:"actor,omitempty"`
	Status      string    `json:"status" orm:"index"`
	Conclusion  string    `json:"conclusion,omitempty"`
	URL         string    `json:"url,omitempty"`
	StartedAt   time.Time `json:"startedAt,omitempty"`
	EndedAt     time.Time `json:"endedAt,omitempty"`
}

// CIJob is one job node in a native CIRun DAG stored via hanzo.ai/orm.
type CIJob struct {
	orm.Model[CIJob]

	JobID      int64             `json:"jobId" orm:"index"`
	RunID      int64             `json:"runId" orm:"index"`
	RunNumber  int               `json:"runNumber"`
	Org        string            `json:"org" orm:"index"`
	Repo       string            `json:"repo" orm:"index"`
	Workflow   string            `json:"workflow"`
	Ref        string            `json:"ref"`
	CommitSHA  string            `json:"commitSha"`
	JobKey     string            `json:"jobKey"`
	Name       string            `json:"name"`
	Needs      []string          `json:"needs,omitempty"`
	RunsOn     []string          `json:"runsOn,omitempty"`
	Image      string            `json:"image,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Steps      []WorkflowStep    `json:"steps,omitempty"`
	StepStates []StepDetail      `json:"stepStates,omitempty"`
	Runner     string            `json:"runner,omitempty"`
	K8sJobName string            `json:"k8sJobName,omitempty"`
	TrustPlane string            `json:"trustPlane,omitempty"`
	Sandbox    string            `json:"sandbox,omitempty"`
	Status     string            `json:"status" orm:"index"`
	Conclusion string            `json:"conclusion,omitempty"`
	ExitCode   int               `json:"exitCode"`
	LogS3Key   string            `json:"logS3Key,omitempty"`
	LogTail    string            `json:"logTail,omitempty"`
	Error      string            `json:"error,omitempty"`
	StartedAt  time.Time         `json:"startedAt,omitempty"`
	EndedAt    time.Time         `json:"endedAt,omitempty"`
}

// RunStore persists CIRun and CIJob records with strict multi-tenant org isolation.
type RunStore interface {
	NextID(ctx context.Context) (int64, error)
	NextRunNumber(ctx context.Context, org, repo string) (int, error)
	SaveRun(ctx context.Context, run *CIRun) error
	GetRun(ctx context.Context, org string, runID int64) (*CIRun, error)
	ListRuns(ctx context.Context, org, repo, ref string) ([]*CIRun, error)
	SaveJob(ctx context.Context, job *CIJob) error
	GetJob(ctx context.Context, org string, runID, jobID int64) (*CIJob, error)
	ListJobs(ctx context.Context, org string, runID int64) ([]*CIJob, error)
}

func runStoreKey(org, repo, commitSHA string, runNumber int) string {
	return fmt.Sprintf("run:%s:%s:%s:%d",
		strings.ToLower(strings.TrimSpace(org)),
		strings.ToLower(strings.TrimSpace(repo)),
		strings.ToLower(strings.TrimSpace(commitSHA)),
		runNumber,
	)
}

func jobStoreKey(org, repo string, runID int64, jobKey string) string {
	return fmt.Sprintf("job:%s:%s:%d:%s",
		strings.ToLower(strings.TrimSpace(org)),
		strings.ToLower(strings.TrimSpace(repo)),
		runID,
		strings.TrimSpace(jobKey),
	)
}

func normalizeOrg(org string) (string, error) {
	org = strings.TrimSpace(org)
	if org == "" {
		return "", fmt.Errorf("%w: org is required", ErrCrossOrgAccess)
	}
	return org, nil
}

func normalizeOrgRepo(org, repo string) (string, string, error) {
	org = strings.TrimSpace(org)
	repo = strings.TrimSpace(repo)
	if strings.Contains(repo, "/") {
		owner, name, ok := splitRepoArg("", repo)
		if !ok {
			return "", "", fmt.Errorf("ci native: malformed repo %q", repo)
		}
		if org == "" {
			org = owner
		} else if !strings.EqualFold(org, owner) {
			return "", "", fmt.Errorf("%w: repo owner %q does not match org %q", ErrCrossOrgAccess, owner, org)
		}
		repo = name
	}
	if org == "" {
		return "", "", fmt.Errorf("%w: org is required", ErrCrossOrgAccess)
	}
	if repo == "" {
		return "", "", errors.New("ci native: repo is required")
	}
	return org, repo, nil
}

func refsEqual(a, b string) bool {
	if a == b {
		return true
	}
	ka, sa := normalizeRef(a)
	kb, sb := normalizeRef(b)
	return ka == kb && sa == sb
}

func cloneCIRun(in *CIRun) *CIRun {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func cloneCIJob(in *CIJob) *CIJob {
	if in == nil {
		return nil
	}
	out := *in
	if in.Needs != nil {
		out.Needs = append([]string(nil), in.Needs...)
	}
	if in.RunsOn != nil {
		out.RunsOn = append([]string(nil), in.RunsOn...)
	}
	if in.Env != nil {
		out.Env = maps.Clone(in.Env)
	}
	if in.Steps != nil {
		out.Steps = make([]WorkflowStep, len(in.Steps))
		for i, st := range in.Steps {
			cp := st
			if st.With != nil {
				cp.With = maps.Clone(st.With)
			}
			if st.Env != nil {
				cp.Env = maps.Clone(st.Env)
			}
			out.Steps[i] = cp
		}
	}
	if in.StepStates != nil {
		out.StepStates = append([]StepDetail(nil), in.StepStates...)
	}
	return &out
}

func copyRunFields(dst, src *CIRun) {
	dst.RunID = src.RunID
	dst.RunNumber = src.RunNumber
	dst.Attempt = src.Attempt
	dst.Org = src.Org
	dst.Repo = src.Repo
	dst.Workflow = src.Workflow
	dst.WorkflowKey = src.WorkflowKey
	dst.Title = src.Title
	dst.Event = src.Event
	dst.Ref = src.Ref
	dst.CommitSHA = src.CommitSHA
	dst.Actor = src.Actor
	dst.Status = src.Status
	dst.Conclusion = src.Conclusion
	dst.URL = src.URL
	dst.StartedAt = src.StartedAt
	dst.EndedAt = src.EndedAt
	if !src.CreatedAt.IsZero() {
		dst.CreatedAt = src.CreatedAt
	}
}

func copyJobFields(dst, src *CIJob) {
	cp := cloneCIJob(src)
	dst.JobID = cp.JobID
	dst.RunID = cp.RunID
	dst.RunNumber = cp.RunNumber
	dst.Org = cp.Org
	dst.Repo = cp.Repo
	dst.Workflow = cp.Workflow
	dst.Ref = cp.Ref
	dst.CommitSHA = cp.CommitSHA
	dst.JobKey = cp.JobKey
	dst.Name = cp.Name
	dst.Needs = cp.Needs
	dst.RunsOn = cp.RunsOn
	dst.Image = cp.Image
	dst.Env = cp.Env
	dst.Steps = cp.Steps
	dst.StepStates = cp.StepStates
	dst.Runner = cp.Runner
	dst.K8sJobName = cp.K8sJobName
	dst.TrustPlane = cp.TrustPlane
	dst.Sandbox = cp.Sandbox
	dst.Status = cp.Status
	dst.Conclusion = cp.Conclusion
	dst.ExitCode = cp.ExitCode
	dst.LogS3Key = cp.LogS3Key
	dst.LogTail = cp.LogTail
	dst.Error = cp.Error
	dst.StartedAt = cp.StartedAt
	dst.EndedAt = cp.EndedAt
	if !cp.CreatedAt.IsZero() {
		dst.CreatedAt = cp.CreatedAt
	}
}

// ── hanzo.ai/orm RunStore ─────────────────────────────────────────────────────

// ORMRunStore backs RunStore with hanzo.ai/orm (PostgreSQL, hanzo-sql ZAP, or
// encrypted SQLite via orm.AdaptSQL).
type ORMRunStore struct {
	db     orm.DB
	raw    *sql.DB
	mu     sync.Mutex
	nextID int64
	seeded bool
}

// NewORMRunStore constructs an ORMRunStore over an existing orm.DB and builds
// the ci-run and ci-job indexes synchronously.
func NewORMRunStore(db orm.DB) (*ORMRunStore, error) {
	if db == nil {
		return nil, errors.New("ci native: orm.DB is required")
	}
	if err := orm.Ready(db, ciRunKind, ciJobKind); err != nil {
		return nil, fmt.Errorf("ci native: orm ready: %w", err)
	}
	return &ORMRunStore{db: db}, nil
}

// NewORMRunStoreFromSQL adapts a caller-owned *sql.DB (e.g. from cloud.OrgStore)
// into an ORMRunStore. Close closes raw.
func NewORMRunStoreFromSQL(raw *sql.DB) (*ORMRunStore, error) {
	if raw == nil {
		return nil, errors.New("ci native: sql.DB is required")
	}
	db, err := orm.AdaptSQL(raw)
	if err != nil {
		return nil, fmt.Errorf("ci native: adapt sql: %w", err)
	}
	st, err := NewORMRunStore(db)
	if err != nil {
		return nil, err
	}
	st.raw = raw
	return st, nil
}

// Close closes the underlying *sql.DB when created via NewORMRunStoreFromSQL.
func (s *ORMRunStore) Close() error {
	if s == nil || s.raw == nil {
		return nil
	}
	return s.raw.Close()
}

func (s *ORMRunStore) NextID(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.seeded {
		var maxID int64
		if runs, err := orm.TypedQuery[CIRun](s.db).GetAll(ctx); err == nil {
			for _, r := range runs {
				if r.RunID > maxID {
					maxID = r.RunID
				}
			}
		}
		if jobs, err := orm.TypedQuery[CIJob](s.db).GetAll(ctx); err == nil {
			for _, j := range jobs {
				if j.JobID > maxID {
					maxID = j.JobID
				}
			}
		}
		s.nextID = maxID
		s.seeded = true
	}
	s.nextID++
	return s.nextID, nil
}

func (s *ORMRunStore) NextRunNumber(ctx context.Context, org, repo string) (int, error) {
	normOrg, normRepo, err := normalizeOrgRepo(org, repo)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := orm.TypedQuery[CIRun](s.db).
		Filter("org=", normOrg).
		Filter("repo=", normRepo).
		GetAll(ctx)
	if err != nil {
		return 0, err
	}
	maxNum := 0
	for _, r := range rows {
		if !strings.EqualFold(r.Org, normOrg) || !strings.EqualFold(r.Repo, normRepo) {
			continue
		}
		if r.RunNumber > maxNum {
			maxNum = r.RunNumber
		}
	}
	return maxNum + 1, nil
}

func (s *ORMRunStore) SaveRun(ctx context.Context, run *CIRun) error {
	if run == nil {
		return errors.New("ci native: nil run")
	}
	normOrg, normRepo, err := normalizeOrgRepo(run.Org, run.Repo)
	if err != nil {
		return err
	}
	if strings.TrimSpace(run.CommitSHA) == "" || run.RunNumber <= 0 || run.RunID <= 0 {
		return errors.New("ci native: run requires positive runId, runNumber, and commitSha")
	}
	key := runStoreKey(normOrg, normRepo, run.CommitSHA, run.RunNumber)
	rec := orm.New[CIRun](s.db)
	copyRunFields(rec, run)
	rec.Org = normOrg
	rec.Repo = normRepo
	rec.SetId(key)
	if err := rec.PutCtx(ctx); err != nil {
		return err
	}
	run.Id_ = rec.Id_
	run.CreatedAt = rec.CreatedAt
	run.UpdatedAt = rec.UpdatedAt
	return nil
}

func (s *ORMRunStore) GetRun(ctx context.Context, org string, runID int64) (*CIRun, error) {
	normOrg, err := normalizeOrg(org)
	if err != nil {
		return nil, err
	}
	if runID <= 0 {
		return nil, ErrRunNotFound
	}
	rows, err := orm.TypedQuery[CIRun](s.db).
		Filter("org=", normOrg).
		Filter("runId=", runID).
		GetAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if strings.EqualFold(r.Org, normOrg) && r.RunID == runID {
			return cloneCIRun(r), nil
		}
	}
	return nil, ErrRunNotFound
}

func (s *ORMRunStore) ListRuns(ctx context.Context, org, repo, ref string) ([]*CIRun, error) {
	normOrg, err := normalizeOrg(org)
	if err != nil {
		return nil, err
	}
	normRepo := strings.TrimSpace(repo)
	if normRepo != "" {
		normOrg, normRepo, err = normalizeOrgRepo(normOrg, normRepo)
		if err != nil {
			return nil, err
		}
	}
	q := orm.TypedQuery[CIRun](s.db).Filter("org=", normOrg)
	if normRepo != "" {
		q = q.Filter("repo=", normRepo)
	}
	rows, err := q.GetAll(ctx)
	if err != nil {
		return nil, err
	}
	wantRef := strings.TrimSpace(ref)
	out := make([]*CIRun, 0, len(rows))
	for _, r := range rows {
		if !strings.EqualFold(r.Org, normOrg) {
			continue
		}
		if normRepo != "" && !strings.EqualFold(r.Repo, normRepo) {
			continue
		}
		if wantRef != "" && !refsEqual(r.Ref, wantRef) {
			continue
		}
		out = append(out, cloneCIRun(r))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RunID != out[j].RunID {
			return out[i].RunID > out[j].RunID
		}
		return out[i].RunNumber > out[j].RunNumber
	})
	return out, nil
}

func (s *ORMRunStore) SaveJob(ctx context.Context, job *CIJob) error {
	if job == nil {
		return errors.New("ci native: nil job")
	}
	normOrg, normRepo, err := normalizeOrgRepo(job.Org, job.Repo)
	if err != nil {
		return err
	}
	if job.RunID <= 0 || job.JobID <= 0 || strings.TrimSpace(job.JobKey) == "" {
		return errors.New("ci native: job requires positive runId, jobId, and jobKey")
	}
	key := jobStoreKey(normOrg, normRepo, job.RunID, job.JobKey)
	rec := orm.New[CIJob](s.db)
	copyJobFields(rec, job)
	rec.Org = normOrg
	rec.Repo = normRepo
	rec.SetId(key)
	if err := rec.PutCtx(ctx); err != nil {
		return err
	}
	job.Id_ = rec.Id_
	job.CreatedAt = rec.CreatedAt
	job.UpdatedAt = rec.UpdatedAt
	return nil
}

func (s *ORMRunStore) GetJob(ctx context.Context, org string, runID, jobID int64) (*CIJob, error) {
	normOrg, err := normalizeOrg(org)
	if err != nil {
		return nil, err
	}
	if runID <= 0 || jobID <= 0 {
		return nil, ErrJobNotFound
	}
	rows, err := orm.TypedQuery[CIJob](s.db).
		Filter("org=", normOrg).
		Filter("runId=", runID).
		Filter("jobId=", jobID).
		GetAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, j := range rows {
		if strings.EqualFold(j.Org, normOrg) && j.RunID == runID && j.JobID == jobID {
			return cloneCIJob(j), nil
		}
	}
	return nil, ErrJobNotFound
}

func (s *ORMRunStore) ListJobs(ctx context.Context, org string, runID int64) ([]*CIJob, error) {
	normOrg, err := normalizeOrg(org)
	if err != nil {
		return nil, err
	}
	if runID <= 0 {
		return nil, nil
	}
	rows, err := orm.TypedQuery[CIJob](s.db).
		Filter("org=", normOrg).
		Filter("runId=", runID).
		GetAll(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*CIJob, 0, len(rows))
	for _, j := range rows {
		if !strings.EqualFold(j.Org, normOrg) || j.RunID != runID {
			continue
		}
		out = append(out, cloneCIJob(j))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JobID < out[j].JobID })
	return out, nil
}

// ── In-Memory RunStore (tests & local dev) ────────────────────────────────────

// MemoryRunStore is a goroutine-safe in-memory RunStore enforcing the exact same
// (org, repo, commit_sha, run_number) keying and strict multi-tenant org
// isolation as ORMRunStore.
type MemoryRunStore struct {
	mu      sync.RWMutex
	nextID  atomic.Int64
	runNums map[string]int
	runs    map[string]*CIRun
	jobs    map[string]*CIJob
}

// NewMemoryRunStore constructs an empty in-memory RunStore.
func NewMemoryRunStore() *MemoryRunStore {
	return &MemoryRunStore{
		runNums: make(map[string]int),
		runs:    make(map[string]*CIRun),
		jobs:    make(map[string]*CIJob),
	}
}

func (m *MemoryRunStore) NextID(_ context.Context) (int64, error) {
	return m.nextID.Add(1), nil
}

func (m *MemoryRunStore) NextRunNumber(_ context.Context, org, repo string) (int, error) {
	normOrg, normRepo, err := normalizeOrgRepo(org, repo)
	if err != nil {
		return 0, err
	}
	k := strings.ToLower(normOrg) + "/" + strings.ToLower(normRepo)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runNums[k]++
	return m.runNums[k], nil
}

func (m *MemoryRunStore) SaveRun(_ context.Context, run *CIRun) error {
	if run == nil {
		return errors.New("ci native: nil run")
	}
	normOrg, normRepo, err := normalizeOrgRepo(run.Org, run.Repo)
	if err != nil {
		return err
	}
	if strings.TrimSpace(run.CommitSHA) == "" || run.RunNumber <= 0 || run.RunID <= 0 {
		return errors.New("ci native: run requires positive runId, runNumber, and commitSha")
	}
	cp := cloneCIRun(run)
	cp.Org = normOrg
	cp.Repo = normRepo
	key := runStoreKey(normOrg, normRepo, cp.CommitSHA, cp.RunNumber)
	cp.Id_ = key
	now := time.Now().UTC()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	cp.UpdatedAt = now

	m.mu.Lock()
	m.runs[key] = cp
	m.mu.Unlock()

	run.Id_ = cp.Id_
	run.CreatedAt = cp.CreatedAt
	run.UpdatedAt = cp.UpdatedAt
	return nil
}

func (m *MemoryRunStore) GetRun(_ context.Context, org string, runID int64) (*CIRun, error) {
	normOrg, err := normalizeOrg(org)
	if err != nil {
		return nil, err
	}
	if runID <= 0 {
		return nil, ErrRunNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, r := range m.runs {
		if strings.EqualFold(r.Org, normOrg) && r.RunID == runID {
			return cloneCIRun(r), nil
		}
	}
	return nil, ErrRunNotFound
}

func (m *MemoryRunStore) ListRuns(_ context.Context, org, repo, ref string) ([]*CIRun, error) {
	normOrg, err := normalizeOrg(org)
	if err != nil {
		return nil, err
	}
	normRepo := strings.TrimSpace(repo)
	if normRepo != "" {
		normOrg, normRepo, err = normalizeOrgRepo(normOrg, normRepo)
		if err != nil {
			return nil, err
		}
	}
	wantRef := strings.TrimSpace(ref)

	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*CIRun
	for _, r := range m.runs {
		if !strings.EqualFold(r.Org, normOrg) {
			continue
		}
		if normRepo != "" && !strings.EqualFold(r.Repo, normRepo) {
			continue
		}
		if wantRef != "" && !refsEqual(r.Ref, wantRef) {
			continue
		}
		out = append(out, cloneCIRun(r))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RunID != out[j].RunID {
			return out[i].RunID > out[j].RunID
		}
		return out[i].RunNumber > out[j].RunNumber
	})
	return out, nil
}

func (m *MemoryRunStore) SaveJob(_ context.Context, job *CIJob) error {
	if job == nil {
		return errors.New("ci native: nil job")
	}
	normOrg, normRepo, err := normalizeOrgRepo(job.Org, job.Repo)
	if err != nil {
		return err
	}
	if job.RunID <= 0 || job.JobID <= 0 || strings.TrimSpace(job.JobKey) == "" {
		return errors.New("ci native: job requires positive runId, jobId, and jobKey")
	}
	cp := cloneCIJob(job)
	cp.Org = normOrg
	cp.Repo = normRepo
	key := jobStoreKey(normOrg, normRepo, cp.RunID, cp.JobKey)
	cp.Id_ = key
	now := time.Now().UTC()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	cp.UpdatedAt = now

	m.mu.Lock()
	m.jobs[key] = cp
	m.mu.Unlock()

	job.Id_ = cp.Id_
	job.CreatedAt = cp.CreatedAt
	job.UpdatedAt = cp.UpdatedAt
	return nil
}

func (m *MemoryRunStore) GetJob(_ context.Context, org string, runID, jobID int64) (*CIJob, error) {
	normOrg, err := normalizeOrg(org)
	if err != nil {
		return nil, err
	}
	if runID <= 0 || jobID <= 0 {
		return nil, ErrJobNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, j := range m.jobs {
		if strings.EqualFold(j.Org, normOrg) && j.RunID == runID && j.JobID == jobID {
			return cloneCIJob(j), nil
		}
	}
	return nil, ErrJobNotFound
}

func (m *MemoryRunStore) ListJobs(_ context.Context, org string, runID int64) ([]*CIJob, error) {
	normOrg, err := normalizeOrg(org)
	if err != nil {
		return nil, err
	}
	if runID <= 0 {
		return nil, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*CIJob
	for _, j := range m.jobs {
		if strings.EqualFold(j.Org, normOrg) && j.RunID == runID {
			out = append(out, cloneCIJob(j))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JobID < out[j].JobID })
	return out, nil
}

// ── Ephemeral hanzo-vm Job Dispatcher & Pure-PQ ZAP Callbacks ─────────────────

// JobSpec is the self-contained specification passed to JobDispatcher to spawn
// one ephemeral hanzo-vm sandbox Job. Zero legacy Actions runner RPC fields.
type JobSpec struct {
	Org            string            `json:"org"`
	Repo           string            `json:"repo"`
	RunID          int64             `json:"runId"`
	RunNumber      int               `json:"runNumber"`
	JobID          int64             `json:"jobId"`
	JobKey         string            `json:"jobKey"`
	JobName        string            `json:"jobName"`
	Workflow       string            `json:"workflow"`
	Ref            string            `json:"ref"`
	CommitSHA      string            `json:"commitSha"`
	RunsOn         []string          `json:"runsOn,omitempty"`
	Image          string            `json:"image"`
	Env            map[string]string `json:"env,omitempty"`
	Steps          []WorkflowStep    `json:"steps"`
	Namespace      string            `json:"namespace"`
	RuntimeClass   string            `json:"runtimeClass"`
	CallbackZAPURL string            `json:"callbackZapUrl"`
	TrustPlane     string            `json:"trustPlane"`
	Sandbox        string            `json:"sandbox"`
}

// JobDispatcher spawns ephemeral hanzo-vm runner Jobs for ready workflow jobs.
type JobDispatcher interface {
	Dispatch(ctx context.Context, spec JobSpec) (string, error)
}

// K8sJobCreator creates a Kubernetes batch/v1 Job in the target namespace.
type K8sJobCreator interface {
	CreateJob(ctx context.Context, namespace string, job *unstructured.Unstructured) (string, error)
}

// HanzoVMJobDispatcher implements JobDispatcher by compiling each JobSpec into
// a hardened ephemeral batch/v1 Job targeting RuntimeClassName "vm" (hanzo-vm)
// in CLOUD_PLATFORM_RUNNER_NS (default "hanzo-ci") with Pure-PQ ZAP callbacks.
type HanzoVMJobDispatcher struct {
	creator        K8sJobCreator
	namespace      string
	callbackZAPURL string
}

// NewHanzoVMJobDispatcher constructs a HanzoVMJobDispatcher.
func NewHanzoVMJobDispatcher(creator K8sJobCreator, namespace, callbackZAPURL string) *HanzoVMJobDispatcher {
	return &HanzoVMJobDispatcher{
		creator:        creator,
		namespace:      strings.TrimSpace(namespace),
		callbackZAPURL: strings.TrimSpace(callbackZAPURL),
	}
}

// ResolveRunnerNamespace returns CLOUD_PLATFORM_RUNNER_NS when set, otherwise
// DefaultRunnerNamespace ("hanzo-ci").
func ResolveRunnerNamespace() string {
	if ns := strings.TrimSpace(os.Getenv(EnvPlatformRunnerNamespace)); ns != "" {
		return ns
	}
	return DefaultRunnerNamespace
}

// ValidateZAPCallbackURL ensures the callback endpoint uses Pure-PQ binary ZAP
// (0x82/0x83/0x84) and rejects legacy ZAP-HTTP/1.0 or plaintext HTTP fail-closed.
func ValidateZAPCallbackURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%w: empty callback URL", ErrInvalidZAPCallback)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: malformed URL %q", ErrInvalidZAPCallback, raw)
	}
	if zt.IsZapHTTPScheme(u.Scheme) {
		return fmt.Errorf("%w: %v", ErrInvalidZAPCallback, zt.ErrZapHTTPForbidden)
	}
	if !zt.IsZAPScheme(u.Scheme) {
		return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidZAPCallback, u.Scheme)
	}
	return nil
}

// Dispatch builds and submits an ephemeral hanzo-vm Kubernetes Job for spec.
func (d *HanzoVMJobDispatcher) Dispatch(ctx context.Context, spec JobSpec) (string, error) {
	if d == nil || d.creator == nil {
		return "", errors.New("ci native: k8s job creator is not configured")
	}
	if strings.TrimSpace(spec.Namespace) == "" {
		if d.namespace != "" {
			spec.Namespace = d.namespace
		} else {
			spec.Namespace = ResolveRunnerNamespace()
		}
	}
	if strings.TrimSpace(spec.CallbackZAPURL) == "" {
		if d.callbackZAPURL != "" {
			spec.CallbackZAPURL = d.callbackZAPURL
		} else {
			spec.CallbackZAPURL = DefaultNativeCallbackZAPURL
		}
	}
	manifest, err := BuildHanzoVMJobManifest(spec)
	if err != nil {
		return "", err
	}
	return d.creator.CreateJob(ctx, manifest.GetNamespace(), manifest)
}

// BuildHanzoVMJobManifest compiles a JobSpec into a hardened ephemeral batch/v1
// Job manifest pinned to RuntimeClassName "vm" (handler hanzo-vm) and Pure-PQ
// ZAP status/log callbacks (0x82/0x84), with zero legacy runner RPC env vars.
func BuildHanzoVMJobManifest(spec JobSpec) (*unstructured.Unstructured, error) {
	normOrg, normRepo, err := normalizeOrgRepo(spec.Org, spec.Repo)
	if err != nil {
		return nil, err
	}
	if spec.RunID <= 0 || spec.JobID <= 0 || strings.TrimSpace(spec.JobKey) == "" || strings.TrimSpace(spec.CommitSHA) == "" {
		return nil, errors.New("ci native: job spec requires runId, jobId, jobKey, and commitSha")
	}
	rc := strings.TrimSpace(spec.RuntimeClass)
	if rc == "" {
		rc = NativeVMRuntimeClass
	}
	if rc != NativeVMRuntimeClass {
		return nil, fmt.Errorf("%w: refusing %q", ErrInvalidNativeRuntime, rc)
	}
	cbURL := strings.TrimSpace(spec.CallbackZAPURL)
	if cbURL == "" {
		cbURL = DefaultNativeCallbackZAPURL
	}
	if err := ValidateZAPCallbackURL(cbURL); err != nil {
		return nil, err
	}
	ns := strings.TrimSpace(spec.Namespace)
	if ns == "" {
		ns = ResolveRunnerNamespace()
	}
	image := strings.TrimSpace(spec.Image)
	if image == "" {
		image = DefaultNativeRunnerImage
	}
	trustPlane := strings.TrimSpace(spec.TrustPlane)
	if trustPlane == "" {
		trustPlane = TrustPlaneCorpPrivate
	}

	stepsJSON, err := json.Marshal(spec.Steps)
	if err != nil {
		return nil, fmt.Errorf("ci native: marshal steps: %w", err)
	}

	envList := []any{
		map[string]any{"name": "HANZO_CI_MODE", "value": "native"},
		map[string]any{"name": "HANZO_CI_ORG", "value": normOrg},
		map[string]any{"name": "HANZO_CI_REPO", "value": normRepo},
		map[string]any{"name": "HANZO_CI_RUN_ID", "value": strconv.FormatInt(spec.RunID, 10)},
		map[string]any{"name": "HANZO_CI_RUN_NUMBER", "value": strconv.Itoa(spec.RunNumber)},
		map[string]any{"name": "HANZO_CI_JOB_ID", "value": strconv.FormatInt(spec.JobID, 10)},
		map[string]any{"name": "HANZO_CI_JOB_KEY", "value": spec.JobKey},
		map[string]any{"name": "HANZO_CI_REF", "value": spec.Ref},
		map[string]any{"name": "HANZO_CI_COMMIT_SHA", "value": spec.CommitSHA},
		map[string]any{"name": "HANZO_CI_ZAP_CALLBACK", "value": cbURL},
		map[string]any{"name": "HANZO_CI_ZAP_OP_STATUS", "value": NativeCIStatusCallbackOpID},
		map[string]any{"name": "HANZO_CI_ZAP_OP_LOGS", "value": NativeCILogStreamOpID},
		map[string]any{"name": "HANZO_CI_ZAP_WIRE", "value": "0x82/0x83/0x84"},
		map[string]any{"name": "HANZO_CI_STEPS_JSON", "value": string(stepsJSON)},
		map[string]any{"name": "GIT_TERMINAL_PROMPT", "value": "0"},
	}
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(k)), "HANZO_CI_") {
				continue
			}
			envList = append(envList, map[string]any{"name": k, "value": spec.Env[k]})
		}
	}

	nodeSelector := map[string]any{
		NativeVMNodeLabel: "true",
	}
	if arch := detectRunnerArch(spec.RunsOn); arch != "" {
		nodeSelector["kubernetes.io/arch"] = arch
	}

	jobName := sanitizeK8sJobName(fmt.Sprintf("ci-%d-%d-%s", spec.RunID, spec.JobID, spec.JobKey))
	labels := map[string]any{
		"hanzo.ai/org":         sanitizeK8sLabel(normOrg),
		"hanzo.ai/managed-by":  "ci-native",
		"hanzo.ai/ci-run":      strconv.FormatInt(spec.RunID, 10),
		"hanzo.ai/ci-job":      strconv.FormatInt(spec.JobID, 10),
		"hanzo.ai/trust-plane": sanitizeK8sLabel(trustPlane),
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "batch/v1",
			"kind":       "Job",
			"metadata": map[string]any{
				"name":      jobName,
				"namespace": ns,
				"labels":    labels,
				"annotations": map[string]any{
					"hanzo.ai/repo":         normOrg + "/" + normRepo,
					"hanzo.ai/workflow":     spec.Workflow,
					"hanzo.ai/commit":       spec.CommitSHA,
					"hanzo.ai/zap-callback": cbURL,
				},
			},
			"spec": map[string]any{
				"backoffLimit":            int64(0),
				"activeDeadlineSeconds":   nativeRunnerDeadline,
				"ttlSecondsAfterFinished": nativeRunnerTTL,
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": labels,
						"annotations": map[string]any{
							"cluster-autoscaler.kubernetes.io/safe-to-evict": "false",
						},
					},
					"spec": map[string]any{
						"runtimeClassName":             NativeVMRuntimeClass,
						"nodeSelector":                 nodeSelector,
						"priorityClassName":            "hanzo-ci",
						"restartPolicy":                "Never",
						"hostNetwork":                  false,
						"hostPID":                      false,
						"hostIPC":                      false,
						"automountServiceAccountToken": false,
						"enableServiceLinks":           false,
						"securityContext": map[string]any{
							"runAsNonRoot":   true,
							"runAsUser":      nativeRunnerUID,
							"runAsGroup":     nativeRunnerGID,
							"fsGroup":        nativeRunnerGID,
							"seccompProfile": map[string]any{"type": "RuntimeDefault"},
						},
						"containers": []any{
							map[string]any{
								"name":  "runner",
								"image": image,
								"env":   envList,
								"securityContext": map[string]any{
									"privileged":               false,
									"allowPrivilegeEscalation": false,
									"runAsNonRoot":             true,
									"runAsUser":                nativeRunnerUID,
									"runAsGroup":               nativeRunnerGID,
									"capabilities":             map[string]any{"drop": []any{"ALL"}},
									"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
								},
							},
						},
					},
				},
			},
		},
	}, nil
}

func detectRunnerArch(labels []string) string {
	for _, raw := range labels {
		for part := range strings.SplitSeq(strings.ToLower(strings.TrimSpace(raw)), "-") {
			switch part {
			case "arm64", "aarch64":
				return "arm64"
			case "amd64", "x64", "x86_64":
				return "amd64"
			}
		}
	}
	return ""
}

func sanitizeK8sJobName(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(raw) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 63 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "ci-job"
	}
	return out
}

func sanitizeK8sLabel(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		if b.Len() >= 63 {
			break
		}
	}
	out := strings.Trim(b.String(), "-_.")
	if out == "" {
		return "unknown"
	}
	return out
}

// ── Pure-PQ ZAP binary wire helpers (0x82 / 0x83 / 0x84) ──────────────────────

// EncodeJobUpdateZAP encodes a JobUpdate callback into a Pure-PQ ZAP 0x82
// OpRequest binary message carrying TenantID for cross-tenant verification.
func EncodeJobUpdateZAP(upd JobUpdate) ([]byte, error) {
	normOrg, err := normalizeOrg(upd.Org)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(upd)
	if err != nil {
		return nil, fmt.Errorf("ci native: marshal job update: %w", err)
	}
	req := zt.OpRequest{
		OpID:     NativeCIStatusCallbackOpID,
		TenantID: normOrg,
		StreamID: fmt.Sprintf("%s/%d/%d", normOrg, upd.RunID, upd.JobID),
		Headers: []zt.HeaderPair{
			{Key: "content-type", Value: "application/json"},
			{Key: "x-ci-wire", Value: "native-pq-zap"},
		},
		Payload: payload,
	}
	return zt.BuildOpRequestBytes(req), nil
}

// DecodeJobUpdateZAP decodes a Pure-PQ ZAP 0x82 OpRequest message into a
// JobUpdate, verifying the OpID and cross-checking TenantID against Org fail-closed.
func DecodeJobUpdateZAP(raw []byte) (JobUpdate, error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return JobUpdate{}, fmt.Errorf("ci native: parse zap callback: %w", err)
	}
	req, err := zt.ReadOpRequest(msg)
	if err != nil {
		return JobUpdate{}, fmt.Errorf("ci native: read zap op request: %w", err)
	}
	if req.OpID != NativeCIStatusCallbackOpID {
		return JobUpdate{}, fmt.Errorf("ci native: unexpected zap op %q, want %q", req.OpID, NativeCIStatusCallbackOpID)
	}
	var upd JobUpdate
	if err := json.Unmarshal(req.Payload, &upd); err != nil {
		return JobUpdate{}, fmt.Errorf("ci native: decode job update payload: %w", err)
	}
	if strings.TrimSpace(req.TenantID) == "" || !strings.EqualFold(strings.TrimSpace(req.TenantID), strings.TrimSpace(upd.Org)) {
		return JobUpdate{}, fmt.Errorf("%w: zap tenant %q does not match payload org %q", ErrCrossOrgAccess, req.TenantID, upd.Org)
	}
	return upd, nil
}

// EncodeJobLogStreamFrameZAP packs one incremental runner log chunk into a
// Pure-PQ ZAP 0x84 StreamFrame binary message.
func EncodeJobLogStreamFrameZAP(streamID string, seq uint64, chunk []byte, eof bool) []byte {
	flags := zt.StreamFlagData
	if eof {
		flags |= zt.StreamFlagEnd
	}
	return zt.BuildStreamFrameBytes(zt.StreamFrame{
		StreamID: streamID,
		Seq:      seq,
		Flags:    flags,
		Data:     chunk,
	})
}

// DecodeJobLogStreamFrameZAP decodes a Pure-PQ ZAP 0x84 StreamFrame binary message.
func DecodeJobLogStreamFrameZAP(raw []byte) (zt.StreamFrame, error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return zt.StreamFrame{}, fmt.Errorf("ci native: parse zap log frame: %w", err)
	}
	return zt.ReadStreamFrame(msg)
}

// ── NativeEngine ──────────────────────────────────────────────────────────────

// PushEvent triggers native hanzo.yml workflow evaluation and dispatch.
type PushEvent struct {
	Org           string
	Repo          string
	Ref           string
	CommitSHA     string
	Actor         string
	Title         string
	Event         string
	Visibility    string
	HasSecrets    bool
	WorkloadClass string
	Files         []string
	WorkflowPath  string
	WorkflowYAML  []byte
	Workflows     map[string][]byte
}

// JobUpdate carries an ephemeral runner callback reporting lifecycle progress,
// exit code, and S3 log pointer for one CIJob.
type JobUpdate struct {
	Org        string       `json:"org"`
	Repo       string       `json:"repo,omitempty"`
	RunID      int64        `json:"runId"`
	JobID      int64        `json:"jobId"`
	Runner     string       `json:"runner,omitempty"`
	Status     string       `json:"status"`
	Conclusion string       `json:"conclusion,omitempty"`
	ExitCode   int          `json:"exitCode"`
	LogS3Key   string       `json:"logS3Key,omitempty"`
	LogTail    string       `json:"logTail,omitempty"`
	Steps      []StepDetail `json:"steps,omitempty"`
	Error      string       `json:"error,omitempty"`
	At         time.Time    `json:"at,omitempty"`
}

// NativeEngineOption configures optional NativeEngine settings.
type NativeEngineOption func(*NativeEngine)

// WithNativeClock overrides the wall clock used by NativeEngine (for tests).
func WithNativeClock(fn func() time.Time) NativeEngineOption {
	return func(e *NativeEngine) {
		if fn != nil {
			e.now = fn
		}
	}
}

// WithRunnerNamespace pins the Kubernetes namespace for ephemeral hanzo-vm Jobs.
func WithRunnerNamespace(ns string) NativeEngineOption {
	return func(e *NativeEngine) {
		e.runnerNS = strings.TrimSpace(ns)
	}
}

// WithCallbackZAPURL sets the Pure-PQ ZAP callback address advertised to runners.
func WithCallbackZAPURL(zapURL string) NativeEngineOption {
	return func(e *NativeEngine) {
		e.callbackZAPURL = strings.TrimSpace(zapURL)
	}
}

// NativeEngine orchestrates standalone native CI workflows: parsing hanzo.yml,
// persisting CIRun/CIJob DAG state via RunStore (hanzo.ai/orm), dispatching ready
// jobs to ephemeral hanzo-vm sandboxes, and advancing the DAG on Pure-PQ ZAP
// callbacks.
type NativeEngine struct {
	mu             sync.Mutex
	store          RunStore
	dispatcher     JobDispatcher
	runnerNS       string
	callbackZAPURL string
	now            func() time.Time
}

// NewNativeEngine creates a NativeEngine over store and dispatcher.
func NewNativeEngine(store RunStore, dispatcher JobDispatcher, opts ...NativeEngineOption) *NativeEngine {
	e := &NativeEngine{
		store:          store,
		dispatcher:     dispatcher,
		callbackZAPURL: DefaultNativeCallbackZAPURL,
		now:            time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

func (e *NativeEngine) namespace() string {
	if e != nil && e.runnerNS != "" {
		return e.runnerNS
	}
	return ResolveRunnerNamespace()
}

func (e *NativeEngine) clock() time.Time {
	if e != nil && e.now != nil {
		return e.now().UTC()
	}
	return time.Now().UTC()
}

type workflowSource struct {
	path string
	raw  []byte
}

// TriggerPush evaluates matching workflows for ev, persists CIRun + CIJob DAG
// rows under strict org isolation, and dispatches all initially ready root jobs.
func (e *NativeEngine) TriggerPush(ctx context.Context, ev PushEvent) ([]*CIRun, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("ci native: run store is not configured")
	}
	org, repo, err := normalizeOrgRepo(ev.Org, ev.Repo)
	if err != nil {
		return nil, err
	}
	ref := strings.TrimSpace(ev.Ref)
	sha := strings.TrimSpace(ev.CommitSHA)
	if ref == "" || sha == "" {
		return nil, errors.New("ci native: push event requires ref and commitSha")
	}

	sources := collectWorkflowSources(ev)
	if len(sources) == 0 {
		return nil, nil
	}

	eventName := strings.TrimSpace(ev.Event)
	if eventName == "" {
		eventName = "push"
	}
	trig := TriggerEvent{
		Event: eventName,
		Ref:   ref,
		Files: ev.Files,
	}

	type parsedEntry struct {
		path  string
		wf    *Workflow
		order []string
	}
	matched := make([]parsedEntry, 0, len(sources))
	for _, src := range sources {
		wf, err := ParseWorkflow(src.raw)
		if err != nil {
			return nil, fmt.Errorf("workflow %s: %w", src.path, err)
		}
		if !wf.Matches(trig) {
			continue
		}
		order, err := wf.TopologicalOrder()
		if err != nil {
			return nil, fmt.Errorf("workflow %s: %w", src.path, err)
		}
		matched = append(matched, parsedEntry{path: src.path, wf: wf, order: order})
	}
	if len(matched) == 0 {
		return nil, nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	trustPlane := ClassifyCIRunPlane(CIRunIsolationSpec{
		Org:           org,
		Repo:          org + "/" + repo,
		Visibility:    ev.Visibility,
		HasSecrets:    ev.HasSecrets,
		WorkloadClass: ev.WorkloadClass,
	})

	createdRuns := make([]*CIRun, 0, len(matched))
	for _, item := range matched {
		now := e.clock()
		runID, err := e.store.NextID(ctx)
		if err != nil {
			return nil, err
		}
		runNum, err := e.store.NextRunNumber(ctx, org, repo)
		if err != nil {
			return nil, err
		}
		wfLabel := item.path
		if wfLabel == "" {
			wfLabel = item.wf.Name
		}
		title := strings.TrimSpace(ev.Title)
		if title == "" {
			title = item.wf.Name
		}
		run := &CIRun{
			RunID:       runID,
			RunNumber:   runNum,
			Attempt:     1,
			Org:         org,
			Repo:        repo,
			Workflow:    wfLabel,
			WorkflowKey: item.wf.Name,
			Title:       title,
			Event:       eventName,
			Ref:         ref,
			CommitSHA:   sha,
			Actor:       strings.TrimSpace(ev.Actor),
			Status:      StatusQueued,
			StartedAt:   now,
		}
		if err := e.store.SaveRun(ctx, run); err != nil {
			return nil, err
		}

		rootJobs := make([]*CIJob, 0, len(item.order))
		for _, jobKey := range item.order {
			spec := item.wf.Jobs[jobKey]
			jobID, err := e.store.NextID(ctx)
			if err != nil {
				return nil, err
			}
			initialStatus := StatusWaiting
			if len(spec.Needs) == 0 {
				initialStatus = StatusQueued
			}
			stepStates := make([]StepDetail, 0, len(spec.Steps))
			for idx, st := range spec.Steps {
				stepName := strings.TrimSpace(st.Name)
				if stepName == "" {
					stepName = fmt.Sprintf("Step %d", idx+1)
				}
				stepStates = append(stepStates, StepDetail{
					Number: idx + 1,
					Name:   stepName,
					Status: initialStatus,
				})
			}
			mergedEnv := mergeEnvMaps(item.wf.Env, spec.Env)
			ciJob := &CIJob{
				JobID:      jobID,
				RunID:      runID,
				RunNumber:  runNum,
				Org:        org,
				Repo:       repo,
				Workflow:   wfLabel,
				Ref:        ref,
				CommitSHA:  sha,
				JobKey:     jobKey,
				Name:       spec.Name,
				Needs:      append([]string(nil), spec.Needs...),
				RunsOn:     append([]string(nil), spec.RunsOn...),
				Image:      spec.Image,
				Env:        mergedEnv,
				Steps:      spec.Steps,
				StepStates: stepStates,
				TrustPlane: trustPlane,
				Sandbox:    SandboxHanzoVM,
				Status:     initialStatus,
			}
			if err := e.store.SaveJob(ctx, ciJob); err != nil {
				return nil, err
			}
			if len(spec.Needs) == 0 {
				rootJobs = append(rootJobs, ciJob)
			}
		}

		if err := e.dispatchJobsLocked(ctx, run, rootJobs); err != nil {
			return nil, err
		}
		updatedRun, err := e.advanceRunLocked(ctx, run)
		if err != nil {
			return nil, err
		}
		createdRuns = append(createdRuns, updatedRun)
	}
	return createdRuns, nil
}

// HandleJobCallback processes a status/exit/log callback for one CIJob, advances
// the run's DAG to dispatch newly unblocked downstream jobs (or skip dependents
// of a failed job), and finalizes the parent CIRun when all jobs reach terminal state.
func (e *NativeEngine) HandleJobCallback(ctx context.Context, upd JobUpdate) (*CIRun, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("ci native: run store is not configured")
	}
	org, err := normalizeOrg(upd.Org)
	if err != nil {
		return nil, err
	}
	if upd.RunID <= 0 || upd.JobID <= 0 {
		return nil, errors.New("ci native: callback requires positive runId and jobId")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	run, err := e.store.GetRun(ctx, org, upd.RunID)
	if err != nil {
		return nil, err
	}
	if upd.Repo != "" {
		_, normRepo, rerr := normalizeOrgRepo(org, upd.Repo)
		if rerr != nil {
			return nil, rerr
		}
		if !strings.EqualFold(normRepo, run.Repo) {
			return nil, fmt.Errorf("%w: callback repo %q does not match run repo %q", ErrCrossOrgAccess, upd.Repo, run.Repo)
		}
	}
	job, err := e.store.GetJob(ctx, org, upd.RunID, upd.JobID)
	if err != nil {
		return nil, err
	}

	now := upd.At.UTC()
	if now.IsZero() {
		now = e.clock()
	}

	status := strings.ToLower(strings.TrimSpace(upd.Status))
	conclusion := strings.ToLower(strings.TrimSpace(upd.Conclusion))
	if status == "" && conclusion != "" {
		status = StatusCompleted
	}
	if status == StatusCompleted && conclusion == "" {
		if upd.ExitCode == 0 && strings.TrimSpace(upd.Error) == "" {
			conclusion = ConclusionSuccess
		} else {
			conclusion = ConclusionFailure
		}
	}
	switch status {
	case StatusQueued, StatusWaiting, StatusInProgress, StatusCompleted:
	default:
		return nil, fmt.Errorf("ci native: invalid job status %q", upd.Status)
	}

	// Never regress a completed job back to queued or in_progress.
	if job.Status == StatusCompleted && status != StatusCompleted {
		return run, nil
	}

	job.Status = status
	if conclusion != "" {
		job.Conclusion = conclusion
	}
	if upd.Runner != "" {
		job.Runner = strings.TrimSpace(upd.Runner)
	}
	if upd.LogS3Key != "" {
		job.LogS3Key = strings.TrimSpace(upd.LogS3Key)
	}
	if upd.LogTail != "" {
		job.LogTail = trimLogTail(upd.LogTail, maxNativeLogTail)
	}
	if len(upd.Steps) > 0 {
		job.StepStates = append([]StepDetail(nil), upd.Steps...)
	}
	if upd.Error != "" {
		job.Error = upd.Error
	}
	if status == StatusInProgress || status == StatusCompleted {
		if job.StartedAt.IsZero() {
			job.StartedAt = now
		}
	}
	if status == StatusCompleted {
		job.ExitCode = upd.ExitCode
		if job.EndedAt.IsZero() {
			job.EndedAt = now
		}
	}

	if err := e.store.SaveJob(ctx, job); err != nil {
		return nil, err
	}
	return e.advanceRunLocked(ctx, run)
}

// HandleZAPCallback decodes a Pure-PQ ZAP binary 0x82 OpRequest callback,
// applies HandleJobCallback, and returns a Pure-PQ ZAP binary 0x83 OpResponse.
func (e *NativeEngine) HandleZAPCallback(ctx context.Context, raw []byte) ([]byte, error) {
	upd, err := DecodeJobUpdateZAP(raw)
	if err != nil {
		status := uint32(http.StatusBadRequest)
		if errors.Is(err, ErrCrossOrgAccess) {
			status = http.StatusForbidden
		}
		return zt.BuildOpResponseBytes(zt.OpResponse{
			Status:  status,
			Payload: []byte(err.Error()),
		}), err
	}
	run, err := e.HandleJobCallback(ctx, upd)
	if err != nil {
		status := uint32(http.StatusInternalServerError)
		switch {
		case errors.Is(err, ErrCrossOrgAccess):
			status = http.StatusForbidden
		case errors.Is(err, ErrRunNotFound), errors.Is(err, ErrJobNotFound):
			status = http.StatusNotFound
		}
		return zt.BuildOpResponseBytes(zt.OpResponse{
			Status:  status,
			Payload: []byte(err.Error()),
		}), err
	}
	body, err := json.Marshal(run)
	if err != nil {
		return nil, err
	}
	return zt.BuildOpResponseBytes(zt.OpResponse{
		Status:  http.StatusOK,
		Headers: []zt.HeaderPair{{Key: "content-type", Value: "application/json"}},
		Payload: body,
	}), nil
}

// ListRunsByRef returns the canonical *upstream.Executions runs view for
// (org, repo, ref) directly from NativeEngine without dialing external Factory.
func (e *NativeEngine) ListRunsByRef(ctx context.Context, org, repo, ref string) (*upstream.Executions, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("ci native: run store is not configured")
	}
	normOrg, normRepo, err := normalizeOrgRepo(org, repo)
	if err != nil {
		return nil, err
	}
	runs, err := e.store.ListRuns(ctx, normOrg, normRepo, ref)
	if err != nil {
		return nil, err
	}
	out := &upstream.Executions{
		Executions: make([]upstream.Execution, 0, len(runs)),
		Repos:      1,
		Orgs:       []string{normOrg},
		FetchedAt:  e.clock(),
	}
	for _, r := range runs {
		out.Executions = append(out.Executions, executionFromNative(r))
	}
	sortExecutions(out.Executions)
	return out, nil
}

// ListRunsForOrgs returns all native runs across the caller's authorized org
// namespaces, newest first.
func (e *NativeEngine) ListRunsForOrgs(ctx context.Context, orgs []string) (*upstream.Executions, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("ci native: run store is not configured")
	}
	out := &upstream.Executions{
		Executions: []upstream.Execution{},
		FetchedAt:  e.clock(),
	}
	repoSet := map[string]bool{}
	orgSet := map[string]bool{}
	for _, org := range orgs {
		org = strings.TrimSpace(org)
		if org == "" {
			continue
		}
		runs, err := e.store.ListRuns(ctx, org, "", "")
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			out.Executions = append(out.Executions, executionFromNative(r))
			repoSet[strings.ToLower(r.Org+"/"+r.Repo)] = true
			orgSet[r.Org] = true
		}
	}
	out.Repos = len(repoSet)
	if len(orgSet) > 0 {
		out.Orgs = make([]string, 0, len(orgSet))
		for k := range orgSet {
			out.Orgs = append(out.Orgs, k)
		}
		sort.Strings(out.Orgs)
	}
	sortExecutions(out.Executions)
	return out, nil
}

// GetRunDetail returns the canonical RunDetail view for one native CIRun.
func (e *NativeEngine) GetRunDetail(ctx context.Context, org, repo string, runID int64) (*RunDetail, error) {
	if e == nil || e.store == nil {
		return nil, ErrRunNotFound
	}
	normOrg, normRepo, err := normalizeOrgRepo(org, repo)
	if err != nil {
		return nil, err
	}
	run, err := e.store.GetRun(ctx, normOrg, runID)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(run.Repo, normRepo) {
		return nil, ErrRunNotFound
	}
	jobs, err := e.store.ListJobs(ctx, normOrg, runID)
	if err != nil {
		return nil, err
	}
	detail := buildNativeRunDetail(run, jobs)
	return &detail, nil
}

// GetRunJobs returns the canonical RunJobs breakdown for one native CIRun.
func (e *NativeEngine) GetRunJobs(ctx context.Context, org, repo string, runID int64) (*RunJobs, error) {
	if e == nil || e.store == nil {
		return nil, ErrRunNotFound
	}
	normOrg, normRepo, err := normalizeOrgRepo(org, repo)
	if err != nil {
		return nil, err
	}
	run, err := e.store.GetRun(ctx, normOrg, runID)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(run.Repo, normRepo) {
		return nil, ErrRunNotFound
	}
	jobs, err := e.store.ListJobs(ctx, normOrg, runID)
	if err != nil {
		return nil, err
	}
	outJobs := make([]JobDetail, 0, len(jobs))
	for _, j := range jobs {
		outJobs = append(outJobs, nativeJobDetail(j))
	}
	return &RunJobs{
		RunID:   run.RunID,
		Org:     run.Org,
		Repo:    run.Repo,
		Verdict: nativeVerdict(run, jobs),
		Total:   len(outJobs),
		Jobs:    outJobs,
	}, nil
}

// GetRunLogs returns bounded job logs for one native CIRun.
func (e *NativeEngine) GetRunLogs(ctx context.Context, org, repo string, runID int64, jobFilter string) (*RunLogs, error) {
	if e == nil || e.store == nil {
		return nil, ErrRunNotFound
	}
	normOrg, normRepo, err := normalizeOrgRepo(org, repo)
	if err != nil {
		return nil, err
	}
	run, err := e.store.GetRun(ctx, normOrg, runID)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(run.Repo, normRepo) {
		return nil, ErrRunNotFound
	}
	jobs, err := e.store.ListJobs(ctx, normOrg, runID)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, ErrJobNotFound
	}

	want := strings.TrimSpace(jobFilter)
	var selected []*CIJob
	if want != "" {
		for _, j := range jobs {
			if j.Name == want || j.JobKey == want || strconv.FormatInt(j.JobID, 10) == want {
				selected = append(selected, j)
			}
		}
		if len(selected) == 0 {
			return nil, ErrJobNotFound
		}
	} else {
		for _, j := range jobs {
			if j.Conclusion != "" && j.Conclusion != ConclusionSuccess && j.Conclusion != ConclusionSkipped {
				selected = append(selected, j)
			}
		}
		if len(selected) == 0 {
			selected = jobs
		}
	}

	out := &RunLogs{
		RunID: run.RunID,
		Org:   run.Org,
		Repo:  run.Repo,
		Jobs:  make([]JobLogDetail, 0, min(len(selected), maxCIJobLogs)),
	}
	for _, j := range selected {
		if len(out.Jobs) == maxCIJobLogs {
			out.More++
			continue
		}
		logText := j.LogTail
		if logText == "" && j.LogS3Key != "" {
			logText = "s3://" + j.LogS3Key
		}
		out.Jobs = append(out.Jobs, JobLogDetail{
			ID:         j.JobID,
			Name:       j.Name,
			Status:     j.Status,
			Conclusion: j.Conclusion,
			Failing:    extractFailingLines(j.LogTail),
			Log:        logText,
		})
	}
	return out, nil
}

// FindRepoByRunID locates the (org, repo) owning runID within org.
func (e *NativeEngine) FindRepoByRunID(ctx context.Context, org string, runID int64) (string, string, bool) {
	if e == nil || e.store == nil || runID <= 0 {
		return "", "", false
	}
	run, err := e.store.GetRun(ctx, org, runID)
	if err != nil || run == nil {
		return "", "", false
	}
	return run.Org, run.Repo, true
}

// ── internal DAG progression & dispatch helpers ───────────────────────────────

func (e *NativeEngine) advanceRunLocked(ctx context.Context, run *CIRun) (*CIRun, error) {
	for {
		jobs, err := e.store.ListJobs(ctx, run.Org, run.RunID)
		if err != nil {
			return nil, err
		}
		byKey := make(map[string]*CIJob, len(jobs))
		for _, j := range jobs {
			byKey[j.JobKey] = j
		}

		var toDispatch []*CIJob
		changed := false
		now := e.clock()

		for _, j := range jobs {
			if j.Status != StatusWaiting {
				continue
			}
			allSucceeded := true
			upstreamFailed := false
			for _, need := range j.Needs {
				dep := byKey[need]
				if dep == nil || dep.Status != StatusCompleted {
					allSucceeded = false
					continue
				}
				if dep.Conclusion != ConclusionSuccess {
					upstreamFailed = true
					allSucceeded = false
				}
			}
			if upstreamFailed {
				j.Status = StatusCompleted
				j.Conclusion = ConclusionSkipped
				j.EndedAt = now
				if err := e.store.SaveJob(ctx, j); err != nil {
					return nil, err
				}
				changed = true
			} else if allSucceeded {
				j.Status = StatusQueued
				if err := e.store.SaveJob(ctx, j); err != nil {
					return nil, err
				}
				toDispatch = append(toDispatch, j)
				changed = true
			}
		}

		if len(toDispatch) > 0 {
			if err := e.dispatchJobsLocked(ctx, run, toDispatch); err != nil {
				return nil, err
			}
		}
		if !changed {
			break
		}
	}

	jobs, err := e.store.ListJobs(ctx, run.Org, run.RunID)
	if err != nil {
		return nil, err
	}
	updateRunAggregate(run, jobs, e.clock())
	if err := e.store.SaveRun(ctx, run); err != nil {
		return nil, err
	}
	return cloneCIRun(run), nil
}

func (e *NativeEngine) dispatchJobsLocked(ctx context.Context, run *CIRun, jobs []*CIJob) error {
	if e.dispatcher == nil || len(jobs) == 0 {
		return nil
	}
	for _, j := range jobs {
		spec := JobSpec{
			Org:            run.Org,
			Repo:           run.Repo,
			RunID:          run.RunID,
			RunNumber:      run.RunNumber,
			JobID:          j.JobID,
			JobKey:         j.JobKey,
			JobName:        j.Name,
			Workflow:       run.Workflow,
			Ref:            run.Ref,
			CommitSHA:      run.CommitSHA,
			RunsOn:         append([]string(nil), j.RunsOn...),
			Image:          j.Image,
			Env:            maps.Clone(j.Env),
			Steps:          j.Steps,
			Namespace:      e.namespace(),
			RuntimeClass:   NativeVMRuntimeClass,
			CallbackZAPURL: e.callbackZAPURL,
			TrustPlane:     j.TrustPlane,
			Sandbox:        j.Sandbox,
		}
		if spec.Image == "" {
			spec.Image = DefaultNativeRunnerImage
		}
		k8sName, err := e.dispatcher.Dispatch(ctx, spec)
		if err != nil {
			now := e.clock()
			j.Status = StatusCompleted
			j.Conclusion = ConclusionFailure
			j.ExitCode = 1
			j.Error = err.Error()
			if j.StartedAt.IsZero() {
				j.StartedAt = now
			}
			j.EndedAt = now
			if serr := e.store.SaveJob(ctx, j); serr != nil {
				return serr
			}
			continue
		}
		if k8sName != "" {
			j.K8sJobName = k8sName
			if j.Runner == "" {
				j.Runner = k8sName
			}
			if serr := e.store.SaveJob(ctx, j); serr != nil {
				return serr
			}
		}
	}
	return nil
}

func updateRunAggregate(run *CIRun, jobs []*CIJob, now time.Time) {
	if len(jobs) == 0 {
		run.Status = StatusCompleted
		run.Conclusion = ConclusionSuccess
		if run.EndedAt.IsZero() {
			run.EndedAt = now
		}
		return
	}
	allCompleted := true
	anyActive := false
	anyFailure := false
	anyCancelled := false
	allSkipped := true

	for _, j := range jobs {
		switch j.Status {
		case StatusCompleted:
			anyActive = true
			if j.Conclusion == ConclusionFailure {
				anyFailure = true
			}
			if j.Conclusion == ConclusionCancelled {
				anyCancelled = true
			}
			if j.Conclusion != ConclusionSkipped {
				allSkipped = false
			}
		case StatusInProgress:
			allCompleted = false
			anyActive = true
			allSkipped = false
		default:
			allCompleted = false
			allSkipped = false
		}
	}

	if allCompleted {
		run.Status = StatusCompleted
		if run.EndedAt.IsZero() {
			run.EndedAt = now
		}
		switch {
		case anyFailure:
			run.Conclusion = ConclusionFailure
		case anyCancelled:
			run.Conclusion = ConclusionCancelled
		case allSkipped:
			run.Conclusion = ConclusionSkipped
		default:
			run.Conclusion = ConclusionSuccess
		}
		return
	}

	run.Conclusion = ""
	if anyActive {
		run.Status = StatusInProgress
	} else {
		run.Status = StatusQueued
	}
}

func collectWorkflowSources(ev PushEvent) []workflowSource {
	var sources []workflowSource
	if len(ev.WorkflowYAML) > 0 {
		p := strings.TrimSpace(ev.WorkflowPath)
		if p == "" {
			p = "hanzo.yml"
		}
		sources = append(sources, workflowSource{path: p, raw: ev.WorkflowYAML})
	}
	if len(ev.Workflows) > 0 {
		paths := make([]string, 0, len(ev.Workflows))
		for p := range ev.Workflows {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			if len(ev.Workflows[p]) > 0 {
				sources = append(sources, workflowSource{path: p, raw: ev.Workflows[p]})
			}
		}
	}
	return sources
}

func mergeEnvMaps(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	maps.Copy(out, base)
	maps.Copy(out, override)
	return out
}

func trimLogTail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return s[len(s)-maxBytes:]
}

func extractFailingLines(logText string) []string {
	if logText == "" {
		return []string{}
	}
	out := []string{}
	for line := range strings.SplitSeq(logText, "\n") {
		low := strings.ToLower(line)
		if strings.Contains(low, "fail") || strings.Contains(low, "error") || strings.Contains(low, "panic:") {
			out = append(out, strings.TrimSpace(line))
			if len(out) >= 20 {
				break
			}
		}
	}
	return out
}

func executionFromNative(r *CIRun) upstream.Execution {
	_, shortRef := normalizeRef(r.Ref)
	return upstream.Execution{
		ID:         r.RunID,
		Org:        r.Org,
		Repo:       r.Repo,
		Workflow:   r.Workflow,
		Title:      r.Title,
		Status:     r.Status,
		Conclusion: r.Conclusion,
		Event:      r.Event,
		Branch:     shortRef,
		SHA:        r.CommitSHA,
		Actor:      r.Actor,
		Number:     r.RunNumber,
		URL:        r.URL,
		StartedAt:  r.StartedAt,
		EndedAt:    r.EndedAt,
	}
}

func nativeJobDetail(j *CIJob) JobDetail {
	labels := append([]string{}, j.RunsOn...)
	if labels == nil {
		labels = []string{}
	}
	steps := append([]StepDetail{}, j.StepStates...)
	if steps == nil {
		steps = []StepDetail{}
	}
	return JobDetail{
		ID:         j.JobID,
		RunID:      j.RunID,
		Name:       j.Name,
		Runner:     j.Runner,
		Labels:     labels,
		Status:     j.Status,
		Conclusion: j.Conclusion,
		StartedAt:  j.StartedAt,
		EndedAt:    j.EndedAt,
		DurationMs: durationMs(j.StartedAt, j.EndedAt),
		Steps:      steps,
	}
}

func nativeVerdict(run *CIRun, jobs []*CIJob) string {
	fr := factory.Run{
		ID:         run.RunID,
		Status:     run.Status,
		Conclusion: run.Conclusion,
	}
	fjobs := make([]factory.Job, 0, len(jobs))
	for _, j := range jobs {
		fjobs = append(fjobs, factory.Job{
			ID:         j.JobID,
			Run:        j.RunID,
			Name:       j.Name,
			Status:     j.Status,
			Conclusion: j.Conclusion,
		})
	}
	return factory.Verdict([]factory.Run{fr}, [][]factory.Job{fjobs})
}

func buildNativeRunDetail(run *CIRun, jobs []*CIJob) RunDetail {
	outJobs := make([]JobDetail, 0, len(jobs))
	for _, j := range jobs {
		outJobs = append(outJobs, nativeJobDetail(j))
	}
	attempt := run.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	_, shortRef := normalizeRef(run.Ref)
	return RunDetail{
		ID:         run.RunID,
		Number:     run.RunNumber,
		Org:        run.Org,
		Repo:       run.Repo,
		Workflow:   run.Workflow,
		Title:      run.Title,
		Event:      run.Event,
		Ref:        shortRef,
		SHA:        run.CommitSHA,
		Status:     run.Status,
		Conclusion: run.Conclusion,
		Attempt:    attempt,
		Actor:      run.Actor,
		URL:        run.URL,
		StartedAt:  run.StartedAt,
		EndedAt:    run.EndedAt,
		DurationMs: durationMs(run.StartedAt, run.EndedAt),
		Verdict:    nativeVerdict(run, jobs),
		JobsCount:  len(outJobs),
		Jobs:       outJobs,
	}
}
