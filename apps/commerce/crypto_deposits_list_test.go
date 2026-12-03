package commerce

import (
	"context"
	"testing"
	"time"

	commercedatastore "github.com/hanzoai/commerce/datastore"
	"github.com/hanzoai/commerce/models/cryptopaymentintent"
	"github.com/hanzoai/commerce/models/organization"
	"github.com/hanzoai/commerce/util/test/ae"
)

func TestNativeCryptoDeposits_PayerScoped(t *testing.T) {
	aeCtx := ae.NewContext()
	defer aeCtx.Close()

	org := organization.New(commercedatastore.New(context.Background()))
	org.Name = "hanzo-cloud-list"
	org.Live = true
	if err := org.Create(); err != nil {
		t.Fatalf("create org: %v", err)
	}

	db := commercedatastore.New(org.Namespaced(context.Background()))
	mine := cryptopaymentintent.New(db)
	mine.Currency = "usd"
	mine.Chain = cryptopaymentintent.Base
	mine.Token = "usdc"
	mine.Amount = 25000
	mine.DepositAddress = "0x73620912b0d78dff6c79cd4efd92bb037cb6e773"
	mine.CustomerRef = "payer-1"
	mine.Status = cryptopaymentintent.Pending
	mine.ExpiresAt = time.Now().Add(24 * time.Hour)
	mine.Defaults()
	if err := mine.Create(); err != nil {
		t.Fatalf("create mine: %v", err)
	}

	other := cryptopaymentintent.New(db)
	other.Currency = "usd"
	other.Chain = cryptopaymentintent.Base
	other.Token = "usdc"
	other.Amount = 9900
	other.DepositAddress = "0x1111111111111111111111111111111111111111"
	other.CustomerRef = "payer-2"
	other.Status = cryptopaymentintent.Pending
	other.ExpiresAt = time.Now().Add(24 * time.Hour)
	other.Defaults()
	if err := other.Create(); err != nil {
		t.Fatalf("create other: %v", err)
	}

	got, err := nativeCryptoDeposits(context.Background(), org, "payer-1", 20)
	if err != nil {
		t.Fatalf("nativeCryptoDeposits: %v", err)
	}
	if got.Count != 1 || len(got.Deposits) != 1 {
		t.Fatalf("expected 1 deposit for payer-1, got %+v", got)
	}
	if got.Deposits[0].ID != mine.Id() || got.Deposits[0].AmountCents != 25000 || got.Deposits[0].CreatedAt == "" {
		t.Fatalf("unexpected deposit: %+v", got.Deposits[0])
	}
}

func TestNativeCryptoDeposits_ExpiresStalePendingWithoutPanic(t *testing.T) {
	aeCtx := ae.NewContext()
	defer aeCtx.Close()

	org := organization.New(commercedatastore.New(context.Background()))
	org.Name = "hanzo-cloud-list-exp"
	org.Live = true
	if err := org.Create(); err != nil {
		t.Fatalf("create org: %v", err)
	}

	db := commercedatastore.New(org.Namespaced(context.Background()))
	stale := cryptopaymentintent.New(db)
	stale.Currency = "usd"
	stale.Chain = cryptopaymentintent.Base
	stale.Token = "usdc"
	stale.Amount = 9900
	stale.DepositAddress = "0x545475d8941197628186ed9355402930a25a3d5c"
	stale.CustomerRef = "hanzo"
	stale.Status = cryptopaymentintent.Pending
	stale.ExpiresAt = time.Now().Add(-2 * time.Hour)
	stale.Defaults()
	if err := stale.Create(); err != nil {
		t.Fatalf("create stale: %v", err)
	}

	got, err := nativeCryptoDeposits(context.Background(), org, "hanzo", 20)
	if err != nil {
		t.Fatalf("nativeCryptoDeposits: %v", err)
	}
	if got.Count != 1 || len(got.Deposits) != 1 {
		t.Fatalf("expected 1 deposit, got %+v", got)
	}
	if got.Deposits[0].Status != string(cryptopaymentintent.Expired) || got.Deposits[0].ID != stale.Id() {
		t.Fatalf("expected expired deposit %s, got %+v", stale.Id(), got.Deposits[0])
	}
}

func TestNativeCryptoDeposits_ExpiresZeroExpiresAtOlderThan24h(t *testing.T) {
	aeCtx := ae.NewContext()
	defer aeCtx.Close()

	org := organization.New(commercedatastore.New(context.Background()))
	org.Name = "hanzo-cloud-list-zero-exp"
	org.Live = true
	if err := org.Create(); err != nil {
		t.Fatalf("create org: %v", err)
	}

	db := commercedatastore.New(org.Namespaced(context.Background()))
	stale := cryptopaymentintent.New(db)
	stale.Currency = "usd"
	stale.Chain = cryptopaymentintent.Base
	stale.Token = "usdc"
	stale.Amount = 5000
	stale.DepositAddress = "0x9999999999999999999999999999999999999999"
	stale.CustomerRef = "hanzo"
	stale.Status = cryptopaymentintent.Pending
	if err := stale.Create(); err != nil {
		t.Fatalf("create stale: %v", err)
	}
	stale.ExpiresAt = time.Time{}
	stale.CreatedAt = time.Now().UTC().Add(-25 * time.Hour)
	if err := stale.Update(); err != nil {
		t.Fatalf("update stale: %v", err)
	}

	got, err := nativeCryptoDeposits(context.Background(), org, "hanzo", 20)
	if err != nil {
		t.Fatalf("nativeCryptoDeposits: %v", err)
	}
	if got.Count != 1 || len(got.Deposits) != 1 {
		t.Fatalf("expected 1 deposit, got %+v", got)
	}
	if got.Deposits[0].Status != string(cryptopaymentintent.Expired) || got.Deposits[0].ID != stale.Id() {
		t.Fatalf("expected expired deposit %s, got %+v", stale.Id(), got.Deposits[0])
	}
	reloaded := cryptopaymentintent.New(db)
	if err := reloaded.GetById(stale.Id()); err != nil {
		t.Fatalf("reload stale: %v", err)
	}
	if reloaded.Status != cryptopaymentintent.Expired || reloaded.CancelledAt.IsZero() {
		t.Fatalf("expected persisted expired status + cancelledAt, got status=%s cancelledAt=%v", reloaded.Status, reloaded.CancelledAt)
	}
}
