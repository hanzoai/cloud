package platform

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const buildLease = "platform:builds"

func init() { coord.Fence(buildLease) }

// Signal only after persisting a change. The leader reads the current rows,
// so a burst of notifications, or a bus gap, requires just one pass.
func wakeBuilds(s *cloud.Service[state]) {
	coord.Wake(s.State.reconcileWake)
	if s.Coord != nil && s.Coord.Shared() {
		if err := s.Coord.Publish(buildLease, nil); err != nil {
			s.Log.Warn("notify build leader", "err", err)
		}
	}
}

// The executing replica may release its VM before the build leader sees
// completion. Store only the verdict and digest, never logs or credentials.
type sandboxOutcome struct {
	Succeeded bool
	Digest    string
}

func sandboxFinished(s *cloud.Service[state], rec *sandboxBuildRecord) {
	if s.Coord != nil {
		if v := s.Coord.Values("platform:build-results"); v != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			key := rec.org + "/" + rec.buildID + "/" + rec.sandboxID
			raw, _ := json.Marshal(sandboxOutcome{rec.succeeded, rec.digest})
			if err := v.Set(ctx, key, raw, 2*buildDeadline); err != nil {
				s.Log.Warn("store sandbox outcome", "build", rec.buildID, "err", err)
			}
		}
	}
	wakeBuilds(s)
}

func sandboxResult(s *cloud.Service[state], ctx context.Context, b Build) (sandboxOutcome, bool, error) {
	if s.Coord == nil || !isSandboxBuild(b.JobName) {
		return sandboxOutcome{}, false, nil
	}
	v := s.Coord.Values("platform:build-results")
	if v == nil {
		return sandboxOutcome{}, false, nil
	}
	raw, ok, err := v.Get(ctx, b.Org+"/"+b.ID+"/"+b.JobName)
	if err != nil || !ok {
		return sandboxOutcome{}, false, err
	}
	var out sandboxOutcome
	if err := json.Unmarshal(raw, &out); err != nil {
		return sandboxOutcome{}, false, err
	}
	return out, true, nil
}

func runBuildReconciler(s *cloud.Service[state], ctx context.Context) {
	k := s.State.k8s
	// A sandbox can finish on a replica other than the current leader.
	if sb := k.sandbox; sb != nil {
		sb.mu.Lock()
		sb.wake = func(rec *sandboxBuildRecord) { sandboxFinished(s, rec) }
		sb.mu.Unlock()
		defer func() {
			sb.mu.Lock()
			sb.wake = nil
			sb.mu.Unlock()
		}()
	}
	whenLeader(ctx, s, buildLease, func(ctx context.Context) {
		deadlines := make(buildDeadlines)
		ctx = context.WithValue(ctx, buildClock{}, deadlines)
		wake := s.State.reconcileWake
		signal := func() { coord.Wake(wake) }
		if s.Coord != nil && s.Coord.Shared() {
			stop := s.Coord.Subscribe(buildLease, func(string, []byte) { signal() }, signal)
			defer stop()
		}

		for _, resource := range []schema.GroupVersionResource{
			jobsGVR, k8s.Pods, resourceQuotasGVR, limitRangesGVR, k8s.Apps, k8s.Namespaces,
		} {
			ns := k.buildNS
			if resource == k8s.Apps || resource == k8s.Namespaces {
				ns = ""
			}
			err := observe(ctx, k, resource, ns, func(old, cur *unstructured.Unstructured) {
				if ctx.Err() == nil && buildChanged(resource, old, cur) {
					signal()
				}
			})
			if err != nil {
				s.Log.Error("build watch failed", "resource", resource.Resource, "err", err)
			}
		}

		// Subscribe before recovering the durable queue on each acquisition.
		signal()
		for ctx.Err() == nil {
			target, due := deadlines.next()
			select {
			case <-ctx.Done():
				return
			case <-wake:
				reconcileOnce(s, ctx)
			case <-due:
				delete(deadlines, target)
				target.expire(s, ctx)
			}
		}
	})
}

// A Job deletion may orphan its pods. A newly started Job changes the deadline
// base. Only the transition to healthy can promote a deploying app to live.
func buildChanged(resource schema.GroupVersionResource, old, cur *unstructured.Unstructured) bool {
	switch resource {
	case jobsGVR:
		if cur == nil {
			return true
		}
		if labels := cur.GetLabels(); labels["hanzo.ai/build"] != "true" && labels[builderLabel] == "" {
			return false
		}
		if old == nil || jobFinished(old) != jobFinished(cur) {
			return true
		}
		queued := func(u *unstructured.Unstructured) bool {
			v, _, _ := unstructured.NestedBool(u.Object, "spec", "suspend")
			return v
		}
		start := func(u *unstructured.Unstructured) string {
			v, _, _ := unstructured.NestedString(u.Object, "status", "startTime")
			return v
		}
		return queued(old) != queued(cur) || start(old) != start(cur)
	case k8s.Pods:
		if cur == nil {
			return true
		}
		labels := cur.GetLabels()
		return (labels[jobNameLabel] != "" || strings.HasPrefix(labels["app.kubernetes.io/name"], "builder-")) &&
			(old == nil || terminalPod(old) != terminalPod(cur))
	case k8s.Apps:
		healthy := func(u *unstructured.Unstructured) bool {
			if u == nil || !strings.HasPrefix(u.GetNamespace(), "tenant-") {
				return false
			}
			status, _ := u.Object["status"].(map[string]any)
			phase, _ := status["phase"].(string)
			return healthyLive(phase, healthFromStatus(status))
		}
		return healthy(cur) && !healthy(old)
	case k8s.Namespaces:
		return cur != nil && strings.HasPrefix(cur.GetName(), "tenant-") && (old == nil || old.GetGeneration() != cur.GetGeneration())
	default:
		return capacityChanged(resource, old, cur)
	}
}

// Only the leader's serial reconciliation loop owns these deadlines. Its
// context ends with the lease. Each expiry reads just the named row or
// builder, never the queue. Suspended jobs have no running deadline.
type buildClock struct{}
type buildDeadlines map[buildTarget]time.Time

type buildTarget struct {
	org, build, app, deployment, builder string
}

func (target buildTarget) set(ctx context.Context, at time.Time) {
	if deadlines, ok := ctx.Value(buildClock{}).(buildDeadlines); ok {
		if at.After(time.Now()) {
			deadlines[target] = at
		} else {
			delete(deadlines, target)
		}
	}
}

func (deadlines buildDeadlines) next() (buildTarget, <-chan time.Time) {
	var target buildTarget
	var first time.Time
	for key, at := range deadlines {
		if first.IsZero() || at.Before(first) {
			target, first = key, at
		}
	}
	if first.IsZero() {
		return target, nil
	}
	return target, time.After(time.Until(first))
}

func (target buildTarget) expire(s *cloud.Service[state], ctx context.Context) {
	switch {
	case target.builder != "":
		if err := s.State.k8s.sleepBuilder(ctx, target.builder); err != nil {
			s.Log.Warn("sleep idle builder", "builder", target.builder, "err", err)
		}
	case target.deployment != "":
		d, err := s.State.store.GetDeployment(ctx, target.org, target.app, target.deployment)
		if err == nil && d.Status == "building" && d.BuildID == target.build {
			reconcileBuild(s, ctx, d)
		}
	default:
		b, err := s.State.store.GetBuild(ctx, target.org, target.build)
		if err == nil && b.DeploymentID == "" && b.JobName != "" && b.Status != "succeeded" && b.Status != "failed" {
			reconcileDirectBuild(s, ctx, b)
		}
	}
}
