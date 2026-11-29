package agents

import (
	"testing"
	"hanzoai/visor"
)

func TestCacheAwarePolicy(t *testing.T) {
	policy := NewCacheAwarePolicy()
	replicas := []visor.GPUReplica{
		{ID: "r1", Load: 50},
		{ID: "r2", Load: 30},
		{ID: "r3", Load: 20},
	}
	
	// Test least-loaded fallback
	selected := policy.Select("test-prompt", replicas)
	if selected.ID != "r3" {
		t.Errorf("Expected least-loaded replica r3, got %s", selected.ID)
	}
	
	// Test cache hit preference
	policy.UpdateCache("test-prompt", "r1", true)
	policy.UpdateCache("test-prompt", "r2", true)
	selected = policy.Select("test-prompt", replicas)
	if selected.ID != "r1" {
		t.Errorf("Expected cache-hit replica r1, got %s", selected.ID)
	}
}