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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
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

type cluster struct {
	dyn    dynamic.Interface
	mapper meta.RESTMapper
}

func newCluster(cfg *rest.Config) (*cluster, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &cluster{dyn: dyn, mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(dc))}, nil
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
