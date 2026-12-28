package platform

// forge_queue.go — durable pending queue for deferred Factory workflow jobs.
//
// When a Factory workflow_job delivery arrives while the cluster has no room,
// the webhook receiver answers 202 Accepted and the Factory never redelivers.
// Holding deferred jobs here (in memory and persisted in Coord KV when shared)
// lets the queue loop launch them as soon as capacity frees, while in_progress
// or completed deliveries evict them across any replica.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const (
	// pendingForgeMax caps how many deferred Factory jobs are held at once.
	pendingForgeMax = 256
	// pendingForgeTTL bounds how long a deferred Factory job waits: the same
	// three-hour deadline a running job holds (runnerDeadline).
	pendingForgeTTL = time.Duration(runnerDeadline) * time.Second
	// pendingForgeKVNamespace and pendingForgeKVKey name the shared Coord KV
	// snapshot of deferred Factory jobs across restarts and leader handovers.
	pendingForgeKVNamespace = "platform"
	pendingForgeKVKey       = "forge-pending"
	// runnerEvictSubject asks the queue lease holder to drop a pending Factory
	// job immediately when another replica sees in_progress or completed.
	runnerEvictSubject = "platform:runner:evict"
)

type pendingForgeJob struct {
	Event    cloud.JobEvent `json:"event"`
	QueuedAt time.Time      `json:"queued_at"`
}

type pendingForgeEntry struct {
	key string
	job pendingForgeJob
}

// forgeQueue holds Factory jobs deferred for capacity until drain launches
// them, their job begins/finishes on the Factory, or they expire.
type forgeQueue struct {
	mu          sync.Mutex
	items       map[string]pendingForgeJob
	loaded      bool
	loadedRound uint64
}

func pendingForgeKey(ev cloud.JobEvent) string {
	return ev.Provider + "/" + ev.Repo + "/" + strconv.FormatInt(ev.ID, 10) + "/" + strconv.Itoa(ev.Try)
}

func forgeDoneKey(repo string, id int64) string {
	return repo + "/" + strconv.FormatInt(id, 10)
}

func pendingForgeValues(s *cloud.Service[state]) *coord.Values {
	if s == nil || s.Coord == nil {
		return nil
	}
	return s.Coord.Values(pendingForgeKVNamespace)
}

func cloneJobEvent(ev cloud.JobEvent) cloud.JobEvent {
	ev.Labels = slices.Clone(ev.Labels)
	ev.Token = "" // Factory jobs never carry credentials
	return ev
}

// loadLocked hydrates q.items from shared Coord KV on first access or after a
// queueLease handover so a new leader sees deferred jobs recorded by the prior
// holder. Caller holds q.mu.
func (q *forgeQueue) loadLocked(s *cloud.Service[state], ctx context.Context) {
	if q.items == nil {
		q.items = map[string]pendingForgeJob{}
	}
	vals := pendingForgeValues(s)
	if vals == nil {
		q.loaded = true
		return
	}
	round := s.Coord.Lead(queueLease).Round()
	if q.loaded && (round == 0 || round == q.loadedRound) {
		return
	}
	raw, ok, err := vals.Get(ctx, pendingForgeKVKey)
	if err != nil {
		if s != nil && s.Log != nil {
			s.Log.Warn("forge queue: read persisted pending jobs", "err", err)
		}
		return
	}
	var stored map[string]pendingForgeJob
	if ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &stored); err != nil {
			if s != nil && s.Log != nil {
				s.Log.Warn("forge queue: decode persisted pending jobs", "err", err)
			}
			return
		}
	}
	if q.loaded && round > 0 && round != q.loadedRound {
		if stored == nil {
			stored = map[string]pendingForgeJob{}
		}
		q.items = stored
	} else {
		for k, v := range stored {
			if _, exists := q.items[k]; !exists {
				q.items[k] = v
			}
		}
	}
	q.loaded = true
	q.loadedRound = round
}

// saveLocked persists the leader's snapshot. A completion can reach a replica
// whose copy predates newer admissions. It may evict locally and notify the
// leader, but only the leader may replace the shared queue. Caller holds q.mu.
func (q *forgeQueue) saveLocked(s *cloud.Service[state], ctx context.Context) {
	vals := pendingForgeValues(s)
	if vals == nil {
		return
	}
	raw, err := json.Marshal(q.items)
	if err != nil {
		return
	}
	if s.Coord.Lead(queueLease).Hold(ctx) != nil {
		return
	}
	if err := vals.Set(ctx, pendingForgeKVKey, raw, pendingForgeTTL); err != nil && s.Log != nil {
		s.Log.Warn("forge queue: persist pending jobs", "err", err)
	}
}

// pruneLocked removes expired jobs and jobs marked in_progress/completed in
// Coord's shared mark set. Returns true if anything was removed. Caller holds q.mu.
func (q *forgeQueue) pruneLocked(s *cloud.Service[state], ctx context.Context, now time.Time) bool {
	changed := false
	var done map[string]time.Time
	if s != nil && s.Coord != nil && len(q.items) > 0 {
		done = s.Coord.Marked(ctx, cloud.ForgeJobDoneMarks, pendingForgeTTL)
	}
	for k, e := range q.items {
		if now.Sub(e.QueuedAt) >= pendingForgeTTL {
			delete(q.items, k)
			changed = true
			continue
		}
		if _, isDone := done[forgeDoneKey(e.Event.Repo, e.Event.ID)]; isDone {
			delete(q.items, k)
			changed = true
		}
	}
	return changed
}

