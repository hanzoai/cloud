package deploy

// roll.go — how one release reaches the cluster, and how it is put back.
//
//   - The whole release is offered to the API server as a dry run first, so one the
//     cluster would refuse changes nothing.
//   - Workloads are written one at a time, and the next waits until every pod of the last
//     is ready.
//   - The app's addresses must go on answering from the first write until a while after
//     the last. A pod can be ready while nothing behind it is reachable.
//   - If either fails, the current release's objects are written back.
//
// CD deletes nothing. An object a release no longer declares stays as it runs.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	again "k8s.io/client-go/util/retry"

	"github.com/hanzoai/cd/gitops-engine/pkg/health"
	"hanzo.ai/cloud/sdk/egress"
)

const (
	// fieldManager names CD's writes in an object's managedFields.
	fieldManager = "hanzo-deploy"
	// appLabel is on every object CD created, and names the app it was created for.
	appLabel = "deploy.hanzo.ai/app"
	// holdAnnotation on a live workload keeps CD off its app. Its value says why.
	holdAnnotation = "hanzo.ai/hold"
	// restartedAnnotation is how a rolling restart is asked for: a pod template's, and
	// not part of what a release declares.
	restartedAnnotation = "kubectl.kubernetes.io/restartedAt"

	// probeEvery and probeMisses decide a failed roll: that many misses in a row, that
	// far apart. Their product is under the 25 s minReadySeconds the critical workloads
	// carry, so a bad first pod is caught before the second is replaced.
	probeEvery  = 4 * time.Second
	probeMisses = 4
	// soak is how long the probes must go on answering after the last pod is ready.
	soak = 30 * time.Second
	// rollTimeout is how long a release may take, across every leader that works on it.
	rollTimeout = 15 * time.Minute
)

// workloads are the kinds that run pods and roll them.
var workloads = map[string]schema.GroupVersionResource{
	"DaemonSet":   {Group: "apps", Version: "v1", Resource: "daemonsets"},
	"Deployment":  {Group: "apps", Version: "v1", Resource: "deployments"},
	"StatefulSet": {Group: "apps", Version: "v1", Resource: "statefulsets"},
}

func isWorkload(o *unstructured.Unstructured) bool {
	_, ok := workloads[o.GetKind()]
	return ok && o.GroupVersionKind().Group == "apps"
}

func id(o *unstructured.Unstructured) string { return o.GetKind() + "/" + o.GetName() }

// byID indexes objects of one app, which are all in one namespace.
func byID(objs []*unstructured.Unstructured) map[string]*unstructured.Unstructured {
	out := make(map[string]*unstructured.Unstructured, len(objs))
	for _, o := range objs {
		out[id(o)] = o
	}
	return out
}

// live is the cluster as a roll uses it.
type live interface {
	// get returns the live object o names, or nil when there is none.
	get(ctx context.Context, o *unstructured.Unstructured) (*unstructured.Unstructured, error)
	// put makes the live object what o declares, or with dry only asks whether it could.
	put(ctx context.Context, o *unstructured.Unstructured, dry bool) error
	// drop deletes an object owned by an explicitly deleted app (never called by roll).
	drop(ctx context.Context, o *unstructured.Unstructured) error
	// list returns every workload in a namespace.
	list(ctx context.Context, ns string) ([]*unstructured.Unstructured, error)
	// watch signals after each change to o until ctx ends.
	watch(ctx context.Context, o *unstructured.Unstructured) <-chan struct{}
}

// podStepper is an optional capability on live clusters that supports
// zero-downtime OnDelete pod-by-pod eviction via policy/v1 Eviction (never
// direct pod deletion) with observed pod UID preconditions.
type podStepper interface {
	listPods(ctx context.Context, ns string, selector map[string]string) ([]corev1.Pod, error)
	evictPod(ctx context.Context, ns, name string, uid types.UID) error
}

type cluster struct {
	dyn    dynamic.Interface
	cs     kubernetes.Interface
	mapper meta.RESTMapper
}

func newCluster(cfg *rest.Config) (*cluster, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &cluster{dyn: dyn, cs: cs, mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(dc))}, nil
}

