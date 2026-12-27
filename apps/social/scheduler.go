package social

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/locus"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	"hanzo.ai/tasks/pkg/sdk/temporal"
	tasksworker "hanzo.ai/tasks/pkg/sdk/worker"
	"hanzo.ai/tasks/pkg/sdk/workflow"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
)

// scheduler.go is 100% event/timer-driven scheduled publishing with ZERO polling
// loops:
//
//  1. Durable hanzoai/tasks mode (production / whenever EmbeddedTasks is available):
//     Every scheduled post enqueues ONE exact durable one-shot workflow
//     (SocialPublishWorkflow) with idempotency workflow ID
//     `social-publish:<org>:<postID>:<scheduledAt>`. Inside the workflow,
//     workflow.Sleep sleeps durably until scheduledAt, then runs
//     ExecuteSocialPublishActivity once.
//
//  2. Embedded/unit fallback (when no tasks engine is installed):
//     A single exact time.AfterFunc wake timer armed to the earliest upcoming
//     scheduled_at. When no posts are scheduled, ZERO timers and ZERO goroutines
//     run. Creating or updating a scheduled post arms/re-arms that single timer.
//
//  3. Startup recovery:
//     Runs recoverStale once and dispatches/re-arms any already-due or upcoming
//     scheduled posts once. Manual on-demand publishing is always available via
//     POST /v1/post/:id/publish and POST /v1/social/posts/:id/publish.

const (
	// schedulerIntervalEnv disables the scheduler when explicitly set to
	// "0", "off", or "false". No periodic polling cadence exists.
	schedulerIntervalEnv = "CLOUD_SOCIAL_SCHEDULER_INTERVAL"

	// schedulerBatch bounds how many due posts one recovery/timer fire drains
	// per pass.
	schedulerBatch = 100

	// publishTimeout bounds one post's publish attempt (a slow provider edge
	// never wedges publishing).
	publishTimeout = 10 * time.Minute

	// publishStale is how long a post may be 'publishing' before the process that
	// claimed it is taken to be gone: twice the longest publish attempt.
	publishStale = 2 * publishTimeout

	// Durable hanzoai/tasks wiring.
	socialTasksNamespace = "default"
	socialTasksQueue     = "social-publish"
	socialPublishWFName  = "SocialPublishWorkflow"
	socialPublishActName = "ExecuteSocialPublishActivity"

	// Coordinator lease + wake bus subject for embedded/standby fallback.
	schedulerLoop        = "social:scheduler"
	schedulerWakeSubject = "social.scheduled"
)

// Package hooks so unit tests can inject an in-process tasks engine without
// booting the full cloud host. Production never reassigns these.
var (
	socialTasksEngine = cloud.EmbeddedTasks
	waitSocialTasks   = cloud.WaitEmbeddedTasks
)

// socialPublishInput is the server-stamped durable workflow payload for one
// scheduled post. Org is always stamped from the validated store row.
type socialPublishInput struct {
	Org        string `json:"org"`
	PostID     string `json:"post_id"`
	ScheduleAt int64  `json:"schedule_at"`
}

// socialPublishWorkflowID builds the deterministic idempotency key for one
// scheduled post delivery: `social-publish:<org>:<postID>:<scheduledAt>`.
func socialPublishWorkflowID(org, postID string, scheduleAt int64) string {
	return fmt.Sprintf("social-publish:%s:%s:%d", org, postID, scheduleAt)
}

// SocialPublishWorkflow is the durable one-shot timer workflow executed on the
// shared hanzoai/tasks engine. It sleeps durably until in.ScheduleAt using the
// deterministic workflow clock (workflow.Now + workflow.Sleep), then executes
// ExecuteSocialPublishActivity at most once.
func SocialPublishWorkflow(ctx workflow.Context, in socialPublishInput) error {
	if in.ScheduleAt > 0 {
		delay := time.Unix(in.ScheduleAt, 0).Sub(workflow.Now(ctx))
		if delay > 0 {
			if err := workflow.Sleep(ctx, delay); err != nil {
				return err
			}
		}
	}
	actCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: publishTimeout + 30*time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    1, // external social publish side effects: never auto-retry blindly
		},
	})
	return workflow.ExecuteActivity(actCtx, socialPublishActName, in).Get(actCtx, nil)
}

// schedulerEnabled reports whether scheduled publishing is enabled. "0", "off",
// or "false" disables it; empty or any positive duration keeps it enabled.
func schedulerEnabled(log luxlog.Logger) bool {
	raw := strings.TrimSpace(env.Or(schedulerIntervalEnv, ""))
	switch raw {
	case "":
		return true
	case "0", "off", "false":
		return false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		if log != nil {
			log.Warn("invalid "+schedulerIntervalEnv+" — social scheduler disabled", "value", raw, "err", err)
		}
		return false
	}
	return true
}

