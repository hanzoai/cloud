package ci

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// ciForge dials the forge for canonical /v1/ci run, job, log, and artifact-digest reads.
// Scopes the client as the caller's forge login (or Machine for SuperAdmin) so the
// forge's ACL is always enforced. Overridden in tests with a fake forge server.
var ciForge = func(ctx context.Context) (*forge.Client, error) {
	c, err := forge.Dial(ctx, cloud.KMSPeer{})
	if err != nil {
		return nil, forgeUnavailable(err)
	}
	if principal.SuperFrom(ctx) {
		return c.Machine(), nil
	}
	login, err := c.Caller(ctx)
	if err != nil {
		return nil, zip.ErrForbidden(err.Error())
	}
	return c.As(login), nil
}

func forgeUnavailable(err error) error {
	msg := err.Error()
	if strings.Contains(msg, "native authority answered HTTP 403") {
		return zip.Errorf(http.StatusServiceUnavailable,
			"ci: forge unavailable: %s (git.hanzo.ai REQUIRE_SIGNIN_VIEW rejected unauthenticated /v1/identity-authority probe)", msg)
	}
	return zip.Errorf(http.StatusServiceUnavailable, "ci: forge unavailable: %v", err)
}

// RunDetailQuery addresses one forge workflow run under /v1/ci/runs/:id.
type RunDetailQuery struct {
	// ID is the numeric forge run id from the :id path segment.
	ID string `json:"id"`
	// Repo is the forge repository in owner/name form (e.g. hanzoai/node).
	Repo string `query:"repo" json:"repo"`
}

// RunDetail is one workflow run with its jobs, steps, and smoked artifact digests.
type RunDetail struct {
	// ID is the numeric forge run id.
	ID int64 `json:"id"`
	// Number is the run number within the repository.
	Number int `json:"number"`
	// Org is the forge owner namespace.
	Org string `json:"org"`
	// Repo is the repository name.
	Repo string `json:"repo"`
	// Ref is the branch or tag ref.
	Ref string `json:"ref"`
	// Commit is the full commit SHA.
	Commit string `json:"commit"`
	// Event is the workflow trigger event.
	Event string `json:"event"`
	// Workflow is the workflow filename/path.
	Workflow string `json:"workflow"`
	// Actor is the actor who triggered the run.
	Actor string `json:"actor"`
	// Status is queued, in_progress, or completed.
	Status string `json:"status"`
	// Conclusion is success, failure, cancelled, skipped, or empty while active.
	Conclusion string `json:"conclusion,omitempty"`
	// URL is the run's page on git.hanzo.ai.
	URL string `json:"url,omitempty"`
	// StartedAt is when the run started executing.
	StartedAt time.Time `json:"startedAt,omitzero"`
	// EndedAt is when the run finished.
	EndedAt time.Time `json:"endedAt,omitzero"`
	// Jobs are the jobs of this run with their steps and runner labels.
	Jobs []RunJob `json:"jobs"`
	// Artifacts are immutable sha256 digests smoked and recorded at this run's commit
	// (refs/tags/smoked/sha256-<digest>).
	Artifacts []string `json:"artifacts"`
}

// RunJob is one job in a workflow run.
type RunJob struct {
	// ID is the numeric job id.
	ID int64 `json:"id"`
	// Name is the job name.
	Name string `json:"name"`
	// Status is queued, in_progress, or completed.
	Status string `json:"status"`
	// Conclusion is the job conclusion once completed.
	Conclusion string `json:"conclusion,omitempty"`
	// Runner is the runner that executed the job.
	Runner string `json:"runner,omitempty"`
	// Labels are the runner labels requested by the job.
	Labels []string `json:"labels,omitempty"`
	// URL is the job page on git.hanzo.ai.
	URL string `json:"url,omitempty"`
	// StartedAt is when the job started.
	StartedAt time.Time `json:"startedAt,omitzero"`
	// EndedAt is when the job ended.
	EndedAt time.Time `json:"endedAt,omitzero"`
	// Steps are the steps within the job.
	Steps []RunStep `json:"steps,omitempty"`
}

// RunStep is one step in a job.
type RunStep struct {
	// Number is the 1-based step index.
	Number int `json:"number"`
	// Name is the step name.
	Name string `json:"name"`
	// Status is the step status.
	Status string `json:"status"`
	// Conclusion is the step conclusion.
	Conclusion string `json:"conclusion,omitempty"`
}

// RunLogsQuery addresses job logs for one workflow run under /v1/ci/runs/:id/logs.
type RunLogsQuery struct {
	// ID is the numeric forge run id from the :id path segment.
	ID string `json:"id"`
	// Repo is the forge repository in owner/name form.
	Repo string `query:"repo" json:"repo"`
	// Job optionally selects one job by numeric id or exact name; empty reads failed jobs.
	Job string `query:"job" json:"job,omitempty"`
}

// RunLogsResult holds the run summary and selected job logs.
type RunLogsResult struct {
	// Run is the run metadata (without full jobs list).
	Run RunDetail `json:"run"`
	// Jobs are the logs of matched jobs (up to 4).
	Jobs []JobLog `json:"jobs"`
	// More is how many additional matched jobs were omitted.
	More int `json:"more,omitempty"`
}

