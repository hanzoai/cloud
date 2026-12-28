// stream.go — unified live Deploy / CD event publication via sdk/bus + sdk/zap
// and typed ZAP realtime descriptors at:
//   - GET /v1/cd/stream/applications
//   - GET /v1/cd/stream/applications/{name}/resource-tree
//
// ZERO per-request SSE loops, ZERO text/event-stream writers, ZERO per-app
// subscriber hubs. Every application update publishes compact JSON events onto
// sdk/bus (bus.Phys(org, "deploy.events")) and sdk/zap (org, "deploy.events")
// for live delivery over /v1/zap and /v1/ws.

package deploy

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/zap"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

// DeployEvent is the compact typed payload published onto sdk/bus and sdk/zap
// (topic "deploy.events") whenever an application or resource tree changes.
type DeployEvent struct {
	// Type is the watch or lifecycle event kind ("ADDED", "MODIFIED", "DELETED", "SYNCED").
	Type string `json:"type"`
	// Org is the owning tenant organization ("admin" for platform SuperAdmin fleet events).
	Org string `json:"org"`
	// Application carries the projected Application when this is an application event.
	Application *argoApp `json:"application,omitempty"`
	// Tree carries the projected ApplicationTree when this is a resource-tree event.
	Tree *argoTree `json:"tree,omitempty"`
	// Timestamp is the RFC3339Nano UTC time this event was emitted.
	Timestamp string `json:"timestamp"`
}

// deployApplicationsStream is returned by GET /v1/cd/stream/applications with
// the current scoped applications snapshot and canonical ZAP realtime metadata.
type deployApplicationsStream struct {
	// Applications holds the current tenant-scoped projected applications.
	Applications []argoApp `json:"applications"`
	// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap),
	// binary WebSocket fallback (/v1/ws), and canonical tenant subject.
	Realtime zap.Realtime `json:"realtime"`
}

// deployResourceTreeStream is returned by GET /v1/cd/stream/applications/{name}/resource-tree
// with the current ApplicationTree snapshot and canonical ZAP realtime metadata.
type deployResourceTreeStream struct {
	// Application is the resolved application name.
	Application string `json:"application"`
	// Tree holds the application's reconciled resource tree.
	Tree argoTree `json:"tree"`
	// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap),
	// binary WebSocket fallback (/v1/ws), and canonical tenant subject.
	Realtime zap.Realtime `json:"realtime"`
}

func deployTargetOrg(sc scope) string {
	if strings.TrimSpace(sc.org) != "" {
		return sc.org
	}
	return "admin"
}

// publishDeployEvent emits one compact DeployEvent onto sdk/bus and sdk/zap
// (topic "deploy.events") for live /v1/zap and /v1/ws subscribers.
func publishDeployEvent(org, typ string, app *argoApp, tree *argoTree) {
	if strings.TrimSpace(org) == "" {
		org = "admin"
	}
	raw, err := json.Marshal(DeployEvent{
		Type:        typ,
		Org:         org,
		Application: app,
		Tree:        tree,
		Timestamp:   time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err == nil {
		zap.PublishEvent(org, zap.TopicDeployEvents, raw)
	}
}

// collectScopedApps projects every App CR visible to sc identically to
// ListDeployApplications.
func collectScopedApps(s *cloud.Service[state], sc scope, ctx context.Context) []argoApp {
	out := []argoApp{}
	for _, ns := range sc.namespaces() {
		crs, err := listAppCRs(s, ctx, ns)
		if err != nil {
			s.Log.Warn("deploy stream: initial list failed", "namespace", ns, "err", err)
			continue
		}
		running := runningVersions(s, ctx, ns)
		for i := range crs {
			if !sc.allows(&crs[i]) {
				continue
			}
			out = append(out, projectApp(&crs[i], ns, running[crs[i].GetName()]))
		}
	}
	return out
}

// StreamDeployApplications returns the current tenant-scoped fleet applications
// snapshot plus the canonical binary ZAP realtime subscription descriptor
// (/v1/zap + /v1/ws) for live application updates. Fail-closed: 503 when no
// cluster client is configured, 403 without a validated scope.
func (o ops) streamApplications(ctx context.Context, _ *cloud.Unit) (*deployApplicationsStream, error) {
	if err := ready(o.s); err != nil {
		return nil, err
	}
	sc, err := scopeOf(ctx)
	if err != nil {
		return nil, err
	}
	apps := collectScopedApps(o.s, sc, ctx)
	return &deployApplicationsStream{
		Applications: apps,
		Realtime:     zap.Descriptor(deployTargetOrg(sc), zap.TopicDeployEvents),
	}, nil
}

// StreamDeployResourceTree returns one application's reconciled ApplicationTree
// snapshot plus the canonical binary ZAP realtime subscription descriptor
// (/v1/zap + /v1/ws) for live resource-tree updates. Fail-closed: 403 without a
// validated scope, 503 when no cluster client is configured, 404 for another
// tenant's or unknown application name.
func (o ops) streamResourceTree(ctx context.Context, in *appRef) (*deployResourceTreeStream, error) {
	sc, err := scopeOf(ctx)
	if err != nil {
		return nil, err
	}
	if err := ready(o.s); err != nil {
		return nil, err
	}
	name, err := appName(in.Name)
	if err != nil {
		return nil, err
	}
	t, err := o.resolve(ctx, sc, name)
	if err != nil {
		return nil, err
	}
	var tree argoTree
	switch {
	case t.site != nil:
		tree = siteTree()
	case t.cd != nil:
		made, err := o.treeCD(ctx, *t.cd)
		if err != nil {
			return nil, err
		}
		tree = *made
	default:
		tree = projectTree(buildTree(o.s, ctx, t.ns, name, t.cr))
	}
	return &deployResourceTreeStream{
		Application: name,
		Tree:        tree,
		Realtime:    zap.Descriptor(deployTargetOrg(sc), zap.TopicDeployEvents),
	}, nil
}

// streamEvent is one forwarded k8s watch event carrying the raw App CR.
type streamEvent struct {
	typ string
	ns  string
	obj *unstructured.Unstructured
}

// forwardWatch relays one namespace's App-CR watch onto events until ctx is
// canceled or the watch closes (server timeout / Stop). It stops its watcher on
// return and skips typed-nil or cross-tenant objects.
func forwardWatch(ctx context.Context, sc scope, ns string, watcher watch.Interface, events chan<- streamEvent) {
	defer watcher.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-watcher.ResultChan():
			if !ok {
				return
			}
			typ := watchType(e.Type)
			if typ == "" {
				continue
			}
			obj, ok := e.Object.(*unstructured.Unstructured)
			if !ok || obj == nil || obj.GetName() == "" {
				continue
			}
			if !sc.watches(obj) {
				continue
			}
			select {
			case events <- streamEvent{typ: typ, ns: ns, obj: obj}:
			case <-ctx.Done():
				return
			}
		}
	}
}

// watchType maps a k8s watch event type to the ArgoCD WatchType vocabulary.
// BOOKMARK and ERROR are not application changes → "" (skipped).
func watchType(t watch.EventType) string {
	switch t {
	case watch.Added, watch.Modified, watch.Deleted:
		return string(t)
	default:
		return ""
	}
}
