package research

// do.go implements Hanzo Dō (HIP-1400 through HIP-1404) on the single research
// evidence store:
//
//   - HIP-1400: Component conformance manifest (/.well-known/hanzo-standard.json
//     and /v1/research/standard), embedded from hanzo-standard.json so the file
//     at rest and the wire answer cannot drift.
//   - HIP-1401: Evolutionary Candidate & Population Protocol — immutable,
//     content-addressed EvolutionCandidate DAG nodes restricted to the five
//     permitted mutation surfaces, multi-objective Pareto non-dominated frontier
//     selection, and independent qualification / rollback gating.
//   - HIP-1402: Hanzo XP — deterministic, non-transferable, retraction-reversible
//     read projection computed solely from qualified EvolutionCandidates and
//     independently replicated confirmatory ResearchClaims across the six skill
//     domains. Never stored as a mutable counter and never manually edited.
//   - HIP-1403: Autonomous Scientific Research Protocol — pre-registered
//     HypothesisRecords ordered by the store's monotone append clock (seq),
//     confirmatory vs exploratory claim separation (run.seq > hypothesis.seq),
//     independent clean-room replication, and CounterEvidence retraction.
//   - HIP-1404: Errors Become Fixes — structured regression records linking an
//     observed failure or CounterEvidence to the gate test that reproduces it
//     and the qualified EvolutionCandidate that resolves it.

import (
	_ "embed"

	"hanzo.ai/orm"
)

//go:embed hanzo-standard.json
var rawStandardManifest []byte

const (
	kindHypothesis = "research-hypothesis"
	kindClaim      = "research-claim"
	kindCandidate  = "research-candidate"
	kindRegression = "research-regression"

	xpRuleVersion = "1.0.0"
)

func init() {
	orm.Register[hypothesisRecord](kindHypothesis)
	orm.Register[claimRecord](kindClaim)
	orm.Register[candidateRecord](kindCandidate)
	orm.Register[regressionRecord](kindRegression)
}

// Closed vocabularies defined by HIP-1401, HIP-1402, HIP-1403 and HIP-1404.
var (
	mutationSurfaces = map[string]string{
		"harness.policy":    "harness",
		"engine.strategy":   "engine",
		"router.cascade":    "model",
		"model.adapter":     "model",
		"research.protocol": "science",
	}

	xpDomains = map[string]bool{
		"harness": true,
		"engine":  true,
		"model":   true,
		"sandbox": true,
		"science": true,
		"spec":    true,
	}

	claimModes = map[string]bool{
		"confirmatory": true,
		"exploratory":  true,
	}

	candidateStatuses = map[string]bool{
		"proposed":  true,
		"qualified": true,
		"promoted":  true,
		"retired":   true,
		"retracted": true,
	}

	regressionSources = map[string]bool{
		"eval_failure":        true,
		"production_error":    true,
		"counter_evidence":    true,
		"conformance_failure": true,
	}
)
