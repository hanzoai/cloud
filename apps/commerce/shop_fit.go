// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

// WHAT FITS THE SHOPPER'S CAR, and what a part is — the catalogue half of the shopper
// surface (/v1/commerce/shop), read from the merchant's own store.
//
// A shopping agent may not guess fit. Every answer here is a verdict commerce already
// holds (github.com/hanzoai/commerce/models/fitment, recorded with evidence through
// /v1/commerce/fitment), or "unknown" when it holds none, and nothing in between:
//
//   - getShopFit is one part on one car: verified, conditional (with the conditions),
//     incompatible, or unknown. The variant's own verdict beats its product's, and a
//     product-level answer names the variants recorded not to fit. No verdict at all is
//     unknown, never "probably fits".
//   - listShopFits is every part that may be offered for one car: verified and
//     conditional, unknown only when asked for, incompatible never, and never a part
//     the store hides. It reads verdicts and nothing else; rank or search the result,
//     never the other way round.
//   - getShopProduct is one part as the catalogue holds it: name, SKU, price and
//     whether it is for sale.
//
// The car is NAMED BY THE CALLER, by its vehicle id (`GET /v1/commerce/vehicle`). The
// storefront's garage is the shopper's own first-party record, not a server row, so the
// active vehicle is what the storefront sends; there is no server garage to read.
//
// These are the MERCHANT-MODEL reads, so they open the org's own store exactly as the
// fitment routes do (commercedatastore.NewNamespaced): a verdict the merchant recorded
// is the verdict read here, and another org's vehicle or part does not resolve.

import (
	"context"
	"errors"
	"net/http"
	"strings"

	commercedatastore "hanzo.ai/commerce/datastore"
	cartmodel "hanzo.ai/commerce/models/cart"
	"hanzo.ai/commerce/models/fitment"
	"hanzo.ai/commerce/models/product"
	"hanzo.ai/commerce/models/variant"
	"hanzo.ai/commerce/models/vehicle"
	"zap-proto.io/zip"
)

// The stores the catalogue answers are read from.
const (
	shopFitSource     = "commerce.fitment"
	shopProductSource = "commerce.product"
)

// ShopFitQuery asks whether one part fits one car.
type ShopFitQuery struct {
	// Vehicle is the car's vehicle id, as /v1/commerce/vehicle lists it.
	Vehicle string `json:"vehicle"`
	// Product is the part, by its product id or URL slug.
	Product string `json:"product"`
	// Variant is one sellable variant of the part, by its id. Empty asks about the
	// product as a whole.
	Variant string `json:"variant,omitempty"`
}

// ShopFitsQuery asks which parts may be offered for one car.
type ShopFitsQuery struct {
	// Vehicle is the car's vehicle id, as /v1/commerce/vehicle lists it.
	Vehicle string `json:"vehicle"`
	// Unknown also lists parts with an unknown verdict, labelled as such. They are
	// left out unless asked for.
	Unknown bool `json:"unknown,omitempty"`
}

// ShopProductRef names one part.
type ShopProductRef struct {
	// ID is the product's id or URL slug, from the path.
	ID string `json:"id"`
}

// ShopVehicle is the car a verdict is about, as the merchant recorded it.
type ShopVehicle struct {
	// ID is the vehicle id.
	ID string `json:"id"`
	// Make is the manufacturer.
	Make string `json:"make"`
	// Model is the model name.
	Model string `json:"model"`
	// Generation is the chassis or generation code.
	Generation string `json:"generation"`
	// BodyStyle is the body, when the merchant separates by it.
	BodyStyle string `json:"bodyStyle,omitempty"`
	// Trim is the trim, when the merchant separates by it.
	Trim string `json:"trim,omitempty"`
	// BumperVariant separates cars that share a body but not a bumper.
	BumperVariant string `json:"bumperVariant,omitempty"`
	// Market is the market the car was sold in, when recorded.
	Market string `json:"market,omitempty"`
	// YearFrom is the first model year.
	YearFrom int `json:"yearFrom"`
	// YearTo is the last model year; absent means still in production.
	YearTo int `json:"yearTo,omitempty"`
}

// ShopFitRow is one part's verdict for the car.
type ShopFitRow struct {
	// Product is the part's canonical product id.
	Product string `json:"product"`
	// Variant is the variant the verdict is about; absent when it is about the product.
	Variant string `json:"variant,omitempty"`
	// Verdict is verified, conditional, incompatible or unknown.
	Verdict string `json:"verdict"`
	// Conditions say under what conditions a conditional part fits. Say them.
	Conditions string `json:"conditions,omitempty"`
	// Evidence is how many evidence items the verdict rests on.
	Evidence int `json:"evidence"`
	// ExceptVariants, on a product-level row, are the variants with a verdict of their
	// own that is not offerable: the product fits except those.
	ExceptVariants []string `json:"exceptVariants,omitempty"`
	// Fitment is the id of the fitment record that answered, to cite; absent when no
	// record did and the verdict is unknown.
	Fitment string `json:"fitment,omitempty"`
}

