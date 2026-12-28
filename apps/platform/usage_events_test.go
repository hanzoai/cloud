package platform

import (
	"context"
	"slices"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func usagePod(name, phase, reason string, at time.Time) *unstructured.Unstructured {
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"spec": map[string]any{
			"containers": []any{
				map[string]any{"name": "broker", "resources": map[string]any{"limits": map[string]any{"memory": "128Mi"}}},
				map[string]any{"name": "runner", "resources": map[string]any{
					"requests": map[string]any{"cpu": "1500m"},
					"limits":   map[string]any{"cpu": "6", "memory": "16Gi"},
				}},
			},
			"overhead": map[string]any{"cpu": "100m", "memory": "256Mi"},
		},
		"status": map[string]any{
			"phase": phase,
			"containerStatuses": []any{
				map[string]any{"name": "broker", "state": map[string]any{"terminated": map[string]any{"reason": "OOMKilled"}}},
				map[string]any{"name": "runner", "state": map[string]any{"terminated": map[string]any{
					"reason": reason, "finishedAt": at.Format(time.RFC3339Nano),
				}}},
			},
		},
	}}
	pod.SetName(name)
	pod.SetLabels(map[string]string{"hanzo.ai/runner": "factory", orgAnnotation: "hanzo"})
	pod.SetAnnotations(map[string]string{orgAnnotation: "hanzo", workloadAnnotation: "w", archAnnotation: "amd64"})
	return pod
}

func TestRunnerUsageEvents(t *testing.T) {
	ctx := context.Background()
	// No Kubernetes client. Recording a terminal event requires no other reads.
	s := &cloud.Service[state]{State: state{store: newTestStore(t)}}
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	previous := record{org: "hanzo", workload: "w", arch: "amd64", pod: "prior", cpu: 700, cpuPeak: 2400, mem: 10 * gi}
	if err := s.State.store.recordRun(ctx, previous, at.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	oom := usagePod("oom", "Failed", "OOMKilled", at)
	for _, pod := range []*unstructured.Unstructured{oom, oom.DeepCopy()} {
		if err := recordRunnerUsage(s, ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	history := func(since time.Time) []run {
		t.Helper()
		got, err := s.State.store.runs(ctx, "hanzo", "w", "amd64", usageKept, since)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// One OOM row, no overhead, CPU request as fallback, prior measurements retained.
	want := []run{{cpu: 1500, peak: 1500, mem: 16 * gi}, {cpu: 700, peak: 2400, mem: 10 * gi}}
	if got := history(time.Time{}); !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got := history(at.Add(time.Second)); len(got) != 0 {
		t.Fatalf("replay renewed old history: %+v", got)
	}
}

func TestRunnerUsageIgnoresUnconfirmedPeaks(t *testing.T) {
	ctx := context.Background()
	s := &cloud.Service[state]{State: state{store: newTestStore(t)}}
	now := time.Now()
	partial := usagePod("partial", "Failed", "OOMKilled", now)
	partial.SetAnnotations(nil)
	success := usagePod("success", "Succeeded", "Completed", now)
	a := success.GetAnnotations()
	a["hanzo.ai/memory-peak"] = "1Gi"
	success.SetAnnotations(a)
	for _, pod := range []*unstructured.Unstructured{
		partial, success,
		usagePod("running", "Running", "OOMKilled", now),
		usagePod("other-container", "Failed", "Error", now),
		usagePod("expired", "Failed", "OOMKilled", now.Add(-historyAge-time.Hour)),
	} {
		if err := recordRunnerUsage(s, ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := s.State.store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM platform_runner_usage").Scan(&count); err != nil || count != 0 {
		t.Fatalf("recorded %d unconfirmed peaks, err=%v", count, err)
	}
}
