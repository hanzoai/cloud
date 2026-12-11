package auto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// inboxCaller extends caller with optional multi-org memberships (X-User-Orgs).
type inboxCaller struct {
	caller
	orgs string // comma-separated X-User-Orgs membership set
}

func (c inboxCaller) do(t *testing.T, app *zip.App, method, path string, body any) httpResult {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	rq := httptest.NewRequest(method, path, rd)
	if body != nil {
		rq.Header.Set("Content-Type", "application/json")
	}
	rq.Header.Set("X-Org-Id", c.org)
	rq.Header.Set("X-User-Id", c.user)
	rq.Header.Set(zip.HeaderUserEmail, c.user+"@"+c.org+".test")
	if c.orgs != "" {
		rq.Header.Set("X-User-Orgs", c.orgs)
	}
	if c.admin {
		rq.Header.Set("X-User-IsOrgAdmin", "true")
	}
	if c.app {
		rq.Header.Set("X-User-IsApp", "true")
		rq.Header.Set("X-Test-Kind", "app")
	}
	if c.agent != "" {
		rq.Header.Set("X-Test-Agent", c.agent)
	}
	if c.key {
		rq.Header.Set("X-Test-Kind", "key")
	}
	if c.holder != "" {
		rq.Header.Set("X-Test-Holder", c.holder)
	}
	if c.idToken {
		rq.Header.Set("X-Test-IdToken", "1")
	}
	if c.super {
		rq.Header.Set("X-User-IsAdmin", "true")
		rq.Header.Set("X-User-Owner", c.owner)
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 0})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return httpResult{Code: resp.StatusCode, Body: b}
}

func mustDecode[T any](t *testing.T, res httpResult) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode %T (status %d, body %s): %v", out, res.Code, string(res.Body), err)
	}
	return out
}

// inboxApp mounts auto behind a minting boundary that also parks X-User-Orgs.
func inboxApp(t *testing.T, dataDir string) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(zip.Handler(func(c *zip.Ctx) error {
		kind, holder := principal.Person, c.Header("X-Test-Holder")
		if holder == "" {
			holder = c.Header("X-Org-Id") + "/" + c.User()
		}
		switch {
		case c.Header("X-Test-Kind") == "app":
			kind = principal.App
		case c.Header("X-Test-Kind") == "key":
			kind, holder = principal.Key, ""
		case c.Header("X-Test-IdToken") != "":
			holder = ""
		}
		principal.Mint(c, principal.Principal{
			Org: c.Header("X-Org-Id"), User: c.User(), Subject: c.User(),
			Kind: kind, Stable: true, Agent: c.Header("X-Test-Agent"), Holder: holder,
		})
		return c.Continue()
	}))
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	return app
}

var (
	inboxAgent    = inboxCaller{caller: caller{org: "acme", user: "u-acme", agent: "hanzo-dev"}}
	inboxAdmin    = inboxCaller{caller: caller{org: "acme", user: "admin-bob", admin: true}}
	inboxAdminTwo = inboxCaller{caller: caller{org: "acme", user: "admin-alice", admin: true}}
	inboxMember   = inboxCaller{caller: caller{org: "acme", user: "u-member"}}
	inboxOutsider = inboxCaller{caller: caller{org: "globex", user: "admin-eve", admin: true}}
)

