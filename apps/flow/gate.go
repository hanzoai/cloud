package flow

// gate.go — the gated run: POST /v1/flow/runs with a stage, an approval or an
// Idempotency-Key.
//
// WHAT IS GUARANTEED, all server-side:
//
//   - One run per (org, workflow, stage). The stage row is claimed by one atomic
//     insert; a second event for the same stage under a different key is 409.
//   - A retry under the SAME key answers the stored result with no second run and
//     no second charge. The same key for a different request is 409.
//   - An approval is spent by auto (auto_approval_consume): approved, unexpired,
//     bound to this operation, this stage's target and the digest the approver saw,
//     and spent once. A refusal releases the claim and runs nothing.
//   - The org is the validated principal's. No field or header names one.
//
// AT MOST ONCE for the approval, AT LEAST ONCE for the run: the approval is spent
// before the run starts, and a run that dies after that leaves the row spent, so a
// retry under the same key runs again without asking auto for the approval a
// second time. A run that fails before an approval was spent releases the stage.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/orm/tenant"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	autopeer "hanzo.ai/cloud/client/auto"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
)

// approvalOperation is the operation a run's approval authorizes.
const approvalOperation = "flow.run"

// stageTarget is the one thing a run's approval is for: this workflow at this
// stage, on this object.
func stageTarget(workflow, stage string, o flowObject) string {
	return "flows/" + workflow + "/stages/" + stage + "/objects/" + o.Type + "/" + o.ID
}

func fingerprint(in *flowRun) string {
	b, _ := json.Marshal(struct {
		Workflow, Input, Session, Approval, Digest string
		Tweaks                                     json.RawMessage
		Object                                     *flowObject
	}{in.Workflow, in.Input, in.Session, in.Approval, in.PayloadHash, in.Tweaks, in.Object})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (o ops) gated(ctx context.Context, in *flowRun) (*flowResult, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(in.Key)
	if len(key) > 128 {
		return nil, zip.ErrBadRequest("Idempotency-Key is at most 128 characters")
	}
	stage := strings.TrimSpace(in.Stage)
	if stage == "" {
		if in.Approval != "" || key == "" {
			return nil, zip.ErrBadRequest("an approval is spent on a stage: name it")
		}
		// An event with no stage is its own key.
		stage = "key:" + key
	}
	if in.Approval != "" && (in.PayloadHash == "" || in.Object == nil || in.Object.Type == "" || in.Object.ID == "") {
		return nil, zip.ErrBadRequest("an approval needs payload_hash and the object it is for")
	}
	db := o.s.State.db
	if db == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "flow: this deployment keeps no run ledger")
	}
	id, _, err := o.owned(ctx, in.Workflow)
	if err != nil {
		return nil, err
	}
	ctx = scoped(ctx, org)
	fp := fingerprint(in)

	if key != "" {
		bound, ok, err := db.Select[stageRow]("stages").Where(tenant.Eq("key", key)).First(ctx)
		if err != nil {
			return nil, ledgerDown(err)
		}
		if ok && (bound.Workflow != id || bound.Stage != stage) {
			return nil, zip.ErrConflict("flow: this Idempotency-Key already names another event")
		}
	}

	row := stageRow{Workflow: id, Stage: stage, Key: key, Fingerprint: fp, Approval: in.Approval, State: stageClaimed, Created: time.Now().UnixNano()}
	won, err := db.CreateIfAbsent(ctx, "stages", row, "workflow", "stage")
	if err != nil {
		return nil, ledgerDown(err)
	}
	if !won {
		cur, ok, err := db.Select[stageRow]("stages").Where(tenant.And(tenant.Eq("workflow", id), tenant.Eq("stage", stage))).First(ctx)
		if err != nil {
			return nil, ledgerDown(err)
		}
		if !ok || key == "" || cur.Key != key {
			return nil, zip.ErrConflict("flow: this stage already ran for this workflow")
		}
		if cur.Fingerprint != fp {
			return nil, zip.ErrConflict("flow: this Idempotency-Key already names a different request")
		}
		if cur.State == stageDone {
			return &flowResult{raw: json.RawMessage(cur.Result)}, nil
		}
		row = cur
	}

	if in.Approval != "" && row.State == stageClaimed {
		_, err := autopeer.AutoApprovalConsume(cloud.For(ctx, org), &client.ApprovalConsumeIn{
			Approval: in.Approval, Operation: approvalOperation, Target: stageTarget(id, stage, *in.Object), Digest: in.PayloadHash,
		})
		if err != nil {
			o.release(ctx, id, stage)
			return nil, err
		}
		if err := o.mark(ctx, id, stage, tenant.Row{"state": stageSpent}); err != nil {
			return nil, err
		}
		row.State = stageSpent
	}

	res, err := o.execute(ctx, in)
	if err != nil {
		if row.State == stageClaimed {
			o.release(ctx, id, stage)
		}
		return nil, err
	}
	if err := o.mark(ctx, id, stage, tenant.Row{"state": stageDone, "result": string(res.raw)}); err != nil {
		return nil, err
	}
	return res, nil
}

func (o ops) mark(ctx context.Context, workflow, stage string, set tenant.Row) error {
	_, err := o.s.State.db.Update(ctx, "stages", set, tenant.And(tenant.Eq("workflow", workflow), tenant.Eq("stage", stage)))
	if err != nil {
		return ledgerDown(err)
	}
	return nil
}

// release gives the stage back: nothing was spent on it.
func (o ops) release(ctx context.Context, workflow, stage string) {
	_, _ = o.s.State.db.Delete(ctx, "stages", tenant.And(tenant.Eq("workflow", workflow), tenant.Eq("stage", stage), tenant.Eq("state", stageClaimed)))
}

func ledgerDown(err error) error {
	return zip.Errorf(http.StatusServiceUnavailable, "flow: the run ledger could not answer: %v", err)
}
