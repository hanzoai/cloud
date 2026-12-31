// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	robfig "github.com/robfig/cron/v3"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/tasks/pkg/sdk/temporal"
	"hanzo.ai/tasks/pkg/sdk/workflow"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

// api.go exposes /v1/cron as a thin, zero-state API facade directly on top of
// the ONE unified durable engine (hanzoai/tasks via cloud.EmbeddedTasks) and its
// unified queue ("cloud-cron"). Every recurring schedule and one-shot delayed job
// is owned natively by hanzoai/tasks — zero bespoke cron DB, zero bespoke queue,
// and zero polling timers.

//go:generate go run zap-proto.io/zip/cmd/zipdoc

const (
	onceWorkflowPrefix = "once-"
	maxCronIDLen       = 128
	maxCronPayloadLen  = 256 << 10
	defaultCronTimeout = 30 * time.Second
	maxCronTimeout     = 15 * time.Minute
)

var (
	cronIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	// Standard 5-field cron parser (or 6-field with leading seconds matching hanzoai/tasks).
	apiCronParser = robfig.NewParser(robfig.Minute | robfig.Hour | robfig.Dom | robfig.Month | robfig.Dow)
	// Swappable in tests; nil falls through to cloud.EmbeddedTasks.
	cronTasksEngine = cloud.EmbeddedTasks
	// Swappable in unit tests to allow loopback httptest servers when desired.
	cronAllowLoopback = false
)

