// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/commerce/billing/depositledger"
	"hanzo.ai/commerce/billing/depositwatch"
	commercedatastore "hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/cryptopaymentintent"
	"hanzo.ai/commerce/models/organization"
)

func TestHealAllWatchedCollisionsSinglePassAcrossAssets(t *testing.T) {
	ctx := context.Background()
	_, _, _ = setupHardenedCryptoEnv(t, baseUSDC)

	const sharedAddr = "0x1111111111111111111111111111111111111111"
	for idx, name := range []string{"singlepass-org1", "singlepass-org2"} {
		kCtx := cloud.For(ctx, name)
		kOrg, err := orgOf(kCtx, "test")
		if err != nil {
			t.Fatal(err)
		}
		_ = organization.Query(commercedatastore.New(ctx))
		kDB := commercedatastore.New(kOrg.Namespaced(ctx))
		ki := cryptopaymentintent.New(kDB)
		ki.Amount = 500
		ki.Currency = "usd"
		ki.Chain = cryptopaymentintent.Base
		ki.Token = "usdc"
		ki.DepositAddress = sharedAddr
		ki.WalletID = "kraken:USDC:Kraken"
		ki.CustomerRef = name
		ki.Status = cryptopaymentintent.Pending
		ki.ExpiresAt = time.Now().Add(time.Duration(idx-2) * time.Hour)
		ki.Defaults()
		if err := ki.Create(); err != nil {
			t.Fatal(err)
		}
	}

	svc := depositledger.Default()
	svc.Stop()
	if _, err := svc.SyncOnce(ctx); err == nil || !strings.Contains(err.Error(), "claimed by more than one intent") {
		t.Fatalf("expected unhealed duplicate to wedge SyncOnce before healAllWatchedCollisions, got %v", err)
	}

	snapshot := healAllWatchedCollisions(ctx)
	if len(snapshot) == 0 {
		t.Fatal("expected healAllWatchedCollisions to return non-empty cross-org snapshot")
	}

	if _, err := svc.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce after single-pass healAllWatchedCollisions failed: %v", err)
	}

	rep := CheckDepositWatcherHealth(ctx, WatcherHealthConfig{
		Now:              time.Now().UTC(),
		preloadedIntents: snapshot,
	})
	if rep.StalledDeposits == nil {
		t.Fatal("expected initialized StalledDeposits slice in WatcherHealthReport")
	}
	_ = depositwatch.Asset{}
}
