package aimodel

import (
	"regexp"
	"strings"
)

// Finalized Zen 1-8 public catalog taxonomy rules:
//   - Eight generations (Zen 1..7 public open weights; Zen 8 public live_research opt-in federated evolution, certified=false).
//   - No fractional generations (zen3.5, zen4.5, zen5.5, zen5.8, zen6.5, zen7.5).
//   - No Flash, Max, Bolt, or 125B aliases.
//   - Only Zen 7 has generation-prefixed -coder and -cyber variants.
//   - Permanent specialist names carry no generation prefix (zen-image, zen-asr,
//     zen-tts, zen-video, zen-director, zen-3d, zen-world, zen-embedding,
//     zen-reranker, zen-guard, zen-musician, zen-dub-live, zen-translator, ...).
var (
	rePrivateZenGen   = regexp.MustCompile(`^zen(?:9|[1-9][0-9]+)(?:$|[-\.])`)
	reFractionalZen   = regexp.MustCompile(`^zen[0-9]+\.[0-9]+`)
	reRetiredZenTier  = regexp.MustCompile(`(?:^|-)(?:flash|max|bolt|125b)(?:$|-)`)
	reRetiredGenRole  = regexp.MustCompile(`^zen[1-6]-(?:coder|cyber|pro|ultra|turbo|lite|fast|plus)(?:$|-)`)
	reGenPrefixedSpec = regexp.MustCompile(`^zen[1-7]-(?:image|tts|asr|audio|voice|vl|vision|video|director|3d|world|embedding|rerank|reranker|guard|omni|ocr|music|musician|foley|dub|translator|aligner|scribe|designer|agent|eco|router|blog|relational|tabular)(?:$|-)`)
)

// isZenID reports whether base (already lowercased and namespace-stripped) is a
// Zen model identifier. Non-Zen families (enso, kai, openai/*, google/*, etc.)
// return false so they are never affected by Zen taxonomy rules.
func isZenID(base string) bool {
	if base == "zen" || strings.HasPrefix(base, "zen-") {
		return true
	}
	if len(base) >= 4 && strings.HasPrefix(base, "zen") && base[3] >= '0' && base[3] <= '9' {
		return true
	}
	return false
}

// normalizeZenID strips optional zenlm/ or hanzo/ namespace prefixes and lowercases.
func normalizeZenID(id string) string {
	s := strings.ToLower(strings.TrimSpace(id))
	s = strings.TrimPrefix(s, "zenlm/")
	s = strings.TrimPrefix(s, "hanzo/")
	return s
}

// IsRetiredOrPrivateZen reports whether id is a retired Zen alias (Flash, Max,
// Bolt, 125B, fractional generation, retired generation-prefixed coder/pro, or
// generation-prefixed specialist) or a private Zen 8+ model that must not be
// advertised in the public /v1/models catalog.
//
// Non-Zen models always return false. Legacy request routing on inference
// endpoints is unaffected by this catalog predicate.
func IsRetiredOrPrivateZen(id string) bool {
	base := normalizeZenID(id)
	if !isZenID(base) {
		return false
	}
	if rePrivateZenGen.MatchString(base) {
		return true
	}
	if reFractionalZen.MatchString(base) {
		return true
	}
	if reRetiredZenTier.MatchString(base) {
		return true
	}
	if reRetiredGenRole.MatchString(base) {
		return true
	}
	if reGenPrefixedSpec.MatchString(base) {
		return true
	}
	return false
}