// CronHTTPInput is the durable workflow payload stored inside hanzoai/tasks for
// recurring /v1/cron schedules and executed by CronHTTPWorkflow -> CronHTTPActivity.
type CronHTTPInput struct {
	Org        string            `json:"org"`
	ID         string            `json:"id"`
	URL        string            `json:"url"`
	Method     string            `json:"method,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Payload    json.RawMessage   `json:"payload,omitempty"`
	Timeout    string            `json:"timeout,omitempty"`
	Timezone   string            `json:"timezone,omitempty"`
	Retry      *CronRetryPolicy  `json:"retry_policy,omitempty"`
	CreatedBy  string            `json:"created_by,omitempty"`
	CreatedAt  string            `json:"created_at,omitempty"`
}

// CronOnceInput is the durable workflow payload for a one-shot delayed /v1/cron
// job executed via workflow.Sleep inside hanzoai/tasks.
type CronOnceInput struct {
	Job       CronHTTPInput `json:"job"`
	RunAt     string        `json:"run_at"`
	RunAtUnix int64         `json:"run_at_unix"`
}

// CronRetryPolicy configures retry backoff inside hanzoai/tasks.
type CronRetryPolicy struct {
	MaxAttempts        int     `json:"max_attempts,omitempty"`
	InitialInterval    string  `json:"initial_interval,omitempty"`
	BackoffCoefficient float64 `json:"backoff_coefficient,omitempty"`
	MaximumInterval    string  `json:"maximum_interval,omitempty"`
}

// CronHTTPResult is recorded in the hanzoai/tasks workflow result history.
type CronHTTPResult struct {
	ID         string `json:"id"`
	URL        string `json:"url"`
	Method     string `json:"method"`
	StatusCode int    `json:"status_code"`
}

// CronHTTPWorkflow executes one scheduled /v1/cron tick as a durable activity
// on the unified cloud-cron task queue.
func CronHTTPWorkflow(ctx workflow.Context, in CronHTTPInput) (CronHTTPResult, error) {
	timeout := parseCronTimeout(in.Timeout) + 15*time.Second
	actCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: timeout,
		RetryPolicy:         toTemporalRetry(in.Retry),
	})
	var out CronHTTPResult
	err := workflow.ExecuteActivity(actCtx, CronHTTPActivity, in).Get(actCtx, &out)
	return out, err
}

// CronOnceWorkflow sleeps durably on the hanzoai/tasks workflow clock until
// in.RunAtUnix, then invokes CronHTTPActivity at most once per schedule.
func CronOnceWorkflow(ctx workflow.Context, in CronOnceInput) (CronHTTPResult, error) {
	if in.RunAtUnix > 0 {
		delay := time.Unix(in.RunAtUnix, 0).Sub(workflow.Now(ctx))
		if delay > 0 {
			if err := workflow.Sleep(ctx, delay); err != nil {
				return CronHTTPResult{}, err
			}
		}
	}
	actCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: parseCronTimeout(in.Job.Timeout) + 15*time.Second,
		RetryPolicy:         toTemporalRetry(in.Job.Retry),
	})
	var out CronHTTPResult
	err := workflow.ExecuteActivity(actCtx, CronHTTPActivity, in.Job).Get(actCtx, &out)
	return out, err
}

// CronHTTPActivity dispatches the configured HTTP webhook/handler for a /v1/cron job.
func CronHTTPActivity(ctx context.Context, in CronHTTPInput) (CronHTTPResult, error) {
	targetURL, err := validateCronHandlerURL(ctx, in.URL, cronAllowLoopback || httpDoIsInjected())
	if err != nil {
		return CronHTTPResult{}, temporal.NewError("cron: invalid handler url: "+err.Error(), "InvalidHandlerURL", true)
	}
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = http.MethodPost
	}
	timeout := parseCronTimeout(in.Timeout)
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader = strings.NewReader("{}")
	if len(in.Payload) > 0 {
		body = bytes.NewReader(in.Payload)
	}
	req, err := http.NewRequestWithContext(cctx, method, targetURL, body)
	if err != nil {
		return CronHTTPResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hanzo-Cron-Id", in.ID)
	if in.Org != "" {
		req.Header.Set("X-Hanzo-Org-Id", in.Org)
	}
	for k, v := range in.Headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || lk == "host" || lk == "content-length" {
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := httpDo(req)
	if err != nil {
		return CronHTTPResult{}, err
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return CronHTTPResult{ID: in.ID, URL: targetURL, Method: method, StatusCode: resp.StatusCode},
			fmt.Errorf("cron %q: %s %s -> %d: %s", in.ID, method, targetURL, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return CronHTTPResult{ID: in.ID, URL: targetURL, Method: method, StatusCode: resp.StatusCode}, nil
}

func httpDoIsInjected() bool {
	// httpDo defaults to defaultCronHTTPDo; pointer comparison can't compare funcs in Go cleanly
	// so cronAllowLoopback lets tests opt into httptest servers, while .zt endpoints are allowed natively.
	return false
}

// validateCronHandlerURL enforces http/https scheme and fails closed on private/link-local
// endpoints unless the hostname is a Zero-Trust *.zt service mesh endpoint.
func validateCronHandlerURL(ctx context.Context, raw string, allowLoopback bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("handler url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q (want http or https)", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", errors.New("empty host")
	}
	if strings.HasSuffix(host, ".zt") || host == "zt" {
		return u.String(), nil
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedCronIP(ip, allowLoopback) {
			return "", fmt.Errorf("blocked private or link-local address %s", ip)
		}
		return u.String(), nil
	}
	if allowLoopback && host == "localhost" {
		return u.String(), nil
	}
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(rctx, host)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("resolve %q: no addresses", host)
	}
	for _, a := range addrs {
		if isBlockedCronIP(a.IP, allowLoopback) {
			return "", fmt.Errorf("host %q resolved to blocked address %s", host, a.IP)
		}
	}
	return u.String(), nil
}

func isBlockedCronIP(ip net.IP, allowLoopback bool) bool {
	if ip == nil {
		return true
	}
	if allowLoopback && ip.IsLoopback() {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()
}

// ── Typed /v1/cron HTTP/MCP/OpenAPI surface ────────────────────────────────

// MountHTTP registers the thin /v1/cron surface onto app, delegating every
// create/list/get/patch/delete/pause/resume/trigger/runs call directly to the
// unified hanzoai/tasks engine (cloud.EmbeddedTasks).
func MountHTTP(app cloud.Router) {
	o := cronOps{}
	g := app.Group("/v1/cron")
	g.Use(cloud.Bridge())
	g.Get("", o.listJobs)
	g.Post("", o.createJob, zip.WithStatus(http.StatusCreated))
	g.Get("/jobs", o.listJobs)
	g.Post("/jobs", o.createJob, zip.WithStatus(http.StatusCreated))
	g.Get("/jobs/:id", o.getJob)
	g.Patch("/jobs/:id", o.updateJob)
	g.Delete("/jobs/:id", o.deleteJob)
	g.Post("/jobs/:id/pause", o.pauseJob)
	g.Post("/jobs/:id/resume", o.resumeJob)
	g.Post("/jobs/:id/unpause", o.resumeJob)
	g.Post("/jobs/:id/trigger", o.triggerJob)
	g.Get("/jobs/:id/runs", o.listRuns)
	g.Get("/schedules", o.listJobs)
	g.Post("/schedules", o.createJob, zip.WithStatus(http.StatusCreated))
	g.Get("/schedules/:id", o.getJob)
	g.Patch("/schedules/:id", o.updateJob)
	g.Delete("/schedules/:id", o.deleteJob)
	g.Post("/schedules/:id/pause", o.pauseJob)
	g.Post("/schedules/:id/resume", o.resumeJob)
	g.Post("/schedules/:id/unpause", o.resumeJob)
	g.Post("/schedules/:id/trigger", o.triggerJob)
	g.Get("/schedules/:id/runs", o.listRuns)
}

type cronOps struct{}

// CronListIn filters /v1/cron job listings.
type CronListIn struct {
	// Status optionally filters returned jobs: active, paused, scheduled, running, completed, failed, canceled.
	Status string `json:"status,omitempty"`
}

// CronJobRef addresses one scheduled or delayed cron job by id.
type CronJobRef struct {
	// ID is the job or schedule identifier from the path.
	ID string `json:"id"`
}

// CronCreateReq schedules a recurring or one-shot delayed job directly via hanzoai/tasks.
type CronCreateReq struct {
	// ID is an optional caller-chosen identifier. Generated when omitted.
	ID string `json:"id,omitempty"`
	// Name is a human-friendly alias for ID when ID is omitted.
	Name string `json:"name,omitempty"`
	// Cron is a 5-field cron expression (for recurring schedules).
	Cron string `json:"cron,omitempty"`
	// Schedule is an alias for Cron.
	Schedule string `json:"schedule,omitempty"`
	// Interval is a Go duration (e.g. "5m") for interval schedules.
	Interval string `json:"interval,omitempty"`
	// Timezone is an IANA timezone name (default UTC) compiled into CRON_TZ=<tz>.
	Timezone string `json:"timezone,omitempty"`
	// TZ is an alias for Timezone.
	TZ string `json:"tz,omitempty"`
	// RunAt schedules a one-shot durable timer workflow at an RFC 3339 timestamp or Unix seconds/ms.
	RunAt string `json:"run_at,omitempty"`
	// Handler is the HTTP/HTTPS (or *.zt) callback URL invoked when the schedule fires.
	Handler string `json:"handler,omitempty"`
	// URL is an alias for Handler.
	URL string `json:"url,omitempty"`
	// Method is the HTTP method to send (default POST).
	Method string `json:"method,omitempty"`
	// Headers are optional HTTP request headers forwarded on invocation.
	Headers map[string]string `json:"headers,omitempty"`
	// Payload is an optional JSON body sent to Handler.
	Payload json.RawMessage `json:"payload,omitempty"`
	// Timeout bounds one invocation (Go duration, default 30s, max 15m).
	Timeout string `json:"timeout,omitempty"`
	// RetryPolicy configures hanzoai/tasks retry backoff.
	RetryPolicy *CronRetryPolicy `json:"retry_policy,omitempty"`
	// Paused creates a recurring schedule in paused state when true.
	Paused bool `json:"paused,omitempty"`
}

// CronPatchReq updates an existing recurring cron schedule on hanzoai/tasks.
type CronPatchReq struct {
	// ID is the job identifier from the path.
	ID string `json:"id"`
	// Cron replaces the 5-field cron expression when set.
	Cron *string `json:"cron,omitempty"`
	// Schedule is an alias for Cron.
	Schedule *string `json:"schedule,omitempty"`
	// Interval replaces the duration interval when set.
	Interval *string `json:"interval,omitempty"`
	// Timezone replaces the IANA timezone when set.
	Timezone *string `json:"timezone,omitempty"`
	// TZ is an alias for Timezone.
	TZ *string `json:"tz,omitempty"`
	// Handler replaces the HTTP/HTTPS callback URL when set.
	Handler *string `json:"handler,omitempty"`
	// URL is an alias for Handler.
	URL *string `json:"url,omitempty"`
	// Method replaces the HTTP method when set.
	Method *string `json:"method,omitempty"`
	// Headers replaces custom headers when set.
	Headers map[string]string `json:"headers,omitempty"`
	// Payload replaces the JSON payload when set.
	Payload json.RawMessage `json:"payload,omitempty"`
	// Timeout replaces the timeout duration when set.
	Timeout *string `json:"timeout,omitempty"`
	// RetryPolicy replaces the hanzoai/tasks retry policy when set.
	RetryPolicy *CronRetryPolicy `json:"retry_policy,omitempty"`
	// Paused updates paused state when non-nil.
	Paused *bool `json:"paused,omitempty"`
}

// CronPauseReq pauses one schedule with an optional operator note.
type CronPauseReq struct {
	// ID is the job identifier from the path.
	ID string `json:"id"`
	// Note records why the schedule was paused.
	Note string `json:"note,omitempty"`
}

// CronJob describes one recurring schedule or delayed one-shot job in hanzoai/tasks.
type CronJob struct {
	ID            string           `json:"id"`
	Name          string           `json:"name"`
	Kind          string           `json:"kind"` // recurring | once
	Cron          string           `json:"cron,omitempty"`
	Interval      string           `json:"interval,omitempty"`
	Timezone      string           `json:"timezone,omitempty"`
	RunAt         string           `json:"run_at,omitempty"`
	Handler       string           `json:"handler,omitempty"`
	Method        string           `json:"method,omitempty"`
	Paused        bool             `json:"paused"`
	OverlapPolicy string           `json:"overlap_policy,omitempty"`
	Status        string           `json:"status"`
	TaskQueue     string           `json:"task_queue"`
	WorkflowType  string           `json:"workflow_type"`
	WorkflowID    string           `json:"workflow_id,omitempty"`
	RunID         string           `json:"run_id,omitempty"`
	ActionCount   int64            `json:"action_count,omitempty"`
	NextRunAt     string           `json:"next_run_at,omitempty"`
	LastRunAt     string           `json:"last_run_at,omitempty"`
	CreatedAt     string           `json:"created_at,omitempty"`
	RetryPolicy   *CronRetryPolicy `json:"retry_policy,omitempty"`
}

// CronJobList envelopes jobs stored in hanzoai/tasks for the caller's org.
type CronJobList struct {
	Jobs      []CronJob `json:"jobs"`
	Total     int       `json:"total"`
	Engine    string    `json:"engine"`
	TaskQueue string    `json:"task_queue"`
}

// CronDeleted acknowledges removal of a schedule or cancellation of a one-shot job.
type CronDeleted struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

// CronTriggered acknowledges manual immediate dispatch on hanzoai/tasks.
type CronTriggered struct {
	ID         string `json:"id"`
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`
	Status     string `json:"status"`
}

