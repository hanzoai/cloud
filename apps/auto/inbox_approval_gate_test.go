package auto

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// TestInboxApprovalGate_CustomerMessageEmitBlockApproveConsumeOnce proves that
// outbound merchant customer emails routed through client.AutoInboxApprovalGate:
//  1. Emit ONE org- and digest-bound Inbox decision card on first encounter and
//     block dispatch (Approved=false) while pending.
//  2. Deduplicate repeated checks while pending (zero duplicate cards).
//  3. Refuse tampered payload digests (409) and cross-org callers (403/404).
//  4. After a signed human org admin approves the Inbox decision card via
//     POST /v1/auto/inbox/:id/approve, concurrent callers racing under -race
//     observe AT MOST ONE winner (Approved=true, Status=consumed) and zero
//     replays thereafter.
func TestInboxApprovalGate_CustomerMessageEmitBlockApproveConsumeOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		cloud.ResetPlane()
		t.Cleanup(cloud.ResetPlane)

		app := inboxApp(t, t.TempDir())
		defer func() { _ = Shutdown(context.Background()) }()

		callGate := func(ctx context.Context, in client.InboxApprovalGateIn) (*client.InboxApprovalGateOut, error) {
			return zip.Here[client.InboxApprovalGateIn, client.InboxApprovalGateOut](ctx, cloud.Plane(), client.AutoInboxApprovalGate, &in)
		}

		req := client.InboxApprovalGateIn{
			Key:           "ord_100:confirmation",
			Scope:         ScopeCustomerMessage,
			PayloadDigest: "a3f0c8d9e1b2a3f0c8d9e1b2a3f0c8d9e1b2a3f0c8d9e1b2a3f0c8d9e1b2a3f0",
			Title:         "Approve customer email: Your Carbon District order",
			Summary:       `Send "Your Carbon District order" to buyer@example.com`,
			Agent:         "commerce",
			Metadata: map[string]string{
				"to":      "buyer@example.com",
				"subject": "Your Carbon District order",
			},
		}

		// Unauthenticated call (no org) fails closed.
		if _, err := callGate(context.Background(), req); err == nil {
			t.Fatal("expected AutoInboxApprovalGate without org to fail")
		}

		carbonCtx := cloud.For(context.Background(), "carbon")
		otherCtx := cloud.For(context.Background(), "acme")

		// 1. First call creates ONE Inbox decision card and blocks dispatch.
		first, err := callGate(carbonCtx, req)
		if err != nil {
			t.Fatalf("first AutoInboxApprovalGate: %v", err)
		}
		if first.Approved || !first.Created || first.CardID == "" || first.ApprovalID == "" || first.Status != approvalPending {
			t.Fatalf("first gate = %+v, want approved=false created=true status=pending with cardId & approvalId", first)
		}

		// 2. Repeated calls while pending block dispatch and create ZERO duplicate cards.
		for i := range 3 {
			again, err := callGate(carbonCtx, req)
			if err != nil {
				t.Fatalf("repeat %d gate: %v", i, err)
			}
			if again.Approved || again.Created || again.CardID != first.CardID || again.ApprovalID != first.ApprovalID {
				t.Fatalf("repeat %d gate = %+v, want same pending card %s", i, again, first.CardID)
			}
		}

		// 3. Tampered payloadDigest MUST be refused (never reuses approval for another email).
		tampered := req
		tampered.PayloadDigest = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		if _, err := callGate(carbonCtx, tampered); err == nil {
			t.Fatal("expected tampered payloadDigest to be refused")
		}

		// 4. Verify the decision card appears in carbon's Inbox and NOT in acme's Inbox.
		carbonAdmin := inboxCaller{caller: caller{org: "carbon", user: "james@carbondistrict.ie", admin: true}}
		acmeAdmin := inboxCaller{caller: caller{org: "acme", user: "admin@acme.test", admin: true}}

		listRes := carbonAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox?type=decision", nil)
		if listRes.Code != http.StatusOK {
			t.Fatalf("GET /v1/auto/inbox carbon status=%d body=%s", listRes.Code, listRes.Body)
		}
		list := mustDecode[InboxList](t, listRes)
		if len(list.Data) != 1 || list.Data[0].ID != first.CardID || list.Data[0].Scope != ScopeCustomerMessage {
			t.Fatalf("carbon inbox decisions = %+v, want 1 card %s scope=%s", list.Data, first.CardID, ScopeCustomerMessage)
		}

		acmeListRes := acmeAdmin.do(t, app, http.MethodGet, "/v1/auto/inbox?type=decision", nil)
		if acmeListRes.Code != http.StatusOK {
			t.Fatalf("GET /v1/auto/inbox acme status=%d body=%s", acmeListRes.Code, acmeListRes.Body)
		}
		if acmeList := mustDecode[InboxList](t, acmeListRes); len(acmeList.Data) != 0 {
			t.Fatalf("cross-org isolation failed: acme saw %d carbon decision cards", len(acmeList.Data))
		}
		// Cross-org approve attempt fails closed.
		if xRes := acmeAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+first.CardID+"/approve", DecideInboxCardIn{}); xRes.Code != http.StatusNotFound && xRes.Code != http.StatusForbidden {
			t.Fatalf("cross-org approve status=%d, want 404/403", xRes.Code)
		}

		// 5. Signed human org admin approves the decision card in Hanzo Inbox.
		approveRes := carbonAdmin.do(t, app, http.MethodPost, "/v1/auto/inbox/"+first.CardID+"/approve", DecideInboxCardIn{
			Scope: ScopeCustomerMessage,
			Note:  "Reviewed customer email content; approved for dispatch",
		})
		if approveRes.Code != http.StatusOK {
			t.Fatalf("POST /v1/auto/inbox/%s/approve status=%d body=%s", first.CardID, approveRes.Code, approveRes.Body)
		}

		// Other org calling gate with the same key still creates its own isolated pending card,
		// NEVER consuming carbon's approval.
		otherOut, err := callGate(otherCtx, req)
		if err != nil {
			t.Fatalf("other org gate: %v", err)
		}
		if otherOut.Approved || otherOut.CardID == first.CardID {
			t.Fatalf("other org leaked carbon approval: %+v", otherOut)
		}

		// 6. Concurrent -race consumption: 10 goroutines race; EXACTLY ONE wins!
		const racers = 10
		var winners atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range racers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				out, err := callGate(carbonCtx, req)
				if err != nil {
					t.Errorf("concurrent AutoInboxApprovalGate err: %v", err)
					return
				}
				if out.Approved {
					winners.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if got := winners.Load(); got != 1 {
			t.Fatalf("concurrent approval consumption winners = %d, want EXACTLY 1", got)
		}

		// 7. Subsequent replay after consumption MUST return Approved=false.
		replay, err := callGate(carbonCtx, req)
		if err != nil {
			t.Fatalf("post-consume replay err: %v", err)
		}
		if replay.Approved || replay.Status != approvalConsumed {
			t.Fatalf("post-consume replay = %+v, want approved=false status=consumed", replay)
		}
	})
}
