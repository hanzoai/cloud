// SPDX-License-Identifier: Apache-2.0 OR MIT

package main

import "testing"

func TestRunBenchmark(t *testing.T) {
	rep, err := runBenchmark(15, 10)
	if err != nil {
		t.Fatalf("runBenchmark: %v", err)
	}
	if !rep.AcceptancePassed {
		t.Fatalf("expected AcceptancePassed=true")
	}
	if rep.Trust.Passed != rep.Trust.Total || rep.Trust.Total != 14 {
		t.Fatalf("expected 14/14 trust checks passed, got %d/%d", rep.Trust.Passed, rep.Trust.Total)
	}
	if rep.Decentralization.IndependentShare != 1.0 || rep.Decentralization.HanzoAdminOverridePresent {
		t.Fatalf("decentralization invariant failed")
	}
	if !rep.Sovereignty.ForkHydrationPassed || !rep.Sovereignty.CrossForkReplayBlocked {
		t.Fatalf("sovereignty invariant failed")
	}
	if len(rep.NegativeRegimes) != 3 {
		t.Fatalf("expected 3 negative regimes, got %d", len(rep.NegativeRegimes))
	}
	for _, r := range rep.NegativeRegimes {
		if !r.Passed {
			t.Fatalf("negative regime %s failed", r.Name)
		}
	}
}