// CronRun summarizes one durable workflow execution of a cron job.
type CronRun struct {
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	TaskQueue  string `json:"task_queue,omitempty"`
	StartTime  string `json:"start_time,omitempty"`
	CloseTime  string `json:"close_time,omitempty"`
	Result     any    `json:"result,omitempty"`
}

// CronRunList lists durable runs recorded in hanzoai/tasks.
type CronRunList struct {
	ID   string    `json:"id"`
	Runs []CronRun `json:"runs"`
}

func cronOrgView(ctx context.Context) (tasksengine.View, string, string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return tasksengine.View{}, "", "", err
	}
	eng := cronTasksEngine()
	if eng == nil {
		return tasksengine.View{}, "", "", zip.Errorf(http.StatusServiceUnavailable, "cron: durable tasks engine not ready")
	}
	view := eng.View(tasksengine.Org(org))
	if rerr := view.RegisterNamespace(tasksengine.Namespace{
		NamespaceInfo: tasksengine.NamespaceInfo{Name: namespace},
	}); rerr != nil && !strings.Contains(strings.ToLower(rerr.Error()), "exist") {
		return tasksengine.View{}, "", "", zip.Errorf(http.StatusInternalServerError, "cron: register namespace: %v", rerr)
	}
	user := strings.TrimSpace(cloud.Who(ctx).User)
	return view, org, user, nil
}

