package flow

// identity.go — who a scheduled run speaks as, and on what.
//
// A scheduled run has no request, so it has nobody's token. It speaks as the
// person who armed the schedule: the server stamps them on the flow when a
// signed-in person changes what runs or when, and every run asks IAM again
// whether they may still act. The token it holds is IAM's delegation for that
// person, in the flow's org, naming only the routes the stored steps name, ended
// when the run ends. A step never sees it.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/account"
	"hanzo.ai/authz"
	iampeer "hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// Package vars for tests to stand in for IAM. Production never reassigns them.
var (
	iamMachine = iam.Machine
	delegate   = cloud.Delegate
	revoke   = cloud.Revoke
	voided   = iam.Voided
	member   = func(ctx context.Context, org, subject string) (bool, error) {
		got, err := iampeer.IAMRoles(zip.WithCaller(cloud.For(ctx, org), zip.Caller{Org: org, User: subject}))
		if err != nil {
			return false, err
		}
		return got != nil && got.Member, nil
	}
)

// scheduledRunFee is whether a scheduled run pays the run fee a run by hand does.
// Off: a scheduled run has none, and its model calls and paid steps are charged
// by the routes they call, as by hand.
var scheduledRunFee = false

// maxRoutes is how many distinct routes a scheduled flow's steps may name, IAM's
// bound on one delegation.
const maxRoutes = 32

// Why a schedule is stopped. Each is written on the flow and on the run.
const (
	noOwner     = "this schedule has no owner: enable the flow again while signed in"
	ownerGone   = "the person who scheduled it has no account any more: enable the flow again"
	ownerVoided = "the person who scheduled it has signed out everywhere or been blocked since: enable the flow again"
	ownerBarred = "the person who scheduled it may not act in this organization (a platform account is never delegated): a member must enable it again"
)

// Why one run did not happen, the schedule standing.
const (
	uncheckedOwner = "could not check who this schedule runs as; no step ran"
	noDelegation   = "this deployment cannot act for a person; no step ran"
	interrupted    = "the run was interrupted: the server running it stopped. Steps already done are not repeated"
)

// overran is what the record of a run says when its steps were still going at
// its limit.
func overran(limit time.Duration) string {
	return fmt.Sprintf("the run reached its limit of %d s and was stopped. Steps already done are not repeated", int(limit.Seconds()))
}

// stampRunAs records on w the person its schedule runs as: the one signed in and
// making this change. A change by anyone else — a key, a machine, a support
// session — leaves nobody, so nothing ever runs under a name whose holder did not
// make it. It is read from the identity boundary and from nowhere in the request.
func stampRunAs(ctx context.Context, org string, w *flowWorkflow) {
	w.RunAs, w.runProject, w.runAsAt, w.Blocked = "", "", 0, ""
	c, ok := cloud.Request(ctx)
	if !ok {
		return
	}
	p, ok := principal.Signed(c)
	if !ok || p.Org != org || cloud.Operator(c).Sub != "" {
		return
	}
	w.RunAs, w.runProject, w.runAsAt = p.Subject, principal.Project(c), time.Now().Unix()
}

// grant is what a scheduled run holds: the person, and the token for the routes
// its steps name. token is empty where no step names one.
type grant struct {
	user, project, token string
	routes               []cloud.Route
}

type grantKey struct{}

func withGrant(ctx context.Context, g *grant) context.Context {
	return context.WithValue(ctx, grantKey{}, g)
}

func grantFrom(ctx context.Context) *grant {
	g, _ := ctx.Value(grantKey{}).(*grant)
	return g
}

// refusal is why a run did not happen. stop says no later tick can differ until
// somebody changes the flow or enables it again.
type refusal struct {
	why  string
	stop bool
}

// admit decides whether w's scheduled run may start, and on what. It runs before
// the first step, every time. The release it returns ends the token.
func (o ops) admit(ctx context.Context, org string, w flowWorkflow, compiled *compiledDAG, run string) (*grant, func(), *refusal) {
	routes, err := stepRoutes(compiled)
	if err != nil {
		return nil, nil, &refusal{why: err.Error(), stop: true}
	}
	g, release := &grant{routes: routes}, func() {}
	if w.RunAs == "" {
		if len(routes) > 0 {
			return nil, nil, &refusal{why: noOwner, stop: true}
		}
		return g, release, nil
	}
	g.user, g.project = w.RunAs, w.runProject

	unsure := func(why string, err error) (*grant, func(), *refusal) {
		slog.Warn("flow: a scheduled run was not started", "org", org, "flow", w.ID, "run", run, "why", why, "err", err)
		return nil, nil, &refusal{why: why}
	}
	held, err := voided(ctx, w.RunAs)
	switch {
	case err != nil || held == nil:
		return unsure(uncheckedOwner, err)
	case !held.Found:
		return nil, nil, &refusal{why: ownerGone, stop: true}
	case held.Before >= w.runAsAt:
		return nil, nil, &refusal{why: ownerVoided, stop: true}
	}
	if len(routes) == 0 && !scheduledRunFee {
		ok, err := member(ctx, org, w.RunAs)
		if err != nil {
			return unsure(uncheckedOwner, err)
		}
		if !ok {
			return nil, nil, &refusal{why: ownerBarred, stop: true}
		}
		return g, release, nil
	}
	actor := iamMachine()
	if actor == nil {
		return unsure(noDelegation, nil)
	}
	got, err := delegate(ctx, actor, cloud.Delegation{
		Subject: w.RunAs, Org: org, Until: time.Now().Add(timeoutRun + 30*time.Second), Run: run, Routes: routes,
	})
	var refused *cloud.Refused
	switch {
	case errors.As(err, &refused) && refused.Denied():
		return nil, nil, &refusal{why: ownerBarred, stop: true}
	case err != nil:
		return unsure(uncheckedOwner, err)
	}
	g.token = got.Token
	return g, func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := revoke(ctx, got.Token); err != nil {
			slog.Warn("flow: a scheduled run's token was not revoked; it ends at its deadline", "org", org, "run", run, "err", err)
		}
	}, nil
}

