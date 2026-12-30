package deploy

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type evictionRecord struct {
	name string
	uid  types.UID
}

// onDeleteCluster extends shelf with podStepper semantics: evicting a pod
// creates its replacement on the target revision (or fails it when failOnName
// matches) and tracks every policy/v1 Eviction call + observed UID.
type onDeleteCluster struct {
	*shelf
	pmu         sync.Mutex
	pods        []corev1.Pod
	evictions   []evictionRecord
	pdb429Once  map[string]bool
	failOnName  string
	targetRev   string
	nextUIDSeq  int
	inFlight    int
	maxInFlight int
}

func newOnDeleteCluster(targetRev string, pods []corev1.Pod, objs ...*unstructured.Unstructured) *onDeleteCluster {
	return &onDeleteCluster{
		shelf:      on(objs...),
		pods:       slices.Clone(pods),
		pdb429Once: map[string]bool{},
		targetRev:  targetRev,
	}
}

func (c *onDeleteCluster) put(ctx context.Context, o *unstructured.Unstructured, dry bool) error {
	if err := c.shelf.put(ctx, o, dry); err != nil {
		return err
	}
	if !dry && isWorkload(o) {
		c.shelf.mu.Lock()
		if stored := c.shelf.objs[o.GetNamespace()+"/"+id(o)]; stored != nil {
			_ = unstructured.SetNestedField(stored.Object, c.targetRev, "status", "updateRevision")
			_ = unstructured.SetNestedField(stored.Object, c.targetRev, "status", "currentRevision")
		}
		c.shelf.mu.Unlock()
	}
	return nil
}

func (c *onDeleteCluster) listPods(_ context.Context, ns string, _ map[string]string) ([]corev1.Pod, error) {
	c.pmu.Lock()
	defer c.pmu.Unlock()
	var out []corev1.Pod
	for _, p := range c.pods {
		if p.Namespace == ns {
			out = append(out, *p.DeepCopy())
		}
	}
	return out, nil
}

func (c *onDeleteCluster) evictPod(_ context.Context, ns, name string, uid types.UID) error {
	c.pmu.Lock()
	defer c.pmu.Unlock()
	if c.pdb429Once[name] {
		delete(c.pdb429Once, name)
		return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 1)
	}
	idx := -1
	for i := range c.pods {
		if c.pods[i].Namespace == ns && c.pods[i].Name == name {
			if c.pods[i].UID != uid {
				return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, name, nil)
			}
			idx = i
			break
		}
	}
	if idx < 0 {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, name)
	}
	c.evictions = append(c.evictions, evictionRecord{name: name, uid: uid})
	c.inFlight++
	if c.inFlight > c.maxInFlight {
		c.maxInFlight = c.inFlight
	}

	old := c.pods[idx]
	c.nextUIDSeq++
	rep := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      old.Name,
			Namespace: old.Namespace,
			UID:       types.UID("new-uid-" + old.Name),
			Labels:    map[string]string{"app": old.Labels["app"], "controller-revision-hash": c.targetRev},
		},
		Spec: corev1.PodSpec{NodeName: old.Spec.NodeName},
	}
	if name == c.failOnName {
		rep.Status = corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "app",
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off restarting failed container"},
				},
			}},
		}
	} else {
		rep.Status = corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:               corev1.PodReady,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-5 * time.Second)),
			}},
		}
		c.inFlight--
	}
	c.pods[idx] = rep
	return nil
}

func makeOnDeleteWorkload(kind, ns, name, img string, minReady int64) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": ns, "labels": map[string]any{appLabel: name}},
		"spec": map[string]any{
			"minReadySeconds": minReady,
			"updateStrategy":  map[string]any{"type": "OnDelete"},
			"selector":        map[string]any{"matchLabels": map[string]any{"app": name}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app": name}},
				"spec": map[string]any{
					"containers": []any{map[string]any{"name": "app", "image": img}},
				},
			},
		},
	}}
	if kind == "StatefulSet" {
		_ = unstructured.SetNestedField(obj.Object, int64(3), "spec", "replicas")
		_ = unstructured.SetNestedField(obj.Object, name, "spec", "serviceName")
	}
	return obj
}

func makePod(ns, name, app, rev, node string, uid types.UID, ready bool) corev1.Pod {
	condStatus := corev1.ConditionFalse
	if ready {
		condStatus = corev1.ConditionTrue
	}
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			UID:       uid,
			Labels:    map[string]string{"app": app, "controller-revision-hash": rev},
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:               corev1.PodReady,
				Status:             condStatus,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute)),
			}},
		},
	}
}

