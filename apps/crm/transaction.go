// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package crm

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/lock"
	"hanzo.ai/cloud/sdk/plane"
)

// Companies is the accounts and B2B organizations collection.
const Companies = "companies"

// Canonical transaction kinds recorded against CRM customers and B2B companies.
const (
	TxOrder                = "order"
	TxPayment              = "payment"
	TxRenewal              = "renewal"
	TxReload               = "reload"
	TxRefund               = "refund"
	TxChargeback           = "chargeback"
	TxCreditGranted        = "credit_granted"
	TxCreditUsed           = "credit_used"
	TxSubscriptionStarted  = "subscription_started"
	TxSubscriptionCanceled = "subscription_canceled"
	TxSubscriptionPastDue  = "subscription_past_due"
	TxCheckoutAbandoned    = "checkout_abandoned"
)

// TransactionItem describes one purchased, refunded, or abandoned line item.
type TransactionItem struct {
	SKU         string `json:"sku,omitempty"`
	Title       string `json:"title,omitempty"`
	Category    string `json:"category,omitempty"`
	Variant     string `json:"variant,omitempty"`
	Quantity    int64  `json:"quantity,omitempty"`
	UnitCents   int64  `json:"unit_cents,omitempty"`
	AmountCents int64  `json:"amount_cents,omitempty"`
}

// Transaction is a commerce, subscription, store-credit, refund, or checkout
// event automatically synchronized into the customer and B2B company CRM records.
type Transaction struct {
	Kind          string            `json:"kind"`
	Ref           string            `json:"ref"`
	Email         string            `json:"email"`
	User          string            `json:"user,omitempty"`
	Name          string            `json:"name,omitempty"`
	Phone         string            `json:"phone,omitempty"`
	Company       string            `json:"company,omitempty"`
	CompanyID     string            `json:"company_id,omitempty"`
	Domain        string            `json:"domain,omitempty"`
	Channel       string            `json:"channel,omitempty"`
	AmountCents   int64             `json:"amount_cents,omitempty"`
	SubtotalCents int64             `json:"subtotal_cents,omitempty"`
	TaxCents      int64             `json:"tax_cents,omitempty"`
	ShippingCents int64             `json:"shipping_cents,omitempty"`
	DiscountCents int64             `json:"discount_cents,omitempty"`
	Currency      string            `json:"currency,omitempty"`
	Plan          string            `json:"plan,omitempty"`
	Interval      string            `json:"interval,omitempty"`
	Seats         int64             `json:"seats,omitempty"`
	PaymentMethod string            `json:"payment_method,omitempty"`
	Coupon        string            `json:"coupon,omitempty"`
	OrderNumber   string            `json:"order_number,omitempty"`
	Note          string            `json:"note,omitempty"`
	ExternalURL   string            `json:"external_url,omitempty"`
	Items         []TransactionItem `json:"items,omitempty"`
	Tags          []string          `json:"tags,omitempty"`
	Metafields    map[string]any    `json:"metafields,omitempty"`
	Consent       map[string]any    `json:"consent,omitempty"`
	TaxExempt     *bool             `json:"tax_exempt,omitempty"`
	PaymentTerms  string            `json:"payment_terms,omitempty"`
	PriceList     string            `json:"price_list,omitempty"`
	CreditLimit   *int64            `json:"credit_limit_cents,omitempty"`
	At            time.Time         `json:"at,omitempty"`
}

// TransactionResult summarizes the CRM state produced after processing one transaction.
type TransactionResult struct {
	PersonID   string `json:"person_id"`
	CompanyID  string `json:"company_id,omitempty"`
	ActivityID string `json:"activity_id,omitempty"`
	RFMScore   string `json:"rfm_score"`
	RFMTier    string `json:"rfm_tier"`
	Orders     int64  `json:"orders_count"`
	NetSpent   int64  `json:"net_spent_cents"`
	Duplicate  bool   `json:"duplicate,omitempty"`
}

var (
	txLock             lock.Keyed
	commerceSchemaOrgs sync.Map
)