func sandboxDecisionReq(taskID string) CreateInboxCardIn {
	return CreateInboxCardIn{
		Type:              CardTypeDecision,
		Title:             "Approve sandbox Factory build for candidate test improvements",
		Summary:           "Candidate improves unit test coverage from 71% to 94% under identical test flags. Requesting one sandbox Factory build only (no deploy).",
		Agent:             "hanzo-dev",
		Workspace:         "sandbox-repo",
		SessionID:         "sess_dev_001",
		TaskID:            taskID,
		WorkflowRunID:     "wfrun_001",
		RecommendedAction: "Approve scoped sandbox Factory build (factory.build.sandbox)",
		Why:               "Baseline and candidate suites both pass; building sandbox image verifies packaging without touching production.",
		Scope:             ScopeFactoryBuildSandbox,
		Evidence: []EvidenceItem{
			{
				Kind:    "test_report",
				Label:   "Baseline vs Candidate Go test report",
				URL:     "/v1/space/acme/artifacts/test-report-abc123.json",
				Ref:     "commit:abc1234",
				Digest:  "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				Command: "go test ./... -race -count=1",
				Summary: "Baseline 18/18 passed; candidate 27/27 passed (+9 regression tests).",
				Passed:  boolPtr(true),
			},
			{
				Kind:    "diff",
				Label:   "Candidate diffstat (+142 -12)",
				URL:     "/v1/git/acme/sandbox-repo/commit/abc1234",
				Ref:     "abc1234",
				Summary: "4 test files added, zero production config changes.",
			},
		},
		Continuation: &ContinuationPayload{
			Action:      ScopeFactoryBuildSandbox,
			Environment: "sandbox",
			Repo:        "https://git.hanzo.ai/acme/sandbox-repo.git",
			SHA:         "abc1234def5678901234567890abcdef12345678",
			Branch:      "feat/candidate-tests",
			Image:       "ghcr.io/acme/sandbox-repo:sandbox-abc1234",
			Dockerfile:  "Dockerfile",
			ResumeToken: "resume_tok_001",
		},
	}
}

