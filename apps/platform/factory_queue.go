package platform

// forge_queue.go — durable pending queue for deferred Factory workflow jobs.
//
// When a Factory workflow_job delivery arrives while the cluster has no room,
// the webhook receiver answers 202 Accepted and the Factory never redelivers.
// Holding deferred jobs here (in memory and persisted in Coord KV when shared)
// lets a capacity event launch them as soon as a slot frees, while in_progress
// or completed deliveries evict them across any replica.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const (
	// pendingForgeMax caps how many deferred Factory jobs are held at once.
	// Sized for multi-repo release waves (400+ runnable jobs across repos).
	pendingForgeMax = 1024
	// pendingForgeTTL bounds how long a deferred Factory job waits: the same
	// three-hour deadline a running job holds (runnerDeadline).
	pendingForgeTTL = time.Duration(runnerDeadline) * time.Second
	// pendingForgeKVNamespace and pendingForgeKVKey name the shared Coord KV
	// snapshot of deferred Factory jobs across restarts and leader handovers.
	pendingForgeKVNamespace = "platform"
	pendingForgeKVKey       = "forge-pending"
	// servedForgeKVKey names when each pool last launched a runner.
	servedForgeKVKey = "forge-served"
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
	attempts    map[string]map[string]struct{} // repo/job → pending attempt keys
	pools       map[string][]string            // ordered job keys per workload
	heads       []string                       // oldest key of each pool, longest unserved pool first
	served      map[string]time.Time           // pool → its last launch
	loaded      bool
	loadedRound uint64
}

func pendingForgeKey(ev cloud.JobEvent) string {
	provider := ev.Provider
	if forgeProvider(provider) {
		provider = "factory"
	}
	return provider + "/" + ev.Repo + "/" + strconv.FormatInt(ev.ID, 10) + "/" + strconv.Itoa(ev.Try)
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
func (q *forgeQueue) loadLocked(s *cloud.Service[state], ctx context.Context) error {
	if q.items == nil {
		q.items = map[string]pendingForgeJob{}
		q.attempts = map[string]map[string]struct{}{}
		q.pools = map[string][]string{}
	}
	vals := pendingForgeValues(s)
	if vals == nil {
		if s != nil && s.Coord != nil && s.Coord.Shared() {
			return coord.ErrNoValues
		}
		q.loaded = true
		return nil
	}
	round := s.Coord.Lead(queueLease).Round()
	if q.loaded && (round == 0 || round == q.loadedRound) {
		return nil
	}
	raw, ok, err := vals.Get(ctx, pendingForgeKVKey)
	if err != nil {
		if s != nil && s.Log != nil {
			s.Log.Warn("factory queue: read persisted pending jobs", "err", err)
		}
		return err
	}
	var stored map[string]pendingForgeJob
	if ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &stored); err != nil {
			if s != nil && s.Log != nil {
				s.Log.Warn("factory queue: decode persisted pending jobs", "err", err)
			}
			return err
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
	q.attempts = map[string]map[string]struct{}{}
	q.pools = map[string][]string{}
	q.heads = nil
	q.loadServedLocked(s, vals, ctx)
	for key := range q.items {
		q.indexLocked(key, true)
	}
	q.loaded = true
	q.loadedRound = round
	return nil
}

// saveLocked persists the leader's snapshot. A completion can reach a replica
// whose copy predates newer admissions. It may evict locally and notify the
// leader, but only the leader may replace the shared queue. Caller holds q.mu.
func (q *forgeQueue) saveLocked(s *cloud.Service[state], ctx context.Context) error {
	vals := pendingForgeValues(s)
	if vals == nil {
		return nil // standalone queue
	}
	raw, err := json.Marshal(q.items)
	if err != nil {
		return err
	}
	lead := s.Coord.Lead(queueLease)
	if lead.Hold(ctx) != nil || lead.Round() != q.loadedRound {
		return coord.ErrNotHeld
	}
	err = vals.Set(ctx, pendingForgeKVKey, raw, pendingForgeTTL)
	if err != nil && s.Log != nil {
		s.Log.Warn("factory queue: persist pending jobs", "err", err)
	}
	return err
}

// ready includes persisted work on first use and after a leadership change.
func (q *forgeQueue) ready(s *cloud.Service[state], ctx context.Context) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.loadLocked(s, ctx) == nil && len(q.heads) != 0
}

// A full cluster never reaches next. Retire expired work before reading
// capacity so a permanently blocked entry cannot keep retrying forever.
func (q *forgeQueue) readyToDrain(s *cloud.Service[state], ctx context.Context) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.loadLocked(s, ctx); err != nil {
		return false, err
	}
	if q.expireLocked(time.Now()) {
		if err := q.saveLocked(s, ctx); err != nil {
			return false, err
		}
	}
	return len(q.heads) != 0, nil
}

