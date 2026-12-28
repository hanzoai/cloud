// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package entitlement

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Zen8BetaProduct is the canonical entitlement catalog slug for Zen 8 Beta.
// It is in Beta (so non-super-admins cannot self-enable it), explicitly exempt
// from commerce EarlyAccess and public beta self-application, and gated
// exclusively by the Two-Path Zen 8 Beta Access Gate (CheckZen8BetaAccess).
const Zen8BetaProduct = "zen8-beta"

// Protocol constants matching ZEN8_OPEN_NETWORK_SPEC.md and cohort_scheduler.py.
const (
	Zen8HeartbeatInterval      = 30 * time.Second
	Zen8HeartbeatJitterGrace   = 60 * time.Second  // intervals <= 60s accrue 0 downtime
	Zen8MaxHeartbeatGap        = 180 * time.Second // hard single-gap anti-flap limit (6 missed 30s beats)
	Zen8RebootGrace            = 600 * time.Second // 10 min transient disconnect grace for already-active nodes
	Zen8MaxFutureSkew          = 300 * time.Second // matches apps/device/device.go skew = 5m
	Zen8Stage1Duration         = 24 * time.Hour    // Stage 1: 24h continuous qualification
	Zen8CommittedEpochDuration = 24 * time.Hour    // Stage 2: 1 full 24h UTC D+1 committed epoch
	Zen8TotalUnlockDuration    = 48 * time.Hour    // 48h total before credit + Zen 8 Beta unlock
	Zen8MinAvailabilityRatio   = 0.99              // strictly > 99.0% availability required (< 864s downtime / 24h)
	Zen8MaxDowntimePer24h      = 864 * time.Second // 1% of 86,400s; availability > 0.99 requires downtime < 864s
	Zen8AgentTokenTTL          = 3600 * time.Second

	// Sub-linear Stake-for-SI curve parameters (anti-whale concave log1p curve).
	Zen8StakeScaleUnits    = 1000.0
	Zen8StakeLogAlpha      = 0.25
	Zen8MaxStakeMultiplier = 1.50 // capped at +150% (2.5x max)

	// Deterministic Byzantine slash basis points (10,000 bps = 100%).
	Zen8SlashBpsTampering = 1000 // 10%: norm cap / cosine outlier / low verifier pass rate
	Zen8SlashBpsFraud     = 2500 // 25%: forged signature / forged receipt / norm spoofing / NaN / replay fraud
)

// Zen8ContributorState is the server-authoritative state of a contributor node
// across the 48-hour Two-Stage (>99% availability + D+1 cohort lock) lifecycle.
type Zen8ContributorState string

const (
	OptedOut        Zen8ContributorState = "opted_out"
	Qualifying24h   Zen8ContributorState = "qualifying_24h"
	EligibleNextDay Zen8ContributorState = "eligible_next_day"
	CommittedEpoch  Zen8ContributorState = "committed_epoch"
	ActiveCredited  Zen8ContributorState = "active_credited"
	EpochForfeited  Zen8ContributorState = "epoch_forfeited"
	Suspended       Zen8ContributorState = "suspended"
	Slashed         Zen8ContributorState = "slashed"
)

// Zen8AccessPath identifies which branch of the Two-Path Zen 8 Beta Access Gate
// authorized (or denied) a caller.
type Zen8AccessPath string

const (
	Zen8PathResearcherGrant        Zen8AccessPath = "researcher_grant"
	Zen8PathVerified48hContributor Zen8AccessPath = "verified_48h_contributor"
	Zen8PathDenied                 Zen8AccessPath = "denied"
)

// Zen8SlashReason identifies a deterministic Byzantine violation category.
type Zen8SlashReason string

const (
	SlashReasonForgedSignature     Zen8SlashReason = "forged_signature"
	SlashReasonForgedReceipt       Zen8SlashReason = "forged_receipt"
	SlashReasonReplayFraud         Zen8SlashReason = "replay_fraud"
	SlashReasonNormSpoofing        Zen8SlashReason = "norm_spoofing"
	SlashReasonNaNInfPoisoning     Zen8SlashReason = "nan_inf_poisoning"
	SlashReasonDuplicateSubmission Zen8SlashReason = "duplicate_submission"
	SlashReasonNormExceedsCap      Zen8SlashReason = "norm_exceeds_cap"
	SlashReasonCosineOutlier       Zen8SlashReason = "cosine_outlier"
	SlashReasonLowVerifierPassRate Zen8SlashReason = "low_verifier_pass_rate"
	SlashReasonEpochMismatch       Zen8SlashReason = "epoch_mismatch"
	SlashReasonDimensionMismatch   Zen8SlashReason = "dimension_mismatch"
)

// Zen8Heartbeat is one verified device heartbeat sample used for availability accounting.
type Zen8Heartbeat struct {
	DeviceID  string    `json:"device_id"`
	Timestamp time.Time `json:"timestamp"`
	OptedIn   bool      `json:"opted_in"`
	Idle      bool      `json:"idle"`
	Signed    bool      `json:"signed"`
}

