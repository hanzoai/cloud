package deploy

// releases.go — the two writes that give CD something to do: adopt an app, release it.
// A rollback is the sync beside them (dashboard.go), a release of what an earlier one
// declared.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"zap-proto.io/zip"
)

// historyMax caps how many releases a read answers.
const historyMax = 50

// registerReleaseRoutes declares the ops of this file.
func registerReleaseRoutes(app cloud.Router, s *cloud.Service[state]) {
	g := app.Group("/v1/cd/applications")
	o := ops{s: s}
	g.Post("/:name/adopt", o.adopt)
	g.Get("/:name/releases", o.listReleases)
	g.Post("/:name/releases", o.createRelease)
}

// objectRef names one live object of an app.
type objectRef struct {
	// APIVersion is the object's group and version, such as apps/v1.
	APIVersion string `json:"apiVersion"`
	// Kind is the object's kind, such as Deployment.
	Kind string `json:"kind"`
	// Name is the object's name in the app's namespace.
	Name string `json:"name"`
}

// adoptIn names what an app is made of.
type adoptIn struct {
	// Name is the app, from the path: a DNS-1123 label.
	Name string `json:"name"`
	// Namespace is where every object of the app lives.
	Namespace string `json:"namespace"`
	// Objects are the live objects the app is made of, its main workload first.
	Objects []objectRef `json:"objects"`
	// Probe are the addresses that must go on answering below 500 while a release of
	// the app rolls out. A release that breaks one is put back.
	Probe []string `json:"probe,omitempty"`
}

// releaseIn is a change to an app: new images, new objects, or both.
type releaseIn struct {
	// Name is the app, from the path.
	Name string `json:"name"`
	// Images are the containers to change, by container name, each to an image pinned
	// by digest (name@sha256:...).
	Images map[string]string `json:"images,omitempty"`
	// Objects are whole Kubernetes objects. Each replaces the app's object of the same
	// kind and name, or joins the app. Objects not named stay as they are.
	Objects []map[string]any `json:"objects,omitempty"`
	// Note says why, for whoever reads the history.
	Note string `json:"note,omitempty"`
	// Commit is the source commit the images were built from.
	Commit string `json:"commit,omitempty"`
}

// ReleaseImage is the image one container of one workload runs.
type ReleaseImage struct {
	// Workload is the kind and name of the workload, as Deployment/cloud.
	Workload string `json:"workload"`
	// Container is the container's name.
	Container string `json:"container"`
	// Image is the reference the release declares for it.
	Image string `json:"image"`
}

// AppRelease is one release of an app.
type AppRelease struct {
	// Number orders the app's releases. A sync names it to roll back to it.
	Number int64 `json:"number"`
	// State is pending, rolling, live, failed or superseded. Live is one that reached
	// the cluster whole, whether or not a newer one has replaced it since.
	State string `json:"state"`
	// Current is whether this is the release the cluster is kept at.
	Current bool `json:"current"`
	// Reason says why a failed release failed, and whether it was put back.
	Reason string `json:"reason,omitempty"`
	// Author is who made it.
	Author string `json:"author"`
	// Note is what they said of it.
	Note string `json:"note,omitempty"`
	// Commit is the source commit it was built from, where it was given.
	Commit string `json:"commit,omitempty"`
	// Images are the images it runs, the app's own first.
	Images []ReleaseImage `json:"images"`
	// CreatedAt is when it was made, RFC 3339.
	CreatedAt string `json:"createdAt"`
	// StartedAt is when the leader began to roll it out. Absent until then.
	StartedAt string `json:"startedAt,omitempty"`
	// FinishedAt is when it became live or failed. Absent until then.
	FinishedAt string `json:"finishedAt,omitempty"`
}

