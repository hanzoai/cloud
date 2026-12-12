package auto

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

const (
	consumeOp     = "flow.run"
	consumeTarget = "flows/wf-1/stages/contract/objects/opportunities/opp-1"
	consumeDigest = "d1"
)

// approved writes a request for org and decides it approved, as a person did.
func approved(t *testing.T, org, run string, expires time.Time) Approval {
	t.Helper()
	st := mounted.State.store
	ctx := context.Background()
	a, err := st.RequestApproval(ctx, Approval{
		Org: org, RunID: run, Step: "s", Operation: consumeOp, Actor: "rep", Target: consumeTarget,
		ParamsDigest: consumeDigest, PolicyVersion: approvalPolicyVersion,
		Created: time.Now().UnixMilli(), ExpiresAt: expires.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	ok, err := st.DecideApproval(ctx, a, approvalApproved, "owner", "", time.Now().UnixMilli(), approvalPolicyVersion, consumeDigest)
	if err != nil || !ok {
		t.Fatalf("decide: ok=%v err=%v", ok, err)
	}
	return a
}

func spend(org string, in client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
	return zip.Here[client.ApprovalConsumeIn, client.ApprovalConsumeOut](cloud.For(context.Background(), org), cloud.Plane(), client.AutoApprovalConsume, &in)
}

func consumeStatus(t *testing.T, err error) int {
	t.Helper()
	var he *zip.HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("want an HTTP refusal, got %v", err)
	}
	return he.Status
}

func rightIn(a Approval) client.ApprovalConsumeIn {
	return client.ApprovalConsumeIn{Approval: a.ID, Operation: consumeOp, Target: consumeTarget, Digest: consumeDigest}
}

func TestConsumeApproval(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		cloud.ResetPlane()
		t.Cleanup(cloud.ResetPlane)
		newApp(t)
		soon := time.Now().Add(time.Hour)

		t.Run("single use", func(t *testing.T) {
			a := approved(t, "acme", "r1", soon)
			out, err := spend("acme", rightIn(a))
			if err != nil || out.Status != approvalConsumed || out.DecidedBy != "owner" {
				t.Fatalf("first spend = %+v, %v", out, err)
			}
			if _, err := spend("acme", rightIn(a)); consumeStatus(t, err) != http.StatusConflict {
				t.Fatalf("second spend must be 409, got %v", err)
			}
		})

		t.Run("concurrent presentations spend it once", func(t *testing.T) {
			a := approved(t, "acme", "r2", soon)
			var wins atomic.Int32
			var wg sync.WaitGroup
			for range 16 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, err := spend("acme", rightIn(a)); err == nil {
						wins.Add(1)
					}
				}()
			}
			wg.Wait()
			if wins.Load() != 1 {
				t.Fatalf("approval spent %d times", wins.Load())
			}
		})

		t.Run("bound to operation, target and digest", func(t *testing.T) {
			a := approved(t, "acme", "r3", soon)
			for name, in := range map[string]client.ApprovalConsumeIn{
				"operation": {Approval: a.ID, Operation: "flow.other", Target: consumeTarget, Digest: consumeDigest},
				"target":    {Approval: a.ID, Operation: consumeOp, Target: consumeTarget + "x", Digest: consumeDigest},
				"digest":    {Approval: a.ID, Operation: consumeOp, Target: consumeTarget, Digest: "d2"},
			} {
				if _, err := spend("acme", in); consumeStatus(t, err) != http.StatusForbidden {
					t.Fatalf("%s rewritten must be 403, got %v", name, err)
				}
			}
			if _, err := spend("acme", rightIn(a)); err != nil {
				t.Fatalf("a refused presentation must not spend it: %v", err)
			}
		})

		t.Run("another org cannot see or spend it", func(t *testing.T) {
			a := approved(t, "acme", "r4", soon)
			if _, err := spend("globex", rightIn(a)); consumeStatus(t, err) != http.StatusNotFound {
				t.Fatalf("foreign org must be 404, got %v", err)
			}
			if _, err := spend("acme", rightIn(a)); err != nil {
				t.Fatalf("owner org can still spend it: %v", err)
			}
		})

		t.Run("an id nobody issued is 404", func(t *testing.T) {
			if _, err := spend("acme", client.ApprovalConsumeIn{Approval: "appr-forged", Operation: consumeOp, Target: consumeTarget, Digest: consumeDigest}); consumeStatus(t, err) != http.StatusNotFound {
				t.Fatalf("forged id must be 404, got %v", err)
			}
		})

		t.Run("expiry is the server's", func(t *testing.T) {
			a := approved(t, "acme", "r5", time.Now().Add(150*time.Millisecond))
			time.Sleep(300 * time.Millisecond)
			if _, err := spend("acme", rightIn(a)); consumeStatus(t, err) != http.StatusGone {
				t.Fatalf("expired must be 410, got %v", err)
			}
		})

		t.Run("pending and denied are not spendable", func(t *testing.T) {
			st := mounted.State.store
			ctx := context.Background()
			p, err := st.RequestApproval(ctx, Approval{Org: "acme", RunID: "r6", Step: "s", Operation: consumeOp, Actor: "rep", Target: consumeTarget,
				ParamsDigest: consumeDigest, PolicyVersion: approvalPolicyVersion, Created: time.Now().UnixMilli(), ExpiresAt: soon.UnixMilli()})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := spend("acme", rightIn(p)); consumeStatus(t, err) != http.StatusConflict {
				t.Fatalf("pending must be 409, got %v", err)
			}
			if ok, err := st.DecideApproval(ctx, p, approvalDenied, "owner", "", time.Now().UnixMilli(), approvalPolicyVersion, consumeDigest); err != nil || !ok {
				t.Fatalf("deny: %v %v", ok, err)
			}
			if _, err := spend("acme", rightIn(p)); consumeStatus(t, err) != http.StatusForbidden {
				t.Fatalf("denied must be 403, got %v", err)
			}
		})

		t.Run("no org on the call", func(t *testing.T) {
			if _, err := zip.Here[client.ApprovalConsumeIn, client.ApprovalConsumeOut](context.Background(), cloud.Plane(), client.AutoApprovalConsume, &client.ApprovalConsumeIn{Approval: "a", Operation: "o", Target: "t", Digest: "d"}); err == nil {
				t.Fatal("a call that names no org must be refused")
			}
		})
	})
}
