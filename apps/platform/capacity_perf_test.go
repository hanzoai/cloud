package platform

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

func TestCapacityReadsPreserveSpec(t *testing.T) {
	pod := &unstructured.Unstructured{Object: map[string]any{"spec": capacityFixture()}}
	before := pod.DeepCopy()
	spec := pod.Object["spec"].(map[string]any)
	if got, want := podRequest(spec), (amount{cpu: 100, mem: 256 << 20, disk: 10 << 30}); got != want {
		t.Fatalf("requests = %+v, want %+v", got, want)
	}
	if got, want := podLimit(spec), (amount{cpu: 4100, mem: (8 << 30) + (256 << 20), disk: 60 << 30}); got != want {
		t.Fatalf("limits = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(before, pod) {
		t.Fatal("capacity scan mutated pod")
	}
}

func BenchmarkFactoryPodResources(b *testing.B) {
	spec := capacityFixture()
	b.ReportAllocs()
	for b.Loop() {
		_ = podRequest(spec)
		_ = podLimit(spec)
	}
}
