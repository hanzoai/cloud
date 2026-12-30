package platform

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

const queueLease = "platform:queue"

func init() { coord.Fence(queueLease) }

// Keep one set of watches on the current lease holder. Losing the lease
// cancels the streams. Acquisition restores pending work even on a quiet cluster.
func whenLeader(ctx context.Context, s *cloud.Service[state], lease string, run func(context.Context)) {
	acquired := make(chan struct{}, 1)
	stop := s.Coord.Lead(lease).OnAcquire(acquired)
	defer stop()
	coord.RunAsLeader(ctx, s.Coord, lease, acquired, 0, run)
}

// observe follows the API server's resource version with zero resync. The
// informer reconnects interrupted streams and handles expired versions.
func observe(ctx context.Context, k *k8sClient, resource schema.GroupVersionResource, namespace string, change func(old, current *unstructured.Unstructured)) error {
	inf := dynamicinformer.NewFilteredDynamicInformer(k.dyn, resource, namespace, 0, nil, nil).Informer()
	if err := inf.SetTransform(func(obj any) (any, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return obj, nil
		}
		u.SetManagedFields(nil)
		// Do not retain image inventories or the environment of every pod.
		if resource == k8s.Nodes {
			unstructured.RemoveNestedField(u.Object, "status", "images")
		}
		if resource == k8s.Pods {
			if u.GetLabels()["hanzo.ai/runner"] == "" {
				delete(u.Object, "spec")
				u.SetAnnotations(nil)
				unstructured.RemoveNestedField(u.Object, "status", "containerStatuses")
			} else {
				spec, _, _ := unstructured.NestedMap(u.Object, "spec")
				containers, _ := spec["containers"].([]any)
				for i, raw := range containers {
					c, _ := raw.(map[string]any)
					containers[i] = map[string]any{"name": c["name"], "resources": c["resources"]}
				}
				u.Object["spec"] = map[string]any{"containers": containers}
			}
		}
		return u, nil
	}); err != nil {
		return err
	}
	_, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { change(nil, obj.(*unstructured.Unstructured)) },
		UpdateFunc: func(a, b any) {
			change(a.(*unstructured.Unstructured), b.(*unstructured.Unstructured))
		},
		DeleteFunc: func(obj any) {
			if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tomb.Obj
			}
			if u, ok := obj.(*unstructured.Unstructured); ok {
				change(u, nil)
			}
		},
	})
	if err != nil {
		return err
	}
	go inf.Run(ctx.Done())
	return nil
}

func terminalPod(p *unstructured.Unstructured) bool {
	if p == nil {
		return false
	}
	phase, _, _ := unstructured.NestedString(p.Object, "status", "phase")
	return phase == "Succeeded" || phase == "Failed"
}

// A status heartbeat, image pull or newly occupied slot cannot free room.
func capacityChanged(resource schema.GroupVersionResource, old, cur *unstructured.Unstructured) bool {
	switch resource {
	case k8s.Pods:
		return old != nil && !terminalPod(old) && (cur == nil || terminalPod(cur))
	case jobsGVR:
		return old != nil && !jobFinished(old) && (cur == nil || jobFinished(cur))
	case k8s.Nodes:
		return old == nil || cur == nil || !reflect.DeepEqual(readNode(old), readNode(cur))
	case resourceQuotasGVR:
		return old == nil || cur == nil || !reflect.DeepEqual(readQuota(old), readQuota(cur))
	default:
		return old == nil || cur == nil || old.GetResourceVersion() != cur.GetResourceVersion()
	}
}

// A VM can exit before registration. Only the first failed Job transition
// qualifies. The replacement has a different name, so it cannot retry itself.
func failedRunner(old, cur *unstructured.Unstructured) (cloud.JobEvent, bool) {
	var none cloud.JobEvent
	if old == nil || cur == nil || old.GetUID() == "" || old.GetUID() != cur.GetUID() ||
		cur.GetDeletionTimestamp() != nil || cur.GetLabels()["hanzo.ai/managed-by"] != "platform" {
		return none, false
	}
	failed := func(job *unstructured.Unstructured) bool {
		conditions, _, _ := unstructured.NestedSlice(job.Object, "status", "conditions")
		for _, raw := range conditions {
			c, _ := raw.(map[string]any)
			if c["type"] == "Failed" && c["status"] == "True" {
				return true
			}
		}
		return false
	}
	if !failed(cur) || failed(old) {
		return none, false
	}

	labels, annotations := cur.GetLabels(), cur.GetAnnotations()
	parts := strings.Split(annotations["hanzo.ai/job"], "/")
	if len(parts) != 4 || !forgeProvider(parts[0]) || parts[0] != labels["hanzo.ai/runner"] ||
		!safeSegment(parts[1]) || !safeSegment(parts[2]) {
		return none, false
	}
	id, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || id <= 0 || cur.GetName() != cloud.RunnerName(parts[0], parts[2], id, 0) {
		return none, false
	}
	org, err := forge.Org(parts[1])
	if err != nil || org != labels["hanzo.ai/org"] || org != annotations["hanzo.ai/billed-org"] {
		return none, false
	}
	return cloud.JobEvent{Provider: parts[0], Org: org, Repo: parts[1] + "/" + parts[2], ID: id, Try: 1}, true
}

