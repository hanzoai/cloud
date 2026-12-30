package aimodel

import (
	"slices"
	"strings"
	"testing"
)

func TestCanonicalRegistryAlphabeticalOrderAndMetadata(t *testing.T) {
	wantFamilies := []string{"Enso", "Kai", "Zen"}
	if got := CanonicalFamilies(); !slices.Equal(got, wantFamilies) {
		t.Fatalf("CanonicalFamilies() = %v, want %v", got, wantFamilies)
	}

	picker := PickerModels()
	if len(picker) == 0 {
		t.Fatal("PickerModels() returned empty slice")
	}

	var seenFamilies []string
	pickerIDs := make(map[string]bool, len(picker))
	for _, m := range picker {
		pickerIDs[m.ID] = true
		if len(seenFamilies) == 0 || seenFamilies[len(seenFamilies)-1] != m.Family {
			seenFamilies = append(seenFamilies, m.Family)
		}
		if m.Architecture == "" || m.Revision == "" || m.License == "" {
			t.Errorf("model %q missing architecture/revision/license", m.ID)
		}
		if len(m.Capabilities) == 0 || len(m.BackendCompatibility) == 0 || m.ContextLength <= 0 {
			t.Errorf("model %q missing capabilities/backendCompatibility/contextLength", m.ID)
		}
		if m.Availability != AvailabilityDownloadable && m.Availability != AvailabilityLocal && m.Availability != AvailabilityRemote {
			t.Errorf("model %q invalid availability %q", m.ID, m.Availability)
		}
		if IsRetiredOrPrivateZen(m.ID) {
			t.Errorf("picker-visible model %q violates Zen 1-8 public taxonomy", m.ID)
		}
	}
	if !slices.Equal(seenFamilies, wantFamilies) {
		t.Fatalf("picker family order = %v, want %v", seenFamilies, wantFamilies)
	}

	// Finalized public core Zen models and permanent specialist names must be visible.
	for _, want := range []string{
		"zen1", "zen2", "zen3", "zen4", "zen5",
		"zen6-nano", "zen6", "zen6-mini",
		"zen7", "zen7-mini", "zen7-coder", "zen7-cyber",
		"zen-image", "zen-asr", "zen-tts", "zen-video", "zen-director",
		"zen-3d", "zen-world", "zen-embedding", "zen-reranker", "zen-guard",
		"zen-musician", "zen-dub-live", "zen-translator",
	} {
		if !pickerIDs[want] {
			t.Errorf("finalized public Zen model %q missing from PickerModels()", want)
		}
	}

	// Zen 8 is public live_research (opt_in_federated=true, certified=false); Zen 9+ stays private/unlisted.
	z8, ok := ResolveModel("zen8")
	if !ok || z8.Stage != "live_research" || z8.Visibility != "public" || !z8.OptInFederated || z8.Certified {
		t.Fatalf("zen8 must be public live_research opt_in_federated=true certified=false, got ok=%v %+v", ok, z8)
	}
	for _, m := range CanonicalRegistry() {
		if strings.HasPrefix(strings.ToLower(m.ID), "zen9") {
			t.Errorf("unreleased Zen 9 entry leaked into CanonicalRegistry: %+v", m)
		}
	}

	// Verify live HF main SHAs, honest gate counts (never bogus 12/12), and zooUrl bindings.
	wantLive := map[string]struct {
		repo   string
		rev    string
		passed int
		zooURL string
	}{
		"zen1":           {"zenlm/zen1", "1a75c38a6f3e5538d7eee40f897ea956ac066669", 7, "/v1/zoo/models/zen1-7b"},
		"zen2":           {"zenlm/zen2", "4c3cba9e8ef00f4e8829b7b16f9aa9dbde997a1f", 6, "/v1/zoo/models/zen2-7b"},
		"zen3":           {"zenlm/zen3", "853a041e48bb2101a6e9ae92f773cbd2cb4a0031", 5, "/v1/zoo/models/zen3-8b"},
		"zen5":           {"zenlm/zen5", "25d19e1f57899f4011f76fc921b73b191d264508", 6, "/v1/zoo/models/zen5-nano-9b"},
		"zen6-nano-0.8b": {"zenlm/zen6-nano-mlx", "f54aec949fa94b8254c5442945e3d0117be7a193", 5, "/v1/zoo/models/zen6-nano-0.8b"},
	}
	for id, w := range wantLive {
		m, ok := ResolveModel(id)
		if !ok {
			t.Fatalf("ResolveModel(%q) = false", id)
		}
		if m.HFRepo != w.repo || m.HFRevision != w.rev || m.GatesPassed != w.passed || m.GatesTotal != 12 || m.ZooURL != w.zooURL {
			t.Errorf("model %q = repo:%q rev:%q gates:%d/%d zoo:%q, want %+v",
				id, m.HFRepo, m.HFRevision, m.GatesPassed, m.GatesTotal, m.ZooURL, w)
		}
	}
}