// AppReleases is an app's history.
type AppReleases struct {
	// Name is the app.
	Name string `json:"name"`
	// Releases are its newest fifty, newest first.
	Releases []AppRelease `json:"releases"`
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (c Cut) view(current int64) AppRelease {
	images := make([]ReleaseImage, len(c.Images))
	for i, u := range c.Images {
		images[i] = ReleaseImage(u)
	}
	return AppRelease{
		Number: c.Number, State: c.State, Current: c.Number == current, Reason: c.Reason,
		Author: c.Author, Note: c.Note, Commit: c.Commit, Images: images,
		CreatedAt: rfc3339(c.CreatedAt), StartedAt: rfc3339(c.StartedAt), FinishedAt: rfc3339(c.FinishedAt),
	}
}

// writer is the caller of a CD write: a platform SuperAdmin whose credential may sync.
func writer(ctx context.Context) (string, error) {
	if _, err := superAdminOf(ctx); err != nil {
		return "", err
	}
	if !grants(ctx, "sync") {
		return "", forbidden()
	}
	actor, _ := consoleUser(ctx)
	actor, _ = consoleActor(ctx, actor)
	return actor, nil
}

// storeError answers what the store refused.
func storeError(err error) error {
	var owned *ownedError
	var status *zip.HTTPError
	switch {
	case errors.As(err, &status):
		return err
	case errors.Is(err, errNoApp):
		return zip.ErrNotFound("no such app; adopt it first")
	case errors.Is(err, errBusy), errors.As(err, &owned):
		return zip.ErrConflict(err.Error())
	}
	return zip.Errorf(http.StatusServiceUnavailable, "deploy: the store did not answer: %v", err)
}

// AdoptDeployApplication puts an app that already runs under CD. It reads the named live
// objects and records them, exactly as they run, as the app's current release. The
// cluster is not changed.
//
// From then on CD keeps those objects at the current release: a change made around it is
// undone within five minutes, unless the workload is annotated hanzo.ai/hold. Adopting an
// app again records what runs now as a new release, which is how a change made by hand is
// kept, or an object is added.
//
// Every object must live in the app's namespace. A Secret is refused, since KMS holds
// those, and so is an object another controller owns or another app declares. A replica
// count something else scales is left to it. 404 names an object that does not run; 409
// is an app with a release still rolling out. Platform SuperAdmin only.
func (o ops) adopt(ctx context.Context, in *adoptIn) (*AppRelease, error) {
	actor, err := writer(ctx)
	if err != nil {
		return nil, err
	}
	name, err := appName(in.Name)
	if err != nil {
		return nil, err
	}
	if !appNameRE.MatchString(in.Namespace) {
		return nil, zip.ErrBadRequest("namespace is required")
	}
	for _, p := range in.Probe {
		if u, err := url.Parse(p); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, zip.ErrBadRequest("probe " + p + " is not an http address")
		}
	}
	c, err := o.s.State.engine.cluster()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "deploy: no cluster: %v", err)
	}
	var objs []*unstructured.Unstructured
	for _, r := range in.Objects {
		want := &unstructured.Unstructured{Object: map[string]any{"apiVersion": r.APIVersion, "kind": r.Kind}}
		want.SetName(r.Name)
		want.SetNamespace(in.Namespace)
		if err := permitted(want, in.Namespace); err != nil {
			return nil, err
		}
		cur, err := c.get(ctx, want)
		if err != nil {
			return nil, k8sErr(o.s, "get", err)
		}
		if cur == nil {
			return nil, zip.ErrNotFound(id(want) + " does not run in " + in.Namespace)
		}
		if owner := metav1.GetControllerOf(cur); owner != nil {
			return nil, zip.ErrConflict(id(want) + " is written by " + owner.Kind + "/" + owner.Name)
		}
		objs = append(objs, declared(cur))
	}
	if err := complete(objs); err != nil {
		return nil, err
	}
	cut, err := o.s.State.store.record(ctx, App{Name: name, Namespace: in.Namespace, Probe: in.Probe},
		Cut{Author: actor, Note: "adopted as it runs"}, objs)
	if err != nil {
		return nil, storeError(err)
	}
	o.s.Log.Info("cd: adopted", "app", name, "namespace", in.Namespace, "release", cut.Number, "objects", len(objs), "actor", actor)
	o.s.State.engine.nudge(o.s.Coord)
	v := cut.view(cut.Number)
	return &v, nil
}