// postScheduler manages event/timer-driven scheduled publishing for one mounted
// social service, preferring durable hanzoai/tasks one-shot workflows whenever
// the embedded tasks engine is live and falling back to a single exact
// time.AfterFunc wake timer otherwise.
type postScheduler struct {
	s      *cloud.Service[state]
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	stopped   bool
	timer     *time.Timer
	tasksCli  tasksclient.Client
	tasksWork tasksworker.Worker
	unsub     func()
}

// startScheduler initializes event/timer-driven scheduling and returns an
// idempotent stop function that drains in-flight work before returning.
func startScheduler(s *cloud.Service[state]) func() {
	if !schedulerEnabled(s.Log) {
		s.Log.Info("social scheduler disabled", "env", schedulerIntervalEnv)
		return func() {}
	}

	ctx, cancel := context.WithCancel(context.Background())
	sc := &postScheduler{
		s:      s,
		ctx:    ctx,
		cancel: cancel,
	}

	// Wire store callback: every newly scheduled or rescheduled post enqueues
	// one durable task (when tasks engine is live) or re-arms the single exact
	// AfterFunc wake timer.
	s.State.store.setOnScheduled(func(org, id string, scheduleAt int64) {
		sc.onScheduled(org, id, scheduleAt)
		if s.Coord != nil && s.Coord.Shared() {
			_ = s.Coord.Publish(schedulerWakeSubject, nil)
		}
	})
	if s.Coord != nil && s.Coord.Shared() {
		sc.unsub = s.Coord.Subscribe(schedulerWakeSubject, func(string, []byte) {
			sc.armNext()
		}, func() {
			sc.armNext()
		})
	}

	// If the embedded tasks engine is already available, attach immediately;
	// otherwise wait asynchronously on WaitEmbeddedTasks (channel wait, zero
	// polling) while the single exact AfterFunc timer handles any local posts.
	if eng := socialTasksEngine(); eng != nil {
		sc.attachTasks(eng)
	} else {
		sc.wg.Add(1)
		go func() {
			defer sc.wg.Done()
			eng := waitSocialTasks(ctx)
			if eng == nil || ctx.Err() != nil {
				return
			}
			sc.attachTasks(eng)
		}()
	}

	// Startup recovery + initial arm/dispatch once.
	sc.wg.Add(1)
	go func() {
		defer sc.wg.Done()
		if locus.BootMigrateDisabled() {
			if err := recoverStale(s); err != nil && ctx.Err() == nil {
				s.Log.Warn("social: deferred stale-publish recovery failed", "err", err)
			}
		}
		sc.rearmAll()
	}()

	s.Log.Info("social scheduler started (event/timer-driven)", "queue", socialTasksQueue, "batch", schedulerBatch)

	var once sync.Once
	return func() {
		once.Do(sc.stop)
	}
}

// attachTasks connects to the embedded hanzoai/tasks engine, starts the shared
// social-publish worker, disables the local fallback AfterFunc timer, and
// idempotently enqueues one durable one-shot workflow for every scheduled post.
func (sc *postScheduler) attachTasks(eng *tasksengine.Embedded) {
	if eng == nil {
		return
	}
	cli, err := tasksclient.Dial(tasksclient.Options{
		Address:   eng.Address(),
		Namespace: socialTasksNamespace,
		Identity:  "social",
	})
	if err != nil {
		sc.s.Log.Warn("social: dial embedded tasks engine failed; keeping single-shot timer fallback", "err", err)
		return
	}
	w := tasksworker.New(cli, socialTasksQueue, tasksworker.Options{
		Identity: "social",
		Logger:   sc.s.Log,
	})
	w.RegisterWorkflowWithOptions(SocialPublishWorkflow, tasksworker.RegisterWorkflowOptions{
		Name: socialPublishWFName,
	})
	w.RegisterActivityWithOptions(sc.executeDurablePublish, tasksworker.RegisterActivityOptions{
		Name: socialPublishActName,
	})
	if err := w.Start(); err != nil {
		cli.Close()
		sc.s.Log.Warn("social: start durable publish worker failed; keeping single-shot timer fallback", "err", err)
		return
	}

	sc.mu.Lock()
	if sc.stopped || sc.tasksCli != nil {
		sc.mu.Unlock()
		w.Stop()
		cli.Close()
		return
	}
	sc.tasksCli = cli
	sc.tasksWork = w
	if sc.timer != nil {
		sc.timer.Stop()
		sc.timer = nil
	}
	sc.mu.Unlock()

	sc.s.Log.Info("social: durable tasks publisher attached", "namespace", socialTasksNamespace, "queue", socialTasksQueue)
	sc.rearmAll()
}

