// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hanzoai/commerce/agentic/seller"
	"github.com/hanzoai/commerce/agentic/ucp"
	"github.com/hanzoai/commerce/checkout"
	"github.com/hanzoai/commerce/checkout/retail"
	"github.com/hanzoai/commerce/models/organization"
	"github.com/hanzoai/commerce/payment/processor"
	commercesecrets "github.com/hanzoai/commerce/secrets"
)

func TestRetailErrorStatusCoversSentinels(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{retail.ErrNotFound, http.StatusNotFound},
		{fmt.Errorf("wrapped: %w", retail.ErrOutOfStock), http.StatusConflict},
		{retail.ErrPriceChanged, http.StatusConflict},
		{retail.ErrKeyReused, http.StatusConflict},
		{retail.ErrInProgress, http.StatusConflict},
		{retail.ErrNotPaid, http.StatusConflict},
		{retail.ErrOverFulfil, http.StatusConflict},
		{retail.ErrRefundCap, http.StatusConflict},
		{retail.ErrConflict, http.StatusConflict},
		{retail.ErrPaymentDeclined, http.StatusPaymentRequired},
		{retail.ErrPaymentActionRequired, http.StatusPaymentRequired},
		{retail.ErrCaptureRefused, http.StatusPaymentRequired},
		{retail.ErrRefundDeclined, http.StatusPaymentRequired},
		{retail.ErrInvalid, http.StatusBadRequest},
		{retail.ErrNoMarket, http.StatusBadRequest},
		{retail.ErrNoCurrency, http.StatusBadRequest},
		{retail.ErrNoPrice, http.StatusBadRequest},
		{retail.ErrVariantUnavailable, http.StatusBadRequest},
		{retail.ErrNotStocked, http.StatusBadRequest},
		{retail.ErrNoTaxRegion, http.StatusBadRequest},
		{retail.ErrShippingUnavailable, http.StatusBadRequest},
		{retail.ErrPromotion, http.StatusBadRequest},
		{retail.ErrProcessorNotOffered, http.StatusBadRequest},
		{fmt.Errorf("%w: EUR", processor.ErrCurrencyNotSupported), http.StatusBadRequest},
		{retail.ErrPaymentUnknown, http.StatusBadGateway},
		{errors.New("unexpected store failure"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		if got := retailErrorStatus(tc.err); got != tc.want {
			t.Errorf("retailErrorStatus(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

func TestParseSellerHostsValidatesAndResolvesCanonicalHosts(t *testing.T) {
	for name, bad := range map[string]map[string]string{
		"empty":          nil,
		"uppercase host": {"CarbonDistrict.ie": "carbon"},
		"with port":      {"carbondistrict.ie:443": "carbon"},
		"with scheme":    {"https://carbondistrict.ie": "carbon"},
		"empty org":      {"carbondistrict.ie": "   "},
		"slash in org":   {"carbondistrict.ie": "carbon/sub"},
	} {
		if _, err := parseSellerHosts(bad); err == nil {
			t.Errorf("%s: parseSellerHosts(%v) succeeded, want validation error", name, bad)
		}
	}

	// Mount a real surfaceApp so currentEmbedded() is live, then stub resolveExistingSeller.
	_ = surfaceApp(t)
	prev := resolveExistingSeller
	resolveExistingSeller = func(_ context.Context, slug string) (*organization.Organization, error) {
		if slug == "carbon" {
			return &organization.Organization{Name: "carbon"}, nil
		}
		return nil, seller.ErrUnknownHost
	}
	t.Cleanup(func() { resolveExistingSeller = prev })

	resolve, err := parseSellerHosts(map[string]string{
		"carbondistrict.ie":     "carbon",
		"www.carbondistrict.ie": "carbon",
	})
	if err != nil {
		t.Fatalf("parseSellerHosts: %v", err)
	}

	org, err := resolve(context.Background(), "CarbonDistrict.ie:443")
	if err != nil || org == nil || org.Name != "carbon" {
		t.Fatalf("resolve(CarbonDistrict.ie:443) = (%v, %v), want org carbon", org, err)
	}
	if _, err := resolve(context.Background(), "unverified.example.com"); !errors.Is(err, seller.ErrUnknownHost) {
		t.Fatalf("resolve(unverified) = %v, want ErrUnknownHost", err)
	}
}

func TestAgenticRetailModeValidation(t *testing.T) {
	ctx := context.Background()
	kms := testKMS{testKeyRef: testSigningKey(t)}
	nop := func(error) {}
	fault := func(string, error) {}

	// Billing mode refuses retail-only fields so a half-configured file fails closed.
	if _, err := newUCP(ctx, ucpConfig(t, func(m map[string]any) {
		m["sellers"] = map[string]string{"carbondistrict.ie": "carbon"}
	}), kms, ucp.Idempotency{}, fault); err == nil {
		t.Error("billing-mode UCP accepted sellers without mode=\"retail\"")
	}
	if _, err := newACP(acpConfig(t, func(m map[string]any) {
		m["markets"] = []string{"eur"}
	}), nil, testLedger{}, nop); err == nil {
		t.Error("billing-mode ACP accepted markets without mode=\"retail\"")
	}

	// Retail mode requires sellers (and markets on ACP, and forbids continue on UCP).
	if _, err := newUCP(ctx, ucpConfig(t, func(m map[string]any) {
		m["mode"] = "retail"
	}), kms, ucp.Idempotency{}, fault); err == nil {
		t.Error("retail-mode UCP accepted missing sellers")
	}
	if _, err := newUCP(ctx, ucpConfig(t, func(m map[string]any) {
		m["mode"] = "retail"
		m["sellers"] = map[string]string{"carbondistrict.ie": "carbon"}
		m["continue"] = "https://carbondistrict.ie/checkout/{id}"
	}), kms, ucp.Idempotency{}, fault); err == nil {
		t.Error("retail-mode UCP accepted continue URL")
	}
	if _, err := newACP(acpConfig(t, func(m map[string]any) {
		m["mode"] = "retail"
		m["sellers"] = map[string]string{"carbondistrict.ie": "carbon"}
		m["markets"] = []string{"EUR"}
	}), nil, testLedger{}, nop); err == nil || !strings.Contains(err.Error(), "lowercase") {
		t.Errorf("retail-mode ACP with uppercase EUR = %v, want lowercase validation error", err)
	}

	// Valid retail configs construct ucp.Retail and acp.Retail cleanly.
	if _, err := newUCP(ctx, ucpConfig(t, func(m map[string]any) {
		m["mode"] = "retail"
		m["sellers"] = map[string]string{"carbondistrict.ie": "carbon"}
	}), kms, ucp.Idempotency{}, fault); err != nil {
		t.Fatalf("valid retail UCP config refused: %v", err)
	}
	if _, err := newACP(acpConfig(t, func(m map[string]any) {
		m["mode"] = "retail"
		m["sellers"] = map[string]string{"carbondistrict.ie": "carbon"}
		m["markets"] = []string{"eur", "gbp"}
	}), nil, testLedger{}, nop); err != nil {
		t.Fatalf("valid retail ACP config refused: %v", err)
	}
}

func TestDefaultRetailProcessorsNeverLeaksDeploymentCredentialsToMerchantOrg(t *testing.T) {
	t.Cleanup(processor.EnvSeed{
		"STRIPE_TEST_SECRET_KEY":      "sk_test_deployment_key_only",
		"STRIPE_TEST_PUBLISHABLE_KEY": "pk_test_deployment_key_only",
		"SQUARE_ENVIRONMENT":          "sandbox",
		"SQUARE_SANDBOX_ACCESS_TOKEN": "sq_deployment_sandbox_token",
		"SQUARE_SANDBOX_LOCATION_ID":  "L_DEPLOYMENT",
	}.Apply())

	// Positive control: the deployment's default brand org resolves deployment Stripe.
	brand := &organization.Organization{Name: checkout.DefaultBrandSlug(), Live: false}
	if got := retailProcessorForOrg(context.Background(), brand); got == nil || got.Type() != processor.Stripe {
		t.Fatalf("default brand resolved %v, want deployment stripe processor", got)
	}

	// Non-brand merchant without own KMS keys must NOT inherit deployment Stripe or Square.
	carbon := &organization.Organization{Name: "carbon", Live: false}
	if got := retailProcessorForOrg(context.Background(), carbon); got != nil {
		t.Fatalf("merchant org carbon without own KMS keys resolved deployment processor %v, want nil", got.Type())
	}

	// Non-brand merchant WITH own KMS Stripe key hydrates even when CallerOf(ctx).Org == "" (UCP/ACP).
	prevSecrets := commercesecrets.Get()
	commercesecrets.Set(hostSecrets(testKMS{
		"orgs/carbon/stripe/STRIPE_TEST_ACCESS_TOKEN": []byte("sk_test_carbon_merchant_own"),
	}))
	t.Cleanup(func() { commercesecrets.Set(prevSecrets) })

	if got := retailProcessorForOrg(context.Background(), &organization.Organization{Name: "carbon", Live: false}); got == nil || got.Type() != processor.Stripe {
		t.Fatalf("merchant org carbon with own KMS key resolved %v, want stripe", got)
	}
}