func TestRetiredZenAliasesHiddenAndNeverSilentlySubstituted(t *testing.T) {
	pickerIDs := make(map[string]bool)
	for _, m := range PickerModels() {
		pickerIDs[m.ID] = true
	}

	for _, id := range []string{
		"zen6-max", "zen6-coder", "zen6-flash", "zen7-flash", "zen-bolt",
		"zen3-image", "zen3-tts", "zen3-embedding", "zen3-reranker",
		"zen3-vl", "zen3-audio", "zen3-guard", "zen3-omni",
	} {
		if pickerIDs[id] {
			t.Errorf("retired alias %q must be hidden from PickerModels()", id)
		}
		m, ok := ResolveModel(id)
		if !ok {
			t.Fatalf("pinned legacy alias %q must remain resolvable via ResolveModel", id)
		}
		if m.ID != id {
			t.Errorf("ResolveModel(%q) returned %q — silent substitution forbidden", id, m.ID)
		}
		if !m.Deprecated || !m.HiddenInPicker {
			t.Errorf("retired alias %q must have Deprecated=true and HiddenInPicker=true", id)
		}
		if m.ReplacedBy == "" {
			t.Errorf("retired alias %q must declare ReplacedBy", id)
		}
	}
}

func TestIsRetiredOrPrivateZen(t *testing.T) {
	retiredOrPrivate := []string{
		// Explicitly retired live aliases
		"zen6-flash", "zen7-flash", "zen6-max", "zen6-coder",
		"zen3-image", "zen3-tts", "zen-bolt",
		// Namespace-prefixed retired aliases
		"zenlm/zen6-flash", "hanzo/zen6-flash", "ZEN7-FLASH",
		// Other Flash / Max / 125B / Bolt variants
		"zen5-flash", "zen-flash", "zen7-max", "zen6-coder-max",
		"zen6-125b", "zen6-125b-a6b", "zen7-125b",
		// Fractional generations
		"zen3.5", "zen4.5", "zen5.5", "zen5.8", "zen5.8-coder", "zen6.5", "zen7.5",
		// Retired generation-prefixed coder/pro/specialists
		"zen5-coder", "zen5-pro", "zen6-pro",
		"zen3-image-max", "zen3-image-sdxl", "zen3-tts-hd",
		"zen3-embedding", "zen3-reranker", "zen3-vl", "zen3-audio", "zen3-guard", "zen3-omni",
		"zen4-vl", "zen6-vl",
		// Unreleased Zen 9+
		"zen9", "zen10",
	}
	for _, id := range retiredOrPrivate {
		if !IsRetiredOrPrivateZen(id) {
			t.Errorf("IsRetiredOrPrivateZen(%q) = false, want true", id)
		}
	}

	allowed := []string{
		// Finalized public core Zen 1-8 (Zen 8 = public live_research, opt_in_federated=true, certified=false)
		"zen1", "zen1-7b", "zen2", "zen2-7b", "zen3", "zen3-8b",
		"zen4", "zen4-80b-a3b", "zen5", "zen5-nano-9b", "zen5-35b-a3b",
		"zen6-nano", "zen6-nano-0.8b", "zen6-nano-2b", "zen6-nano-4b", "zen6-nano-9b",
		"zen6", "zen6-27b", "zen6-mini", "zen6-mini-2b", "zen6-mini-4b", "zen6-mini-9b", "zen6-mini-27b",
		"zen7", "zen7-35b-a3b", "zen7-mini", "zen7-mini-35b-a3b",
		"zen7-coder", "zen7-coder-35b-a3b", "zen7-cyber", "zen7-cyber-35b-a3b",
		"zen8", "zen8-adaptive-moe", "zenlm/zen8",
		"zenlm/zen6", "hanzo/zen", "zen-coder",
		// Permanent specialists (no generation prefix)
		"zen-image", "zen-image-fast", "zen-image-ssd", "zen-image-edit",
		"zen-asr", "zen-asr-0.6b", "zen-asr-1.7b", "zen-aligner-0.6b",
		"zen-tts", "zen-tts-0.6b", "zen-tts-1.7b", "zen-voice", "zen-voice-mini",
		"zen-video", "zen-video-i2v", "zen-video-t2v", "zen-director", "zen-3d", "zen-world",
		"zen-embedding", "zen-embedding-0.6b", "zen-embedding-4b", "zen-embedding-8b", "zen-embedding-2", "zen-embedding-3",
		"zen-reranker", "zen-rerank", "zen-reranker-0.6b", "zen-reranker-4b", "zen-reranker-8b",
		"zen-guard", "zen-guard-5.8b", "zen-guard-gen-4b", "zen-guard-stream-0.6b",
		"zen-musician", "zen-music", "zen-foley", "zen-dub-live", "zen-translator",
		"zen-vl", "zen-ocr", "zen-scribe", "zen-relational", "zen-tabular",
		"zen-pro", "zen-finance", "zen-legal", "zen-medical", "zen-sql", "zen-translate",
		// Non-Zen families must never be touched
		"enso", "enso-auto", "enso-flash", "enso-pro", "enso-ultra", "enso-free",
		"kai", "kai-1", "kai-2", "typesafe/jev-1.13",
		"openai/gpt-4o", "anthropic/claude-opus-4-6", "google/gemini-2.5-flash",
		"deepseek/deepseek-v4-flash",
	}
	for _, id := range allowed {
		if IsRetiredOrPrivateZen(id) {
			t.Errorf("IsRetiredOrPrivateZen(%q) = true, want false", id)
		}
	}
}
