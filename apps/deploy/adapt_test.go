package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/plane"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func buildTestChartTGZ(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// TestFrontDoorAdaptersCompileAndRollOut proves all five front-door kinds
// (image, fn, compose, chart [built-in & customer Helm v3], and k8s YAML)
// compile into confined K8s objects in deploy_apps/deploy_releases and roll out
// cleanly through the ONE /v1/cd leader loop inside tenant-<org>.
func TestFrontDoorAdaptersCompileAndRollOut(t *testing.T) {
	cluster := on()
	s := fakeService()
	s.State.engine.cluster = func() (live, error) { return cluster, nil }
	s.State.engine.tenantCluster = s.State.engine.cluster

	post := func(headers map[string]string, body any, want int) string {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		code, got := call(t, s, http.MethodPost, "/v1/cd/deploy", string(raw), headers, nil)
		if code != want {
			t.Fatalf("POST /v1/cd/deploy = %d %s, want %d", code, got, want)
		}
		return got
	}

	// 1. Docker/OCI image (with HPA, KMS secretKeyRef env, PVC, default+custom hosts)
	imgOut := into[client.DeployApplyOut](t, post(acmeMember, client.DeployApplyIn{
		App:     "api",
		Project: "web",
		Kind:    KindImage,
		Image: &client.DeployImageSpec{
			Image:            "ghcr.io/acme/api:v1.2.0",
			Port:             8080,
			MinScale:         2,
			MaxScale:         6,
			ImagePullSecrets: []string{"ghcr-pull"},
			StoragePVC:       "api-data",
			Hosts:            []string{"api.hanzo.app", "api.acme.dev"},
			Apex:             "hanzo.app",
			Env: []client.DeployEnvSpec{
				{Name: "LOG_LEVEL", Value: "info"},
				{Name: "DB_URL", SecretName: "api-env", SecretKey: "DB_URL"},
			},
		},
		Commit: "abcdef1234",
	}, http.StatusOK))
	if imgOut.App != "acme-api" || imgOut.Namespace != "tenant-acme" || imgOut.Kind != KindImage || imgOut.Release != 1 || imgOut.Objects != 4 {
		t.Fatalf("image deploy out = %+v", imgOut)
	}

	// 2. Serverless function (HIP-0142 fn)
	fnOut := into[client.DeployApplyOut](t, post(acmeMember, client.DeployApplyIn{
		App:  "hello",
		Kind: KindFn,
		Fn: &client.DeployFnSpec{
			Image:          "ghcr.io/acme/hello:v1",
			Runtime:        "go",
			Handler:        "Handle",
			Port:           8080,
			MinScale:       1,
			MaxScale:       5,
			TimeoutSeconds: 30,
		},
	}, http.StatusOK))
	if fnOut.App != "acme-hello" || fnOut.Namespace != "tenant-acme" || fnOut.Kind != KindFn || fnOut.Objects != 3 {
		t.Fatalf("fn deploy out = %+v", fnOut)
	}

	// 3. Docker Compose YAML (multi-service, named volume, env map + list)
	composeYAML := `
services:
  web:
    image: nginx:1.27-alpine
    ports:
      - "80:8080"
    environment:
      APP_ENV: production
    volumes:
      - web-data:/var/cache
    deploy:
      replicas: 2
      resources:
        limits:
          cpus: "0.5"
          memory: 256M
  worker:
    image: ghcr.io/acme/worker:v2
    command: ["--queue", "default"]
    environment:
      - CONCURRENCY=4
volumes:
  web-data: {}
`
	cmpOut := into[client.DeployApplyOut](t, post(acmeMember, client.DeployApplyIn{
		App:     "stack",
		Kind:    KindCompose,
		Compose: composeYAML,
	}, http.StatusOK))
	if cmpOut.App != "acme-stack" || cmpOut.Namespace != "tenant-acme" || cmpOut.Kind != KindCompose || cmpOut.Objects != 4 {
		t.Fatalf("compose deploy out = %+v", cmpOut)
	}

	// 4a. Built-in charts/app Helm values
	chartValues := `
partOf: storefront
component: web
replicas: 2
image:
  repository: ghcr.io/acme/shop
  tag: v3.1.0
ports:
  - containerPort: 3000
env:
  - name: NODE_ENV
    value: production
  - name: STRIPE_KEY
    valueFrom:
      secretKeyRef:
        name: shop-env
        key: STRIPE_KEY
ingress:
  enabled: true
  hosts:
    - shop.acme.dev
`
	chartOut := into[client.DeployApplyOut](t, post(acmeMember, client.DeployApplyIn{
		App:  "shop",
		Kind: KindChart,
		Chart: &client.DeployChartSpec{
			Values: chartValues,
		},
	}, http.StatusOK))
	if chartOut.App != "acme-shop" || chartOut.Namespace != "tenant-acme" || chartOut.Objects != 3 {
		t.Fatalf("built-in chart deploy out = %+v", chartOut)
	}

	// 4b. Customer Helm v3 chart (.tgz archive with _helpers.tpl + values override)
	tgz := buildTestChartTGZ(t, map[string]string{
		"mychart/Chart.yaml":             "apiVersion: v2\nname: mychart\nversion: 1.0.0\n",
		"mychart/values.yaml":            "image: ghcr.io/acme/custom:v1\nreplicas: 1\nport: 9000\n",
		"mychart/templates/_helpers.tpl": `{{- define "mychart.name" -}}{{ .Release.Name }}{{- end -}}`,
		"mychart/templates/deploy.yaml": `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ include "mychart.name" . }}
spec:
  replicas: {{ .Values.replicas }}
  selector:
    matchLabels:
      app: {{ include "mychart.name" . }}
  template:
    metadata:
      labels:
        app: {{ include "mychart.name" . }}
    spec:
      containers:
        - name: app
          image: {{ .Values.image }}
          ports:
            - containerPort: {{ .Values.port }}
---
apiVersion: v1
kind: Service
metadata:
  name: {{ include "mychart.name" . }}
spec:
  selector:
    app: {{ include "mychart.name" . }}
  ports:
    - port: 80
      targetPort: {{ .Values.port }}
`,
	})
	helmOut := into[client.DeployApplyOut](t, post(acmeMember, client.DeployApplyIn{
		App:  "custom-helm",
		Kind: KindChart,
		Chart: &client.DeployChartSpec{
			Archive: tgz,
			Values:  "replicas: 3\nimage: ghcr.io/acme/custom:v2\n",
		},
	}, http.StatusOK))
	if helmOut.App != "acme-custom-helm" || helmOut.Namespace != "tenant-acme" || helmOut.Objects != 2 {
		t.Fatalf("customer helm deploy out = %+v", helmOut)
	}

	// 5. Raw Kubernetes multi-doc YAML
	k8sYAML := `
apiVersion: v1
kind: ConfigMap
metadata:
  name: raw-cfg
data:
  MODE: strict
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: raw-app
spec:
  replicas: 1
  selector:
    matchLabels:
      app: raw-app
  template:
    metadata:
      labels:
        app: raw-app
    spec:
      containers:
        - name: raw
          image: ghcr.io/acme/raw:v1
          securityContext:
            allowPrivilegeEscalation: false
`
	k8sOut := into[client.DeployApplyOut](t, post(acmeMember, client.DeployApplyIn{
		App:       "raw-app",
		Kind:      KindK8s,
		Manifests: k8sYAML,
	}, http.StatusOK))
	if k8sOut.App != "acme-raw-app" || k8sOut.Namespace != "tenant-acme" || k8sOut.Objects != 2 {
		t.Fatalf("k8s deploy out = %+v", k8sOut)
	}

	// Roll all 6 releases out through the ONE /v1/cd leader loop!
	pass(t.Context(), s)

	// Verify every workload actually landed in tenant-acme on the cluster with expected images.
	checks := [][3]string{
		{"tenant-acme", "api", "ghcr.io/acme/api:v1.2.0"},
		{"tenant-acme", "hello", "ghcr.io/acme/hello:v1"},
		{"tenant-acme", "stack-web", "nginx:1.27-alpine"},
		{"tenant-acme", "stack-worker", "ghcr.io/acme/worker:v2"},
		{"tenant-acme", "shop", "ghcr.io/acme/shop:v3.1.0"},
		{"tenant-acme", "custom-helm", "ghcr.io/acme/custom:v2"},
		{"tenant-acme", "raw-app", "ghcr.io/acme/raw:v1"},
	}
	for _, c := range checks {
		if got := cluster.image(c[0], "Deployment", c[1]); got != c[2] {
			t.Errorf("Deployment %s/%s image = %q, want %q", c[0], c[1], got, c[2])
		}
	}

	// Verify GET /v1/cd returns all 6 apps for acme, all Synced + Healthy at release 1.
	code, body := call(t, s, http.MethodGet, "/v1/cd", "", acmeMember, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/cd = %d %s", code, body)
	}
	planeOut := into[CDPlane](t, body)
	if len(planeOut.Applications) != 6 {
		t.Fatalf("GET /v1/cd returned %d apps, want 6: %+v", len(planeOut.Applications), planeOut.Applications)
	}
	for _, a := range planeOut.Applications {
		if a.Namespace != "tenant-acme" || a.Release != 1 || a.Sync != synced || a.Health != "Healthy" {
			t.Errorf("app %s state = ns=%s rel=%d sync=%s health=%s reason=%s", a.Name, a.Namespace, a.Release, a.Sync, a.Health, a.Reason)
		}
	}

	// Verify acme can read releases by bare slug ("api") OR qualified name ("acme-api").
	for _, ref := range []string{"api", "acme-api"} {
		code, rbody := call(t, s, http.MethodGet, "/v1/cd/applications/"+ref+"/releases", "", acmeMember, nil)
		if code != http.StatusOK {
			t.Errorf("GET releases for %s = %d %s", ref, code, rbody)
		}
	}

	// Verify another tenant ("beta") sees ZERO of acme's apps.
	betaMember := map[string]string{"X-User-Id": "u-b", "X-Org-Id": "beta"}
	code, bbody := call(t, s, http.MethodGet, "/v1/cd", "", betaMember, nil)
	if code != http.StatusOK || len(into[CDPlane](t, bbody).Applications) != 0 {
		t.Fatalf("beta saw acme apps: %d %s", code, bbody)
	}
}