func (c *cluster) listPods(ctx context.Context, ns string, selector map[string]string) ([]corev1.Pod, error) {
	if c.cs == nil {
		return nil, errors.New("cluster clientset unavailable for pod listing")
	}
	list, err := c.cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: k8slabels.SelectorFromSet(selector).String(),
	})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c *cluster) evictPod(ctx context.Context, ns, name string, uid types.UID) error {
	if c.cs == nil {
		return errors.New("cluster clientset unavailable for pod eviction")
	}
	ev := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
		DeleteOptions: &metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid},
		},
	}
	return c.cs.PolicyV1().Evictions(ns).Evict(ctx, ev)
}

// resource is o's own endpoint. A release is confined to its app's namespace, so a kind
// that lives outside any namespace is refused.
func (c *cluster) resource(o *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
	gvk := o.GroupVersionKind()
	m, err := c.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, err
	}
	if m.Scope.Name() != meta.RESTScopeNameNamespace {
		return nil, fmt.Errorf("%s is not in a namespace", id(o))
	}
	return c.dyn.Resource(m.Resource).Namespace(o.GetNamespace()), nil
}

func (c *cluster) get(ctx context.Context, o *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	r, err := c.resource(o)
	if err != nil {
		return nil, err
	}
	got, err := r.Get(ctx, o.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return got, err
}

func (c *cluster) drop(ctx context.Context, o *unstructured.Unstructured) error {
	r, err := c.resource(o)
	if err != nil {
		return err
	}
	err = r.Delete(ctx, o.GetName(), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (c *cluster) put(ctx context.Context, o *unstructured.Unstructured, dry bool) error {
	r, err := c.resource(o)
	if err != nil {
		return err
	}
	var how []string
	if dry {
		how = []string{metav1.DryRunAll}
	}
	return again.RetryOnConflict(again.DefaultBackoff, func() error {
		cur, err := c.get(ctx, o)
		if err != nil {
			return err
		}
		if cur == nil {
			_, err = r.Create(ctx, o, metav1.CreateOptions{FieldManager: fieldManager, DryRun: how})
			return err
		}
		next := replace(cur, o)
		if reflect.DeepEqual(next.Object, cur.Object) {
			return nil
		}
		_, err = r.Update(ctx, next, metav1.UpdateOptions{FieldManager: fieldManager, DryRun: how})
		return err
	})
}

func (c *cluster) list(ctx context.Context, ns string) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for kind, gvr := range workloads {
		l, err := c.dyn.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list %s in %s: %w", kind, ns, err)
		}
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	}
	return out, nil
}

func (c *cluster) watch(ctx context.Context, o *unstructured.Unstructured) <-chan struct{} {
	ch := make(chan struct{}, 1)
	signal := func() {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	go func() {
		for ctx.Err() == nil {
			w, err := c.dyn.Resource(workloads[o.GetKind()]).Namespace(o.GetNamespace()).
				Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + o.GetName()})
			if err == nil {
				signal() // whatever changed before the watch opened
				for range w.ResultChan() {
					signal()
				}
			}
			select { // the server closes a watch now and then
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}()
	return ch
}

// replace is cur made to say exactly what want declares. What stays is what a release
// does not own: status, the server's own metadata, labels and annotations want does not
// name, a restart somebody asked for, and two values the cluster assigns, a replica
// count want leaves to an autoscaler and a Service's addresses.
func replace(cur, want *unstructured.Unstructured) *unstructured.Unstructured {
	out := cur.DeepCopy()
	want = want.DeepCopy()
	for k := range out.Object {
		if k != "apiVersion" && k != "kind" && k != "metadata" && k != "status" {
			delete(out.Object, k)
		}
	}
	for k, v := range want.Object {
		if k != "metadata" && k != "status" {
			out.Object[k] = v
		}
	}
	if l := over(cur.GetLabels(), want.GetLabels()); len(l) > 0 {
		out.SetLabels(l)
	}
	if a := over(cur.GetAnnotations(), want.GetAnnotations()); len(a) > 0 {
		out.SetAnnotations(a)
	}
	keep := func(path ...string) {
		if _, declared, _ := unstructured.NestedFieldNoCopy(out.Object, path...); declared {
			return
		}
		if v, ok, _ := unstructured.NestedFieldCopy(cur.Object, path...); ok {
			_ = unstructured.SetNestedField(out.Object, v, path...)
		}
	}
	switch {
	case isWorkload(want):
		if want.GetKind() != "DaemonSet" {
			keep("spec", "replicas")
		}
		keep("spec", "template", "metadata", "annotations", restartedAnnotation)
	case want.GetKind() == "Service":
		for _, f := range []string{"clusterIP", "clusterIPs", "ipFamilies", "ipFamilyPolicy", "healthCheckNodePort"} {
			keep("spec", f)
		}
	}
	return out
}

func over(a, b map[string]string) map[string]string {
	out := maps.Clone(a)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, b)
	return out
}

// held is why CD must leave an app alone, or empty.
func held(ctx context.Context, c live, objs []*unstructured.Unstructured) (string, error) {
	for _, o := range objs {
		if !isWorkload(o) {
			continue
		}
		cur, err := c.get(ctx, o)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", id(o), err)
		}
		if cur == nil {
			continue
		}
		if why, on := cur.GetAnnotations()[holdAnnotation]; on {
			return fmt.Sprintf("%s is on hold: %s", id(o), why), nil
		}
	}
	return "", nil
}