// Read this assignment alone. The durable queue rechecks the claim mark and
// the leader lease on enqueue and at admission. Leave uncertain jobs to the
// original delivery receipt in Hanzo Factory.
func retryUnclaimed(ctx context.Context, s *cloud.Service[state], ev cloud.JobEvent, dial func(context.Context, forge.Secrets) (*forge.Client, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if done, err := forgeJobDone(s, ctx, ev); done || err != nil {
		return err
	}
	client, err := dial(ctx, s.KMS)
	if err != nil {
		return err
	}
	owner, repo, _ := strings.Cut(ev.Repo, "/")
	job, queued, err := client.Machine().QueuedJob(ctx, owner, repo, ev.ID)
	if err != nil || !queued {
		return err
	}
	if _, err := runnerNode(job.Labels); err != nil {
		return err
	}
	ev.Labels = job.Labels
	return s.State.pending.enqueue(s, ctx, ev)
}

const initialQueueRetry = 5 * time.Second

// A transient settings read failure during acquisition used to leave the
// entire lease without watches. Never guess the namespace on a failed read.
func queueNamespace(ctx context.Context, wake <-chan struct{}, resolve func() (string, error)) (string, error) {
	for delay := initialQueueRetry; ; delay = min(2*delay, time.Minute) {
		ns, err := resolve()
		if err == nil || errors.Is(err, errRunnerLocalMode) {
			return ns, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-wake:
		case <-time.After(delay):
		}
	}
}

func runQueue(s *cloud.Service[state], ctx context.Context) {
	whenLeader(ctx, s, queueLease, func(ctx context.Context) {
		k := s.State.k8s
		if k.ready() != nil {
			return
		}
		wake := s.State.queueWake
		ns, err := queueNamespace(ctx, wake, func() (string, error) { return runnerNamespace(ctx, s) })
		if err != nil {
			return
		}
		for _, resource := range []schema.GroupVersionResource{
			k8s.Pods, k8s.Nodes, k8s.RuntimeClasses, jobsGVR, resourceQuotasGVR, limitRangesGVR,
		} {
			scope := ""
			if resource == jobsGVR || resource == resourceQuotasGVR || resource == limitRangesGVR {
				scope = ns
			}
			err := observe(ctx, k, resource, scope, func(old, cur *unstructured.Unstructured) {
				if ctx.Err() != nil {
					return
				}
				if resource == k8s.Pods && terminalPod(cur) && !terminalPod(old) && cur.GetNamespace() == ns {
					if err := recordRunnerUsage(s, ctx, cur); err != nil {
						s.Log.Warn("record runner usage", "pod", cur.GetName(), "err", err)
					}
				}
				// An unread KV snapshot looks empty locally. Let ready retry
				// the load on capacity changes before deciding there is no work.
				if capacityChanged(resource, old, cur) {
					coord.Wake(wake)
				}
				if resource == jobsGVR {
					if ev, ok := failedRunner(old, cur); ok {
						if err := retryUnclaimed(ctx, s, ev, forge.Dial); err != nil {
							s.Log.Warn("runner queue: unclaimed job check failed", "repo", ev.Repo, "job", ev.ID, "err", err)
						}
					}
				}
			})
			if err != nil {
				s.Log.Error("runner watch failed", "resource", resource.Resource, "err", err)
			}
		}
		coord.Wake(wake)
		runPendingQueue(s, ctx, time.After)
	})
}

// A failed snapshot read, a metrics change or a runner crossing its startup
// deadline need not produce another capacity event. Retry while the snapshot
// is unknown or work remains. A confirmed empty queue has no timer.
func runPendingQueue(s *cloud.Service[state], ctx context.Context, after func(time.Duration) <-chan time.Time) {
	var retry <-chan time.Time
	delay := initialQueueRetry
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-s.State.queueWake:
		case <-retry:
		}
		err := s.Coord.Lead(queueLease).Do(ctx, func(ctx context.Context) {
			q := &s.State.pending
			ready, err := q.readyToDrain(s, ctx)
			if ready {
				drain(s, ctx)
			}
			if err != nil || q.len() != 0 {
				retry = after(delay)
				delay = min(2*delay, time.Minute)
			} else {
				retry = nil
				delay = initialQueueRetry
			}
		})
		if err != nil {
			return
		}
	}
}

// Only deferred Hanzo Factory jobs are dispatched. No remote delivery history
// or repository listing is needed to process a capacity event.
func drain(s *cloud.Service[state], ctx context.Context) {
	k := s.State.k8s
	ns, err := runnerNamespace(ctx, s)
	if err != nil || k.ready() != nil {
		return
	}
	v, err := k.readCluster(ctx, ns)
	if err != nil {
		s.Log.Warn("runner queue: read cluster capacity", "err", err)
		return
	}
	reapStranded(s, ctx, ns, v)
	heard(s, ctx)
	free, why := v.room(runnerPolicy(ctx))
	if free <= 0 {
		now := time.Now()
		for _, l := range []ledger{orgs(s), rivals(s)} {
			l.d.stall(now)
			l.renew(s, ctx)
		}
		s.Log.Info("runner queue: no room for a runner; queued jobs wait", "why", why)
		return
	}
	now := time.Now()
	for _, l := range []ledger{orgs(s), rivals(s)} {
		l.d.resume(now)
	}
	drainForgePending(s, ctx, free)
}
