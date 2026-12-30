package deploy

// adapt.go — pure-function front-door adapters compiling HIP-0142 workload kinds
// (image, fn, compose, chart) and raw Kubernetes YAML (k8s) into canonical /v1/cd
// release objects (deploy_apps / deploy_releases).
//
// Orthogonal separation of concerns:
//   - Front-door adapters are pure functions: input spec -> []*unstructured.Unstructured.
//   - Confinement (confineObjects) runs unconditionally on EVERY adapter's output so no
//     adapter can emit a Secret, a cluster-scoped object, a dead hanzo.ai/v1 App CR, a
//     cross-namespace object, or a privileged pod.
//   - The /v1/cd release engine (store.go, engine.go, roll.go) knows nothing about
//     Compose, Helm, Fn, or Dockerfiles: it rolls, verifies, and puts back one object set.

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/kube"
	"hanzo.ai/cloud/sdk/principal"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	syaml "sigs.k8s.io/yaml"
	"zap-proto.io/zip"
)

// Closed set of supported front-door deployment kinds (HIP-0142 + raw K8s YAML).
// Unknown values are refused rather than guessed.
const (
	KindImage   = "image"
	KindFn      = "fn"
	KindCompose = "compose"
	KindChart   = "chart"
	KindK8s     = "k8s"
)

const (
	defaultAppPort       = 8080
	appIngressPriority   = "90"
	defaultChartIssuer   = "letsencrypt-prod"
	maxChartArchiveBytes = 16 << 20 // 16 MiB compressed/decompressed guard
	maxChartArchiveFiles = 512
	maxK8sObjects        = 64
	managedByLabel       = "app.kubernetes.io/managed-by"
	kindLabel            = "hanzo.ai/kind"
	nameLabel            = "app.kubernetes.io/name"
	instanceLabel        = "app.kubernetes.io/instance"
)

// reservedPlatformOrgs is the closed family of platform/infrastructure orgs and
// namespaces that non-SuperAdmin callers may NEVER target, mirroring
// apps/platform/declare.go's reservation policy.
var reservedPlatformOrgs = map[string]bool{
	"default": true, "kube-system": true, "kube-public": true, "kube-node-lease": true,
	"hanzo-cd": true, "hanzo-build": true, "cert-manager": true, "ingress": true,
	"ingress-nginx": true, "monitoring": true, "scheduling": true, "kserve": true,
	"knative-serving": true, "istio-system": true, "cattle-system": true,
	"collab": true, "enso": true, "extract-svc": true, "integrations": true,
	"team": true, "zen": true, "team-go": true, "preview": true, "registry": true,
	"adnexus": true, "bootnode": true, "pars-mainnet": true, "pars": true,
	"zerocopy-app": true, "microvm-canary": true,
	"hanzo": true, "lux": true, "zoo": true, "osage": true, "admin": true,
}

// isReservedPlatformOrg reports whether org names a platform, brand, or system
// namespace that a non-employee / non-SuperAdmin caller may never deploy into.
func isReservedPlatformOrg(org string) bool {
	if org == "" {
		return true
	}
	if reservedPlatformOrgs[org] || kube.Derived(org) {
		return true
	}
	for _, prefix := range []string{"kube-", "hanzo-", "lux-", "zoo-", "pars-"} {
		if strings.HasPrefix(org, prefix) {
			return true
		}
	}
	return strings.HasSuffix(org, "-system")
}

// tenantCDAppName derives the globally unique DNS-1123 deploy_apps.name for an
// org's app slug so two tenants' identically named apps never collide in SQL.
func tenantCDAppName(org, app string) string {
	if org == "" {
		return app
	}
	cand := org + "-" + app
	if len(cand) <= 63 && appNameRE.MatchString(cand) {
		return cand
	}
	sum := sha256.Sum256([]byte(org + "/" + app))
	suffix := "-" + hex.EncodeToString(sum[:4])
	prefix := strings.TrimRight(cand[:min(len(cand), 63-len(suffix))], "-")
	if prefix == "" {
		prefix = "app"
	}
	return prefix + suffix
}

// CompileInput is the resolved, scope-checked input to CompileRelease.
type CompileInput struct {
	CDApp      string
	App        string
	Namespace  string
	Org        string
	Project    string
	Kind       string
	SuperAdmin bool
	Image      *client.DeployImageSpec
	Fn         *client.DeployFnSpec
	Compose    string
	Chart      *client.DeployChartSpec
	Manifests  string
}

// CompileRelease compiles one front-door workload into confined, hardened
// Kubernetes objects ready to store in deploy_releases and roll out via /v1/cd.
func CompileRelease(in CompileInput) ([]*unstructured.Unstructured, error) {
	if !appNameRE.MatchString(in.App) {
		return nil, errBadName
	}
	if !appNameRE.MatchString(in.Namespace) {
		return nil, zip.ErrBadRequest("namespace must be a DNS-1123 label")
	}
	if in.CDApp == "" {
		in.CDApp = in.App
	}
	if in.Project == "" {
		in.Project = principal.DefaultProject
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = KindImage
	}
	in.Kind = kind

	var (
		objs []*unstructured.Unstructured
		err  error
	)
	switch kind {
	case KindImage:
		objs, err = compileImage(in)
	case KindFn:
		objs, err = compileFn(in)
	case KindCompose:
		objs, err = compileCompose(in)
	case KindChart:
		objs, err = compileChart(in)
	case KindK8s:
		objs, err = compileK8s(in.Manifests)
	default:
		return nil, zip.ErrBadRequest(fmt.Sprintf("unsupported deploy kind %q; want image, fn, compose, chart, or k8s", kind))
	}
	if err != nil {
		return nil, err
	}
	return confineObjects(in, objs)
}

// ── 1. image adapter (Docker/OCI) ────────────────────────────────────────────

func compileImage(in CompileInput) ([]*unstructured.Unstructured, error) {
	if in.Image == nil {
		return nil, zip.ErrBadRequest("image spec is required for kind=image")
	}
	spec := *in.Image
	ref := strings.TrimSpace(spec.Image)
	if ref == "" || strings.ContainsAny(ref, " \t\r\n") {
		return nil, zip.ErrBadRequest("image must be a non-empty OCI image reference")
	}
	port := spec.Port
	if port <= 0 {
		port = defaultAppPort
	}
	if port > 65535 {
		return nil, zip.ErrBadRequest("port must be between 1 and 65535")
	}
	return buildWorkloadBundle(workloadBundleSpec{
		Name:             in.App,
		Namespace:        in.Namespace,
		Image:            ref,
		Port:             port,
		Replicas:         spec.Replicas,
		MinScale:         spec.MinScale,
		MaxScale:         spec.MaxScale,
		Env:              spec.Env,
		ImagePullSecrets: spec.ImagePullSecrets,
		StoragePVC:       spec.StoragePVC,
		Strategy:         spec.Strategy,
		Hosts:            spec.Hosts,
		Apex:             spec.Apex,
		Command:          spec.Command,
		Args:             spec.Args,
		CPURequest:       spec.CPURequest,
		CPULimit:         spec.CPULimit,
		MemoryRequest:    spec.MemoryRequest,
		MemoryLimit:      spec.MemoryLimit,
	})
}

