// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

// settlement_qualification_test.go — cloud-side accounting, concurrent replay,
// reversal/chargeback balancing, cross-tenant isolation, and end-to-end
// settlement → entitlement → app access qualification over the real embedded
// commerce + finance ledger stack.

import (
	"context"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"zap-proto.io/zip"

	commercemod "hanzo.ai/commerce"
	commercebilling "hanzo.ai/commerce/api/billing"
	"hanzo.ai/commerce/billing/creditledger"
	"hanzo.ai/commerce/billing/depositledger"
	"hanzo.ai/commerce/billing/depositwatch"
	commercedatastore "hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/billinginvoice"
	"hanzo.ai/commerce/models/subscription"
	"hanzo.ai/commerce/models/types/currency"
	"hanzo.ai/commerce/payment/processor"
	"hanzo.ai/commerce/payment/routing"
	commerceorg "hanzo.ai/commerce/pkg/org"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/finance"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/network"
)

// qualCustody returns deterministic distinct deposit addresses per payer so
// multi-tenant crypto tests never collide on custody identity.
type qualCustody struct {
	*processor.BaseProcessor
	mu    sync.Mutex
	addrs map[string]string
}

func newQualCustody(addrs map[string]string) *qualCustody {
	b := processor.NewBaseProcessor(processor.MPC, nil)
	b.SetConfigured(true)
	return &qualCustody{BaseProcessor: b, addrs: addrs}
}

func (m *qualCustody) GenerateAddress(_ context.Context, userID, _ string) (processor.Wallet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if addr, ok := m.addrs[userID]; ok {
		return processor.Wallet{Address: addr, ID: "wallet-" + userID}, nil
	}
	return processor.Wallet{Address: depositAddr, ID: "wallet-default"}, nil
}
func (*qualCustody) SupportedChains() []string { return []string{"base"} }
func (*qualCustody) GetBalance(context.Context, string, string) (*processor.Balance, error) {
	return nil, errCustody
}
func (*qualCustody) EstimateFee(context.Context, processor.PaymentRequest) (currency.Cents, error) {
	return 0, errCustody
}
func (*qualCustody) Charge(context.Context, processor.PaymentRequest) (*processor.PaymentResult, error) {
	return nil, errCustody
}
func (*qualCustody) Refund(context.Context, processor.RefundRequest) (*processor.RefundResult, error) {
	return nil, errCustody
}
func (*qualCustody) GetTransaction(context.Context, string) (*processor.Transaction, error) {
	return nil, errCustody
}
func (*qualCustody) ValidateWebhook(context.Context, []byte, string) (*processor.WebhookEvent, error) {
	return nil, errCustody
}

func (c *chain) landTransferTo(to string, cents int64, block uint64, tx string, event uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.transfers = append(c.transfers, depositwatch.Transfer{
		To:         strings.ToLower(to),
		Units:      new(big.Int).Mul(big.NewInt(cents), big.NewInt(10_000)),
		TxHash:     tx,
		EventIndex: event,
		Block:      block,
	})
}