// Zen8WorkReceipt summarizes one cryptographically verified compute receipt
// submitted by a contributor device during a committed UTC epoch.
type Zen8WorkReceipt struct {
	ReceiptID string    `json:"receipt_id"`
	DeviceID  string    `json:"device_id"`
	EpochDate string    `json:"epoch_date"` // YYYY-MM-DD (UTC)
	IssuedAt  time.Time `json:"issued_at"`
	Verified  bool      `json:"verified"`
}

// Zen8WindowAvailability is the exact availability measurement over [Start, End].
type Zen8WindowAvailability struct {
	Start             time.Time     `json:"start"`
	End               time.Time     `json:"end"`
	Duration          time.Duration `json:"duration"`
	Downtime          time.Duration `json:"downtime"`
	AvailabilityRatio float64       `json:"availability_ratio"`
	MaxObservedGap    time.Duration `json:"max_observed_gap"`
	ValidBeats        int           `json:"valid_beats"`
	Passed            bool          `json:"passed"`
	Reason            string        `json:"reason"`
}

// Zen8ContributorDevice describes a registered contributor machine evaluated by
// the 48-hour / >99% availability / Next-Day (D+1) cohort state machine.
type Zen8ContributorDevice struct {
	DeviceID         string  `json:"device_id"`
	OwnerSubject     string  `json:"owner_subject"`
	OrgID            string  `json:"org_id"`
	OptedIn          bool    `json:"opted_in"`
	ConsentSigned    bool    `json:"consent_signed"`
	BaseComputeScore float64 `json:"base_compute_score"`
	StakeAmount      float64 `json:"stake_amount"`
	PreviouslyActive bool    `json:"previously_active"`
	Strikes          int     `json:"strikes"`
	Slashed          bool    `json:"slashed"`
}

// Zen8ContributorEvaluation is the server-authoritative evaluation of one device.
type Zen8ContributorEvaluation struct {
	DeviceID                 string               `json:"device_id"`
	State                    Zen8ContributorState `json:"state"`
	Stage                    int                  `json:"stage"` // 0=inactive, 1=24h qualify, 2=24h epoch, 3=48h+ active
	ContinuousUptime         time.Duration        `json:"continuous_uptime"`
	Stage1AvailabilityRatio  float64              `json:"stage1_availability_ratio"`
	EpochAvailabilityRatio   *float64             `json:"epoch_availability_ratio,omitempty"`
	MaxObservedGap           time.Duration        `json:"max_observed_gap"`
	ValidHeartbeatCount      int                  `json:"valid_heartbeat_count"`
	RejectedHeartbeatCount   int                  `json:"rejected_heartbeat_count"`
	QualifiedAt              *time.Time           `json:"qualified_at,omitempty"`
	EarliestCohortDate       string               `json:"earliest_cohort_date,omitempty"` // strict UTC D+1 (YYYY-MM-DD)
	CompletedCommittedEpochs []string             `json:"completed_committed_epochs,omitempty"`
	VerifiedEpochReceipts    int                  `json:"verified_epoch_receipts"`
	InRebootGrace            bool                 `json:"in_reboot_grace,omitempty"`
	RebootGraceUsed          time.Duration        `json:"reboot_grace_used,omitempty"`
	CreditEarned             float64              `json:"credit_earned"`
	SIWeight                 float64              `json:"si_weight"`
	Zen8BetaUnlocked         bool                 `json:"zen8_beta_unlocked"`
	EpochForfeited           bool                 `json:"epoch_forfeited"`
	Reason                   string               `json:"reason"`
}

