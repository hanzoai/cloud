package deploy

// cd.go — reading CD's apps: GET /v1/cd, and their rows in the application list.
//
// Every answer is the store's (store.go), so each replica gives the same one. What a pass
// found of an app is there too: a read asks the cluster nothing.

import (
	"context"
	"errors"
	"strconv"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kube"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// recentMax caps the releases GET /v1/cd shows of each app.
const recentMax = 10

// CDApp is one app CD keeps: what it should run and what the last pass found.
type CDApp struct {
	// Name is the app.
	Name string `json:"name"`
	// Namespace is where its objects run.
	Namespace string `json:"namespace"`
	// Release is the number of the release the cluster is kept at.
	Release int64 `json:"release"`
	// Sync is Synced when the last pass left the cluster at Release, OutOfSync when a
	// write was refused, and Unknown before the first pass or while the app is on hold.
	Sync string `json:"sync"`
	// Health is the least healthy workload's state: Healthy, Progressing, Degraded,
	// Suspended, Missing or Unknown.
	Health string `json:"health"`
	// Reason says why the app is not Synced and Healthy.
	Reason string `json:"reason,omitempty"`
	// CheckedAt is when a pass last looked, RFC 3339. Absent before the first.
	CheckedAt string `json:"checkedAt,omitempty"`
	// Probe are the addresses a release must not break.
	Probe []string `json:"probe"`
	// Releases are the app's newest ten, newest first.
	Releases []AppRelease `json:"releases"`
}

// CDPlane is every app the caller may see.
type CDPlane struct {
	// Applications are the apps, by namespace then name. Empty, never null.
	Applications []CDApp `json:"applications"`
}

// GetDeployPlane lists the apps CD keeps: the release each one is held at, whether the
// cluster matches it, how healthy it is, and its newest releases with how each ended.
//
// An app is put here by POST /v1/cd/applications/{name}/adopt and changed by
// POST /v1/cd/applications/{name}/releases. This reads the store and nothing else, so it
// answers while the cluster does not.
//
// A platform SuperAdmin sees every app; an org member sees the apps in its own org's
// namespaces.
func (o ops) plane(ctx context.Context, _ *cloud.Unit) (*CDPlane, error) {
	sc, err := scopeOf(ctx)
	if err != nil {
		return nil, err
	}
	apps, err := o.cdApps(ctx, sc)
	if err != nil {
		return nil, err
	}
	recent, err := o.s.State.store.recent(ctx, recentMax)
	if err != nil {
		return nil, storeError(err)
	}
	out := &CDPlane{Applications: make([]CDApp, len(apps))}
	for i, a := range apps {
		row := CDApp{Name: a.Name, Namespace: a.Namespace, Release: a.Current, Sync: a.Sync, Health: a.Health,
			Reason: a.Reason, CheckedAt: rfc3339(a.CheckedAt), Probe: append([]string{}, a.Probe...), Releases: []AppRelease{}}
		for _, c := range recent[a.Name] {
			row.Releases = append(row.Releases, c.view(a.Current))
		}
		out.Applications[i] = row
	}
	return out, nil
}

// allowsCD reports whether an app is this scope's to see: any for a SuperAdmin, and for
// an org one in a namespace the platform derived for it (kube.Owns). A namespace that
// merely shares the org's name grants nothing: zen, zoo, team and hanzo are platform
// namespaces whatever an org is called.
func (sc scope) allowsCD(a App) bool {
	return sc.superAdmin || (sc.org != "" && kube.Owns(a.Namespace, sc.org))
}

func (o ops) cdApps(ctx context.Context, sc scope) ([]App, error) {
	all, err := o.s.State.store.apps(ctx)
	if err != nil {
		return nil, storeError(err)
	}
	out := make([]App, 0, len(all))
	for _, a := range all {
		if sc.allowsCD(a) {
			out = append(out, a)
		}
	}
	return out, nil
}

// cdApp finds one app by name. False is an app that is not there or not the caller's.
// When an exact match is absent and the scope has a home org, it also checks the
// org-qualified name (<org>-<name>) so tenants can address their own apps by bare slug.
func (o ops) cdApp(ctx context.Context, sc scope, name string) (App, bool, error) {
	a, err := o.s.State.store.app(ctx, name)
	if err == nil {
		if sc.allowsCD(a) {
			return a, true, nil
		}
		return App{}, false, nil
	}
	if !errors.Is(err, errNoApp) {
		return App{}, false, storeError(err)
	}
	if home := sc.home(); home != "" {
		qual := tenantCDAppName(home, name)
		if qual != name {
			if a, err = o.s.State.store.app(ctx, qual); err == nil && sc.allowsCD(a) {
				return a, true, nil
			} else if err != nil && !errors.Is(err, errNoApp) {
				return App{}, false, storeError(err)
			}
		}
	}
	return App{}, false, nil
}

// projectCDApp is an app as a row of the application list. Its revision is its release.
func projectCDApp(a App) argoApp {
	return argoApp{
		APIVersion: "argoproj.io/v1alpha1",
		Kind:       "Application",
		Metadata:   argoMeta{Name: a.Name, Namespace: a.Namespace, CreationTimestamp: rfc3339(a.CreatedAt)},
		Status: argoStatus{
			Sync:         argoSyncStatus{Status: a.Sync, Revision: strconv.FormatInt(a.Current, 10)},
			Health:       argoHealth{Status: a.Health},
			Resources:    []argoResourceStatus{},
			ReconciledAt: rfc3339(a.CheckedAt),
		},
	}
}

// detailCD is one app with the releases a sync may name to roll it back, oldest first as
// argocd orders them.
func (o ops) detailCD(ctx context.Context, a App) (*argoApp, error) {
	cuts, err := o.s.State.store.cuts(ctx, a.Name, historyMax)
	if err != nil {
		return nil, storeError(err)
	}
	app := projectCDApp(a)
	app.Status.History = []argoHistory{}
	for i := len(cuts) - 1; i >= 0; i-- {
		if c := cuts[i]; c.State == stateLive {
			app.Status.History = append(app.Status.History, argoHistory{ID: c.Number, Revision: strconv.FormatInt(c.Number, 10), DeployedAt: rfc3339(c.FinishedAt)})
		}
	}
	return &app, nil
}

// syncCD has the leader look at an app now or, given a revision, releases again what that
// earlier release declared.
func (o ops) syncCD(ctx context.Context, a App, actor, revision string) (*argoApp, error) {
	actor, org := consoleActor(ctx, actor)
	if revision == "" {
		o.s.State.engine.nudge(o.s.Coord)
	} else {
		cuts, err := o.s.State.store.cuts(ctx, a.Name, historyMax)
		if err != nil {
			return nil, storeError(err)
		}
		n, err := earlier(a, cuts, revision)
		if err != nil {
			return nil, err
		}
		objs, err := o.s.State.store.objects(ctx, a.Name, n)
		if err != nil {
			return nil, storeError(err)
		}
		if _, err := o.cut(ctx, Cut{App: a.Name, Author: actor, Note: "rolled back to release " + revision},
			func([]*unstructured.Unstructured) ([]*unstructured.Unstructured, error) { return objs, nil }); err != nil {
			return nil, err
		}
	}
	app, err := o.detailCD(ctx, a)
	if err != nil {
		return nil, err
	}
	o.s.Log.Info("cd: sync requested", "app", a.Name, "revision", revision, "actor", actor, "org", org)
	publishDeployEvent(org, "MODIFIED", app, nil)
	return app, nil
}

// treeCD is an app's objects as the flat ApplicationTree. A workload carries the app's
// health; anything else is healthy by existing.
func (o ops) treeCD(ctx context.Context, a App) (*argoTree, error) {
	if a.Current == 0 {
		return &argoTree{Nodes: []argoNode{}, OrphanedNodes: []argoNode{}, Hosts: []any{}}, nil
	}
	objs, err := o.s.State.store.objects(ctx, a.Name, a.Current)
	if err != nil {
		return nil, storeError(err)
	}
	out := &argoTree{Nodes: make([]argoNode, len(objs)), OrphanedNodes: []argoNode{}, Hosts: []any{}}
	for i, obj := range objs {
		gvk := obj.GroupVersionKind()
		h := argoHealth{Status: "Healthy"}
		if isWorkload(obj) {
			h = argoHealth{Status: a.Health, Message: a.Reason}
		}
		out.Nodes[i] = argoNode{
			argoResourceRef: argoResourceRef{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, Namespace: obj.GetNamespace(), Name: obj.GetName()},
			Health:          &h,
		}
	}
	return out, nil
}
