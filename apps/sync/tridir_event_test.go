package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
)

func seedGitLabIssue(m *mockGitLabServer, title, desc, author string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextIssue++
	iid := m.nextIssue
	m.issues[iid] = &glIssue{
		IID: iid, Title: title, Description: desc, State: "opened",
		Author:    glAuthor{Username: author},
		WebURL:    fmt.Sprintf("https://gitlab.com/acme/widgets/-/issues/%d", iid),
		UpdatedAt: time.Now().UTC(),
	}
	return iid
}

func seedGitLabMR(m *mockGitLabServer, title, desc, srcBranch, tgtBranch, sha, author string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextMR++
	iid := m.nextMR
	m.mrs[iid] = &glMR{
		IID: iid, Title: title, Description: desc, State: "opened",
		SourceBranch: srcBranch, TargetBranch: tgtBranch, SHA: sha,
		Author:    glAuthor{Username: author},
		WebURL:    fmt.Sprintf("https://gitlab.com/acme/widgets/-/merge_requests/%d", iid),
		UpdatedAt: time.Now().UTC(),
	}
	return iid
}

// TestTridirectionalEventDrivenIdempotencyAndZeroEcho proves that:
//  1. A single webhook from ANY of the 3 forges (GitLab, GitHub, Factory)
//     propagates issues, PRs/MRs, comments, and CI statuses across the other
//     two forges immediately with ZERO polling.
//  2. Replaying the exact same webhooks 3x AND simulating echo webhooks from
//     destination forges performs ZERO additional writes and produces ZERO
//     duplicates or echo storms.
//  3. Manual POST /v1/sync/:id/run called twice in a row is a clean zero-write
//     idempotent no-op on the second run.
func TestTridirectionalEventDrivenIdempotencyAndZeroEcho(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountSync(t)
		st := testStore(t)

		gh := newMockGitHub(t, "gh-tok")
		fg := newMockForge(t, "forge-tok")
		gl := newMockGitLab(t, "gl-tok")
		setCollabClientFactory(func(_ context.Context, _ string, ep Endpoint, _ Event) (collabClient, collabRepo, error) {
			repo, _, err := parseCollabRepo(ep.Provider, ep.Locator)
			if err != nil {
				return nil, collabRepo{}, err
			}
			switch canonicalCollabProvider(ep.Provider) {
			case provGitHub:
				return newGitHubCollabClient(gh.URL(), "gh-tok", gh.srv.Client()), repo, nil
			case provForge:
				return newForgeCollabClient(fg.URL(), "Bearer forge-tok", fg.srv.Client()), repo, nil
			case provGitLab:
				return newGitLabCollabClient(gl.URL(), "gl-tok", gl.srv.Client()), repo, nil
			default:
				return nil, collabRepo{}, fmt.Errorf("unexpected provider %s", ep.Provider)
			}
		})
		t.Cleanup(func() { setCollabClientFactory(nil) })

		ghLink := seed(t, st, Sync{
			ID: "sync_gh_fg", Kind: kindCollab, Direction: dirBoth, Trigger: trigWebhook, Actor: "hanzo-sync",
			Source: Endpoint{Provider: provGitHub, Locator: "https://github.com/acme/widgets"},
			Target: Endpoint{Provider: provForge, Locator: "https://factory.hanzo.ai/acme/widgets"},
		})
		glLink := seed(t, st, Sync{
			ID: "sync_gl_fg", Kind: kindCollab, Direction: dirBoth, Trigger: trigWebhook, Actor: "hanzo-sync",
			Source: Endpoint{Provider: provGitLab, Locator: "https://gitlab.com/acme/widgets"},
			Target: Endpoint{Provider: provForge, Locator: "https://factory.hanzo.ai/acme/widgets"},
		})
		_ = ghLink

		ctx := context.Background()
		const headSHA = "abcdef1234567890"

		// Leg 1: GitLab originates an issue, MR, note, and pipeline status -> ONE GitLab webhook syncs to Factory AND GitHub.
		glIssue := seedGitLabIssue(gl, "GL outage", "Origin on GitLab", "gl-alice")
		gl.seedIssueNote(glIssue, "gl-bob", "Investigating")
		seedGitLabMR(gl, "GL patch", "Fix from GitLab", "fix/gl", "main", headSHA, "gl-alice")
		gl.seedStatus(headSHA, "gitlab/test", "success", "All green", "https://gitlab.com/acme/widgets/-/pipelines/1")

		glEv := cloud.SyncEvent{
			Kind: kindCollab, Provider: provGitLab, Org: "acme",
			Locator: "https://gitlab.com/acme/widgets", Repo: "widgets",
			After: headSHA, Actor: "gl-alice",
		}
		if res, err := cloud.Sync(ctx, glEv); err != nil || res.Ran != 1 {
			t.Fatalf("gitlab webhook sync: res=%+v err=%v", res, err)
		}
		if len(fg.issues) != 1 || len(gh.issues) != 1 {
			t.Fatalf("after GitLab webhook: Factory issues=%d github issues=%d, want 1 each", len(fg.issues), len(gh.issues))
		}
		if len(fg.prs) != 1 || len(gh.prs) != 1 {
			t.Fatalf("after GitLab webhook: forge PRs=%d github PRs=%d, want 1 each", len(fg.prs), len(gh.prs))
		}
		if _, ok := gh.statuses[headSHA]["gitlab/test [sync:gitlab]"]; !ok {
			t.Fatalf("github missing synced gitlab status: %+v", gh.statuses[headSHA])
		}

		// Leg 2: Factory originates a comment + CI status -> ONE Factory webhook syncs to GitHub AND GitLab.
		fg.seedStatus(headSHA, "hanzo/ci", "success", "Factory passed", "https://factory.hanzo.ai/acme/widgets/actions/runs/7")
		fgEv := cloud.SyncEvent{
			Kind: kindCollab, Provider: provForge, Org: "acme",
			Locator: "https://factory.hanzo.ai/acme/widgets", Repo: "widgets",
			After: headSHA, Actor: "fg-carol",
		}
		if _, err := cloud.Sync(ctx, fgEv); err != nil {
			t.Fatalf("Factory webhook sync: %v", err)
		}
		if _, ok := gh.statuses[headSHA]["hanzo/ci [sync:forge]"]; !ok {
			t.Fatalf("github missing synced forge status: %+v", gh.statuses[headSHA])
		}
		if _, ok := gl.latestStatuses(headSHA)["hanzo/ci [sync:forge]"]; !ok {
			t.Fatalf("gitlab missing synced forge status: %+v", gl.latestStatuses(headSHA))
		}

		// Leg 3: GitHub originates a second issue + CI status -> ONE GitHub webhook syncs to Factory AND GitLab.
		gh.seedIssue("GH feature", "Origin on GitHub", "gh-dave")
		gh.seedStatus(headSHA, "gh/lint", "success", "Lint passed", "https://github.com/acme/widgets/runs/9")
		ghEv := cloud.SyncEvent{
			Kind: kindCollab, Provider: provGitHub, Org: "acme",
			Locator: "https://github.com/acme/widgets", Repo: "widgets",
			After: headSHA, Actor: "gh-dave",
		}
		if _, err := cloud.Sync(ctx, ghEv); err != nil {
			t.Fatalf("github webhook sync: %v", err)
		}
		if len(gh.issues) != 2 || len(fg.issues) != 2 || len(gl.issues) != 2 {
			t.Fatalf("issues across 3 forges = gh:%d fg:%d gl:%d, want 2 each", len(gh.issues), len(fg.issues), len(gl.issues))
		}
		if _, ok := gl.latestStatuses(headSHA)["gh/lint [sync:github]"]; !ok {
			t.Fatalf("gitlab missing synced github status: %+v", gl.latestStatuses(headSHA))
		}

		// Snapshot total writes across all 3 forges after convergence.
		wGH, wFG, wGL := gh.counts().total(), fg.counts().total(), gl.counts().total()

		// Replay all 3 webhooks 3x each (including bot echo actor) -> ZERO additional writes.
		for i := range 3 {
			for _, ev := range []cloud.SyncEvent{
				glEv, fgEv, ghEv,
				{Kind: kindCollab, Provider: provGitLab, Org: "acme", Locator: "https://gitlab.com/acme/widgets", Repo: "widgets", After: headSHA, Actor: "hanzo-sync"},
				{Kind: kindCollab, Provider: provGitHub, Org: "acme", Locator: "https://github.com/acme/widgets", Repo: "widgets", After: headSHA, Actor: "hanzo-sync"},
				{Kind: kindCollab, Provider: provForge, Org: "acme", Locator: "https://factory.hanzo.ai/acme/widgets", Repo: "widgets", After: headSHA, Actor: "hanzo-sync"},
			} {
				if _, err := cloud.Sync(ctx, ev); err != nil {
					t.Fatalf("replay %d (%s): %v", i, ev.Provider, err)
				}
			}
		}
		if gh.counts().total() != wGH || fg.counts().total() != wFG || gl.counts().total() != wGL {
			t.Fatalf("webhook replays caused writes: gh %d->%d fg %d->%d gl %d->%d",
				wGH, gh.counts().total(), wFG, fg.counts().total(), wGL, gl.counts().total())
		}

		// Manual POST /v1/sync/:id/run called twice in a row -> zero-write idempotent no-op.
		for i := range 2 {
			code, body := do(t, app, http.MethodPost, "/v1/sync/"+glLink.ID+"/run", "acme", nil)
			if code != http.StatusAccepted {
				t.Fatalf("manual run %d: want 202, got %d (%s)", i, code, body)
			}
			mounted.Load().State.refreshWG.Wait()
		}
		if gh.counts().total() != wGH || fg.counts().total() != wFG || gl.counts().total() != wGL {
			t.Fatalf("manual /run replay caused writes: gh %d->%d fg %d->%d gl %d->%d",
				wGH, gh.counts().total(), wFG, fg.counts().total(), wGL, gl.counts().total())
		}
	})
}