func (q *forgeQueue) expireLocked(now time.Time) bool {
	before := len(q.items)
	for _, head := range slices.Clone(q.heads) {
		pool := forgeRepoPool(q.items[head].Event)
		for keys := q.pools[pool]; len(keys) > 0 && now.Sub(q.items[keys[0]].QueuedAt) >= pendingForgeTTL; keys = q.pools[pool] {
			q.indexLocked(keys[0], false)
		}
	}
	return len(q.items) != before
}

func forgePool(ev cloud.JobEvent) string {
	return ev.Org + "/" + workload(ev.Provider, ev.Repo, ev.Labels)
}

// forgeRepoPool partitions the pending queue per repository within a capacity
// pool so a repo that pushes frequently cannot starve another repo sharing the
// same runner workload, while blocked capacity still skips the whole forgePool.
func forgeRepoPool(ev cloud.JobEvent) string {
	return forgePool(ev) + "/" + strings.ToLower(ev.Repo)
}

func (q *forgeQueue) compare(a, b string) int {
	if c := q.items[a].QueuedAt.Compare(q.items[b].QueuedAt); c != 0 {
		return c
	}
	return cmp.Compare(a, b)
}

// compareHeads puts the pool that has gone longest without a launch first, and
// pools never launched before that. A newer push replaces a waiting job with a
// younger one, so ordering pools by the age of their jobs would send a
// repository to the back at every push and never build it.
func (q *forgeQueue) compareHeads(a, b string) int {
	if c := q.served[forgeRepoPool(q.items[a].Event)].Compare(q.served[forgeRepoPool(q.items[b].Event)]); c != 0 {
		return c
	}
	return q.compare(a, b)
}

// Keep only the first job of each pool eligible. A blocked pool therefore
// costs one admission attempt regardless of its backlog.
func (q *forgeQueue) indexLocked(key string, add bool) {
	ev := q.items[key].Event
	id := forgeDoneKey(ev.Repo, ev.ID)
	pool := forgeRepoPool(ev)
	keys := q.pools[pool]
	i, _ := slices.BinarySearchFunc(keys, key, q.compare)
	if i == 0 && len(keys) != 0 {
		j, _ := slices.BinarySearchFunc(q.heads, keys[0], q.compareHeads)
		q.heads = slices.Delete(q.heads, j, j+1)
	}
	if add {
		if q.attempts[id] == nil {
			q.attempts[id] = make(map[string]struct{})
		}
		q.attempts[id][key] = struct{}{}
		keys = slices.Insert(keys, i, key)
	} else {
		delete(q.attempts[id], key)
		if len(q.attempts[id]) == 0 {
			delete(q.attempts, id)
		}
		keys = slices.Delete(keys, i, i+1)
		delete(q.items, key)
	}
	if len(keys) == 0 {
		delete(q.pools, pool)
		return
	}
	q.pools[pool] = keys
	if i == 0 {
		j, _ := slices.BinarySearchFunc(q.heads, keys[0], q.compareHeads)
		q.heads = slices.Insert(q.heads, j, keys[0])
	}
}

func forgeJobDone(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent) (bool, error) {
	if s == nil || s.Coord == nil {
		return false, nil
	}
	return s.Coord.HasMark(ctx, cloud.ForgeJobDoneMarks, forgeDoneKey(ev.Repo, ev.ID), pendingForgeTTL)
}

// A Factory delivery may acknowledge deferral only after admission succeeds.
func (q *forgeQueue) enqueue(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent) error {
	return q.enqueueAt(s, ctx, ev, time.Now())
}

func (q *forgeQueue) enqueueAt(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent, now time.Time) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if s != nil && s.Coord != nil {
		if err := s.Coord.Err(); err != nil {
			return err
		}
		if err := s.Coord.Lead(queueLease).Hold(ctx); err != nil {
			return err
		}
	}
	if err := q.loadLocked(s, ctx); err != nil {
		return err
	}
	// A duplicate delivery needs no shared reads.
	key := pendingForgeKey(ev)
	if job, ok := q.items[key]; ok && now.Sub(job.QueuedAt) < pendingForgeTTL {
		return nil
	}
	if done, err := forgeJobDone(s, ctx, ev); err != nil {
		return err
	} else if done {
		return errors.New("Factory job already claimed or completed")
	}
	q.expireLocked(now)
	if len(q.items) >= pendingForgeMax {
		return errors.New("Factory runner queue full")
	}
	q.items[key] = pendingForgeJob{Event: cloneJobEvent(ev), QueuedAt: now}
	q.indexLocked(key, true)
	if err := q.saveLocked(s, ctx); err != nil {
		q.indexLocked(key, false)
		return err
	}
	if s != nil {
		coord.Wake(s.State.queueWake)
	}
	return nil
}

// loadServedLocked reads when each pool last launched. An unreadable record
// costs the order between pools and no job. Caller holds q.mu.
func (q *forgeQueue) loadServedLocked(s *cloud.Service[state], vals *coord.Values, ctx context.Context) {
	raw, ok, err := vals.Get(ctx, servedForgeKVKey)
	if err == nil && ok {
		var served map[string]time.Time
		if err = json.Unmarshal(raw, &served); err == nil {
			q.served = served
		}
	}
	if err != nil && s.Log != nil {
		s.Log.Warn("factory queue: read last launches", "err", err)
	}
}