// TestFrontDoorSecurityAndTenantConfinement proves that non-employees can NEVER
// target reserved platform orgs (hanzo/lux/zoo/admin/kube-*), cross-tenant
// namespaces, cluster-scoped kinds, Secrets, legacy hanzo-operator CRs, or
// privileged / host-escaping pods.
func TestFrontDoorSecurityAndTenantConfinement(t *testing.T) {
	s := fakeService()
	post := func(headers map[string]string, body any) (int, string) {
		raw, _ := json.Marshal(body)
		return call(t, s, http.MethodPost, "/v1/cd/deploy", string(raw), headers, nil)
	}

	// Non-employees claiming reserved platform orgs are refused 403.
	for _, reservedOrg := range []string{"hanzo", "lux", "zoo", "admin", "kube-system", "hanzo-cd", "tenant-other"} {
		hdr := map[string]string{"X-User-Id": "u-1", "X-Org-Id": reservedOrg}
		code, body := post(hdr, client.DeployApplyIn{
			App: "evil", Kind: KindImage, Image: &client.DeployImageSpec{Image: "nginx:1.27"},
		})
		if code != http.StatusForbidden {
			t.Errorf("org %q deploy = %d %s, want 403", reservedOrg, code, body)
		}
	}

	// Non-employee trying to override namespace to hanzo or another tenant is refused 403.
	for _, ns := range []string{"hanzo", "lux", "zoo", "kube-system", "tenant-beta"} {
		code, body := post(acmeMember, client.DeployApplyIn{
			App: "evil", Namespace: ns, Kind: KindImage, Image: &client.DeployImageSpec{Image: "nginx:1.27"},
		})
		if code != http.StatusForbidden {
			t.Errorf("acme targeting ns=%q = %d %s, want 403", ns, code, body)
		}
	}

	// Dangerous manifests and compose payloads are refused 400.
	badCases := []struct {
		name string
		in   client.DeployApplyIn
	}{
		{"unknown kind", client.DeployApplyIn{App: "x", Kind: "nomad"}},
		{"secret in k8s", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: leak\n"}},
		{"clusterrole in k8s", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: root\n"}},
		{"namespace in k8s", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: pwn\n"}},
		{"daemonset for tenant", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: apps/v1\nkind: DaemonSet\nmetadata:\n  name: ds\nspec:\n  selector:\n    matchLabels:\n      a: b\n  template:\n    metadata:\n      labels:\n        a: b\n    spec:\n      containers:\n        - name: c\n          image: nginx:1\n"}},
		{"legacy hanzo-operator App CR", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: hanzo.ai/v1\nkind: App\nmetadata:\n  name: dead\nspec: {}\n"}},
		{"cross-namespace manifest", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: x\n  namespace: hanzo\nspec:\n  selector:\n    matchLabels:\n      a: b\n  template:\n    metadata:\n      labels:\n        a: b\n    spec:\n      containers:\n        - name: c\n          image: nginx:1\n"}},
		{"privileged container", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: x\nspec:\n  selector:\n    matchLabels:\n      a: b\n  template:\n    metadata:\n      labels:\n        a: b\n    spec:\n      containers:\n        - name: c\n          image: nginx:1\n          securityContext:\n            privileged: true\n"}},
		{"hostPath volume", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: x\nspec:\n  selector:\n    matchLabels:\n      a: b\n  template:\n    metadata:\n      labels:\n        a: b\n    spec:\n      volumes:\n        - name: host\n          hostPath:\n            path: /etc\n      containers:\n        - name: c\n          image: nginx:1\n"}},
		{"hostNetwork", client.DeployApplyIn{App: "x", Kind: KindK8s, Manifests: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: x\nspec:\n  selector:\n    matchLabels:\n      a: b\n  template:\n    metadata:\n      labels:\n        a: b\n    spec:\n      hostNetwork: true\n      containers:\n        - name: c\n          image: nginx:1\n"}},
		{"compose privileged", client.DeployApplyIn{App: "x", Kind: KindCompose, Compose: "services:\n  a:\n    image: nginx:1\n    privileged: true\n"}},
		{"compose host bind mount", client.DeployApplyIn{App: "x", Kind: KindCompose, Compose: "services:\n  a:\n    image: nginx:1\n    volumes:\n      - /etc:/mnt\n"}},
		{"compose host network", client.DeployApplyIn{App: "x", Kind: KindCompose, Compose: "services:\n  a:\n    image: nginx:1\n    network_mode: host\n"}},
		{"compose root user", client.DeployApplyIn{App: "x", Kind: KindCompose, Compose: "services:\n  a:\n    image: nginx:1\n    user: \"0\"\n"}},
		{"compose SYS_ADMIN", client.DeployApplyIn{App: "x", Kind: KindCompose, Compose: "services:\n  a:\n    image: nginx:1\n    cap_add: [SYS_ADMIN]\n"}},
	}
	for _, tc := range badCases {
		code, body := post(acmeMember, tc.in)
		if code != http.StatusBadRequest {
			t.Errorf("%s: got %d %s, want 400", tc.name, code, body)
		}
	}

	// SuperAdmin CAN deploy into platform namespace hanzo cleanly.
	code, body := post(superHeaders, client.DeployApplyIn{
		App: "internal-tool", Namespace: "hanzo", Kind: KindImage,
		Image: &client.DeployImageSpec{Image: "ghcr.io/hanzoai/tool:v1"},
	})
	if code != http.StatusOK {
		t.Fatalf("SuperAdmin platform deploy = %d %s, want 200", code, body)
	}
}

// TestPeerLifecycleForPlatform exercises the full ZAP peer-plane lifecycle
// apps/platform uses: Apply -> roll -> Observe -> Scale -> Ingress -> Delete.
func TestPeerLifecycleForPlatform(t *testing.T) {
	cluster := on()
	s := fakeService()
	s.State.engine.cluster = func() (live, error) { return cluster, nil }
	s.State.engine.tenantCluster = s.State.engine.cluster
	o := ops{s: s}
	ctx := plane.For(t.Context(), "maxpower")

	// Apply
	applied, err := o.planeApply(ctx, &client.DeployApplyPeerIn{
		App:     "api",
		Project: "web",
		Kind:    KindImage,
		Image: &client.DeployImageSpec{
			Image:    "ghcr.io/hanzoai/nginx:1.27",
			Port:     8080,
			Replicas: 2,
			Hosts:    []string{"api.hanzo.app"},
			Apex:     "hanzo.app",
		},
	})
	if err != nil {
		t.Fatalf("planeApply: %v", err)
	}
	if applied.App != "maxpower-api" || applied.Namespace != "tenant-maxpower" || applied.Release != 1 {
		t.Fatalf("applied = %+v", applied)
	}
	pass(t.Context(), s)

	// Observe
	obs, err := o.planeObserve(ctx, &client.DeployObserveIn{App: "api"})
	if err != nil {
		t.Fatalf("planeObserve: %v", err)
	}
	if !obs.Found || obs.Phase != "Running" || obs.Health != "Healthy" || len(obs.Endpoints) != 1 || obs.Endpoints[0] != "https://api.hanzo.app" {
		t.Fatalf("observe = %+v", obs)
	}

	// Scale to 0 (stop)
	scaled, err := o.planeScale(ctx, &client.DeployScaleIn{App: "api", Replicas: 0})
	if err != nil || scaled.Release != 2 || scaled.Replicas != 0 {
		t.Fatalf("planeScale: %+v err=%v", scaled, err)
	}
	pass(t.Context(), s)
	dep, _ := cluster.get(t.Context(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "api", "namespace": "tenant-maxpower"},
	}})
	if reps, _, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas"); reps != 0 {
		t.Fatalf("scaled replicas = %d, want 0", reps)
	}

	// Update ingress hosts
	ingOut, err := o.planeIngress(ctx, &client.DeployIngressIn{
		App: "api", Hosts: []string{"api.hanzo.app", "custom.maxpower.io"}, Apex: "hanzo.app",
	})
	if err != nil || ingOut.Release != 3 {
		t.Fatalf("planeIngress: %+v err=%v", ingOut, err)
	}
	pass(t.Context(), s)
	obs, _ = o.planeObserve(ctx, &client.DeployObserveIn{App: "api"})
	if len(obs.Endpoints) != 2 || !strings.Contains(strings.Join(obs.Endpoints, ","), "https://custom.maxpower.io") {
		t.Fatalf("updated endpoints = %v", obs.Endpoints)
	}

	// Cross-tenant delete is a no-op (never deletes another org's app)
	otherDel, err := o.planeDelete(plane.For(t.Context(), "other"), &client.DeployDeleteIn{App: "api"})
	if err != nil || otherDel.Deleted {
		t.Fatalf("cross-tenant delete = %+v err=%v", otherDel, err)
	}

	// Owner delete removes app + Deployment from cluster
	del, err := o.planeDelete(ctx, &client.DeployDeleteIn{App: "api"})
	if err != nil || !del.Deleted {
		t.Fatalf("owner delete = %+v err=%v", del, err)
	}
	if got := cluster.image("tenant-maxpower", "Deployment", "api"); got != "" {
		t.Fatalf("Deployment survived delete: %q", got)
	}
}