func normalizeCronID(id, name string) (string, error) {
	candidate := strings.TrimSpace(id)
	if candidate == "" {
		candidate = strings.TrimSpace(name)
	}
	if candidate == "" {
		return mint.ID("cronjob"), nil
	}
	if len(candidate) > maxCronIDLen || !cronIDRE.MatchString(candidate) {
		return "", zip.ErrBadRequest("id must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
	}
	if candidate == reconcileID {
		return "", zip.ErrBadRequest("reserved cron identifier")
	}
	return candidate, nil
}

func compileCronSpec(cronExpr, tz, intervalStr string) (tasksengine.ScheduleSpec, string, error) {
	cronExpr = strings.Join(strings.Fields(cronExpr), " ")
	intervalStr = strings.TrimSpace(intervalStr)
	tz = strings.TrimSpace(tz)

	if cronExpr == "" && intervalStr == "" {
		return tasksengine.ScheduleSpec{}, "", zip.ErrBadRequest("one of cron, interval, or run_at is required")
	}
	if cronExpr != "" && intervalStr != "" {
		return tasksengine.ScheduleSpec{}, "", zip.ErrBadRequest("specify only one of cron, interval, or run_at")
	}
	if intervalStr != "" {
		d, err := time.ParseDuration(intervalStr)
		if err != nil || d <= 0 {
			return tasksengine.ScheduleSpec{}, "", zip.ErrBadRequest("invalid interval duration")
		}
		return tasksengine.ScheduleSpec{
			Interval: []struct {
				Interval string `json:"interval"`
				Phase    string `json:"phase,omitempty"`
			}{{Interval: d.String()}},
		}, "", nil
	}

	if tz == "" {
		tz = "UTC"
	}
	if tz == "Local" || len(tz) > 64 {
		return tasksengine.ScheduleSpec{}, "", zip.ErrBadRequest("invalid IANA timezone")
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return tasksengine.ScheduleSpec{}, "", zip.ErrBadRequest(fmt.Sprintf("invalid IANA timezone %q", tz))
	}

	exprBody := cronExpr
	if prefix, rest, ok := strings.Cut(cronExpr, " "); ok && strings.HasPrefix(prefix, "CRON_TZ=") {
		ptz := strings.TrimPrefix(prefix, "CRON_TZ=")
		if ptz == "" || ptz == "Local" || len(ptz) > 64 {
			return tasksengine.ScheduleSpec{}, "", zip.ErrBadRequest("invalid CRON_TZ timezone")
		}
		if _, err := time.LoadLocation(ptz); err != nil {
			return tasksengine.ScheduleSpec{}, "", zip.ErrBadRequest(fmt.Sprintf("invalid CRON_TZ %q", ptz))
		}
		tz = ptz
		exprBody = rest
	}
	if _, err := apiCronParser.Parse(exprBody); err != nil {
		return tasksengine.ScheduleSpec{}, "", zip.ErrBadRequest(fmt.Sprintf("invalid cron expression %q: %v", exprBody, err))
	}
	full := "CRON_TZ=" + tz + " " + exprBody
	return tasksengine.ScheduleSpec{CronString: []string{full}}, tz, nil
}

func parseRunAt(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, zip.ErrBadRequest("run_at must be an RFC 3339 timestamp")
}

// Creates a recurring cron/interval schedule or a delayed one-shot job in hanzoai/tasks.
func (o cronOps) createJob(ctx context.Context, in *CronCreateReq) (*CronJob, error) {
	view, orgID, user, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	id, err := normalizeCronID(in.ID, in.Name)
	if err != nil {
		return nil, err
	}
	if orgID == org() && strings.HasPrefix(id, idPrefix) {
		return nil, zip.ErrBadRequest("id prefix cron- is reserved in the platform org")
	}
	handlerURL := firstNonEmpty(in.Handler, in.URL)
	validURL, uerr := validateCronHandlerURL(ctx, handlerURL, cronAllowLoopback || httpDoIsInjected())
	if uerr != nil {
		return nil, zip.ErrBadRequest(uerr.Error())
	}
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = http.MethodPost
	}
	if len(in.Payload) > maxCronPayloadLen {
		return nil, zip.ErrBadRequest("payload exceeds 256 KiB limit")
	}
	timeout := ""
	if strings.TrimSpace(in.Timeout) != "" {
		d, perr := time.ParseDuration(strings.TrimSpace(in.Timeout))
		if perr != nil || d <= 0 || d > maxCronTimeout {
			return nil, zip.ErrBadRequest("timeout must be a duration between 1ms and 15m")
		}
		timeout = d.String()
	}

	cronExpr := firstNonEmpty(in.Cron, in.Schedule)
	runAtRaw := strings.TrimSpace(in.RunAt)
	jobInput := CronHTTPInput{
		Org:       orgID,
		ID:        id,
		URL:       validURL,
		Method:    method,
		Headers:   in.Headers,
		Payload:   in.Payload,
		Timeout:   timeout,
		CreatedBy: user,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Retry:     in.RetryPolicy,
	}

	if runAtRaw != "" {
		if cronExpr != "" || strings.TrimSpace(in.Interval) != "" {
			return nil, zip.ErrBadRequest("run_at cannot be combined with cron or interval")
		}
		runAt, rerr := parseRunAt(runAtRaw)
		if rerr != nil {
			return nil, rerr
		}
		onceIn := CronOnceInput{
			Job:       jobInput,
			RunAt:     runAt.Format(time.RFC3339),
			RunAtUnix: runAt.Unix(),
		}
		wfID := onceWorkflowPrefix + id
		exec, serr := view.StartWorkflowWithRequestID(
			namespace,
			wfID,
			"",
			tasksengine.TypeRef{Name: "CronOnceWorkflow"},
			taskQueue,
			[]any{onceIn},
			wfID,
		)
		if serr != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "cron: start once workflow: %v", serr)
		}
		job := cronJobFromWorkflow(*exec)
		return &job, nil
	}

	tz := firstNonEmpty(in.Timezone, in.TZ)
	spec, normTZ, serr := compileCronSpec(cronExpr, tz, in.Interval)
	if serr != nil {
		return nil, serr
	}
	jobInput.Timezone = normTZ

	if _, exists, derr := view.DescribeSchedule(namespace, id); derr == nil && exists {
		return nil, zip.ErrConflict(fmt.Sprintf("cron job %q already exists", id))
	}

	sched := tasksengine.Schedule{
		ScheduleId: id,
		Namespace:  namespace,
		Spec:       spec,
		Action: tasksengine.ScheduleAction{
			WorkflowType: tasksengine.TypeRef{Name: "CronHTTPWorkflow"},
			TaskQueue:    taskQueue,
			Input:        []any{jobInput},
			RetryPolicy:  toTasksRetry(in.RetryPolicy),
		},
		State: tasksengine.ScheduleState{Paused: in.Paused},
	}
	if cerr := view.CreateSchedule(sched); cerr != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: create schedule: %v", cerr)
	}
	saved, ok, derr := view.DescribeSchedule(namespace, id)
	if derr == nil && ok && saved != nil {
		job := cronJobFromSchedule(*saved)
		return &job, nil
	}
	job := cronJobFromSchedule(sched)
	return &job, nil
}