// TestInboxFullSandboxToFactoryLoop proves the complete end-to-end Home + Inbox
// loop:
//  1. Baseline + candidate test evidence read card posted into Inbox.
//  2. Decision card created for task -> durably pauses task with continuation.
//  3. Store reload / process restart preserves paused task & pending decision.
//  4. Single authorized human approve -> resumes task once, dispatches exactly
//     one scoped sandbox Factory build, and posts receipt read card to Inbox.
//  5. Home Pulse summary reflects real live counts before and after approval.
func TestInboxFullSandboxToFactoryLoop(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		var capturedReq FactoryBuildRequest
		restore := SetFactoryBuildExecutor(func(_ context.Context, req FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			capturedReq = req
			return FactoryBuildReceipt{
				BuildJobID:     "bld_sandbox_001",
				Status:         "queued",
				RunnerPool:     "sandbox-pool",
				Image:          req.Image,
				Digest:         "sha256:9999999999999999999999999999999999999999999999999999999999999999",
				Repo:           req.Repo,
				SHA:            req.SHA,
				Scope:          req.Scope,
				ApprovalID:     req.ApprovalID,
				IdempotencyKey: req.IdempotencyKey,
				DispatchedAt:   time.Now().UTC().Format(time.RFC3339),
				LogsURL:        "/v1/build/bld_sandbox_001/logs",
			}, nil
		})
		t.Cleanup(restore)

		// Step 1: Agent posts baseline + candidate test evidence as a Read card.
		evRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", CreateInboxCardIn{
			Type:          CardTypeRead,
			Title:         "Sandbox test suite benchmark: baseline vs candidate",
			Summary:       "Ran identical test command on baseline (18/18) and candidate (27/27). Next experiment: scoped sandbox Factory build.",
			Agent:         "hanzo-dev",
			Workspace:     "sandbox-repo",
			SessionID:     "sess_dev_001",
			TaskID:        "task_sandbox_1",
			WorkflowRunID: "wfrun_001",
			Evidence: []EvidenceItem{
				{Kind: "test_report", Label: "Baseline run", Command: "go test ./... -count=1", Passed: boolPtr(true), Summary: "18/18 passed"},
				{Kind: "test_report", Label: "Candidate run", Command: "go test ./... -count=1", Passed: boolPtr(true), Summary: "27/27 passed"},
			},
		})
		if evRes.Code != http.StatusCreated {
			t.Fatalf("create evidence read card = %d (%s)", evRes.Code, evRes.Body)
		}
		evCard := mustDecode[InboxCard](t, evRes)
		if evCard.Type != CardTypeRead || evCard.Status != CardStatusNeedsYou {
			t.Fatalf("unexpected evidence card: %+v", evCard)
		}

		// Step 2: Agent emits Decision card requesting ONE scoped sandbox Factory build.
		decRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_sandbox_1"))
		if decRes.Code != http.StatusCreated {
			t.Fatalf("create decision card = %d (%s)", decRes.Code, decRes.Body)
		}
		decCard := mustDecode[InboxCard](t, decRes)
		if decCard.ApprovalID == "" || decCard.ParamsDigest == "" || decCard.Status != CardStatusNeedsYou {
			t.Fatalf("decision card missing approval binding: %+v", decCard)
		}
		if decCard.Scope != ScopeFactoryBuildSandbox {
			t.Fatalf("want scope %q, got %q", ScopeFactoryBuildSandbox, decCard.Scope)
		}

		// Verify Home Pulse summary before reload.
		homeRes := inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/home", nil)
		if homeRes.Code != http.StatusOK {
			t.Fatalf("home before reload = %d (%s)", homeRes.Code, homeRes.Body)
		}
		home := mustDecode[HomeSummary](t, homeRes)
		if home.Counts.NeedsYou != 1 || home.Counts.Working != 1 || home.Counts.Completed != 0 {
			t.Fatalf("unexpected Home counts before approval: %+v", home.Counts)
		}
		if len(home.Inbox) != 2 || home.Inbox[0].Type != CardTypeDecision {
			t.Fatalf("expected prioritized Inbox with decision card first, got %+v", home.Inbox)
		}
		if home.Briefing.PendingDecisions != 1 || home.Briefing.UnreadReads != 1 {
			t.Fatalf("unexpected Briefing summary: %+v", home.Briefing)
		}

		// Step 3: Simulate FULL store reload / process restart while task is paused!
		if err := Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		app = inboxApp(t, dir)

		// Verify paused continuation survived restart intact.
		contRes := inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/tasks/task_sandbox_1", nil)
		if contRes.Code != http.StatusOK {
			t.Fatalf("get task continuation after reload = %d (%s)", contRes.Code, contRes.Body)
		}
		cont := mustDecode[TaskContinuationView](t, contRes)
		if cont.Status != TaskStatusPaused || cont.Continuation.ResumeToken != "resume_tok_001" || cont.Continuation.SHA != "abc1234def5678901234567890abcdef12345678" {
			t.Fatalf("continuation did not survive reload cleanly: %+v", cont)
		}
		if buildCalls.Load() != 0 {
			t.Fatalf("expected 0 builds before approval, got %d", buildCalls.Load())
		}

		// Step 4: Authorized human org admin approves the decision card.
		apprRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope:        ScopeFactoryBuildSandbox,
			ParamsDigest: decCard.ParamsDigest,
			Note:         "Reviewed baseline vs candidate test report; approved sandbox build.",
		})
		if apprRes.Code != http.StatusOK {
			t.Fatalf("approve decision = %d (%s)", apprRes.Code, apprRes.Body)
		}
		outcome := mustDecode[DecisionOutcome](t, apprRes)
		if outcome.Decision != approvalApproved || outcome.TaskStatus != TaskStatusCompleted || outcome.Idempotent || !outcome.Resumed {
			t.Fatalf("unexpected approve outcome: %+v", outcome)
		}
		if buildCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 Factory build dispatch, got %d", buildCalls.Load())
		}
		if capturedReq.Org != "acme" || capturedReq.Scope != ScopeFactoryBuildSandbox || capturedReq.TaskID != "task_sandbox_1" || capturedReq.ApprovalID != decCard.ApprovalID {
			t.Fatalf("captured Factory build request mismatch: %+v", capturedReq)
		}
		if outcome.BuildReceipt == nil || outcome.BuildReceipt.BuildJobID != "bld_sandbox_001" {
			t.Fatalf("missing build receipt in outcome: %+v", outcome)
		}
		if outcome.ReceiptCard == nil || outcome.ReceiptCard.Type != CardTypeRead || outcome.ReceiptCard.BuildReceipt == nil {
			t.Fatalf("missing receipt read card in outcome: %+v", outcome)
		}

		// Step 5: Verify receipt read card is persisted in Inbox and Home counts updated!
		inboxRes := inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox?taskId=task_sandbox_1", nil)
		if inboxRes.Code != http.StatusOK {
			t.Fatalf("list inbox after approve = %d (%s)", inboxRes.Code, inboxRes.Body)
		}
		list := mustDecode[InboxList](t, inboxRes)
		if len(list.Data) != 3 {
			t.Fatalf("expected 3 cards (evidence read, answered decision, receipt read), got %d", len(list.Data))
		}
		homeAfter := mustDecode[HomeSummary](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/home", nil))
		if homeAfter.Counts.NeedsYou != 0 || homeAfter.Counts.Working != 0 || homeAfter.Counts.Completed != 1 {
			t.Fatalf("unexpected Home counts after completion: %+v", homeAfter.Counts)
		}
	})
}

