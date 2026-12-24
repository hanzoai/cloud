package agents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"hanzo.ai/cloud/internal/aimodel"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/text"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/infer"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// ListAgentRuns returns the caller's own runs of one agent, newest first — each
// run's input, its output or its error, and how long it took. A run is the
// person's who asked for it, so another member's runs are not listed, nor an
// org admin's view of them; a run no person asked for (a schedule) is listed to a
// SuperAdmin alone. Every row is a run that actually happened.
//
// Example: {"ref": "helper", "limit": 20}
func (o agentOps) runs(ctx context.Context, in *runsQuery) (*runList, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	a, err := sto.Resolve(ctx, org, strings.TrimSpace(in.Ref))
	if err == errNotFound {
		return nil, zip.ErrNotFound("agent not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "resolve: %v", err)
	}
	// ListRuns owns the page bound: it reads 0 (absent) and anything outside
	// 1..200 as its own 50, which is exactly what an unparseable ?limit= produced
	// before — the binder leaves the field at zero for the same input.
	runs, err := sto.ListRuns(ctx, org, a.Name, runScopeOf(ctx, org), in.Limit)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "runs: %v", err)
	}
	out := make([]agentRunView, 0, len(runs))
	for _, r := range runs {
		out = append(out, toRunView(r))
	}
	return &runList{Runs: out}, nil
}

// GetAgentRun returns one recorded run of a specific agent, scoped to the caller's
// own runs (the same visibility rule ListAgentRuns uses). Poll this after starting
// an async run with POST /v1/agent/{ref}/run {"async": true}.
//
// Example: {"ref": "helper", "id": "run_1"}
func (o agentOps) getRun(ctx context.Context, in *agentRunRef) (*agentRunView, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	a, err := sto.Resolve(ctx, org, strings.TrimSpace(in.Ref))
	if err == errNotFound {
		return nil, zip.ErrNotFound("agent not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "resolve: %v", err)
	}
	r, err := sto.GetRun(ctx, org, strings.TrimSpace(in.ID), runScopeOf(ctx, org))
	if err == errRunNotFound || (err == nil && r.AgentName != a.Name) {
		return nil, zip.ErrNotFound("run not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get run: %v", err)
	}
	v := toRunView(r)
	return &v, nil
}

// GetOrgRun returns one recorded agent run by id in the caller's org, scoped to
// the caller's own runs. Poll this after starting an async run with
// POST /v1/agent/{ref}/run {"async": true}.
//
// Example: {"id": "run_1"}
func (o agentOps) getOrgRun(ctx context.Context, in *runRef) (*agentRunView, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	r, err := sto.GetRun(ctx, org, strings.TrimSpace(in.ID), runScopeOf(ctx, org))
	if err == errRunNotFound {
		return nil, zip.ErrNotFound("run not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get run: %v", err)
	}
	v := toRunView(r)
	return &v, nil
}

// ListOrgRuns returns the caller's own agent runs across EVERY agent of the org,
// newest first — what ran, on which model, how long it took, and why it failed.
// A run is the person's who asked for it: another member's never appears, and a
// run no person asked for (a schedule) appears to a SuperAdmin alone.
//
// It is the feed the per-agent history could not be: an operator asking "what is
// this tenant's agent plane doing" does not start out knowing an agent ref, and
// answering by listing the agents and then paging each one's history is N+1 round
// trips to reconstruct one ordering the database already has (RunsSince, ordered
// by created_at over the org index).
//
// The org is the CALLER's, resolved from identity by tenantStore — never a
// parameter. There is deliberately no org field on orgRunsQuery to forge: run
// history is the tenant's own record, and the only tenant this can answer for is
// the one asking.
//
// Example: {"limit": 20, "status": "error"}
func (o agentOps) orgRuns(ctx context.Context, in *orgRunsQuery) (*runList, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	// since=0 is "no lower bound" — the newest runs regardless of age, which is
	// what a feed means. A status filter reads more rows than it returns, so it
	// asks for a bounded multiple rather than scanning the whole history: the cap
	// keeps a tenant with a million clean runs from paying a full scan to find no
	// failures, and the page it returns is still exactly `limit` when they exist.
	scan := limit
	if strings.TrimSpace(in.Status) != "" {
		scan = limit * 20
	}
	runs, err := sto.RunsSince(ctx, org, runScopeOf(ctx, org), 0, scan)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "runs: %v", err)
	}
	want := strings.TrimSpace(in.Status)
	out := make([]agentRunView, 0, limit)
	for _, r := range runs {
		if want != "" && r.Status != want {
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, toRunView(r))
	}
	return &runList{Runs: out}, nil
}