// ResetCommerceSchemaCache clears the per-org commerce schema upgrade cache.
func ResetCommerceSchemaCache() {
	commerceSchemaOrgs.Range(func(k, _ any) bool {
		commerceSchemaOrgs.Delete(k)
		return true
	})
}

var commerceSchemaJSON = json.RawMessage(`[
	{
		"name": "people",
		"type": "base",
		"fields": [
			{"name": "orders_count", "type": "number", "label": "Orders count", "onlyInt": true, "min": 0},
			{"name": "total_spent_cents", "type": "number", "label": "Total spent (cents)", "onlyInt": true, "min": 0},
			{"name": "refunded_cents", "type": "number", "label": "Refunded (cents)", "onlyInt": true, "min": 0},
			{"name": "net_spent_cents", "type": "number", "label": "Net spent (cents)", "onlyInt": true},
			{"name": "avg_order_cents", "type": "number", "label": "Average order (cents)", "onlyInt": true, "min": 0},
			{"name": "last_order_cents", "type": "number", "label": "Last order (cents)", "onlyInt": true, "min": 0},
			{"name": "store_credit_cents", "type": "number", "label": "Store credit (cents)", "onlyInt": true, "min": 0},
			{"name": "currency", "type": "text", "label": "Currency", "max": 12},
			{"name": "first_order_at", "type": "date", "label": "First order at"},
			{"name": "last_order_at", "type": "date", "label": "Last order at"},
			{"name": "last_order_id", "type": "text", "label": "Last order ref", "max": 255},
			{"name": "rfm_score", "type": "text", "label": "RFM score", "max": 16},
			{
				"name": "rfm_tier",
				"type": "select",
				"label": "RFM tier",
				"maxSelect": 1,
				"values": ["champions", "loyal", "potential_loyalist", "recent", "promising", "at_risk", "cant_lose", "hibernating", "lost", "prospect"],
				"options": [
					{"value": "champions", "label": "Champions", "color": "green", "position": 0},
					{"value": "loyal", "label": "Loyal", "color": "turquoise", "position": 1},
					{"value": "potential_loyalist", "label": "Potential loyalist", "color": "sky", "position": 2},
					{"value": "recent", "label": "Recent", "color": "blue", "position": 3},
					{"value": "promising", "label": "Promising", "color": "purple", "position": 4},
					{"value": "at_risk", "label": "At risk", "color": "orange", "position": 5},
					{"value": "cant_lose", "label": "Can't lose", "color": "red", "position": 6},
					{"value": "hibernating", "label": "Hibernating", "color": "yellow", "position": 7},
					{"value": "lost", "label": "Lost", "color": "gray", "position": 8},
					{"value": "prospect", "label": "Prospect", "color": "gray", "position": 9}
				]
			},
			{"name": "tax_exempt", "type": "bool", "label": "Tax exempt"},
			{"name": "metafields", "type": "json", "label": "Metafields", "maxSize": 262144}
		]
	},
	{
		"name": "companies",
		"type": "base",
		"fields": [
			{"name": "orders_count", "type": "number", "label": "Orders count", "onlyInt": true, "min": 0},
			{"name": "total_spent_cents", "type": "number", "label": "Total spent (cents)", "onlyInt": true, "min": 0},
			{"name": "net_spent_cents", "type": "number", "label": "Net spent (cents)", "onlyInt": true},
			{"name": "currency", "type": "text", "label": "Currency", "max": 12},
			{"name": "last_order_at", "type": "date", "label": "Last order at"},
			{
				"name": "payment_terms",
				"type": "select",
				"label": "Payment terms",
				"maxSelect": 1,
				"values": ["due_on_receipt", "net_15", "net_30", "net_60", "net_90"],
				"options": [
					{"value": "due_on_receipt", "label": "Due on receipt", "color": "gray", "position": 0},
					{"value": "net_15", "label": "Net 15", "color": "sky", "position": 1},
					{"value": "net_30", "label": "Net 30", "color": "blue", "position": 2},
					{"value": "net_60", "label": "Net 60", "color": "purple", "position": 3},
					{"value": "net_90", "label": "Net 90", "color": "orange", "position": 4}
				]
			},
			{"name": "price_list", "type": "text", "label": "Price list", "max": 120},
			{"name": "credit_limit_cents", "type": "number", "label": "Credit limit (cents)", "onlyInt": true, "min": 0},
			{"name": "tax_exempt", "type": "bool", "label": "Tax exempt"},
			{"name": "metafields", "type": "json", "label": "Metafields", "maxSize": 262144},
			{"name": "locations", "type": "json", "label": "Locations", "maxSize": 131072}
		]
	}
]`)

