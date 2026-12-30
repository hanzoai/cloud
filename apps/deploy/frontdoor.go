package deploy

// frontdoor.go — POST /v1/cd/deploy: the ONE unified front door onto the SQL-backed
// /v1/cd release engine for Docker/OCI images, serverless functions (fn), Docker
// Compose, Helm v3 charts, and Kubernetes YAML manifests (HIP-1122 + HIP-0142).
//
// Tenancy is derived strictly from the validated Hanzo IAM (MLDSA65) identity
// boundary (scopeOf). Non-SuperAdmin orgs are confined to kube.Tenant(org) =
// tenant-<org> and are refused if they attempt to target reserved platform orgs
// (hanzo, lux, zoo, admin, kube-*, etc.) or cluster-scoped resources.

import (
	"context"
	"net/url"
	"strings"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/kube"
	"hanzo.ai/cloud/sdk/principal"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"zap-proto.io/zip"
)

// deployUnified compiles a Docker/OCI image, serverless function (fn), Docker Compose
// file, Helm v3 chart, or Kubernetes YAML manifest into a canonical /v1/cd release
// (deploy_apps / deploy_releases) and wakes the CD leader to roll it out.
//
// Every caller is scoped from its validated Hanzo IAM identity: a validated org
// member deploys exclusively into its own tenant-<org> namespace and can never
// target platform namespaces (hanzo, lux, zoo, admin, kube-*) or cluster-scoped
// resources. Secrets are always refused (secrets live in KMS and are referenced via
// secretKeyRef). Returns the queued release number, namespace, and compiled object
// count.
func (o ops) deployUnified(ctx context.Context, in *client.DeployApplyIn) (*client.DeployApplyOut, error) {
	sc, err := scopeOf(ctx)
	if err != nil {
		return nil, err
	}
	if !grants(ctx, "sync") {
		return nil, forbidden()
	}
	actor, _ := consoleUser(ctx)
	actor, _ = consoleActor(ctx, actor)
	return o.applyUnified(ctx, sc, actor, in)
}

// applyUnified is the shared core invoked by both POST /v1/cd/deploy (HTTP) and
// client.DeployApply (ZAP peer plane from apps/platform) so there is exactly ONE
// confinement rule and ONE release writer.
func (o ops) applyUnified(ctx context.Context, sc scope, actor string, in *client.DeployApplyIn) (*client.DeployApplyOut, error) {
	if in == nil {
		return nil, zip.ErrBadRequest("deploy request body is required")
	}
	name, err := appName(in.App)
	if err != nil {
		return nil, err
	}
	ns, cdApp, org, err := resolveDeployTarget(sc, name, strings.TrimSpace(in.Namespace))
	if err != nil {
		return nil, err
	}
	for _, p := range in.Probe {
		if u, uErr := url.Parse(p); uErr != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, zip.ErrBadRequest("probe " + p + " is not an http address")
		}
	}
	project := strings.TrimSpace(in.Project)
	if project == "" {
		project = principal.DefaultProject
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = KindImage
	}

	objs, err := CompileRelease(CompileInput{
		CDApp:      cdApp,
		App:        name,
		Namespace:  ns,
		Org:        org,
		Project:    project,
		Kind:       kind,
		SuperAdmin: sc.superAdmin,
		Image:      in.Image,
		Fn:         in.Fn,
		Compose:    in.Compose,
		Chart:      in.Chart,
		Manifests:  in.Manifests,
	})
	if err != nil {
		return nil, err
	}
	note := strings.TrimSpace(in.Note)
	if note == "" {
		note = "deploy (" + kind + ")"
	}
	if isTenantNamespace(ns) && o.s.State.clientset != nil {
		_, nsErr := o.s.State.clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: ns,
				Labels: map[string]string{
					"hanzo.ai/tenant":     org,
					"hanzo.ai/managed-by": "hanzo-cd",
				},
			},
		}, metav1.CreateOptions{})
		if nsErr != nil && !apierrors.IsAlreadyExists(nsErr) {
			o.s.Log.Warn("cd: ensure tenant namespace", "namespace", ns, "err", nsErr)
		}
	}
	cut, err := o.s.State.store.upsert(ctx, App{Name: cdApp, Namespace: ns, Probe: in.Probe},
		Cut{Author: actor, Note: note, Commit: strings.TrimSpace(in.Commit)}, objs)
	if err != nil {
		return nil, storeError(err)
	}
	o.s.Log.Info("cd: unified deploy queued", "app", cdApp, "namespace", ns, "kind", kind,
		"release", cut.Number, "objects", len(objs), "actor", actor)
	o.s.State.engine.nudge(o.s.Coord)
	return &client.DeployApplyOut{
		App:       cdApp,
		Namespace: ns,
		Kind:      kind,
		Release:   cut.Number,
		State:     cut.State,
		Objects:   len(objs),
	}, nil
}

// resolveDeployTarget derives (namespace, cdAppName, org) strictly from the
// verified scope. Non-SuperAdmin callers ALWAYS land in tenant-<org>, are refused
// if their org is a reserved platform org (hanzo/lux/zoo/admin/etc.), and are
// refused if they attempt to specify any other namespace.
func resolveDeployTarget(sc scope, name, reqNS string) (ns, cdApp, org string, err error) {
	if !sc.superAdmin {
		if sc.org == "" || isReservedPlatformOrg(sc.org) {
			return "", "", "", zip.ErrForbidden("organization is reserved for platform operators")
		}
		ns = kube.Tenant(sc.org)
		if reqNS != "" && reqNS != ns {
			return "", "", "", zip.ErrForbidden("tenants may deploy only into their own tenant namespace")
		}
		return ns, tenantCDAppName(sc.org, name), sc.org, nil
	}
	// SuperAdmin: explicit namespace wins; else acting org's tenant namespace.
	if reqNS != "" {
		if !appNameRE.MatchString(reqNS) {
			return "", "", "", zip.ErrBadRequest("namespace must be a DNS-1123 label")
		}
		if ownerOrg, _ := kube.Owner(reqNS); ownerOrg != "" {
			return reqNS, tenantCDAppName(ownerOrg, name), ownerOrg, nil
		}
		return reqNS, name, sc.acting, nil
	}
	if sc.acting != "" {
		if !isReservedPlatformOrg(sc.acting) {
			return kube.Tenant(sc.acting), tenantCDAppName(sc.acting, name), sc.acting, nil
		}
		return sc.acting, name, sc.acting, nil
	}
	return "", "", "", zip.ErrBadRequest("namespace is required for platform SuperAdmin deploy")
}