// ── 2. fn adapter (HIP-0142 serverless function) ─────────────────────────────

func compileFn(in CompileInput) ([]*unstructured.Unstructured, error) {
	if in.Fn == nil {
		return nil, zip.ErrBadRequest("fn spec is required for kind=fn")
	}
	fn := *in.Fn
	ref := strings.TrimSpace(fn.Image)
	if ref == "" || strings.ContainsAny(ref, " \t\r\n") {
		return nil, zip.ErrBadRequest("fn.image must be a non-empty OCI image reference")
	}
	port := fn.Port
	if port <= 0 {
		port = defaultAppPort
	}
	if port > 65535 {
		return nil, zip.ErrBadRequest("fn.port must be between 1 and 65535")
	}
	route := strings.TrimSpace(fn.Route)
	if route == "" {
		route = "/v1/functions/" + in.App + "/invoke"
	}
	if !strings.HasPrefix(route, "/") || strings.ContainsAny(route, " \t\r\n") {
		return nil, zip.ErrBadRequest("fn.route must be an absolute URL path")
	}
	env := append([]client.DeployEnvSpec{}, fn.Env...)
	if fn.Handler != "" {
		env = append(env, client.DeployEnvSpec{Name: "FN_HANDLER", Value: fn.Handler})
	}
	env = append(env, client.DeployEnvSpec{Name: "FN_ROUTE", Value: route})

	labels := map[string]string{"hanzo.ai/function": in.App}
	if fn.Runtime != "" {
		labels["hanzo.ai/runtime"] = sanitizeLabelValue(fn.Runtime)
	}
	ann := map[string]string{"hanzo.ai/fn-route": route}
	if fn.Handler != "" {
		ann["hanzo.ai/fn-handler"] = fn.Handler
	}
	if fn.TimeoutSeconds > 0 {
		ann["hanzo.ai/fn-timeout"] = strconv.Itoa(fn.TimeoutSeconds)
	}
	if fn.Concurrency > 0 {
		ann["hanzo.ai/fn-concurrency"] = strconv.Itoa(fn.Concurrency)
	}

	replicas := max(fn.MinScale, 1)
	return buildWorkloadBundle(workloadBundleSpec{
		Name:             in.App,
		Namespace:        in.Namespace,
		Image:            ref,
		Port:             port,
		Replicas:         replicas,
		MinScale:         fn.MinScale,
		MaxScale:         fn.MaxScale,
		Env:              env,
		ImagePullSecrets: fn.ImagePullSecrets,
		Hosts:            fn.Hosts,
		Apex:             fn.Apex,
		ExtraLabels:      labels,
		ExtraAnnotations: ann,
	})
}

// ── 3. compose adapter (Docker Compose YAML -> K8s objects) ──────────────────

type composeFile struct {
	Services map[string]composeService `yaml:"services"`
	Volumes  map[string]any            `yaml:"volumes"`
}

type composeService struct {
	Image       string            `yaml:"image"`
	Ports       []any             `yaml:"ports"`
	Environment any               `yaml:"environment"`
	Command     any               `yaml:"command"`
	Entrypoint  any               `yaml:"entrypoint"`
	WorkingDir  string            `yaml:"working_dir"`
	Volumes     []any             `yaml:"volumes"`
	Labels      any               `yaml:"labels"`
	Privileged  bool              `yaml:"privileged"`
	NetworkMode string            `yaml:"network_mode"`
	PID         string            `yaml:"pid"`
	IPC         string            `yaml:"ipc"`
	User        string            `yaml:"user"`
	Devices     []any             `yaml:"devices"`
	CapAdd      []string          `yaml:"cap_add"`
	Deploy      composeDeploySpec `yaml:"deploy"`
}

type composeDeploySpec struct {
	Replicas  *int `yaml:"replicas"`
	Resources struct {
		Limits struct {
			CPUs   string `yaml:"cpus"`
			Memory string `yaml:"memory"`
		} `yaml:"limits"`
		Reservations struct {
			CPUs   string `yaml:"cpus"`
			Memory string `yaml:"memory"`
		} `yaml:"reservations"`
	} `yaml:"resources"`
}

func compileCompose(in CompileInput) ([]*unstructured.Unstructured, error) {
	if strings.TrimSpace(in.Compose) == "" {
		return nil, zip.ErrBadRequest("compose YAML is required for kind=compose")
	}
	var doc composeFile
	if err := yaml.Unmarshal([]byte(in.Compose), &doc); err != nil {
		return nil, zip.ErrBadRequest("invalid compose YAML: " + err.Error())
	}
	if len(doc.Services) == 0 {
		return nil, zip.ErrBadRequest("compose file declares no services")
	}
	names := slices.Sorted(maps.Keys(doc.Services))
	var out []*unstructured.Unstructured
	for _, svcName := range names {
		svc := doc.Services[svcName]
		if err := checkComposeSecurity(svcName, svc); err != nil {
			return nil, err
		}
		ref := strings.TrimSpace(svc.Image)
		if ref == "" || strings.ContainsAny(ref, " \t\r\n") {
			return nil, zip.ErrBadRequest(fmt.Sprintf("compose service %q must declare an image", svcName))
		}
		k8sName := composeObjectName(in.App, svcName, len(names) == 1)
		port, err := composePort(svc.Ports)
		if err != nil {
			return nil, zip.ErrBadRequest(fmt.Sprintf("compose service %q: %v", svcName, err))
		}
		env, err := composeEnv(svc.Environment)
		if err != nil {
			return nil, zip.ErrBadRequest(fmt.Sprintf("compose service %q: %v", svcName, err))
		}
		cmd, err := composeArgs(svc.Entrypoint)
		if err != nil {
			return nil, zip.ErrBadRequest(fmt.Sprintf("compose service %q entrypoint: %v", svcName, err))
		}
		args, err := composeArgs(svc.Command)
		if err != nil {
			return nil, zip.ErrBadRequest(fmt.Sprintf("compose service %q command: %v", svcName, err))
		}
		pvcName, mountPath, err := composeVolume(svcName, svc.Volumes, doc.Volumes)
		if err != nil {
			return nil, err
		}
		replicas := 1
		if svc.Deploy.Replicas != nil {
			if *svc.Deploy.Replicas < 0 {
				return nil, zip.ErrBadRequest(fmt.Sprintf("compose service %q replicas must be >= 0", svcName))
			}
			replicas = *svc.Deploy.Replicas
		}
		bundle, err := buildWorkloadBundle(workloadBundleSpec{
			Name:          k8sName,
			Namespace:     in.Namespace,
			Image:         ref,
			Port:          port,
			Replicas:      replicas,
			ReplicasSet:   svc.Deploy.Replicas != nil,
			Env:           env,
			Command:       cmd,
			Args:          args,
			WorkingDir:    strings.TrimSpace(svc.WorkingDir),
			StoragePVC:    pvcName,
			MountPath:     mountPath,
			CPURequest:    normalizeComposeCPU(svc.Deploy.Resources.Reservations.CPUs),
			CPULimit:      normalizeComposeCPU(svc.Deploy.Resources.Limits.CPUs),
			MemoryRequest: normalizeComposeMemory(svc.Deploy.Resources.Reservations.Memory),
			MemoryLimit:   normalizeComposeMemory(svc.Deploy.Resources.Limits.Memory),
			ExtraLabels:   map[string]string{"hanzo.ai/compose-service": sanitizeLabelValue(svcName)},
		})
		if err != nil {
			return nil, err
		}
		out = append(out, bundle...)
	}
	return out, nil
}

