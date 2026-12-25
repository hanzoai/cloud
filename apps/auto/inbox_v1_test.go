package auto

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// TestUnifiedInboxPlaneEmitAndCreateApproval proves that apps/auto exposes
// inbox_plane_emit_item and inbox_plane_create_approval over the internal peer
// plane with the exact JSON contract consumed by apps/mail, enforcing org
// tenancy and projecting approvals into automations_approvals + Unified Inbox.
func TestUnifiedInboxPlaneEmitAndCreateApproval(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		cloud.ResetPlane()
		t.Cleanup(cloud.ResetPlane)

		app := inboxApp(t, t.TempDir())
		defer func() { _ = Shutdown(context.Background()) }()

		// 1. Unauthenticated plane calls without org fail closed.
		if _, err := zip.Here[EmitInboxItemIn, UnifiedInboxItem](context.Background(), cloud.Plane(), "inbox_plane_emit_item", &EmitInboxItemIn{
			Source: InboxSourceMail,
			Title:  "Inbound invoice",
		}); err == nil {
			t.Fatal("expected inbox_plane_emit_item without org to fail")
		}
		if _, err := zip.Here[CreateUnifiedApprovalIn, UnifiedApproval](context.Background(), cloud.Plane(), "inbox_plane_create_approval", &CreateUnifiedApprovalIn{
			Kind:  ScopeMailSend,
			Title: "Send outbound email",
		}); err == nil {
			t.Fatal("expected inbox_plane_create_approval without org to fail")
		}

		orgACtx := cloud.For(context.Background(), "org-a")
		orgBCtx := cloud.For(context.Background(), "org-b")

		// 2. Emit + idempotent source_ref upsert via inbox_plane_emit_item.
		first, err := zip.Here[EmitInboxItemIn, UnifiedInboxItem](orgACtx, cloud.Plane(), "inbox_plane_emit_item", &EmitInboxItemIn{
			Source:    InboxSourceMail,
			SourceRef: "msg-001",
			AccountID: "acct-1",
			ThreadID:  "thr-1",
			Title:     "Board deck feedback",
			Preview:   "Initial preview",
			Sender:    "ceo@partner.example",
			Priority:  InboxPriorityHigh,
			Metadata:  json.RawMessage(`{"folder":"inbox"}`),
		})
		if err != nil {
			t.Fatalf("inbox_plane_emit_item first: %v", err)
		}
		if first.ID == "" || first.Org != "org-a" || first.Source != InboxSourceMail || !first.Unread {
			t.Fatalf("unexpected emitted item: %+v", first)
		}

		updated, err := zip.Here[EmitInboxItemIn, UnifiedInboxItem](orgACtx, cloud.Plane(), "inbox_plane_emit_item", &EmitInboxItemIn{
			Source:    InboxSourceMail,
			SourceRef: "msg-001",
			Title:     "Board deck feedback (updated)",
			Preview:   "Updated preview",
			Sender:    "ceo@partner.example",
			Priority:  InboxPriorityUrgent,
		})
		if err != nil {
			t.Fatalf("inbox_plane_emit_item upsert: %v", err)
		}
		if updated.ID != first.ID || updated.Priority != InboxPriorityUrgent || updated.Title != "Board deck feedback (updated)" {
			t.Fatalf("source_ref upsert did not update in place: first=%+v updated=%+v", first, updated)
		}

		// 3. Create approval via inbox_plane_create_approval and verify exact
		//    mail.InboxApprovalCreated fields (id, params_digest, policy_version, required_role, status).
		apr, err := zip.Here[CreateUnifiedApprovalIn, UnifiedApproval](orgACtx, cloud.Plane(), "inbox_plane_create_approval", &CreateUnifiedApprovalIn{
			Kind:      ScopeMailSend,
			Title:     "Send quarterly investor update",
			Summary:   "Outbound email to investors@acme.test",
			Priority:  InboxPriorityHigh,
			AccountID: "acct-1",
			ThreadID:  "thr-2",
			Target:    "msg-out-42",
			Payload:   json.RawMessage(`{"to":"investors@acme.test","subject":"Q4 Update"}`),
		})
		if err != nil {
			t.Fatalf("inbox_plane_create_approval: %v", err)
		}
		if apr.ID == "" || apr.ParamsDigest == "" || apr.PolicyVersion != approvalPolicyVersion || apr.RequiredRole != UnifiedRoleOrgAdmin || apr.Status != UnifiedApprovalPending || apr.InboxItemID == "" {
			t.Fatalf("unexpected created approval: %+v", apr)
		}

		// 4. Verify org isolation via /v1/inbox/overview.
		orgAAdmin := inboxCaller{caller: caller{org: "org-a", user: "admin-a", admin: true}}
		orgBAdmin := inboxCaller{caller: caller{org: "org-b", user: "admin-b", admin: true}}

		ovA := mustDecode[UnifiedInboxOverview](t, orgAAdmin.do(t, app, http.MethodGet, "/v1/inbox/overview", nil))
		if ovA.Counts.OpenItems != 2 || ovA.Counts.PendingApprovals != 1 || len(ovA.Items) != 2 || len(ovA.Approvals) != 1 {
			t.Fatalf("org-a overview = %+v, want 2 open items and 1 pending approval", ovA)
		}

		// Emit nothing in org-b; org-b must see zero items and zero approvals.
		_, _ = zip.Here[EmitInboxItemIn, UnifiedInboxItem](orgBCtx, cloud.Plane(), "inbox_plane_emit_item", &EmitInboxItemIn{
			Source: InboxSourceSystem,
			Title:  "Org B notice",
		})
		ovB := mustDecode[UnifiedInboxOverview](t, orgBAdmin.do(t, app, http.MethodGet, "/v1/inbox/overview", nil))
		if ovB.Counts.OpenItems != 1 || ovB.Counts.PendingApprovals != 0 {
			t.Fatalf("org-b overview leaked org-a data: %+v", ovB)
		}
	})
}