// refusedError is a release CD itself will not write.
type refusedError struct{ why string }

func (e *refusedError) Error() string { return e.why }

// admit refuses, before anything is written, a release the cluster would not take, one
// that would write over an object nobody recorded, and one whose new workload would
// select another workload's pods.
func admit(ctx context.Context, c live, app string, was, want []*unstructured.Unstructured) error {
	mine := byID(was)
	for _, o := range want {
		if mine[id(o)] == nil {
			cur, err := c.get(ctx, o)
			switch {
			case err != nil:
				return fmt.Errorf("read %s: %w", id(o), err)
			case cur != nil && cur.GetLabels()[appLabel] != app:
				return &refusedError{fmt.Sprintf("%s already runs and is not part of %s; adopt it first", id(o), app)}
			case cur == nil && isWorkload(o):
				other, err := rival(ctx, c, o)
				if err != nil {
					return err
				}
				if other != "" {
					return &refusedError{fmt.Sprintf("%s would select the pods of the live %s", id(o), other)}
				}
			}
		}
		if err := c.put(ctx, o, true); err != nil {
			return fmt.Errorf("the cluster refuses %s: %w", id(o), err)
		}
	}
	return nil
}

// rival names the live workload whose pods o would also select, if there is one.
func rival(ctx context.Context, c live, o *unstructured.Unstructured) (string, error) {
	mine, _, _ := unstructured.NestedStringMap(o.Object, "spec", "selector", "matchLabels")
	if len(mine) == 0 {
		return "", nil
	}
	all, err := c.list(ctx, o.GetNamespace())
	if err != nil {
		return "", err
	}
	sel := k8slabels.SelectorFromSet(mine)
	for _, w := range all {
		theirs, _, _ := unstructured.NestedStringMap(w.Object, "spec", "template", "metadata", "labels")
		if sel.Matches(k8slabels.Set(theirs)) {
			return id(w), nil
		}
	}
	return "", nil
}

// errStopped is a roll this process did not finish. It is not a verdict: the release is
// still rolling and the next leader goes on with it.
var errStopped = errors.New("stopped before the roll ended")

// roll writes want over was, one workload at a time. Every write is of a whole object, so
// a leader that takes over a roll half way repeats it from the start and changes nothing
// that is already done. check is nil when the addresses did not answer beforehand: the
// release may be the repair.
func roll(ctx context.Context, c live, was, want []*unstructured.Unstructured, limit time.Time, check func(context.Context) error) error {
	timed, stop := context.WithDeadline(ctx, limit)
	defer stop()
	rolling, cancel := context.WithCancelCause(timed)
	defer cancel(nil)
	if check != nil {
		go watchProbes(rolling, cancel, probeEvery, check)
	}
	err := write(rolling, c, was, want)
	if err == nil && check != nil {
		select {
		case <-time.After(soak):
		case <-rolling.Done():
			err = context.Cause(rolling)
		}
	}
	if ctx.Err() != nil {
		return errStopped
	}
	if err == nil {
		return nil
	}
	back, done := context.WithTimeout(ctx, time.Minute)
	defer done()
	if undo := restore(back, c, was, want); undo != nil {
		return fmt.Errorf("%w; NOT put back: %w", err, undo)
	}
	return fmt.Errorf("%w; put back as it was", err)
}