// launch records that ev's pool was served at now and drops ev from the queue.
// The replica that admits runners holds the queue lease, so it alone writes.
func (q *forgeQueue) launch(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.loadLocked(s, ctx) != nil {
		return
	}
	// A launch older than any job can wait orders nothing.
	maps.DeleteFunc(q.served, func(_ string, at time.Time) bool { return now.Sub(at) >= pendingForgeTTL })
	if q.served == nil {
		q.served = map[string]time.Time{}
	}
	q.served[forgeRepoPool(ev)] = now
	slices.SortFunc(q.heads, q.compareHeads)
	if key := pendingForgeKey(ev); q.items[key].Event.ID != 0 {
		q.indexLocked(key, false)
		q.saveLocked(s, ctx)
	}
	if vals := pendingForgeValues(s); vals != nil {
		raw, err := json.Marshal(q.served)
		if err == nil {
			err = vals.Set(ctx, servedForgeKVKey, raw, pendingForgeTTL)
		}
		if err != nil && s.Log != nil {
			s.Log.Warn("factory queue: persist last launches", "err", err)
		}
	}
}

// remove drops one pending job by exact key.
func (q *forgeQueue) remove(s *cloud.Service[state], ctx context.Context, key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.loadLocked(s, ctx) != nil {
		return
	}
	if _, ok := q.items[key]; ok {
		q.indexLocked(key, false)
		q.saveLocked(s, ctx)
	}
}

// evict drops every pending entry matching repo and job id.
func (q *forgeQueue) evict(s *cloud.Service[state], ctx context.Context, repo string, id int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.loadLocked(s, ctx) != nil {
		return
	}
	keys := q.attempts[forgeDoneKey(repo, id)]
	if len(keys) == 0 {
		return
	}
	for key := range keys {
		q.indexLocked(key, false)
	}
	q.saveLocked(s, ctx)
}

// next reads the live index between launches so that a cancellation received
// while another pool is starting takes effect before the next admission.
func (q *forgeQueue) next(s *cloud.Service[state], ctx context.Context, blocked map[string]bool) (pendingForgeEntry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	changed := false
	defer func() {
		if changed {
			q.saveLocked(s, ctx)
		}
	}()
	for i := 0; i < len(q.heads); {
		key := q.heads[i]
		job := q.items[key]
		if blocked[forgePool(job.Event)] {
			i++
			continue
		}
		retire := now.Sub(job.QueuedAt) >= pendingForgeTTL
		if !retire {
			var err error
			retire, err = forgeJobDone(s, ctx, job.Event)
			if err != nil {
				return pendingForgeEntry{}, false
			}
		}
		if retire {
			q.indexLocked(key, false)
			changed = true
			continue
		}
		return pendingForgeEntry{key: key, job: job}, true
	}
	return pendingForgeEntry{}, false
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
	if s.Coord != nil {
		s.Coord.Mark(ctx, cloud.ForgeJobDoneMarks, forgeDoneKey(ev.Repo, ev.ID), pendingForgeTTL)
	}
	retireJob(s, ctx, ev)
	if s.Coord != nil {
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

// drainForgePending launches up to free deferred Factory jobs, the longest
// unserved pool first and each pool's oldest job first.
// Jobs that launch or hit permanent/already-exists outcomes are removed; jobs
// still waiting for cluster room stay queued for a later pass.
func drainForgePending(s *cloud.Service[state], ctx context.Context, free int) int {
	q := &s.State.pending
	if free <= 0 || !q.ready(s, ctx) {
		return 0
	}
	blocked := make(map[string]bool)
	launched := 0
	for launched < free && ctx.Err() == nil {
		entry, ok := q.next(s, ctx, blocked)
		if !ok {
			break
		}
		name, err := launchLocal(s, ctx, entry.job.Event)
		switch {
		case err == nil: // launchLocal removed the entry
			launched++
			s.Log.Info("runner queue: deferred Factory job launched",
				"org", entry.job.Event.Org, "repo", entry.job.Event.Repo, "job", entry.job.Event.ID, "runner", name)
		case errors.Is(err, errElsewhere):
			return launched
		case errors.Is(err, errRunnerSettings):
			s.Log.Warn("runner queue: cannot read platform settings", "err", err)
			return launched
		case errors.Is(err, cloud.ErrRunnerRefused), apierrors.IsAlreadyExists(err):
			q.remove(s, ctx, entry.key)
			s.Log.Info("runner queue: deferred Factory job dropped",
				"org", entry.job.Event.Org, "repo", entry.job.Event.Repo, "job", entry.job.Event.ID, "err", err)
		default:
			blocked[forgePool(entry.job.Event)] = true
			if errors.Is(err, errTooManyRunners) {
				continue
			}
			s.Log.Warn("runner queue: deferred Factory job retry failed",
				"org", entry.job.Event.Org, "repo", entry.job.Event.Repo, "job", entry.job.Event.ID, "err", err)
		}
	}
	return launched
}
