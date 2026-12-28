// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

import (
	"context"
	"net/http"
	"testing"
	"time"

	commercedatastore "hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/fitment"
	"hanzo.ai/commerce/models/product"
	"hanzo.ai/commerce/models/types/currency"
	"hanzo.ai/commerce/models/variant"
	"hanzo.ai/commerce/models/vehicle"
	commerceorg "hanzo.ai/commerce/pkg/org"
)

// The catalogue half of the shopper surface: a fit is the verdict the merchant
// recorded, or unknown, and never a guess.

// catalogue is org's own merchant-model store, the one the fitment routes write.
func catalogue(t *testing.T, org string) *commercedatastore.Datastore {
	t.Helper()
	ctx := context.Background()
	o, err := commerceorg.Resolve(ctx, org)
	if err != nil {
		t.Fatalf("resolve %s: %v", org, err)
	}
	return commercedatastore.NewNamespaced(o.Namespaced(ctx))
}

// garageCar records a BMW M3 (G80) in db and answers its vehicle id.
func garageCar(t *testing.T, db *commercedatastore.Datastore) string {
	t.Helper()
	v, err := vehicle.Create(db, vehicle.Spec{Make: "BMW", Model: "M3", Generation: "G80", YearFrom: 2021}, time.Now())
	if err != nil {
		t.Fatalf("seed vehicle: %v", err)
	}
	return v.Id()
}

// part records a for-sale part in db and answers its product id.
func part(t *testing.T, db *commercedatastore.Datastore, slug, name string, cents int64) string {
	t.Helper()
	p := product.New(db)
	p.Slug, p.SKU, p.Name = slug, "SKU-"+slug, name
	p.Price, p.Currency, p.Available = currency.Cents(cents), currency.EUR, true
	if err := p.Create(); err != nil {
		t.Fatalf("seed product %s: %v", slug, err)
	}
	return p.Id()
}

// verdict records a fitment of productID on vehicleID, as staff would through
// POST /v1/commerce/fitment.
func verdict(t *testing.T, db *commercedatastore.Datastore, productID, vehicleID, v, conditions string) string {
	t.Helper()
	in := fitment.Input{ProductId: productID, VehicleId: vehicleID, Verdict: v, Conditions: conditions}
	switch v {
	case fitment.Verified:
		in.Evidence = []fitment.Evidence{{Kind: fitment.SupplierSpec, Source: "supplier spec sheet 14"}}
	case fitment.Incompatible:
		in.Evidence = []fitment.Evidence{{Kind: fitment.TestFitPhoto, Source: "test fit 3: bumper mounts differ"}}
	}
	f, err := fitment.Record(db, in, "staff", time.Now())
	if err != nil {
		t.Fatalf("seed fitment: %v", err)
	}
	return f.Id()
}

func TestAFitIsTheRecordedVerdictAndNoRecordIsUnknown(t *testing.T) {
	boot(t)
	org := fresh("fit-a")
	db := catalogue(t, org)
	car := garageCar(t, db)
	splitter := part(t, db, "cf-splitter", "Carbon front splitter", 45000)
	diffuser := part(t, db, "cf-diffuser", "Carbon rear diffuser", 65000)
	wing := part(t, db, "cf-wing", "Carbon wing", 90000)
	mirror := part(t, db, "cf-mirror", "Carbon mirror caps", 25000)
	rec := verdict(t, db, splitter, car, fitment.Verified, "")
	verdict(t, db, diffuser, car, fitment.Conditional, "only with the M Performance rear bumper")
	verdict(t, db, wing, car, fitment.Incompatible, "")
	me := shopper(org, "ada")

	for _, tc := range []struct {
		product, want, conditions, fitment string
		offerable                          bool
	}{
		{"cf-splitter", fitment.Verified, "", rec, true}, // by its slug, answered under its id
		{diffuser, fitment.Conditional, "only with the M Performance rear bumper", "", true},
		{wing, fitment.Incompatible, "", "", false},
		{mirror, fitment.Unknown, "", "", false}, // a real part with no verdict
	} {
		got, err := shopOps{}.fit(me, &ShopFitQuery{Vehicle: car, Product: tc.product})
		if err != nil {
			t.Fatalf("fit %s: %v", tc.product, err)
		}
		if got.Part.Verdict != tc.want || got.Part.Conditions != tc.conditions || got.Offerable != tc.offerable {
			t.Errorf("fit %s = %+v offerable %v, want %s %q offerable %v", tc.product, got.Part, got.Offerable, tc.want, tc.conditions, tc.offerable)
		}
		if tc.fitment != "" && got.Part.Fitment != tc.fitment {
			t.Errorf("fit %s cites %q, want the record %q", tc.product, got.Part.Fitment, tc.fitment)
		}
		if tc.want == fitment.Unknown && got.Part.Fitment != "" {
			t.Errorf("an unknown fit cites a record: %q", got.Part.Fitment)
		}
		if got.Source != shopFitSource || got.AsOf == "" || got.Vehicle.ID != car || got.Vehicle.Generation != "G80" {
			t.Errorf("fit %s provenance/vehicle = %+v", tc.product, got)
		}
	} // A part the store does not hold is not "unknown": it is not there.
	if _, err := (shopOps{}).fit(me, &ShopFitQuery{Vehicle: car, Product: "no-such-part"}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("a part the store does not hold: %v, want 404", err)
	}
}