// TestInboxDuplicateAndConcurrentApproveAtMostOnce proves that concurrent
// double-clicks AND sequential duplicate approves (including across store
// reload) execute the Factory build AT MOST ONCE and return identical receipts.
func TestInboxDuplicateAndConcurrentApproveAtMostOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, req FactoryBuildRequest) (FactoryBuildReceipt, error) {
			n := buildCalls.Add(1)
			time.Sleep(40 * time.Millisecond) // widen race window for concurrent callers
			return FactoryBuildReceipt{
				BuildJobID:     fmt.Sprintf("bld_once_%d", n),
				Status:         "queued",
				RunnerPool:     "sandbox-pool",
				Image:          req.Image,
				Repo:           req.Repo,
				SHA:            req.SHA,
				Scope:          req.Scope,
				ApprovalID:     req.ApprovalID,
				IdempotencyKey: req.IdempotencyKey,
				DispatchedAt:   time.Now().UTC().Format(time.RFC3339),
			}, nil
		})
		t.Cleanup(restore)

		decRes := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_race_1"))
		if decRes.Code != http.StatusCreated {
			t.Fatalf("create decision = %d (%s)", decRes.Code, decRes.Body)
		}
		decCard := mustDecode[InboxCard](t, decRes)

		const concurrency = 16
		start := make(chan struct{})
		results := make([]httpResult, concurrency)
		var wg sync.WaitGroup
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx] = inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
					Scope:        ScopeFactoryBuildSandbox,
					ParamsDigest: decCard.ParamsDigest,
				})
			}(i)
		}
		close(start)
		wg.Wait()

		var freshCount int
		for i, res := range results {
			if res.Code != http.StatusOK {
				t.Fatalf("concurrent approve[%d] = %d (%s)", i, res.Code, res.Body)
			}
			out := mustDecode[DecisionOutcome](t, res)
			if out.ApprovalID != decCard.ApprovalID {
				t.Fatalf("concurrent approve[%d] approvalId=%q want %q", i, out.ApprovalID, decCard.ApprovalID)
			}
			if out.BuildReceipt == nil || out.BuildReceipt.BuildJobID != "bld_once_1" {
				t.Fatalf("concurrent approve[%d] got receipt %+v, want bld_once_1", i, out.BuildReceipt)
			}
			if !out.Idempotent {
				freshCount++
			}
		}
		if freshCount != 1 {
			t.Fatalf("expected exactly 1 non-idempotent winner across %d concurrent clicks, got %d", concurrency, freshCount)
		}
		if buildCalls.Load() != 1 {
			t.Fatalf("Factory build executed %d times, MUST be exactly 1", buildCalls.Load())
		}

		// Sequential duplicate approve.
		dupRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: ScopeFactoryBuildSandbox,
		})
		if dupRes.Code != http.StatusOK {
			t.Fatalf("duplicate approve = %d (%s)", dupRes.Code, dupRes.Body)
		}
		dupOut := mustDecode[DecisionOutcome](t, dupRes)
		if !dupOut.Idempotent || dupOut.BuildReceipt == nil || dupOut.BuildReceipt.BuildJobID != "bld_once_1" {
			t.Fatalf("duplicate approve did not replay receipt idempotently: %+v", dupOut)
		}

		// Reload store (process restart) and send another duplicate approve.
		if err := Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		app = inboxApp(t, dir)
		postRestart := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: ScopeFactoryBuildSandbox,
		})
		if postRestart.Code != http.StatusOK {
			t.Fatalf("post-restart duplicate approve = %d (%s)", postRestart.Code, postRestart.Body)
		}
		postOut := mustDecode[DecisionOutcome](t, postRestart)
		if !postOut.Idempotent || postOut.BuildReceipt == nil || postOut.BuildReceipt.BuildJobID != "bld_once_1" {
			t.Fatalf("post-restart duplicate approve mismatch: %+v", postOut)
		}
		if buildCalls.Load() != 1 {
			t.Fatalf("Factory build executed %d times after reload replay, MUST be 1", buildCalls.Load())
		}
	})
}

