package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kube"
	"hanzo.ai/namespace"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"zap-proto.io/zip"
)

// exposePeer publishes deploy's release linkage and unified front-door release
// lifecycle onto the in-fleet peer plane so apps/ci and apps/platform delegate
// to /v1/cd without importing apps/deploy.
func exposePeer(s *cloud.Service[state]) {
	o := ops{s: s}
	cloud.Plane().Post("/deploy/releases", o.planeReleases,
		zip.WithOperationID(client.DeployReleases),
		zip.WithSummary("List deployment, sync, health, and rollback release state for the calling scope"))
	cloud.Plane().Post("/deploy/apply", o.planeApply,
		zip.WithOperationID(client.DeployApply),
		zip.WithSummary("Compile one front-door workload (image, fn, compose, chart, or k8s) into a /v1/cd release"))
	cloud.Plane().Post("/deploy/scale", o.planeScale,
		zip.WithOperationID(client.DeployScale),
		zip.WithSummary("Scale a tenant's /v1/cd application by queuing a release with updated replicas"))
	cloud.Plane().Post("/deploy/delete", o.planeDelete,
		zip.WithOperationID(client.DeployDelete),
		zip.WithSummary("Delete a tenant's /v1/cd application and tear down its owned workloads"))
	cloud.Plane().Post("/deploy/ingress", o.planeIngress,
		zip.WithOperationID(client.DeployIngress),
		zip.WithSummary("Update active ingress hosts on a tenant's /v1/cd application"))
	cloud.Plane().Post("/deploy/observe", o.planeObserve,
		zip.WithOperationID(client.DeployObserve),
		zip.WithSummary("Observe live release, health, phase, and endpoints of a tenant's /v1/cd application"))
}

func peerScope(ctx context.Context) (scope, string, error) {
	org, ok := cloud.Tenant(ctx)
	if !ok {
		return scope{}, "", zip.ErrForbidden("deploy peer: no org on the call")
	}
	if strings.EqualFold(org, authz.AdminOrg) {
		return scope{superAdmin: true}, authz.AdminOrg, nil
	}
	slug := namespace.Sanitize(org)
	if slug == "" {
		return scope{}, "", zip.ErrForbidden("deploy peer: invalid org scope")
	}
	return scope{org: slug}, slug, nil
}

// planeReleases resolves tenant scope from the attested peer-plane caller and
// delegates to liveWithScope — one rule, one projection.
func (o ops) planeReleases(ctx context.Context, in *client.DeployReleasesIn) (*client.DeployReleasesOut, error) {
	sc, _, err := peerScope(ctx)
	if err != nil {
		return nil, err
	}
	var q liveQuery
	if in != nil {
		q.Service = strings.TrimSpace(in.Service)
		q.Commit = strings.TrimSpace(in.Commit)
	}
	lv, err := o.liveWithScope(ctx, sc, &q)
	if err != nil {
		return nil, err
	}
	out := &client.DeployReleasesOut{
		Live:     lv.Live,
		Releases: make([]client.DeployRelease, 0, len(lv.Services)),
	}
	for _, row := range lv.Services {
		imgs := make([]client.DeployImage, 0, len(row.Images))
		for _, im := range row.Images {
			imgs = append(imgs, toDeployImage(im))
		}
		rel := client.DeployRelease{
			Service:   row.Name,
			Namespace: row.Namespace,
			Revision:  row.Revision,
			Sync:      row.Sync,
			Health:    row.Health,
			SyncedAt:  row.SyncedAt,
			Converged: row.Converged,
			Drift:     append([]string{}, row.Drift...),
			Images:    imgs,
		}
		if rel.Drift == nil {
			rel.Drift = []string{}
		}
		if row.Declared != nil {
			d := toDeployImage(*row.Declared)
			rel.Pinned = &d
		}
		if len(imgs) > 0 {
			l := imgs[0]
			rel.Live = &l
		}
		if row.Previous != nil {
			p := toDeployImage(*row.Previous)
			rel.Previous = &p
		}
		out.Releases = append(out.Releases, rel)
	}
	return out, nil
}