// TestCloudAccounting_ConcurrentCryptoReplayAndCrossTenantIsolation proves
// concurrent multi-replica deposit sync over a multi-event transaction credits
// Org A's real finance.Funder Cash bucket exactly once (2500 + 1000 = 3500
// cents) while leaving Org B's balance and the opposite books strictly zero.
func TestCloudAccounting_ConcurrentCryptoReplayAndCrossTenantIsolation(t *testing.T) {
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

	fin := funded(t)
	funder, ok := fin.(finance.Funder)
	if !ok {
		t.Fatal("finance ledger does not implement finance.Funder")
	}

	pol, err := commercebilling.ReadRouting(ctx, "")
	if err != nil {
		t.Fatalf("ReadRouting: %v", err)
	}
	pol.CryptoRails = []routing.CryptoRoute{{Asset: "usdc", Processor: string(processor.MPC)}}
	for i := range pol.Processors {
		if pol.Processors[i].Processor == string(processor.MPC) {
			pol.Processors[i].On = true
		}
	}
	if _, fault := commercebilling.WriteRouting(ctx, "", pol, "test", "enable mpc usdc"); fault != nil {
		t.Fatalf("WriteRouting: %v", fault)
	}

	const (
		orgA  = "wallet-evm-a100000000000000000000000000000000000001"
		orgB  = "wallet-evm-b200000000000000000000000000000000000002"
		addrA = "0x1111111111111111111111111111111111111101"
		addrB = "0x2222222222222222222222222222222222222202"
	)
	prior, priorErr := processor.Global().Registered(processor.MPC)
	processor.Register(newQualCustody(map[string]string{orgA: addrA, orgB: addrB}))
	t.Cleanup(func() {
		if priorErr == nil {
			processor.Register(prior)
		} else {
			processor.Global().Unregister(processor.MPC)
		}
	})

	ch := &chain{head: 5000}
	svc1 := watcher(t, ch)
	svc2 := watcher(t, ch)
	prev := depositledger.Default()
	depositledger.SetDefault(svc1)
	t.Cleanup(func() { svc1.Stop(); svc2.Stop(); depositledger.SetDefault(prev) })
	svc1.Start()

	if _, err := planeCryptoMint(cloud.For(ctx, orgA), &client.CryptoMintIn{Payer: orgA, Chain: "base", Token: "usdc", AmountCents: 2500}); err != nil {
		t.Fatalf("mint orgA: %v", err)
	}
	if _, err := planeCryptoMint(cloud.For(ctx, orgB), &client.CryptoMintIn{Payer: orgB, Chain: "base", Token: "usdc", AmountCents: 2500}); err != nil {
		t.Fatalf("mint orgB: %v", err)
	}
	svc1.Stop()

	// Land event 3 ($25.00) and event 4 ($10.00) in the same tx for Org A at block 4999,
	// advance to 5018 (exact Base depth = 20), and race 12 concurrent SyncOnce calls across 2 replicas.
	ch.landTransferTo(addrA, 2500, 4999, "0xcloudrace", 3)
	ch.advance(5018)
	if _, err := svc1.SyncOnce(ctx); err != nil {
		t.Fatalf("event 3 confirm: %v", err)
	}
	ch.landTransferTo(addrA, 1000, 4999, "0xcloudrace", 4)

	var wg sync.WaitGroup
	var errMu sync.Mutex
	var errs []error
	start := make(chan struct{})
	for i := 0; i < 12; i++ {
		s := svc1
		if i%2 == 1 {
			s = svc2
		}
		wg.Add(1)
		go func(w *depositledger.Service) {
			defer wg.Done()
			<-start
			if _, serr := w.SyncOnce(ctx); serr != nil {
				errMu.Lock()
				errs = append(errs, serr)
				errMu.Unlock()
			}
		}(s)
	}
	close(start)
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("concurrent SyncOnce errors: %v", errs)
	}

	books := network.SandboxOnly()
	fA, err := funder.Funds(ctx, orgA, orgA, books)
	if err != nil {
		t.Fatalf("Funds(orgA): %v", err)
	}
	if fA.Cash.Cents() != 3500 || fA.Credit.Cents() != 0 {
		t.Fatalf("orgA funds = cash %d / credit %d; want 3500 / 0", fA.Cash.Cents(), fA.Credit.Cents())
	}
	fAOther, err := funder.Funds(ctx, orgA, orgA, !books)
	if err != nil || fAOther.Total().Sign() != 0 {
		t.Fatalf("orgA opposite books = %+v (%v); want 0", fAOther, err)
	}
	fB, err := funder.Funds(ctx, orgB, orgB, books)
	if err != nil || fB.Total().Sign() != 0 {
		t.Fatalf("orgB cross-tenant funds = %+v (%v); want 0", fB, err)
	}
}

