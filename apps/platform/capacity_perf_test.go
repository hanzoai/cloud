package platform

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
)

func capacityFixture() map[string]any {
	env := make([]any, 24)
	for i := range env {
		env[i] = map[string]any{"name": "CONFIG", "value": "example"}
	}
	return map[string]any{
		"containers": []any{map[string]any{"name": "runner", "env": env, "resources": map[string]any{
			"requests": map[string]any{"cpu": "0", "memory": "0", "ephemeral-storage": "10Gi"},
			"limits":   map[string]any{"cpu": "4", "memory": "8Gi", "ephemeral-storage": "60Gi"}}}},
		"initContainers": []any{map[string]any{"name": "broker", "restartPolicy": "Always", "resources": map[string]any{"limits": map[string]any{"memory": "128Mi"}}}},
		"overhead":       map[string]any{"cpu": "100m", "memory": "256Mi"},
	}
}

func capacityPod(t testing.TB) *corev1.Pod {
	t.Helper()
	pod := new(corev1.Pod)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(map[string]any{"spec": capacityFixture()}, pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

func TestCapacityReadsPreserveSpec(t *testing.T) {
	pod := capacityPod(t)
	before := pod.DeepCopy()
	usage := podShape(&pod.Spec)
	if got, want := usage.req, (amount{cpu: 100, mem: 256 << 20, disk: 10 << 30}); got != want {
		t.Fatalf("requests = %+v, want %+v", got, want)
	}
	if got, want := usage.lim, (amount{cpu: 4100, mem: (8 << 30) + (384 << 20), disk: 60 << 30}); got != want {
		t.Fatalf("limits = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(before, pod) {
		t.Fatal("capacity scan mutated pod")
	}
}

func TestCapacityStartupPeak(t *testing.T) {
	spec := &capacityPod(t).Spec
	broker := &spec.InitContainers[0]
	broker.Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi")}
	// The broker remains up while an ordinary initializer runs.
	init := corev1.Container{Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("9Gi")},
	}}
	spec.InitContainers = append(spec.InitContainers, init)
	s := podShape(spec)
	if s.req.mem != 2*gi+288*mi || s.lim.mem != 9*gi+384*mi {
		t.Fatalf("overlapping startup charge: %+v", s)
	}
	// A broker that starts later cannot contribute to the earlier peak.
	spec.InitContainers[0], spec.InitContainers[1] = spec.InitContainers[1], spec.InitContainers[0]
	s = podShape(spec)
	if s.req.mem != 2*gi+256*mi || s.lim.mem != 9*gi+256*mi {
		t.Fatalf("sequential startup charge: %+v", s)
	}
	spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6")},
	}
	s = podShape(spec)
	if s.req.mem != 3*gi+256*mi || s.lim.cpu != 6100 || s.lim.mem != 9*gi+256*mi {
		t.Fatalf("pod-level resources: %+v", s)
	}
}

func BenchmarkFactoryPodResources(b *testing.B) {
	spec := &capacityPod(b).Spec
	b.ReportAllocs()
	for b.Loop() {
		_ = podShape(spec)
	}
}
