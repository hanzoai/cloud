package ci

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/authz"
	upstream "hanzo.ai/ci"
	"hanzo.ai/cloud/client"
	cdpeer "hanzo.ai/cloud/client/cd"
	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// releaseFetcher delegates /v1/ci/releases to apps/deploy over the ZAP peer plane.
type releaseFetcher func(ctx context.Context, in *client.DeployReleasesIn) (*client.DeployReleasesOut, error)

func defaultFetchReleases(ctx context.Context, in *client.DeployReleasesIn) (*client.DeployReleasesOut, error) {
	return cdpeer.DeployReleases(ctx, in)
}

// RunRef addresses one workflow run on /v1/ci/runs/:id, /jobs, and /artifacts.
type RunRef struct {
	// ID is the numeric Hanzo Factory workflow run identifier from the :id path segment.
	ID string `json:"id"`
	// Repo is the repository owning the run ("owner/name"). Optional when the
	// run is present in the CI snapshot or durable event index.
	Repo string `json:"repo,omitempty"`
}

// RunLogsRef addresses one workflow run's job logs on /v1/ci/runs/:id/logs.
type RunLogsRef struct {
	// ID is the numeric Hanzo Factory workflow run identifier from the :id path segment.
	ID string `json:"id"`
	// Repo is the repository owning the run ("owner/name"). Optional when the
	// run is present in the CI snapshot or durable event index.
	Repo string `json:"repo,omitempty"`
	// Job narrows logs to one job by its numeric ID or workflow job name. Empty
	// returns logs for failed jobs (or all jobs up to the per-request bound when
	// none failed).
	Job string `json:"job,omitempty"`
}

// StepDetail is one step inside a CI matrix job.
type StepDetail struct {
	// Number is the 1-based step ordinal within the job.
	Number int `json:"number"`
	// Name is the step display name declared in the workflow.
	Name string `json:"name"`
	// Status is Hanzo Factory step lifecycle status.
	Status string `json:"status"`
	// Conclusion is how the step ended (success, failure, cancelled, skipped).
	Conclusion string `json:"conclusion,omitempty"`
}

// JobDetail is one matrix job belonging to a CI run.
type JobDetail struct {
	// ID is Hanzo Factory job identifier.
	ID int64 `json:"id"`
	// RunID is the parent Factory run identifier.
	RunID int64 `json:"runId"`
	// Name is the job name as declared in the workflow matrix.
	Name string `json:"name"`
	// Runner is the assigned runner name, empty while queued.
	Runner string `json:"runner,omitempty"`
	// Labels are the runs-on labels requested by this job.
	Labels []string `json:"labels"`
	// Status is queued, waiting, in_progress, or completed.
	Status string `json:"status"`
	// Conclusion is success, failure, cancelled, or skipped once completed.
	Conclusion string `json:"conclusion,omitempty"`
	// URL is the job's web URL on Hanzo Factory.
	URL string `json:"url,omitempty"`
	// StartedAt is when job execution began, zero while queued.
	StartedAt time.Time `json:"startedAt,omitempty"`
	// EndedAt is when job execution finished, zero while running.
	EndedAt time.Time `json:"endedAt,omitempty"`
	// DurationMs is the execution duration in milliseconds when both timestamps exist.
	DurationMs int64 `json:"durationMs"`
	// Steps are the ordered steps executed by this job.
	Steps []StepDetail `json:"steps"`
}

