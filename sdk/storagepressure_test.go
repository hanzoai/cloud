package cloud

import (
	"testing"
	"time"
)

func TestStoragePolicyEvaluationAndHysteresis(t *testing.T) {
	p := DefaultStoragePolicy()
	now := time.Unix(1_700_000_000, 0)
	total := uint64(4 << 40) // 4 TiB

	// Normal at 80%, Monitor at 85%, Elevate at 90%, Warning at 95%, Critical at 97%, Emergency at 99%+
	cases := []struct {
		usedPct   float64
		wantTier  PressureTier
		wantDefer bool
		wantRefus bool
		wantEmerg bool
	}{
		{80, TierNormal, false, false, false},
		{85, TierMonitor, false, false, false},
		{90, TierElevate, true, false, false},
		{95, TierWarning, true, true, false},
		{97, TierCritical, true, true, false},
		{99.2, TierEmergency, true, true, true},
	}
	for _, tc := range cases {
		freeBytes := uint64(float64(total) * (100.0 - tc.usedPct) / 100.0)
		a := p.Evaluate(freeBytes, total, TierNormal, nil, now)
		if a.Tier != tc.wantTier || a.DeferDisposable != tc.wantDefer || a.RefuseDisposable != tc.wantRefus || a.EmergencyProtect != tc.wantEmerg {
			t.Fatalf("at %.1f%%: got %+v, want tier=%s defer=%v refuse=%v emerg=%v",
				tc.usedPct, a, tc.wantTier, tc.wantDefer, tc.wantRefus, tc.wantEmerg)
		}
	}

	// Hysteresis: recover from 99.2% to 98% stays Emergency; recover to 96% drops to Critical (not Emergency)
	prev := TierEmergency
	aHyst := p.Evaluate(uint64(float64(total)*0.02), total, prev, nil, now)
	if aHyst.Tier != TierEmergency {
		t.Fatalf("at 98%% after emergency: expected hysteresis to hold TierEmergency, got %s", aHyst.Tier)
	}
	aCrit := p.Evaluate(uint64(float64(total)*0.04), total, aHyst.Tier, nil, now)
	if aCrit.Tier != TierCritical || aCrit.EmergencyProtect {
		t.Fatalf("at 96%% recovery: expected TierCritical without EmergencyProtect, got %+v", aCrit)
	}
}