// ShopFit is one part's verdict for one car.
type ShopFit struct {
	// Vehicle is the car.
	Vehicle ShopVehicle `json:"vehicle"`
	// Part is the part's verdict.
	Part ShopFitRow `json:"part"`
	// Offerable is true only for a verified or conditional verdict.
	Offerable bool `json:"offerable"`
	// Source names the store the verdict was read from.
	Source string `json:"source"`
	// AsOf is when it was read, RFC3339 UTC.
	AsOf string `json:"as_of"`
}

// ShopFits is every part that may be offered for one car.
type ShopFits struct {
	// Vehicle is the car.
	Vehicle ShopVehicle `json:"vehicle"`
	// Parts are the offerable verdicts (and the unknown ones when asked for), by product id.
	Parts []ShopFitRow `json:"parts"`
	// Count is len(Parts).
	Count int `json:"count"`
	// Unknown is whether unknown verdicts were included.
	Unknown bool `json:"unknown"`
	// Source names the store the verdicts were read from.
	Source string `json:"source"`
	// AsOf is when they were read, RFC3339 UTC.
	AsOf string `json:"as_of"`
}

// ShopVariant is one sellable variant of a part.
type ShopVariant struct {
	// ID is the variant id; setShopCartItem takes it as variant.
	ID string `json:"id"`
	// SKU is the variant's stock-keeping unit.
	SKU string `json:"sku,omitempty"`
	// Name is the variant's display name.
	Name string `json:"name,omitempty"`
	// PriceCents is the variant's catalogue price in whole cents.
	PriceCents int64 `json:"priceCents"`
	// Currency is the ISO 4217 code PriceCents is in.
	Currency string `json:"currency"`
	// Available is whether the variant is for sale.
	Available bool `json:"available"`
}

// ShopProduct is one part as the catalogue holds it.
type ShopProduct struct {
	// ID is the product id; setShopCartItem takes it as product.
	ID string `json:"id"`
	// Slug is the product's URL slug.
	Slug string `json:"slug,omitempty"`
	// SKU is the product's stock-keeping unit.
	SKU string `json:"sku,omitempty"`
	// Name is the product's display name.
	Name string `json:"name"`
	// Headline is the product's one-line pitch, as the merchant wrote it.
	Headline string `json:"headline,omitempty"`
	// PriceCents is the catalogue price in whole cents, before shipping and tax.
	PriceCents int64 `json:"priceCents"`
	// Currency is the ISO 4217 code PriceCents is in.
	Currency string `json:"currency"`
	// Available is whether the product is for sale.
	Available bool `json:"available"`
	// Variants are its sellable variants, when it is sold in more than one.
	Variants []ShopVariant `json:"variants"`
	// Source names the store the product was read from.
	Source string `json:"source"`
	// AsOf is when it was read, RFC3339 UTC.
	AsOf string `json:"as_of"`
}

// Whether one part fits one car, from the verdict the merchant recorded.
//
// verdict is verified, conditional (say its conditions), incompatible, or unknown.
// Unknown means no verdict is recorded: say the fit is not confirmed, never that it
// fits. offerable is true only for verified and conditional. A variant's own verdict
// beats its product's; a product-level answer lists in exceptVariants the variants that
// do NOT fit, so say which. A vehicle or part that is not this store's (or that the
// store hides) is 404. The answer says which record answered (fitment), which store it
// was read from (source) and when (as_of).
func (shopOps) fit(ctx context.Context, in *ShopFitQuery) (*ShopFit, error) {
	const op = "shop fit"
	vehicleID, productID := strings.TrimSpace(in.Vehicle), strings.TrimSpace(in.Product)
	if vehicleID == "" || productID == "" {
		return nil, zip.ErrBadRequest(op + ": vehicle and product are required")
	}
	db, err := merchantStore(ctx, op)
	if err != nil {
		return nil, err
	}
	car, err := shopVehicle(db, vehicleID, op)
	if err != nil {
		return nil, err
	}
	p, err := offeredProduct(db, productID)
	if err != nil {
		return nil, err
	}
	variantID := strings.TrimSpace(in.Variant)
	if variantID != "" {
		if variantID, err = variantOf(db, p, variantID); err != nil {
			return nil, err
		}
	}
	fits, err := fitment.ForVehicle(db, car.ID, "")
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	rows := make([]fitment.Row, len(fits))
	for i, f := range fits {
		rows[i] = f.Row()
	}
	// The variant's own row, else the product's, else unknown with no record to cite.
	r, _ := fitment.Resolve(rows, p.Id(), variantID)
	part := shopFitRow(r)
	part.Variant = variantID // the variant asked about, whichever row answered it
	if variantID == "" && r.VariantId == "" {
		// A product-level answer carries the variants that are recorded NOT to fit,
		// exactly as the eligibility list does.
		part.ExceptVariants = exceptions(rows, p.Id())
	}
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	return &ShopFit{
		Vehicle: car, Part: part,
		Offerable: r.Verdict == fitment.Verified || r.Verdict == fitment.Conditional,
		Source:    shopFitSource, AsOf: asOf(),
	}, nil
}