// CreateDeployRelease releases a change to an app: images by container name, whole
// objects, or both. It answers at once with the release, pending; read the app's
// releases for how it ends.
//
// The leader rolls it out one workload at a time and waits for every pod to be ready. The
// app's probes must go on answering throughout and for thirty seconds after. If a pod
// does not come up, a probe stops, or fifteen minutes pass, the release that was live is
// written back and this one is failed with the reason. A release the cluster would refuse
// fails before anything is written. A newer release supersedes one still pending, and
// keeps its changes.
//
// An image must be pinned by digest. An object must live in the app's namespace and be no
// Secret. Nothing is ever deleted. 404 is an app nobody adopted. Platform SuperAdmin only.
//
// Example: {"name": "cloud", "images": {"cloud": "ghcr.io/hanzoai/cloud@sha256:2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"}, "commit": "44cefd58b9"}
func (o ops) createRelease(ctx context.Context, in *releaseIn) (*AppRelease, error) {
	actor, err := writer(ctx)
	if err != nil {
		return nil, err
	}
	name, err := appName(in.Name)
	if err != nil {
		return nil, err
	}
	if len(in.Images) == 0 && len(in.Objects) == 0 {
		return nil, zip.ErrBadRequest("a release changes images or objects; name one")
	}
	raw, err := json.Marshal(in.Objects)
	if err != nil {
		return nil, zip.ErrBadRequest("objects: " + err.Error())
	}
	objs, err := decode(raw)
	if err != nil {
		return nil, zip.ErrBadRequest("objects: " + err.Error())
	}
	return o.cut(ctx, Cut{App: name, Author: actor, Note: in.Note, Commit: in.Commit}, func(was []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
		next, err := merge(name, was, objs)
		if err != nil {
			return nil, err
		}
		if err := setImages(next, in.Images); err != nil {
			return nil, err
		}
		return next, complete(next)
	})
}

// cut queues a release and wakes the leader.
func (o ops) cut(ctx context.Context, c Cut, change func([]*unstructured.Unstructured) ([]*unstructured.Unstructured, error)) (*AppRelease, error) {
	made, err := o.s.State.store.add(ctx, c, change)
	if err != nil {
		return nil, storeError(err)
	}
	o.s.Log.Info("cd: released", "app", made.App, "release", made.Number, "note", made.Note, "actor", made.Author)
	o.s.State.engine.nudge(o.s.Coord)
	v := made.view(0)
	return &v, nil
}

// ListDeployReleases lists an app's releases, newest first: what each ran, who made it,
// and how it ended.
//
// Scoped as the application is: a SuperAdmin reads any app, an org member only an app in
// its own org's namespaces, and any other name is a 404.
func (o ops) listReleases(ctx context.Context, in *appRef) (*AppReleases, error) {
	sc, err := scopeOf(ctx)
	if err != nil {
		return nil, err
	}
	name, err := appName(in.Name)
	if err != nil {
		return nil, err
	}
	a, ok, err := o.cdApp(ctx, sc, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zip.ErrNotFound("no such app")
	}
	cuts, err := o.s.State.store.cuts(ctx, a.Name, historyMax)
	if err != nil {
		return nil, storeError(err)
	}
	out := &AppReleases{Name: a.Name, Releases: make([]AppRelease, len(cuts))}
	for i, c := range cuts {
		out.Releases[i] = c.view(a.Current)
	}
	return out, nil
}

// permitted refuses an object CD must not hold.
func permitted(o *unstructured.Unstructured, namespace string) error {
	switch {
	case o.GetAPIVersion() == "" || o.GetKind() == "" || o.GetName() == "":
		return zip.ErrBadRequest("an object needs apiVersion, kind and name")
	case o.GetKind() == "Secret":
		return zip.ErrBadRequest("Secret/" + o.GetName() + ": secrets live in KMS, not in a release")
	case o.GetNamespace() != namespace:
		return zip.ErrBadRequest(id(o) + " is not in the app's namespace, " + namespace)
	}
	return nil
}