// A product that fits except for one variant says which, and that variant on its own
// is not offerable.
func TestAProductLevelFitNamesTheVariantsThatDoNot(t *testing.T) {
	boot(t)
	org := fresh("fit-g")
	db := catalogue(t, org)
	car := garageCar(t, db)
	splitter := part(t, db, "cf-splitter", "Carbon front splitter", 45000)
	gloss := variant.New(db)
	gloss.ProductId, gloss.SKU, gloss.Name = splitter, "CF-FS-GLOSS", "Gloss"
	if err := gloss.Create(); err != nil {
		t.Fatalf("seed variant: %v", err)
	}
	matte := variant.New(db)
	matte.ProductId, matte.SKU, matte.Name = splitter, "CF-FS-MATTE", "Matte"
	if err := matte.Create(); err != nil {
		t.Fatalf("seed variant: %v", err)
	}
	verdict(t, db, splitter, car, fitment.Verified, "")
	// The matte variant has a recorded verdict of unknown: not confirmed is not a fit.
	if _, err := fitment.Record(db, fitment.Input{
		ProductId: splitter, VariantId: matte.Id(), VehicleId: car, Verdict: fitment.Unknown,
	}, "staff", time.Now()); err != nil {
		t.Fatalf("seed unknown variant fitment: %v", err)
	}
	if _, err := fitment.Record(db, fitment.Input{
		ProductId: splitter, VariantId: gloss.Id(), VehicleId: car, Verdict: fitment.Incompatible,
		Evidence: []fitment.Evidence{{Kind: fitment.TestFitPhoto, Source: "test fit 4: gloss lip fouls the bumper"}},
	}, "staff", time.Now()); err != nil {
		t.Fatalf("seed variant fitment: %v", err)
	}
	me := shopper(org, "ada")

	whole, err := shopOps{}.fit(me, &ShopFitQuery{Vehicle: car, Product: splitter})
	if err != nil {
		t.Fatal(err)
	}
	except := map[string]bool{}
	for _, v := range whole.Part.ExceptVariants {
		except[v] = true
	}
	if whole.Part.Verdict != fitment.Verified || len(except) != 2 || !except[gloss.Id()] || !except[matte.Id()] {
		t.Errorf("the product = %+v, want verified except %s and %s", whole.Part, gloss.Id(), matte.Id())
	}
	// The fit and the list name the same exceptions.
	list, err := shopOps{}.fits(me, &ShopFitsQuery{Vehicle: car})
	if err != nil || list.Count != 1 || len(list.Parts[0].ExceptVariants) != 2 {
		t.Errorf("the list = %+v, %v, want the product with the same two exceptions", list, err)
	}
	unsure, err := shopOps{}.fit(me, &ShopFitQuery{Vehicle: car, Product: splitter, Variant: matte.Id()})
	if err != nil {
		t.Fatal(err)
	}
	if unsure.Part.Verdict != fitment.Unknown || unsure.Offerable {
		t.Errorf("the matte variant = %+v offerable %v, want unknown and not offerable", unsure.Part, unsure.Offerable)
	}
	one, err := shopOps{}.fit(me, &ShopFitQuery{Vehicle: car, Product: splitter, Variant: gloss.Id()})
	if err != nil {
		t.Fatal(err)
	}
	if one.Part.Verdict != fitment.Incompatible || one.Offerable || one.Part.Variant != gloss.Id() {
		t.Errorf("the gloss variant = %+v offerable %v, want incompatible", one.Part, one.Offerable)
	}
	if _, err := (shopOps{}).fit(me, &ShopFitQuery{Vehicle: car, Product: splitter, Variant: "another-parts-variant"}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("a variant that is not this part's: %v, want 404", err)
	}
}