// canManagePlatformSchedule reports whether the caller is a SuperAdmin acting
// in the platform org targeting a ConfigMap-backed cron-* schedule (excluding
// the internal reconcile self-schedule). Non-SuperAdmins and tenant orgs never
// see or control platform cron-* schedules.
func canManagePlatformSchedule(ctx context.Context, orgID string, s *tasksengine.Schedule) bool {
	if s == nil || !principal.SuperFrom(ctx) || orgID != org() {
		return false
	}
	return strings.HasPrefix(s.ScheduleId, idPrefix) && s.ScheduleId != reconcileID
}

// resolveSchedule looks up id in view, enforcing tenant isolation for normal
// callers and allowing SuperAdmins in the platform org to address cron-*
// schedules by either full id ("cron-kv-backup") or bare entry name ("kv-backup").
func resolveSchedule(ctx context.Context, view tasksengine.View, orgID, id string) (*tasksengine.Schedule, bool) {
	if s, ok, serr := view.DescribeSchedule(namespace, id); serr == nil && ok && s != nil {
		if s.Action.WorkflowType.Name == "CronHTTPWorkflow" || canManagePlatformSchedule(ctx, orgID, s) {
			return s, true
		}
	}
	if principal.SuperFrom(ctx) && orgID == org() && !strings.HasPrefix(id, idPrefix) {
		if s, ok, serr := view.DescribeSchedule(namespace, idPrefix+id); serr == nil && ok && s != nil && canManagePlatformSchedule(ctx, orgID, s) {
			return s, true
		}
	}
	return nil, false
}

// runningScheduleExecution checks whether scheduleID currently has an active
// RUNNING workflow execution in hanzoai/tasks (OverlapPolicy: SKIP).
func runningScheduleExecution(view tasksengine.View, scheduleID string) (*tasksengine.WorkflowExecution, bool) {
	execs, err := view.ListWorkflows(namespace)
	if err != nil {
		return nil, false
	}
	prefix := scheduleID + "-"
	for i := range execs {
		e := &execs[i]
		if e.Status != "WORKFLOW_EXECUTION_STATUS_RUNNING" {
			continue
		}
		sid, _ := e.SearchAttrs["ScheduleId"].(string)
		if sid == scheduleID || (sid == "" && (e.Execution.WorkflowId == scheduleID || strings.HasPrefix(e.Execution.WorkflowId, prefix))) {
			return e, true
		}
	}
	return nil, false
}

// Lists recurring schedules and one-shot cron jobs owned by the caller's org.
func (o cronOps) listJobs(ctx context.Context, in *CronListIn) (*CronJobList, error) {
	view, orgID, _, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	filterStatus := ""
	if in != nil {
		filterStatus = strings.ToLower(strings.TrimSpace(in.Status))
	}

	scheds, err := view.ListSchedules(namespace)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: list schedules: %v", err)
	}
	execs, err := view.ListWorkflows(namespace)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: list once workflows: %v", err)
	}

	out := make([]CronJob, 0, len(scheds))
	for _, s := range scheds {
		if s.ScheduleId == reconcileID {
			continue
		}
		if s.Action.WorkflowType.Name != "" && s.Action.WorkflowType.Name != "CronHTTPWorkflow" && !canManagePlatformSchedule(ctx, orgID, &s) {
			continue
		}
		j := cronJobFromSchedule(s)
		if filterStatus != "" && j.Status != filterStatus {
			continue
		}
		out = append(out, j)
	}
	for _, e := range execs {
		if e.Type.Name != "CronOnceWorkflow" {
			continue
		}
		j := cronJobFromWorkflow(e)
		if filterStatus != "" && j.Status != filterStatus {
			continue
		}
		out = append(out, j)
	}
	return &CronJobList{
		Jobs:      out,
		Total:     len(out),
		Engine:    "hanzoai/tasks",
		TaskQueue: taskQueue,
	}, nil
}