func importCommerceSchema(ctx context.Context, org string) error {
	if _, err := importFn(plane.For(ctx, org), &client.BaseImportIn{Collections: commerceSchemaJSON}); err != nil {
		return err
	}
	commerceSchemaOrgs.Store(org, true)
	return nil
}

func ensureCommerceSchema(ctx context.Context, org string, held map[string]any) error {
	if held != nil {
		if _, ok := held["orders_count"]; ok {
			commerceSchemaOrgs.Store(org, true)
			return nil
		}
		return importCommerceSchema(ctx, org)
	}
	if _, ok := commerceSchemaOrgs.Load(org); ok {
		return nil
	}
	return importCommerceSchema(ctx, org)
}

// ComputeRFM scores a customer across Recency (1-5), Frequency (1-5), and Monetary (1-5)
// and classifies them into Shopify-compatible RFM lifecycle tiers.
func ComputeRFM(now, lastOrder time.Time, ordersCount, netSpentCents int64) (score, tier string, recencyDays int) {
	if ordersCount <= 0 || lastOrder.IsZero() {
		return "", "prospect", -1
	}
	if now.Before(lastOrder) {
		now = lastOrder
	}
	days := int(now.Sub(lastOrder).Hours() / 24)
	if days < 0 {
		days = 0
	}

	var r int
	switch {
	case days <= 14:
		r = 5
	case days <= 30:
		r = 4
	case days <= 90:
		r = 3
	case days <= 180:
		r = 2
	default:
		r = 1
	}

	var f int
	switch {
	case ordersCount >= 10:
		f = 5
	case ordersCount >= 5:
		f = 4
	case ordersCount >= 3:
		f = 3
	case ordersCount >= 2:
		f = 2
	default:
		f = 1
	}

	var m int
	switch {
	case netSpentCents >= 100_000:
		m = 5
	case netSpentCents >= 50_000:
		m = 4
	case netSpentCents >= 15_000:
		m = 3
	case netSpentCents >= 5_000:
		m = 2
	default:
		m = 1
	}

	score = fmt.Sprintf("%d%d%d", r, f, m)
	switch {
	case r >= 4 && f >= 4 && m >= 4:
		tier = "champions"
	case r >= 3 && f >= 3 && m >= 3:
		tier = "loyal"
	case r <= 2 && f >= 4 && m >= 4:
		tier = "cant_lose"
	case r >= 4 && f >= 2:
		tier = "potential_loyalist"
	case r >= 4 && f == 1:
		tier = "recent"
	case r == 3 && f <= 2:
		tier = "promising"
	case r == 2 && f >= 2:
		tier = "at_risk"
	case r == 2:
		tier = "hibernating"
	case f >= 2 && m >= 3:
		tier = "at_risk"
	default:
		tier = "lost"
	}
	return score, tier, days
}