// complete refuses a release with no workload or with one object twice.
func complete(objs []*unstructured.Unstructured) error {
	if !slices.ContainsFunc(objs, isWorkload) {
		return zip.ErrBadRequest("an app needs a Deployment, StatefulSet or DaemonSet")
	}
	if len(byID(objs)) != len(objs) {
		return zip.ErrBadRequest("an object is named twice")
	}
	return nil
}

// declared is a live object as a release would declare it: without what the server or
// another controller wrote.
func declared(cur *unstructured.Unstructured) *unstructured.Unstructured {
	out := cur.DeepCopy()
	delete(out.Object, "status")
	out.Object["metadata"] = map[string]any{"name": cur.GetName(), "namespace": cur.GetNamespace()}
	if l := cur.GetLabels(); len(l) > 0 {
		out.SetLabels(l)
	}
	kept := map[string]string{}
	for k, v := range cur.GetAnnotations() {
		if k != "kubectl.kubernetes.io/last-applied-configuration" && k != "deployment.kubernetes.io/revision" &&
			k != "deprecated.daemonset.template.generation" {
			kept[k] = v
		}
	}
	if len(kept) > 0 {
		out.SetAnnotations(kept)
	}
	if isWorkload(cur) {
		unstructured.RemoveNestedField(out.Object, "spec", "template", "metadata", "annotations", restartedAnnotation)
		if slices.ContainsFunc(cur.GetManagedFields(), func(f metav1.ManagedFieldsEntry) bool { return f.Subresource == "scale" }) {
			unstructured.RemoveNestedField(out.Object, "spec", "replicas")
		}
	}
	return out
}

// merge lays objs over was by kind and name. One that joins the app carries appLabel, so
// CD can tell an object it made from one that was there before.
func merge(app string, was, objs []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	out := slices.Clone(was)
	at := map[string]int{}
	for i, o := range out {
		at[id(o)] = i
	}
	for _, o := range objs {
		if o.GetNamespace() == "" {
			o.SetNamespace(was[0].GetNamespace())
		}
		if err := permitted(o, was[0].GetNamespace()); err != nil {
			return nil, err
		}
		o = declared(o)
		i, known := at[id(o)]
		if known {
			if made := was[i].GetLabels()[appLabel]; made != "" {
				o.SetLabels(over(o.GetLabels(), map[string]string{appLabel: made}))
			}
			out[i] = o
			continue
		}
		o.SetLabels(over(o.GetLabels(), map[string]string{appLabel: app}))
		at[id(o)] = len(out)
		out = append(out, o)
	}
	return out, nil
}

var byDigest = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)

// setImages sets every container named in images, in every workload that has it.
func setImages(objs []*unstructured.Unstructured, images map[string]string) error {
	found := map[string]bool{}
	for _, ref := range images {
		if !byDigest.MatchString(ref) {
			return zip.ErrBadRequest("image " + ref + " is not pinned by digest (name@sha256:...)")
		}
	}
	for _, o := range objs {
		if !isWorkload(o) {
			continue
		}
		containers(o, func(c map[string]any) {
			name, _ := c["name"].(string)
			if ref, ok := images[name]; ok {
				c["image"], found[name] = ref, true
			}
		})
	}
	for name := range images {
		if !found[name] {
			return zip.ErrBadRequest(fmt.Sprintf("the app has no container %q", name))
		}
	}
	return nil
}

// earlier is the release number a sync names, which must be one that was live and is not
// the one that runs.
func earlier(a App, cuts []Cut, revision string) (int64, error) {
	for _, c := range cuts {
		if fmt.Sprint(c.Number) != strings.TrimSpace(revision) {
			continue
		}
		if c.Number == a.Current {
			return 0, zip.ErrConflict(a.Name + " already runs release " + revision)
		}
		if c.State != stateLive {
			return 0, zip.ErrConflict("release " + revision + " of " + a.Name + " was never live")
		}
		return c.Number, nil
	}
	return 0, zip.ErrConflict(a.Name + " has no release " + revision)
}