func checkComposeSecurity(svcName string, svc composeService) error {
	switch {
	case svc.Privileged:
		return zip.ErrBadRequest(fmt.Sprintf("compose service %q: privileged containers are not permitted", svcName))
	case strings.EqualFold(strings.TrimSpace(svc.NetworkMode), "host"):
		return zip.ErrBadRequest(fmt.Sprintf("compose service %q: host network_mode is not permitted", svcName))
	case strings.EqualFold(strings.TrimSpace(svc.PID), "host"):
		return zip.ErrBadRequest(fmt.Sprintf("compose service %q: host pid namespace is not permitted", svcName))
	case strings.EqualFold(strings.TrimSpace(svc.IPC), "host"):
		return zip.ErrBadRequest(fmt.Sprintf("compose service %q: host ipc namespace is not permitted", svcName))
	case len(svc.Devices) > 0:
		return zip.ErrBadRequest(fmt.Sprintf("compose service %q: host devices are not permitted", svcName))
	}
	if u := strings.TrimSpace(svc.User); u != "" {
		uid, _, _ := strings.Cut(u, ":")
		if uid == "0" || strings.EqualFold(uid, "root") {
			return zip.ErrBadRequest(fmt.Sprintf("compose service %q: running as root (uid 0) is not permitted", svcName))
		}
	}
	for _, capName := range svc.CapAdd {
		if dangerousCap(capName) {
			return zip.ErrBadRequest(fmt.Sprintf("compose service %q: capability %q is not permitted", svcName, capName))
		}
	}
	return nil
}

func composeObjectName(app, svc string, single bool) string {
	clean := sanitizeDNSLabel(svc)
	if single && (clean == app || clean == "") {
		return app
	}
	if clean == "" {
		return app
	}
	cand := app + "-" + clean
	if len(cand) <= 63 && appNameRE.MatchString(cand) {
		return cand
	}
	return tenantCDAppName(app, clean)
}

func composePort(ports []any) (int, error) {
	if len(ports) == 0 {
		return defaultAppPort, nil
	}
	for _, raw := range ports {
		switch v := raw.(type) {
		case int:
			if v > 0 && v <= 65535 {
				return v, nil
			}
			return 0, fmt.Errorf("invalid port %d", v)
		case string:
			s, _, _ := strings.Cut(strings.TrimSpace(v), "/")
			parts := strings.Split(s, ":")
			target := parts[len(parts)-1]
			p, err := strconv.Atoi(target)
			if err != nil || p <= 0 || p > 65535 {
				return 0, fmt.Errorf("invalid port mapping %q", v)
			}
			return p, nil
		case map[string]any:
			if t, ok := v["target"]; ok {
				switch n := t.(type) {
				case int:
					if n > 0 && n <= 65535 {
						return n, nil
					}
				case int64:
					if n > 0 && n <= 65535 {
						return int(n), nil
					}
				}
			}
			return 0, fmt.Errorf("compose port object requires integer target")
		}
	}
	return defaultAppPort, nil
}

func composeEnv(raw any) ([]client.DeployEnvSpec, error) {
	if raw == nil {
		return nil, nil
	}
	var out []client.DeployEnvSpec
	switch v := raw.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(v)) {
			val := ""
			if v[k] != nil {
				val = fmt.Sprint(v[k])
			}
			out = append(out, client.DeployEnvSpec{Name: k, Value: val})
		}
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("environment entry must be a string")
			}
			k, val, _ := strings.Cut(s, "=")
			if strings.TrimSpace(k) == "" {
				return nil, fmt.Errorf("empty environment key in %q", s)
			}
			out = append(out, client.DeployEnvSpec{Name: strings.TrimSpace(k), Value: val})
		}
	default:
		return nil, fmt.Errorf("environment must be a map or list")
	}
	return out, nil
}

func composeArgs(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case string:
		fields := strings.Fields(v)
		if len(fields) == 0 {
			return nil, nil
		}
		return fields, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, fmt.Sprint(item))
		}
		return out, nil
	default:
		return nil, fmt.Errorf("must be a string or list of strings")
	}
}

func composeVolume(svcName string, vols []any, declared map[string]any) (pvc, mount string, err error) {
	for _, raw := range vols {
		switch v := raw.(type) {
		case string:
			src, dst, ok := strings.Cut(strings.TrimSpace(v), ":")
			if !ok || src == "" || dst == "" {
				return "", "", zip.ErrBadRequest(fmt.Sprintf("compose service %q: invalid volume %q", svcName, v))
			}
			dst, _, _ = strings.Cut(dst, ":")
			if strings.HasPrefix(src, "/") || strings.HasPrefix(src, ".") || strings.HasPrefix(src, "~") || strings.Contains(src, "/") {
				return "", "", zip.ErrBadRequest(fmt.Sprintf("compose service %q: host bind mount %q is not permitted; use a named volume", svcName, src))
			}
			if len(declared) > 0 {
				if _, exists := declared[src]; !exists {
					return "", "", zip.ErrBadRequest(fmt.Sprintf("compose service %q: volume %q is not declared in top-level volumes", svcName, src))
				}
			}
			if !appNameRE.MatchString(src) {
				return "", "", zip.ErrBadRequest(fmt.Sprintf("compose service %q: volume name %q must be a DNS-1123 label", svcName, src))
			}
			return src, dst, nil
		case map[string]any:
			typ, _ := v["type"].(string)
			if strings.EqualFold(typ, "bind") {
				return "", "", zip.ErrBadRequest(fmt.Sprintf("compose service %q: host bind mounts are not permitted", svcName))
			}
			src, _ := v["source"].(string)
			dst, _ := v["target"].(string)
			if src == "" || dst == "" || !appNameRE.MatchString(src) {
				return "", "", zip.ErrBadRequest(fmt.Sprintf("compose service %q: volume requires DNS-1123 source and target", svcName))
			}
			return src, dst, nil
		}
	}
	return "", "", nil
}

func normalizeComposeCPU(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		return fmt.Sprintf("%dm", int(f*1000))
	}
	return s
}

func normalizeComposeMemory(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasSuffix(lower, "m") && !strings.HasSuffix(lower, "mi"):
		return s[:len(s)-1] + "Mi"
	case strings.HasSuffix(lower, "g") && !strings.HasSuffix(lower, "gi"):
		return s[:len(s)-1] + "Gi"
	case strings.HasSuffix(lower, "k") && !strings.HasSuffix(lower, "ki"):
		return s[:len(s)-1] + "Ki"
	}
	return s
}