// RunDetail is the full canonical record for one CI workflow run.
type RunDetail struct {
	// ID is Hanzo Factory workflow run identifier.
	ID int64 `json:"id"`
	// Number is the sequential run number within the repository.
	Number int `json:"number"`
	// Org is Hanzo Factory namespace owning the repository.
	Org string `json:"org"`
	// Repo is the repository name.
	Repo string `json:"repo"`
	// Workflow is the workflow filename that ran.
	Workflow string `json:"workflow"`
	// Title is the run display title or commit subject.
	Title string `json:"title"`
	// Event is the trigger event (push, pull_request, workflow_dispatch, schedule).
	Event string `json:"event"`
	// Ref is the branch or tag ref checked out by the run.
	Ref string `json:"ref"`
	// SHA is the git commit SHA checked out by the run.
	SHA string `json:"sha"`
	// Status is queued, waiting, in_progress, or completed.
	Status string `json:"status"`
	// Conclusion is success, failure, cancelled, or skipped once completed.
	Conclusion string `json:"conclusion,omitempty"`
	// Attempt is the 1-based attempt number for re-runs.
	Attempt int `json:"attempt"`
	// Actor is Hanzo Factory login that triggered the run.
	Actor string `json:"actor,omitempty"`
	// URL is the run's web URL on Hanzo Factory.
	URL string `json:"url,omitempty"`
	// StartedAt is when run execution started.
	StartedAt time.Time `json:"startedAt,omitempty"`
	// EndedAt is when run execution completed.
	EndedAt time.Time `json:"endedAt,omitempty"`
	// DurationMs is the run duration in milliseconds when timestamps are present.
	DurationMs int64 `json:"durationMs"`
	// Verdict is the normalized pass/fail verdict (passed, failed, running, queued, none).
	Verdict string `json:"verdict"`
	// JobsCount is the number of matrix jobs attached to this run.
	JobsCount int `json:"jobsCount"`
	// Jobs are the matrix jobs and step breakdowns for this run.
	Jobs []JobDetail `json:"jobs"`
}

// RunJobs is the matrix job breakdown for one CI run.
type RunJobs struct {
	// RunID is Hanzo Factory workflow run identifier.
	RunID int64 `json:"runId"`
	// Org is Hanzo Factory namespace owning the repository.
	Org string `json:"org"`
	// Repo is the repository name.
	Repo string `json:"repo"`
	// Verdict is the combined verdict across the run's jobs.
	Verdict string `json:"verdict"`
	// Total is the number of jobs in this run.
	Total int `json:"total"`
	// Jobs are the ordered matrix jobs and their step results.
	Jobs []JobDetail `json:"jobs"`
}

// JobLogDetail is one job's bounded log output and extracted failure diagnostics.
type JobLogDetail struct {
	// ID is Hanzo Factory job identifier.
	ID int64 `json:"id"`
	// Name is the workflow job name.
	Name string `json:"name"`
	// Status is the job lifecycle status.
	Status string `json:"status"`
	// Conclusion is the job conclusion when completed.
	Conclusion string `json:"conclusion,omitempty"`
	// Failing contains diagnostic lines extracted from the full log.
	Failing []string `json:"failing"`
	// Log is the bounded tail of the job's output.
	Log string `json:"log"`
	// Truncated is true when Log is the tail of a longer log.
	Truncated bool `json:"truncated"`
	// Cut is true when the log exceeded the maximum read budget.
	Cut bool `json:"cut,omitempty"`
	// Fault records why an individual job log could not be read when partial results exist.
	Fault string `json:"fault,omitempty"`
}

// RunLogs holds build logs for a CI run's selected jobs.
type RunLogs struct {
	// RunID is Hanzo Factory workflow run identifier.
	RunID int64 `json:"runId"`
	// Org is Hanzo Factory namespace owning the repository.
	Org string `json:"org"`
	// Repo is the repository name.
	Repo string `json:"repo"`
	// Jobs are the job logs returned (bounded to maxCIJobLogs per request).
	Jobs []JobLogDetail `json:"jobs"`
	// More is how many matching jobs were omitted due to the per-request log bound.
	More int `json:"more"`
}

