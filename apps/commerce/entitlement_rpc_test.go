// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"strings"
	"testing"

	"github.com/zap-proto/zip"

	"github.com/hanzoai/cloud/client"
	commercepeer "github.com/hanzoai/cloud/client/commerce"
	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/cloud/sdk/kit"
	"github.com/hanzoai/cloud/sdk/plane"
)

// A named entitlement is the validated principal's, never another user named in
// the request. Guest and nameless callers cannot take the named-user path.
func TestNamedEntitlementIsBoundToTheCaller(t *testing.T) {
	prev := currentEmbedded()
	PublishEmbedded(nil)
	t.Cleanup(func() { PublishEmbedded(prev) })

	for _, tc := range []struct {
		name      string
		principal string
		requested string
		refused   bool
	}{
		{name: "matching_user_reaches_commerce", principal: "acme/alice", requested: "acme/alice"},
		{name: "another_user_is_refused", principal: "acme/alice", requested: "acme/bob", refused: true},
		{name: "nameless_principal_is_refused", principal: "", requested: "acme/alice", refused: true},
		{name: "guest_is_refused", principal: "guest-abc123", requested: "guest-abc123", refused: true},
		{name: "nameless_request_is_refused", principal: "acme/alice", requested: "   ", refused: true},
		{name: "empty_user_keeps_org_scan", principal: "", requested: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: tc.principal})
			_, err := planeEntitlement(ctx, &client.EntitlementIn{Product: "engine", UserID: tc.requested})
			if err == nil {
				t.Fatal("without commerce the entitlement must fail closed")
			}
			refused := !strings.Contains(err.Error(), "entitlement unreadable")
			if refused != tc.refused {
				t.Fatalf("error = %v; want authorization refusal=%v", err, tc.refused)
			}
		})
	}
}

// The entitlement op served by a commerce whose store is not booted refuses: a read
// nobody could make is an error at the caller, never "not entitled", which would
// refuse a paying customer.
func TestTheEntitlementOpFailsClosedWithoutTheStore(t *testing.T) {
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	plane.Unbind()
	cloud.ResetPlane()
	t.Cleanup(cloud.ResetPlane)
	prev := currentEmbedded()
	PublishEmbedded(nil)
	t.Cleanup(func() { PublishEmbedded(prev) })

	exposeEntitlement()
	stop, err := cloud.ServePlane("commerce", nil)
	if err != nil {
		t.Fatalf("ServePlane(commerce): %v", err)
	}
	defer func() { _ = stop() }()

	if ent, err := commercepeer.BillingEntitlement(plane.For(context.Background(), "acme"), &client.EntitlementIn{Product: "engine"}); err == nil {
		t.Fatalf("an unreadable entitlement answered %+v, want an error", ent)
	}
}