// TestInboxDenyHoldsTaskZeroBuilds proves denial marks the decision denied,
// leaves the task held with zero Factory builds, blocks subsequent approves,
// and requires a new decision for any new request.
func TestInboxDenyHoldsTaskZeroBuilds(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, _ FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			return FactoryBuildReceipt{BuildJobID: "must_never_run"}, nil
		})
		t.Cleanup(restore)

		decCard := mustDecode[InboxCard](t, inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_deny_1")))

		// Deny decision.
		denyRes := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/deny", DecideInboxCardIn{
			Note: "Need broader fuzz coverage before sandbox build.",
		})
		if denyRes.Code != http.StatusOK {
			t.Fatalf("deny = %d (%s)", denyRes.Code, denyRes.Body)
		}
		denyOut := mustDecode[DecisionOutcome](t, denyRes)
		if denyOut.Decision != approvalDenied || denyOut.TaskStatus != TaskStatusHeld || denyOut.Card.Status != CardStatusHeld || denyOut.Resumed {
			t.Fatalf("unexpected deny outcome: %+v", denyOut)
		}
		if buildCalls.Load() != 0 {
			t.Fatalf("deny must dispatch 0 builds, got %d", buildCalls.Load())
		}

		// Duplicate deny is idempotent.
		dupDeny := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/deny", DecideInboxCardIn{})
		if dupDeny.Code != http.StatusOK || !mustDecode[DecisionOutcome](t, dupDeny).Idempotent {
			t.Fatalf("duplicate deny must be idempotent 200, got %d (%s)", dupDeny.Code, dupDeny.Body)
		}

		// Approving an already-denied card is refused 409 and dispatches 0 builds.
		lateApprove := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: ScopeFactoryBuildSandbox,
		})
		if lateApprove.Code != http.StatusConflict {
			t.Fatalf("approve after deny must be 409, got %d (%s)", lateApprove.Code, lateApprove.Body)
		}

		// Continuation stays held.
		cont := mustDecode[TaskContinuationView](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/tasks/task_deny_1", nil))
		if cont.Status != TaskStatusHeld {
			t.Fatalf("expected task continuation held, got %q", cont.Status)
		}
		home := mustDecode[HomeSummary](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/home", nil))
		if home.Counts.NeedsYou != 0 || home.Briefing.HeldTasks != 1 {
			t.Fatalf("unexpected Home counts after deny: counts=%+v briefing=%+v", home.Counts, home.Briefing)
		}
		if buildCalls.Load() != 0 {
			t.Fatalf("total builds after deny path must be 0, got %d", buildCalls.Load())
		}
	})
}

