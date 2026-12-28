// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package entitlement

import (
	"context"
	"math"
	"net/http"
	"slices"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/plane"
)

func makeContinuousBeats(deviceID string, start, end time.Time, step time.Duration) []Zen8Heartbeat {
	var beats []Zen8Heartbeat
	for ts := start.UTC(); !ts.After(end.UTC()); ts = ts.Add(step) {
		beats = append(beats, Zen8Heartbeat{
			DeviceID:  deviceID,
			Timestamp: ts,
			OptedIn:   true,
			Idle:      true,
			Signed:    true,
		})
	}
	return beats
}

// injectDowntime removes beats inside periodic 120s outage windows (<= 180s max gap
// so maxGap does not trip) until total dropped downtime reaches targetDowntime.
func makeBeatsWithControlledDowntime(deviceID string, start, end time.Time, outageCount int, outageLen time.Duration) []Zen8Heartbeat {
	beats := makeContinuousBeats(deviceID, start, end, Zen8HeartbeatInterval)
	if outageCount <= 0 || outageLen <= Zen8HeartbeatJitterGrace {
		return beats
	}
	totalSpan := end.Sub(start)
	spacing := totalSpan / time.Duration(outageCount+1)
	type window struct{ from, to time.Time }
	var drops []window
	for i := 1; i <= outageCount; i++ {
		wStart := start.Add(spacing * time.Duration(i))
		// Keep beat at wStart and next beat at wStart + outageLen so gap == outageLen
		// and accrued downtime == outageLen - 30s.
		drops = append(drops, window{from: wStart, to: wStart.Add(outageLen)})
	}
	filtered := make([]Zen8Heartbeat, 0, len(beats))
	for _, b := range beats {
		dropped := false
		for _, w := range drops {
			if b.Timestamp.After(w.from) && b.Timestamp.Before(w.to) {
				dropped = true
				break
			}
		}
		if !dropped {
			filtered = append(filtered, b)
		}
	}
	return filtered
}

// TestZen8BetaExemptFromCommerceEarlyAccessAndPublicGrant verifies that "zen8-beta"
// is in Beta (non-super-admin cannot self-enable), NEVER auto-granted by a commerce
// Max plan's EarlyAccess flag, and NEVER granted by public beta self-application.
func TestZen8BetaExemptFromCommerceEarlyAccessAndPublicGrant(t *testing.T) {
	if !slices.Contains(Beta, Zen8BetaProduct) {
		t.Fatalf("Beta = %v, want %q present", Beta, Zen8BetaProduct)
	}

	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		fc := newFakeCommerce()
		fc.early["acme"] = true
		fc.grant("acme", Zen8BetaProduct)
		mountEarly(t, fc)

		// Max plan carrying EarlyAccess must NOT unlock zen8-beta, and must not even call commerce.
		out, err := holds(plane.For(context.Background(), "acme"), &client.ProductIn{Product: Zen8BetaProduct})
		if err != nil {
			t.Fatalf("holds(acme, zen8-beta) unexpected error: %v", err)
		}
		if out.On {
			t.Fatal("commerce EarlyAccess unlocked zen8-beta — zen8-beta must be exempt")
		}
		if fc.calls != 0 {
			t.Fatalf("commerce called %d times for zen8-beta; want 0", fc.calls)
		}

		// Public beta self-grant (/entitlement/grant) must refuse zen8-beta.
		if _, err := grant(plane.For(context.Background(), "acme"), &client.ProductIn{Product: Zen8BetaProduct}); err == nil {
			t.Fatal("public beta grant succeeded for zen8-beta; must be refused")
		}

		// Non-super-admin POST /v1/entitlement/orgs/:org must return 403 even if commerce grants it.
		app, _ := mount(t, fc)
		code, body := send(t, app, orgMember("POST", "/v1/entitlement/orgs/acme", "acme", map[string]any{"add": []string{Zen8BetaProduct}}))
		if code != http.StatusForbidden {
			t.Fatalf("org member enabling zen8-beta: want 403, got %d (body=%s)", code, body)
		}

		// GET /v1/entitlement/orgs/acme for Max org auto-grants crm ONLY, never zen8-beta.
		code, body = send(t, app, orgMember("GET", "/v1/entitlement/orgs/acme", "acme", nil))
		if code != http.StatusOK {
			t.Fatalf("GET entitlements: want 200, got %d (body=%s)", code, body)
		}
		got := decodeEnabled(t, body)
		if !slices.Equal(got, []string{"crm"}) {
			t.Fatalf("Max org enabled = %v, want [crm] only (zen8-beta exempt)", got)
		}
	})
}

