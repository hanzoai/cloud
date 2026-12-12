// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	autopeer "hanzo.ai/cloud/client/auto"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/internal/planetest"
	commercestore "hanzo.ai/commerce/api/store"
	commerceworkflows "hanzo.ai/commerce/billing/workflows"
	"hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/lineitem"
	"hanzo.ai/commerce/models/order"
	"hanzo.ai/commerce/models/organization"
	paymodel "hanzo.ai/commerce/models/payment"
	"hanzo.ai/commerce/models/product"
	"hanzo.ai/commerce/models/stockledger"
	"hanzo.ai/commerce/models/types/currency"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

// TestHostCron_ExpiredStockHoldRecoveryReleasesExpiredPreservesActive proves:
//  1. The host cron entry (planeCheckoutRelease + durable Hanzo Tasks
//     commerce:checkout:release registration via registerCheckoutReleaseOnEngine)
//     refuses non-platform callers (403) and runs SweepCheckouts for platform
//     callers.
//  2. Expired StockLedger holds are released and inventory is restored, while
//     active (unexpired) StockLedger holds remain intact.
func TestHostCron_ExpiredStockHoldRecoveryReleasesExpiredPreservesActive(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("CLOUD_SQL_DSN", "")

	cloud.ResetPlane()
	t.Cleanup(func() {
		stopCheckoutReleaseCron()
		cloud.ResetPlane()
		if cur := planLinks.Swap(nil); cur != nil {
			_ = cur.Close()
		}
	})

	app := zip.New(zip.Config{DisableStartupMessage: true, Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("commerce.Use: %v", err)
	}

	ctx := context.Background()
	sysDB := datastore.New(ctx)

	org := organization.New(sysDB)
	org.Name = "carbon-cron-test"
	org.FullName = "Carbon Cron Test"
	org.Enabled = true
	org.NativeCheckout = "test"
	if err := org.Create(); err != nil {
		t.Fatalf("create org: %v", err)
	}

	orgDB := datastore.NewNamespaced(org.Namespaced(ctx))
	now := time.Now()

	// Finite-stock product starting with 2 units; we reserve 1 unit on an expired
	// order and 1 unit on an active order, leaving Inventory=0 before the cron runs.
	prod := product.New(orgDB)
	prod.Name = "G80 Carbon Front Lip"
	prod.Slug = "g80-carbon-front-lip"
	prod.SKU = "CD-G80-LIP"
	prod.Currency = currency.EUR
	prod.Price = 89900
	prod.Available = true
	prod.Inventory = 2
	prod.StockPolicy = stockledger.Finite
	if err := prod.Create(); err != nil {
		t.Fatalf("create product: %v", err)
	}

	expiredOrdID := "ord_expired_hold_1"
	activeOrdID := "ord_active_hold_2"
	expiredHoldID := expiredOrdID + "/" + prod.Id()
	activeHoldID := activeOrdID + "/" + prod.Id()

	raw, inv, _, err := stockledger.Reserve("", prod.Inventory, prod.StockPolicy, expiredHoldID, 1, now.Add(-40*time.Minute).Unix(), now.Add(-10*time.Minute).Unix())
	if err != nil {
		t.Fatalf("reserve expired hold: %v", err)
	}
	// Reserve the active hold at now-35m (before expiredHoldID expires at now-10m)
	// so both holds coexist in StockLedger with Inventory=0 prior to the cron sweep.
	raw, inv, _, err = stockledger.Reserve(raw, inv, prod.StockPolicy, activeHoldID, 1, now.Add(-35*time.Minute).Unix(), now.Add(25*time.Minute).Unix())
	if err != nil {
		t.Fatalf("reserve active hold: %v", err)
	}
	prod.StockLedger = raw
	prod.Inventory = inv
	if err := prod.Update(); err != nil {
		t.Fatalf("update product ledger: %v", err)
	}
	if prod.Inventory != 0 {
		t.Fatalf("pre-sweep inventory = %d, want 0 (both units held)", prod.Inventory)
	}

	mkPendingOrder := func(id string, expiresAt int64) {
		o := order.New(orgDB)
		if err := o.SetKey(orgDB.NewKey(o.Kind(), id, 0, nil)); err != nil {
			t.Fatalf("set order key %s: %v", id, err)
		}
		o.Status = order.OnHold
		o.PaymentStatus = paymodel.Unpaid
		o.Currency = currency.EUR
		o.Total = 89900
		o.Email = "shopper@example.com"
		o.Items = []lineitem.LineItem{{ProductId: prod.Id(), Quantity: 1, Price: 89900}}
		o.Metadata = map[string]any{
			"_checkout": "pending",
			"_expires":  float64(expiresAt),
		}
		if err := o.Put(); err != nil {
			t.Fatalf("put order %s: %v", id, err)
		}
	}
	mkPendingOrder(expiredOrdID, now.Add(-10*time.Minute).Unix())
	mkPendingOrder(activeOrdID, now.Add(25*time.Minute).Unix())

	// Prevent outbound email side effects during this stock-hold test.
	prevApprove := commercestore.ApproveMessage
	commercestore.ApproveMessage = func(context.Context, *organization.Organization, string, string, string) (bool, error) {
		return false, nil
	}
	t.Cleanup(func() { commercestore.ApproveMessage = prevApprove })

	// 1. Verify durable Hanzo Tasks registration via registerCheckoutReleaseOnEngine.
	tasksDir, err := os.MkdirTemp("", "ct-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tasksDir) })
	eng, err := tasksengine.Embed(ctx, tasksengine.EmbedConfig{
		Address: filepath.Join(tasksDir, "t.sock"),
		DataDir: tasksDir,
		NodeID:  "commerce-cron-test",
	})
	if err != nil {
		t.Fatalf("embed tasks engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Stop(context.Background()) })

	w, cli, err := registerCheckoutReleaseOnEngine(ctx, eng, func(actCtx context.Context) (int, error) {
		return commercestore.SweepCheckouts(actCtx, now)
	})
	if err != nil {
		t.Fatalf("registerCheckoutReleaseOnEngine: %v", err)
	}
	t.Cleanup(func() {
		w.Stop()
		cli.Close()
	})

	// 2. Non-platform caller MUST be refused 403 on the peer plane op.
	nonAdminCtx := cloud.For(ctx, "carbon-cron-test")
	if _, err := zip.Here[cloud.Unit, client.CheckoutReleaseOut](nonAdminCtx, cloud.Plane(), client.CommerceCheckoutRelease, &cloud.Unit{}); err == nil {
		t.Fatal("expected non-platform caller to be refused on commerce_checkout_release")
	}

	// 3. Platform cron caller triggers the registered host cron entry.
	adminCtx := cloud.For(ctx, authz.AdminOrg)
	out, err := zip.Here[cloud.Unit, client.CheckoutReleaseOut](adminCtx, cloud.Plane(), client.CommerceCheckoutRelease, &cloud.Unit{})
	if err != nil {
		t.Fatalf("platform commerce_checkout_release: %v", err)
	}
	if out.Released != 1 {
		t.Fatalf("first sweep released = %d, want 1 (expired order only)", out.Released)
	}

	// Verify expired order was cancelled and active order stayed OnHold.
	expOrd := order.New(orgDB)
	if err := expOrd.Get(orgDB.NewKey(expOrd.Kind(), expiredOrdID, 0, nil)); err != nil {
		t.Fatalf("reload expired order: %v", err)
	}
	if expOrd.Status != order.Cancelled {
		t.Fatalf("expired order status = %q, want cancelled", expOrd.Status)
	}

	actOrd := order.New(orgDB)
	if err := actOrd.Get(orgDB.NewKey(actOrd.Kind(), activeOrdID, 0, nil)); err != nil {
		t.Fatalf("reload active order: %v", err)
	}
	if actOrd.Status != order.OnHold {
		t.Fatalf("active order status = %q, want on-hold (must NOT be released)", actOrd.Status)
	}

	// Verify StockLedger: expired hold gone, active hold preserved, inventory restored to 1.
	reloaded := product.New(orgDB)
	if err := reloaded.GetById(prod.Id()); err != nil {
		t.Fatalf("reload product: %v", err)
	}
	if reloaded.Inventory != 1 {
		t.Fatalf("post-sweep inventory = %d, want 1 (expired hold returned, active hold kept)", reloaded.Inventory)
	}
	ledger := stockledger.Decode(reloaded.StockLedger)
	if _, ok := ledger.Holds[expiredHoldID]; ok {
		t.Fatalf("expired hold %q still present in StockLedger", expiredHoldID)
	}
	if h, ok := ledger.Holds[activeHoldID]; !ok || h.Qty != 1 {
		t.Fatalf("active hold %q missing or altered in StockLedger: %+v", activeHoldID, ledger.Holds)
	}

	// 4. Second cron pass is idempotent: releases 0 and leaves active hold untouched.
	out2, err := zip.Here[cloud.Unit, client.CheckoutReleaseOut](adminCtx, cloud.Plane(), client.CommerceCheckoutRelease, &cloud.Unit{})
	if err != nil {
		t.Fatalf("second commerce_checkout_release: %v", err)
	}
	if out2.Released != 0 {
		t.Fatalf("second sweep released = %d, want 0", out2.Released)
	}

	// Verify the BillingActivities activity executes the exact same sweep contract.
	act := &commerceworkflows.BillingActivities{
		SweepCheckouts: func(actCtx context.Context) (int, error) {
			return commercestore.SweepCheckouts(actCtx, time.Now())
		},
	}
	if got, err := act.ReleaseExpiredCheckoutsActivity(ctx); err != nil || got != 0 {
		t.Fatalf("ReleaseExpiredCheckoutsActivity got=%d err=%v, want 0 nil", got, err)
	}
}

// TestCustomerEmailApproval_EmitsInboxCardBlocksUntilApprovedDispatchesOnce proves:
//  1. commerce.Use wires api/store.ApproveMessage to Hanzo Inbox over cloud.Plane()
//     via client/auto.AutoInboxApprovalGate (zero cross-app Go import).
//  2. Outbound merchant customer email emits a decision card in Hanzo Inbox
//     (scope="customer.message", bound to exact message payload digest + recipient/subject)
//     and blocks dispatch while pending.
//  3. After human approval in Inbox, concurrent sweeps under -race dispatch the
//     customer email EXACTLY ONCE, and subsequent sweeps send zero duplicates.
func TestCustomerEmailApproval_EmitsInboxCardBlocksUntilApprovedDispatchesOnce(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("CLOUD_SQL_DSN", "")

	cloud.ResetPlane()
	t.Cleanup(func() {
		stopCheckoutReleaseCron()
		cloud.ResetPlane()
		if cur := planLinks.Swap(nil); cur != nil {
			_ = cur.Close()
		}
	})

	// Bind a stateful Hanzo Inbox peer on cloud.Plane() for autopeer.App ("auto")
	// mirroring apps/auto's single-use approval state machine (pending -> approved -> consumed)
	// without importing apps/auto.
	type inboxCardState struct {
		cardID        string
		approvalID    string
		org           string
		scope         string
		payloadDigest string
		title         string
		summary       string
		metadata      map[string]string
		status        string // "pending" | "approved" | "consumed"
	}
	var (
		inboxMu sync.Mutex
		cards   = map[string]*inboxCardState{}
		seq     int
	)

	autoPeerApp := zip.New(zip.Config{AppName: autopeer.App, DisableStartupMessage: true, Logger: luxlog.New("auto-peer")})
	autoPeerApp.Post("/auto/inbox/approval/gate", func(ctx context.Context, in *client.InboxApprovalGateIn) (*client.InboxApprovalGateOut, error) {
		org, ok := cloud.Tenant(ctx)
		if !ok {
			return nil, zip.ErrForbidden("missing tenant org")
		}
		inboxMu.Lock()
		defer inboxMu.Unlock()
		k := org + "\x00" + in.Scope + "\x00" + in.Key
		c, exists := cards[k]
		if !exists {
			seq++
			metaCopy := make(map[string]string, len(in.Metadata))
			for mk, mv := range in.Metadata {
				metaCopy[mk] = mv
			}
			c = &inboxCardState{
				cardID:        fmt.Sprintf("card_%d", seq),
				approvalID:    fmt.Sprintf("appr_%d", seq),
				org:           org,
				scope:         in.Scope,
				payloadDigest: in.PayloadDigest,
				title:         in.Title,
				summary:       in.Summary,
				metadata:      metaCopy,
				status:        "pending",
			}
			cards[k] = c
			return &client.InboxApprovalGateOut{
				Approved:   false,
				Status:     "pending",
				CardID:     c.cardID,
				ApprovalID: c.approvalID,
				Created:    true,
			}, nil
		}
		if c.payloadDigest != in.PayloadDigest {
			return nil, zip.Errorf(http.StatusConflict, "payloadDigest mismatch")
		}
		if c.status == "approved" {
			c.status = "consumed"
			return &client.InboxApprovalGateOut{
				Approved:   true,
				Status:     "consumed",
				CardID:     c.cardID,
				ApprovalID: c.approvalID,
				DecidedBy:  "james@carbondistrict.ie",
			}, nil
		}
		return &client.InboxApprovalGateOut{
			Approved:   false,
			Status:     c.status,
			CardID:     c.cardID,
			ApprovalID: c.approvalID,
		}, nil
	}, zip.WithOperationID(client.AutoInboxApprovalGate))
	planetest.Bind(t, autopeer.App, autoPeerApp)

	app := zip.New(zip.Config{DisableStartupMessage: true, Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("commerce.Use: %v", err)
	}

	var sentCount atomic.Int32
	var sentMu sync.Mutex
	var lastTo, lastSubj, lastBody string
	prevSend := commercestore.SendOrderMail
	commercestore.SendOrderMail = func(_ context.Context, to, subject, body string) error {
		sentCount.Add(1)
		sentMu.Lock()
		lastTo, lastSubj, lastBody = to, subject, body
		sentMu.Unlock()
		return nil
	}
	t.Cleanup(func() { commercestore.SendOrderMail = prevSend })

	ctx := context.Background()
	sysDB := datastore.New(ctx)

	org := organization.New(sysDB)
	org.Name = "carbon-mail-test"
	org.FullName = "Carbon District"
	org.Enabled = true
	org.NativeCheckout = "test"
	if err := org.Create(); err != nil {
		t.Fatalf("create org: %v", err)
	}

	// Seed a paid order with one queued confirmation email in _outbox.
	orgDB := datastore.NewNamespaced(org.Namespaced(ctx))
	ordID := "ord_paid_mail_1"
	toAddr := "buyer@example.com"
	subj := "Your Carbon District order"
	body := "Order ord_paid_mail_1 confirmed.\nTotal: EUR 899.00\n"
	o := order.New(orgDB)
	if err := o.SetKey(orgDB.NewKey(o.Kind(), ordID, 0, nil)); err != nil {
		t.Fatalf("set order key: %v", err)
	}
	o.Status = order.Open
	o.PaymentStatus = paymodel.Paid
	o.Currency = currency.EUR
	o.Total = 89900
	o.Email = toAddr
	o.Metadata = map[string]any{
		"_checkout": "confirmed",
		"_outbox": map[string]any{
			"confirmation": map[string]any{
				"to":      toAddr,
				"subject": subj,
				"body":    body,
			},
		},
	}
	if err := o.Put(); err != nil {
		t.Fatalf("put paid order: %v", err)
	}

	// Expected SHA-256 digest matching api/store/outbound.go queued.digest().
	rawDigestInput, _ := json.Marshal([]string{toAddr, subj, body})
	sum := sha256.Sum256(rawDigestInput)
	wantDigest := hex.EncodeToString(sum[:])

	// 1. First pass emits ONE Inbox decision card and blocks dispatch (0 sent).
	sent, err := commercestore.SendApprovedMessages(ctx, org)
	if err != nil {
		t.Fatalf("SendApprovedMessages (pending #1): %v", err)
	}
	if sent != 0 || sentCount.Load() != 0 {
		t.Fatalf("email dispatched before approval: sent=%d total=%d", sent, sentCount.Load())
	}

	// Verify Inbox card contents.
	inboxMu.Lock()
	if len(cards) != 1 {
		inboxMu.Unlock()
		t.Fatalf("inbox cards = %d, want 1", len(cards))
	}
	cardKey := org.Name + "\x00customer.message\x00" + ordID + ":confirmation"
	card, ok := cards[cardKey]
	if !ok {
		inboxMu.Unlock()
		t.Fatalf("missing expected inbox card key %q", cardKey)
	}
	if card.payloadDigest != wantDigest || card.metadata["to"] != toAddr || card.metadata["subject"] != subj {
		inboxMu.Unlock()
		t.Fatalf("inbox card mismatch: digest=%q (want %q) meta=%+v", card.payloadDigest, wantDigest, card.metadata)
	}
	inboxMu.Unlock()

	// 2. Repeated pass while pending still sends 0 and creates 0 duplicate cards.
	sent, err = commercestore.SendApprovedMessages(ctx, org)
	if err != nil || sent != 0 || sentCount.Load() != 0 {
		t.Fatalf("second pending pass: sent=%d total=%d err=%v", sent, sentCount.Load(), err)
	}
	inboxMu.Lock()
	if len(cards) != 1 {
		inboxMu.Unlock()
		t.Fatalf("duplicate inbox cards created: %d", len(cards))
	}
	// 3. Human org admin approves the decision card in Hanzo Inbox.
	card.status = "approved"
	inboxMu.Unlock()

	// 4. Concurrent -race sweeps: email MUST dispatch ONCE-ONLY across all workers.
	const workers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = commercestore.SendApprovedMessages(ctx, org)
		}()
	}
	close(start)
	wg.Wait()

	if got := sentCount.Load(); got != 1 {
		t.Fatalf("customer email sent %d times under concurrent sweeps, want EXACTLY 1", got)
	}
	sentMu.Lock()
	if lastTo != toAddr || lastSubj != subj || lastBody != body {
		sentMu.Unlock()
		t.Fatalf("sent email mismatch: to=%q subj=%q body=%q", lastTo, lastSubj, lastBody)
	}
	sentMu.Unlock()

	// 5. Subsequent pass sends ZERO duplicates.
	sent, err = commercestore.SendApprovedMessages(ctx, org)
	if err != nil || sent != 0 || sentCount.Load() != 1 {
		t.Fatalf("post-dispatch pass: sent=%d total=%d err=%v", sent, sentCount.Load(), err)
	}
}
