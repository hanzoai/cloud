package sandbox

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// parkVM suspends a native hanzo-vm sandbox with RAM-preserving Pause + Checkpoint
// when backed by the ZAP daemon, falling back to stop() on cluster pods.
func (r *runtime) parkVM(ctx context.Context, m Sandbox) error {
	r, err := r.on(ctx, m)
	if err != nil {
		return err
	}
	if m.Runtime == hanzoVMClass && r.vm != nil {
		return r.vm.ParkSandbox(ctx, m)
	}
	return r.stop(ctx, m)
}

// resumeVM warm-restores a parked native hanzo-vm sandbox from its memory snapshot
// (sub-50ms warm restore), falling back to start() on cluster pods.
func (r *runtime) resumeVM(ctx context.Context, m Sandbox, cr cred) error {
	r, err := r.on(ctx, m)
	if err != nil {
		return err
	}
	if m.Runtime == hanzoVMClass && r.vm != nil {
		return r.vm.ResumeSandbox(ctx, m)
	}
	return r.start(ctx, m, cr)
}

// stop ends the lease. The pod is DELETED, never returned to anything: a pod
// that ran submitted code is not handed to the next tenant, and there is no pool
// for it to be handed back to.
func (r *runtime) stop(ctx context.Context, m Sandbox) error {
	r, err := r.on(ctx, m)
	if err != nil {
		return err
	}
	if m.Runtime == hanzoVMClass && r.vm != nil {
		return r.vm.StopSandbox(ctx, m)
	}
	// READ, CHECK, THEN DELETE — three steps where one used to do, and the two extra
	// are the blast radius. The row says which pod this is; the OBJECT says whether
	// it is one of ours. A name alone is a claim, and a delete that acts on a claim
	// is how a sweep removes something that merely shares a name.
	obj, err := r.pods().Get(ctx, m.Pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get pod: %w", err)
	}
	if !r.bound.covers(obj) {
		return fmt.Errorf("refusing to delete %s/%s: it does not carry %s, so it is not a sandbox",
			obj.GetNamespace(), obj.GetName(), labSandbox)
	}
	err = r.pods().Delete(ctx, m.Pod, precondition(obj))
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		// Conflict means the UID moved between the read and the delete: the pod we
		// inspected is already gone and a different object holds the name. Nothing to
		// do, and emphatically nothing to retry without the precondition.
		return nil
	}
	return err
}

// lost reports whether m's pod can never answer an exec again, and why: it is
// not there, it is being deleted, or it ended. The pod's restartPolicy is Never,
// so an ended container is an ended pod — evicted for filling its working
// directory, OOM-killed, or its init exited — and the kubelet answers every exec
// into it "container not found".
//
// A pod that cannot be read is NOT lost: an apiserver that did not answer says
// nothing about the pod, and replacing a live one would take its processes.
func (r *runtime) lost(ctx context.Context, m Sandbox) (string, bool) {
	r, err := r.on(ctx, m)
	if err != nil {
		return "", false
	}
	if m.Runtime == hanzoVMClass && r.vm != nil {
		return r.vm.LostSandbox(ctx, m)
	}
	obj, err := r.pods().Get(ctx, m.Pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "deleted", true
	}
	if err != nil {
		return "", false
	}
	if obj.GetDeletionTimestamp() != nil {
		return "being deleted", true
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	if phase == "Failed" || phase == "Succeeded" {
		return ended(obj), true
	}
	return "", false
}

// settled is lost for a call whose exec already failed. An exec that races an
// eviction fails while the pod still reads Running — the kubelet kills the
// container first and writes the phase after — so a pod that reads alive is
// asked again for up to settle before the failure is taken as the channel's.
func (r *runtime) settled(ctx context.Context, m Sandbox) (string, bool) {
	until := time.Now().Add(r.settle)
	for {
		why, gone := r.lost(ctx, m)
		if gone || !time.Now().Before(until) {
			return why, gone
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ended is why a pod stopped, in the cluster's words: the pod's own reason and
// message when it has them (an eviction), else its container's terminated state.
func ended(obj *unstructured.Unstructured) string {
	reason, _, _ := unstructured.NestedString(obj.Object, "status", "reason")
	msg, _, _ := unstructured.NestedString(obj.Object, "status", "message")
	msg = strings.TrimSpace(msg)
	switch {
	case reason != "" && msg != "":
		return reason + ": " + msg
	case reason != "" || msg != "":
		return reason + msg
	}
	statuses, _, _ := unstructured.NestedSlice(obj.Object, "status", "containerStatuses")
	for _, raw := range statuses {
		st, _ := raw.(map[string]any)
		done, _, _ := unstructured.NestedMap(st, "state", "terminated")
		if done == nil {
			continue
		}
		reason, _ := done["reason"].(string)
		code, _, _ := unstructured.NestedInt64(done, "exitCode")
		return fmt.Sprintf("%s (exit %d)", cmp.Or(reason, "terminated"), code)
	}
	return "no reason reported"
}