// TestZen8StateTransitionsAnd48hGate walks a device through every state transition:
// OptedOut -> Qualifying24h (12h) -> EligibleNextDay (24h, 0 credit, Beta locked, D+1) ->
// CommittedEpoch (36h, in D+1, 0 credit, Beta locked) -> ActiveCredited (48h+ with signed receipt).
func TestZen8StateTransitionsAnd48hGate(t *testing.T) {
	day0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// 1. OptedOut when opted_in=false or consent unsigned.
	devOut := Zen8ContributorDevice{
		DeviceID: "dev-01", OwnerSubject: "user-1", OrgID: "org-1",
		OptedIn: false, ConsentSigned: false, BaseComputeScore: 20,
	}
	ev := EvaluateZen8Contributor(devOut, nil, nil, day0)
	if ev.State != OptedOut || ev.Zen8BetaUnlocked || ev.CreditEarned != 0 {
		t.Fatalf("opted out: got state=%s unlocked=%v credit=%v", ev.State, ev.Zen8BetaUnlocked, ev.CreditEarned)
	}

	dev := Zen8ContributorDevice{
		DeviceID: "dev-01", OwnerSubject: "user-1", OrgID: "org-1",
		OptedIn: true, ConsentSigned: true, BaseComputeScore: 20, StakeAmount: 1000,
	}

	// 2. Qualifying24h at 12h elapsed (Stage 1 incomplete).
	t12h := day0.Add(12 * time.Hour)
	beats12h := makeContinuousBeats(dev.DeviceID, day0, t12h, Zen8HeartbeatInterval)
	ev = EvaluateZen8Contributor(dev, beats12h, nil, t12h)
	if ev.State != Qualifying24h || ev.Stage != 1 || ev.Zen8BetaUnlocked || ev.CreditEarned != 0 {
		t.Fatalf("12h qualifying: got state=%s stage=%d unlocked=%v credit=%v", ev.State, ev.Stage, ev.Zen8BetaUnlocked, ev.CreditEarned)
	}

	// 3. Stage 1 complete at hour 24 (2026-12-21 12:00 UTC) -> EligibleNextDay for D+1 (2026-12-22).
	// Strictly 0 credit and NO Zen 8 Beta unlock at hour 24!
	t24h := day0.Add(24 * time.Hour)
	beats24h := makeContinuousBeats(dev.DeviceID, day0, t24h, Zen8HeartbeatInterval)
	ev = EvaluateZen8Contributor(dev, beats24h, nil, t24h)
	if ev.State != EligibleNextDay {
		t.Fatalf("24h gate: want %s, got %s (reason=%s)", EligibleNextDay, ev.State, ev.Reason)
	}
	if ev.EarliestCohortDate != "2026-12-22" {
		t.Fatalf("24h gate: want strict D+1 2026-12-22, got %q", ev.EarliestCohortDate)
	}
	if ev.Zen8BetaUnlocked || ev.CreditEarned != 0 || ev.SIWeight != 0 {
		t.Fatalf("24h gate must NOT unlock beta or earn credit: unlocked=%v credit=%v si=%v",
			ev.Zen8BetaUnlocked, ev.CreditEarned, ev.SIWeight)
	}

	// 4. Mid-way through UTC D+1 committed epoch (2026-12-22 12:00 UTC) -> CommittedEpoch, still locked.
	t36h := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	beats36h := makeContinuousBeats(dev.DeviceID, day0, t36h, Zen8HeartbeatInterval)
	ev = EvaluateZen8Contributor(dev, beats36h, nil, t36h)
	if ev.State != CommittedEpoch || ev.Zen8BetaUnlocked || ev.CreditEarned != 0 {
		t.Fatalf("mid committed epoch: want %s locked, got state=%s unlocked=%v credit=%v",
			CommittedEpoch, ev.State, ev.Zen8BetaUnlocked, ev.CreditEarned)
	}

	// 5. Full UTC D+1 epoch closes (2026-12-23 00:00:30 UTC), WITHOUT signed receipt -> EpochForfeited!
	tClose := time.Date(2026, 12, 23, 0, 0, 30, 0, time.UTC)
	beatsFull := makeContinuousBeats(dev.DeviceID, day0, tClose, Zen8HeartbeatInterval)
	evNoReceipt := EvaluateZen8Contributor(dev, beatsFull, nil, tClose)
	if evNoReceipt.State != EpochForfeited || !evNoReceipt.EpochForfeited || evNoReceipt.Zen8BetaUnlocked || evNoReceipt.CreditEarned != 0 {
		t.Fatalf("closed epoch without receipt: want %s forfeited, got state=%s forfeited=%v unlocked=%v credit=%v",
			EpochForfeited, evNoReceipt.State, evNoReceipt.EpochForfeited, evNoReceipt.Zen8BetaUnlocked, evNoReceipt.CreditEarned)
	}

	// 6. Same closed UTC D+1 epoch WITH verified signed receipt -> ActiveCredited + Zen 8 Beta unlocked!
	receipts := []Zen8WorkReceipt{{
		ReceiptID: "rcpt-d1-001",
		DeviceID:  dev.DeviceID,
		EpochDate: "2026-12-22",
		IssuedAt:  time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC),
		Verified:  true,
	}}
	evActive := EvaluateZen8Contributor(dev, beatsFull, receipts, tClose)
	if evActive.State != ActiveCredited || !evActive.Zen8BetaUnlocked || evActive.CreditEarned <= 0 || evActive.SIWeight <= 0 {
		t.Fatalf("48h+ active credited: got state=%s unlocked=%v credit=%v si=%v reason=%s",
			evActive.State, evActive.Zen8BetaUnlocked, evActive.CreditEarned, evActive.SIWeight, evActive.Reason)
	}
	if !slices.Equal(evActive.CompletedCommittedEpochs, []string{"2026-12-22"}) {
		t.Fatalf("completed epochs = %v, want [2026-12-22]", evActive.CompletedCommittedEpochs)
	}

	// 7. Reboot grace (<= 600s) vs Suspended (> 600s) for already-active node.
	activeDev := dev
	activeDev.PreviouslyActive = true
	evGrace := EvaluateZen8Contributor(activeDev, beatsFull, receipts, tClose.Add(400*time.Second))
	if evGrace.State != ActiveCredited || !evGrace.InRebootGrace || !evGrace.Zen8BetaUnlocked {
		t.Fatalf("reboot grace (400s <= 600s): got state=%s grace=%v unlocked=%v",
			evGrace.State, evGrace.InRebootGrace, evGrace.Zen8BetaUnlocked)
	}
	evSusp := EvaluateZen8Contributor(activeDev, beatsFull, receipts, tClose.Add(700*time.Second))
	if evSusp.State != Suspended || evSusp.Zen8BetaUnlocked || !evSusp.EpochForfeited {
		t.Fatalf("reboot grace exceeded (700s > 600s): got state=%s unlocked=%v forfeited=%v",
			evSusp.State, evSusp.Zen8BetaUnlocked, evSusp.EpochForfeited)
	}

	// 8. Slashed device is immediately Slashed with 0 credit and Beta revoked.
	slashedDev := dev
	slashedDev.Slashed = true
	evSlashed := EvaluateZen8Contributor(slashedDev, beatsFull, receipts, tClose)
	if evSlashed.State != Slashed || evSlashed.Zen8BetaUnlocked || evSlashed.CreditEarned != 0 {
		t.Fatalf("slashed device: got state=%s unlocked=%v credit=%v", evSlashed.State, evSlashed.Zen8BetaUnlocked, evSlashed.CreditEarned)
	}
}