// RecordTransaction records an idempotent customer commerce, subscription, refund,
// store-credit, or abandoned-checkout event into org's CRM. It automatically updates
// lifetime spend, order count, average order value, store credit, RFM tier/score, tags,
// consent, metafields, B2B company totals, open sales opportunities, and timeline history.
//
// Like [Customer], it never installs CRM into an organization whose Base has no CRM module.
func RecordTransaction(ctx context.Context, org string, tx Transaction, at time.Time) (TransactionResult, error) {
	addr := strings.ToLower(strings.TrimSpace(tx.Email))
	if addr == "" {
		return TransactionResult{}, errors.New("crm: transaction email is required")
	}
	pid, err := PersonOf(ctx, org, addr)
	if err != nil {
		return TransactionResult{}, err
	}
	if pid == "" {
		pid = personID(addr)
	}

	release, err := txLock.Across(ctx, nil, "tx:"+org+":"+pid)
	if err != nil {
		return TransactionResult{}, fmt.Errorf("crm: lock person %s: %w", pid, err)
	}
	defer release()

	held, err := get(ctx, org, People, pid)
	if err != nil {
		return TransactionResult{}, err
	}
	if err := ensureCommerceSchema(ctx, org, held); err != nil {
		return TransactionResult{}, err
	}

	now := time.Now().UTC()
	eventAt := tx.At
	if eventAt.IsZero() {
		eventAt = at
	}
	if eventAt.IsZero() {
		eventAt = now
	} else {
		eventAt = eventAt.UTC()
	}

	kind := normalizeTxKind(tx.Kind)
	ref := strings.TrimSpace(tx.Ref)
	sourceID := ""
	if ref != "" {
		sourceID = txSourceID(kind, ref)
		existing, err := formOf(ctx, org, sourceID)
		if err != nil {
			return TransactionResult{}, err
		}
		if existing != nil {
			return TransactionResult{
				PersonID:   pid,
				CompanyID:  text(held, "company"),
				ActivityID: text(existing, "id"),
				RFMScore:   text(held, "rfm_score"),
				RFMTier:    text(held, "rfm_tier"),
				Orders:     int64Val(held["orders_count"]),
				NetSpent:   int64Val(held["net_spent_cents"]),
				Duplicate:  true,
			}, nil
		}
	} else {
		ref = fmt.Sprintf("%s-%d", kind, eventAt.UnixNano())
		sourceID = txSourceID(kind, ref)
	}

	ordersCount := int64Val(held["orders_count"])
	totalSpent := int64Val(held["total_spent_cents"])
	refunded := int64Val(held["refunded_cents"])
	lastOrderCents := int64Val(held["last_order_cents"])
	storeCredit := int64Val(held["store_credit_cents"])
	firstOrderAt := parseStamp(held["first_order_at"])
	lastOrderAt := parseStamp(held["last_order_at"])
	lastOrderID := text(held, "last_order_id")
	currency := strings.ToUpper(cmp.Or(strings.TrimSpace(tx.Currency), text(held, "currency"), "USD"))

	extraTags := slices.Clone(tx.Tags)
	metaUpdates := maps.Clone(tx.Metafields)
	if metaUpdates == nil {
		metaUpdates = map[string]any{}
	}
	if tx.User != "" {
		metaUpdates["commerce_user"] = tx.User
	}
	if tx.Plan != "" {
		metaUpdates["last_plan"] = tx.Plan
	}
	if tx.Coupon != "" {
		metaUpdates["last_coupon"] = tx.Coupon
	}

	amt := max(tx.AmountCents, 0)
	paidOrder := isPaidTxKind(kind)

	switch kind {
	case TxOrder, TxPayment, TxRenewal, TxReload, TxSubscriptionStarted:
		if amt > 0 || kind != TxSubscriptionStarted {
			ordersCount++
			totalSpent += amt
			lastOrderCents = amt
			if firstOrderAt.IsZero() || eventAt.Before(firstOrderAt) {
				firstOrderAt = eventAt
			}
			if lastOrderAt.IsZero() || !eventAt.Before(lastOrderAt) {
				lastOrderAt = eventAt
				lastOrderID = ref
			}
		}
		if kind == TxSubscriptionStarted || tx.Plan != "" {
			metaUpdates["subscription_status"] = "active"
			if tx.Interval != "" {
				metaUpdates["billing_interval"] = tx.Interval
			}
		}
	case TxRefund, TxChargeback:
		refunded += amt
		if kind == TxChargeback {
			extraTags = append(extraTags, "chargeback")
		}
	case TxCreditGranted:
		storeCredit += amt
	case TxCreditUsed:
		storeCredit = max(storeCredit-amt, 0)
	case TxSubscriptionCanceled:
		extraTags = append(extraTags, "subscription-canceled")
		metaUpdates["subscription_status"] = "canceled"
		metaUpdates["subscription_canceled_at"] = stamp(eventAt)
	case TxSubscriptionPastDue:
		extraTags = append(extraTags, "past-due")
		metaUpdates["subscription_status"] = "past_due"
	case TxCheckoutAbandoned:
		extraTags = append(extraTags, "abandoned-checkout")
		metaUpdates["abandoned_checkout_at"] = stamp(eventAt)
		if amt > 0 {
			metaUpdates["abandoned_checkout_cents"] = amt
		}
	}

	netSpent := totalSpent - refunded
	var avgOrder int64
	if ordersCount > 0 && netSpent > 0 {
		avgOrder = netSpent / ordersCount
	}
	evalNow := now
	if eventAt.After(evalNow) {
		evalNow = eventAt
	}
	rfmScore, rfmTier, _ := ComputeRFM(evalNow, lastOrderAt, ordersCount, netSpent)
	if ordersCount > 1 && paidOrder {
		extraTags = append(extraTags, "repeat-buyer")
	}
	if rfmTier == "champions" {
		extraTags = append(extraTags, "vip")
	}

	change := map[string]any{
		"id":                 pid,
		"orders_count":       ordersCount,
		"total_spent_cents":  totalSpent,
		"refunded_cents":     refunded,
		"net_spent_cents":    netSpent,
		"avg_order_cents":    avgOrder,
		"last_order_cents":   lastOrderCents,
		"store_credit_cents": storeCredit,
		"currency":           currency,
		"rfm_score":          rfmScore,
		"rfm_tier":           rfmTier,
	}
	if !firstOrderAt.IsZero() {
		change["first_order_at"] = stamp(firstOrderAt)
	}
	if !lastOrderAt.IsZero() {
		change["last_order_at"] = stamp(lastOrderAt)
	}
	if lastOrderID != "" {
		change["last_order_id"] = lastOrderID
	}

	channel := cmp.Or(strings.TrimSpace(tx.Channel), "commerce")
	if held == nil {
		change["emails"] = email(addr)
		change["source"] = channel
		if paidOrder {
			change["lifecycle"] = "customer"
			change["type"] = "customer"
		} else {
			change["lifecycle"] = "lead"
			change["type"] = "prospect"
		}
	} else if paidOrder {
		change["lifecycle"] = "customer"
		if t := text(held, "type"); t == "" || t == "prospect" {
			change["type"] = "customer"
		}
	}

	if full := strings.TrimSpace(tx.Name); full != "" && empty(held["name"]) {
		change["name"] = name(full)
	}
	if ph := strings.TrimSpace(tx.Phone); ph != "" && empty(held["phones"]) {
		change["phones"] = map[string]any{"primaryPhoneNumber": ph}
	}
	if tx.TaxExempt != nil {
		change["tax_exempt"] = *tx.TaxExempt
	}
	if mergedTags := mergeTags(held["tags"], extraTags); len(mergedTags) > 0 {
		change["tags"] = mergedTags
	}
	if mergedMeta := mergeJSONMap(held["metafields"], metaUpdates, false); len(mergedMeta) > 0 {
		change["metafields"] = mergedMeta
	}
	if len(tx.Consent) > 0 {
		change["consent"] = mergeJSONMap(held["consent"], tx.Consent, true)
	}

	compID, err := syncTransactionCompany(ctx, org, tx, held, kind, amt, currency, eventAt)
	if err != nil {
		return TransactionResult{}, err
	}
	if compID != "" && empty(held["company"]) {
		change["company"] = compID
	}

	if err := upsert(ctx, org, "application", People, "", change); err != nil {
		return TransactionResult{}, err
	}

	if paidOrder && amt > 0 {
		promoteOpenSalesDeals(ctx, org, pid, amt, currency)
	}

	actData := map[string]any{
		"tx_kind":        kind,
		"ref":            ref,
		"amount_cents":   amt,
		"currency":       currency,
		"orders_count":   ordersCount,
		"net_spent_cents": netSpent,
		"rfm_tier":       rfmTier,
		"rfm_score":      rfmScore,
	}
	if tx.SubtotalCents != 0 {
		actData["subtotal_cents"] = tx.SubtotalCents
	}
	if tx.TaxCents != 0 {
		actData["tax_cents"] = tx.TaxCents
	}
	if tx.ShippingCents != 0 {
		actData["shipping_cents"] = tx.ShippingCents
	}
	if tx.DiscountCents != 0 {
		actData["discount_cents"] = tx.DiscountCents
	}
	if tx.User != "" {
		actData["user"] = tx.User
	}
	if tx.Plan != "" {
		actData["plan"] = tx.Plan
	}
	if tx.Interval != "" {
		actData["interval"] = tx.Interval
	}
	if tx.Seats > 0 {
		actData["seats"] = tx.Seats
	}
	if tx.Coupon != "" {
		actData["coupon"] = tx.Coupon
	}
	if tx.PaymentMethod != "" {
		actData["payment_method"] = tx.PaymentMethod
	}
	if tx.OrderNumber != "" {
		actData["order_number"] = tx.OrderNumber
	}
	if tx.ExternalURL != "" {
		actData["external_url"] = tx.ExternalURL
	}
	if len(tx.Items) > 0 {
		actData["items"] = tx.Items
	}

	dir := "in"
	if kind == TxRefund || kind == TxChargeback || kind == TxCreditGranted {
		dir = "out"
	}
	subject, snippetText := txActivitySummary(kind, tx, amt, currency)
	act := map[string]any{
		"source_id": sourceID,
		"kind":      "order",
		"direction": dir,
		"channel":   channel,
		"subject":   subject,
		"snippet":   snippetText,
		"body":      paragraphs(cmp.Or(strings.TrimSpace(tx.Note), snippetText)),
		"at":        stamp(eventAt),
		"person":    pid,
		"data":      actData,
	}
	if compID != "" {
		act["company"] = compID
	}
	if err := form(ctx, org, "application", act); err != nil {
		return TransactionResult{}, err
	}

	var actID string
	if recorded, err := formOf(ctx, org, sourceID); err == nil && recorded != nil {
		actID = text(recorded, "id")
	}

	effectiveComp := compID
	if effectiveComp == "" {
		effectiveComp = text(held, "company")
	}
	return TransactionResult{
		PersonID:   pid,
		CompanyID:  effectiveComp,
		ActivityID: actID,
		RFMScore:   rfmScore,
		RFMTier:    rfmTier,
		Orders:     ordersCount,
		NetSpent:   netSpent,
	}, nil
}

