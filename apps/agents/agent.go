package agents

import (
	"hanzoai/visor"
	"hanzoai/enso/scheduling"
)

// Agent represents a distributed agent
type Agent struct {
	// ... existing fields ...
	scheduler *scheduling.CacheAwarePolicy
}

func NewAgent() *Agent {
	return &Agent{
		scheduler: scheduling.NewCacheAwarePolicy(),
	}
}