// write puts everything that is not a workload, then each workload in turn.
func write(ctx context.Context, c live, was, want []*unstructured.Unstructured) error {
	before := byID(was)
	for _, o := range want {
		if !isWorkload(o) {
			if err := c.put(ctx, o, false); err != nil {
				return fmt.Errorf("write %s: %w", id(o), err)
			}
		}
	}
	for _, o := range want {
		if !isWorkload(o) {
			continue
		}
		if err := c.put(ctx, o, false); err != nil {
			return fmt.Errorf("write %s: %w", id(o), err)
		}
		if old := before[id(o)]; old != nil && reflect.DeepEqual(old.Object, o.Object) {
			continue // this release does not change it, so its state is not this release's doing
		}
		if isOnDeleteWorkload(o) {
			if stepper, ok := c.(podStepper); ok {
				if err := stepOnDelete(ctx, c, stepper, o); err != nil {
					return err
				}
			}
		}
		if err := settle(ctx, c, o); err != nil {
			return err
		}
	}
	return nil
}

// restore writes back every object the release changed.
func restore(ctx context.Context, c live, was, want []*unstructured.Unstructured) error {
	after := byID(want)
	var errs []error
	for _, o := range was {
		if n := after[id(o)]; n == nil || reflect.DeepEqual(n.Object, o.Object) {
			continue
		}
		if err := c.put(ctx, o, false); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id(o), err))
		}
	}
	return errors.Join(errs...)
}

// settle waits until o has rolled out. It reads again on each change, and says what is
// unfinished when ctx ends, with the cause.
func settle(ctx context.Context, c live, o *unstructured.Unstructured) error {
	watching, stop := context.WithCancel(ctx)
	defer stop()
	moved := c.watch(watching, o)
	waiting := "not read yet"
	for {
		status, message, err := healthOf(ctx, c, o)
		switch {
		case err != nil:
			waiting = err.Error()
		case status == health.HealthStatusHealthy:
			return nil
		case status == health.HealthStatusDegraded:
			return fmt.Errorf("%s did not roll out: %s", id(o), message)
		default:
			waiting = message
		}
		select {
		case <-moved:
		case <-ctx.Done():
			return fmt.Errorf("%s did not finish rolling out: %w (%s)", id(o), context.Cause(ctx), waiting)
		}
	}
}

func healthOf(ctx context.Context, c live, o *unstructured.Unstructured) (health.HealthStatusCode, string, error) {
	cur, err := c.get(ctx, o)
	if err != nil {
		return health.HealthStatusUnknown, "", err
	}
	if cur == nil {
		return health.HealthStatusMissing, id(o) + " does not exist", nil
	}
	h, err := health.GetResourceHealth(cur, nil)
	if err != nil {
		return health.HealthStatusUnknown, "", err
	}
	if h == nil {
		return health.HealthStatusHealthy, "", nil
	}
	return h.Status, h.Message, nil
}

// answers reports the first address that does not answer below 500.
func answers(ctx context.Context, urls []string) error {
	for _, u := range urls {
		if err := answer(ctx, u); err != nil {
			return fmt.Errorf("%s stopped answering: %w", u, err)
		}
	}
	return nil
}

func answer(ctx context.Context, u string) error {
	ctx, cancel := context.WithTimeout(ctx, probeEvery)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	// A kept connection would stay on the pod it first reached and never see the new one.
	req.Close = true
	resp, err := probeClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// probeClient answers a redirect as it came: one is an answer.
var probeClient = func() *http.Client {
	c := egress.Client(probeEvery)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}()

// watchProbes cancels the roll, with the cause, when check misses probeMisses in a row.
func watchProbes(ctx context.Context, cancel context.CancelCauseFunc, every time.Duration, check func(context.Context) error) {
	t := time.NewTicker(every)
	defer t.Stop()
	misses := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := check(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			misses = 0
			continue
		}
		if misses++; misses >= probeMisses {
			cancel(err)
			return
		}
	}
}

// containers calls f with each container of a workload, init containers last.
func containers(o *unstructured.Unstructured, f func(c map[string]any)) {
	for _, list := range []string{"containers", "initContainers"} {
		v, _, _ := unstructured.NestedFieldNoCopy(o.Object, "spec", "template", "spec", list)
		items, _ := v.([]any)
		for _, it := range items {
			if c, ok := it.(map[string]any); ok {
				f(c)
			}
		}
	}
}

// used lists the images a release runs. The first is the app's own: the first container
// of its first workload.
func used(objs []*unstructured.Unstructured) []Used {
	out := []Used{}
	for _, o := range objs {
		if !isWorkload(o) {
			continue
		}
		containers(o, func(c map[string]any) {
			name, _ := c["name"].(string)
			image, _ := c["image"].(string)
			out = append(out, Used{Workload: id(o), Container: name, Image: image})
		})
	}
	return out
}