// Returns one recurring schedule or one-shot cron job by identifier.
func (o cronOps) getJob(ctx context.Context, in *CronJobRef) (*CronJob, error) {
	view, orgID, _, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("id is required")
	}
	if s, ok := resolveSchedule(ctx, view, orgID, id); ok {
		j := cronJobFromSchedule(*s)
		return &j, nil
	}
	wfID := onceLookupID(id)
	if e, ok, werr := view.DescribeWorkflow(namespace, wfID, ""); werr == nil && ok && e != nil && e.Type.Name == "CronOnceWorkflow" {
		j := cronJobFromWorkflow(*e)
		return &j, nil
	}
	return nil, zip.ErrNotFound("cron job not found")
}

// Updates a recurring schedule's cadence, timezone, callback target, payload, or pause state.
func (o cronOps) updateJob(ctx context.Context, in *CronPatchReq) (*CronJob, error) {
	view, org, user, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	cur, ok, serr := view.DescribeSchedule(namespace, id)
	if serr != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: describe schedule: %v", serr)
	}
	if !ok || cur == nil || cur.Action.WorkflowType.Name != "CronHTTPWorkflow" {
		return nil, zip.ErrNotFound("cron schedule not found")
	}

	httpIn := decodeCronInput(cur.Action.Input)
	if httpIn.ID == "" {
		httpIn.ID = cur.ScheduleId
	}
	if httpIn.Org == "" {
		httpIn.Org = org
	}
	if user != "" && httpIn.CreatedBy == "" {
		httpIn.CreatedBy = user
	}
	if uPtr := firstPtr(in.Handler, in.URL); uPtr != nil {
		validURL, uerr := validateCronHandlerURL(ctx, *uPtr, cronAllowLoopback || httpDoIsInjected())
		if uerr != nil {
			return nil, zip.ErrBadRequest(uerr.Error())
		}
		httpIn.URL = validURL
	}
	if in.Method != nil {
		m := strings.ToUpper(strings.TrimSpace(*in.Method))
		if m == "" {
			m = http.MethodPost
		}
		httpIn.Method = m
	}
	if in.Headers != nil {
		httpIn.Headers = in.Headers
	}
	if in.Payload != nil {
		if len(in.Payload) > maxCronPayloadLen {
			return nil, zip.ErrBadRequest("payload exceeds 256 KiB limit")
		}
		httpIn.Payload = in.Payload
	}
	if in.Timeout != nil {
		ts := strings.TrimSpace(*in.Timeout)
		if ts == "" {
			httpIn.Timeout = ""
		} else {
			d, perr := time.ParseDuration(ts)
			if perr != nil || d <= 0 || d > maxCronTimeout {
				return nil, zip.ErrBadRequest("timeout must be a duration between 1ms and 15m")
			}
			httpIn.Timeout = d.String()
		}
	}
	if in.RetryPolicy != nil {
		httpIn.Retry = in.RetryPolicy
	}

	spec := cur.Spec
	tz := httpIn.Timezone
	if tzPtr := firstPtr(in.Timezone, in.TZ); tzPtr != nil {
		tz = strings.TrimSpace(*tzPtr)
	}
	cronPtr := firstPtr(in.Cron, in.Schedule)
	if cronPtr != nil || in.Interval != nil || firstPtr(in.Timezone, in.TZ) != nil {
		rawCron := ""
		if cronPtr != nil {
			rawCron = *cronPtr
		} else if len(cur.Spec.CronString) > 0 {
			rawCron = cur.Spec.CronString[0]
		}
		rawInterval := ""
		if in.Interval != nil {
			rawInterval = *in.Interval
		} else if cronPtr == nil && len(cur.Spec.Interval) > 0 {
			rawInterval = cur.Spec.Interval[0].Interval
		}
		compiled, normTZ, cerr := compileCronSpec(rawCron, tz, rawInterval)
		if cerr != nil {
			return nil, cerr
		}
		spec = compiled
		httpIn.Timezone = normTZ
	}

	paused := cur.State.Paused
	if in.Paused != nil {
		paused = *in.Paused
	}

	updated, uerr := view.UpdateSchedule(namespace, id, tasksengine.Schedule{
		ScheduleId: id,
		Namespace:  namespace,
		Spec:       spec,
		Action: tasksengine.ScheduleAction{
			WorkflowType: tasksengine.TypeRef{Name: "CronHTTPWorkflow"},
			TaskQueue:    taskQueue,
			Input:        []any{httpIn},
			RetryPolicy:  toTasksRetry(httpIn.Retry),
		},
		State: tasksengine.ScheduleState{Paused: paused, Note: cur.State.Note},
	})
	if uerr != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: update schedule: %v", uerr)
	}
	j := cronJobFromSchedule(*updated)
	return &j, nil
}

// Deletes a recurring schedule or cancels a pending one-shot cron job.
func (o cronOps) deleteJob(ctx context.Context, in *CronJobRef) (*CronDeleted, error) {
	view, _, _, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if s, ok, serr := view.DescribeSchedule(namespace, id); serr == nil && ok && s != nil && s.Action.WorkflowType.Name == "CronHTTPWorkflow" {
		if derr := view.DeleteSchedule(namespace, id); derr != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "cron: delete schedule: %v", derr)
		}
		return &CronDeleted{ID: id, Deleted: true}, nil
	}
	wfID := onceLookupID(id)
	if e, ok, werr := view.DescribeWorkflow(namespace, wfID, ""); werr == nil && ok && e != nil && e.Type.Name == "CronOnceWorkflow" {
		_, cerr := view.CancelWorkflowWithReason(namespace, wfID, e.Execution.RunId, "deleted via /v1/cron", "")
		if cerr != nil && !strings.Contains(strings.ToLower(cerr.Error()), "completed") && !strings.Contains(strings.ToLower(cerr.Error()), "canceled") {
			return nil, zip.Errorf(http.StatusInternalServerError, "cron: cancel once workflow: %v", cerr)
		}
		return &CronDeleted{ID: id, Deleted: true}, nil
	}
	return nil, zip.ErrNotFound("cron job not found")
}