// executeDurablePublish is the durable hanzoai/tasks activity fired at a post's
// scheduled_at. It reloads the post to ensure it is still scheduled and due
// (handling edits, reschedules, deletes, or prior manual publishes cleanly) and
// then runs the atomic idempotent publishPost path.
func (sc *postScheduler) executeDurablePublish(ctx context.Context, in socialPublishInput) error {
	if strings.TrimSpace(in.Org) == "" || strings.TrimSpace(in.PostID) == "" {
		return nil
	}
	post, err := sc.s.State.store.GetPost(ctx, in.Org, in.PostID)
	if errors.Is(err, errNotFound) {
		return nil // deleted before its scheduled time
	}
	if err != nil {
		return err
	}
	if post.Status != statusScheduled {
		return nil // already published, moved back to draft, or failed
	}
	now := time.Now().Unix()
	if post.ScheduleAt > now && post.ScheduleAt != in.ScheduleAt {
		return nil // rescheduled to a later time; newer durable timer owns it
	}
	if post.ScheduleAt > now {
		// Re-enqueue for the updated future timestamp if woken early.
		sc.enqueueDurable(in.Org, in.PostID, post.ScheduleAt)
		return nil
	}
	_, perr := publishPost(ctx, sc.s, in.Org, in.PostID)
	if errors.Is(perr, errNotFound) || errors.Is(perr, errProviderNotConfigured) {
		return nil // honest outcome already recorded on the post
	}
	return perr
}

// onScheduled handles one newly created or updated scheduled post.
func (sc *postScheduler) onScheduled(org, id string, scheduleAt int64) {
	if sc.enqueueDurable(org, id, scheduleAt) {
		return
	}
	sc.armNext()
}

// enqueueDurable enqueues ONE idempotent durable workflow for (org, postID, scheduleAt)
// when the embedded hanzoai/tasks engine is attached. Returns true if durable tasks
// owns delivery (even if the exact workflow ID was already enqueued).
func (sc *postScheduler) enqueueDurable(org, postID string, scheduleAt int64) bool {
	sc.mu.Lock()
	cli := sc.tasksCli
	stopped := sc.stopped
	sc.mu.Unlock()
	if stopped || cli == nil {
		return false
	}
	wfID := socialPublishWorkflowID(org, postID, scheduleAt)
	_, err := cli.ExecuteWorkflow(
		sc.ctx,
		tasksclient.StartWorkflowOptions{
			ID:        wfID,
			TaskQueue: socialTasksQueue,
		},
		socialPublishWFName,
		socialPublishInput{Org: org, PostID: postID, ScheduleAt: scheduleAt},
	)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "already") && !strings.Contains(msg, "duplicate") && sc.ctx.Err() == nil {
			sc.s.Log.Warn("social: enqueue durable publish workflow failed", "workflow_id", wfID, "err", err)
			return false
		}
	}
	return true
}

// rearmAll runs once at startup (and once when durable tasks attaches):
//   - If durable tasks is attached, idempotently enqueues a one-shot workflow
//     for every currently scheduled post.
//   - Otherwise, arms ONE exact time.AfterFunc wake timer to the earliest
//     upcoming scheduled_at (or dispatches immediately if already due).
func (sc *postScheduler) rearmAll() {
	sc.mu.Lock()
	hasTasks := sc.tasksCli != nil
	stopped := sc.stopped
	sc.mu.Unlock()
	if stopped || sc.ctx.Err() != nil {
		return
	}
	if hasTasks {
		rows, err := sc.s.State.store.ListAllScheduled(sc.ctx, schedulerBatch)
		if err != nil {
			if sc.ctx.Err() == nil {
				sc.s.Log.Warn("social: list scheduled posts for durable rearm failed", "err", err)
			}
			return
		}
		for _, r := range rows {
			sc.enqueueDurable(r.Org, r.ID, r.ScheduleAt)
		}
		return
	}
	sc.armNext()
}