// TestCloudAccounting_ReversalChargebackAndEntitlementFlow exercises the full
// test-mode money & entitlement lifecycle through cloud's real finance ledger
// and planeEntitlement op:
//
//	settlement (idempotent Cash credit) -> entitlement Active (app access)
//	-> partial clawback -> dispute won restore -> full refund (cash == 0)
//	-> entitlement revoked (Active == false), with strict cross-tenant isolation.
func TestCloudAccounting_ReversalChargebackAndEntitlementFlow(t *testing.T) {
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

	seedTestPlans(t)
	fin := funded(t)
	funder, ok := fin.(finance.Funder)
	if !ok {
		t.Fatal("finance ledger does not implement finance.Funder")
	}

	const (
		orgA  = "qual-e2e-a"
		userA = "qual-e2e-a/alice"
		orgB  = "qual-e2e-b"
		userB = "qual-e2e-b/bob"
	)
	testBooks := true
	led := ledger{}

	// 1. Checkout settlement + duplicate replay -> exact 2500 cents Cash in finance ledger.
	for i := 0; i < 3; i++ {
		if _, _, err := led.Credit(ctx, creditledger.CreditInput{
			Org: orgA, Subject: userA, Currency: "usd",
			Reason: "test-mode checkout settlement", Tag: "topup",
			IdempotencyKey: "pay_e2e_1", AmountCents: 2500, Test: testBooks, Cash: true,
		}); err != nil {
			t.Fatalf("Credit replay %d: %v", i, err)
		}
	}
	assertCash := func(label, org, subj string, want int64) {
		t.Helper()
		f, err := funder.Funds(ctx, org, subj, sandboxed(testBooks))
		if err != nil {
			t.Fatalf("%s Funds(%s/%s): %v", label, org, subj, err)
		}
		if got := f.Cash.Cents(); got != want {
			t.Fatalf("%s cash(%s/%s) = %d cents; want %d", label, org, subj, got, want)
		}
	}
	assertCash("after settlement+replays", orgA, userA, 2500)
	assertCash("cross-tenant orgB", orgB, userB, 0)

	// 2. Paid subscription invoice -> entitlement Active through planeEntitlement (app access granted).
	oA, err := commerceorg.Resolve(ctx, orgA)
	if err != nil {
		t.Fatalf("resolve org %q: %v", orgA, err)
	}
	dsA := commercedatastore.New(oA.Namespaced(ctx))
	start := time.Now().UTC().Add(-time.Hour)
	end := start.AddDate(0, 1, 0)
	sub := subscription.New(dsA)
	sub.UserId = userA
	sub.PlanId = "plan_max-5x"
	sub.Plan.Slug = "max-5x"
	sub.Type = subscription.Charge
	sub.Status = subscription.Active
	sub.Start = start
	sub.PeriodStart = start
	sub.PeriodEnd = end
	if err := sub.Create(); err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	inv := billinginvoice.New(dsA)
	inv.UserId = userA
	inv.SubscriptionId = sub.Id()
	inv.Currency = currency.USD
	inv.Status = billinginvoice.Paid
	inv.AmountDue = 2500
	inv.AmountPaid = 2500
	inv.PaidAt = start
	inv.PaymentRef = "pay_e2e_1"
	inv.PeriodStart = start
	inv.PeriodEnd = end
	inv.LineItems = []billinginvoice.LineItem{{
		Type: billinginvoice.LineSubscription, PlanId: sub.PlanId, Amount: 2500,
	}}
	if err := inv.Create(); err != nil {
		t.Fatalf("create invoice: %v", err)
	}

	callerA := zip.WithCaller(ctx, zip.Caller{Org: orgA, User: userA})
	ent, err := planeEntitlement(callerA, &client.EntitlementIn{Product: "engine", UserID: userA})
	if err != nil || ent == nil || !ent.Active {
		t.Fatalf("entitlement after paid checkout = %+v, %v; want Active=true", ent, err)
	}
	callerB := zip.WithCaller(ctx, zip.Caller{Org: orgB, User: userB})
	entB, err := planeEntitlement(callerB, &client.EntitlementIn{Product: "engine", UserID: userB})
	if err != nil || entB == nil || entB.Active {
		t.Fatalf("cross-tenant entitlement orgB = %+v, %v; want Active=false", entB, err)
	}

	// 3. Chargeback clawback ($10.00 withheld) -> cash drops to 1500; dispute WON -> restores to 2500!
	if _, err := led.Clawback(ctx, creditledger.ClawbackInput{
		Org: orgA, Subject: userA, Payment: "pay_e2e_1", Ref: "dispute:dp_e2e_1",
		AmountCents: 1000, Reason: "chargeback withheld", Test: testBooks,
	}); err != nil {
		t.Fatalf("Clawback(dispute): %v", err)
	}
	assertCash("after chargeback withhold", orgA, userA, 1500)

	if _, err := led.Restore(ctx, creditledger.ClawbackInput{
		Org: orgA, Subject: userA, Payment: "pay_e2e_1", Ref: "dispute:dp_e2e_1",
		AmountCents: 1000, Reason: "dispute won", Test: testBooks,
	}); err != nil {
		t.Fatalf("Restore(dispute won): %v", err)
	}
	assertCash("after dispute won restore", orgA, userA, 2500)

	// 4. Full refund clawback + invoice refund -> cash balances cleanly to 0 AND entitlement revokes!
	if _, err := led.Clawback(ctx, creditledger.ClawbackInput{
		Org: orgA, Subject: userA, Payment: "pay_e2e_1", Ref: "refund:rf_e2e_full",
		AmountCents: 2500, Reason: "full refund", Test: testBooks,
	}); err != nil {
		t.Fatalf("Clawback(full refund): %v", err)
	}
	assertCash("after full refund", orgA, userA, 0)
	assertCash("orgB untouched after reversal", orgB, userB, 0)

	inv.Refund("rf_e2e_full", inv.AmountPaid)
	if err := inv.Update(); err != nil {
		t.Fatalf("update refunded invoice: %v", err)
	}
	entAfter, err := planeEntitlement(callerA, &client.EntitlementIn{Product: "engine", UserID: userA})
	if err != nil || entAfter == nil || entAfter.Active {
		t.Fatalf("entitlement after full refund = %+v, %v; want Active=false", entAfter, err)
	}
}
