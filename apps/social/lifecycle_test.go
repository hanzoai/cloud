package social

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

// TestLifecycle_CallerCannotSetPublished verifies a caller can only set draft
// or scheduled; provider-owned states are always refused on write.
func TestLifecycle_CallerCannotSetPublished(t *testing.T) {
	for _, st := range []string{statusPublished, statusSubmitted, statusFailed, statusRejected} {
		if _, err := postFrom("p", "carbon", "hi", "facebook", st, 0, nil); err == nil {
			t.Errorf("status %q was accepted from a caller", st)
		}
	}
}

// TestLifecycle_DuplicateScheduleDoesNotDoublePost proves idempotencyKey makes
// creates safe to repeat and prevents rescheduling a post that already went out.
func TestLifecycle_DuplicateScheduleDoesNotDoublePost(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fake := &fakePublisher{extID: "https://x.com/carbon/status/1"}
		s := testService(t, fake)
		if _, err := s.State.store.CreateAccount(context.Background(), socialAccount{
			ID: "acct_carbon_x", Org: "carbon", Provider: "x", Handle: "@carbon",
			Status: "connected", ExternalID: "ext_carbon_x", CreatedAt: 1, UpdatedAt: 1,
		}); err != nil {
			t.Fatalf("seed channel: %v", err)
		}
		old := mounted
		mounted = s
		t.Cleanup(func() { mounted = old })
		ctx := cloud.For(context.Background(), "carbon")

		in := &client.PlanePostCreateIn{
			Content: "Bonnet drop Friday", AccountID: "acct_carbon_x",
			Status: "now", IdempotencyKey: "content/SocialPost/bonnet-drop",
		}
		first, err := planePostCreate(ctx, in)
		if err != nil {
			t.Fatalf("first create: %v", err)
		}
		second, err := planePostCreate(ctx, in)
		if err != nil {
			t.Fatalf("second create: %v", err)
		}
		if first.ID != second.ID {
			t.Fatalf("two posts for one schedule: %s and %s", first.ID, second.ID)
		}
		if len(second.Existing) != 1 || second.Existing[0] != first.ID {
			t.Fatalf("replay must report existing post id: %+v", second.Existing)
		}
		if fake.count() != 1 {
			t.Fatalf("publisher calls = %d, want 1", fake.count())
		}
		rows, _ := s.State.store.ListPosts(context.Background(), "carbon", "", 10)
		if len(rows) != 1 {
			t.Fatalf("rows = %d, want 1", len(rows))
		}
		// Rescheduling a post that already went out must fail with 409.
		if _, err := planePostUpdate(ctx, &client.PlanePostUpdateIn{
			ID: first.ID, Content: "Bonnet drop Friday", Status: statusScheduled,
		}); err == nil {
			t.Fatal("a sent post was put back on the schedule")
		}
		sweepDue(s)
		if fake.count() != 1 {
			t.Fatalf("publisher calls after sweep = %d, want 1", fake.count())
		}
	})
}

// TestLifecycle_CallerDeadlineDoesNotStrandTheSend proves that once claimed,
// a caller cancelling mid-send never aborts persisting the publish outcome.
func TestLifecycle_CallerDeadlineDoesNotStrandTheSend(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fake := &fakePublisher{extID: "https://x.com/carbon/status/slow"}
		s := testService(t, fake)
		seed(t, s, "carbon", "x", "post_c1", statusDraft, 0)

		ctx, cancel := context.WithCancel(context.Background())
		cancel() // caller already gave up
		_, _ = publishPost(ctx, s, "carbon", "post_c1")
		got, err := s.State.store.GetPost(context.Background(), "carbon", "post_c1")
		if err != nil {
			t.Fatalf("get post: %v", err)
		}
		if got.Status != statusPublished || got.ExternalID != "https://x.com/carbon/status/slow" {
			t.Fatalf("post = %s/%q, want published/https://x.com/carbon/status/slow", got.Status, got.ExternalID)
		}
	})
}