// AgentMetrics serves the invocations-over-time histogram for the Agents
// dashboard, over the caller's own runs. Every point is a REAL count of recorded
// runs in that time bucket —
// one series line per agent that ran in the window. The Resource Usage rollup is
// all-null because this store meters no CPU/memory/storage/cost; the console
// renders those as "—" rather than a fabricated figure. No runs => empty series
// (an honest "not connected / no activity yet"), never a synthesized trend.
//
// Example: {"range": "7D"}
func (o agentOps) metrics(ctx context.Context, in *metricsQuery) (*metricsView, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	rng, buckets, step := metricsWindow(in.Range)
	now := time.Now()
	start := now.Add(-time.Duration(buckets) * step) // last bucket ends at now
	runs, err := sto.RunsSince(ctx, org, runScopeOf(ctx, org), start.Unix(), 10000)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "metrics: %v", err)
	}
	// Bucket real runs per agent. counts[agent][i] = invocations in bucket i.
	counts := map[string][]int{}
	var order []string
	for _, r := range runs {
		idx := max(int(time.Unix(r.CreatedAt, 0).Sub(start)/step), 0)
		if idx >= buckets {
			idx = buckets - 1
		}
		if _, seen := counts[r.AgentName]; !seen {
			counts[r.AgentName] = make([]int, buckets)
			order = append(order, r.AgentName)
		}
		counts[r.AgentName][idx]++
	}
	sort.Strings(order) // deterministic series order
	series := make([]seriesLine, 0, len(order))
	for _, name := range order {
		pts := make([]seriesPoint, buckets)
		for i := range buckets {
			pts[i] = seriesPoint{
				T: start.Add(time.Duration(i) * step).UTC().Format(time.RFC3339),
				V: counts[name][i],
			}
		}
		series = append(series, seriesLine{Key: name, Points: pts})
	}
	return &metricsView{Range: rng, Series: series, Resource: resourceUsage{}}, nil
}

// metricsWindow maps a console range token to (canonical token, bucket count,
// bucket width). Unknown/empty defaults to 30D. Each range yields >=4 buckets so
// the console's trendPct has real halves to compare.
func metricsWindow(raw string) (rng string, buckets int, step time.Duration) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "24H":
		return "24H", 24, time.Hour
	case "7D":
		return "7D", 7, 24 * time.Hour
	default:
		return "30D", 30, 24 * time.Hour
	}
}

// AgentActivity serves the recent-activity feed. Events are REAL: each of the
// caller's own recorded runs is an invoked (ok) or failed (error) event; each of
// the org's agents' create/update timestamps are created/updated events. Merged, newest first,
// capped. Nothing is invented — an org with no agents and no runs gets [].
func (o agentOps) activity(ctx context.Context, _ *cloud.Unit) (*activityFeed, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	const limit = 50
	runs, err := sto.RunsSince(ctx, org, runScopeOf(ctx, org), 0, 200)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "activity runs: %v", err)
	}
	rows, err := sto.List(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "activity agents: %v", err)
	}
	evs := make([]activityView, 0, len(runs)+2*len(rows))
	for _, r := range runs {
		kind, msg := "invoked", "Invoked "+aimodel.ZenModel(r.Model)
		if r.Status == "error" {
			kind, msg = "failed", trimMsg(r.Error)
		}
		evs = append(evs, activityView{ID: r.ID, Kind: kind, Agent: r.AgentName, Message: msg, At: text.Unix(r.CreatedAt)})
	}
	for _, a := range rows {
		evs = append(evs, activityView{ID: a.ID + ":created", Kind: "created", Agent: a.Name, Message: "Agent created", At: text.Unix(a.CreatedAt)})
		if a.UpdatedAt > a.CreatedAt {
			evs = append(evs, activityView{ID: a.ID + ":updated", Kind: "updated", Agent: a.Name, Message: "Configuration updated", At: text.Unix(a.UpdatedAt)})
		}
	}
	// Newest first. rfc3339 is UTC ("Z"), so lexical order == chronological.
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].At > evs[j].At })
	if len(evs) > limit {
		evs = evs[:limit]
	}
	return &activityFeed{Activity: evs}, nil
}

// trimMsg bounds an error string for the activity feed without hiding it.
func trimMsg(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "Run failed"
	}
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

// ---- helpers ----

// refParam is the URL path segment addressing an agent: its public id or its
// org-unique name. Store.Resolve accepts either — see the package doc.
func refParam(c *zip.Ctx) string { return strings.TrimSpace(c.Param("ref")) }