func toDeployImage(im Image) client.DeployImage {
	return client.DeployImage{
		Ref:        im.Ref,
		Repository: im.Repository,
		Tag:        im.Tag,
		Digest:     im.Digest,
		Commit:     im.Commit,
		Repo:       im.Repo,
	}
}

// planeApply compiles a front-door workload (image, fn, compose, chart, or k8s)
// into a /v1/cd release scoped strictly to the attested peer-plane tenant.
func (o ops) planeApply(ctx context.Context, in *client.DeployApplyPeerIn) (*client.DeployApplyOut, error) {
	sc, actor, err := peerScope(ctx)
	if err != nil {
		return nil, err
	}
	request, err := in.ApplyRequest()
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	return o.applyUnified(ctx, sc, "platform:"+actor, request)
}

// planeScale queues a new release with updated replica count on the calling
// tenant's /v1/cd application.
func (o ops) planeScale(ctx context.Context, in *client.DeployScaleIn) (*client.DeployScaleOut, error) {
	sc, actor, err := peerScope(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("scale request body is required")
	}
	if in.Replicas < 0 {
		return nil, zip.ErrBadRequest("replicas must be >= 0")
	}
	name, err := appName(in.App)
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
	cut, err := o.cut(ctx, Cut{App: a.Name, Author: "platform:" + actor, Note: "scale"},
		func(was []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
			if len(was) == 0 {
				return nil, zip.ErrNotFound("no release objects to scale")
			}
			out := make([]*unstructured.Unstructured, len(was))
			scaled := false
			for i, obj := range was {
				cp := obj.DeepCopy()
				if cp.GetKind() == "Deployment" || cp.GetKind() == "StatefulSet" {
					_ = unstructured.SetNestedField(cp.Object, int64(in.Replicas), "spec", "replicas")
					scaled = true
				}
				out[i] = cp
			}
			if !scaled {
				return nil, zip.ErrBadRequest("app has no scalable workload")
			}
			return out, nil
		})
	if err != nil {
		return nil, err
	}
	return &client.DeployScaleOut{
		App:       a.Name,
		Namespace: a.Namespace,
		Release:   cut.Number,
		Replicas:  in.Replicas,
	}, nil
}

// planeDelete removes a tenant's /v1/cd app from SQL and tears down its owned
// Kubernetes workloads (preserving PersistentVolumeClaims so data is never lost).
func (o ops) planeDelete(ctx context.Context, in *client.DeployDeleteIn) (*client.DeployDeleteOut, error) {
	sc, _, err := peerScope(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("delete request body is required")
	}
	name, err := appName(in.App)
	if err != nil {
		return nil, err
	}
	a, ok, err := o.cdApp(ctx, sc, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &client.DeployDeleteOut{App: name, Deleted: false}, nil
	}
	objs, deleted, err := o.s.State.store.remove(ctx, a.Name, a.Namespace)
	if err != nil {
		return nil, storeError(err)
	}
	if deleted && len(objs) > 0 {
		if c, cErr := o.s.State.engine.cluster(); cErr == nil {
			for _, obj := range objs {
				// Never delete PersistentVolumeClaims on app delete.
				if obj.GetKind() == "PersistentVolumeClaim" {
					continue
				}
				if dErr := c.drop(ctx, obj); dErr != nil {
					o.s.Log.Warn("cd: delete object failed (continuing)", "app", a.Name, "object", id(obj), "err", dErr)
				}
			}
		}
	}
	return &client.DeployDeleteOut{App: a.Name, Deleted: deleted}, nil
}