// ── 4. chart adapter (Helm v3: charts/app values OR customer chart) ──────────

type chartAppValues struct {
	PartOf             string `yaml:"partOf"`
	Component          string `yaml:"component"`
	Replicas           *int   `yaml:"replicas"`
	Strategy           string `yaml:"strategy"`
	MinReadySeconds    int    `yaml:"minReadySeconds"`
	ServiceAccountName string `yaml:"serviceAccountName"`
	Workload           struct {
		Kind        string `yaml:"kind"`
		ServiceName string `yaml:"serviceName"`
	} `yaml:"workload"`
	RollingUpdate struct {
		MaxSurge       string `yaml:"maxSurge"`
		MaxUnavailable string `yaml:"maxUnavailable"`
	} `yaml:"rollingUpdate"`
	Image struct {
		Repository string `yaml:"repository"`
		Tag        string `yaml:"tag"`
		Digest     string `yaml:"digest"`
	} `yaml:"image"`
	ImagePullSecrets []struct {
		Name string `yaml:"name"`
	} `yaml:"imagePullSecrets"`
	Ports []struct {
		ContainerPort int `yaml:"containerPort"`
	} `yaml:"ports"`
	Env []struct {
		Name      string `yaml:"name"`
		Value     string `yaml:"value"`
		ValueFrom *struct {
			SecretKeyRef *struct {
				Name string `yaml:"name"`
				Key  string `yaml:"key"`
			} `yaml:"secretKeyRef"`
		} `yaml:"valueFrom"`
	} `yaml:"env"`
	Resources struct {
		Requests struct {
			CPU    string `yaml:"cpu"`
			Memory string `yaml:"memory"`
		} `yaml:"requests"`
		Limits struct {
			CPU    string `yaml:"cpu"`
			Memory string `yaml:"memory"`
		} `yaml:"limits"`
	} `yaml:"resources"`
	Ingress struct {
		Enabled bool  `yaml:"enabled"`
		Hosts   []any `yaml:"hosts"`
	} `yaml:"ingress"`
	Autoscaling struct {
		Enabled     bool `yaml:"enabled"`
		MinReplicas int  `yaml:"minReplicas"`
		MaxReplicas int  `yaml:"maxReplicas"`
	} `yaml:"autoscaling"`
	PDB struct {
		Enabled        bool   `yaml:"enabled"`
		MinAvailable   string `yaml:"minAvailable"`
		MaxUnavailable string `yaml:"maxUnavailable"`
	} `yaml:"pdb"`
	Secrets struct {
		Enabled    bool   `yaml:"enabled"`
		Name       string `yaml:"name"`
		SecretName string `yaml:"secretName"`
		Env        string `yaml:"env"`
		Path       string `yaml:"path"`
		Items      []struct {
			Key  string `yaml:"key"`
			Name string `yaml:"name"`
		} `yaml:"items"`
	} `yaml:"secrets"`
	VolumeClaimTemplates []struct {
		Name             string `yaml:"name"`
		MountPath        string `yaml:"mountPath"`
		StorageClassName string `yaml:"storageClassName"`
		Size             string `yaml:"size"`
	} `yaml:"volumeClaimTemplates"`
	TopologySpread struct {
		Enabled           bool   `yaml:"enabled"`
		MaxSkew           int    `yaml:"maxSkew"`
		TopologyKey       string `yaml:"topologyKey"`
		WhenUnsatisfiable string `yaml:"whenUnsatisfiable"`
	} `yaml:"topologySpread"`
	Command []string `yaml:"command"`
	Args    []string `yaml:"args"`
}

func compileChart(in CompileInput) ([]*unstructured.Unstructured, error) {
	if in.Chart == nil {
		return nil, zip.ErrBadRequest("chart spec is required for kind=chart")
	}
	cs := *in.Chart
	if len(cs.Templates) > 0 || strings.TrimSpace(cs.Archive) != "" {
		return compileCustomerHelmChart(in, cs)
	}
	return compileBuiltinAppChart(in, cs)
}