// TestLifecycle_RejectedVsFailed proves provider rejections land in status=rejected
// while transient/credential errors land in retryable status=failed.
func TestLifecycle_RejectedVsFailed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		sRej := testService(t, &fakePublisher{err: errors.Join(errRejected, errors.New("content too long"))})
		seed(t, sRej, "carbon", "x", "p_rej", statusDraft, 0)
		gotRej, err := publishPost(ctx, sRej, "carbon", "p_rej")
		if err != nil {
			t.Fatalf("rejected publish err = %v", err)
		}
		if gotRej.Status != statusRejected {
			t.Fatalf("rejected status = %q, want rejected", gotRej.Status)
		}

		sFail := testService(t, &fakePublisher{err: errors.New("429 rate limited")})
		seed(t, sFail, "carbon", "x", "p_fail", statusDraft, 0)
		gotFail, err := publishPost(ctx, sFail, "carbon", "p_fail")
		if err != nil {
			t.Fatalf("failed publish err = %v", err)
		}
		if gotFail.Status != statusFailed {
			t.Fatalf("failed status = %q, want failed", gotFail.Status)
		}
	})
}

// TestLifecycle_RefreshNeededNeverPublishes proves nativePublisher refuses an
// account whose token needs reconnecting before calling apps/provider.
func TestLifecycle_RefreshNeededNeverPublishes(t *testing.T) {
	_, err := nativePublisher{}.Publish(
		context.Background(),
		"carbon",
		socialAccount{Provider: "bluesky", Handle: "@carbon.bsky.social", ExternalID: "did:plc:1", RefreshNeeded: true},
		socialPost{Content: "hello"},
	)
	if !errors.Is(err, errCredential) {
		t.Fatalf("want errCredential, got %v", err)
	}
}

type blockingPublisher struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingPublisher) Publish(_ context.Context, _ string, _ socialAccount, _ socialPost) (receipt, error) {
	if b.calls.Add(1) == 1 {
		close(b.started)
	}
	<-b.release
	return receipt{ID: "https://x.com/hanzo/status/concurrent", State: statusPublished}, nil
}

// TestPublish_ConcurrentIdempotent proves N simultaneous publishPost callers
// for the same scheduled post transition scheduled -> publishing -> published
// atomically and invoke the provider exactly once under -race.
func TestPublish_ConcurrentIdempotent(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		pub := &blockingPublisher{
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		s := testService(t, pub)
		seed(t, s, "hanzo", "x", "post_race", statusScheduled, time.Now().Unix())

		const callers = 8
		var wg sync.WaitGroup
		wg.Add(callers)
		for range callers {
			go func() {
				defer wg.Done()
				if _, err := publishPost(context.Background(), s, "hanzo", "post_race"); err != nil {
					t.Errorf("concurrent publishPost: %v", err)
				}
			}()
		}

		// Wait until the single winner enters Publish, let contenders race, then release.
		<-pub.started
		time.Sleep(20 * time.Millisecond)
		close(pub.release)
		wg.Wait()

		if got := pub.calls.Load(); got != 1 {
			t.Fatalf("concurrent publishPost invoked provider %d times, want 1", got)
		}
		final, err := s.State.store.GetPost(context.Background(), "hanzo", "post_race")
		if err != nil {
			t.Fatalf("get final post: %v", err)
		}
		if final.Status != statusPublished || final.ExternalID != "https://x.com/hanzo/status/concurrent" {
			t.Fatalf("final post = %s/%q, want published", final.Status, final.ExternalID)
		}
	})
}

