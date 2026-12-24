package sandbox

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// waitRunning polls until the pod is running or the deadline passes. Polling and
// not a Watch: this is one object for a bounded wait, and a watch would be a
// long-lived connection per in-flight create for no better answer.
//
// The deadline is startTimeout, or pullTimeout while the pod's container is
// being created (see creating).
func (r *runtime) waitRunning(ctx context.Context, m Sandbox) error {
	began := time.Now()
	var asked time.Time
	for {
		obj, err := r.pods().Get(ctx, m.Pod, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("get pod: %w", err)
		}
		phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		switch phase {
		case "Running":
			// Never deliver credentials to a pre-existing or mutated pod on
			// a weaker runtime, even when its name and phase match.
			required := resolvedLeaseClass(m)
			if name, _, _ := unstructured.NestedString(obj.Object, "spec", "runtimeClassName"); name != required {
				return fmt.Errorf("sandbox pod %s is missing required runtime %s", m.Pod, required)
			}
			return nil
		case "Failed", "Succeeded":
			return fmt.Errorf("pod %s is %s: %s", m.Pod, phase, podMessage(obj))
		}
		// Asked every two seconds, not every poll: it reads the disk and the node.
		if time.Since(asked) >= 2*time.Second {
			asked = time.Now()
			if err := r.held(ctx, m, obj, time.Since(began)); err != nil {
				return err
			}
		}
		limit := r.startTimeout
		if creating(obj) {
			limit = max(limit, r.pullTimeout)
		}
		if time.Since(began) > limit {
			return fmt.Errorf("pod %s not running after %s: %s", m.Pod, limit, podMessage(obj))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// creating reports a pod with a node whose container kubelet is still creating —
// the waiting reason it reports through an image pull. A pull that failed says
// ErrImagePull or ImagePullBackOff instead, and a pod with no node has no
// container status, so neither is given the pull budget.
func creating(obj *unstructured.Unstructured) bool {
	if node, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName"); node == "" {
		return false
	}
	statuses, _, _ := unstructured.NestedSlice(obj.Object, "status", "containerStatuses")
	for _, raw := range statuses {
		st, _ := raw.(map[string]any)
		state, _ := st["state"].(map[string]any)
		wait, _ := state["waiting"].(map[string]any)
		if reason, _ := wait["reason"].(string); reason == "ContainerCreating" {
			return true
		}
	}
	return false
}

// podMessage lifts whatever the cluster said about why a pod is not running —
// an image pull failure, a missing RuntimeClass, an unschedulable node
// selector. Without it the caller gets a timeout and no reason, which is the
// single most common way a sandbox outage becomes a two-hour investigation.
func podMessage(obj *unstructured.Unstructured) string {
	why := podReason(obj)
	if node, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName"); node != "" {
		why += " (node " + node + ")"
	}
	return why
}

// podReason is the most specific thing the cluster said, in that order: the
// pod's own message, the scheduler's refusal, the container's waiting reason,
// and only then any other condition. The Ready condition's "containers with
// unready status: [sandbox]" is true of EVERY pod that is not running yet, so
// read first it hid the reason that mattered — an image pull backing off, a
// container that could not be created — behind one that says nothing
// (hanzo-inc/cloud#1143, 2026-11-29).
func podReason(obj *unstructured.Unstructured) string {
	if msg, ok, _ := unstructured.NestedString(obj.Object, "status", "message"); ok && msg != "" {
		return msg
	}
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, raw := range conds {
		cond, _ := raw.(map[string]any)
		if cond["type"] == "PodScheduled" && cond["status"] == "False" {
			if msg, _ := cond["message"].(string); msg != "" {
				return msg
			}
		}
	}
	statuses, _, _ := unstructured.NestedSlice(obj.Object, "status", "containerStatuses")
	for _, raw := range statuses {
		st, _ := raw.(map[string]any)
		wait, _ := st["state"].(map[string]any)["waiting"].(map[string]any)
		reason, _ := wait["reason"].(string)
		msg, _ := wait["message"].(string)
		switch {
		case reason != "" && msg != "":
			return reason + ": " + msg
		case msg != "":
			return msg
		case reason != "":
			return reason
		}
	}
	for _, raw := range conds {
		cond, _ := raw.(map[string]any)
		if cond["status"] == "False" {
			if msg, _ := cond["message"].(string); msg != "" {
				return msg
			}
		}
	}
	// Nothing above said why. What the pod does say about where it is still
	// tells a pod the scheduler has not placed from one placed on a node that
	// has not started it, instead of "no reason reported" (#252).
	return unsaid(obj)
}

// unsaid describes a pod that is not running and that the cluster gave no
// reason for: whether it has a node, what its init containers and containers
// are doing, and the reason of any condition that is not true.
func unsaid(obj *unstructured.Unstructured) string {
	var parts []string
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	node, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName")
	switch {
	case obj.GetDeletionTimestamp() != nil:
		parts = append(parts, "the pod is being deleted")
	case phase == "":
		parts = append(parts, "the cluster has not reported the pod's status yet")
	case node == "":
		parts = append(parts, "phase "+phase+", not scheduled to a node yet and the scheduler gave no reason")
	default:
		parts = append(parts, "phase "+phase+" on its node, which gave no reason")
	}
	if reason, _, _ := unstructured.NestedString(obj.Object, "status", "reason"); reason != "" {
		parts = append(parts, reason)
	}
	for _, field := range []string{"initContainerStatuses", "containerStatuses"} {
		statuses, _, _ := unstructured.NestedSlice(obj.Object, "status", field)
		for _, raw := range statuses {
			st, _ := raw.(map[string]any)
			name, _ := st["name"].(string)
			if done, _, _ := unstructured.NestedMap(st, "state", "terminated"); done != nil {
				reason, _ := done["reason"].(string)
				code, _, _ := unstructured.NestedInt64(done, "exitCode")
				parts = append(parts, fmt.Sprintf("container %s terminated: %s (exit %d)", name, cmp.Or(reason, "no reason"), code))
			}
		}
	}
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, raw := range conds {
		cond, _ := raw.(map[string]any)
		if cond["status"] == "False" {
			if reason, _ := cond["reason"].(string); reason != "" {
				kind, _ := cond["type"].(string)
				parts = append(parts, kind+" "+reason)
			}
		}
	}
	return strings.Join(parts, "; ")
}