func compileBuiltinAppChart(in CompileInput, cs client.DeployChartSpec) ([]*unstructured.Unstructured, error) {
	if strings.TrimSpace(cs.Values) == "" {
		return nil, zip.ErrBadRequest("chart.values is required when using the built-in app chart")
	}
	var v chartAppValues
	if err := yaml.Unmarshal([]byte(cs.Values), &v); err != nil {
		return nil, zip.ErrBadRequest("invalid chart values YAML: " + err.Error())
	}
	repo := strings.TrimSpace(v.Image.Repository)
	if repo == "" {
		return nil, zip.ErrBadRequest("chart values must declare image.repository")
	}
	var ref string
	switch {
	case strings.TrimSpace(v.Image.Digest) != "":
		ref = repo + "@" + strings.TrimSpace(v.Image.Digest)
	case strings.TrimSpace(v.Image.Tag) != "":
		ref = repo + ":" + strings.TrimSpace(v.Image.Tag)
	default:
		ref = repo + ":latest"
	}
	port := defaultAppPort
	if len(v.Ports) > 0 && v.Ports[0].ContainerPort > 0 {
		port = v.Ports[0].ContainerPort
	}
	replicas := 1
	if v.Replicas != nil {
		replicas = *v.Replicas
	}
	env := make([]client.DeployEnvSpec, 0, len(v.Env))
	for _, e := range v.Env {
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			env = append(env, client.DeployEnvSpec{
				Name:       e.Name,
				SecretName: e.ValueFrom.SecretKeyRef.Name,
				SecretKey:  e.ValueFrom.SecretKeyRef.Key,
			})
		} else {
			env = append(env, client.DeployEnvSpec{Name: e.Name, Value: e.Value})
		}
	}
	pullSecrets := make([]string, 0, len(v.ImagePullSecrets))
	for _, ps := range v.ImagePullSecrets {
		if strings.TrimSpace(ps.Name) != "" {
			pullSecrets = append(pullSecrets, strings.TrimSpace(ps.Name))
		}
	}
	var hosts []string
	if v.Ingress.Enabled {
		for _, h := range v.Ingress.Hosts {
			switch hv := h.(type) {
			case string:
				if s := strings.TrimSpace(hv); s != "" {
					hosts = append(hosts, s)
				}
			case map[string]any:
				if s, _ := hv["host"].(string); strings.TrimSpace(s) != "" {
					hosts = append(hosts, strings.TrimSpace(s))
				}
			}
		}
	}
	minScale, maxScale := 0, 0
	if v.Autoscaling.Enabled && v.Autoscaling.MaxReplicas > 0 {
		minScale = max(v.Autoscaling.MinReplicas, 1)
		maxScale = max(v.Autoscaling.MaxReplicas, minScale)
	}
	extra := map[string]string{}
	if strings.TrimSpace(v.Component) != "" {
		extra["app.kubernetes.io/component"] = sanitizeLabelValue(v.Component)
	}
	name := cmp.Or(strings.TrimSpace(cs.ReleaseName), in.App)
	if !appNameRE.MatchString(name) {
		return nil, zip.ErrBadRequest("chart releaseName must be a DNS-1123 label")
	}
	var vcts []workloadVCTSpec
	for _, vct := range v.VolumeClaimTemplates {
		if strings.TrimSpace(vct.Name) == "" {
			continue
		}
		vcts = append(vcts, workloadVCTSpec{
			Name:             strings.TrimSpace(vct.Name),
			MountPath:        cmp.Or(strings.TrimSpace(vct.MountPath), "/data"),
			StorageClassName: strings.TrimSpace(vct.StorageClassName),
			Size:             cmp.Or(strings.TrimSpace(vct.Size), "10Gi"),
		})
	}
	var kmsSpec *workloadKMSSecretSpec
	if v.Secrets.Enabled {
		items := make([]string, 0, len(v.Secrets.Items))
		for _, it := range v.Secrets.Items {
			if k := cmp.Or(strings.TrimSpace(it.Key), strings.TrimSpace(it.Name)); k != "" {
				items = append(items, k)
			}
		}
		kmsSpec = &workloadKMSSecretSpec{
			Name:       cmp.Or(strings.TrimSpace(v.Secrets.Name), name+"-secrets"),
			SecretName: cmp.Or(strings.TrimSpace(v.Secrets.SecretName), name+"-env"),
			Env:        cmp.Or(strings.TrimSpace(v.Secrets.Env), "prod"),
			Path:       strings.TrimSpace(v.Secrets.Path),
			Items:      items,
		}
	}
	var pdbSpec *workloadPDBSpec
	if v.PDB.Enabled {
		pdbSpec = &workloadPDBSpec{
			MinAvailable:   strings.TrimSpace(v.PDB.MinAvailable),
			MaxUnavailable: strings.TrimSpace(v.PDB.MaxUnavailable),
		}
	}
	var spreadSpec *workloadTopologySpreadSpec
	if v.TopologySpread.Enabled {
		spreadSpec = &workloadTopologySpreadSpec{
			MaxSkew:           max(v.TopologySpread.MaxSkew, 1),
			TopologyKey:       cmp.Or(strings.TrimSpace(v.TopologySpread.TopologyKey), "kubernetes.io/hostname"),
			WhenUnsatisfiable: cmp.Or(strings.TrimSpace(v.TopologySpread.WhenUnsatisfiable), "ScheduleAnyway"),
		}
	}
	return buildWorkloadBundle(workloadBundleSpec{
		Name:                 name,
		Namespace:            in.Namespace,
		WorkloadKind:         strings.TrimSpace(v.Workload.Kind),
		ServiceName:          strings.TrimSpace(v.Workload.ServiceName),
		Image:                ref,
		Port:                 port,
		Replicas:             replicas,
		ReplicasSet:          v.Replicas != nil,
		MinScale:             minScale,
		MaxScale:             maxScale,
		MinReadySeconds:      v.MinReadySeconds,
		MaxSurge:             strings.TrimSpace(v.RollingUpdate.MaxSurge),
		MaxUnavailable:       strings.TrimSpace(v.RollingUpdate.MaxUnavailable),
		ServiceAccountName:   strings.TrimSpace(v.ServiceAccountName),
		Env:                  env,
		ImagePullSecrets:     pullSecrets,
		Strategy:             v.Strategy,
		Hosts:                hosts,
		Command:              v.Command,
		Args:                 v.Args,
		CPURequest:           v.Resources.Requests.CPU,
		CPULimit:             v.Resources.Limits.CPU,
		MemoryRequest:        v.Resources.Requests.Memory,
		MemoryLimit:          v.Resources.Limits.Memory,
		PDB:                  pdbSpec,
		KMSSecret:            kmsSpec,
		VolumeClaimTemplates: vcts,
		TopologySpread:       spreadSpec,
		ExtraLabels:          extra,
	})
}

// Customer Helm v3 rendering (compileCustomerHelmChart, helmFiles, schema
// validation, subcharts, archive extraction) lives in helm.go.

func cleanChartPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return "", zip.ErrBadRequest("invalid chart path " + p)
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", zip.ErrBadRequest("chart path must stay within the chart directory: " + p)
	}
	return clean, nil
}

func deepMergeValues(base, over map[string]any) {
	for k, ov := range over {
		if om, ok := ov.(map[string]any); ok {
			if bm, ok := base[k].(map[string]any); ok {
				deepMergeValues(bm, om)
				continue
			}
		}
		base[k] = ov
	}
}

// ── 5. k8s adapter (raw multi-document Kubernetes YAML / JSON) ───────────────

func compileK8s(raw string) ([]*unstructured.Unstructured, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, zip.ErrBadRequest("manifests are required for kind=k8s")
	}
	dec := yaml.NewDecoder(strings.NewReader(raw))
	var out []*unstructured.Unstructured
	for {
		var node any
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, zip.ErrBadRequest("invalid Kubernetes YAML: " + err.Error())
		}
		if node == nil {
			continue
		}
		yBytes, err := yaml.Marshal(node)
		if err != nil {
			return nil, zip.ErrBadRequest("marshal manifest: " + err.Error())
		}
		jBytes, err := syaml.YAMLToJSON(yBytes)
		if err != nil {
			return nil, zip.ErrBadRequest("convert manifest to JSON: " + err.Error())
		}
		if string(bytes.TrimSpace(jBytes)) == "null" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal(jBytes, &obj); err != nil {
			return nil, zip.ErrBadRequest("manifest document must be a Kubernetes object: " + err.Error())
		}
		if len(obj) == 0 {
			continue
		}
		// Re-decode via k8sjson so whole numbers are int64 (matching store.go).
		norm, err := decode(append(append([]byte("["), jBytes...), ']'))
		if err != nil {
			return nil, zip.ErrBadRequest("decode Kubernetes object: " + err.Error())
		}
		out = append(out, norm...)
		if len(out) > maxK8sObjects {
			return nil, zip.ErrBadRequest(fmt.Sprintf("manifest declares more than %d objects", maxK8sObjects))
		}
	}
	if len(out) == 0 {
		return nil, zip.ErrBadRequest("manifests contain no Kubernetes objects")
	}
	return out, nil
}

// ── Shared workload bundle builder ───────────────────────────────────────────

type workloadPDBSpec struct {
	MinAvailable   string
	MaxUnavailable string
}

type workloadKMSSecretSpec struct {
	Name       string
	SecretName string
	Env        string
	Path       string
	Items      []string
}

type workloadVCTSpec struct {
	Name             string
	MountPath        string
	StorageClassName string
	Size             string
}

type workloadTopologySpreadSpec struct {
	MaxSkew           int
	TopologyKey       string
	WhenUnsatisfiable string
}