// TestZen8Availability985Vs995AndMaxGap tests the exact >99% availability boundary
// (98.5% fails, 99.5% passes, 180s gap passes, 210s gap fails).
func TestZen8Availability985Vs995AndMaxGap(t *testing.T) {
	start := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)

	// ~99.5% availability: 4 outages of 150s (each accrues 120s downtime => 480s / 86400s = 0.556% downtime => 99.44% > 99%).
	beats995 := makeBeatsWithControlledDowntime("dev-995", start, end, 4, 150*time.Second)
	win995 := MeasureZen8WindowAvailability(beats995, start, end)
	if !win995.Passed || win995.AvailabilityRatio <= 0.99 || win995.Downtime >= Zen8MaxDowntimePer24h {
		t.Fatalf("99.5%% window should PASS: %+v", win995)
	}

	// ~98.5% availability: 11 outages of 150s (each accrues 120s downtime => 1320s / 86400s = 1.528% downtime => 98.47% <= 99%).
	beats985 := makeBeatsWithControlledDowntime("dev-985", start, end, 11, 150*time.Second)
	win985 := MeasureZen8WindowAvailability(beats985, start, end)
	if win985.Passed || win985.AvailabilityRatio > 0.99 {
		t.Fatalf("98.5%% window MUST FAIL: %+v", win985)
	}

	// Single gap of 210s (> 180s maxHeartbeatGap) fails even though total downtime is tiny (~99.79%).
	beatsGap := makeBeatsWithControlledDowntime("dev-gap", start, end, 1, 210*time.Second)
	winGap := MeasureZen8WindowAvailability(beatsGap, start, end)
	if winGap.Passed || winGap.MaxObservedGap <= Zen8MaxHeartbeatGap {
		t.Fatalf("210s single gap MUST FAIL even with >99%% total availability: %+v", winGap)
	}
}