// TestInboxScopeEnforcementRejectsOutOfScopeAndProdDeploy proves wildcards,
// production deploy scopes, smuggled deploy payloads, scope mismatches on
// approve, and tampered approval payloads are all rejected fail-closed with
// zero builds dispatched.
func TestInboxScopeEnforcementRejectsOutOfScopeAndProdDeploy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, _ FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			return FactoryBuildReceipt{BuildJobID: "must_never_run"}, nil
		})
		t.Cleanup(restore)

		// 1. Wildcard scopes rejected 400.
		for _, badScope := range []string{"*", "factory.*", "factory.build.*"} {
			req := sandboxDecisionReq("task_bad_wildcard")
			req.Scope = badScope
			res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", req)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("wildcard scope %q must be 400, got %d (%s)", badScope, res.Code, res.Body)
			}
		}

		// 2. Production deploy scopes rejected 403.
		for _, prodScope := range []string{"factory.deploy.prod", "deploy.prod", "platform.deploy.production", "factory.release.prod"} {
			req := sandboxDecisionReq("task_bad_prod")
			req.Scope = prodScope
			req.Continuation.Action = prodScope
			res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", req)
			if res.Code != http.StatusForbidden {
				t.Fatalf("prod/deploy scope %q must be 403, got %d (%s)", prodScope, res.Code, res.Body)
			}
		}

		// 3. Smuggled deploy flag or prod environment inside continuation rejected 403.
		smuggledDeploy := sandboxDecisionReq("task_smuggled_deploy")
		smuggledDeploy.Continuation.Deploy = true
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", smuggledDeploy); res.Code != http.StatusForbidden {
			t.Fatalf("smuggled deploy=true must be 403, got %d (%s)", res.Code, res.Body)
		}
		smuggledProdEnv := sandboxDecisionReq("task_smuggled_env")
		smuggledProdEnv.Continuation.Environment = "prod"
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", smuggledProdEnv); res.Code != http.StatusForbidden {
			t.Fatalf("smuggled environment=prod must be 403, got %d (%s)", res.Code, res.Body)
		}

		// 4. Attempting to approve a sandbox-build decision with an out-of-scope action (prod deploy) is rejected 403.
		decCard := mustDecode[InboxCard](t, inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_scope_guard")))
		outOfScope := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: "factory.deploy.prod",
		})
		if outOfScope.Code != http.StatusForbidden {
			t.Fatalf("approve with mismatched prod deploy scope must be 403, got %d (%s)", outOfScope.Code, outOfScope.Body)
		}
		// Decision must remain untouched (needs_you / pending).
		stillOpen := mustDecode[InboxCard](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/"+decCard.ID, nil))
		if stillOpen.Status != CardStatusNeedsYou {
			t.Fatalf("card must remain needs_you after out-of-scope refusal, got %q", stillOpen.Status)
		}

		// 5. Wrong paramsDigest rejected 409.
		badDigest := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope:        ScopeFactoryBuildSandbox,
			ParamsDigest: "0000000000000000000000000000000000000000000000000000000000000000",
		})
		if badDigest.Code != http.StatusConflict {
			t.Fatalf("wrong paramsDigest must be 409, got %d (%s)", badDigest.Code, badDigest.Body)
		}

		if buildCalls.Load() != 0 {
			t.Fatalf("expected 0 Factory builds across all scope rejections, got %d", buildCalls.Load())
		}
	})
}

