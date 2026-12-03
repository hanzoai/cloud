package commerce

import (
	"encoding/json"
	"testing"

	"github.com/hanzoai/cloud/client"
	financeclient "github.com/hanzoai/cloud/finance"
	"github.com/hanzoai/cloud/money"
)

func TestMergeFinanceTransactionsIncludesDepositsAndDeduplicatesLegacy(t *testing.T) {
	legacy := []client.Transaction{
		{
			ID:        "cdep_abc",
			Type:      "deposit",
			Amount:    5000,
			Currency:  "usd",
			Tags:      "crypto-deposit",
			Notes:     "Crypto deposit: 50 USDC on base (0xdeadbeef)",
			Metadata:  json.RawMessage(`{"txHash":"0xdeadbeef","chain":"base"}`),
			CreatedAt: "2026-12-01T10:00:00Z",
		},
		{
			ID:        "tx_sq_1",
			Type:      "deposit",
			Amount:    2500,
			Currency:  "usd",
			Tags:      "topup",
			Notes:     "Top-up via square (ref: sq_pay_123)",
			CreatedAt: "2026-11-28T01:52:13Z",
		},
	}

	finRows := []financeclient.TxnRow{
		// Duplicate of legacy crypto deposit (must be deduped by txHash in Ref).
		{
			ID:        "dep_crypto_dup",
			Kind:      financeclient.KindDeposit,
			Ref:       "crypto-deposit:base:0xdeadbeef:0",
			Memo:      "crypto deposit 50 USDC on base",
			Amount:    money.FromCents(5000),
			CreatedAt: 1796119200,
		},
		// Duplicate of legacy Square top-up (must be deduped by Ref in Notes).
		{
			ID:        "dep_sq_dup",
			Kind:      financeclient.KindDeposit,
			Ref:       "sq_pay_123",
			Memo:      "square settlement sq_pay_123",
			Amount:    money.FromCents(2500),
			CreatedAt: 1795830733,
		},
		// Finance-only wire deposit (must be included).
		{
			ID:        "dep_wire_1",
			Kind:      financeclient.KindDeposit,
			Ref:       "wire:internal-funding",
			Memo:      "Internal funding",
			Amount:    money.FromCents(1_000_000),
			CreatedAt: 1791219270,
		},
		// Finance-only admin grant (must be included).
		{
			ID:        "dep_grant_1",
			Kind:      financeclient.KindDeposit,
			Ref:       "grant-abc",
			Memo:      "Admin credit grant",
			Amount:    money.FromCents(50_000),
			CreatedAt: 1795303157,
		},
		// Finance-only plan payment (must be included as payment).
		{
			ID:        "pay_plan_1",
			Kind:      financeclient.KindPayment,
			Ref:       "plan:pro:2026-12",
			Memo:      "Pro plan",
			Amount:    money.FromCents(2000),
			CreatedAt: 1796200000,
		},
		// Zero-amount entry (must be skipped).
		{
			ID:        "dep_zero",
			Kind:      financeclient.KindDeposit,
			Ref:       "zero",
			Amount:    money.Zero(),
			CreatedAt: 1796200001,
		},
	}

	got := mergeFinanceTransactions(legacy, finRows)
	if len(got) != 5 {
		t.Fatalf("got %d transactions, want 5 (2 legacy + 3 unique finance): %+v", len(got), got)
	}

	byID := make(map[string]client.Transaction, len(got))
	for _, tx := range got {
		byID[tx.ID] = tx
	}
	for _, wantID := range []string{"cdep_abc", "tx_sq_1", "dep_wire_1", "dep_grant_1", "pay_plan_1"} {
		if _, ok := byID[wantID]; !ok {
			t.Fatalf("missing expected transaction %s in %+v", wantID, got)
		}
	}
	if _, dup := byID["dep_crypto_dup"]; dup {
		t.Fatal("crypto deposit was duplicated instead of deduplicated")
	}
	if _, dup := byID["dep_sq_dup"]; dup {
		t.Fatal("square deposit was duplicated instead of deduplicated")
	}
	if byID["pay_plan_1"].Type != "payment" || byID["pay_plan_1"].Amount != 2000 {
		t.Fatalf("unexpected payment row: %+v", byID["pay_plan_1"])
	}
	if byID["dep_wire_1"].Type != "deposit" || byID["dep_wire_1"].Amount != 1_000_000 || byID["dep_wire_1"].Tags != "wire:internal-funding" {
		t.Fatalf("unexpected wire row: %+v", byID["dep_wire_1"])
	}
}