// planeIngress updates the networking.k8s.io/v1 Ingress object on a tenant's
// /v1/cd application and queues a new release. If the app has not been deployed
// yet, returns Release=0 without error (no-op until first deploy).
func (o ops) planeIngress(ctx context.Context, in *client.DeployIngressIn) (*client.DeployIngressOut, error) {
	sc, actor, err := peerScope(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("ingress request body is required")
	}
	name, err := appName(in.App)
	if err != nil {
		return nil, err
	}
	a, ok, err := o.cdApp(ctx, sc, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &client.DeployIngressOut{App: name, Hosts: append([]string{}, in.Hosts...)}, nil
	}
	cut, err := o.cut(ctx, Cut{App: a.Name, Author: "platform:" + actor, Note: "update ingress"},
		func(was []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
			if len(was) == 0 {
				return nil, zip.ErrNotFound("no release objects")
			}
			// Keep every non-Ingress object; replace or drop Ingress/<name>.
			out := make([]*unstructured.Unstructured, 0, len(was)+1)
			svcName := name
			var templateLabels map[string]string
			for _, obj := range was {
				if obj.GetKind() == "Ingress" && (obj.GetName() == name || obj.GetName() == a.Name) {
					continue
				}
				if obj.GetKind() == "Service" {
					svcName = obj.GetName()
					templateLabels = obj.GetLabels()
				}
				out = append(out, obj.DeepCopy())
			}
			if ing := buildIngressObject(a.Namespace, svcName, in.Hosts, in.Apex); ing != nil {
				stamps := map[string]string{
					appLabel:       a.Name,
					managedByLabel: "hanzo-cd",
				}
				if org, _ := kube.Owner(a.Namespace); org != "" {
					stamps[orgLabel] = org
				}
				if p := templateLabels[projectLabel]; p != "" {
					stamps[projectLabel] = p
				}
				ing.SetLabels(over(ing.GetLabels(), stamps))
				out = append(out, ing)
			}
			return out, complete(out)
		})
	if err != nil {
		return nil, err
	}
	return &client.DeployIngressOut{
		App:       a.Name,
		Namespace: a.Namespace,
		Release:   cut.Number,
		Hosts:     append([]string{}, in.Hosts...),
	}, nil
}

// planeObserve reads the current release, sync/health verdict, lifecycle phase,
// and active HTTPS endpoints of a tenant's /v1/cd application.
func (o ops) planeObserve(ctx context.Context, in *client.DeployObserveIn) (*client.DeployObserveOut, error) {
	sc, _, err := peerScope(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("observe request body is required")
	}
	name, err := appName(in.App)
	if err != nil {
		return nil, err
	}
	a, ok, err := o.cdApp(ctx, sc, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &client.DeployObserveOut{Found: false}, nil
	}
	objs, err := o.s.State.store.latestObjects(ctx, a.Name)
	if err != nil && !errors.Is(err, errNoApp) {
		return nil, storeError(err)
	}
	endpoints := extractIngressEndpoints(objs)
	return &client.DeployObserveOut{
		Found:     true,
		App:       a.Name,
		Namespace: a.Namespace,
		Release:   a.Current,
		Sync:      a.Sync,
		Health:    a.Health,
		Phase:     cdHealthToPhase(a.Health),
		Endpoints: endpoints,
		Reason:    a.Reason,
	}, nil
}

func cdHealthToPhase(h string) string {
	switch h {
	case "Healthy":
		return "Running"
	case "Progressing":
		return "Progressing"
	case "Suspended":
		return "Stopped"
	case "Degraded", "Missing":
		return "Failed"
	default:
		return ""
	}
}

func extractIngressEndpoints(objs []*unstructured.Unstructured) []string {
	var out []string
	for _, obj := range objs {
		if obj.GetKind() != "Ingress" {
			continue
		}
		rules, _, _ := unstructured.NestedSlice(obj.Object, "spec", "rules")
		for _, r := range rules {
			m, ok := r.(map[string]any)
			if !ok {
				continue
			}
			if h, _ := m["host"].(string); h != "" {
				u := "https://" + h
				if !slices.Contains(out, u) {
					out = append(out, u)
				}
			}
		}
	}
	return out
}