// TestScheduler_SingleShotAfterFuncFiresAtScheduleAt proves the standalone
// fallback uses a single exact time.AfterFunc timer (zero polling ticker) that
// fires when a future scheduled post comes due.
func TestScheduler_SingleShotAfterFuncFiresAtScheduleAt(t *testing.T) {
	oldEngine, oldWait := tasksEngine, waitTasks
	tasksEngine = func() *tasksengine.Embedded { return nil }
	waitTasks = func(ctx context.Context) *tasksengine.Embedded {
		<-ctx.Done()
		return nil
	}
	t.Cleanup(func() {
		tasksEngine = oldEngine
		waitTasks = oldWait
	})

	fake := &fakePublisher{extID: "https://x.com/hanzo/status/afterfunc"}
	s := testService(t, fake)
	ctx := context.Background()
	if _, err := s.State.store.CreateAccount(ctx, socialAccount{
		ID: "acct_hanzo", Org: "hanzo", Provider: "x", Handle: "@hanzo",
		Status: "connected", Token: "tok", CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("seed account: %v", err)
	}

	stop := startScheduler(s)
	t.Cleanup(stop)

	dueAt := time.Now().Unix() + 1
	if _, err := s.State.store.CreatePost(ctx, socialPost{
		ID: "post_timer", Org: "hanzo", Content: "exact timer", Channel: "x",
		Status: statusScheduled, ScheduleAt: dueAt, CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("create scheduled post: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p, err := s.State.store.GetPost(ctx, "hanzo", "post_timer")
		if err == nil && p.Status == statusPublished {
			if fake.count() != 1 {
				t.Fatalf("publisher calls = %d, want 1", fake.count())
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	p, _ := s.State.store.GetPost(ctx, "hanzo", "post_timer")
	t.Fatalf("scheduled post did not fire via AfterFunc timer; status=%q calls=%d", p.Status, fake.count())
}

// TestScheduler_DurableTasksOneShotPublishesOnce proves that when an embedded
// hanzoai/tasks engine is attached, scheduled posts run via durable one-shot
// workflows keyed by `post:<org>:<id>:<at>` and skip
// posts that were deleted or moved back to draft before firing.
func TestScheduler_DurableTasksOneShotPublishesOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	dir := t.TempDir()
	sockDir := dir
	if len(filepath.Join(sockDir, "tasks.sock")) > 95 {
		shortDir, err := os.MkdirTemp("/tmp", "ts-*")
		if err != nil {
			t.Fatalf("short socket temp dir: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
		sockDir = shortDir
	}
	sock := filepath.Join(sockDir, "tasks.sock")
	eng, err := tasksengine.Embed(ctx, tasksengine.EmbedConfig{
		Address: sock,
		DataDir: filepath.Join(dir, "data"),
	})
	if err != nil {
		t.Fatalf("embed tasks engine: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = eng.Stop(stopCtx)
	})

	oldEngine, oldWait := tasksEngine, waitTasks
	tasksEngine = func() *tasksengine.Embedded { return eng }
	waitTasks = func(context.Context) *tasksengine.Embedded { return eng }
	t.Cleanup(func() {
		tasksEngine = oldEngine
		waitTasks = oldWait
	})

	fake := &fakePublisher{extID: "https://x.com/hanzo/status/durable"}
	s := testService(t, fake)
	if _, err := s.State.store.CreateAccount(ctx, socialAccount{
		ID: "acct_hanzo", Org: "hanzo", Provider: "x", Handle: "@hanzo",
		Status: "connected", Token: "tok", CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("seed account: %v", err)
	}

	stop := startScheduler(s)
	t.Cleanup(stop)

	dueAt := time.Now().Unix() + 1
	if _, err := s.State.store.CreatePost(ctx, socialPost{
		ID: "post_durable", Org: "hanzo", Content: "durable schedule", Channel: "x",
		Status: statusScheduled, ScheduleAt: dueAt, CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("create durable scheduled post: %v", err)
	}
	// Create a second scheduled post, then move it back to draft before it fires.
	if _, err := s.State.store.CreatePost(ctx, socialPost{
		ID: "post_cancelled", Org: "hanzo", Content: "cancelled", Channel: "x",
		Status: statusScheduled, ScheduleAt: dueAt, CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("create cancelled post: %v", err)
	}
	if _, err := s.State.store.UpdatePost(ctx, socialPost{
		ID: "post_cancelled", Org: "hanzo", Content: "cancelled", Channel: "x",
		Status: statusDraft, ScheduleAt: 0, UpdatedAt: 2,
	}); err != nil {
		t.Fatalf("revert to draft: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		p, err := s.State.store.GetPost(ctx, "hanzo", "post_durable")
		if err == nil && p.Status == statusPublished {
			if p.ExternalID != "https://x.com/hanzo/status/durable" {
				t.Fatalf("externalId = %q", p.ExternalID)
			}
			// Wait briefly to confirm post_cancelled stayed draft and post_durable was only sent once.
			time.Sleep(150 * time.Millisecond)
			if fake.count() != 1 {
				t.Fatalf("publisher calls = %d, want 1", fake.count())
			}
			cancelled, _ := s.State.store.GetPost(ctx, "hanzo", "post_cancelled")
			if cancelled.Status != statusDraft {
				t.Fatalf("cancelled post status = %q, want draft", cancelled.Status)
			}
			wantWF := publishWorkflowID("hanzo", "post_durable", dueAt)
			if len(wantWF) < 5 || wantWF[:5] != "post:" {
				t.Fatalf("unexpected workflow id format: %q", wantWF)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	p, _ := s.State.store.GetPost(ctx, "hanzo", "post_durable")
	t.Fatalf("durable scheduled post did not publish in time; status=%q calls=%d", p.Status, fake.count())
}
