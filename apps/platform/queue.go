package platform

import (
	"context"
	"reflect"
	"time"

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

func runQueue(s *cloud.Service[state], ctx context.Context) {
	whenLeader(ctx, s, queueLease, func(ctx context.Context) {
		k := s.State.k8s
		ns, err := runnerNamespace(ctx, s)
		if err != nil || k.ready() != nil {
			return
		}
		wake := s.State.queueWake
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
			})
			if err != nil {
				s.Log.Error("runner watch failed", "resource", resource.Resource, "err", err)
			}
		}
		coord.Wake(wake)
		coord.RunAsLeader(ctx, s.Coord, queueLease, wake, 0, func(ctx context.Context) {
			if s.State.pending.ready(s, ctx) {
				drain(s, ctx)
			}
		})
	})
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