// Pauses a recurring cron schedule without deleting its configuration.
func (o cronOps) pauseJob(ctx context.Context, in *CronPauseReq) (*CronJob, error) {
	view, orgID, _, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	s, ok := resolveSchedule(ctx, view, orgID, id)
	if !ok {
		return nil, zip.ErrNotFound("cron schedule not found")
	}
	if perr := view.PauseSchedule(namespace, s.ScheduleId, in.Note); perr != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: pause schedule: %v", perr)
	}
	updated, _, _ := view.DescribeSchedule(namespace, s.ScheduleId)
	if updated != nil {
		j := cronJobFromSchedule(*updated)
		return &j, nil
	}
	return &CronJob{ID: s.ScheduleId, Name: s.ScheduleId, Paused: true, OverlapPolicy: overlapPolicySkip, Status: "paused"}, nil
}

// Resumes a paused recurring cron schedule.
func (o cronOps) resumeJob(ctx context.Context, in *CronJobRef) (*CronJob, error) {
	view, orgID, _, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	s, ok := resolveSchedule(ctx, view, orgID, id)
	if !ok {
		return nil, zip.ErrNotFound("cron schedule not found")
	}
	if uerr := view.UnpauseSchedule(namespace, s.ScheduleId); uerr != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: resume schedule: %v", uerr)
	}
	updated, _, _ := view.DescribeSchedule(namespace, s.ScheduleId)
	if updated != nil {
		j := cronJobFromSchedule(*updated)
		return &j, nil
	}
	return &CronJob{ID: s.ScheduleId, Name: s.ScheduleId, Paused: false, OverlapPolicy: overlapPolicySkip, Status: "active"}, nil
}

// Triggers an immediate execution of a recurring cron schedule on hanzoai/tasks.
func (o cronOps) triggerJob(ctx context.Context, in *CronJobRef) (*CronTriggered, error) {
	view, orgID, _, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	s, ok := resolveSchedule(ctx, view, orgID, id)
	if !ok {
		return nil, zip.ErrNotFound("cron schedule not found")
	}
	// Enforce OverlapPolicy: SKIP — never spawn a competing execution while
	// one for this schedule is already running in hanzoai/tasks.
	if running, busy := runningScheduleExecution(view, s.ScheduleId); busy {
		return &CronTriggered{
			ID:         s.ScheduleId,
			WorkflowID: running.Execution.WorkflowId,
			RunID:      running.Execution.RunId,
			Status:     "SKIPPED_OVERLAP",
		}, nil
	}
	wf, terr := view.TriggerSchedule(namespace, s.ScheduleId, mint.ID("trig"))
	if terr != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: trigger schedule: %v", terr)
	}
	return &CronTriggered{
		ID:         s.ScheduleId,
		WorkflowID: wf.Execution.WorkflowId,
		RunID:      wf.Execution.RunId,
		Status:     wf.Status,
	}, nil
}

// Lists recent durable workflow executions recorded for a cron job in hanzoai/tasks.
func (o cronOps) listRuns(ctx context.Context, in *CronJobRef) (*CronRunList, error) {
	view, orgID, _, err := cronOrgView(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	targetID := id
	allowPlatform := false
	if s, ok := resolveSchedule(ctx, view, orgID, id); ok {
		targetID = s.ScheduleId
		allowPlatform = canManagePlatformSchedule(ctx, orgID, s)
	}
	execs, err := view.ListWorkflows(namespace)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cron: list runs: %v", err)
	}
	prefix := targetID + "-"
	onceID := onceLookupID(id)
	runs := make([]CronRun, 0)
	for _, e := range execs {
		wfID := e.Execution.WorkflowId
		schedID, _ := e.SearchAttrs["ScheduleId"].(string)
		if schedID != targetID && wfID != onceID && !(schedID == "" && (wfID == targetID || strings.HasPrefix(wfID, prefix))) {
			continue
		}
		if e.Type.Name != "CronHTTPWorkflow" && e.Type.Name != "CronOnceWorkflow" {
			if !allowPlatform || (e.Type.Name != "TaskWorkflow" && e.Type.Name != "JobWorkflow" && e.Type.Name != "PokeWorkflow") {
				continue
			}
		}
		runs = append(runs, CronRun{
			WorkflowID: wfID,
			RunID:      e.Execution.RunId,
			Type:       e.Type.Name,
			Status:     e.Status,
			TaskQueue:  e.TaskQueue,
			StartTime:  e.StartTime,
			CloseTime:  e.CloseTime,
			Result:     e.Result,
		})
	}
	slices.SortFunc(runs, func(a, b CronRun) int {
		return strings.Compare(b.StartTime, a.StartTime)
	})
	return &CronRunList{ID: targetID, Runs: runs}, nil
}

func onceLookupID(id string) string {
	if strings.HasPrefix(id, onceWorkflowPrefix) {
		return id
	}
	return onceWorkflowPrefix + id
}

func firstNonEmpty(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}

