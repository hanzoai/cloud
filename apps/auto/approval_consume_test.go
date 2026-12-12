package auto

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
)

func TestAutoApprovalConsumePeerPlane(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	svc := &cloud.Service[state]{State: state{store: store}}
	o := ops{s: svc}
	ctxAcme := cloud.For(context.Background(), "solar-acme")
	ctxBeta := cloud.For(context.Background(), "solar-beta")

	seed := func(org, id, op, target, actor, decidedBy, digest, status string, expiresAt int64) {
		t.Helper()
		a, err := store.RequestApproval(context.Background(), Approval{
			ID:            id,
			Org:           org,
			RunID:         "run-" + id,
			Step:          "gate",
			Operation:     op,
			Actor:         actor,
			Target:        target,
			ParamsDigest:  digest,
			Params:        "{}",
			PolicyVersion: approvalPolicyVersion,
			Approver:      "org:admin",
			Reason:        "solar gate",
			Created:       time.Now().Add(-time.Minute).UnixMilli(),
			ExpiresAt:     expiresAt,
		})
		if err != nil {
			t.Fatalf("RequestApproval(%s): %v", id, err)
		}
		if status != approvalPending {
			ok, err := store.DecideApproval(context.Background(), a, status, decidedBy, "", time.Now().UnixMilli(), approvalPolicyVersion, digest)
			if err != nil || !ok {
				t.Fatalf("DecideApproval(%s): ok=%v err=%v", id, ok, err)
			}
		}
	}

	soon := time.Now().Add(time.Hour).UnixMilli()

	t.Run("atomic consume, same-key replay, and new-key conflict", func(t *testing.T) {
		seed("solar-acme", "appr-plane-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract/objects/opportunities/opp-1",
			"rep@acme.test", "owner@acme.test", "sha256-ctr-1", approvalApproved, soon)

		in := &client.ApprovalConsumeIn{
			Approval:       "appr-plane-1",
			Operation:      "solar.lead_to_pto.contract",
			Target:         "flows/wf-1/stages/contract/objects/opportunities/opp-1",
			Digest:         "sha256-ctr-1",
			IdempotencyKey: "stage-ctr-1",
			ConsumerKey:    "stage-ctr-1",
		}
		r1, err := o.planeConsumeApproval(ctxAcme, in)
		if err != nil {
			t.Fatalf("first consume: %v", err)
		}
		if r1.Status != "consumed" || r1.ReceiptID == "" || r1.Signature == "" {
			t.Fatalf("unexpected receipt: %+v", r1)
		}
		// Exact same key replays same receipt.
		r2, err := o.planeConsumeApproval(ctxAcme, in)
		if err != nil || r2.ReceiptID != r1.ReceiptID {
			t.Fatalf("same-key replay = (%+v, %v), want %s", r2, err, r1.ReceiptID)
		}
		// New key -> 409 Conflict.
		in2 := *in
		in2.IdempotencyKey = "stage-ctr-2"
		in2.ConsumerKey = "stage-ctr-2"
		if _, err := o.planeConsumeApproval(ctxAcme, &in2); statusOf(err) != http.StatusConflict {
			t.Fatalf("new-key reuse status = %d (%v), want 409", statusOf(err), err)
		}
		// Empty key -> 409 Conflict (never wildcard).
		inEmpty := *in
		inEmpty.IdempotencyKey = ""
		inEmpty.ConsumerKey = ""
		if _, err := o.planeConsumeApproval(ctxAcme, &inEmpty); statusOf(err) != http.StatusConflict {
			t.Fatalf("empty-key reuse status = %d (%v), want 409", statusOf(err), err)
		}
	})

	t.Run("16x concurrent distinct keys yields exact 1 winner", func(t *testing.T) {
		seed("solar-acme", "appr-race-1", "solar.lead_to_pto.pto", "flows/wf-1/stages/pto/objects/opportunities/opp-1",
			"rep@acme.test", "owner@acme.test", "sha256-pto-race", approvalApproved, soon)

		var wins, conflicts atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, err := o.planeConsumeApproval(ctxAcme, &client.ApprovalConsumeIn{
					Approval:       "appr-race-1",
					Operation:      "solar.lead_to_pto.pto",
					Target:         "flows/wf-1/stages/pto/objects/opportunities/opp-1",
					Digest:         "sha256-pto-race",
					IdempotencyKey: "race-" + string(rune('a'+idx)),
					ConsumerKey:    "race-" + string(rune('a'+idx)),
				})
				if err == nil {
					wins.Add(1)
				} else if statusOf(err) == http.StatusConflict {
					conflicts.Add(1)
				} else {
					t.Errorf("unexpected race error: %v", err)
				}
			}(i)
		}
		wg.Wait()
		if wins.Load() != 1 || conflicts.Load() != 15 {
			t.Fatalf("wins=%d conflicts=%d, want 1/15", wins.Load(), conflicts.Load())
		}
	})

	t.Run("cross-tenant, expired, self-approved, and machine-approved refused", func(t *testing.T) {
		seed("solar-acme", "appr-sec-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract",
			"rep@acme.test", "owner@acme.test", "sha256-sec-1", approvalApproved, soon)
		if _, err := o.planeConsumeApproval(ctxBeta, &client.ApprovalConsumeIn{
			Approval: "appr-sec-1", Operation: "solar.lead_to_pto.contract", Target: "flows/wf-1/stages/contract", Digest: "sha256-sec-1",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("cross-tenant status = %d (%v), want 403", statusOf(err), err)
		}

		seed("solar-acme", "appr-exp-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract",
			"rep@acme.test", "owner@acme.test", "sha256-exp-1", approvalApproved, soon)
		if _, err := store.db.ExecContext(context.Background(), `UPDATE automations_approvals SET expires_at=$1 WHERE id=$2`, time.Now().Add(-time.Second).UnixMilli(), "appr-exp-1"); err != nil {
			t.Fatalf("backdate expires_at: %v", err)
		}
		if _, err := o.planeConsumeApproval(ctxAcme, &client.ApprovalConsumeIn{
			Approval: "appr-exp-1", Operation: "solar.lead_to_pto.contract", Target: "flows/wf-1/stages/contract", Digest: "sha256-exp-1",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("expired status = %d (%v), want 403", statusOf(err), err)
		}

		seed("solar-acme", "appr-self-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract",
			"owner@acme.test", "owner@acme.test", "sha256-self-1", approvalApproved, soon)
		if _, err := o.planeConsumeApproval(ctxAcme, &client.ApprovalConsumeIn{
			Approval: "appr-self-1", Operation: "solar.lead_to_pto.contract", Target: "flows/wf-1/stages/contract", Digest: "sha256-self-1",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("self-approved status = %d (%v), want 403", statusOf(err), err)
		}

		seed("solar-acme", "appr-bot-1", "solar.lead_to_pto.contract", "flows/wf-1/stages/contract",
			"rep@acme.test", "agent:solar-bot", "sha256-bot-1", approvalApproved, soon)
		if _, err := o.planeConsumeApproval(ctxAcme, &client.ApprovalConsumeIn{
			Approval: "appr-bot-1", Operation: "solar.lead_to_pto.contract", Target: "flows/wf-1/stages/contract", Digest: "sha256-bot-1",
		}); statusOf(err) != http.StatusForbidden {
			t.Fatalf("machine-approved status = %d (%v), want 403", statusOf(err), err)
		}
	})
}