func TestOnDeleteStatefulSetStepsStandbyThenHighestOrdinalWithPDBRetry(t *testing.T) {
	origPoll := onDeletePollInterval
	onDeletePollInterval = 5 * time.Millisecond
	defer func() { onDeletePollInterval = origPoll }()

	oldSTS := makeOnDeleteWorkload("StatefulSet", "hanzo", "s3", "oci.hanzo.ai/hanzoai/s3@sha256:aaaa", 1)
	newSTS := makeOnDeleteWorkload("StatefulSet", "hanzo", "s3", "oci.hanzo.ai/hanzoai/s3@sha256:bbbb", 1)

	pods := []corev1.Pod{
		makePod("hanzo", "s3-0", "s3", "rev-1", "van", "uid-0", true),
		makePod("hanzo", "s3-1", "s3", "rev-1", "evo", "uid-1", false), // standby / unready -> must go FIRST
		makePod("hanzo", "s3-2", "s3", "rev-1", "dgx", "uid-2", true),  // highest ready ordinal -> SECOND
	}
	cl := newOnDeleteCluster("rev-2", pods, oldSTS)
	cl.pdb429Once["s3-2"] = true // simulate temporary PDB block on s3-2

	err := roll(context.Background(), cl, []*unstructured.Unstructured{oldSTS}, []*unstructured.Unstructured{newSTS}, time.Now().Add(10*time.Second), nil)
	if err != nil {
		t.Fatalf("roll OnDelete StatefulSet: %v", err)
	}
	wantOrder := []evictionRecord{
		{name: "s3-1", uid: "uid-1"},
		{name: "s3-2", uid: "uid-2"},
		{name: "s3-0", uid: "uid-0"},
	}
	if !slices.Equal(cl.evictions, wantOrder) {
		t.Fatalf("evictions = %+v, want %+v", cl.evictions, wantOrder)
	}
	if cl.maxInFlight != 1 {
		t.Fatalf("max concurrent evictions = %d, want 1", cl.maxInFlight)
	}
}

func TestOnDeleteHaltsAndRollsBackWhenReplacementFails(t *testing.T) {
	origPoll := onDeletePollInterval
	onDeletePollInterval = 5 * time.Millisecond
	defer func() { onDeletePollInterval = origPoll }()

	oldSTS := makeOnDeleteWorkload("StatefulSet", "hanzo", "s3", "oci.hanzo.ai/hanzoai/s3@sha256:aaaa", 0)
	newSTS := makeOnDeleteWorkload("StatefulSet", "hanzo", "s3", "oci.hanzo.ai/hanzoai/s3@sha256:bad", 0)

	pods := []corev1.Pod{
		makePod("hanzo", "s3-0", "s3", "rev-1", "van", "uid-0", true),
		makePod("hanzo", "s3-1", "s3", "rev-1", "evo", "uid-1", true),
		makePod("hanzo", "s3-2", "s3", "rev-1", "dgx", "uid-2", true),
	}
	cl := newOnDeleteCluster("rev-2", pods, oldSTS)
	cl.failOnName = "s3-2" // first evicted pod crashes

	err := roll(context.Background(), cl, []*unstructured.Unstructured{oldSTS}, []*unstructured.Unstructured{newSTS}, time.Now().Add(10*time.Second), nil)
	if err == nil || !strings.Contains(err.Error(), "CrashLoopBackOff") {
		t.Fatalf("expected CrashLoopBackOff failure, got %v", err)
	}
	// Must halt after ONLY s3-2; s3-1 and s3-0 must never be evicted!
	if len(cl.evictions) != 1 || cl.evictions[0].name != "s3-2" {
		t.Fatalf("expected halt after first failing pod s3-2, got evictions=%+v", cl.evictions)
	}
	// roll() must restore prior release image on failure.
	if got := cl.image("hanzo", "StatefulSet", "s3"); got != "oci.hanzo.ai/hanzoai/s3@sha256:aaaa" {
		t.Fatalf("restored image = %q, want prior image", got)
	}
}

func TestOnDeleteDaemonSetStepsStandbyBeforeActiveWriter(t *testing.T) {
	origPoll := onDeletePollInterval
	onDeletePollInterval = 5 * time.Millisecond
	defer func() { onDeletePollInterval = origPoll }()

	oldDS := makeOnDeleteWorkload("DaemonSet", "hanzo", "git", "oci.hanzo.ai/hanzoai/git@sha256:1111", 0)
	newDS := makeOnDeleteWorkload("DaemonSet", "hanzo", "git", "oci.hanzo.ai/hanzoai/git@sha256:2222", 0)

	pods := []corev1.Pod{
		makePod("hanzo", "git-writer", "git", "rev-1", "dgx", "uid-w", true),
		makePod("hanzo", "git-standby", "git", "rev-1", "evo", "uid-s", false),
	}
	cl := newOnDeleteCluster("rev-2", pods, oldDS)

	err := roll(context.Background(), cl, []*unstructured.Unstructured{oldDS}, []*unstructured.Unstructured{newDS}, time.Now().Add(10*time.Second), nil)
	if err != nil {
		t.Fatalf("roll OnDelete DaemonSet: %v", err)
	}
	wantOrder := []evictionRecord{
		{name: "git-standby", uid: "uid-s"},
		{name: "git-writer", uid: "uid-w"},
	}
	if !slices.Equal(cl.evictions, wantOrder) {
		t.Fatalf("DaemonSet eviction order = %+v, want %+v", cl.evictions, wantOrder)
	}
}