// TestZen8TwoPathAccessGate verifies fail-closed enforcement:
// - Researcher bypass (Path A) succeeds even with 0 devices
// - Expired/revoked researcher grant is denied
// - Verified 48h contributor (Path B) succeeds with scoped agent delegation
// - Hour-24 EligibleNextDay contributor is DENIED
// - Fail-closed stranger / empty subject or org is DENIED
func TestZen8TwoPathAccessGate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)

	// 1. Fail-closed stranger (no grant, no devices).
	dec := CheckZen8BetaAccess(ctx, Zen8BetaAccessRequest{
		Subject: "stranger-1",
		OrgID:   "org-random",
		Now:     now,
	})
	if dec.Allowed || dec.Path != Zen8PathDenied || dec.AgentTokenScope != nil {
		t.Fatalf("stranger must be denied: %+v", dec)
	}

	// 2. Fail-closed unauthenticated (missing subject/org).
	decAnon := CheckZen8BetaAccess(ctx, Zen8BetaAccessRequest{Now: now})
	if decAnon.Allowed || decAnon.Path != Zen8PathDenied {
		t.Fatalf("unauthenticated must be denied: %+v", decAnon)
	}

	// 3. Path A: active researcher grant bypasses 48h compute gate.
	future := now.Add(24 * time.Hour)
	decRes := CheckZen8BetaAccess(ctx, Zen8BetaAccessRequest{
		Subject: "researcher-1",
		OrgID:   "org-lab",
		Now:     now,
		ResearcherGrants: []Zen8ResearcherGrant{{
			GrantID:   "grant-lab-001",
			Subject:   "researcher-1",
			ExpiresAt: &future,
		}},
	})
	if !decRes.Allowed || decRes.Path != Zen8PathResearcherGrant || decRes.AgentTokenScope == nil {
		t.Fatalf("active researcher grant must allow: %+v", decRes)
	}
	if decRes.AgentTokenScope.CanAccessBlindHoldout {
		t.Fatal("researcher agent token must never grant blind holdout access")
	}

	// 4. Expired or revoked researcher grant fails closed.
	past := now.Add(-time.Minute)
	decExp := CheckZen8BetaAccess(ctx, Zen8BetaAccessRequest{
		Subject: "researcher-1",
		OrgID:   "org-lab",
		Now:     now,
		ResearcherGrants: []Zen8ResearcherGrant{
			{GrantID: "expired", Subject: "researcher-1", ExpiresAt: &past},
			{GrantID: "revoked", OrgID: "org-lab", Revoked: true},
		},
	})
	if decExp.Allowed || decExp.Path != Zen8PathDenied {
		t.Fatalf("expired/revoked grants must fail closed: %+v", decExp)
	}

	// 5. Hour-24 EligibleNextDay contributor is DENIED (must complete 48h).
	dev := Zen8ContributorDevice{
		DeviceID: "dev-contrib", OwnerSubject: "contrib-1", OrgID: "org-c",
		OptedIn: true, ConsentSigned: true, BaseComputeScore: 20,
	}
	dec24h := CheckZen8BetaAccess(ctx, Zen8BetaAccessRequest{
		Subject: "contrib-1",
		OrgID:   "org-c",
		Now:     now,
		Devices: []Zen8ContributorDevice{dev},
		Evaluations: map[string]Zen8ContributorEvaluation{
			dev.DeviceID: {DeviceID: dev.DeviceID, State: EligibleNextDay, Zen8BetaUnlocked: false},
		},
	})
	if dec24h.Allowed || dec24h.Path != Zen8PathDenied {
		t.Fatalf("hour-24 EligibleNextDay must be DENIED: %+v", dec24h)
	}

	// 6. Path B: verified 48h contributor (ActiveCredited) is ALLOWED with scoped agent delegation.
	dec48h := CheckZen8BetaAccess(ctx, Zen8BetaAccessRequest{
		Subject:         "contrib-1",
		OrgID:           "org-c",
		Now:             now,
		RevocationEpoch: 3,
		Devices:         []Zen8ContributorDevice{dev},
		Evaluations: map[string]Zen8ContributorEvaluation{
			dev.DeviceID: {
				DeviceID:         dev.DeviceID,
				State:            ActiveCredited,
				Zen8BetaUnlocked: true,
				SIWeight:         25.8125,
			},
		},
	})
	if !dec48h.Allowed || dec48h.Path != Zen8PathVerified48hContributor {
		t.Fatalf("verified 48h contributor must be allowed: %+v", dec48h)
	}
	if !slices.Equal(dec48h.QualifyingDeviceIDs, []string{"dev-contrib"}) {
		t.Fatalf("qualifying devices = %v, want [dev-contrib]", dec48h.QualifyingDeviceIDs)
	}
	if dec48h.AgentTokenScope == nil || dec48h.AgentTokenScope.CanAccessBlindHoldout || !dec48h.AgentTokenScope.CanShareSignedHmem || dec48h.AgentTokenScope.RevocationEpoch != 3 {
		t.Fatalf("unexpected agent token scope: %+v", dec48h.AgentTokenScope)
	}
}