// JobLog is one job's failing lines and log tail.
type JobLog struct {
	// ID is the job id.
	ID int64 `json:"id"`
	// Name is the job name.
	Name string `json:"name"`
	// Status is the job status.
	Status string `json:"status"`
	// Conclusion is the job conclusion.
	Conclusion string `json:"conclusion,omitempty"`
	// Failing are extracted diagnostic/failure lines.
	Failing []string `json:"failing"`
	// Log is the bounded tail of the job log.
	Log string `json:"log"`
	// Truncated reports whether earlier log lines were omitted.
	Truncated bool `json:"truncated"`
	// Fault is set if this job's log could not be fetched.
	Fault string `json:"fault,omitempty"`
}

func splitRepo(raw string) (owner, name string, err error) {
	parts := strings.Split(strings.TrimSpace(raw), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", zip.ErrBadRequest("repo must be in owner/name form")
	}
	return parts[0], parts[1], nil
}

func allowedOwner(org, owner string) bool {
	if org == authz.AdminOrg {
		return true
	}
	if strings.EqualFold(org, owner) {
		return true
	}
	for _, ns := range estateNamespaces[org] {
		if strings.EqualFold(ns, owner) {
			return true
		}
	}
	return false
}

func mapForgeErr(err error, notFound string) error {
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return zip.ErrNotFound(notFound)
	case errors.Is(err, forge.ErrRefused), errors.Is(err, forge.ErrUnknownActor):
		return zip.ErrForbidden(err.Error())
	default:
		return forgeUnavailable(err)
	}
}

// runDetail returns one workflow run with its jobs, steps, and smoked artifact digests.
func (o ops) runDetail(ctx context.Context, in *RunDetailQuery) (*RunDetail, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	org, ok := viewer(c)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	owner, name, err := splitRepo(in.Repo)
	if err != nil {
		return nil, err
	}
	if !allowedOwner(org, owner) {
		return nil, zip.ErrForbidden(owner + " is not a forge namespace of your org")
	}
	runID, err := strconv.ParseInt(strings.TrimSpace(in.ID), 10, 64)
	if err != nil || runID <= 0 {
		return nil, zip.ErrBadRequest("run id must be a positive integer")
	}
	fc, err := ciForge(ctx)
	if err != nil {
		return nil, err
	}
	r, err := fc.Run(ctx, owner, name, runID)
	if err != nil {
		return nil, mapForgeErr(err, "run not found on forge")
	}
	jobs, err := fc.Jobs(ctx, owner, name, runID)
	if err != nil {
		return nil, mapForgeErr(err, "run jobs not found on forge")
	}
	artifacts := []string{}
	if r.SHA != "" {
		if refs, rerr := fc.Refs(ctx, owner, name, "tags/smoked/sha256-"); rerr == nil {
			for _, ref := range refs {
				if !ref.Annotated && ref.SHA == r.SHA {
					artifacts = append(artifacts, "sha256:"+strings.TrimPrefix(ref.Name, "refs/tags/smoked/sha256-"))
				}
			}
		}
	}
	out := &RunDetail{
		ID: r.ID, Number: r.Number, Org: owner, Repo: name,
		Ref: r.Ref, Commit: r.SHA, Event: r.Event, Workflow: r.Workflow, Actor: r.Actor,
		Status: r.Status, Conclusion: r.Conclusion, URL: r.URL,
		StartedAt: r.StartedAt, EndedAt: r.EndedAt,
		Jobs: make([]RunJob, 0, len(jobs)), Artifacts: artifacts,
	}
	for _, j := range jobs {
		rj := RunJob{
			ID: j.ID, Name: j.Name, Status: j.Status, Conclusion: j.Conclusion,
			Runner: j.Runner, Labels: j.Labels, URL: j.URL,
			StartedAt: j.StartedAt, EndedAt: j.EndedAt,
		}
		for _, s := range j.Steps {
			rj.Steps = append(rj.Steps, RunStep{Number: s.Number, Name: s.Name, Status: s.Status, Conclusion: s.Conclusion})
		}
		out.Jobs = append(out.Jobs, rj)
	}
	if o.events != nil && out.Status == "completed" {
		o.events.ObserveDetail(ctx, out)
	}
	return out, nil
}

// runLogs returns job logs and extracted failure lines for a forge workflow run.
func (o ops) runLogs(ctx context.Context, in *RunLogsQuery) (*RunLogsResult, error) {
	detail, err := o.runDetail(ctx, &RunDetailQuery{ID: in.ID, Repo: in.Repo})
	if err != nil {
		return nil, err
	}
	owner, name, _ := splitRepo(in.Repo)
	fc, err := ciForge(ctx)
	if err != nil {
		return nil, err
	}
	want := strings.TrimSpace(in.Job)
	res := &RunLogsResult{Jobs: []JobLog{}}
	for _, j := range detail.Jobs {
		failed := j.Conclusion == "failure" || j.Status == "failure"
		if want == "" && !failed || want != "" && want != j.Name && want != strconv.FormatInt(j.ID, 10) {
			continue
		}
		if len(res.Jobs) >= 4 {
			res.More++
			continue
		}
		jl := JobLog{ID: j.ID, Name: j.Name, Status: j.Status, Conclusion: j.Conclusion, Failing: []string{}}
		l, lerr := fc.Log(ctx, owner, name, j.ID)
		if lerr != nil {
			jl.Fault = lerr.Error()
		} else {
			jl.Failing = append(jl.Failing, l.Failing...)
			jl.Log = l.Text
			jl.Truncated = l.Truncated
		}
		res.Jobs = append(res.Jobs, jl)
	}
	if want != "" && len(res.Jobs) == 0 {
		return nil, zip.ErrNotFound("run has no job " + want)
	}
	runCopy := *detail
	runCopy.Jobs = nil
	res.Run = runCopy
	return res, nil
}
