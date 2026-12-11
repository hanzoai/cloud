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
	for _, m := range picker {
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
	}
	if !slices.Equal(seenFamilies, wantFamilies) {
		t.Fatalf("picker family order = %v, want %v", seenFamilies, wantFamilies)
	}
}

func TestPinnedHistoricalZen6FlagshipsNeverSilentlySubstituted(t *testing.T) {
	pickerIDs := make(map[string]bool)
	for _, m := range PickerModels() {
		pickerIDs[m.ID] = true
	}

	for _, id := range []string{"zen6", "zen6-max", "zen6-coder", "zen6-flash"} {
		if pickerIDs[id] {
			t.Errorf("superseded %q must be hidden from default picker", id)
		}
		m, ok := ResolveModel(id)
		if !ok {
			t.Fatalf("pinned historical %q must remain resolvable", id)
		}
		if m.ID != id {
			t.Errorf("ResolveModel(%q) returned %q — silent substitution forbidden", id, m.ID)
		}
		if !m.Deprecated || !m.HiddenInPicker {
			t.Errorf("historical %q must have Deprecated=true and HiddenInPicker=true", id)
		}
		if !strings.HasPrefix(m.HFRepo, "zenlm/zen6") || strings.Contains(m.HFRepo, "zen7") {
			t.Errorf("historical %q must retain zenlm/zen6* weights, got %q", id, m.HFRepo)
		}
	}
}