// enqueue records a deferred Factory job for retry on a later drain pass.
func (q *forgeQueue) enqueue(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent) {
	q.enqueueAt(s, ctx, ev, time.Now())
}

func (q *forgeQueue) enqueueAt(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.loadLocked(s, ctx)
	q.pruneLocked(s, ctx, now)
	if s != nil && s.Coord != nil {
		done := s.Coord.Marked(ctx, cloud.ForgeJobDoneMarks, pendingForgeTTL)
		if _, isDone := done[forgeDoneKey(ev.Repo, ev.ID)]; isDone {
			return
		}
	}
	key := pendingForgeKey(ev)
	queuedAt := now
	if cur, exists := q.items[key]; exists {
		queuedAt = cur.QueuedAt
	}
	q.items[key] = pendingForgeJob{Event: cloneJobEvent(ev), QueuedAt: queuedAt}
	for len(q.items) > pendingForgeMax {
		var oldestKey string
		var oldestAt time.Time
		first := true
		for k, e := range q.items {
			if first || e.QueuedAt.Before(oldestAt) || (e.QueuedAt.Equal(oldestAt) && k < oldestKey) {
				oldestKey, oldestAt, first = k, e.QueuedAt, false
			}
		}
		delete(q.items, oldestKey)
	}
	q.saveLocked(s, ctx)
}

// remove drops one pending job by exact key.
func (q *forgeQueue) remove(s *cloud.Service[state], ctx context.Context, key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.loadLocked(s, ctx)
	if _, ok := q.items[key]; !ok {
		return
	}
	delete(q.items, key)
	q.saveLocked(s, ctx)
}

// evict drops every pending entry matching repo and job id.
func (q *forgeQueue) evict(s *cloud.Service[state], ctx context.Context, repo string, id int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.loadLocked(s, ctx)
	changed := false
	for k, e := range q.items {
		if e.Event.Repo == repo && e.Event.ID == id {
			delete(q.items, k)
			changed = true
		}
	}
	if changed {
		q.saveLocked(s, ctx)
	}
}

// snapshot returns all live pending jobs oldest first after pruning expired and
// done-marked entries.
func (q *forgeQueue) snapshot(s *cloud.Service[state], ctx context.Context, now time.Time) []pendingForgeEntry {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.loadLocked(s, ctx)
	if q.pruneLocked(s, ctx, now) {
		q.saveLocked(s, ctx)
	}
	out := make([]pendingForgeEntry, 0, len(q.items))
	for k, e := range q.items {
		out = append(out, pendingForgeEntry{key: k, job: e})
	}
	slices.SortFunc(out, func(a, b pendingForgeEntry) int {
		if c := a.job.QueuedAt.Compare(b.job.QueuedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	return out
}

func (q *forgeQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// evictPendingForgeJob removes a Factory job that transitioned to in_progress
// or completed from local state, marks it done in shared Coord KV, and notifies
// the queue lease holder when this replica is not the leader.
func evictPendingForgeJob(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent) {
	if s == nil || ev.Repo == "" || ev.ID <= 0 {
		return
	}
	retireJob(s, ctx, ev)
	if s.Coord != nil {
		s.Coord.Mark(ctx, cloud.ForgeJobDoneMarks, forgeDoneKey(ev.Repo, ev.ID), pendingForgeTTL)
		if s.Coord.Lead(queueLease).Hold(ctx) != nil {
			if body, err := json.Marshal(ev); err == nil {
				_, _, _ = s.Coord.Call(ctx, runnerEvictSubject, body)
			}
		}
	}
}

// Claims and completions can release capacity. Coalesce bursts and let
// admission check the actual node and quota before starting another job.
func retireJob(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent) {
	s.State.pending.evict(s, ctx, ev.Repo, ev.ID)
	if s.State.pending.len() > 0 {
		coord.Wake(s.State.queueWake)
	}
}

// drainForgePending launches up to free deferred Factory jobs, oldest first.
// Jobs that launch or hit permanent/already-exists outcomes are removed; jobs
// still waiting for cluster room stay queued for a later pass.
func drainForgePending(s *cloud.Service[state], ctx context.Context, free int) int {
	if free <= 0 {
		return 0
	}
	entries := s.State.pending.snapshot(s, ctx, time.Now())
	if len(entries) == 0 {
		return 0
	}
	launched := 0
	for _, entry := range entries {
		if launched >= free {
			break
		}
		name, err := launchLocal(s, ctx, entry.job.Event)
		switch {
		case err == nil:
			s.State.pending.remove(s, ctx, entry.key)
			launched++
			s.Log.Info("runner queue: deferred forge job launched",
				"org", entry.job.Event.Org, "repo", entry.job.Event.Repo, "job", entry.job.Event.ID, "runner", name)
		case errors.Is(err, errElsewhere):
			return launched
		case errors.Is(err, cloud.ErrRunnerRefused), errors.Is(err, errNoNode), errors.Is(err, errOutgrown), apierrors.IsAlreadyExists(err):
			s.State.pending.remove(s, ctx, entry.key)
			s.Log.Info("runner queue: deferred forge job dropped",
				"org", entry.job.Event.Org, "repo", entry.job.Event.Repo, "job", entry.job.Event.ID, "err", err)
		case errors.Is(err, errTooManyRunners):
			// Still deferred for its lane or share; keep queued for a later pass.
		default:
			s.Log.Warn("runner queue: deferred forge job retry failed",
				"org", entry.job.Event.Org, "repo", entry.job.Event.Repo, "job", entry.job.Event.ID, "err", err)
		}
	}
	return launched
}