type workloadBundleSpec struct {
	Name                 string
	Namespace            string
	WorkloadKind         string
	ServiceName          string
	Image                string
	Port                 int
	Replicas             int
	ReplicasSet          bool
	MinScale             int
	MaxScale             int
	MinReadySeconds      int
	MaxSurge             string
	MaxUnavailable       string
	ServiceAccountName   string
	Env                  []client.DeployEnvSpec
	ImagePullSecrets     []string
	StoragePVC           string
	MountPath            string
	Strategy             string
	Hosts                []string
	Apex                 string
	Command              []string
	Args                 []string
	WorkingDir           string
	CPURequest           string
	CPULimit             string
	MemoryRequest        string
	MemoryLimit          string
	PDB                  *workloadPDBSpec
	KMSSecret            *workloadKMSSecretSpec
	VolumeClaimTemplates []workloadVCTSpec
	TopologySpread       *workloadTopologySpreadSpec
	ExtraLabels          map[string]string
	ExtraAnnotations     map[string]string
}

func buildWorkloadBundle(s workloadBundleSpec) ([]*unstructured.Unstructured, error) {
	kind := cmp.Or(strings.TrimSpace(s.WorkloadKind), "Deployment")
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet":
	default:
		return nil, zip.ErrBadRequest("unsupported workload.kind " + kind + " (must be Deployment, StatefulSet, or DaemonSet)")
	}
	selector := map[string]any{
		nameLabel:     s.Name,
		instanceLabel: s.Name,
	}
	podLabels := map[string]any{
		nameLabel:     s.Name,
		instanceLabel: s.Name,
	}
	for k, v := range s.ExtraLabels {
		podLabels[k] = v
	}

	container := map[string]any{
		"name":  s.Name,
		"image": s.Image,
		"ports": []any{
			map[string]any{"name": "http", "containerPort": int64(s.Port)},
		},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
		},
	}
	if len(s.Command) > 0 {
		container["command"] = stringsToAny(s.Command)
	}
	if len(s.Args) > 0 {
		container["args"] = stringsToAny(s.Args)
	}
	if s.WorkingDir != "" {
		container["workingDir"] = s.WorkingDir
	}
	if envList := buildK8sEnv(s.Env); len(envList) > 0 {
		container["env"] = envList
	}
	if res := buildK8sResources(s.CPURequest, s.CPULimit, s.MemoryRequest, s.MemoryLimit); res != nil {
		container["resources"] = res
	}

	podSpec := map[string]any{
		"containers": []any{container},
	}
	if s.ServiceAccountName != "" {
		podSpec["serviceAccountName"] = s.ServiceAccountName
	}
	if len(s.ImagePullSecrets) > 0 {
		ips := make([]any, 0, len(s.ImagePullSecrets))
		for _, n := range s.ImagePullSecrets {
			if strings.TrimSpace(n) != "" {
				ips = append(ips, map[string]any{"name": strings.TrimSpace(n)})
			}
		}
		if len(ips) > 0 {
			podSpec["imagePullSecrets"] = ips
		}
	}
	if s.TopologySpread != nil {
		podSpec["topologySpreadConstraints"] = []any{
			map[string]any{
				"maxSkew":           int64(s.TopologySpread.MaxSkew),
				"topologyKey":       s.TopologySpread.TopologyKey,
				"whenUnsatisfiable": s.TopologySpread.WhenUnsatisfiable,
				"labelSelector":     map[string]any{"matchLabels": selector},
			},
		}
	}

	strategy := strings.TrimSpace(s.Strategy)
	var volMounts []any
	if s.StoragePVC != "" {
		mountPath := cmp.Or(strings.TrimSpace(s.MountPath), "/data")
		volMounts = append(volMounts, map[string]any{"name": "data", "mountPath": mountPath})
		podSpec["volumes"] = []any{
			map[string]any{
				"name":                  "data",
				"persistentVolumeClaim": map[string]any{"claimName": s.StoragePVC},
			},
		}
		if strategy == "" && kind == "Deployment" {
			strategy = "Recreate"
		}
	}
	var vcts []any
	if kind == "StatefulSet" && len(s.VolumeClaimTemplates) > 0 {
		for _, vct := range s.VolumeClaimTemplates {
			volMounts = append(volMounts, map[string]any{"name": vct.Name, "mountPath": vct.MountPath})
			pvcSpec := map[string]any{
				"accessModes": []any{"ReadWriteOnce"},
				"resources": map[string]any{
					"requests": map[string]any{"storage": vct.Size},
				},
			}
			if vct.StorageClassName != "" {
				pvcSpec["storageClassName"] = vct.StorageClassName
			}
			vcts = append(vcts, map[string]any{
				"metadata": map[string]any{"name": vct.Name},
				"spec":     pvcSpec,
			})
		}
	}
	if len(volMounts) > 0 {
		container["volumeMounts"] = volMounts
	}

	tmplMeta := map[string]any{"labels": podLabels}
	if len(s.ExtraAnnotations) > 0 {
		ann := map[string]any{}
		for k, v := range s.ExtraAnnotations {
			ann[k] = v
		}
		tmplMeta["annotations"] = ann
	}

	wlSpec := map[string]any{
		"selector": map[string]any{"matchLabels": selector},
		"template": map[string]any{
			"metadata": tmplMeta,
			"spec":     podSpec,
		},
	}
	if s.MinReadySeconds > 0 {
		wlSpec["minReadySeconds"] = int64(s.MinReadySeconds)
	}
	switch kind {
	case "Deployment":
		// When an HPA is declared (MaxScale > 0), omit spec.replicas so the
		// Deployment and HPA never fight over replica ownership.
		if s.MaxScale <= 0 {
			r := s.Replicas
			if r == 0 && !s.ReplicasSet {
				r = 1
			}
			wlSpec["replicas"] = int64(r)
		}
		if strategy != "" || s.MaxSurge != "" || s.MaxUnavailable != "" {
			st := map[string]any{"type": cmp.Or(strategy, "RollingUpdate")}
			if st["type"] == "RollingUpdate" && (s.MaxSurge != "" || s.MaxUnavailable != "") {
				ru := map[string]any{}
				if s.MaxSurge != "" {
					ru["maxSurge"] = parseIntOrString(s.MaxSurge)
				}
				if s.MaxUnavailable != "" {
					ru["maxUnavailable"] = parseIntOrString(s.MaxUnavailable)
				}
				st["rollingUpdate"] = ru
			}
			wlSpec["strategy"] = st
		}
	case "StatefulSet":
		r := s.Replicas
		if r == 0 && !s.ReplicasSet {
			r = 1
		}
		wlSpec["replicas"] = int64(r)
		wlSpec["serviceName"] = cmp.Or(s.ServiceName, s.Name)
		if strategy != "" {
			uType := strategy
			if uType == "Recreate" {
				uType = "OnDelete"
			}
			wlSpec["updateStrategy"] = map[string]any{"type": uType}
		}
		if len(vcts) > 0 {
			wlSpec["volumeClaimTemplates"] = vcts
		}
	case "DaemonSet":
		if strategy != "" || s.MaxUnavailable != "" {
			uType := cmp.Or(strategy, "RollingUpdate")
			if uType == "Recreate" {
				uType = "OnDelete"
			}
			us := map[string]any{"type": uType}
			if uType == "RollingUpdate" && s.MaxUnavailable != "" {
				us["rollingUpdate"] = map[string]any{"maxUnavailable": parseIntOrString(s.MaxUnavailable)}
			}
			wlSpec["updateStrategy"] = us
		}
	}

	wlMeta := map[string]any{"name": s.Name, "namespace": s.Namespace}
	if len(s.ExtraLabels) > 0 {
		l := map[string]any{}
		for k, v := range s.ExtraLabels {
			l[k] = v
		}
		wlMeta["labels"] = l
	}
	if len(s.ExtraAnnotations) > 0 {
		ann := map[string]any{}
		for k, v := range s.ExtraAnnotations {
			ann[k] = v
		}
		wlMeta["annotations"] = ann
	}

	wl := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       kind,
		"metadata":   wlMeta,
		"spec":       wlSpec,
	}}
	svc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": s.Name, "namespace": s.Namespace},
		"spec": map[string]any{
			"type":     "ClusterIP",
			"selector": selector,
			"ports": []any{
				map[string]any{
					"name":       "http",
					"port":       int64(80),
					"targetPort": int64(s.Port),
				},
			},
		},
	}}

	objs := []*unstructured.Unstructured{wl, svc}
	if ing := buildIngressObject(s.Namespace, s.Name, s.Hosts, s.Apex); ing != nil {
		objs = append(objs, ing)
	}
	if s.MaxScale > 0 && kind == "Deployment" {
		minR := max(s.MinScale, 1)
		maxR := max(s.MaxScale, minR)
		hpa := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "autoscaling/v2",
			"kind":       "HorizontalPodAutoscaler",
			"metadata":   map[string]any{"name": s.Name, "namespace": s.Namespace},
			"spec": map[string]any{
				"scaleTargetRef": map[string]any{
					"apiVersion": "apps/v1",
					"kind":       "Deployment",
					"name":       s.Name,
				},
				"minReplicas": int64(minR),
				"maxReplicas": int64(maxR),
			},
		}}
		objs = append(objs, hpa)
	}
	if s.PDB != nil {
		pdbSpec := map[string]any{
			"selector": map[string]any{"matchLabels": selector},
		}
		switch {
		case s.PDB.MinAvailable != "":
			pdbSpec["minAvailable"] = parseIntOrString(s.PDB.MinAvailable)
		case s.PDB.MaxUnavailable != "":
			pdbSpec["maxUnavailable"] = parseIntOrString(s.PDB.MaxUnavailable)
		default:
			pdbSpec["minAvailable"] = int64(1)
		}
		objs = append(objs, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "policy/v1",
			"kind":       "PodDisruptionBudget",
			"metadata":   map[string]any{"name": s.Name, "namespace": s.Namespace},
			"spec":       pdbSpec,
		}})
	}
	if s.KMSSecret != nil {
		kmsSpec := map[string]any{
			"managedSecretReference": map[string]any{
				"secretName":      s.KMSSecret.SecretName,
				"secretNamespace": s.Namespace,
			},
			"envSlug": s.KMSSecret.Env,
		}
		if s.KMSSecret.Path != "" {
			kmsSpec["secretsPath"] = s.KMSSecret.Path
		}
		if len(s.KMSSecret.Items) > 0 {
			kmsSpec["secretKeys"] = stringsToAny(s.KMSSecret.Items)
		}
		objs = append(objs, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kms.hanzo.ai/v1",
			"kind":       "KMSSecret",
			"metadata":   map[string]any{"name": s.KMSSecret.Name, "namespace": s.Namespace},
			"spec":       kmsSpec,
		}})
	}
	return objs, nil
}

