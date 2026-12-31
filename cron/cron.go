// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/env"

	"hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	tasksworker "hanzo.ai/tasks/pkg/sdk/worker"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
)

const (
	// taskQueue is this workflow family's own queue (<service>-<purpose>).
	taskQueue = "cloud-cron"
	// backupTaskQueue is the dedicated single-flight queue for backup and
	// disk/S3 maintenance schedules so no two backups can ever compete.
	backupTaskQueue = "cloud-backup"
	// overlapPolicySkip is the overlap policy enforced for all cron schedules:
	// an active run for the same schedule skips overlapping fires/triggers.
	overlapPolicySkip = "SKIP"
	// namespace is the tasks namespace platform cron lives in, inside the
	// CRON_ORG shard.
	namespace = "default"
	// idPrefix marks the schedules this package owns. Reconcile only ever
	// touches ids under the prefix, so it can never delete anything a user
	// or another subsystem registered.
	idPrefix = "cron-"
	// reconcileID is the self-schedule that keeps entries in sync with git.
	reconcileID = idPrefix + "reconcile"
	// reconcileEvery is the reconcile cadence — the worst-case delay for a
	// ConfigMap add/remove/schedule-change to take effect.
	reconcileEvery = "*/5 * * * *"
	// engineWait bounds how long Mount's background starter waits for
	// cloud.EmbeddedTasks (wired after UseAll) before giving up.
	engineWait = 5 * time.Minute
)

// org resolves the org shard platform cron lives in. Default "hanzo": the
// admin org of the one multi-brand cloud deployment (white-label hosts are
// hostnames of it, not separate clouds).
func org() string {
	if v := env.Or("CRON_ORG", ""); v != "" {
		return v
	}
	return "hanzo"
}

var (
	cronMu       sync.Mutex
	cronCancel   context.CancelFunc
	cronDone     chan struct{}
	cronWorker   tasksworker.Worker
	backupWorker tasksworker.Worker
	cronClient   tasksclient.Client
	backupClient tasksclient.Client
)

