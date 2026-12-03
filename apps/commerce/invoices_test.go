// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	commercemod "github.com/hanzoai/commerce"
	"github.com/zap-proto/zip"

	"github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/sdk"
)

// The invoice ops exist to be CALLED BY AN AGENT, and an agent can only call what
// the registry describes. These tests pin the two facts that make that true and
// that nothing else in the build would notice breaking: that the ops are in the
// registry at all, and that their inputs are real SCHEMAS rather than open blobs.
//
// The second is the one worth a test. A route registered raw still answers curl,
// so a human would not notice it had stopped being a tool; and a typed op whose In
// degenerated to map[string]any still compiles, still serves, and still appears in
// tools/list — as a tool with no parameters, which an agent cannot use and cannot
// be told why. Both failures are silent everywhere except here.
//
// It covered the typed PAYMENT ops too, at POST /v1/commerce/payments. That was a
// second public address onto the one card money move the browser top-up already
// reached, so it was retired; the surviving endpoint is POST /v1/billing/topup/token
// and its screen is proven in risk_payments_test.go.

// toolsFor returns the invoice surface's MCP projection — the SAME projection
// api.hanzo.ai/v1/mcp serves, read in-process.
//
// The invoice lifecycle publishes on the INTERNAL PLANE — it is reached by name
// from the money endpoint rather than mounted on an app's edge — so its projection
// is read off the plane's registry.
func toolsFor(t *testing.T) map[string]map[string]any {
	t.Helper()
	cloud.ResetPlane()
	t.Cleanup(cloud.ResetPlane)
	exposeInvoices()

	out := map[string]map[string]any{}
	for _, tool := range cloud.Plane().MCPTools() {
		name, _ := tool["name"].(string)
		out[name] = tool
	}
	return out
}

// reads like an outage.
func TestInvoiceLifecycleIsTools(t *testing.T) {
	tools := toolsFor(t)
	for _, want := range []string{
		client.BillingInvoiceRaise, client.BillingInvoiceIssue, client.BillingInvoiceCollect,
		client.BillingInvoiceVoid, client.BillingInvoiceRead, client.BillingInvoices,
		client.BillingInvoicePDF, client.BillingInvoicePay,
	} {
		if _, ok := tools[want]; !ok {
			t.Errorf("tool %q missing — the invoice lifecycle is not fully callable", want)
		}
	}
}

// TestRaiseInvoiceIsTyped pins the one input that is structurally hard to publish
// and therefore the one most likely to silently degrade to a blob: the LINE ITEMS.
// A lines array that lost its element schema still compiles and still serves, and
// an agent handed it can only guess what a line looks like.
func TestRaiseInvoiceIsTyped(t *testing.T) {
	tool, ok := toolsFor(t)[client.BillingInvoiceRaise]
	if !ok {
		t.Fatal(client.BillingInvoiceRaise + " not registered")
	}
	schema, _ := json.Marshal(tool["inputSchema"])
	for _, want := range []string{`"userId"`, `"lines"`, `"$defs"`, `"description"`, `"amount"`} {
		if !strings.Contains(string(schema), want) {
			t.Errorf("the raise-invoice schema is missing %s — an agent cannot construct a line item from it; schema=%s", want, schema)
		}
	}
	// A caller-named org would be a cross-tenant invoice.
	if strings.Contains(string(schema), `"org"`) {
		t.Errorf("raiseInvoice publishes org as an input; schema=%s", schema)
	}
}

// TestInvoiceOpsRefuseAnonymousCallers is the tenancy half: every lifecycle op
// must refuse a caller with no validated org rather than defaulting to one.
func TestInvoiceOpsRefuseAnonymousCallers(t *testing.T) {
	o := invoiceOps{}
	ctx := context.Background()
	if _, err := o.raise(ctx, &client.RaiseIn{UserID: "someone"}); err == nil {
		t.Error("raise accepted a call with no validated org")
	}
	if _, err := o.issue(ctx, &client.InvoiceRef{ID: "x"}); err == nil {
		t.Error("issue accepted a call with no validated org")
	}
	if _, err := o.collect(ctx, &client.InvoiceRef{ID: "x"}); err == nil {
		t.Error("collect accepted a call with no validated org")
	}
	if _, err := o.void(ctx, &client.InvoiceRef{ID: "x"}); err == nil {
		t.Error("void accepted a call with no validated org")
	}
	if _, err := o.read(ctx, &client.InvoiceRef{ID: "x"}); err == nil {
		t.Error("read accepted a call with no validated org")
	}
}