// armNext queries the earliest scheduled_at ONCE and arms a single exact
// time.AfterFunc wake timer (zero timers when no scheduled posts exist).
func (sc *postScheduler) armNext() {
	sc.mu.Lock()
	if sc.stopped || sc.tasksCli != nil {
		if sc.timer != nil {
			sc.timer.Stop()
			sc.timer = nil
		}
		sc.mu.Unlock()
		return
	}
	sc.mu.Unlock()

	nextAt, hasScheduled, err := sc.s.State.store.NextScheduledAt(sc.ctx)
	if err != nil {
		if sc.ctx.Err() == nil {
			sc.s.Log.Warn("social: next scheduled query failed", "err", err)
		}
		return
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.stopped || sc.tasksCli != nil {
		return
	}
	if sc.timer != nil {
		sc.timer.Stop()
		sc.timer = nil
	}
	if !hasScheduled {
		return // zero scheduled posts: zero timers, zero idle work
	}
	wait := time.Until(time.Unix(nextAt, 0))
	if wait < 0 {
		wait = 0
	}
	sc.timer = time.AfterFunc(wait, func() {
		sc.fire()
	})
}

// fire runs when the single exact AfterFunc wake timer expires. It publishes
// all currently due posts once and re-arms the single timer strictly for the
// next future scheduled_at (if any).
func (sc *postScheduler) fire() {
	sc.mu.Lock()
	if sc.stopped || sc.tasksCli != nil {
		sc.mu.Unlock()
		return
	}
	sc.wg.Add(1)
	sc.mu.Unlock()
	defer sc.wg.Done()

	lead := sc.s.Coord.Lead(schedulerLoop)
	ran := 0
	_ = lead.Do(sc.ctx, func(context.Context) {
		ran = sweepDueCount(sc.s)
	})

	// Check what remains scheduled: if a future post exists, arm one exact
	// timer for it; if >schedulerBatch due posts remain and this replica led
	// and drained a full batch, drain the next batch; never spin or poll.
	nextAt, hasScheduled, err := sc.s.State.store.NextScheduledAt(sc.ctx)
	if err != nil || !hasScheduled {
		return
	}
	wait := time.Until(time.Unix(nextAt, 0))
	if wait <= 0 {
		if ran < schedulerBatch {
			return // standby replica or no progress — do not spin; wait for next event
		}
		wait = 0
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.stopped || sc.tasksCli != nil {
		return
	}
	if sc.timer != nil {
		sc.timer.Stop()
	}
	sc.timer = time.AfterFunc(wait, func() {
		sc.fire()
	})
}

// stop cancels the scheduler, stops any active single-shot timer and durable
// tasks worker, and waits for in-flight dispatches to complete so Shutdown
// never closes the store out from under a running publish.
func (sc *postScheduler) stop() {
	sc.s.State.store.setOnScheduled(nil)
	sc.mu.Lock()
	sc.stopped = true
	if sc.timer != nil {
		sc.timer.Stop()
		sc.timer = nil
	}
	unsub := sc.unsub
	sc.unsub = nil
	w := sc.tasksWork
	cli := sc.tasksCli
	sc.tasksWork = nil
	sc.tasksCli = nil
	sc.mu.Unlock()

	if unsub != nil {
		unsub()
	}
	sc.cancel()
	sc.wg.Wait()

	// Check again in case attachTasks raced right before cancel.
	sc.mu.Lock()
	if w == nil {
		w = sc.tasksWork
		sc.tasksWork = nil
	}
	if cli == nil {
		cli = sc.tasksCli
		sc.tasksCli = nil
	}
	sc.mu.Unlock()
	if w != nil {
		w.Stop()
	}
	if cli != nil {
		cli.Close()
	}
}

// sweepDue publishes every due scheduled post (across orgs), one at a time, through the
// org-scoped publish path. A single post's failure never aborts the sweep — it is
// recorded on that post (publishPost) and the sweep moves on. A failed post drops out of
// 'scheduled', so it is never re-swept in a loop (a user retries it explicitly). Each
// post is fenced before it is published: a sweep that outlives this process's hold on
// the scheduler stops before its next post.
func sweepDue(s *cloud.Service[state]) {
	_ = sweepDueCount(s)
}

func sweepDueCount(s *cloud.Service[state]) int {
	lead := s.Coord.Lead(schedulerLoop)
	if err := recoverStale(s); err != nil {
		s.Log.Error("social scheduler: recover interrupted publishes failed", "err", err)
	}
	due, err := s.State.store.DueScheduled(context.Background(), time.Now().Unix(), schedulerBatch)
	if err != nil {
		s.Log.Error("social scheduler: due query failed", "err", err)
		return 0
	}
	if len(due) == 0 {
		return 0
	}
	published, failed := 0, 0
	for _, d := range due {
		if lead.Hold(context.Background()) != nil {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
		post, perr := publishPost(ctx, s, d.Org, d.ID)
		cancel()
		if perr == nil && post.Status == statusPublished {
			published++
			continue
		}
		failed++ // not-configured / provider failure / vanished — recorded on the post
	}
	s.Log.Info("social scheduler sweep", "due", len(due), "published", published, "failed", failed)
	return len(due)
}

// recoverStale fails the posts a process that is gone left 'publishing'. It runs at
// mount and before due-post sweeps: a replica that dies mid-publish is found within
// publishStale, and not only by the next start.
func recoverStale(s *cloud.Service[state]) error {
	n, err := s.State.store.RecoverStuckPublishing(context.Background(), time.Now().Unix(), int64(publishStale.Seconds()))
	if err == nil && n > 0 {
		s.Log.Warn("social: reset interrupted publishes to failed", "count", n)
	}
	return err
}
