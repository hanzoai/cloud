package deploy

import (
	"encoding/base64"
	"testing"

	"hanzo.ai/cloud/client"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestHelmFilesSchemaAndSubcharts(t *testing.T) {
	// Nested subchart archive (charts/redis.tgz) + inline subchart (charts/sidecar/)
	// + .Files (Get, GetBytes, Glob with **, Lines, AsConfig, AsSecrets)
	// + values.schema.json validation.
	subTgzB64 := buildTestChartTGZ(t, map[string]string{
		"cache/Chart.yaml":  "apiVersion: v2\nname: cache\nversion: 0.2.0\n",
		"cache/values.yaml": "port: 6379\n",
		"cache/templates/cm.yaml": `
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-cache
data:
  port: "{{ .Values.port }}"
  env: "{{ .Values.global.env }}"
`,
	})
	subTgzRaw, err := base64.StdEncoding.DecodeString(subTgzB64)
	if err != nil || len(subTgzRaw) == 0 {
		t.Fatalf("decode subchart tgz: %v", err)
	}

	schema := `{
  "$schema": "http://json-schema.org/draft-07/schema#",
  "type": "object",
  "required": ["image", "replicas"],
  "properties": {
    "image": { "type": "string", "minLength": 1 },
    "replicas": { "type": "integer", "minimum": 1, "maximum": 10 }
  }
}`

	rootTgz := buildTestChartTGZ(t, map[string]string{
		"app/Chart.yaml": `apiVersion: v2
name: app
version: 1.0.0
dependencies:
  - name: worker
    condition: worker.enabled
  - name: disabledsub
    condition: disabledsub.enabled
`,
		"app/values.yaml": `
image: oci.hanzo.ai/hanzo-inc/cloud@sha256:1111111111111111111111111111111111111111111111111111111111111111
replicas: 2
global:
  env: production
worker:
  enabled: true
  concurrency: 4
disabledsub:
  enabled: false
`,
		"app/values.schema.json":          schema,
		"app/claimed":                     "# header\noci.hanzo.ai/hanzo-inc/cloud\n",
		"app/files/enso/catalog.yaml":     "models:\n  - zen7\n",
		"app/files/zen/family.md":         "zen7-35b-a3b\n",
		"app/templates/_helpers.tpl":      `{{- define "app.fullname" -}}{{ .Release.Name }}{{- end -}}`,
		"app/templates/cm-and-deploy.yaml": `
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ include "app.fullname" . }}-files
data:
  claimedLines: "{{ len (.Files.Lines "claimed") }}"
  hasCatalog: "{{ if .Files.Get "files/enso/catalog.yaml" }}yes{{ else }}no{{ end }}"
  globCount: "{{ len (.Files.Glob "files/**") }}"
  asConfig: |
{{ (.Files.Glob "files/zen/*").AsConfig | indent 4 }}
  asSecrets: |
{{ (.Files.Glob "files/zen/*").AsSecrets | indent 4 }}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ include "app.fullname" . }}
spec:
  replicas: {{ .Values.replicas }}
  selector:
    matchLabels:
      app: {{ include "app.fullname" . }}
  template:
    metadata:
      labels:
        app: {{ include "app.fullname" . }}
    spec:
      containers:
        - name: app
          image: {{ .Values.image }}
`,
		"app/charts/worker/Chart.yaml":  "apiVersion: v2\nname: worker\nversion: 0.1.0\n",
		"app/charts/worker/values.yaml": "concurrency: 2\n",
		"app/charts/worker/templates/cm.yaml": `
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-worker
data:
  concurrency: "{{ .Values.concurrency }}"
  env: "{{ .Values.global.env }}"
`,
		"app/charts/cache.tgz":               string(subTgzRaw),
		"app/charts/disabledsub/Chart.yaml":  "apiVersion: v2\nname: disabledsub\nversion: 0.1.0\n",
		"app/charts/disabledsub/values.yaml": "x: 1\n",
		"app/charts/disabledsub/templates/cm.yaml": `
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-disabled
data:
  x: "should-not-render"
`,
	})

	objs, err := CompileRelease(CompileInput{
		CDApp:      "cloud",
		App:        "cloud",
		Namespace:  "hanzo",
		Org:        "hanzo",
		Kind:       KindChart,
		SuperAdmin: true,
		Chart: &client.DeployChartSpec{
			Archive: rootTgz,
			Values:  "replicas: 3\nworker:\n  concurrency: 8\n",
		},
	})
	if err != nil {
		t.Fatalf("CompileRelease valid chart: %v", err)
	}
	byName := map[string]*unstructured.Unstructured{}
	for _, o := range objs {
		byName[o.GetKind()+"/"+o.GetName()] = o
	}
	if _, ok := byName["ConfigMap/cloud-disabled"]; ok {
		t.Fatalf("disabled subchart should not have been rendered")
	}
	filesCM := byName["ConfigMap/cloud-files"]
	if filesCM == nil {
		t.Fatalf("missing ConfigMap/cloud-files in %v", byName)
	}
	data, _, _ := unstructured.NestedStringMap(filesCM.Object, "data")
	if data["claimedLines"] != "2" || data["hasCatalog"] != "yes" || data["globCount"] != "2" {
		t.Fatalf("unexpected .Files output: %+v", data)
	}
	if data["asConfig"] == "" || data["asSecrets"] == "" {
		t.Fatalf("expected non-empty AsConfig/AsSecrets: %+v", data)
	}
	workerCM := byName["ConfigMap/cloud-worker"]
	if workerCM == nil {
		t.Fatalf("missing enabled subchart ConfigMap/cloud-worker")
	}
	wdata, _, _ := unstructured.NestedStringMap(workerCM.Object, "data")
	if wdata["concurrency"] != "8" || wdata["env"] != "production" {
		t.Fatalf("subchart values/global merge wrong: %+v", wdata)
	}
	cacheCM := byName["ConfigMap/cloud-cache"]
	if cacheCM == nil {
		t.Fatalf("missing nested .tgz subchart ConfigMap/cloud-cache")
	}
	cdata, _, _ := unstructured.NestedStringMap(cacheCM.Object, "data")
	if cdata["port"] != "6379" || cdata["env"] != "production" {
		t.Fatalf("nested .tgz subchart values/global merge wrong: %+v", cdata)
	}

	// Schema violation must fail closed with 400.
	_, err = CompileRelease(CompileInput{
		CDApp:      "cloud",
		App:        "cloud",
		Namespace:  "hanzo",
		Org:        "hanzo",
		Kind:       KindChart,
		SuperAdmin: true,
		Chart: &client.DeployChartSpec{
			Archive: rootTgz,
			Values:  "replicas: 99\n", // violates maximum: 10
		},
	})
	if err == nil {
		t.Fatal("expected values.schema.json validation failure for replicas=99")
	}
}

func TestBuiltinAppChartStatefulSetDaemonSetPDBKMSSecret(t *testing.T) {
	stsValues := `
workload:
  kind: StatefulSet
  serviceName: s3-headless
replicas: 3
strategy: OnDelete
minReadySeconds: 25
serviceAccountName: s3
image:
  repository: oci.hanzo.ai/hanzoai/s3
  digest: sha256:18c53406037971aa64e7da8100ae524916a69c25ce7c2a47ca1c6ae8fa86d413
ports:
  - containerPort: 9000
pdb:
  enabled: true
  minAvailable: "2"
secrets:
  enabled: true
  name: s3-kms
  secretName: s3-security
  env: prod
  items:
    - key: S3_ACCESS_KEY
volumeClaimTemplates:
  - name: data
    mountPath: /data/s3
    storageClassName: hanzo-block
    size: 500Gi
topologySpread:
  enabled: true
  maxSkew: 1
  topologyKey: kubernetes.io/hostname
  whenUnsatisfiable: ScheduleAnyway
`
	objs, err := CompileRelease(CompileInput{
		CDApp:      "s3",
		App:        "s3",
		Namespace:  "hanzo",
		Org:        "hanzo",
		Kind:       KindChart,
		SuperAdmin: true,
		Chart:      &client.DeployChartSpec{Values: stsValues},
	})
	if err != nil {
		t.Fatalf("CompileRelease StatefulSet builtin chart: %v", err)
	}
	kinds := map[string]*unstructured.Unstructured{}
	for _, o := range objs {
		kinds[o.GetKind()] = o
	}
	sts := kinds["StatefulSet"]
	if sts == nil {
		t.Fatalf("expected StatefulSet, got kinds %v", kinds)
	}
	if uType, _, _ := unstructured.NestedString(sts.Object, "spec", "updateStrategy", "type"); uType != "OnDelete" {
		t.Fatalf("updateStrategy.type = %q, want OnDelete", uType)
	}
	if mrs, _, _ := unstructured.NestedInt64(sts.Object, "spec", "minReadySeconds"); mrs != 25 {
		t.Fatalf("minReadySeconds = %d, want 25", mrs)
	}
	if sn, _, _ := unstructured.NestedString(sts.Object, "spec", "serviceName"); sn != "s3-headless" {
		t.Fatalf("serviceName = %q, want s3-headless", sn)
	}
	vcts, _, _ := unstructured.NestedSlice(sts.Object, "spec", "volumeClaimTemplates")
	if len(vcts) != 1 {
		t.Fatalf("volumeClaimTemplates len = %d, want 1", len(vcts))
	}
	if kinds["PodDisruptionBudget"] == nil {
		t.Fatal("expected PodDisruptionBudget object")
	}
	kms := kinds["KMSSecret"]
	if kms == nil || kms.GetAPIVersion() != "kms.hanzo.ai/v1" {
		t.Fatalf("expected kms.hanzo.ai/v1 KMSSecret, got %v", kms)
	}

	// DaemonSet + OnDelete
	dsValues := `
workload:
  kind: DaemonSet
strategy: OnDelete
minReadySeconds: 15
image:
  repository: oci.hanzo.ai/hanzoai/git
  digest: sha256:9659876624f4f45b5e049b5efa3c9c0e417bf1b8214cc83c0b809766232f350a
ports:
  - containerPort: 3030
`
	dsObjs, err := CompileRelease(CompileInput{
		CDApp:      "git",
		App:        "git",
		Namespace:  "hanzo",
		Org:        "hanzo",
		Kind:       KindChart,
		SuperAdmin: true,
		Chart:      &client.DeployChartSpec{Values: dsValues},
	})
	if err != nil {
		t.Fatalf("CompileRelease DaemonSet builtin chart: %v", err)
	}
	if dsObjs[0].GetKind() != "DaemonSet" {
		t.Fatalf("got kind %s, want DaemonSet", dsObjs[0].GetKind())
	}
	if uType, _, _ := unstructured.NestedString(dsObjs[0].Object, "spec", "updateStrategy", "type"); uType != "OnDelete" {
		t.Fatalf("DaemonSet updateStrategy.type = %q, want OnDelete", uType)
	}
}