// TestTridirectionalGitPushFanoutAndIdempotency proves that an inbound git push
// from GitHub or GitLab fans out immediately to the third forge through the
// canonical Factory hub, and replaying or echoing the same (ref, sha) is an
// instant cursor no-op with zero polling.
func TestTridirectionalGitPushFanoutAndIdempotency(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		mountSync(t)
		st := testStore(t)

		type call struct {
			syncID   string
			provider string
			ref      string
			after    string
		}
		var mu gosync.Mutex
		var calls []call
		rec := &gitRecorder{
			fn: func(sy Sync, ev Event) bool {
				mu.Lock()
				calls = append(calls, call{syncID: sy.ID, provider: ev.Provider, ref: ev.Ref, after: ev.After})
				mu.Unlock()
				return true
			},
		}
		registerProvider(rec)
		t.Cleanup(func() { registerProvider(gitProvider{}) })

		seed(t, st, Sync{
			ID: "git_gh", Kind: "git", Direction: dirBoth, Trigger: trigWebhook, Actor: "hanzo-sync",
			Source: Endpoint{Provider: provGitHub, Locator: "https://github.com/acme/widgets.git"},
			Target: Endpoint{Provider: provNative, Locator: "widgets"},
		})
		seed(t, st, Sync{
			ID: "git_gl", Kind: "git", Direction: dirBoth, Trigger: trigWebhook, Actor: "hanzo-sync",
			Source: Endpoint{Provider: provGitLab, Locator: "https://gitlab.com/acme/widgets.git"},
			Target: Endpoint{Provider: provNative, Locator: "widgets"},
		})

		ctx := context.Background()

		// 1. GitHub push -> runs git_gh (inbound) AND fans out to git_gl (outbound via forge).
		ghPush := cloud.SyncEvent{
			Kind: "git", Provider: provGitHub, Org: "acme",
			Locator: "https://github.com/acme/widgets.git", Repo: "widgets",
			Ref: "refs/heads/main", After: "sha1", Actor: "alice",
		}
		if res, err := cloud.Sync(ctx, ghPush); err != nil || res.Ran != 1 {
			t.Fatalf("github push: res=%+v err=%v", res, err)
		}
		if len(calls) != 2 || calls[0].syncID != "git_gh" || calls[1].syncID != "git_gl" || calls[1].provider != provForge {
			t.Fatalf("expected git_gh inbound + git_gl forge fanout, got %+v", calls)
		}

		// 2. Replaying GitHub push + echoes from GitLab and Factory at sha1 -> ZERO additional reconciles.
		for _, echo := range []cloud.SyncEvent{
			ghPush,
			{Kind: "git", Provider: provGitLab, Org: "acme", Locator: "https://gitlab.com/acme/widgets.git", Repo: "widgets", Ref: "refs/heads/main", After: "sha1", Actor: "alice"},
			{Kind: "git", Provider: provForge, Org: "acme", Locator: "https://factory.hanzo.ai/acme/widgets.git", Repo: "widgets", Ref: "refs/heads/main", After: "sha1", Actor: "alice"},
		} {
			if res, err := cloud.Sync(ctx, echo); err != nil || res.Ran != 0 {
				t.Fatalf("echo %s at sha1 must be cursor no-op: res=%+v err=%v", echo.Provider, res, err)
			}
		}
		if len(calls) != 2 {
			t.Fatalf("echoes triggered extra git reconciles: %+v", calls)
		}

		// 3. GitLab push at sha2 -> runs git_gl (inbound) AND fans out to git_gh (outbound via forge).
		glPush := cloud.SyncEvent{
			Kind: "git", Provider: provGitLab, Org: "acme",
			Locator: "https://gitlab.com/acme/widgets.git", Repo: "widgets",
			Ref: "refs/heads/main", After: "sha2", Actor: "bob",
		}
		if res, err := cloud.Sync(ctx, glPush); err != nil || res.Ran != 1 {
			t.Fatalf("gitlab push: res=%+v err=%v", res, err)
		}
		if len(calls) != 4 || calls[2].syncID != "git_gl" || calls[3].syncID != "git_gh" || calls[3].provider != provForge {
			t.Fatalf("expected git_gl inbound + git_gh forge fanout, got %+v", calls)
		}

		// 4. Factory push at sha3 -> resolves BOTH git_gh and git_gl directly.
		fgPush := cloud.SyncEvent{
			Kind: "git", Provider: provForge, Org: "acme",
			Locator: "https://factory.hanzo.ai/acme/widgets.git", Repo: "widgets",
			Ref: "refs/heads/main", After: "sha3", Actor: "carol",
		}
		if res, err := cloud.Sync(ctx, fgPush); err != nil || res.Ran != 2 {
			t.Fatalf("Factory push want Ran=2, got res=%+v err=%v", res, err)
		}
		if len(calls) != 6 {
			t.Fatalf("expected 6 total git reconciles, got %d: %+v", len(calls), calls)
		}
	})
}