func syncTransactionCompany(ctx context.Context, org string, tx Transaction, heldPerson map[string]any, kind string, amt int64, currency string, eventAt time.Time) (string, error) {
	existingLink := text(heldPerson, "company")
	explicitID := strings.TrimSpace(tx.CompanyID)
	cname := strings.TrimSpace(tx.Company)
	dom := normalizeDomain(tx.Domain)

	if existingLink == "" && explicitID == "" && cname == "" && dom == "" {
		return "", nil
	}

	compID := cmp.Or(explicitID, existingLink)
	var heldComp map[string]any
	if compID != "" {
		var err error
		heldComp, err = get(ctx, org, Companies, compID)
		if err != nil {
			return "", err
		}
	} else {
		foundID, foundRec := findCompanyByNameOrDomain(ctx, org, cname, dom)
		if foundID != "" {
			compID = foundID
			heldComp = foundRec
		} else {
			compID = companyID(cname, dom)
			var err error
			heldComp, err = get(ctx, org, Companies, compID)
			if err != nil {
				return "", err
			}
		}
	}

	compOrders := int64Val(heldComp["orders_count"])
	compTotal := int64Val(heldComp["total_spent_cents"])
	compNet := int64Val(heldComp["net_spent_cents"])
	compLastAt := parseStamp(heldComp["last_order_at"])

	switch kind {
	case TxOrder, TxPayment, TxRenewal, TxReload, TxSubscriptionStarted:
		if amt > 0 || kind != TxSubscriptionStarted {
			compOrders++
			compTotal += amt
			compNet += amt
			if compLastAt.IsZero() || !eventAt.Before(compLastAt) {
				compLastAt = eventAt
			}
		}
	case TxRefund, TxChargeback:
		compNet -= amt
	}

	compPatch := map[string]any{
		"id":                compID,
		"orders_count":      compOrders,
		"total_spent_cents": compTotal,
		"net_spent_cents":   compNet,
		"currency":          cmp.Or(currency, text(heldComp, "currency"), "USD"),
	}
	if !compLastAt.IsZero() {
		compPatch["last_order_at"] = stamp(compLastAt)
	}
	if heldComp == nil {
		compPatch["name"] = cmp.Or(cname, dom, compID)
		if dom != "" {
			compPatch["domain"] = link(dom, cname)
		}
		if isPaidTxKind(kind) {
			compPatch["type"] = "customer"
		} else {
			compPatch["type"] = "prospect"
		}
	} else if isPaidTxKind(kind) && (text(heldComp, "type") == "" || text(heldComp, "type") == "prospect") {
		compPatch["type"] = "customer"
	}
	if tx.PaymentTerms != "" {
		compPatch["payment_terms"] = tx.PaymentTerms
	}
	if tx.PriceList != "" {
		compPatch["price_list"] = tx.PriceList
	}
	if tx.CreditLimit != nil {
		compPatch["credit_limit_cents"] = *tx.CreditLimit
	}
	if tx.TaxExempt != nil {
		compPatch["tax_exempt"] = *tx.TaxExempt
	}
	if len(tx.Metafields) > 0 {
		if merged := mergeJSONMap(heldComp["metafields"], tx.Metafields, false); len(merged) > 0 {
			compPatch["metafields"] = merged
		}
	}

	if err := upsert(ctx, org, "application", Companies, "", compPatch); err != nil {
		return "", err
	}
	return compID, nil
}