// TestZen8ComputeSIWeightAntiWhaleAndParity verifies:
// - Whale with 0 compute gets 0 SI
// - Availability <= 0.99 gets 0 SI even with huge compute & stake
// - Concave log1p boost caps at +150% (2.5x)
// - Sub-linear diminishing returns: boost(10x) < 10 * boost(x)
func TestZen8ComputeSIWeightAntiWhaleAndParity(t *testing.T) {
	// Whale with zero real compute => 0 SI.
	if w := ComputeSIWeight(0, 1.0, 10_000_000); w != 0 {
		t.Fatalf("whale with 0 compute got %v, want 0", w)
	}
	if w := ComputeSIWeight(-5, 1.0, 10_000_000); w != 0 {
		t.Fatalf("negative compute got %v, want 0", w)
	}

	// Availability <= 0.99 => 0 SI even with real compute + huge stake.
	if w := ComputeSIWeight(50, 0.99, 1_000_000); w != 0 {
		t.Fatalf("availability == 0.99 got %v, want 0 (must be strictly > 0.99)", w)
	}
	if w := ComputeSIWeight(50, 0.985, 1_000_000); w != 0 {
		t.Fatalf("availability 98.5%% got %v, want 0", w)
	}

	// Exact parity values with cohort_scheduler.py:
	// base=10, avail=1.0 (bonus=1.10), stake=0 (mult=0) => 11.0
	if w := ComputeSIWeight(10, 1.0, 0); math.Abs(w-11.0) > 1e-6 {
		t.Fatalf("base=10 avail=1.0 stake=0: got %v, want 11.0", w)
	}
	// stake=1000 => 0.25 * ln(2) = 0.173287
	m1k := StakeMultiplier(1000)
	if math.Abs(m1k-0.173287) > 1e-6 {
		t.Fatalf("StakeMultiplier(1000) = %v, want 0.173287", m1k)
	}
	// base=10, avail=1.0 (bonus=1.10), stake=1000 => 10 * 1.10 * 1.173287 = 12.906157
	if w := ComputeSIWeight(10, 1.0, 1000); math.Abs(w-12.906157) > 1e-5 {
		t.Fatalf("base=10 avail=1.0 stake=1000: got %v, want 12.906157", w)
	}
	// Concave sub-linearity: StakeMultiplier(10000) < 10 * StakeMultiplier(1000)
	m10k := StakeMultiplier(10_000)
	if !(m10k > m1k && m10k < 10*m1k) {
		t.Fatalf("expected concave sub-linear growth: m1k=%v m10k=%v", m1k, m10k)
	}
	// Hard cap at +150% (2.5x): base=10, avail=1.0 (bonus=1.10), huge stake => 10 * 1.10 * 2.50 = 27.5
	if mHuge := StakeMultiplier(1e12); mHuge != Zen8MaxStakeMultiplier {
		t.Fatalf("StakeMultiplier(1e12) = %v, want cap %v", mHuge, Zen8MaxStakeMultiplier)
	}
	if w := ComputeSIWeight(10, 1.0, 1e12); math.Abs(w-27.5) > 1e-6 {
		t.Fatalf("capped whale weight = %v, want 27.5", w)
	}
}

