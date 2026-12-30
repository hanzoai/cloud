package commerce

import (
	"context"
	"net/http"
	"testing"

	luxlog "lux.network/log"
	"zap-proto.io/zip"

	commercemod "hanzo.ai/commerce"

	cloud "hanzo.ai/cloud/sdk"
)

// The connected store and the one checkout entry point are served; the rest of
// commerce's checkout table is not.
func TestSourceAndCheckoutSessionAreMounted(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	app := zip.New(zip.Config{Logger: luxlog.New("source")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	if currentEmbedded() == nil {
		t.Fatal("the commerce embed did not boot; nothing here measures the served path")
	}
	defer stopEmbedded(t)

	served := map[string]bool{}
	for _, r := range app.Fiber().GetRoutes(true) {
		served[r.Method+" "+r.Path] = true
	}
	for _, want := range []string{
		http.MethodGet + " /v1/commerce/source/shopify/app",
		http.MethodPost + " /v1/commerce/source/shopify/webhook",
		http.MethodGet + " /v1/commerce/source/shopify/callback",
		http.MethodPost + " /v1/commerce/checkout/sessions",
	} {
		if !served[want] {
			t.Errorf("%s is not mounted", want)
		}
	}
	for _, legacy := range []string{
		"/v1/commerce/checkout/confirm/:orderid",
		"/v1/commerce/checkout/cancel/:orderid",
		"/v1/commerce/checkout/paypal",
		"/v1/commerce/checkout/paypal/pay",
		"/v1/commerce/checkout/wire/instructions",
		"/v1/commerce/checkout/wire/credit",
		"/v1/commerce/confirm/:orderid",
		"/v1/commerce/paypal",
	} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			if served[m+" "+legacy] {
				t.Errorf("%s %s is mounted", m, legacy)
			}
		}
	}

	// A webhook with no signature is commerce's to refuse, not a passer-by's to use.
	if code, _ := doReq(t, app, http.MethodPost, "/v1/commerce/source/shopify/webhook"); code != http.StatusUnauthorized {
		t.Errorf("unsigned webhook answered %d, want 401", code)
	}
}

// Commerce refuses a shopper signed in anywhere but the issuer it is handed, and
// sends out no address but the public URL it is handed: both are this
// deployment's own.
func TestCommerceIsHandedTheDeploymentsAddresses(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_IAM_ISSUER", "https://id.example")
	t.Setenv("CLOUD_DOMAIN", "127.0.0.1:8080")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	embed := embedCommerceFn
	t.Cleanup(func() { embedCommerceFn = embed })
	handed, public := "", ""
	embedCommerceFn = func(ctx context.Context, cfg commercemod.EmbedConfig) (*commercemod.Embedded, error) {
		handed, public = cfg.Issuer, cfg.PublicURL
		return embed(ctx, cfg)
	}
	if err := Use(zip.New(zip.Config{Logger: luxlog.New("issuer")}), cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	defer stopEmbedded(t)
	if handed != "https://id.example" {
		t.Errorf("commerce was handed issuer %q", handed)
	}
	if public != "http://127.0.0.1:8080" {
		t.Errorf("commerce was handed public URL %q", public)
	}
}