func findCompanyByNameOrDomain(ctx context.Context, org, nameStr, domain string) (string, map[string]any) {
	if domain != "" {
		page, err := listFn(plane.For(ctx, org), &client.BaseListIn{
			Collection: Companies, PerPage: 1, SkipTotal: true,
			Filter: fmt.Sprintf(`domain.primaryLinkUrl ~ %q`, domain),
		})
		if err == nil && len(page.Items) > 0 {
			var r map[string]any
			if json.Unmarshal(page.Items[0], &r) == nil {
				return text(r, "id"), r
			}
		}
	}
	if nameStr != "" {
		page, err := listFn(plane.For(ctx, org), &client.BaseListIn{
			Collection: Companies, PerPage: 1, SkipTotal: true,
			Filter: fmt.Sprintf(`name = %q`, nameStr),
		})
		if err == nil && len(page.Items) > 0 {
			var r map[string]any
			if json.Unmarshal(page.Items[0], &r) == nil {
				return text(r, "id"), r
			}
		}
	}
	return "", nil
}

func promoteOpenSalesDeals(ctx context.Context, org, personID string, amountCents int64, currency string) {
	page, err := listFn(plane.For(ctx, org), &client.BaseListIn{
		Collection: Opportunities, PerPage: 20, SkipTotal: true,
		Filter: fmt.Sprintf(`contact = %q && pipeline = "sales"`, personID),
	})
	if err != nil {
		return
	}
	for _, raw := range page.Items {
		var opp map[string]any
		if json.Unmarshal(raw, &opp) != nil {
			continue
		}
		stage := text(opp, "stage")
		switch stage {
		case "new", "screening", "meeting", "proposal":
		default:
			continue
		}
		patch := map[string]any{
			"id":    text(opp, "id"),
			"stage": "customer",
		}
		if empty(opp["amount"]) && amountCents > 0 {
			patch["amount"] = map[string]any{
				"amountMicros": amountCents * 10_000,
				"currencyCode": cmp.Or(currency, "USD"),
			}
		}
		_ = upsert(ctx, org, "application", Opportunities, "", patch)
	}
}

