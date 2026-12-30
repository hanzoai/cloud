package commerce

import (
	"context"
	"testing"

	"hanzo.ai/cloud/sdk/principal"
	cloud "hanzo.ai/cloud/sdk"
)

// Placing a retail order charges a card, so being signed in to the org is not
// enough: it takes the org's admin.
func TestRetailPlaceIsTheStoreStaffs(t *testing.T) {
	ctx := principal.WithActing(context.Background(), "acme")
	_, err := retailOps{}.place(ctx, &RetailPlaceIn{})
	if want := cloud.Admin.Refusal(); err == nil || err.Error() != want.Error() {
		t.Fatalf("a member placing an order: %v, want %v", err, want)
	}
}