// Every part that may be offered for one car, from the verdicts the merchant recorded.
//
// Verified and conditional parts are listed (a conditional one with its conditions);
// incompatible parts never are; parts with no confirmed fit only when unknown is true,
// and then labelled unknown. A part the store hides or no longer holds is not listed.
// Nothing is listed on a guess. A vehicle that is not this store's is 404. The answer
// says which store it was read from (source) and when (as_of).
func (shopOps) fits(ctx context.Context, in *ShopFitsQuery) (*ShopFits, error) {
	const op = "shop fits"
	vehicleID := strings.TrimSpace(in.Vehicle)
	if vehicleID == "" {
		return nil, zip.ErrBadRequest(op + ": vehicle is required")
	}
	db, err := merchantStore(ctx, op)
	if err != nil {
		return nil, err
	}
	car, err := shopVehicle(db, vehicleID, op)
	if err != nil {
		return nil, err
	}
	rows, err := fitment.EligibleFor(db, car.ID, in.Unknown)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	out := &ShopFits{Vehicle: car, Parts: make([]ShopFitRow, 0, len(rows)), Unknown: in.Unknown, Source: shopFitSource}
	offered := map[string]bool{}
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return nil, cancelled(err)
		}
		ok, seen := offered[r.ProductId]
		if !seen {
			_, perr := offeredProduct(db, r.ProductId)
			if perr != nil && shopStatusOf(perr) != http.StatusNotFound {
				return nil, perr
			}
			ok = perr == nil
			offered[r.ProductId] = ok
		}
		if ok {
			out.Parts = append(out.Parts, shopFitRow(r))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	out.Count = len(out.Parts)
	out.AsOf = asOf()
	return out, nil
}

// Reads one part as the store's catalogue holds it: name, SKU, price and whether it is
// for sale, with its variants.
//
// The price is the catalogue price before shipping and tax; a cart quote is what the
// lines come to. A part that is not in this store, or that the merchant hides, is 404.
// The answer says which store it was read from (source) and when (as_of).
func (shopOps) product(ctx context.Context, in *ShopProductRef) (*ShopProduct, error) {
	const op = "shop product"
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest(op + ": product is required")
	}
	db, err := merchantStore(ctx, op)
	if err != nil {
		return nil, err
	}
	p, err := offeredProduct(db, id)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	out := &ShopProduct{
		ID: p.Id(), Slug: p.Slug, SKU: p.SKU, Name: p.Name, Headline: p.Headline,
		PriceCents: int64(p.Price), Currency: string(p.Currency), Available: p.Available,
		Variants: []ShopVariant{}, Source: shopProductSource, AsOf: asOf(),
	}
	for _, v := range p.Variants {
		if v == nil {
			continue
		}
		out.Variants = append(out.Variants, ShopVariant{
			ID: v.Id(), SKU: v.SKU, Name: v.Name, PriceCents: int64(v.Price),
			Currency: string(v.Currency), Available: v.Available,
		})
	}
	return out, nil
}

// merchantStore is the caller's org's own merchant-model store: the store the fitment,
// vehicle and product routes read and write. The org is the validated principal's, and
// a read never creates one: an org commerce does not hold has no vehicles or parts.
func merchantStore(ctx context.Context, op string) (*commercedatastore.Datastore, error) {
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	org, found, err := existingOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound(op + ": this store holds no catalogue")
	}
	return commercedatastore.NewNamespaced(org.Namespaced(ctx)), nil
}