// Zen8ResearcherGrant is an explicit IAM/org grant for Path A access.
type Zen8ResearcherGrant struct {
	GrantID   string     `json:"grant_id"`
	Subject   string     `json:"subject,omitempty"`
	OrgID     string     `json:"org_id,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Revoked   bool       `json:"revoked,omitempty"`
}

// Zen8AgentTokenScope describes the scoped delegation token minted for
// connected agents once Path A or Path B succeeds.
type Zen8AgentTokenScope struct {
	Scopes                []string       `json:"scopes"`
	EntitlementPath       Zen8AccessPath `json:"entitlement_path"`
	GrantID               string         `json:"grant_id,omitempty"`
	OrgID                 string         `json:"org_id"`
	Subject               string         `json:"subject"`
	BoundDeviceIDs        []string       `json:"bound_device_ids,omitempty"`
	SIPriorityWeight      float64        `json:"si_priority_weight,omitempty"`
	TTLSeconds            int            `json:"ttl_seconds"`
	RevocationEpoch       int            `json:"revocation_epoch"`
	CanShareSignedHmem    bool           `json:"can_share_signed_hmem"`
	CanAccessBlindHoldout bool           `json:"can_access_blind_holdout"`
}

// Zen8BetaAccessRequest is the input to the fail-closed Two-Path gate.
type Zen8BetaAccessRequest struct {
	Subject          string                               `json:"subject"`
	OrgID            string                               `json:"org_id"`
	Now              time.Time                            `json:"now"`
	RevocationEpoch  int                                  `json:"revocation_epoch"`
	ResearcherGrants []Zen8ResearcherGrant                `json:"researcher_grants,omitempty"`
	Devices          []Zen8ContributorDevice              `json:"devices,omitempty"`
	Evaluations      map[string]Zen8ContributorEvaluation `json:"evaluations,omitempty"`
}

// Zen8BetaAccessDecision is the deterministic output of CheckZen8BetaAccess.
type Zen8BetaAccessDecision struct {
	Allowed             bool                 `json:"allowed"`
	Path                Zen8AccessPath       `json:"path"`
	Reason              string               `json:"reason"`
	OrgID               string               `json:"org_id"`
	Subject             string               `json:"subject"`
	QualifyingDeviceIDs []string             `json:"qualifying_device_ids,omitempty"`
	AgentTokenScope     *Zen8AgentTokenScope `json:"agent_token_scope,omitempty"`
}

// Zen8SlashDecision is the atomic consequence of a Byzantine violation.
type Zen8SlashDecision struct {
	Reason               Zen8SlashReason      `json:"reason"`
	NewState             Zen8ContributorState `json:"new_state"`
	EpochCreditForfeited bool                 `json:"epoch_credit_forfeited"`
	Zen8BetaRevoked      bool                 `json:"zen8_beta_revoked"`
	RevokedProduct       string               `json:"revoked_product"`
	StakeQuarantined     bool                 `json:"stake_quarantined"`
	SlashBPS             int                  `json:"slash_bps"`
	SlashFraction        float64              `json:"slash_fraction"`
}

// SlashedAmount computes the exact stake slashed for this violation.
func (d Zen8SlashDecision) SlashedAmount(stakeAmount float64) float64 {
	if !isFinite(stakeAmount) || stakeAmount <= 0 {
		return 0
	}
	return round6(stakeAmount * d.SlashFraction)
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

// StakeMultiplier returns the strictly concave, capped sub-linear Stake-for-SI
// boost (0.0 .. +1.50). Whales get diminishing marginal return and cannot
// monopolize allocation.
func StakeMultiplier(stakeAmount float64) float64 {
	if !isFinite(stakeAmount) || stakeAmount <= 0 {
		return 0
	}
	raw := Zen8StakeLogAlpha * math.Log1p(stakeAmount/Zen8StakeScaleUnits)
	if raw > Zen8MaxStakeMultiplier {
		raw = Zen8MaxStakeMultiplier
	}
	return round6(raw)
}

// ComputeSIWeight computes the contributor's SI weight / epoch credit from real
// verified compute, availability (> 0.99), and optional stake.
//
// Anti-whale & anti-flap invariants:
//   - baseCompute <= 0 -> 0 (whales with zero real compute get 0 SI)
//   - availability <= 0.99 -> 0 (availability <= 99% forfeits epoch credit)
//   - stake boost is concave log1p capped at +150% (2.5x max)
func ComputeSIWeight(baseCompute float64, availability float64, stakeAmount float64) float64 {
	if !isFinite(baseCompute) || baseCompute <= 0 {
		return 0
	}
	if !isFinite(availability) || availability <= Zen8MinAvailabilityRatio {
		return 0
	}
	availDelta := availability - Zen8MinAvailabilityRatio
	if availDelta > 0.01 {
		availDelta = 0.01
	}
	availBonus := round6(1.0 + 10.0*availDelta) // 1.00 .. 1.10
	stakeMult := StakeMultiplier(stakeAmount)   // 0.00 .. 1.50
	return round6(baseCompute * availBonus * (1.0 + stakeMult))
}

// EvaluateSlash computes the deterministic penalty for a Byzantine violation:
// forfeits epoch credit, revokes "zen8-beta", transitions to Slashed, and emits
// a deterministic slash fraction in [10%, 25%].
func EvaluateSlash(reason Zen8SlashReason) Zen8SlashDecision {
	norm := Zen8SlashReason(strings.TrimSpace(strings.ToLower(string(reason))))
	bps := Zen8SlashBpsTampering // default 10%
	switch norm {
	case SlashReasonForgedSignature,
		SlashReasonForgedReceipt,
		SlashReasonReplayFraud,
		SlashReasonNormSpoofing,
		SlashReasonNaNInfPoisoning,
		SlashReasonDuplicateSubmission:
		bps = Zen8SlashBpsFraud // 25%
	}
	return Zen8SlashDecision{
		Reason:               norm,
		NewState:             Slashed,
		EpochCreditForfeited: true,
		Zen8BetaRevoked:      true,
		RevokedProduct:       Zen8BetaProduct,
		StakeQuarantined:     true,
		SlashBPS:             bps,
		SlashFraction:        float64(bps) / 10000.0,
	}
}

// MeasureZen8WindowAvailability measures exact opted-in availability across
// [start, end], matching cohort_scheduler.py::measure_window_availability.
//
// Passes iff availabilityRatio > 0.99 (strictly < 864s downtime per 24h) AND
// maxObservedGap <= 180s.
func MeasureZen8WindowAvailability(beats []Zen8Heartbeat, start, end time.Time) Zen8WindowAvailability {
	start = start.UTC()
	end = end.UTC()
	dur := end.Sub(start)
	if dur < time.Second {
		dur = time.Second
	}

	inWin := make([]Zen8Heartbeat, 0, len(beats))
	lo := start.Add(-Zen8HeartbeatJitterGrace)
	hi := end.Add(Zen8HeartbeatJitterGrace)
	for _, b := range beats {
		ts := b.Timestamp.UTC()
		if !ts.Before(lo) && !ts.After(hi) {
			b.Timestamp = ts
			inWin = append(inWin, b)
		}
	}
	slices.SortFunc(inWin, func(a, b Zen8Heartbeat) int {
		return a.Timestamp.Compare(b.Timestamp)
	})

	if len(inWin) == 0 {
		return Zen8WindowAvailability{
			Start:             start,
			End:               end,
			Duration:          dur,
			Downtime:          dur,
			AvailabilityRatio: 0,
			MaxObservedGap:    dur,
			ValidBeats:        0,
			Passed:            false,
			Reason:            "no_heartbeats_in_window",
		}
	}

	var downtime time.Duration
	var maxGap time.Duration

	// Leading margin before first beat in window.
	if leadGap := inWin[0].Timestamp.Sub(start); leadGap > Zen8HeartbeatJitterGrace {
		downtime += leadGap
		if leadGap > maxGap {
			maxGap = leadGap
		}
	}

	// Interior beat-to-beat intervals clamped to [start, end].
	for i := 0; i < len(inWin)-1; i++ {
		prev := inWin[i]
		curr := inWin[i+1]
		t0 := prev.Timestamp
		if t0.Before(start) {
			t0 = start
		}
		t1 := curr.Timestamp
		if t1.After(end) {
			t1 = end
		}
		if !t1.After(t0) {
			continue
		}
		gap := curr.Timestamp.Sub(prev.Timestamp)
		clamped := t1.Sub(t0)
		if !prev.OptedIn {
			downtime += clamped
		} else if gap > Zen8HeartbeatJitterGrace {
			missed := gap - Zen8HeartbeatInterval
			if missed > clamped {
				missed = clamped
			}
			if missed > 0 {
				downtime += missed
			}
		}
		if gap > maxGap {
			maxGap = gap
		}
	}

	// Trailing margin after last beat in window.
	if trailGap := end.Sub(inWin[len(inWin)-1].Timestamp); trailGap > 0 {
		if !inWin[len(inWin)-1].OptedIn {
			downtime += trailGap
			if trailGap > maxGap {
				maxGap = trailGap
			}
		} else if trailGap > Zen8HeartbeatJitterGrace {
			downtime += trailGap
			if trailGap > maxGap {
				maxGap = trailGap
			}
		}
	}

	if downtime < 0 {
		downtime = 0
	}
	if downtime > dur {
		downtime = dur
	}

	avail := float64(dur-downtime) / float64(dur)
	availRounded := round6(avail)

	if maxGap > Zen8MaxHeartbeatGap {
		return Zen8WindowAvailability{
			Start:             start,
			End:               end,
			Duration:          dur,
			Downtime:          downtime,
			AvailabilityRatio: availRounded,
			MaxObservedGap:    maxGap,
			ValidBeats:        len(inWin),
			Passed:            false,
			Reason:            fmt.Sprintf("max_gap_exceeded:%s>%s", maxGap, Zen8MaxHeartbeatGap),
		}
	}
	if avail <= Zen8MinAvailabilityRatio {
		return Zen8WindowAvailability{
			Start:             start,
			End:               end,
			Duration:          dur,
			Downtime:          downtime,
			AvailabilityRatio: availRounded,
			MaxObservedGap:    maxGap,
			ValidBeats:        len(inWin),
			Passed:            false,
			Reason:            fmt.Sprintf("availability_below_99pct:%.4f<=%.4f", avail, Zen8MinAvailabilityRatio),
		}
	}
	return Zen8WindowAvailability{
		Start:             start,
		End:               end,
		Duration:          dur,
		Downtime:          downtime,
		AvailabilityRatio: availRounded,
		MaxObservedGap:    maxGap,
		ValidBeats:        len(inWin),
		Passed:            true,
		Reason:            "ok",
	}
}

func utcDayBounds(day time.Time) (time.Time, time.Time) {
	u := day.UTC()
	start := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	return start, start.Add(Zen8CommittedEpochDuration)
}

func findEarliestStage1Qualification(validBeats []Zen8Heartbeat) (time.Time, Zen8WindowAvailability, bool) {
	opted := make([]Zen8Heartbeat, 0, len(validBeats))
	for _, b := range validBeats {
		if b.OptedIn {
			opted = append(opted, b)
		}
	}
	if len(opted) < 2 {
		return time.Time{}, Zen8WindowAvailability{}, false
	}
	first := opted[0].Timestamp
	last := opted[len(opted)-1].Timestamp
	if last.Sub(first) < Zen8Stage1Duration {
		return time.Time{}, Zen8WindowAvailability{}, false
	}

	for idx, b := range opted {
		tEnd := b.Timestamp
		if tEnd.Sub(first) < Zen8Stage1Duration {
			continue
		}
		if idx > 0 && opted[idx-1].Timestamp.Sub(first) >= Zen8Stage1Duration {
			if idx%10 != 0 && idx != len(opted)-1 {
				continue
			}
		}
		w := MeasureZen8WindowAvailability(validBeats, tEnd.Add(-Zen8Stage1Duration), tEnd)
		if w.Passed {
			return tEnd, w, true
		}
	}
	return time.Time{}, Zen8WindowAvailability{}, false
}

func countVerifiedReceiptsForEpoch(receipts []Zen8WorkReceipt, deviceID string, epochDay time.Time) int {
	epochISO := epochDay.UTC().Format("2006-01-02")
	start, end := utcDayBounds(epochDay)
	endGrace := end.Add(5 * time.Minute)
	seen := make(map[string]struct{})
	count := 0
	for _, r := range receipts {
		if !r.Verified || r.DeviceID != deviceID {
			continue
		}
		if r.ReceiptID != "" {
			if _, dup := seen[r.ReceiptID]; dup {
				continue
			}
		}
		inEpoch := r.EpochDate == epochISO ||
			(!r.IssuedAt.IsZero() && !r.IssuedAt.UTC().Before(start) && !r.IssuedAt.UTC().After(endGrace))
		if !inEpoch {
			continue
		}
		if r.ReceiptID != "" {
			seen[r.ReceiptID] = struct{}{}
		}
		count++
	}
	return count
}

// EvaluateZen8Contributor evaluates a device's state across the strict 48-hour
// Two-Stage (>99% availability + UTC D+1 cohort lock) unlock lifecycle.
//
//   - Stage 1 (0h -> 24h): >99% availability + maxGap <= 180s -> EligibleNextDay
//     for UTC D+1 ONLY (no mid-epoch pop-on, 0 credit, Zen 8 Beta still LOCKED).
//   - Stage 2 (24h -> 48h, UTC D+1): full 24h committed epoch at >99% availability
//   - >=1 verified signed work receipt -> ActiveCredited (earns SI credit and
//     unlocks "zen8-beta"). Dropping <=99% or missing receipts -> EpochForfeited.
func EvaluateZen8Contributor(
	dev Zen8ContributorDevice,
	heartbeats []Zen8Heartbeat,
	receipts []Zen8WorkReceipt,
	now time.Time,
) Zen8ContributorEvaluation {
	now = now.UTC()
	empty := func(st Zen8ContributorState, reason string, rejected int) Zen8ContributorEvaluation {
		return Zen8ContributorEvaluation{
			DeviceID:               dev.DeviceID,
			State:                  st,
			RejectedHeartbeatCount: rejected,
			Reason:                 reason,
		}
	}

	if dev.Slashed {
		return empty(Slashed, "slashed_byzantine_violation", 0)
	}
	if dev.Strikes > 0 {
		return empty(Suspended, fmt.Sprintf("suspended_strikes=%d", dev.Strikes), 0)
	}
	if !dev.OptedIn || !dev.ConsentSigned {
		return empty(OptedOut, "opted_out_or_unsigned_consent", 0)
	}

	validBeats := make([]Zen8Heartbeat, 0, len(heartbeats))
	rejected := 0
	for _, hb := range heartbeats {
		ts := hb.Timestamp.UTC()
		if hb.DeviceID != dev.DeviceID || !hb.Signed || ts.After(now.Add(Zen8MaxFutureSkew)) {
			rejected++
			continue
		}
		hb.Timestamp = ts
		validBeats = append(validBeats, hb)
	}
	slices.SortFunc(validBeats, func(a, b Zen8Heartbeat) int {
		return a.Timestamp.Compare(b.Timestamp)
	})

	if len(validBeats) == 0 {
		return empty(Qualifying24h, "awaiting_first_verified_heartbeat", rejected)
	}
	latest := validBeats[len(validBeats)-1]
	if !latest.OptedIn {
		return empty(OptedOut, "latest_heartbeat_opted_out", rejected)
	}

	// Recency & reboot grace check for already-active nodes.
	sinceLast := now.Sub(latest.Timestamp)
	if sinceLast < 0 {
		sinceLast = 0
	}
	if sinceLast > Zen8MaxHeartbeatGap {
		if dev.PreviouslyActive && sinceLast <= Zen8RebootGrace {
			avail := 1.0
			return Zen8ContributorEvaluation{
				DeviceID:                dev.DeviceID,
				State:                   ActiveCredited,
				Stage:                   3,
				ContinuousUptime:        Zen8TotalUnlockDuration,
				Stage1AvailabilityRatio: 1.0,
				EpochAvailabilityRatio:  &avail,
				MaxObservedGap:          sinceLast,
				ValidHeartbeatCount:     len(validBeats),
				RejectedHeartbeatCount:  rejected,
				InRebootGrace:           true,
				RebootGraceUsed:         sinceLast,
				Zen8BetaUnlocked:        true, // brief continuity during <=600s reboot grace
				Reason:                  fmt.Sprintf("reboot_grace_active_gap=%s", sinceLast),
			}
		}
		if dev.PreviouslyActive {
			return Zen8ContributorEvaluation{
				DeviceID:               dev.DeviceID,
				State:                  Suspended,
				MaxObservedGap:         sinceLast,
				ValidHeartbeatCount:    len(validBeats),
				RejectedHeartbeatCount: rejected,
				EpochForfeited:         true,
				Reason:                 fmt.Sprintf("reboot_grace_exceeded_gap=%s>%s", sinceLast, Zen8RebootGrace),
			}
		}
		return Zen8ContributorEvaluation{
			DeviceID:               dev.DeviceID,
			State:                  Qualifying24h,
			Stage:                  1,
			MaxObservedGap:         sinceLast,
			ValidHeartbeatCount:    len(validBeats),
			RejectedHeartbeatCount: rejected,
			Reason:                 fmt.Sprintf("heartbeat_stale_gap=%s>%s", sinceLast, Zen8MaxHeartbeatGap),
		}
	}

	// Trailing span for reporting.
	var firstOpted time.Time
	for _, b := range validBeats {
		if b.OptedIn {
			firstOpted = b.Timestamp
			break
		}
	}
	trailingSpan := latest.Timestamp.Sub(firstOpted)
	if trailingSpan < 0 {
		trailingSpan = 0
	}
	var trailingWin Zen8WindowAvailability
	if trailingSpan >= Zen8Stage1Duration {
		trailingWin = MeasureZen8WindowAvailability(validBeats, latest.Timestamp.Add(-Zen8Stage1Duration), latest.Timestamp)
	} else {
		endWin := latest.Timestamp
		if !endWin.After(firstOpted) {
			endWin = firstOpted.Add(time.Second)
		}
		trailingWin = MeasureZen8WindowAvailability(validBeats, firstOpted, endWin)
	}

	qualifiedAt, stage1Win, ok := findEarliestStage1Qualification(validBeats)
	if !ok {
		reason := fmt.Sprintf("stage1_qualifying_%ds_of_%ds", int(trailingSpan.Seconds()), int(Zen8Stage1Duration.Seconds()))
		if trailingSpan >= Zen8Stage1Duration {
			reason = "stage1_failed:" + trailingWin.Reason
		}
		return Zen8ContributorEvaluation{
			DeviceID:                dev.DeviceID,
			State:                   Qualifying24h,
			Stage:                   1,
			ContinuousUptime:        trailingSpan,
			Stage1AvailabilityRatio: trailingWin.AvailabilityRatio,
			MaxObservedGap:          trailingWin.MaxObservedGap,
			ValidHeartbeatCount:     len(validBeats),
			RejectedHeartbeatCount:  rejected,
			Reason:                  reason,
		}
	}

	// Stage 1 PASSED on UTC Day D -> strictly scheduled for UTC Day D+1 (no mid-epoch pop-on).
	qDay := time.Date(qualifiedAt.Year(), qualifiedAt.Month(), qualifiedAt.Day(), 0, 0, 0, 0, time.UTC)
	earliestCohort := qDay.AddDate(0, 0, 1)
	earliestCohortISO := earliestCohort.Format("2006-01-02")

	var completedEpochs []string
	var latestEpochAvail *float64
	latestEpochReceipts := 0
	latestEpochForfeited := false
	latestForfeitReason := ""
	anyEpochClosed := false

	for scanDay := earliestCohort; ; scanDay = scanDay.AddDate(0, 0, 1) {
		epStart, epEnd := utcDayBounds(scanDay)
		if now.Before(epEnd) {
			break
		}
		anyEpochClosed = true
		epWin := MeasureZen8WindowAvailability(validBeats, epStart, epEnd)
		epReceipts := countVerifiedReceiptsForEpoch(receipts, dev.DeviceID, scanDay)
		av := epWin.AvailabilityRatio
		latestEpochAvail = &av
		latestEpochReceipts = epReceipts
		if epWin.Passed && epReceipts >= 1 {
			completedEpochs = append(completedEpochs, scanDay.Format("2006-01-02"))
			latestEpochForfeited = false
			latestForfeitReason = ""
		} else {
			latestEpochForfeited = true
			if !epWin.Passed {
				latestForfeitReason = epWin.Reason
			} else {
				latestForfeitReason = "missing_signed_epoch_work_receipt"
			}
		}
	}

	// Stage 2 complete: >=1 committed 24h epoch closed at >99% + signed receipts -> ActiveCredited!
	if len(completedEpochs) > 0 && !latestEpochForfeited {
		avail := 1.0
		if latestEpochAvail != nil {
			avail = *latestEpochAvail
		}
		base := dev.BaseComputeScore
		if base <= 0 {
			base = 1.0
		}
		siWeight := ComputeSIWeight(base, avail, dev.StakeAmount)
		return Zen8ContributorEvaluation{
			DeviceID:                 dev.DeviceID,
			State:                    ActiveCredited,
			Stage:                    3,
			ContinuousUptime:         trailingSpan,
			Stage1AvailabilityRatio:  stage1Win.AvailabilityRatio,
			EpochAvailabilityRatio:   latestEpochAvail,
			MaxObservedGap:           trailingWin.MaxObservedGap,
			ValidHeartbeatCount:      len(validBeats),
			RejectedHeartbeatCount:   rejected,
			QualifiedAt:              &qualifiedAt,
			EarliestCohortDate:       earliestCohortISO,
			CompletedCommittedEpochs: completedEpochs,
			VerifiedEpochReceipts:    latestEpochReceipts,
			CreditEarned:             siWeight,
			SIWeight:                 siWeight,
			Zen8BetaUnlocked:         siWeight > 0,
			Reason:                   fmt.Sprintf("active_credited_epochs=%d_gt99pct", len(completedEpochs)),
		}
	}

	// Closed committed epoch failed >99% availability or lacked signed receipts -> EpochForfeited.
	if anyEpochClosed && latestEpochForfeited {
		return Zen8ContributorEvaluation{
			DeviceID:                 dev.DeviceID,
			State:                    EpochForfeited,
			Stage:                    2,
			ContinuousUptime:         trailingSpan,
			Stage1AvailabilityRatio:  stage1Win.AvailabilityRatio,
			EpochAvailabilityRatio:   latestEpochAvail,
			MaxObservedGap:           trailingWin.MaxObservedGap,
			ValidHeartbeatCount:      len(validBeats),
			RejectedHeartbeatCount:   rejected,
			QualifiedAt:              &qualifiedAt,
			EarliestCohortDate:       earliestCohortISO,
			CompletedCommittedEpochs: completedEpochs,
			VerifiedEpochReceipts:    latestEpochReceipts,
			EpochForfeited:           true,
			Reason:                   "epoch_credit_forfeited:" + latestForfeitReason,
		}
	}

	// Currently inside UTC D+1 committed epoch (24h..48h) -> 0 credit & Beta still LOCKED.
	epStart, _ := utcDayBounds(earliestCohort)
	if !now.Before(epStart) {
		endWin := now
		if !endWin.After(epStart) {
			endWin = epStart.Add(time.Second)
		}
		inEpWin := MeasureZen8WindowAvailability(validBeats, epStart, endWin)
		av := inEpWin.AvailabilityRatio
		return Zen8ContributorEvaluation{
			DeviceID:                dev.DeviceID,
			State:                   CommittedEpoch,
			Stage:                   2,
			ContinuousUptime:        trailingSpan,
			Stage1AvailabilityRatio: stage1Win.AvailabilityRatio,
			EpochAvailabilityRatio:  &av,
			MaxObservedGap:          inEpWin.MaxObservedGap,
			ValidHeartbeatCount:     len(validBeats),
			RejectedHeartbeatCount:  rejected,
			QualifiedAt:             &qualifiedAt,
			EarliestCohortDate:      earliestCohortISO,
			Reason:                  fmt.Sprintf("stage2_committed_epoch_%s_in_progress", earliestCohortISO),
		}
	}

	// Stage 1 complete on Day D (hour 24) -> EligibleNextDay (D+1 locked, 0 credit, Beta LOCKED).
	return Zen8ContributorEvaluation{
		DeviceID:                dev.DeviceID,
		State:                   EligibleNextDay,
		Stage:                   1,
		ContinuousUptime:        trailingSpan,
		Stage1AvailabilityRatio: stage1Win.AvailabilityRatio,
		MaxObservedGap:          stage1Win.MaxObservedGap,
		ValidHeartbeatCount:     len(validBeats),
		RejectedHeartbeatCount:  rejected,
		QualifiedAt:             &qualifiedAt,
		EarliestCohortDate:      earliestCohortISO,
		Reason:                  fmt.Sprintf("stage1_qualified_locked_for_%s_awaiting_24h_committed_epoch", earliestCohortISO),
	}
}

// CheckZen8BetaAccess is the fail-closed Two-Path Zen 8 Beta Access Gate.
//
// Access is granted ONLY when at least one of two paths holds:
//   - Path A: researcher_grant (active, non-expired, non-revoked IAM/org grant)
//   - Path B: verified_48h_contributor (caller/org owns >=1 ActiveCredited
//     device that completed Stage 1 24h >99% + Stage 2 full 24h committed epoch
//     >99% with verified signed work receipts)
//
// Every other caller (unauthenticated, paid commerce EarlyAccess without a
// researcher grant, Stage 1 hour-24 Qualifying24h/EligibleNextDay, in-progress
// CommittedEpoch, EpochForfeited, OptedOut, Suspended, Slashed) is DENIED.
func CheckZen8BetaAccess(_ context.Context, req Zen8BetaAccessRequest) Zen8BetaAccessDecision {
	subject := strings.TrimSpace(req.Subject)
	orgID := strings.TrimSpace(req.OrgID)
	if subject == "" || orgID == "" {
		return Zen8BetaAccessDecision{
			Allowed: false,
			Path:    Zen8PathDenied,
			Reason:  "unauthenticated_missing_subject_or_org",
			OrgID:   orgID,
			Subject: subject,
		}
	}

	now := req.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	revEpoch := req.RevocationEpoch
	if revEpoch <= 0 {
		revEpoch = 1
	}

	// Path A: explicit IAM/org researcher grant.
	for _, g := range req.ResearcherGrants {
		if g.Revoked {
			continue
		}
		if g.ExpiresAt != nil && !now.Before(g.ExpiresAt.UTC()) {
			continue
		}
		subjMatch := g.Subject != "" && g.Subject == subject
		orgMatch := g.OrgID != "" && g.OrgID == orgID
		if subjMatch || orgMatch {
			grantID := g.GrantID
			if grantID == "" {
				grantID = "researcher-grant"
			}
			return Zen8BetaAccessDecision{
				Allowed: true,
				Path:    Zen8PathResearcherGrant,
				Reason:  "granted_by_researcher_grant:" + grantID,
				OrgID:   orgID,
				Subject: subject,
				AgentTokenScope: &Zen8AgentTokenScope{
					Scopes:                []string{"zen8:beta:infer", "zen8:beta:hmem:read", "zen8:beta:hmem:publish_signed", "zen8:research"},
					EntitlementPath:       Zen8PathResearcherGrant,
					GrantID:               grantID,
					OrgID:                 orgID,
					Subject:               subject,
					TTLSeconds:            int(Zen8AgentTokenTTL.Seconds()),
					RevocationEpoch:       revEpoch,
					CanShareSignedHmem:    true,
					CanAccessBlindHoldout: false,
				},
			}
		}
	}

	// Path B: verified 48h contributor (Stage 1 24h >99% + Stage 2 full 24h committed epoch >99%).
	var qualifyingIDs []string
	var totalSIWeight float64
	for _, dev := range req.Devices {
		if dev.OrgID != orgID || dev.OwnerSubject != subject {
			continue
		}
		if dev.Slashed || dev.Strikes > 0 || !dev.OptedIn || !dev.ConsentSigned {
			continue
		}
		ev, ok := req.Evaluations[dev.DeviceID]
		if !ok {
			continue
		}
		if ev.Zen8BetaUnlocked && ev.State == ActiveCredited {
			qualifyingIDs = append(qualifyingIDs, dev.DeviceID)
			totalSIWeight += ev.SIWeight
		}
	}
	slices.Sort(qualifyingIDs)

	if len(qualifyingIDs) > 0 {
		return Zen8BetaAccessDecision{
			Allowed:             true,
			Path:                Zen8PathVerified48hContributor,
			Reason:              fmt.Sprintf("verified_48h_contributor_devices=%d", len(qualifyingIDs)),
			OrgID:               orgID,
			Subject:             subject,
			QualifyingDeviceIDs: qualifyingIDs,
			AgentTokenScope: &Zen8AgentTokenScope{
				Scopes:                []string{"zen8:beta:infer", "zen8:beta:hmem:read", "zen8:beta:hmem:publish_signed"},
				EntitlementPath:       Zen8PathVerified48hContributor,
				OrgID:                 orgID,
				Subject:               subject,
				BoundDeviceIDs:        qualifyingIDs,
				SIPriorityWeight:      round6(totalSIWeight),
				TTLSeconds:            int(Zen8AgentTokenTTL.Seconds()),
				RevocationEpoch:       revEpoch,
				CanShareSignedHmem:    true,
				CanAccessBlindHoldout: false,
			},
		}
	}

	return Zen8BetaAccessDecision{
		Allowed: false,
		Path:    Zen8PathDenied,
		Reason:  "zen8_beta_requires_researcher_grant_or_48h_verified_contributor",
		OrgID:   orgID,
		Subject: subject,
	}
}
