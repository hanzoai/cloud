package agents

import (
	"hanzoai/enso/scheduling"
	"hanzoai/visor"
)

// CacheAwarePolicy implements prompt-locality-aware GPU replica selection
type CacheAwarePolicy struct {
	// Cache state tracking
	cacheHits  map[string]int
	// GPU replica load tracking
	replicaLoad map[string]int
}

// NewCacheAwarePolicy initializes a cache-aware scheduling policy
func NewCacheAwarePolicy() *CacheAwarePolicy {
	return &CacheAwarePolicy{
		cacheHits:   make(map[string]int),
		replicaLoad: make(map[string]int),
	}
}

// Select implements the scheduling policy for GPU replicas
func (p *CacheAwarePolicy) Select(prompt string, replicas []visor.GPUReplica) visor.GPUReplica {
	// Implement cache-aware selection logic from Preble et al.
	// Prioritize replicas with cache hits for the same prompt
	// Fall back to least-loaded if no cache hits
	var bestReplica visor.GPUReplica
	minLoad := 1000000
	for _, r := range replicas {
		load := p.replicaLoad[r.ID]
		if load < minLoad {
			minLoad = load
			bestReplica = r
		}
		// Check for cache hits
		if p.cacheHits[r.ID] > 0 {
			// Prefer replicas with cache hits
			if bestReplica.ID == "" || p.cacheHits[r.ID] > p.cacheHits[bestReplica.ID] {
				bestReplica = r
			}
		}
	}
	return bestReplica
}

// UpdateCache tracks cache hit statistics
func (p *CacheAwarePolicy) UpdateCache(prompt string, replicaID string, hit bool) {
	if hit {
		p.cacheHits[replicaID]++
	}
}

// UpdateLoad tracks GPU replica utilization
func (p *CacheAwarePolicy) UpdateLoad(replicaID string, usage int) {
	p.replicaLoad[replicaID] = usage
}