// tenant resolves the org — the tenant isolation KEY. It uses c.Org() EXACTLY
// as SanitizeIdentity minted it from the validated IAM owner claim (HIP-0026):
// never lowercased/stripped/truncated. Normalizing would collapse distinct
// owners into one bucket (Red HIGH-1). Reject only empty or pathologically
// long. No magic "admin" bucket — a SuperAdmin operating on per-org data
// carries an explicit org, so an empty org is a true 403.
func tenant(c *zip.Ctx) (string, bool) { return principal.Org(c) }

// validateLifecycle normalizes and validates the execution mode + schedule.
// Empty mode defaults to one-shot. A long-running agent MUST carry a schedule
// that parses as a 5-field cron (else the scheduler would silently never fire
// it); a one-shot agent's schedule is cleared (it is meaningless without the
// scheduler). Returns the normalized (mode, schedule) or a 400.
func validateLifecycle(mode, schedule string) (string, string, error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = ModeOneShot
	}
	schedule = strings.TrimSpace(schedule)
	switch mode {
	case ModeOneShot:
		return ModeOneShot, "", nil // schedule is meaningless one-shot; drop it.
	case ModeLongRunning:
		if schedule == "" {
			return "", "", zip.ErrBadRequest("a long-running agent requires a 'schedule' (5-field cron)")
		}
		if _, err := parseCron(schedule); err != nil {
			return "", "", zip.ErrBadRequest("invalid 'schedule': " + err.Error())
		}
		return ModeLongRunning, schedule, nil
	default:
		return "", "", zip.ErrBadRequest("executionMode must be 'one-shot' or 'long-running'")
	}
}

// longRunningCap resolves the per-org scheduled-agent limit from the operator
// env override, falling back to the default. A non-positive/invalid override is
// ignored so a typo can never remove the cap.
func longRunningCap() int {
	if v := env.Or(longRunningCapEnv, ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return maxLongRunningPerOrg
}

// validateModel rejects a client-supplied model that is NOT in this gateway's
// served catalog, turning a would-be run-time 502 (the gateway rejecting a model
// it never served) into a clean create/update-time 400 with the real reason. It
// is a best-effort UX guard, NOT a security boundary: it runs only when the AI
// client can enumerate the catalog (the real gateway client implements
// types.ModelLister) AND the catalog comes back non-empty; a disabled/RPC client
// or an unreachable/empty catalog skips the check (fail-open), so validation
// infrastructure never blocks a create. An empty model is the caller's cue to
// take the deployment default and is never routed here.
func validateModel(s *cloud.Service[state], ctx context.Context, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	lister, ok := s.State.ai.(infer.ModelLister)
	if !ok {
		return nil // this AI client cannot enumerate models — cannot validate
	}
	ids, err := lister.Models(ctx)
	if err != nil || len(ids) == 0 {
		return nil // catalog unreachable/empty — fail-open, never block on infra
	}
	if slices.Contains(ids, model) {
		return nil
	}
	return zip.ErrBadRequest(fmt.Sprintf("model %q is not in this gateway's catalog", model))
}

// validateRef bounds an opaque lifecycle reference (compute id / service-account
// id). Returns the trimmed value or a 400 when it exceeds maxRef.
func validateRef(field, v string) (string, error) {
	v = strings.TrimSpace(v)
	if len(v) > maxRef {
		return "", zip.ErrBadRequest(field + " too long")
	}
	return v, nil
}

// provenanceOf validates where an avatar image came from and under what licence,
// and returns the pair to STORE. Both describe the image, so with no image they
// are dropped rather than kept: a glyph or an initial has no source. The source
// is an https link, as an avatar link is; the licence is one short line.
func provenanceOf(avatar, source, licence string) (string, string, error) {
	if avatar == "" {
		return "", "", nil
	}
	source, licence = strings.TrimSpace(source), strings.TrimSpace(licence)
	if source != "" {
		u, err := url.Parse(source)
		if len(source) > maxAvatarSource || err != nil || u.Scheme != "https" || u.Host == "" {
			return "", "", zip.ErrBadRequest(fmt.Sprintf("avatar_source must be an https link of at most %d characters", maxAvatarSource))
		}
	}
	if len(licence) > maxAvatarLicence || strings.ContainsFunc(licence, unicode.IsControl) {
		return "", "", zip.ErrBadRequest(fmt.Sprintf("avatar_licence must be one line of at most %d characters", maxAvatarLicence))
	}
	return source, licence, nil
}

// billingActor is the "org/sub" identity recorded on a debit for the audit
// trail. It never selects which balance is gated — that is always the org — but
// attributes the spend to a principal. Falls back to the bare org when no
// validated user subject is present (e.g. a service-token caller).
// creatorOf is the subject an agent the caller creates is recorded under: the
// one the identity boundary attested, or nobody for a credential that names no
// stable subject.
func creatorOf(ctx context.Context) string {
	sub, ok := principal.SubjectFrom(ctx)
	if !ok {
		return ""
	}
	return strings.TrimSpace(sub)
}

// manages reports whether the caller may change or delete agent a. Reading an
// agent is the org's — its members run it — but changing what it does, or
// deleting it with every run of it, is its creator's, an admin's of a customer's
// org, or a SuperAdmin's. In a held org (hanzo) an admin of the org is one more
// stranger to what its members made, as to their sessions and machines
// (readerOf, targetOwns). An agent with no recorded creator is an admin's alone.
func manages(ctx context.Context, org string, a Agent) bool {
	who := cloud.Who(ctx)
	if who.Admin || who.OrgAdmin && !personal(org) {
		return true
	}
	me := creatorOf(ctx)
	return me != "" && a.CreatedBy == me
}

// runScopeOf is whose runs the caller reads in org: their own, keyed by the
// subject the identity boundary attested, the scheduled runs of agents they
// created, and for a SuperAdmin also the runs no person asked for. A run's input and output are its person's words, so an org
// admin reads their own like anyone, and a caller whose credential names no
// stable subject reads none. Every read a SuperAdmin makes is privileged, and the
// audit trail records it (audit_middleware.go).
func runScopeOf(ctx context.Context, org string) runScope {
	rs := runScope{ownerless: cloud.Who(ctx).Admin}
	if sub, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(sub) != "" {
		rs.actor, rs.creator = billingActor(org, sub), strings.TrimSpace(sub)
	}
	return rs
}

func billingActor(org, sub string) string {
	sub = strings.TrimSpace(sub)
	if org != "" && sub != "" {
		return org + "/" + sub
	}
	if sub != "" {
		return sub
	}
	return org
}

// BillingActor is the exported form of the actor identity a session is recorded
// under. The login-manager adapter (the only external caller) uses it to scope a
// session stop/count to the REVOKING user's own actor, so a revoke can never reach a
// co-tenant's sessions. It mirrors what sessions.go stamps on Session.Actor, so a
// stop's actor predicate matches exactly the sessions that user created.
func BillingActor(org, sub string) string { return billingActor(org, sub) }

func cleanList(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		x = strings.TrimSpace(x)
		if x == "" || len(x) > 128 || seen[x] {
			continue
		}
		seen[x] = true
		out = append(out, x)
		if len(out) >= 64 {
			break
		}
	}
	return out
}