// TestInboxAuthzExpiryAndMultiOrgIsolation proves:
//   - agents, apps, API keys, non-admin members, and self-approving humans cannot approve,
//   - cross-tenant callers get 404 on another org's card,
//   - multi-org Home/Inbox reads aggregate only authorized orgs and refuse unauthorized ?org=,
//   - expired approvals answer 410 Gone and never execute builds,
//   - read acknowledgement never approves a decision card.
func TestInboxAuthzExpiryAndMultiOrgIsolation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		var buildCalls atomic.Int32
		restore := SetFactoryBuildExecutor(func(_ context.Context, req FactoryBuildRequest) (FactoryBuildReceipt, error) {
			buildCalls.Add(1)
			return FactoryBuildReceipt{BuildJobID: "bld_authz", Status: "queued", Scope: req.Scope}, nil
		})
		t.Cleanup(restore)

		// Human admin creates a decision card directly (human-originated request).
		humanReq := sandboxDecisionReq("task_self_approve")
		humanReq.Agent = ""
		humanCard := mustDecode[InboxCard](t, inboxAdminTwo.do(t, app, http.MethodPost, "/v1/auto/inbox", humanReq))

		// Self-approval refused 403.
		if res := inboxAdminTwo.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("human self-approval must be 403, got %d (%s)", res.Code, res.Body)
		}
		// Agent trying to approve refused 403.
		if res := inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("agent approving must be 403, got %d (%s)", res.Code, res.Body)
		}
		// App trying to approve refused 403.
		appCaller := inboxCaller{caller: caller{org: "acme", user: "app:acme/bot", app: true}}
		if res := appCaller.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("app approving must be 403, got %d (%s)", res.Code, res.Body)
		}
		// API key trying to approve refused 403.
		keyCaller := inboxCaller{caller: caller{org: "acme", user: "admin-bob", admin: true, key: true}}
		if res := keyCaller.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("api key approving must be 403, got %d (%s)", res.Code, res.Body)
		}
		// Ordinary non-admin org member refused 403.
		if res := inboxMember.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusForbidden {
			t.Fatalf("non-admin member approving must be 403, got %d (%s)", res.Code, res.Body)
		}
		// Cross-tenant admin gets 404 (never leaks existence).
		if res := inboxOutsider.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant approve must be 404, got %d (%s)", res.Code, res.Body)
		}
		// Read endpoint NEVER approves a decision card.
		if res := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+humanCard.ID+"/read", AckInboxCardIn{}); res.Code != http.StatusConflict {
			t.Fatalf("read ack on decision card must be 409, got %d (%s)", res.Code, res.Body)
		}

		// Expiry test: force expires_at in the past and confirm 410 Gone + zero builds.
		expCard := mustDecode[InboxCard](t, inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_expired")))
		if _, err := mounted.State.store.db.ExecContext(context.Background(),
			`UPDATE automations_approvals SET expires_at=$1 WHERE org='acme' AND id=$2`,
			time.Now().Add(-time.Minute).UnixMilli(), expCard.ApprovalID,
		); err != nil {
			t.Fatalf("backdate expiry: %v", err)
		}
		if res := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+expCard.ID+"/approve", DecideInboxCardIn{Scope: ScopeFactoryBuildSandbox}); res.Code != http.StatusGone {
			t.Fatalf("expired decision approve must be 410, got %d (%s)", res.Code, res.Body)
		}
		if buildCalls.Load() != 0 {
			t.Fatalf("expected 0 builds after authz & expiry tests, got %d", buildCalls.Load())
		}

		// Multi-org Home summary isolation: create a card in beta and a card in globex.
		betaAgent := inboxCaller{caller: caller{org: "beta", user: "u-beta", agent: "hanzo-dev"}}
		globexAgent := inboxCaller{caller: caller{org: "globex", user: "u-globex", agent: "hanzo-dev"}}
		_ = betaAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", CreateInboxCardIn{
			Type: CardTypeTodo, Title: "Beta todo item", Agent: "hanzo-dev",
		})
		_ = globexAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", CreateInboxCardIn{
			Type: CardTypeTodo, Title: "Globex secret todo", Agent: "hanzo-dev",
		})

		multiOrgUser := inboxCaller{
			caller: caller{org: "acme", user: "admin-bob", admin: true},
			orgs:   "acme,beta",
		}
		home := mustDecode[HomeSummary](t, multiOrgUser.do(t, app, http.MethodGet, "/v1/auto/home", nil))
		for _, c := range home.Inbox {
			if c.Org == "globex" {
				t.Fatalf("multi-org Home leaked unauthorized org globex card: %+v", c)
			}
		}
		// Must include beta's todo alongside acme's cards.
		sawBeta := false
		for _, c := range home.Inbox {
			if c.Org == "beta" && c.Title == "Beta todo item" {
				sawBeta = true
			}
		}
		if !sawBeta {
			t.Fatalf("multi-org Home missing authorized beta org card: %+v", home.Inbox)
		}
		// Explicit unauthorized ?org=globex refused 403.
		if res := multiOrgUser.do(t, app, http.MethodGet, "/v1/auto/home?org=globex", nil); res.Code != http.StatusForbidden {
			t.Fatalf("unauthorized ?org=globex must be 403, got %d (%s)", res.Code, res.Body)
		}
	})
}

// TestInboxFactoryBuildFailureHonestOutcome proves a Factory build error is
// reported honestly (502, continuation status failed, failure read card in
// Inbox) rather than faking success.
func TestInboxFactoryBuildFailureHonestOutcome(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		app := inboxApp(t, dir)
		defer func() { _ = Shutdown(context.Background()) }()

		restore := SetFactoryBuildExecutor(func(_ context.Context, _ FactoryBuildRequest) (FactoryBuildReceipt, error) {
			return FactoryBuildReceipt{}, errors.New("runner pool saturated")
		})
		t.Cleanup(restore)

		decCard := mustDecode[InboxCard](t, inboxAgent.do(t, app, http.MethodPost, "/v1/auto/inbox", sandboxDecisionReq("task_fail_1")))
		res := inboxAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+decCard.ID+"/approve", DecideInboxCardIn{
			Scope: ScopeFactoryBuildSandbox,
		})
		if res.Code != http.StatusBadGateway {
			t.Fatalf("expected 502 on Factory build failure, got %d (%s)", res.Code, res.Body)
		}
		cont := mustDecode[TaskContinuationView](t, inboxAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox/tasks/task_fail_1", nil))
		if cont.Status != TaskStatusFailed || cont.Error == "" {
			t.Fatalf("expected failed continuation with honest error, got %+v", cont)
		}
	})
}