func TestRaiseAndListInvoiceIdempotencyAndClientRef(t *testing.T) {
	ctx := context.Background()
	emb, err := commercemod.Embed(ctx, commercemod.EmbedConfig{
		DataDir: t.TempDir(), Dev: true,
		Ledger: ledger{}, Born: born(), Ceiling: ceiling(),
	})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	PublishEmbedded(emb)
	t.Cleanup(func() {
		PublishEmbedded(nil)
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = emb.Stop(stop)
	})

	o := invoiceOps{}
	acme := cloud.For(ctx, "acme-solar")
	other := cloud.For(ctx, "other-solar")

	req := &client.RaiseIn{
		UserID:         "cust-1",
		CustomerEmail:  "cust@example.invalid",
		Currency:       "eur",
		ClientRef:      "op-7",
		IdempotencyKey: "idem-k1",
		Lines:          []client.InvoiceLine{{Description: "Solar Survey", Amount: 4500}},
	}
	first, err := o.raise(acme, req)
	if err != nil {
		t.Fatalf("first raise: %v", err)
	}
	if first.ID == "" || first.ClientRef != "op-7" {
		t.Fatalf("first raise lost ID or ClientRef: %+v", first)
	}

	// Same key + same facts replays the original invoice without creating a second one.
	again, err := o.raise(acme, req)
	if err != nil {
		t.Fatalf("replay raise: %v", err)
	}
	if again.ID != first.ID || again.ClientRef != "op-7" {
		t.Fatalf("replay returned %+v, want %+v", again, first)
	}

	// Same key + changed facts fails 409.
	changed := *req
	changed.Lines = []client.InvoiceLine{{Description: "Solar Survey", Amount: 9900}}
	if _, err := o.raise(acme, &changed); zip.StatusCode(err) != 409 {
		t.Fatalf("changed body under same key: err=%v (status=%d), want 409", err, zip.StatusCode(err))
	}

	// Read and list by clientRef inside the org return ClientRef; wrong clientRef or other org return 0 rows.
	readBack, err := o.read(acme, &client.InvoiceRef{ID: first.ID})
	if err != nil || readBack.ClientRef != "op-7" {
		t.Fatalf("read lost ClientRef: %+v (%v)", readBack, err)
	}
	listed, err := o.list(acme, &client.InvoicesIn{ClientRef: "op-7"})
	if err != nil || listed.Count != 1 || len(listed.Rows) != 1 || listed.Rows[0].ID != first.ID || listed.Rows[0].ClientRef != "op-7" {
		t.Fatalf("list by clientRef=op-7: got %+v (%v), want 1 row %s", listed, err, first.ID)
	}
	miss, err := o.list(acme, &client.InvoicesIn{ClientRef: "missing"})
	if err != nil || miss.Count != 0 || len(miss.Rows) != 0 {
		t.Fatalf("list by unknown clientRef: got %+v (%v), want 0 rows", miss, err)
	}
	if _, err := o.raise(other, &client.RaiseIn{
		UserID:         "cust-2",
		Currency:       "eur",
		ClientRef:      "op-other",
		IdempotencyKey: "idem-k1",
		Lines:          []client.InvoiceLine{{Description: "Other Org", Amount: 1200}},
	}); err != nil {
		t.Fatalf("other org raise under same key: %v", err)
	}
	crossOrg, err := o.list(other, &client.InvoicesIn{ClientRef: "op-7"})
	if err != nil || crossOrg.Count != 0 || len(crossOrg.Rows) != 0 {
		t.Fatalf("cross-org list leaked invoice: %+v (%v)", crossOrg, err)
	}
}