// Shutdown stops the scheduler (draining in-flight runs, bounded by ctx) and
// closes the agents store. Idempotent — safe to call when nothing is mounted.
func Shutdown(ctx context.Context) error {
	if mounted == nil {
		return nil
	}
	running.attach(nil)
	routedMailbox.attach(nil)
	if mounted.State.sched != nil {
		mounted.State.sched.stop(ctx)
	}
	// Cancel and drain in-flight async POST /v1/agent/:ref/run goroutines before
	// closing the org stores so background writes cannot race store teardown.
	if mounted.State.bgCancel != nil {
		mounted.State.bgCancel()
	}
	bgWG := &mounted.State.bgWG
	drained := make(chan struct{})
	go func() {
		bgWG.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-ctx.Done():
	}
	// Before CloseAll: the pass reads every org's store, and a tick in flight
	// against a closed store is an error line for money nobody lost and a session
	// nobody left running.
	if mounted.State.stopSweep != nil {
		mounted.State.stopSweep()
	}
	// Close the live-stream bus so every open SSE/ZAP subscriber's loop returns
	// and its handler unblocks within the shutdown deadline.
	if mounted.State.bus != nil {
		mounted.State.bus.close()
	}
	var err error
	if mounted.State.stores != nil {
		err = mounted.State.stores.CloseAll()
	}
	mounted = nil
	if chatDBs != nil {
		err = errors.Join(err, chatDBs.Close())
		chatDBs = nil
	}
	return err
}

// written is the answer to a failed write of a caller's text: a 400 when the text is
// what one engine could not keep (a NUL, or bytes that are not UTF-8), and the 500 the
// write earned otherwise.
func written(what string, err error) error {
	if errors.Is(err, dialect.ErrText) {
		return zip.ErrBadRequest(err.Error())
	}
	return zip.Errorf(http.StatusInternalServerError, "%s: %v", what, err)
}