// TestZen8EvaluateSlash verifies deterministic Byzantine slashing:
// credit forfeited, "zen8-beta" revoked, state Slashed, fraction in [10%, 25%].
func TestZen8EvaluateSlash(t *testing.T) {
	// Fraud -> 25% (2500 bps)
	for _, r := range []Zen8SlashReason{
		SlashReasonForgedSignature,
		SlashReasonForgedReceipt,
		SlashReasonReplayFraud,
		SlashReasonNormSpoofing,
		SlashReasonNaNInfPoisoning,
		SlashReasonDuplicateSubmission,
	} {
		dec := EvaluateSlash(r)
		if dec.NewState != Slashed || !dec.EpochCreditForfeited || !dec.Zen8BetaRevoked || dec.RevokedProduct != Zen8BetaProduct || !dec.StakeQuarantined {
			t.Fatalf("slash(%s) missing atomic revocation/forfeit: %+v", r, dec)
		}
		if dec.SlashBPS != Zen8SlashBpsFraud || dec.SlashFraction != 0.25 {
			t.Fatalf("slash(%s) = %d bps (%v), want 2500 bps (0.25)", r, dec.SlashBPS, dec.SlashFraction)
		}
		if amt := dec.SlashedAmount(2000); amt != 500 {
			t.Fatalf("SlashedAmount(2000) = %v, want 500", amt)
		}
	}

	// Tampering -> 10% (1000 bps)
	for _, r := range []Zen8SlashReason{
		SlashReasonNormExceedsCap,
		SlashReasonCosineOutlier,
		SlashReasonLowVerifierPassRate,
	} {
		dec := EvaluateSlash(r)
		if dec.NewState != Slashed || !dec.EpochCreditForfeited || !dec.Zen8BetaRevoked || dec.RevokedProduct != Zen8BetaProduct || !dec.StakeQuarantined {
			t.Fatalf("slash(%s) missing atomic revocation/forfeit: %+v", r, dec)
		}
		if dec.SlashBPS != Zen8SlashBpsTampering || dec.SlashFraction != 0.10 {
			t.Fatalf("slash(%s) = %d bps (%v), want 1000 bps (0.10)", r, dec.SlashBPS, dec.SlashFraction)
		}
		if amt := dec.SlashedAmount(2000); amt != 200 {
			t.Fatalf("SlashedAmount(2000) = %v, want 200", amt)
		}
	}
}