// A part the merchant hides is neither offered for a car nor answered for one.
func TestAHiddenPartIsNotOfferedOrAnswered(t *testing.T) {
	boot(t)
	org := fresh("fit-h")
	db := catalogue(t, org)
	car := garageCar(t, db)
	shown := part(t, db, "shown", "On sale", 100)
	hidden := product.New(db)
	hidden.Slug, hidden.SKU, hidden.Name, hidden.Hidden = "secret", "SKU-secret", "Unreleased", true
	if err := hidden.Create(); err != nil {
		t.Fatal(err)
	}
	verdict(t, db, shown, car, fitment.Verified, "")
	verdict(t, db, hidden.Id(), car, fitment.Verified, "")
	me := shopper(org, "ada")

	got, err := shopOps{}.fits(me, &ShopFitsQuery{Vehicle: car})
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 1 || got.Parts[0].Product != shown {
		t.Errorf("offered = %+v, want only the part on sale", got.Parts)
	}
	if _, err := (shopOps{}).fit(me, &ShopFitQuery{Vehicle: car, Product: "secret"}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("a hidden part's fit: %v, want 404", err)
	}
}

func TestOnlyOfferablePartsAreListedForACar(t *testing.T) {
	boot(t)
	org := fresh("fit-b")
	db := catalogue(t, org)
	car := garageCar(t, db)
	ok := part(t, db, "ok", "Fits", 100)
	cond := part(t, db, "cond", "Fits with a condition", 100)
	bad := part(t, db, "bad", "Does not fit", 100)
	unsure := part(t, db, "unsure", "Not confirmed", 100)
	verdict(t, db, ok, car, fitment.Verified, "")
	verdict(t, db, cond, car, fitment.Conditional, "needs the aero kit")
	verdict(t, db, bad, car, fitment.Incompatible, "")
	verdict(t, db, unsure, car, fitment.Unknown, "")
	me := shopper(org, "ada")

	got, err := shopOps{}.fits(me, &ShopFitsQuery{Vehicle: car})
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, p := range got.Parts {
		listed[p.Product] = p.Verdict
	}
	if len(listed) != 2 || listed[ok] != fitment.Verified || listed[cond] != fitment.Conditional || got.Count != 2 {
		t.Errorf("offerable parts = %v, want only the verified and the conditional", listed)
	}
	withUnknown, err := shopOps{}.fits(me, &ShopFitsQuery{Vehicle: car, Unknown: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range withUnknown.Parts {
		if p.Product == bad {
			t.Error("an incompatible part was listed")
		}
	}
	if withUnknown.Count != 3 || !withUnknown.Unknown || withUnknown.Source != shopFitSource || withUnknown.AsOf == "" {
		t.Errorf("with unknown = %+v, want 3 labelled parts", withUnknown)
	}
}

func TestAnotherStoresCarOrPartIsNotThere(t *testing.T) {
	boot(t)
	mine, theirs := fresh("fit-c"), fresh("fit-d")
	db := catalogue(t, theirs)
	car := garageCar(t, db)
	splitter := part(t, db, "cf-splitter", "Carbon front splitter", 45000)
	verdict(t, db, splitter, car, fitment.Verified, "")
	catalogue(t, mine) // the caller's own store exists, so a 404 is the boundary, not a missing org
	me := shopper(mine, "ada")

	if _, err := (shopOps{}).fit(me, &ShopFitQuery{Vehicle: car, Product: splitter}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("another store's car in a fit: %v, want 404", err)
	}
	if _, err := (shopOps{}).fits(me, &ShopFitsQuery{Vehicle: car}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("another store's car in a list: %v, want 404", err)
	}
	if _, err := (shopOps{}).product(me, &ShopProductRef{ID: splitter}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("another store's part: %v, want 404", err)
	}
	// And in the store that holds it, the same calls answer.
	if got, err := (shopOps{}).fit(shopper(theirs, "ada"), &ShopFitQuery{Vehicle: car, Product: splitter}); err != nil || got.Part.Verdict != fitment.Verified {
		t.Errorf("own store's fit = %+v, %v", got, err)
	}
}

func TestAFitNeedsACarAndAPartAndACancelledCallAnswersNothing(t *testing.T) {
	boot(t)
	org := fresh("fit-e")
	db := catalogue(t, org)
	car := garageCar(t, db)
	splitter := part(t, db, "cf-splitter", "Carbon front splitter", 45000)
	me := shopper(org, "ada")
	if _, err := (shopOps{}).fit(me, &ShopFitQuery{Product: splitter}); shopStatus(err) != http.StatusBadRequest {
		t.Errorf("no vehicle: %v, want 400", err)
	}
	if _, err := (shopOps{}).fit(me, &ShopFitQuery{Vehicle: car}); shopStatus(err) != http.StatusBadRequest {
		t.Errorf("no product: %v, want 400", err)
	}
	if _, err := (shopOps{}).fits(me, &ShopFitsQuery{}); shopStatus(err) != http.StatusBadRequest {
		t.Errorf("no vehicle in a list: %v, want 400", err)
	}
	if _, err := (shopOps{}).fit(me, &ShopFitQuery{Vehicle: "no-such-car", Product: splitter}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("unknown vehicle: %v, want 404", err)
	}
	ctx, cancel := context.WithCancel(me)
	cancel()
	if _, err := (shopOps{}).fit(ctx, &ShopFitQuery{Vehicle: car, Product: splitter}); err == nil {
		t.Error("a cancelled fit answered")
	}
	if _, err := (shopOps{}).fits(ctx, &ShopFitsQuery{Vehicle: car}); err == nil {
		t.Error("a cancelled list answered")
	}
	if _, err := (shopOps{}).product(ctx, &ShopProductRef{ID: splitter}); err == nil {
		t.Error("a cancelled product read answered")
	}
}

func TestAPartIsReadFromTheCatalogueAndAHiddenOneIsNot(t *testing.T) {
	boot(t)
	org := fresh("fit-f")
	db := catalogue(t, org)
	id := part(t, db, "cf-splitter", "Carbon front splitter", 45000)
	hidden := product.New(db)
	hidden.Slug, hidden.SKU, hidden.Name, hidden.Hidden = "secret", "SKU-secret", "Unreleased", true
	if err := hidden.Create(); err != nil {
		t.Fatal(err)
	}
	me := shopper(org, "ada")

	got, err := shopOps{}.product(me, &ShopProductRef{ID: "cf-splitter"})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id || got.Name != "Carbon front splitter" || got.PriceCents != 45000 || got.Currency != "eur" || !got.Available {
		t.Errorf("product = %+v", got)
	}
	if got.Source != shopProductSource || got.AsOf == "" || got.Variants == nil {
		t.Errorf("product provenance = %+v", got)
	}
	if _, err := (shopOps{}).product(me, &ShopProductRef{ID: hidden.Id()}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("a hidden part: %v, want 404", err)
	}
	if _, err := (shopOps{}).product(me, &ShopProductRef{ID: "no-such-part"}); shopStatus(err) != http.StatusNotFound {
		t.Errorf("an unknown part: %v, want 404", err)
	}
}

func TestAHiddenProductCannotBeAddedToAShopCart(t *testing.T) {
	boot(t)
	org := fresh("fit-hidden-cart")
	db := catalogue(t, org)
	hidden := product.New(db)
	hidden.Slug, hidden.SKU, hidden.Name, hidden.Price, hidden.Currency, hidden.Hidden =
		"secret-part", "SKU-secret", "Unreleased prototype", 99000, currency.EUR, true
	if err := hidden.Create(); err != nil {
		t.Fatal(err)
	}
	hv := variant.New(db)
	hv.ProductId, hv.SKU, hv.Name, hv.Price, hv.Currency =
		hidden.Id(), "SKU-secret-v1", "Proto V1", 99000, currency.EUR
	if err := hv.Create(); err != nil {
		t.Fatal(err)
	}
	me := shopper(org, "ada")
	opened, err := shopOps{}.open(me, &ShopCartOpen{Currency: "eur"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (shopOps{}).set(me, &ShopItemSet{ID: opened.Cart.ID, Product: hidden.Id(), Quantity: 1}); shopStatus(err) != http.StatusBadRequest {
		t.Errorf("adding hidden product: %v, want 400", err)
	}
	if _, err := (shopOps{}).set(me, &ShopItemSet{ID: opened.Cart.ID, Variant: hv.Id(), Quantity: 1}); shopStatus(err) != http.StatusBadRequest {
		t.Errorf("adding variant of hidden product: %v, want 400", err)
	}
	got, err := shopOps{}.read(me, &CartRef{ID: opened.Cart.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Cart.Items) != 0 {
		t.Errorf("hidden items leaked into cart: %+v", got.Cart.Items)
	}
}