func companyID(nameStr, domain string) string {
	key := strings.ToLower(strings.TrimSpace(domain))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(nameStr))
	}
	return recordID("company", key)
}

func normalizeDomain(raw string) string {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			raw = u.Host
		}
	}
	raw, _, _ = strings.Cut(raw, "/")
	return strings.TrimPrefix(raw, "www.")
}

func normalizeTxKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case TxOrder, TxPayment, TxRenewal, TxReload, TxRefund, TxChargeback,
		TxCreditGranted, TxCreditUsed, TxSubscriptionStarted,
		TxSubscriptionCanceled, TxSubscriptionPastDue, TxCheckoutAbandoned:
		return strings.ToLower(strings.TrimSpace(kind))
	default:
		return TxOrder
	}
}

func isPaidTxKind(kind string) bool {
	switch kind {
	case TxOrder, TxPayment, TxRenewal, TxReload, TxSubscriptionStarted:
		return true
	}
	return false
}

func txSourceID(kind, ref string) string {
	raw := "tx:" + kind + ":" + ref
	if len(raw) <= 240 {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "tx:" + kind + ":" + hex.EncodeToString(sum[:16])
}

func txActivitySummary(kind string, tx Transaction, amt int64, currency string) (subject, desc string) {
	money := fmt.Sprintf("%.2f %s", float64(amt)/100, currency)
	orderTag := cmp.Or(tx.OrderNumber, tx.Ref)
	switch kind {
	case TxOrder:
		subject = "Order " + orderTag
	case TxPayment:
		subject = "Payment " + orderTag
	case TxRenewal:
		subject = "Subscription renewal " + orderTag
	case TxReload:
		subject = "Balance auto-reload " + orderTag
	case TxRefund:
		subject = "Refund " + orderTag
	case TxChargeback:
		subject = "Chargeback " + orderTag
	case TxCreditGranted:
		subject = "Store credit granted"
	case TxCreditUsed:
		subject = "Store credit redeemed"
	case TxSubscriptionStarted:
		subject = "Subscription started: " + cmp.Or(tx.Plan, orderTag)
	case TxSubscriptionCanceled:
		subject = "Subscription canceled: " + cmp.Or(tx.Plan, orderTag)
	case TxSubscriptionPastDue:
		subject = "Subscription past due: " + cmp.Or(tx.Plan, orderTag)
	case TxCheckoutAbandoned:
		subject = "Abandoned checkout " + orderTag
	default:
		subject = "Transaction " + orderTag
	}
	var parts []string
	if amt > 0 {
		parts = append(parts, money)
	}
	if tx.Plan != "" {
		parts = append(parts, "plan "+tx.Plan)
	}
	if tx.Coupon != "" {
		parts = append(parts, "coupon "+tx.Coupon)
	}
	if len(tx.Items) > 0 {
		parts = append(parts, fmt.Sprintf("%d item(s)", len(tx.Items)))
	}
	desc = strings.Join(parts, " · ")
	if desc == "" {
		desc = subject
	}
	return subject, desc
}

func int64Val(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	}
	return 0
}

func parseStamp(v any) time.Time {
	s, _ := v.(string)
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.000Z",
		"2006-01-02 15:04:05Z",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func mergeTags(existing any, add []string) []string {
	seen := map[string]struct{}{}
	var out []string
	push := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" {
			return
		}
		k := strings.ToLower(t)
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		out = append(out, t)
	}
	switch arr := existing.(type) {
	case []string:
		for _, s := range arr {
			push(s)
		}
	case []any:
		for _, raw := range arr {
			if s, ok := raw.(string); ok {
				push(s)
			}
		}
	}
	for _, s := range add {
		push(s)
	}
	return out
}

func mergeJSONMap(existing any, add map[string]any, mergeChildMaps bool) map[string]any {
	out := map[string]any{}
	if prev, ok := existing.(map[string]any); ok {
		maps.Copy(out, prev)
	}
	for k, v := range add {
		if v == nil {
			continue
		}
		if mergeChildMaps {
			if subAdd, ok := v.(map[string]any); ok {
				if subPrev, ok := out[k].(map[string]any); ok {
					merged := maps.Clone(subPrev)
					maps.Copy(merged, subAdd)
					out[k] = merged
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}