// shopVehicle reads one of the store's vehicles; any other id is 404.
func shopVehicle(db *commercedatastore.Datastore, id, op string) (ShopVehicle, error) {
	v, err := vehicle.Get(db, id)
	switch {
	case errors.Is(err, vehicle.ErrNotFound):
		return ShopVehicle{}, zip.ErrNotFound("vehicle not found")
	case err != nil:
		return ShopVehicle{}, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
	}
	return ShopVehicle{
		ID: v.Id(), Make: v.Make, Model: v.CarModel, Generation: v.Generation,
		BodyStyle: v.BodyStyle, Trim: v.Trim, BumperVariant: v.BumperVariant, Market: v.Market,
		YearFrom: v.YearFrom, YearTo: v.YearTo,
	}, nil
}

// offeredProduct is one product the store offers, by its id or slug (the model's own
// lookup). A product the store does not hold, or hides, is the same 404, so a hidden
// part cannot be probed for; a store that cannot be read is 500, never "not there".
func offeredProduct(db *commercedatastore.Datastore, id string) (*product.Product, error) {
	p := product.New(db)
	err := p.GetById(id)
	switch {
	case errors.Is(err, commercedatastore.ErrNoSuchEntity):
		return nil, zip.ErrNotFound("product not found")
	case err != nil:
		return nil, zip.Errorf(http.StatusInternalServerError, "read product: %v", err)
	case p.Hidden:
		return nil, zip.ErrNotFound("product not found")
	}
	return p, nil
}

// offeredShopItem verifies that a product or variant being added to a shopper cart
// exists and is not hidden by the merchant. Updating an existing line's quantity is
// allowed without re-querying the catalog; missing and hidden items on a new add
// return the same 400 refusal so a shopper cannot add or probe hidden catalog items.
func offeredShopItem(c *cartmodel.Cart, productID, variantID string) error {
	prod, vari := strings.TrimSpace(productID), strings.TrimSpace(variantID)
	if (prod == "" && vari == "") || (prod != "" && vari != "") {
		return nil // cartOps.set validates mutual exclusion
	}
	target := prod
	if vari != "" {
		target = vari
	}
	for _, li := range c.Items {
		if li.HasId(target) {
			return nil
		}
	}
	db := c.Datastore()
	if prod != "" {
		if _, err := offeredProduct(db, prod); err != nil {
			if shopStatusOf(err) == http.StatusNotFound {
				return zip.ErrBadRequest("set shop cart item: item is not offered")
			}
			return err
		}
		return nil
	}
	v := variant.New(db)
	err := v.GetById(vari)
	switch {
	case errors.Is(err, commercedatastore.ErrNoSuchEntity):
		return zip.ErrBadRequest("set shop cart item: item is not offered")
	case err != nil:
		return zip.Errorf(http.StatusInternalServerError, "read variant: %v", err)
	}
	if v.ProductId != "" {
		if _, err := offeredProduct(db, v.ProductId); err != nil {
			if shopStatusOf(err) == http.StatusNotFound {
				return zip.ErrBadRequest("set shop cart item: item is not offered")
			}
			return err
		}
	}
	return nil
}

// variantOf is the id of one of p's variants, named by its id: one carried on the
// product, else a variant row whose product is p. Any other id is refused, so a verdict
// is never asked about a variant of a different part.
func variantOf(db *commercedatastore.Datastore, p *product.Product, id string) (string, error) {
	for _, v := range p.Variants {
		if v != nil && v.Id() == id {
			return v.Id(), nil
		}
	}
	v := variant.New(db)
	if v.GetById(id) == nil && v.ProductId == p.Id() {
		return v.Id(), nil
	}
	return "", zip.ErrNotFound("no variant of this product with this id")
}

// exceptions are the variants of productID whose own verdict for the vehicle is not
// offerable (incompatible, or unknown: not confirmed is not a fit), as the default
// eligibility list (listShopFits without unknown) names them on the product's row.
func exceptions(rows []fitment.Row, productID string) []string {
	for _, r := range fitment.Eligible(rows, false) {
		if r.ProductId == productID && r.VariantId == "" {
			return r.ExceptVariants
		}
	}
	return nil
}

func shopFitRow(r fitment.Row) ShopFitRow {
	return ShopFitRow{
		Product: r.ProductId, Variant: r.VariantId, Verdict: r.Verdict, Conditions: r.Conditions,
		Evidence: r.Evidence, ExceptVariants: r.ExceptVariants, Fitment: r.ID,
	}
}

// shopStatusOf is the HTTP status an op's error answers, or 500 for one that names none.
func shopStatusOf(err error) int {
	var h *zip.HTTPError
	if errors.As(err, &h) {
		return h.Status
	}
	return http.StatusInternalServerError
}