// ArtifactDetail is one build artifact, OCI digest, SBOM, or provenance record
// produced by a CI run.
type ArtifactDetail struct {
	// ID is Hanzo Factory artifact identifier (0 for OCI/tag-derived digests).
	ID int64 `json:"id,omitempty"`
	// Name is the artifact name or OCI tag reference.
	Name string `json:"name"`
	// Kind classifies the artifact: archive, oci, sbom, or provenance.
	Kind string `json:"kind"`
	// Digest is the content digest (sha256:...) when known.
	Digest string `json:"digest,omitempty"`
	// SizeBytes is the artifact size in bytes when known.
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// ContentType is the media type when known or inferred.
	ContentType string `json:"contentType,omitempty"`
	// URL is the API URL for the artifact metadata.
	URL string `json:"url,omitempty"`
	// DownloadURL is the authenticated download URL when available.
	DownloadURL string `json:"downloadUrl,omitempty"`
	// Expired is true when Hanzo Factory artifact retention window has passed.
	Expired bool `json:"expired"`
	// OCIImage names the OCI digest reference when derived from a smoked tag.
	OCIImage string `json:"ociImage,omitempty"`
	// Provenance summarizes attestation/SLSA/smoked metadata when present.
	Provenance string `json:"provenance,omitempty"`
	// CreatedAt is when the artifact was uploaded or recorded.
	CreatedAt time.Time `json:"createdAt,omitempty"`
	// ExpiresAt is when the artifact expires.
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

// RunArtifacts is the artifact, OCI digest, SBOM, and provenance manifest for a run.
type RunArtifacts struct {
	// RunID is Hanzo Factory workflow run identifier.
	RunID int64 `json:"runId"`
	// Org is Hanzo Factory namespace owning the repository.
	Org string `json:"org"`
	// Repo is the repository name.
	Repo string `json:"repo"`
	// SHA is the run's git commit SHA used to resolve smoked OCI digests.
	SHA string `json:"sha"`
	// Total is the number of artifacts returned.
	Total int `json:"total"`
	// Artifacts are Hanzo Factory artifacts plus any commit-linked smoked OCI digests.
	Artifacts []ArtifactDetail `json:"artifacts"`
}

// RunnersQuery narrows GET /v1/ci/runners.
type RunnersQuery struct {
	// Label filters runners that advertise this label.
	Label string `json:"label,omitempty"`
	// Status filters runners by status (online, offline, busy, idle, disabled).
	Status string `json:"status,omitempty"`
	// Plane filters runners by trust plane ("corp-private" or "community-oss").
	Plane string `json:"plane,omitempty"`
	// IncludeOffline includes offline/stale runners when true; defaults to false
	// unless Status explicitly requests offline.
	IncludeOffline bool `json:"includeOffline,omitempty"`
}

// RunnerDetail is one Actions runner registered on Hanzo Factory.
type RunnerDetail struct {
	// ID is Hanzo Factory runner identifier.
	ID int64 `json:"id"`
	// Name is the runner's registered name.
	Name string `json:"name"`
	// Status is online, busy, offline, or disabled.
	Status string `json:"status"`
	// Online is true when Hanzo Factory heard from the runner within its liveness window.
	Online bool `json:"online"`
	// Busy is true when the runner is executing a job.
	Busy bool `json:"busy"`
	// Disabled is true when the runner is administratively disabled.
	Disabled bool `json:"disabled"`
	// Ephemeral is true for single-job ephemeral runners.
	Ephemeral bool `json:"ephemeral"`
	// Capacity is the runner's concurrency slots (1 minimum for active runners).
	Capacity int `json:"capacity"`
	// Labels are the runs-on labels advertised by this runner.
	Labels []string `json:"labels"`
	// TrustPlane classifies the runner's isolation plane ("corp-private" or "community-oss").
	TrustPlane string `json:"trustPlane,omitempty"`
	// Sandbox names the runner's microVM isolation runtime (e.g. "hanzo-vm").
	Sandbox string `json:"sandbox,omitempty"`
	// LastOnline is when the runner last contacted Hanzo Factory.
	LastOnline time.Time `json:"lastOnline,omitempty"`
	// LastActive is when the runner last executed a job.
	LastActive time.Time `json:"lastActive,omitempty"`
}

// RunnersResponse is the live runner inventory and capacity summary.
type RunnersResponse struct {
	// Runners lists matching runners ordered online-first then by name.
	Runners []RunnerDetail `json:"runners"`
	// Total is the total number of registered runners observed on Hanzo Factory.
	Total int `json:"total"`
	// Online is the number of online runners.
	Online int `json:"online"`
	// Busy is the number of online runners currently executing work.
	Busy int `json:"busy"`
	// Idle is the number of online non-disabled runners available for immediate scheduling.
	Idle int `json:"idle"`
	// Capacity is the total slot capacity across online non-disabled runners.
	Capacity int `json:"capacity"`
	// FetchedAt is when the inventory was read from Hanzo Factory.
	FetchedAt time.Time `json:"fetchedAt"`
}

// ReleasesQuery narrows GET /v1/ci/releases.
type ReleasesQuery struct {
	// Service filters to one CD Application service name.
	Service string `json:"service,omitempty"`
	// Commit filters/checks whether services run an image built from this commit prefix.
	Commit string `json:"commit,omitempty"`
}

// ReleasesResponse links CI builds to live deployments and rollback targets via /v1/deploy.
type ReleasesResponse struct {
	// Live answers whether any returned service runs an image built from Commit.
	Live *bool `json:"live,omitempty"`
	// Releases lists deployment and rollback state for each visible service.
	Releases []client.DeployRelease `json:"releases"`
}

const maxCIJobLogs = 4

// getRun returns detailed metadata, timing, verdict, and matrix jobs for one CI run.
func (o ops) getRun(ctx context.Context, in *RunRef) (*RunDetail, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	viewerOrg, ok := viewer(c)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	runID, owner, repoName, err := o.resolveRunTarget(ctx, viewerOrg, in)
	if err != nil {
		return nil, err
	}
	if o.s != nil && o.s.State.native != nil {
		detail, nerr := o.s.State.native.GetRunDetail(ctx, owner, repoName, runID)
		if nerr == nil {
			return detail, nil
		}
		if !errors.Is(nerr, ErrRunNotFound) {
			if errors.Is(nerr, ErrCrossOrgAccess) {
				return nil, zip.ErrForbidden(nerr.Error())
			}
			return nil, zip.Errorf(http.StatusInternalServerError, "ci native store: %v", nerr)
		}
	}
	fc, err := o.factoryClient(ctx)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	r, err := fc.Machine().Run(ctx, owner, repoName, runID)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	jobs, err := fc.Machine().Jobs(ctx, owner, repoName, runID)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	detail := buildRunDetail(owner, repoName, r, jobs)
	return &detail, nil
}

// runJobs returns the matrix jobs and per-step execution results for one CI run.
func (o ops) runJobs(ctx context.Context, in *RunRef) (*RunJobs, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	viewerOrg, ok := viewer(c)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	runID, owner, repoName, err := o.resolveRunTarget(ctx, viewerOrg, in)
	if err != nil {
		return nil, err
	}
	if o.s != nil && o.s.State.native != nil {
		jobsOut, nerr := o.s.State.native.GetRunJobs(ctx, owner, repoName, runID)
		if nerr == nil {
			return jobsOut, nil
		}
		if !errors.Is(nerr, ErrRunNotFound) {
			if errors.Is(nerr, ErrCrossOrgAccess) {
				return nil, zip.ErrForbidden(nerr.Error())
			}
			return nil, zip.Errorf(http.StatusInternalServerError, "ci native store: %v", nerr)
		}
	}
	fc, err := o.factoryClient(ctx)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	r, err := fc.Machine().Run(ctx, owner, repoName, runID)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	jobs, err := fc.Machine().Jobs(ctx, owner, repoName, runID)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	outJobs := make([]JobDetail, 0, len(jobs))
	for _, j := range jobs {
		outJobs = append(outJobs, toJobDetail(j))
	}
	return &RunJobs{
		RunID:   runID,
		Org:     owner,
		Repo:    repoName,
		Verdict: factory.Verdict([]factory.Run{r}, [][]factory.Job{jobs}),
		Total:   len(outJobs),
		Jobs:    outJobs,
	}, nil
}

// runLogs returns bounded build/job logs and extracted failure lines for one CI run.
// Returns an explicit error when the requested job or its logs are unavailable.
func (o ops) runLogs(ctx context.Context, in *RunLogsRef) (*RunLogs, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	viewerOrg, ok := viewer(c)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	if in == nil {
		in = &RunLogsRef{}
	}
	runID, owner, repoName, err := o.resolveRunTarget(ctx, viewerOrg, &RunRef{ID: in.ID, Repo: in.Repo})
	if err != nil {
		return nil, err
	}
	if o.s != nil && o.s.State.native != nil {
		logsOut, nerr := o.s.State.native.GetRunLogs(ctx, owner, repoName, runID, strings.TrimSpace(in.Job))
		if nerr == nil {
			return logsOut, nil
		}
		if errors.Is(nerr, ErrJobNotFound) {
			return nil, zip.ErrNotFound("the run has no matching job logs")
		}
		if !errors.Is(nerr, ErrRunNotFound) {
			if errors.Is(nerr, ErrCrossOrgAccess) {
				return nil, zip.ErrForbidden(nerr.Error())
			}
			return nil, zip.Errorf(http.StatusInternalServerError, "ci native store: %v", nerr)
		}
	}
	fc, err := o.factoryClient(ctx)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	jobs, err := fc.Machine().Jobs(ctx, owner, repoName, runID)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	if len(jobs) == 0 {
		return nil, zip.ErrNotFound("run has no jobs with available logs")
	}

	want := strings.TrimSpace(in.Job)
	var selected []factory.Job
	if want != "" {
		for _, j := range jobs {
			if j.Name == want || strconv.FormatInt(j.ID, 10) == want {
				selected = append(selected, j)
			}
		}
		if len(selected) == 0 {
			return nil, zip.ErrNotFound("the run has no job " + want)
		}
	} else {
		for _, j := range jobs {
			if j.Conclusion != "" && j.Conclusion != "success" && j.Conclusion != "skipped" {
				selected = append(selected, j)
			}
		}
		if len(selected) == 0 {
			selected = jobs
		}
	}

	out := &RunLogs{
		RunID: runID,
		Org:   owner,
		Repo:  repoName,
		Jobs:  make([]JobLogDetail, 0, min(len(selected), maxCIJobLogs)),
	}
	var firstErr error
	okCount := 0
	for _, j := range selected {
		if len(out.Jobs) == maxCIJobLogs {
			out.More++
			continue
		}
		jl := JobLogDetail{
			ID:         j.ID,
			Name:       j.Name,
			Status:     j.Status,
			Conclusion: j.Conclusion,
			Failing:    []string{},
		}
		l, lerr := fc.Machine().Log(ctx, owner, repoName, j.ID)
		if lerr != nil {
			if firstErr == nil {
				firstErr = lerr
			}
			jl.Fault = lerr.Error()
		} else {
			okCount++
			jl.Failing = append(jl.Failing, l.Failing...)
			jl.Log = l.Text
			jl.Truncated = l.Truncated
			jl.Cut = l.Cut
		}
		out.Jobs = append(out.Jobs, jl)
	}
	if okCount == 0 && firstErr != nil {
		return nil, factoryUpstreamErr(firstErr)
	}
	return out, nil
}

// runArtifacts returns Factory run artifacts plus commit-linked OCI digest, SBOM,
// and provenance metadata for one CI run.
func (o ops) runArtifacts(ctx context.Context, in *RunRef) (*RunArtifacts, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	viewerOrg, ok := viewer(c)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	runID, owner, repoName, err := o.resolveRunTarget(ctx, viewerOrg, in)
	if err != nil {
		return nil, err
	}
	fc, err := o.factoryClient(ctx)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	r, err := fc.Machine().Run(ctx, owner, repoName, runID)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	arts, err := fc.Machine().Artifacts(ctx, owner, repoName, runID)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	items := make([]ArtifactDetail, 0, len(arts))
	for _, a := range arts {
		kind, ctype := classifyArtifact(a.Name)
		items = append(items, ArtifactDetail{
			ID:          a.ID,
			Name:        a.Name,
			Kind:        kind,
			Digest:      a.Digest,
			SizeBytes:   a.SizeInBytes,
			ContentType: ctype,
			URL:         a.URL,
			DownloadURL: a.DownloadURL,
			Expired:     a.Expired,
			CreatedAt:   a.CreatedAt,
			ExpiresAt:   a.ExpiresAt,
		})
	}
	// Enrich with smoked OCI digest receipts (refs/tags/smoked/sha256-*) pointing at the run's SHA.
	if r.SHA != "" {
		if refs, rerr := fc.Machine().Refs(ctx, owner, repoName, "tags/smoked/sha256-"); rerr == nil {
			for _, ref := range refs {
				if ref.SHA == r.SHA {
					digest := "sha256:" + strings.TrimPrefix(ref.Name, "refs/tags/smoked/sha256-")
					items = append(items, ArtifactDetail{
						Name:        ref.Name,
						Kind:        "oci",
						Digest:      digest,
						ContentType: "application/vnd.oci.image.manifest.v1+json",
						OCIImage:    fmt.Sprintf("ghcr.io/%s/%s@%s", owner, repoName, digest),
						Provenance:  "smoked-tag:" + ref.Name,
					})
				}
			}
		}
	}
	return &RunArtifacts{
		RunID:     runID,
		Org:       owner,
		Repo:      repoName,
		SHA:       r.SHA,
		Total:     len(items),
		Artifacts: items,
	}, nil
}

// runners returns live runner inventory, labels, online/busy status, and capacity
// directly from Hanzo Factory. Propagates Hanzo Factory errors explicitly as 502/503.
func (o ops) runners(ctx context.Context, in *RunnersQuery) (*RunnersResponse, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	if _, ok := viewer(c); !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	if in == nil {
		in = &RunnersQuery{}
	}
	fc, err := o.factoryClient(ctx)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	all, err := fc.Machine().Runners(ctx)
	if err != nil {
		return nil, factoryUpstreamErr(err)
	}
	wantLabel := strings.TrimSpace(in.Label)
	wantStatus := strings.ToLower(strings.TrimSpace(in.Status))
	wantPlane := strings.ToLower(strings.TrimSpace(in.Plane))
	includeOffline := in.IncludeOffline || wantStatus == "offline" || wantStatus == "disabled"

	resp := &RunnersResponse{
		Runners:   make([]RunnerDetail, 0, len(all)),
		Total:     len(all),
		FetchedAt: o.now().UTC(),
	}
	for _, r := range all {
		st := runnerStatus(r)
		capSlots := 0
		if r.Online && !r.Disabled {
			capSlots = 1
			resp.Online++
			resp.Capacity += capSlots
			if r.Busy {
				resp.Busy++
			} else {
				resp.Idle++
			}
		}
		if !includeOffline && !r.Online {
			continue
		}
		if wantStatus != "" {
			if wantStatus == "idle" {
				if !r.Online || r.Busy || r.Disabled {
					continue
				}
			} else if st != wantStatus {
				continue
			}
		}
		if wantLabel != "" && !hasLabel(r.Labels, wantLabel) {
			continue
		}
		trustPlane, sandbox := ClassifyRunnerPlane(r.Labels, r.Ephemeral)
		if wantPlane != "" && trustPlane != wantPlane {
			continue
		}
		labels := append([]string{}, r.Labels...)
		if labels == nil {
			labels = []string{}
		}
		resp.Runners = append(resp.Runners, RunnerDetail{
			ID:         r.ID,
			Name:       r.Name,
			Status:     st,
			Online:     r.Online,
			Busy:       r.Busy,
			Disabled:   r.Disabled,
			Ephemeral:  r.Ephemeral,
			Capacity:   capSlots,
			Labels:     labels,
			TrustPlane: trustPlane,
			Sandbox:    sandbox,
			LastOnline: r.LastOnline,
			LastActive: r.LastActive,
		})
	}
	return resp, nil
}

// releases returns deployment and rollback state linked to CI builds by
// delegating to apps/deploy over the canonical ZAP peer plane.
func (o ops) releases(ctx context.Context, in *ReleasesQuery) (*ReleasesResponse, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	viewerOrg, ok := viewer(c)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	if in == nil {
		in = &ReleasesQuery{}
	}
	fetch := o.s.State.fetchReleases
	if fetch == nil {
		fetch = defaultFetchReleases
	}
	pctx, cancel := context.WithCancel(plane.For(context.Background(), viewerOrg))
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()

	out, err := fetch(pctx, &client.DeployReleasesIn{
		Service: strings.TrimSpace(in.Service),
		Commit:  strings.TrimSpace(in.Commit),
	})
	if err != nil {
		return nil, err
	}
	releases := out.Releases
	if releases == nil {
		releases = []client.DeployRelease{}
	}
	return &ReleasesResponse{
		Live:     out.Live,
		Releases: releases,
	}, nil
}

// ── helpers ───────────────────────────────────────────────────────────────────

func (o ops) now() time.Time {
	if o.s != nil && o.s.State.now != nil {
		return o.s.State.now()
	}
	return time.Now()
}

func (o ops) factoryClient(ctx context.Context) (*factory.Client, error) {
	if o.s != nil && o.s.State.dialFactory != nil {
		return o.s.State.dialFactory(ctx)
	}
	var kms factory.Secrets
	if o.s != nil {
		kms = o.s.State.kms
	}
	if kms == nil {
		kms = cloud.KMSPeer{}
	}
	return factory.Dial(ctx, kms)
}

func (o ops) resolveRunTarget(ctx context.Context, viewerOrg string, in *RunRef) (int64, string, string, error) {
	if in == nil {
		return 0, "", "", zip.ErrBadRequest("run id is required")
	}
	runID, err := strconv.ParseInt(strings.TrimSpace(in.ID), 10, 64)
	if err != nil || runID <= 0 {
		return 0, "", "", zip.ErrBadRequest("run id must be a positive integer")
	}
	repoArg := strings.TrimSpace(in.Repo)
	if repoArg != "" {
		owner, repoName, ok := splitRepoArg("", repoArg)
		if !ok {
			return 0, "", "", zip.ErrBadRequest("repo must be in owner/name form")
		}
		if !namespaceAllowed(viewerOrg, owner) {
			return 0, "", "", zip.ErrForbidden("repository namespace is outside the caller's org")
		}
		return runID, owner, repoName, nil
	}
	// Resolve owner/repo from NativeEngine first when configured.
	if o.s != nil && o.s.State.native != nil {
		for _, ns := range allowedNamespaces(viewerOrg) {
			if owner, repoName, found := o.s.State.native.FindRepoByRunID(ctx, ns, runID); found {
				if !namespaceAllowed(viewerOrg, owner) {
					return 0, "", "", zip.ErrForbidden("run is outside the caller's org")
				}
				return runID, owner, repoName, nil
			}
		}
	}
	// Resolve owner/repo from the mounted run snapshot first.
	if o.s != nil && o.s.State.h != nil {
		for _, ns := range allowedNamespaces(viewerOrg) {
			snap, serr := callAs[upstream.Executions](ctx, o.s.State.h, "/v1/ci/runs", ns, "")
			if serr != nil || snap == nil {
				continue
			}
			for _, ex := range snap.Executions {
				if ex.ID == runID && ex.Org != "" && ex.Repo != "" {
					if !namespaceAllowed(viewerOrg, ex.Org) {
						return 0, "", "", zip.ErrForbidden("run is outside the caller's org")
					}
					return runID, ex.Org, ex.Repo, nil
				}
			}
		}
	}
	// Fallback to durable event store index when present.
	if o.s != nil && o.s.State.stores != nil {
		for _, ns := range lookupOrgs(viewerOrg) {
			st, serr := o.s.State.storeFor(ns)
			if serr != nil || st == nil {
				continue
			}
			if owner, repoName, found := st.findRepoByRunID(ctx, runID); found {
				if !namespaceAllowed(viewerOrg, owner) {
					return 0, "", "", zip.ErrForbidden("run is outside the caller's org")
				}
				return runID, owner, repoName, nil
			}
		}
	}
	return 0, "", "", zip.ErrBadRequest("repo (owner/name) is required when run is not in the recent run window")
}

func lookupOrgs(viewerOrg string) []string {
	if viewerOrg == authz.AdminOrg {
		return []string{authz.AdminOrg, "hanzo", "lux", "zoo"}
	}
	return []string{viewerOrg}
}

func factoryUpstreamErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, factory.ErrBadName):
		return zip.ErrBadRequest(err.Error())
	case errors.Is(err, factory.ErrNotFound):
		return zip.ErrNotFound(err.Error())
	case errors.Is(err, factory.ErrNoToken):
		return zip.Errorf(http.StatusServiceUnavailable, "Factory not configured: %v", err)
	case errors.Is(err, factory.ErrCredentialRejected), errors.Is(err, factory.ErrRefused):
		return zip.Errorf(http.StatusBadGateway, "upstream Factory rejected credential: %v", err)
	default:
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "no kms") || strings.Contains(low, "not configured") || strings.Contains(low, "unreachable") {
			return zip.Errorf(http.StatusServiceUnavailable, "upstream Factory unavailable: %v", err)
		}
		return zip.Errorf(http.StatusBadGateway, "upstream Factory error: %v", err)
	}
}