func parseIntOrString(raw string) any {
	if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
		return n
	}
	return strings.TrimSpace(raw)
}

// buildIngressObject renders a networking.k8s.io/v1 Ingress for hosts routed to
// serviceName:80, or nil when hosts is empty.
func buildIngressObject(ns, serviceName string, hosts []string, apex string) *unstructured.Unstructured {
	clean := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if s := strings.ToLower(strings.TrimSpace(h)); s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return nil
	}
	rules := make([]any, 0, len(clean))
	var customTLS []any
	for _, h := range clean {
		rules = append(rules, map[string]any{
			"host": h,
			"http": map[string]any{
				"paths": []any{
					map[string]any{
						"path":     "/",
						"pathType": "Prefix",
						"backend": map[string]any{
							"service": map[string]any{
								"name": serviceName,
								"port": map[string]any{"number": int64(80)},
							},
						},
					},
				},
			},
		})
		if apex == "" || !strings.HasSuffix(h, "."+apex) || strings.Contains(strings.TrimSuffix(h, "."+apex), ".") {
			customTLS = append(customTLS, h)
		}
	}
	ann := map[string]any{"ingress.kubernetes.io/router.priority": appIngressPriority}
	spec := map[string]any{"rules": rules}
	if len(customTLS) > 0 {
		ann["cert-manager.io/cluster-issuer"] = defaultChartIssuer
		spec["tls"] = []any{
			map[string]any{
				"hosts":      customTLS,
				"secretName": serviceName + "-tls",
			},
		}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata": map[string]any{
			"name":        serviceName,
			"namespace":   ns,
			"annotations": ann,
		},
		"spec": spec,
	}}
}

func buildK8sEnv(in []client.DeployEnvSpec) []any {
	if len(in) == 0 {
		return nil
	}
	out := make([]any, 0, len(in))
	for _, e := range in {
		if strings.TrimSpace(e.Name) == "" {
			continue
		}
		if e.SecretName != "" {
			key := cmp.Or(e.SecretKey, e.Name)
			out = append(out, map[string]any{
				"name": e.Name,
				"valueFrom": map[string]any{
					"secretKeyRef": map[string]any{
						"name":     e.SecretName,
						"key":      key,
						"optional": true,
					},
				},
			})
		} else {
			out = append(out, map[string]any{"name": e.Name, "value": e.Value})
		}
	}
	return out
}

func buildK8sResources(cpuReq, cpuLim, memReq, memLim string) map[string]any {
	req, lim := map[string]any{}, map[string]any{}
	if cpuReq != "" {
		req["cpu"] = cpuReq
	}
	if memReq != "" {
		req["memory"] = memReq
	}
	if cpuLim != "" {
		lim["cpu"] = cpuLim
	}
	if memLim != "" {
		lim["memory"] = memLim
	}
	if len(req) == 0 && len(lim) == 0 {
		return nil
	}
	out := map[string]any{}
	if len(req) > 0 {
		out["requests"] = req
	}
	if len(lim) > 0 {
		out["limits"] = lim
	}
	return out
}

// ── Unconditional confinement & pod-security filter ──────────────────────────