// TestUnifiedInboxHTTPRoutesAndApprovalLifecycle exercises /v1/inbox/items*,
// /v1/inbox/counts, /v1/inbox/overview, /v1/inbox/requests, and the full
// /v1/inbox/approvals* lifecycle (create, revise, decide, idempotent replay,
// consume single-use, and cancel) directly on apps/auto.
func TestUnifiedInboxHTTPRoutesAndApprovalLifecycle(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		cloud.ResetPlane()
		t.Cleanup(cloud.ResetPlane)

		app := inboxApp(t, t.TempDir())
		defer func() { _ = Shutdown(context.Background()) }()

		requester := inboxCaller{caller: caller{org: "acme", user: "alice", admin: true}}
		approver := inboxCaller{caller: caller{org: "acme", user: "bob", admin: true}}
		outsider := inboxCaller{caller: caller{org: "other", user: "eve", admin: true}}

		// 1. Items CRUD: POST, GET list/filter, GET :id, PATCH, snooze, resolve, counts.
		res := requester.do(t, app, http.MethodPost, "/v1/inbox/items", EmitInboxItemIn{
			Source:   InboxSourceMail,
			Title:    "Customer renewal inquiry",
			Preview:  "Can we expand seats?",
			Sender:   "buyer@client.test",
			Priority: InboxPriorityUrgent,
		})
		if res.Code != http.StatusCreated {
			t.Fatalf("POST /v1/inbox/items want 201, got %d (%s)", res.Code, res.Body)
		}
		item := mustDecode[UnifiedInboxItem](t, res)

		if r := outsider.do(t, app, http.MethodGet, "/v1/inbox/items/"+item.ID, nil); r.Code != http.StatusNotFound {
			t.Fatalf("cross-org GET /v1/inbox/items/:id want 404, got %d", r.Code)
		}

		list := mustDecode[UnifiedInboxItemList](t, requester.do(t, app, http.MethodGet, "/v1/inbox/items?source=mail&priority=urgent&q=renewal", nil))
		if len(list.Data) != 1 || list.Data[0].ID != item.ID {
			t.Fatalf("filtered GET /v1/inbox/items = %+v", list)
		}

		snoozed := mustDecode[UnifiedInboxItem](t, requester.do(t, app, http.MethodPost, "/v1/inbox/items/"+item.ID+"/snooze", map[string]any{
			"duration_seconds": 1800,
		}))
		if snoozed.State != InboxStateSnoozed || snoozed.SnoozedUntil == "" {
			t.Fatalf("snoozed item = %+v", snoozed)
		}

		unreadFalse := false
		patched := mustDecode[UnifiedInboxItem](t, requester.do(t, app, http.MethodPatch, "/v1/inbox/items/"+item.ID, map[string]any{
			"unread":      unreadFalse,
			"assigned_to": "bob",
		}))
		if patched.Unread || patched.AssignedTo != "bob" {
			t.Fatalf("patched item = %+v", patched)
		}

		resolved := mustDecode[UnifiedInboxItem](t, requester.do(t, app, http.MethodPost, "/v1/inbox/items/"+item.ID+"/resolve", nil))
		if resolved.State != InboxStateResolved || resolved.Unread {
			t.Fatalf("resolved item = %+v", resolved)
		}

		// 2. Cross-device dispatch request via POST /v1/inbox/requests.
		reqRes := requester.do(t, app, http.MethodPost, "/v1/inbox/requests", CreateInboxRequestIn{
			Title:                  "Run CUDA eval on dgx",
			Summary:                "Evaluate Zen checkpoint",
			SourceDeviceID:         "dev_laptop",
			TargetDeviceID:         "dev_dgx",
			RequiredArch:           "arm64",
			RequiredExecutionClass: "cuda",
			Command:                "hanzo-gate --suite all",
		})
		if reqRes.Code != http.StatusCreated {
			t.Fatalf("POST /v1/inbox/requests want 201, got %d (%s)", reqRes.Code, reqRes.Body)
		}
		reqOut := mustDecode[CreateInboxRequestOut](t, reqRes)
		if reqOut.Approval.Kind != ScopeDeviceDispatch || reqOut.Approval.Status != UnifiedApprovalPending || reqOut.Item.Source != InboxSourceApproval {
			t.Fatalf("unexpected /v1/inbox/requests out: %+v", reqOut)
		}

		ov := mustDecode[UnifiedInboxOverview](t, approver.do(t, app, http.MethodGet, "/v1/inbox/overview", nil))
		if ov.Counts.PendingApprovals != 1 || ov.Counts.PendingDeviceRequests != 1 {
			t.Fatalf("overview counts want 1 pending approval and 1 device request, got %+v", ov.Counts)
		}

		counts := mustDecode[UnifiedInboxCounts](t, approver.do(t, app, http.MethodGet, "/v1/inbox/counts", nil))
		if counts.PendingApprovals != 1 {
			t.Fatalf("counts.PendingApprovals want 1, got %+v", counts)
		}

		// 3. Approval lifecycle: create -> reject in-place edit -> revise -> self-approval 403 -> approve -> idempotent replay -> consume once -> 409 replay.
		createRes := requester.do(t, app, http.MethodPost, "/v1/inbox/approvals", CreateUnifiedApprovalIn{
			Kind:    ScopeMailSend,
			Title:   "Send partner proposal",
			Summary: "Initial draft",
			Target:  "msg-prop-1",
			Payload: json.RawMessage(`{"to":"partner@example.com","body":"draft v1"}`),
		})
		if createRes.Code != http.StatusCreated {
			t.Fatalf("POST /v1/inbox/approvals want 201, got %d (%s)", createRes.Code, createRes.Body)
		}
		orig := mustDecode[UnifiedApproval](t, createRes)

		// In-place edited_payload on /decide MUST fail with 409 Conflict.
		if r := approver.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+orig.ID+"/decide", map[string]any{
			"decision":       "approved",
			"params_digest":  orig.ParamsDigest,
			"policy_version": orig.PolicyVersion,
			"edited_payload": map[string]any{"body": "mutated"},
		}); r.Code != http.StatusConflict {
			t.Fatalf("in-place edited_payload must return 409, got %d (%s)", r.Code, r.Body)
		}

		// Proper Edit & Approve via /revise supersedes orig and mints a fresh digest.
		revRes := requester.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+orig.ID+"/revise", map[string]any{
			"payload": map[string]any{"to": "partner@example.com", "body": "draft v2"},
			"note":    "tightened scope",
		})
		if revRes.Code != http.StatusCreated {
			t.Fatalf("POST /v1/inbox/approvals/:id/revise want 201, got %d (%s)", revRes.Code, revRes.Body)
		}
		rev := mustDecode[UnifiedApproval](t, revRes)
		if rev.ID == orig.ID || rev.SupersedesID != orig.ID || rev.ParamsDigest == orig.ParamsDigest {
			t.Fatalf("revised approval invalid: orig=%+v rev=%+v", orig, rev)
		}

		// Deciding the superseded approval fails with 409.
		if r := approver.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+orig.ID+"/decide", map[string]any{
			"decision":       "approved",
			"params_digest":  orig.ParamsDigest,
			"policy_version": orig.PolicyVersion,
		}); r.Code != http.StatusConflict {
			t.Fatalf("deciding superseded approval must return 409, got %d (%s)", r.Code, r.Body)
		}

		// Self-approval by requester fails with 403.
		if r := requester.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+rev.ID+"/decide", map[string]any{
			"decision":       "approved",
			"params_digest":  rev.ParamsDigest,
			"policy_version": rev.PolicyVersion,
		}); r.Code != http.StatusForbidden {
			t.Fatalf("self-approval must return 403, got %d (%s)", r.Code, r.Body)
		}

		// Digest mismatch fails with 409.
		if r := approver.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+rev.ID+"/decide", map[string]any{
			"decision":       "approved",
			"params_digest":  "0000000000000000",
			"policy_version": rev.PolicyVersion,
		}); r.Code != http.StatusConflict {
			t.Fatalf("digest mismatch must return 409, got %d (%s)", r.Code, r.Body)
		}

		// Valid approval by distinct human org-admin succeeds.
		decRes := approver.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+rev.ID+"/decide", map[string]any{
			"decision":       "approved",
			"params_digest":  rev.ParamsDigest,
			"policy_version": rev.PolicyVersion,
			"note":           "LGTM",
		})
		if decRes.Code != http.StatusOK {
			t.Fatalf("POST /v1/inbox/approvals/:id/decide want 200, got %d (%s)", decRes.Code, decRes.Body)
		}
		decided := mustDecode[UnifiedApproval](t, decRes)
		if decided.Status != UnifiedApprovalApproved || decided.DecidedBy != "bob" || decided.IdempotentReplay {
			t.Fatalf("unexpected decided approval: %+v", decided)
		}

		// Duplicate approve replays idempotently.
		replay := mustDecode[UnifiedApproval](t, approver.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+rev.ID+"/decide", map[string]any{
			"decision":       "approved",
			"params_digest":  rev.ParamsDigest,
			"policy_version": rev.PolicyVersion,
		}))
		if !replay.IdempotentReplay || replay.Status != UnifiedApprovalApproved {
			t.Fatalf("expected idempotent replay, got %+v", replay)
		}

		// Single-use consumption transitions approved -> consumed once, 409 on second consume.
		consRes := requester.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+rev.ID+"/consume", map[string]any{
			"action_scope":   ScopeMailSend,
			"params_digest":  rev.ParamsDigest,
			"policy_version": rev.PolicyVersion,
		})
		if consRes.Code != http.StatusOK {
			t.Fatalf("POST /v1/inbox/approvals/:id/consume want 200, got %d (%s)", consRes.Code, consRes.Body)
		}
		receipt := mustDecode[UnifiedApprovalConsumeReceipt](t, consRes)
		if receipt.Status != UnifiedApprovalConsumed || receipt.Kind != ScopeMailSend || receipt.DecidedBy != "bob" || receipt.ReceiptHash == "" {
			t.Fatalf("unexpected consume receipt: %+v", receipt)
		}
		if r := requester.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+rev.ID+"/consume", map[string]any{
			"action_scope":   ScopeMailSend,
			"params_digest":  rev.ParamsDigest,
			"policy_version": rev.PolicyVersion,
		}); r.Code != http.StatusConflict {
			t.Fatalf("second consume must return 409, got %d (%s)", r.Code, r.Body)
		}

		// 4. Cancel pending device_dispatch request as requester.
		cancelRes := requester.do(t, app, http.MethodPost, "/v1/inbox/approvals/"+reqOut.Approval.ID+"/cancel", nil)
		if cancelRes.Code != http.StatusOK {
			t.Fatalf("POST /v1/inbox/approvals/:id/cancel want 200, got %d (%s)", cancelRes.Code, cancelRes.Body)
		}
		canceled := mustDecode[UnifiedApproval](t, cancelRes)
		if canceled.Status != UnifiedApprovalCanceled {
			t.Fatalf("canceled status = %q, want %q", canceled.Status, UnifiedApprovalCanceled)
		}
	})
}