// payer is the account a scheduled run is charged to: the one its token names, by
// the rule a request's is (account.Payer). The token came from IAM to this
// process, so its claims are read without verifying them again.
func (g *grant) payer(org string) account.Account {
	var c authz.Claims
	if _, _, err := jwt.NewParser().ParseUnverified(g.token, &c); err != nil {
		return account.Account{}
	}
	name := c.PreferredUsername
	if name == "" {
		name = c.Name
	}
	return account.Payer(account.Credential{Owner: org, Name: name, Account: c.BillingAccount})
}

// stepRoutes is the routes the stored graph's steps call on this deployment, read
// before any of them runs, so no step's output can add one. A route must be
// written out and one a schedule may call.
func stepRoutes(compiled *compiledDAG) ([]cloud.Route, error) {
	var out []cloud.Route
	for _, id := range compiled.order {
		node := compiled.nodes[id]
		kind, cfg := node.resolvedKind(), node.Data
		r, err := stepRoute(kind, cfg)
		if err != nil {
			return nil, fmt.Errorf("step %s: %w", id, err)
		}
		if r == nil {
			continue
		}
		if !cloud.Schedulable(*r) {
			return nil, fmt.Errorf("step %s: a schedule may not call %s", id, r)
		}
		if !slices.Contains(out, *r) {
			out = append(out, *r)
		}
	}
	if len(out) > maxRoutes {
		return nil, fmt.Errorf("a schedule may call at most %d different routes", maxRoutes)
	}
	return out, nil
}

// routing are the settings that decide which route a step calls.
var routing = []string{"endpoint", "path", "method", "service", "action", "channel", "operation", "collection", "mediaType", "mode", "kind", "type", "nodeType"}

// stepRoute is the one route a step of kind with cfg calls, nil for a step that
// calls none. It follows runStep.
func stepRoute(kind string, cfg map[string]any) (*cloud.Route, error) {
	at := func(method, path string) *cloud.Route {
		path, _, _ = strings.Cut(path, "?")
		return &cloud.Route{Method: method, Path: strings.TrimRight(path, "/")}
	}
	written := func() error {
		for _, k := range routing {
			if strings.Contains(strVal(cfg, k), "{{") {
				return fmt.Errorf("a scheduled step's %s must be written out, not templated", k)
			}
		}
		return nil
	}
	verb := func() string { return strings.ToUpper(strVal(cfg, "method")) }
	action := func(path string) (*cloud.Route, error) {
		safe, err := validatePlatformPath(path)
		if err != nil {
			return nil, err
		}
		method := verb()
		if method == "" {
			method = "POST"
		}
		return at(method, safe), nil
	}

	switch stepClass(kind) {
	case classAgent:
		return at("POST", "/v1/chat/completions"), nil
	case classDecision:
		if strVal(cfg, "endpoint") == "/v1/decisions" || cfg["choices"] != nil || cfg["rubric"] != nil || cfg["decision"] != nil {
			if err := written(); err != nil {
				return nil, err
			}
			return action("/v1/decisions")
		}
		return at("POST", "/v1/chat/completions"), nil
	case classTool:
		return nil, errors.New("mcp and tool steps do not run on a schedule")
	case classHTTP:
		// A step with an address of its own, written out, calls nothing of ours.
		if url := strVal(cfg, "url"); url != "" && !strings.Contains(url, "{{") {
			return nil, nil
		}
		if err := written(); err != nil {
			return nil, err
		}
		endpoint, platform, err := platformEndpoint(kind, cfg)
		if err != nil || !platform {
			return nil, err
		}
		return action(endpoint)
	case classMedia:
		if err := written(); err != nil {
			return nil, err
		}
		if isComfy(kind, cfg) {
			return nil, errors.New("studio graph steps do not run on a schedule")
		}
		endpoint, err := mediaEndpoint(kind, cfg)
		if err != nil {
			return nil, err
		}
		return at("POST", endpoint), nil
	}
	return nil, nil
}