// clusterScopedKinds are NEVER permitted in a /v1/cd release.
var clusterScopedKinds = map[string]bool{
	"Namespace": true, "Node": true, "ClusterRole": true, "ClusterRoleBinding": true,
	"PersistentVolume": true, "StorageClass": true, "CustomResourceDefinition": true,
	"ValidatingWebhookConfiguration": true, "MutatingWebhookConfiguration": true,
	"ValidatingAdmissionPolicy": true, "ValidatingAdmissionPolicyBinding": true,
	"IngressClass": true, "PriorityClass": true, "RuntimeClass": true,
	"APIService": true, "TokenReview": true, "SubjectAccessReview": true,
	"SelfSubjectAccessReview": true, "CertificateSigningRequest": true,
	"VolumeAttachment": true, "CSIDriver": true, "CSINode": true,
}

// tenantAllowedKinds is the closed allowlist of namespaced Kubernetes kinds a
// non-SuperAdmin tenant release may declare inside tenant-<org>.
var tenantAllowedKinds = map[string]bool{
	"Deployment":              true,
	"StatefulSet":             true,
	"Service":                 true,
	"ConfigMap":               true,
	"Ingress":                 true,
	"HorizontalPodAutoscaler": true,
	"PodDisruptionBudget":     true,
	"PersistentVolumeClaim":   true,
}

func confineObjects(in CompileInput, objs []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	if len(objs) == 0 {
		return nil, zip.ErrBadRequest("release compiled to zero Kubernetes objects")
	}
	out := make([]*unstructured.Unstructured, 0, len(objs))
	for _, raw := range objs {
		if raw == nil {
			continue
		}
		o := raw.DeepCopy()
		if o.GetAPIVersion() == "" || o.GetKind() == "" || o.GetName() == "" {
			return nil, zip.ErrBadRequest("every Kubernetes object requires apiVersion, kind, and metadata.name")
		}
		if !appNameRE.MatchString(o.GetName()) {
			return nil, zip.ErrBadRequest(fmt.Sprintf("%s: metadata.name must be a DNS-1123 label", id(o)))
		}
		if clusterScopedKinds[o.GetKind()] {
			return nil, zip.ErrBadRequest(fmt.Sprintf("%s: cluster-scoped resources are not permitted in a CD release", id(o)))
		}
		if o.GroupVersionKind().Group == "hanzo.ai" && (o.GetKind() == "App" || o.GetKind() == "Service" || o.GetKind() == "Function") {
			return nil, zip.ErrBadRequest(fmt.Sprintf("%s: legacy hanzo-operator CRs are retired; compile to native Kubernetes workloads", id(o)))
		}
		if o.GetNamespace() == "" {
			o.SetNamespace(in.Namespace)
		}
		if err := permitted(o, in.Namespace); err != nil {
			return nil, err
		}
		if !in.SuperAdmin {
			if !tenantAllowedKinds[o.GetKind()] {
				return nil, zip.ErrBadRequest(fmt.Sprintf("%s: kind %q is not permitted for tenant releases", id(o), o.GetKind()))
			}
			if isWorkload(o) {
				if err := checkTenantPodSecurity(o); err != nil {
					return nil, err
				}
			}
		}
		o = declared(o)
		stamps := map[string]string{
			appLabel:       in.CDApp,
			managedByLabel: "hanzo-cd",
			kindLabel:      in.Kind,
		}
		if in.Org != "" {
			stamps[orgLabel] = in.Org
		}
		if in.Project != "" {
			stamps[projectLabel] = in.Project
		}
		o.SetLabels(over(o.GetLabels(), stamps))
		out = append(out, o)
	}
	if err := complete(out); err != nil {
		return nil, err
	}
	return out, nil
}

func checkTenantPodSecurity(o *unstructured.Unstructured) error {
	spec, _, _ := unstructured.NestedMap(o.Object, "spec", "template", "spec")
	if spec == nil {
		return nil
	}
	for _, flag := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if b, _ := spec[flag].(bool); b {
			return zip.ErrBadRequest(fmt.Sprintf("%s: %s is not permitted for tenant workloads", id(o), flag))
		}
	}
	if vols, ok := spec["volumes"].([]any); ok {
		for _, v := range vols {
			if m, ok := v.(map[string]any); ok {
				if _, has := m["hostPath"]; has {
					return zip.ErrBadRequest(fmt.Sprintf("%s: hostPath volumes are not permitted for tenant workloads", id(o)))
				}
			}
		}
	}
	if psc, ok := spec["securityContext"].(map[string]any); ok {
		if isZeroUID(psc["runAsUser"]) {
			return zip.ErrBadRequest(fmt.Sprintf("%s: runAsUser=0 is not permitted for tenant workloads", id(o)))
		}
	}
	if rc, _ := spec["runtimeClassName"].(string); strings.TrimSpace(rc) == "" {
		_ = unstructured.SetNestedField(o.Object, "vm", "spec", "template", "spec", "runtimeClassName")
	} else {
		switch strings.TrimSpace(rc) {
		case "vm", "kvm", "hanzo-vm", "visor":
		default:
			return zip.ErrBadRequest(fmt.Sprintf("%s: runtimeClassName %q is not permitted for tenant workloads (use vm, kvm, hanzo-vm, or visor)", id(o), rc))
		}
	}
	var secErr error
	containers(o, func(c map[string]any) {
		if secErr != nil {
			return
		}
		sc, _ := c["securityContext"].(map[string]any)
		if sc == nil {
			return
		}
		if b, _ := sc["privileged"].(bool); b {
			secErr = zip.ErrBadRequest(fmt.Sprintf("%s: privileged containers are not permitted for tenant workloads", id(o)))
			return
		}
		if b, _ := sc["allowPrivilegeEscalation"].(bool); b {
			secErr = zip.ErrBadRequest(fmt.Sprintf("%s: allowPrivilegeEscalation=true is not permitted for tenant workloads", id(o)))
			return
		}
		if isZeroUID(sc["runAsUser"]) {
			secErr = zip.ErrBadRequest(fmt.Sprintf("%s: runAsUser=0 is not permitted for tenant workloads", id(o)))
			return
		}
		if caps, ok := sc["capabilities"].(map[string]any); ok {
			if adds, ok := caps["add"].([]any); ok {
				for _, item := range adds {
					if name, _ := item.(string); dangerousCap(name) {
						secErr = zip.ErrBadRequest(fmt.Sprintf("%s: capability %q is not permitted for tenant workloads", id(o), name))
						return
					}
				}
			}
		}
	})
	return secErr
}

func isZeroUID(v any) bool {
	switch n := v.(type) {
	case int64:
		return n == 0
	case int:
		return n == 0
	case float64:
		return n == 0
	}
	return false
}

func dangerousCap(name string) bool {
	switch strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(name), "CAP_")) {
	case "ALL", "SYS_ADMIN", "NET_ADMIN", "SYS_PTRACE", "DAC_OVERRIDE", "SYS_MODULE", "SYS_RAWIO", "NET_RAW":
		return true
	}
	return false
}

func stringsToAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func sanitizeDNSLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case !prevDash && b.Len() > 0:
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 63 {
		out = strings.TrimRight(out[:63], "-")
	}
	return out
}

func sanitizeLabelValue(s string) string {
	out := sanitizeDNSLabel(s)
	if out == "" {
		return "unknown"
	}
	return out
}