type gitRecorder struct {
	fn func(Sync, Event) bool
}

func (g *gitRecorder) Kind() string { return "git" }
func (g *gitRecorder) Reconcile(_ context.Context, sy Sync, ev Event) (bool, error) {
	return g.fn(sy, ev), nil
}

// TestPollTriggerRejectedAndOnDemandRefreshCoalesces proves:
//  1. trigger="poll" is rejected on POST /v1/sync and PATCH /v1/sync/:id (zero polling).
//  2. GET /v1/sync without refresh=true triggers zero reconciles.
//  3. GET /v1/sync?refresh=true triggers an on-demand, non-blocking, idempotent
//     reconcile for active syncs (skipping paused dirOff syncs), coalescing rapid
//     concurrent & repeated calls via singleflight + cooldown.
//  4. GET /v1/sync/:id?refresh=true refreshes that sync after cooldown expires.
func TestPollTriggerRejectedAndOnDemandRefreshCoalesces(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountSync(t)

		// Poll trigger is permanently rejected on create.
		if code, body := do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
			"source":  map[string]any{"provider": "github", "locator": widgetsURL},
			"trigger": "poll",
		}); code != http.StatusBadRequest {
			t.Fatalf("create trigger=poll want 400, got %d (%s)", code, body)
		}

		// Create one active sync and one paused (off) sync.
		code, body := do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
			"kind":      "collab",
			"source":    map[string]any{"provider": "github", "locator": "https://github.com/acme/widgets"},
			"direction": "both",
			"trigger":   "webhook",
		})
		if code != http.StatusOK {
			t.Fatalf("create active want 200, got %d (%s)", code, body)
		}
		var active syncView
		_ = json.Unmarshal(body, &active)

		code, body = do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
			"kind":      "collab",
			"source":    map[string]any{"provider": "gitlab", "locator": "https://gitlab.com/acme/paused"},
			"direction": "off",
			"trigger":   "manual",
		})
		if code != http.StatusOK {
			t.Fatalf("create paused want 200, got %d (%s)", code, body)
		}

		// Poll trigger is also rejected on PATCH.
		if code, body := do(t, app, http.MethodPatch, "/v1/sync/"+active.ID, "acme", map[string]any{
			"trigger": "poll",
		}); code != http.StatusBadRequest {
			t.Fatalf("patch trigger=poll want 400, got %d (%s)", code, body)
		}

		var reconciles atomic.Int32
		var reconciledIDs gosync.Map
		prevProvider := providerFor(kindCollab)
		registerProvider(&countingCollabProvider{
			fn: func(sy Sync) {
				reconciles.Add(1)
				reconciledIDs.Store(sy.ID, true)
				time.Sleep(15 * time.Millisecond)
			},
		})
		t.Cleanup(func() { registerProvider(prevProvider) })

		prevCooldown := refreshCooldown
		refreshCooldown = 200 * time.Millisecond
		t.Cleanup(func() { refreshCooldown = prevCooldown })

		// Plain GET /v1/sync triggers ZERO reconciles.
		if code, body := do(t, app, http.MethodGet, "/v1/sync", "acme", nil); code != http.StatusOK {
			t.Fatalf("list want 200, got %d (%s)", code, body)
		}
		mounted.Load().State.refreshWG.Wait()
		if got := reconciles.Load(); got != 0 {
			t.Fatalf("GET /v1/sync without refresh triggered %d reconciles, want 0", got)
		}

		// 6 rapid concurrent + sequential GET /v1/sync?refresh=true calls coalesce to 1 reconcile for active only.
		var wg gosync.WaitGroup
		for range 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				code, body := do(t, app, http.MethodGet, "/v1/sync?refresh=true", "acme", nil)
				if code != http.StatusOK {
					t.Errorf("concurrent refresh list want 200, got %d (%s)", code, body)
				}
			}()
		}
		wg.Wait()
		if code, body := do(t, app, http.MethodGet, "/v1/sync?refresh=true", "acme", nil); code != http.StatusOK {
			t.Fatalf("sequential refresh list want 200, got %d (%s)", code, body)
		}
		mounted.Load().State.refreshWG.Wait()
		if got := reconciles.Load(); got != 1 {
			t.Fatalf("coalesced refresh ran %d times, want 1", got)
		}
		if _, ok := reconciledIDs.Load(active.ID); !ok {
			t.Fatalf("active sync %s was not refreshed", active.ID)
		}

		// After cooldown expires, GET /v1/sync/:id?refresh=true runs once on demand.
		time.Sleep(220 * time.Millisecond)
		if code, body := do(t, app, http.MethodGet, "/v1/sync/"+active.ID+"?refresh=true", "acme", nil); code != http.StatusOK {
			t.Fatalf("get refresh want 200, got %d (%s)", code, body)
		}
		mounted.Load().State.refreshWG.Wait()
		if got := reconciles.Load(); got != 2 {
			t.Fatalf("post-cooldown get refresh ran total %d times, want 2", got)
		}
	})
}

type countingCollabProvider struct {
	fn func(Sync)
}

func (c *countingCollabProvider) Kind() string { return kindCollab }
func (c *countingCollabProvider) Reconcile(_ context.Context, sy Sync, _ Event) (bool, error) {
	c.fn(sy)
	return false, nil
}