func splitRepoArg(orgArg, repoArg string) (owner, name string, ok bool) {
	repoArg = strings.TrimSpace(repoArg)
	orgArg = strings.TrimSpace(orgArg)
	if repoArg == "" {
		return "", "", false
	}
	if strings.Contains(repoArg, "/") {
		parts := strings.Split(repoArg, "/")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return "", "", false
		}
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
	}
	if orgArg != "" {
		return orgArg, repoArg, true
	}
	return "", "", false
}

func isHex(s string) bool {
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

func executionFromFactory(owner, repo string, r factory.Run) upstream.Execution {
	return upstream.Execution{
		ID:         r.ID,
		Org:        owner,
		Repo:       repo,
		Workflow:   r.Workflow,
		Title:      r.Title,
		Status:     r.Status,
		Conclusion: r.Conclusion,
		Event:      r.Event,
		Branch:     r.Ref,
		SHA:        r.SHA,
		Actor:      r.Actor,
		Number:     r.Number,
		URL:        r.URL,
		StartedAt:  r.StartedAt,
		EndedAt:    r.EndedAt,
	}
}

func buildRunDetail(owner, repo string, r factory.Run, jobs []factory.Job) RunDetail {
	outJobs := make([]JobDetail, 0, len(jobs))
	for _, j := range jobs {
		outJobs = append(outJobs, toJobDetail(j))
	}
	attempt := r.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	return RunDetail{
		ID:         r.ID,
		Number:     r.Number,
		Org:        owner,
		Repo:       repo,
		Workflow:   r.Workflow,
		Title:      r.Title,
		Event:      r.Event,
		Ref:        r.Ref,
		SHA:        r.SHA,
		Status:     r.Status,
		Conclusion: r.Conclusion,
		Attempt:    attempt,
		Actor:      r.Actor,
		URL:        r.URL,
		StartedAt:  r.StartedAt,
		EndedAt:    r.EndedAt,
		DurationMs: durationMs(r.StartedAt, r.EndedAt),
		Verdict:    factory.Verdict([]factory.Run{r}, [][]factory.Job{jobs}),
		JobsCount:  len(outJobs),
		Jobs:       outJobs,
	}
}

func toJobDetail(j factory.Job) JobDetail {
	steps := make([]StepDetail, 0, len(j.Steps))
	for _, s := range j.Steps {
		steps = append(steps, StepDetail{
			Number:     s.Number,
			Name:       s.Name,
			Status:     s.Status,
			Conclusion: s.Conclusion,
		})
	}
	labels := append([]string{}, j.Labels...)
	if labels == nil {
		labels = []string{}
	}
	return JobDetail{
		ID:         j.ID,
		RunID:      j.Run,
		Name:       j.Name,
		Runner:     j.Runner,
		Labels:     labels,
		Status:     j.Status,
		Conclusion: j.Conclusion,
		URL:        j.URL,
		StartedAt:  j.StartedAt,
		EndedAt:    j.EndedAt,
		DurationMs: durationMs(j.StartedAt, j.EndedAt),
		Steps:      steps,
	}
}

func durationMs(start, end time.Time) int64 {
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return 0
	}
	return end.Sub(start).Milliseconds()
}

func classifyArtifact(name string) (kind, contentType string) {
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(low, "sbom") || strings.Contains(low, ".spdx") || strings.Contains(low, "cyclonedx"):
		return "sbom", "application/spdx+json"
	case strings.Contains(low, "provenance") || strings.Contains(low, ".intoto") || strings.Contains(low, "slsa") || strings.Contains(low, "attest"):
		return "provenance", "application/vnd.in-toto+json"
	case strings.Contains(low, "oci") || strings.Contains(low, "digest") || strings.Contains(low, "manifest"):
		return "oci", "application/vnd.oci.image.manifest.v1+json"
	default:
		return "archive", "application/zip"
	}
}

func runnerStatus(r factory.Runner) string {
	switch {
	case r.Disabled:
		return "disabled"
	case !r.Online:
		return "offline"
	case r.Busy:
		return "busy"
	default:
		return "online"
	}
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), want) {
			return true
		}
	}
	return false
}
