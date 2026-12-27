// Copyright © 2026 Hanzo AI. Apache-2.0 License.

package manifest

import "testing"

func BenchmarkNormalizeCanonical(b *testing.B) {
	paths := []string{
		"/v1/chat/completions",
		"/v1/agent/sessions/sess_123",
		"/v1/network/identities",
		"/v1/cd/applications/hanzo-cloud",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if got := Normalize(paths[i&3]); got == "" {
			b.Fatal("empty")
		}
	}
}

func BenchmarkNormalizeAliased(b *testing.B) {
	paths := []string{
		"/v1/agents/sessions/sess_123",
		"/v1/fleet/reservations",
		"/v1/k8s/clusters",
		"/v1/flow/runs/run_1",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if got := Normalize(paths[i&3]); got == "" {
			b.Fatal("empty")
		}
	}
}