// Mount registers the durable platform cron. The engine is wired after
// UseAll (durable.go), so the actual start happens in a bounded event-driven
// wait; until then nothing is scheduled. Fail-soft: no engine or no k8s API
// leaves the subsystem idle (ConfigMap-less environments simply have zero
// entries), never blocks boot.
func Use(app cloud.Router, deps cloud.Deps) error {
	log := luxlog.Default().New("subsystem", "cron")
	lead = coord.Default().Lead("cron")
	_ = Shutdown(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cronMu.Lock()
	cronCancel = cancel
	cronDone = done
	cronMu.Unlock()
	go func() {
		defer close(done)
		start(ctx, log)
	}()
	return nil
}

// Shutdown cancels any pending engine wait and stops the durable cron worker
// and client cleanly so no goroutines leak across host restarts or tests.
func Shutdown(ctx context.Context) error {
	cronMu.Lock()
	cancel := cronCancel
	done := cronDone
	w := cronWorker
	bw := backupWorker
	cli := cronClient
	bcli := backupClient
	cronCancel = nil
	cronDone = nil
	cronWorker = nil
	backupWorker = nil
	cronClient = nil
	backupClient = nil
	cronMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	// Re-check in case start() installed the worker just before ctx cancellation.
	cronMu.Lock()
	if w == nil {
		w = cronWorker
		cronWorker = nil
	}
	if bw == nil {
		bw = backupWorker
		backupWorker = nil
	}
	if cli == nil {
		cli = cronClient
		cronClient = nil
	}
	if bcli == nil {
		bcli = backupClient
		backupClient = nil
	}
	cronMu.Unlock()
	if bw != nil {
		bw.Stop()
	}
	if w != nil {
		w.Stop()
	}
	if bcli != nil {
		bcli.Close()
	}
	if cli != nil {
		cli.Close()
	}
	return nil
}

// lead is the right to act on a firing. Every pod's engine holds the schedules and
// fires them; only the pod holding this runs the job or sends the poke, so an entry
// acts once however many pods run.
var lead *coord.Leader

// start waits for the shared engine, then wires the ONE cron plane:
// namespace registration, the worker, one inline reconcile (boot
// convergence), and the reconcile self-schedule.
func start(ctx context.Context, log luxlog.Logger) {
	eng := waitEngine(ctx)
	if eng == nil {
		if ctx.Err() == nil {
			log.Warn("tasks engine never became ready — platform cron idle", "waited", engineWait)
		}
		return
	}
	view := eng.View(tasksengine.Org(org()))
	if err := view.RegisterNamespace(tasksengine.Namespace{
		NamespaceInfo: tasksengine.NamespaceInfo{Name: namespace},
	}); err != nil {
		log.Error("cron: register namespace", "err", err)
		return
	}

	cli, err := tasksclient.Dial(tasksclient.Options{
		Address:   eng.Address(),
		Namespace: namespace,
	})
	if err != nil {
		log.Error("cron: dial engine", "err", err)
		return
	}
	// Each worker needs its own tasksclient.Client because server-push delivery
	// binds one OnWorkflowTask/OnActivityTask callback per client transport.
	bcli, err := tasksclient.Dial(tasksclient.Options{
		Address:   eng.Address(),
		Namespace: namespace,
	})
	if err != nil {
		cli.Close()
		log.Error("cron: dial engine (backup worker)", "err", err)
		return
	}
	k := defaultKube()
	setWiring(k, log, steady)
	cronMu.Lock()
	if ctx.Err() != nil {
		cronMu.Unlock()
		bcli.Close()
		cli.Close()
		return
	}
	cronClient = cli
	backupClient = bcli
	cronMu.Unlock()
	// Publish what the engine believes about its own schedules, and ship it: this
	// child's registry is gathered by nothing else. It starts as soon as the worker
	// does, so no later boot step that fails or blocks can leave the schedules
	// running with no record of them leaving the process.
	publishScheduleMetrics(view)
	host.PushMetrics(ctx, log, "flow")

	if err := reconcile(ctx, view, k, log); err != nil {
		log.Warn("cron: boot reconcile", "err", err)
	}
	logSchedules(view, log)
	if err := upsertSchedule(view, tasksengine.Schedule{
		ScheduleId: reconcileID,
		Namespace:  namespace,
		Spec:       tasksengine.ScheduleSpec{CronString: []string{reconcileEvery}},
		Action: tasksengine.ScheduleAction{
			WorkflowType: tasksengine.TypeRef{Name: "ReconcileWorkflow"},
			TaskQueue:    taskQueue,
		},
	}); err != nil {
		log.Error("cron: reconcile self-schedule", "err", err)
		return
	}
	log.Info("platform cron live on the durable tasks engine",
		"org", org(), "namespace", namespace, "queue", taskQueue, "reconcile", reconcileEvery)
	// Start the cloud-cron worker on every replica so manual triggers
	// (/v1/workflow/schedules/:id/trigger, /v1/admin/workflow/backup/:name/run) and
	// Postgres-deduplicated schedule fires execute immediately on whichever
	// replica owns the run instead of stranding on non-leader pods.
	runLeaderWorker(ctx, cli, bcli, nil, log)
}

// workerSyncInterval is how often a replica reconciles its cron worker against
// loop leadership. Swappable in tests.
var workerSyncInterval = time.Second

func newCronWorker(cli tasksclient.Client) tasksworker.Worker {
	w := tasksworker.New(cli, taskQueue, tasksworker.Options{})
	w.RegisterWorkflow(PokeWorkflow)
	w.RegisterWorkflow(JobWorkflow)
	w.RegisterWorkflow(TaskWorkflow)
	w.RegisterWorkflow(ReconcileWorkflow)
	w.RegisterWorkflow(CronHTTPWorkflow)
	w.RegisterWorkflow(CronOnceWorkflow)
	w.RegisterActivity(PokeActivity)
	w.RegisterActivity(RunJobActivity)
	w.RegisterActivity(RunTaskActivity)
	w.RegisterActivity(ReconcileActivity)
	w.RegisterActivity(CronHTTPActivity)
	return w
}

func newBackupWorker(cli tasksclient.Client) tasksworker.Worker {
	w := tasksworker.New(cli, backupTaskQueue, tasksworker.Options{
		MaxConcurrentActivityExecutionSize:     1,
		MaxConcurrentWorkflowTaskExecutionSize: 1,
		MaxConcurrentWorkflowTaskPollers:       1,
	})
	w.RegisterWorkflow(PokeWorkflow)
	w.RegisterWorkflow(JobWorkflow)
	w.RegisterWorkflow(TaskWorkflow)
	w.RegisterActivity(PokeActivity)
	w.RegisterActivity(RunJobActivity)
	w.RegisterActivity(RunTaskActivity)
	return w
}

// isSerialEntry reports whether e must be serialized on backupTaskQueue so
// no two backups or storage-maintenance jobs compete for disk/S3 I/O.
func isSerialEntry(e entry) bool {
	return e.Serial ||
		e.Backup != "" ||
		strings.HasSuffix(e.Name, "-backup") ||
		strings.HasPrefix(e.Name, "s3-clean-")
}

// queueFor returns the durable tasks queue owning e.
func queueFor(e entry) string {
	if isSerialEntry(e) {
		return backupTaskQueue
	}
	return taskQueue
}

// runLeaderWorker starts the cloud-cron and single-flight cloud-backup tasks
// workers ONLY while this process holds loop leadership (or when l == nil in
// standalone/multi-replica mode where platform activities self-fence via held)
// and stops them immediately on leadership loss or shutdown. Uses event-driven
// l.Do + l.OnAcquire rather than a 1-second polling ticker.
func runLeaderWorker(ctx context.Context, cli, bcli tasksclient.Client, l *coord.Leader, log luxlog.Logger) {
	runOnce := func(runCtx context.Context) {
		w := newCronWorker(cli)
		if err := w.Start(); err != nil {
			if log != nil {
				log.Error("cron: leader worker start", "err", err)
			}
			return
		}
		var bw tasksworker.Worker
		if bcli != nil {
			bw = newBackupWorker(bcli)
			if err := bw.Start(); err != nil {
				w.Stop()
				if log != nil {
					log.Error("cron: backup worker start", "err", err)
				}
				return
			}
		}
		cronMu.Lock()
		if runCtx.Err() != nil {
			cronMu.Unlock()
			if bw != nil {
				bw.Stop()
			}
			w.Stop()
			return
		}
		cronWorker = w
		backupWorker = bw
		cronMu.Unlock()
		if log != nil {
			log.Info("cron: acquired leadership — workers started",
				"queue", taskQueue, "backup_queue", backupTaskQueue)
		}
		<-runCtx.Done()
		cronMu.Lock()
		if cronWorker == w {
			cronWorker = nil
		}
		if bw != nil && backupWorker == bw {
			backupWorker = nil
		}
		cronMu.Unlock()
		if bw != nil {
			bw.Stop()
		}
		w.Stop()
		if log != nil && ctx.Err() == nil {
			log.Info("cron: workers stopped", "reason", "leadership lost")
		}
	}

	if l == nil {
		runOnce(ctx)
		return
	}

	acq := make(chan struct{}, 1)
	stopSub := l.OnAcquire(acq)
	defer stopSub()
	for {
		if ctx.Err() != nil {
			return
		}
		err := l.Do(ctx, runOnce)
		if err == nil || ctx.Err() != nil {
			continue
		}
		wait := workerSyncInterval
		if wait <= 0 {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-acq:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// waitEngine waits event-driven for the shared engine wired by serve.go after UseAll.
func waitEngine(ctx context.Context) *tasksengine.Embedded {
	waitCtx, cancel := context.WithTimeout(ctx, engineWait)
	defer cancel()
	return cloud.WaitEmbeddedTasks(waitCtx)
}

// reconcile converges the engine's cron-owned schedules onto the ConfigMap
// set: upsert entries whose spec drifted, delete entries whose ConfigMap is
// gone. Only ids under idPrefix (minus the reconcile self-schedule) are ever
// touched. Upserts are drift-gated: CreateSchedule rewrites CreateTime (the
// fire anchor), so rewriting an unchanged daily entry every reconcile would
// push its next fire forever into the future.
func reconcile(ctx context.Context, view tasksengine.View, k kube, log luxlog.Logger) error {
	entries, err := k.listEnabled(ctx)
	if err != nil {
		return fmt.Errorf("list cron configmaps: %w", err)
	}
	desired := make(map[string]tasksengine.Schedule, len(entries))
	for _, e := range entries {
		desired[idPrefix+e.Name] = scheduleFor(e)
	}

	existing, err := view.ListSchedules(namespace)
	if err != nil {
		return fmt.Errorf("list schedules: %w", err)
	}
	var registered, removed, unchanged int
	defer func() {
		log.Info("cron: reconciled", "entries", len(entries),
			"registered", registered, "removed", removed, "unchanged", unchanged)
	}()
	for _, s := range existing {
		if len(s.ScheduleId) < len(idPrefix) || s.ScheduleId[:len(idPrefix)] != idPrefix || s.ScheduleId == reconcileID {
			continue
		}
		want, ok := desired[s.ScheduleId]
		if !ok {
			if err := view.DeleteSchedule(namespace, s.ScheduleId); err != nil {
				log.Warn("cron: delete stale schedule", "id", s.ScheduleId, "err", err)
			} else {
				removed++
				log.Info("cron: schedule removed (configmap gone)", "id", s.ScheduleId)
			}
			continue
		}
		if !scheduleDrifted(s, want) {
			unchanged++
			delete(desired, s.ScheduleId)
			continue
		}
		// Preserve firing history across spec edits so changing a schedule's
		// cron expression never wipes ActionCount or UpdateTime (which backs
		// hanzo_cron_last_action_timestamp_seconds and BackupStale alerts).
		want.Info.ActionCount = s.Info.ActionCount
		want.Info.UpdateTime = s.Info.UpdateTime
		// A schedule somebody paused stays paused: an edit of its ConfigMap is not
		// a decision to turn it back on.
		want.State = s.State
		desired[s.ScheduleId] = want
	}
	for id, s := range desired {
		if err := view.CreateSchedule(s); err != nil {
			log.Warn("cron: upsert schedule", "id", id, "err", err)
			continue
		}
		registered++
		log.Info("cron: schedule registered", "id", id, "cron", s.Spec.CronString)
	}
	return nil
}

// logSchedules states, once at boot, every schedule this engine holds for the
// cron and what it believes about each: paused, fires so far, the last fire and
// the next. That is the engine's own record, which is otherwise readable only
// through the org-scoped Tasks surface.
func logSchedules(view tasksengine.View, log luxlog.Logger) {
	schedules, err := view.ListSchedules(namespace)
	if err != nil {
		log.Warn("cron: list schedules", "err", err)
		return
	}
	for _, s := range schedules {
		log.Info("cron: schedule", "id", s.ScheduleId, "cron", s.Spec.CronString,
			"queue", s.Action.TaskQueue, "overlap", overlapPolicySkip,
			"paused", s.State.Paused, "fires", s.Info.ActionCount,
			"last", s.Info.UpdateTime, "next", s.Info.NextActionTime)
	}
}

// scheduleFor maps a ConfigMap entry onto its engine schedule. The action
// input carries ONLY the entry name — the fire-time activity re-reads the
// ConfigMap, so payload edits apply without re-registration.
func scheduleFor(e entry) tasksengine.Schedule {
	wf := "JobWorkflow"
	switch e.Kind {
	case kindPoke:
		wf = "PokeWorkflow"
	case kindTask:
		wf = "TaskWorkflow"
	}
	return tasksengine.Schedule{
		ScheduleId: idPrefix + e.Name,
		Namespace:  namespace,
		Spec:       tasksengine.ScheduleSpec{CronString: []string{e.Schedule}},
		Action: tasksengine.ScheduleAction{
			WorkflowType: tasksengine.TypeRef{Name: wf},
			TaskQueue:    queueFor(e),
			Input:        []any{EntryInput{Name: e.Name}},
		},
	}
}

// scheduleDrifted reports whether the registered schedule no longer matches
// the desired spec/action (the only fields reconcile owns).
func scheduleDrifted(have, want tasksengine.Schedule) bool {
	if len(have.Spec.CronString) != 1 || have.Spec.CronString[0] != want.Spec.CronString[0] {
		return true
	}
	return have.Action.WorkflowType.Name != want.Action.WorkflowType.Name ||
		have.Action.TaskQueue != want.Action.TaskQueue
}

// upsertSchedule writes s only when absent or drifted (same anchor-reset
// rationale as reconcile), preserving prior firing history across spec edits.
func upsertSchedule(view tasksengine.View, s tasksengine.Schedule) error {
	if cur, ok, _ := view.DescribeSchedule(s.Namespace, s.ScheduleId); ok && cur != nil {
		if !scheduleDrifted(*cur, s) {
			return nil
		}
		s.Info.ActionCount = cur.Info.ActionCount
		s.Info.UpdateTime = cur.Info.UpdateTime
	}
	return view.CreateSchedule(s)
}