// onDeletePollInterval controls the wait cadence when stepping OnDelete pods.
// Tests shrink this to run deterministically in milliseconds.
var onDeletePollInterval = 500 * time.Millisecond

// isOnDeleteWorkload reports whether o is a StatefulSet or DaemonSet whose
// updateStrategy.type is OnDelete.
func isOnDeleteWorkload(o *unstructured.Unstructured) bool {
	if o == nil || (o.GetKind() != "StatefulSet" && o.GetKind() != "DaemonSet") {
		return false
	}
	t, _, _ := unstructured.NestedString(o.Object, "spec", "updateStrategy", "type")
	return t == "OnDelete"
}

// stepOnDelete rotates pods of an OnDelete StatefulSet or DaemonSet one at a
// time using policy/v1 Eviction with the observed pod UID (never direct pod
// delete). Unready/standby pods rotate first, followed by highest StatefulSet
// ordinal descending. Each evicted pod's replacement must become Ready and
// remain Ready for minReadySeconds before advancing; any pod failure or probe
// cancellation halts immediately so roll() restores the prior release.
func stepOnDelete(ctx context.Context, c live, stepper podStepper, o *unstructured.Unstructured) error {
	ns := o.GetNamespace()
	cur, err := waitWorkloadObserved(ctx, c, o)
	if err != nil {
		return err
	}
	selector, _, _ := unstructured.NestedStringMap(cur.Object, "spec", "selector", "matchLabels")
	if len(selector) == 0 {
		return nil
	}
	minReadySec, _, _ := unstructured.NestedInt64(cur.Object, "spec", "minReadySeconds")
	minReady := time.Duration(max(minReadySec, 0)) * time.Second
	targetRev := workloadTargetRevision(cur)

	pods, err := stepper.listPods(ctx, ns, selector)
	if err != nil {
		return fmt.Errorf("%s onDelete list pods: %w", id(o), err)
	}
	var stale []corev1.Pod
	for _, p := range pods {
		if p.DeletionTimestamp != nil {
			continue
		}
		if targetRev != "" && podRevision(&p) == targetRev {
			continue
		}
		stale = append(stale, p)
	}
	if len(stale) == 0 {
		return nil
	}

	// Standby / unready pods first, then highest StatefulSet ordinal first,
	// then deterministic name order.
	slices.SortFunc(stale, func(a, b corev1.Pod) int {
		aReady, bReady := isPodReady(&a), isPodReady(&b)
		if aReady != bReady {
			if !aReady {
				return -1
			}
			return 1
		}
		ao, aHas := podOrdinal(a.Name)
		bo, bHas := podOrdinal(b.Name)
		if aHas && bHas && ao != bo {
			if ao > bo {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})

	isSTS := o.GetKind() == "StatefulSet"
	for _, p := range stale {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%s onDelete halted before evicting %s: %w", id(o), p.Name, context.Cause(ctx))
		}
		if err := evictWithPDBRetry(ctx, stepper, ns, p.Name, p.UID); err != nil {
			return fmt.Errorf("%s onDelete evict %s: %w", id(o), p.Name, err)
		}
		if err := waitReplacementPodReady(ctx, stepper, ns, selector, isSTS, p, targetRev, minReady); err != nil {
			return fmt.Errorf("%s onDelete replacement for %s: %w", id(o), p.Name, err)
		}
	}
	return nil
}

// waitWorkloadObserved reads the live workload until the controller observes
// the new generation (and populates status.updateRevision on StatefulSet).
func waitWorkloadObserved(ctx context.Context, c live, o *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	for {
		cur, err := c.get(ctx, o)
		if err != nil {
			return nil, fmt.Errorf("read %s for onDelete: %w", id(o), err)
		}
		if cur == nil {
			return nil, fmt.Errorf("%s does not exist", id(o))
		}
		obs, _, _ := unstructured.NestedInt64(cur.Object, "status", "observedGeneration")
		if cur.GetGeneration() == 0 || obs >= cur.GetGeneration() {
			if cur.GetKind() != "StatefulSet" || workloadTargetRevision(cur) != "" {
				return cur, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%s controller did not observe update: %w", id(o), context.Cause(ctx))
		case <-time.After(onDeletePollInterval):
		}
	}
}

func workloadTargetRevision(o *unstructured.Unstructured) string {
	if rev, _, _ := unstructured.NestedString(o.Object, "status", "updateRevision"); strings.TrimSpace(rev) != "" {
		return strings.TrimSpace(rev)
	}
	if rev, _, _ := unstructured.NestedString(o.Object, "metadata", "annotations", "deploy.hanzo.ai/target-revision"); strings.TrimSpace(rev) != "" {
		return strings.TrimSpace(rev)
	}
	return ""
}

func podRevision(p *corev1.Pod) string {
	if rev := strings.TrimSpace(p.Labels["controller-revision-hash"]); rev != "" {
		return rev
	}
	return strings.TrimSpace(p.Labels["pod-template-hash"])
}

func podOrdinal(name string) (int, bool) {
	idx := strings.LastIndexByte(name, '-')
	if idx < 0 || idx == len(name)-1 {
		return 0, false
	}
	n, err := strconv.Atoi(name[idx+1:])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func isPodReady(p *corev1.Pod) bool {
	if p == nil || p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func podReadySince(p *corev1.Pod) (time.Time, bool) {
	if !isPodReady(p) {
		return time.Time{}, false
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			if !cond.LastTransitionTime.IsZero() {
				return cond.LastTransitionTime.Time, true
			}
			return time.Now(), true
		}
	}
	return time.Time{}, false
}

func podTerminalFailure(p *corev1.Pod) string {
	if p == nil {
		return ""
	}
	if p.Status.Phase == corev1.PodFailed {
		return cmpReason(p.Status.Reason, p.Status.Message, "pod failed")
	}
	for _, st := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
		if st.State.Waiting != nil {
			switch st.State.Waiting.Reason {
			case "CrashLoopBackOff", "ErrImagePull", "ImagePullBackOff",
				"CreateContainerConfigError", "InvalidImageName", "RunContainerError":
				return fmt.Sprintf("container %s: %s (%s)", st.Name, st.State.Waiting.Reason, st.State.Waiting.Message)
			}
		}
	}
	return ""
}

func cmpReason(reason, msg, fallback string) string {
	if reason != "" && msg != "" {
		return reason + ": " + msg
	}
	if reason != "" {
		return reason
	}
	if msg != "" {
		return msg
	}
	return fallback
}

func evictWithPDBRetry(ctx context.Context, stepper podStepper, ns, name string, uid types.UID) error {
	for {
		err := stepper.evictPod(ctx, ns, name, uid)
		switch {
		case err == nil || apierrors.IsNotFound(err) || apierrors.IsConflict(err):
			return nil
		case apierrors.IsTooManyRequests(err):
			// PDB currently blocking eviction; wait and retry until PDB allows or ctx ends.
			select {
			case <-ctx.Done():
				return fmt.Errorf("blocked by PDB: %w", context.Cause(ctx))
			case <-time.After(onDeletePollInterval):
			}
		default:
			return err
		}
	}
}

func waitReplacementPodReady(
	ctx context.Context,
	stepper podStepper,
	ns string,
	selector map[string]string,
	isSTS bool,
	evicted corev1.Pod,
	targetRev string,
	minReady time.Duration,
) error {
	var firstReadyAt time.Time
	for {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		pods, err := stepper.listPods(ctx, ns, selector)
		if err != nil {
			return fmt.Errorf("list pods: %w", err)
		}
		var rep *corev1.Pod
		for i := range pods {
			cand := &pods[i]
			if cand.UID == evicted.UID || cand.DeletionTimestamp != nil {
				continue
			}
			if isSTS {
				if cand.Name != evicted.Name {
					continue
				}
			} else if evicted.Spec.NodeName != "" && cand.Spec.NodeName != evicted.Spec.NodeName {
				continue
			}
			if targetRev != "" && podRevision(cand) != targetRev {
				continue
			}
			rep = cand
			break
		}
		if rep != nil {
			if failMsg := podTerminalFailure(rep); failMsg != "" {
				return errors.New(failMsg)
			}
			if readyAt, ok := podReadySince(rep); ok {
				if firstReadyAt.IsZero() {
					firstReadyAt = readyAt
				}
				if minReady <= 0 || time.Since(firstReadyAt) >= minReady {
					return nil
				}
			} else {
				firstReadyAt = time.Time{}
			}
		} else {
			firstReadyAt = time.Time{}
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(onDeletePollInterval):
		}
	}
}
