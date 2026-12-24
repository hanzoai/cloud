package sandbox

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A POD THE CLUSTER GAVE NO REASON FOR IS STILL DESCRIBED (#252): a coding
// lease failed with "pod m-... not running after 5m0s: no reason reported",
// which says nothing about whether the pod was ever scheduled.
func TestPodMessageDescribesAPodWithNoReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		pod  *unstructured.Unstructured
		want string
	}{
		{"not scheduled", &unstructured.Unstructured{Object: map[string]any{
			"status": map[string]any{"phase": "Pending"},
		}}, "phase Pending, not scheduled to a node yet"},
		{"scheduled, nothing started", &unstructured.Unstructured{Object: map[string]any{
			"spec":   map[string]any{"nodeName": "i-c"},
			"status": map[string]any{"phase": "Pending"},
		}}, "phase Pending on its node, which gave no reason (node i-c)"},
		{"no status yet", &unstructured.Unstructured{Object: map[string]any{}},
			"the cluster has not reported the pod's status yet"},
		{"init container failed", &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{"nodeName": "i-c"},
			"status": map[string]any{"phase": "Pending", "initContainerStatuses": []any{map[string]any{
				"name": "setup", "state": map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": int64(1)}},
			}},
			}}}, "container setup terminated: Error (exit 1)"},
		{"condition reason without a message", &unstructured.Unstructured{Object: map[string]any{
			"status": map[string]any{"phase": "Pending", "conditions": []any{map[string]any{
				"type": "PodScheduled", "status": "False", "reason": "Unschedulable",
			}}},
		}}, "PodScheduled Unschedulable"},
		{"being deleted", func() *unstructured.Unstructured {
			p := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"phase": "Pending"}}}
			now := metav1.Now()
			p.SetDeletionTimestamp(&now)
			return p
		}(), "the pod is being deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := podMessage(tc.pod)
			if strings.Contains(got, "no reason reported") || !strings.Contains(got, tc.want) {
				t.Fatalf("podMessage = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// CONTROL: a reason the cluster did give is still the one reported.
func TestPodMessageKeepsTheReasonTheClusterGave(t *testing.T) {
	pod := unschedulable("m-1", "0/9 nodes are available: 9 Insufficient cpu")
	if got := podMessage(pod); got != "0/9 nodes are available: 9 Insufficient cpu" {
		t.Fatalf("podMessage = %q", got)
	}
}