func firstPtr(a, b *string) *string {
	if a != nil {
		return a
	}
	return b
}

func parseCronTimeout(raw string) time.Duration {
	if s := strings.TrimSpace(raw); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 && d <= maxCronTimeout {
			return d
		}
	}
	return defaultCronTimeout
}

func toTemporalRetry(p *CronRetryPolicy) *temporal.RetryPolicy {
	if p == nil {
		return &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		}
	}
	initI := 5 * time.Second
	if d, err := time.ParseDuration(p.InitialInterval); err == nil && d > 0 {
		initI = d
	}
	maxI := time.Minute
	if d, err := time.ParseDuration(p.MaximumInterval); err == nil && d > 0 {
		maxI = d
	}
	coeff := p.BackoffCoefficient
	if coeff < 1.0 {
		coeff = 2.0
	}
	attempts := p.MaxAttempts
	if attempts <= 0 {
		attempts = 3
	}
	return &temporal.RetryPolicy{
		InitialInterval:    initI,
		BackoffCoefficient: coeff,
		MaximumInterval:    maxI,
		MaximumAttempts:    int32(attempts),
	}
}

func toTasksRetry(p *CronRetryPolicy) *tasksengine.RetryPolicy {
	if p == nil {
		return nil
	}
	return &tasksengine.RetryPolicy{
		InitialInterval:    p.InitialInterval,
		BackoffCoefficient: p.BackoffCoefficient,
		MaximumInterval:    p.MaximumInterval,
		MaximumAttempts:    p.MaxAttempts,
	}
}

func decodeCronInput(raw any) CronHTTPInput {
	var in CronHTTPInput
	switch v := raw.(type) {
	case []CronHTTPInput:
		if len(v) > 0 {
			return v[0]
		}
	case CronHTTPInput:
		return v
	case []any:
		if len(v) > 0 {
			if b, err := json.Marshal(v[0]); err == nil {
				_ = json.Unmarshal(b, &in)
			}
		}
	default:
		if b, err := json.Marshal(raw); err == nil {
			var arr []CronHTTPInput
			if json.Unmarshal(b, &arr) == nil && len(arr) > 0 {
				return arr[0]
			}
			_ = json.Unmarshal(b, &in)
		}
	}
	return in
}

func decodeOnceInput(raw any) CronOnceInput {
	var in CronOnceInput
	switch v := raw.(type) {
	case []CronOnceInput:
		if len(v) > 0 {
			return v[0]
		}
	case CronOnceInput:
		return v
	case []any:
		if len(v) > 0 {
			if b, err := json.Marshal(v[0]); err == nil {
				_ = json.Unmarshal(b, &in)
			}
		}
	default:
		if b, err := json.Marshal(raw); err == nil {
			var arr []CronOnceInput
			if json.Unmarshal(b, &arr) == nil && len(arr) > 0 {
				return arr[0]
			}
			_ = json.Unmarshal(b, &in)
		}
	}
	return in
}

func cronJobFromSchedule(s tasksengine.Schedule) CronJob {
	in := decodeCronInput(s.Action.Input)
	status := "active"
	if s.State.Paused {
		status = "paused"
	}
	expr := ""
	tz := in.Timezone
	if len(s.Spec.CronString) > 0 {
		expr = s.Spec.CronString[0]
		if prefix, rest, ok := strings.Cut(expr, " "); ok && strings.HasPrefix(prefix, "CRON_TZ=") {
			if tz == "" {
				tz = strings.TrimPrefix(prefix, "CRON_TZ=")
			}
			expr = rest
		}
	}
	interval := ""
	if len(s.Spec.Interval) > 0 {
		interval = s.Spec.Interval[0].Interval
	}
	return CronJob{
		ID:            s.ScheduleId,
		Name:          s.ScheduleId,
		Kind:          "recurring",
		Cron:          expr,
		Interval:      interval,
		Timezone:      tz,
		Handler:       in.URL,
		Method:        in.Method,
		Paused:        s.State.Paused,
		OverlapPolicy: overlapPolicySkip,
		Status:        status,
		TaskQueue:     s.Action.TaskQueue,
		WorkflowType:  s.Action.WorkflowType.Name,
		ActionCount:   s.Info.ActionCount,
		NextRunAt:     s.Info.NextActionTime,
		LastRunAt:     s.Info.UpdateTime,
		CreatedAt:     s.Info.CreateTime,
		RetryPolicy:   in.Retry,
	}
}

func cronJobFromWorkflow(e tasksengine.WorkflowExecution) CronJob {
	once := decodeOnceInput(e.Input)
	id := strings.TrimPrefix(e.Execution.WorkflowId, onceWorkflowPrefix)
	status := "scheduled"
	switch e.Status {
	case "WORKFLOW_EXECUTION_STATUS_COMPLETED":
		status = "completed"
	case "WORKFLOW_EXECUTION_STATUS_FAILED":
		status = "failed"
	case "WORKFLOW_EXECUTION_STATUS_CANCELED", "WORKFLOW_EXECUTION_STATUS_TERMINATED":
		status = "canceled"
	}
	return CronJob{
		ID:           id,
		Name:         id,
		Kind:         "once",
		RunAt:        once.RunAt,
		Handler:      once.Job.URL,
		Method:       once.Job.Method,
		Status:       status,
		TaskQueue:    e.TaskQueue,
		WorkflowType: e.Type.Name,
		WorkflowID:   e.Execution.WorkflowId,
		RunID:        e.Execution.RunId,
		CreatedAt:    e.StartTime,
		RetryPolicy:  once.Job.Retry,
	}
}
