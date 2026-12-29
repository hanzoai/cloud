package ad

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// stubToken overrides the connector-custody client so the provider path is
// exercised without standing up KMS + provider. Restored on cleanup.
func stubToken(t *testing.T, fn func(ctx context.Context, org, provider, name string) ([]byte, error)) {
	t.Helper()
	prev := tokenFor
	tokenFor = fn
	t.Cleanup(func() { tokenFor = prev })
}

// stubMeta points the Meta base at an httptest server (restored on cleanup) and
// returns the server so the test can inspect what the provider received.
func stubMeta(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	prev := metaAdsBase
	metaAdsBase = srv.URL
	t.Cleanup(func() { metaAdsBase = prev; srv.Close() })
	return srv
}

// TestLaunchPaid_MetaCreatesViaConnectorToken is the proof that /v1/ad consumes
// the connector plane: LaunchPaid resolves the ORG'S token via the TokenFor client
// and creates the campaign on Meta with that token on the Authorization header.
func TestLaunchPaid_MetaCreatesViaConnectorToken(t *testing.T) {
	var (
		gotAuth, gotPath, gotBody string
		gotTokenOrg, gotProvider  string
	)
	stubToken(t, func(_ context.Context, org, provider, name string) ([]byte, error) {
		gotTokenOrg, gotProvider = org, provider
		if name != accessTokenSecret {
			t.Fatalf("token secret name want %q, got %q", accessTokenSecret, name)
		}
		return []byte("T0K3N-acme"), nil
	})
	stubMeta(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = r.ParseForm()
		gotBody = r.Form.Encode()
		_, _ = w.Write([]byte(`{"id":"120210000000001"}`))
	})

	ref, err := LaunchPaid(context.Background(), "acme", PaidPlan{
		Platform: "meta", Account: "123", Name: "Spring Launch", Objective: "OUTCOME_TRAFFIC",
	})
	if err != nil {
		t.Fatalf("LaunchPaid: %v", err)
	}
	if ref.ExternalID != "120210000000001" || ref.Account != "act_123" || ref.Status != "live" {
		t.Fatalf("ref: %+v", ref)
	}
	if gotTokenOrg != "acme" || gotProvider != "meta_ads" {
		t.Fatalf("TokenFor called with (%q,%q), want (acme, meta_ads)", gotTokenOrg, gotProvider)
	}
	if gotAuth != "Bearer T0K3N-acme" {
		t.Fatalf("Authorization header want the org token, got %q", gotAuth)
	}
	if gotPath != "/act_123/campaigns" {
		t.Fatalf("create path want /act_123/campaigns, got %q", gotPath)
	}
	for _, want := range []string{"name=Spring", "objective=OUTCOME_TRAFFIC", "status=ACTIVE", "special_ad_categories="} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("create body missing %q: %q", want, gotBody)
		}
	}
}

// TestLaunchPaid_ConnectorDisabledNoProviderCall: when the org has not connected
// the ad account (TokenFor fails), LaunchPaid fails closed and NEVER calls the
// provider — no spend, no fabrication.
func TestLaunchPaid_ConnectorDisabledNoProviderCall(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) {
		return nil, errors.New("integrations: meta_ads not connected for org")
	})
	hit := false
	stubMeta(t, func(w http.ResponseWriter, r *http.Request) {
		hit = true
		_, _ = w.Write([]byte(`{"id":"should-not-happen"}`))
	})

	_, err := LaunchPaid(context.Background(), "acme", PaidPlan{Platform: "meta", Account: "123", Name: "X"})
	if !errors.Is(err, errNotConnected) {
		t.Fatalf("want errNotConnected, got %v", err)
	}
	if hit {
		t.Fatalf("provider must NOT be called when the connector is disabled")
	}
}

// TestLaunchPaid_TenantIsolationTokenPerOrg: each org's launch carries ITS OWN
// org's token to the provider — org A can never spend on org B's connection.
func TestLaunchPaid_TenantIsolationTokenPerOrg(t *testing.T) {
	stubToken(t, func(_ context.Context, org, _, _ string) ([]byte, error) {
		return []byte("tok-" + org), nil // each org has a distinct token
	})
	var seen []string
	stubMeta(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"id":"1"}`))
	})

	if _, err := LaunchPaid(context.Background(), "acme", PaidPlan{Platform: "meta", Account: "1", Name: "A"}); err != nil {
		t.Fatalf("acme launch: %v", err)
	}
	if _, err := LaunchPaid(context.Background(), "maxpower", PaidPlan{Platform: "meta", Account: "2", Name: "B"}); err != nil {
		t.Fatalf("maxpower launch: %v", err)
	}
	if len(seen) != 2 || seen[0] != "Bearer tok-acme" || seen[1] != "Bearer tok-maxpower" {
		t.Fatalf("each launch must carry its own org token, got %v", seen)
	}
}

// TestLaunchPaid_AuthFailureIsNotConnected: a token the provider rejects (401) is
// fail-closed as errNotConnected — the connection is not usable.
func TestLaunchPaid_AuthFailureIsNotConnected(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) { return []byte("stale"), nil })
	stubMeta(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid token"}}`))
	})
	_, err := LaunchPaid(context.Background(), "acme", PaidPlan{Platform: "meta", Account: "1", Name: "X"})
	if !errors.Is(err, errNotConnected) {
		t.Fatalf("401 want errNotConnected, got %v", err)
	}
}

// TestLaunchPaid_UnsupportedPlatformAfterToken: a mapped-but-unwired platform
// resolves the connector token (proving consumption) then honestly reports the
// execution gap — never a fabricated launch.
func TestLaunchPaid_UnsupportedPlatformAfterToken(t *testing.T) {
	tokenSought := false
	stubToken(t, func(_ context.Context, _, provider, _ string) ([]byte, error) {
		tokenSought = true
		if provider != "google_ads" {
			t.Fatalf("google platform must resolve google_ads, got %q", provider)
		}
		return []byte("g-token"), nil
	})
	_, err := LaunchPaid(context.Background(), "acme", PaidPlan{Platform: "google", Account: "1", Name: "X"})
	if !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("want errUnsupportedPlatform, got %v", err)
	}
	if !tokenSought {
		t.Fatalf("a mapped platform must resolve its connector token before reporting the gap")
	}
}

// TestLaunchPaid_UnmappedPlatformNeverSeeksToken: a platform with no connector is
// rejected BEFORE any KMS/token lookup.
func TestLaunchPaid_UnmappedPlatformNeverSeeksToken(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) {
		t.Fatalf("token must not be sought for an unmapped platform")
		return nil, nil
	})
	_, err := LaunchPaid(context.Background(), "acme", PaidPlan{Platform: "snapchat", Account: "1", Name: "X"})
	if !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("want errUnsupportedPlatform, got %v", err)
	}
}

// TestPaidSpend_MetaInsightsCents: spend is read from Meta insights and converted
// to minor units (cents), through the org's connector token.
func TestPaidSpend_MetaInsightsCents(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) { return []byte("tok"), nil })
	var gotPath string
	stubMeta(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"data":[{"spend":"12.34"}]}`))
	})
	cents, err := PaidSpend(context.Background(), "acme", PaidRef{Platform: "meta", ExternalID: "120210000000001"})
	if err != nil {
		t.Fatalf("PaidSpend: %v", err)
	}
	if cents != 1234 {
		t.Fatalf("spend want 1234 cents, got %d", cents)
	}
	if gotPath != "/120210000000001/insights" {
		t.Fatalf("insights path want /120210000000001/insights, got %q", gotPath)
	}
}

// TestPausePaid_MetaSetsPaused: pause posts status=PAUSED to the provider through
// the org's connector token.
func TestPausePaid_MetaSetsPaused(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) { return []byte("tok"), nil })
	var gotStatus string
	stubMeta(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotStatus = r.Form.Get("status")
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	if err := PausePaid(context.Background(), "acme", PaidRef{Platform: "meta", ExternalID: "120210000000001"}); err != nil {
		t.Fatalf("PausePaid: %v", err)
	}
	if gotStatus != "PAUSED" {
		t.Fatalf("pause status want PAUSED, got %q", gotStatus)
	}
}

func stubLinkedIn(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	prev := linkedinAdsBase
	linkedinAdsBase = srv.URL
	t.Cleanup(func() { linkedinAdsBase = prev; srv.Close() })
	return srv
}

func TestLaunchPaid_LinkedInCreatesViaConnectorToken(t *testing.T) {
	var gotProvider, gotVersion, gotAuth, gotCreatePath string
	stubToken(t, func(_ context.Context, _, provider, _ string) ([]byte, error) {
		gotProvider = provider
		return []byte("LI-TOK"), nil
	})
	stubLinkedIn(t, func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get("LinkedIn-Version")
		gotAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/adCampaignGroups"):
			_, _ = w.Write([]byte(`{"elements":[{"id":777}]}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/adCampaigns"):
			gotCreatePath = r.URL.Path
			w.Header().Set("X-Restli-Id", "930187456")
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ref, err := LaunchPaid(context.Background(), "hanzo", PaidPlan{
		Platform: "linkedin", Account: "urn:li:sponsoredAccount:560774110",
		Name: "Hanzo AI Launch", Objective: "CONVERSIONS", BudgetCents: 5000,
	})
	if err != nil {
		t.Fatalf("LaunchPaid linkedin: %v", err)
	}
	if gotProvider != "linkedin_ads" || gotVersion != linkedinAdsVersion || gotAuth != "Bearer LI-TOK" {
		t.Fatalf("headers/provider mismatch: prov=%q ver=%q auth=%q", gotProvider, gotVersion, gotAuth)
	}
	if gotCreatePath != "/adAccounts/560774110/adCampaigns" {
		t.Fatalf("create path want /adAccounts/560774110/adCampaigns, got %q", gotCreatePath)
	}
	if ref.ExternalID != "930187456" || ref.Account != "560774110" || ref.Status != "paused" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
}

func TestPaidSpend_LinkedInAnalyticsCents(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) { return []byte("LI-TOK"), nil })
	stubLinkedIn(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/adAnalytics") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"elements":[{"costInLocalCurrency":"42.75"}]}`))
	})
	cents, err := PaidSpend(context.Background(), "hanzo", PaidRef{Platform: "linkedin", Account: "560774110", ExternalID: "930145576"})
	if err != nil {
		t.Fatalf("PaidSpend linkedin: %v", err)
	}
	if cents != 4275 {
		t.Fatalf("spend want 4275 cents, got %d", cents)
	}
}

func TestPausePaid_LinkedInSetsPaused(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) { return []byte("LI-TOK"), nil })
	var gotRestLiMethod, gotPath string
	stubLinkedIn(t, func(w http.ResponseWriter, r *http.Request) {
		gotRestLiMethod = r.Header.Get("X-RestLi-Method")
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	})
	if err := PausePaid(context.Background(), "hanzo", PaidRef{Platform: "linkedin", Account: "560774110", ExternalID: "930145576"}); err != nil {
		t.Fatalf("PausePaid linkedin: %v", err)
	}
	if gotRestLiMethod != "PARTIAL_UPDATE" || gotPath != "/adAccounts/560774110/adCampaigns/930145576" {
		t.Fatalf("pause mismatch: method=%q path=%q", gotRestLiMethod, gotPath)
	}
}

func stubRedditAds(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	prev := redditAdsBase
	redditAdsBase = srv.URL
	t.Cleanup(func() { redditAdsBase = prev; srv.Close() })
	return srv
}

func TestLaunchPaid_MetaCreatesFBIGAdSetCreativeAndAd(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) { return []byte("META-TOK"), nil })
	var (
		paths          []string
		adSetBody      string
		creativeBody   string
		adBody         string
		adSetTargeting string
	)
	stubMeta(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer META-TOK" {
			t.Fatalf("missing bearer auth: %q", r.Header.Get("Authorization"))
		}
		_ = r.ParseForm()
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/act_123/campaigns":
			_, _ = w.Write([]byte(`{"id":"cmp_meta_1"}`))
		case "/act_123/adsets":
			adSetBody = r.Form.Encode()
			adSetTargeting = r.Form.Get("targeting")
			_, _ = w.Write([]byte(`{"id":"as_meta_1"}`))
		case "/act_123/adcreatives":
			creativeBody = r.Form.Get("object_story_spec")
			_, _ = w.Write([]byte(`{"id":"cr_meta_1"}`))
		case "/act_123/ads":
			adBody = r.Form.Encode()
			_, _ = w.Write([]byte(`{"id":"ad_meta_1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ref, err := LaunchPaid(context.Background(), "acme", PaidPlan{
		Platform:         "meta",
		Account:          "123",
		Name:             "FB+IG Launch",
		Objective:        "OUTCOME_SALES",
		DailyBudgetCents: 5000,
		Placements:       []string{"facebook", "instagram"},
		PageID:           "pg_999",
		LandingURL:       "https://hanzo.ai/cloud",
		CreativeTitle:    "Ship Faster",
		CreativeBody:     "Run AI workloads on Hanzo Cloud.",
		BillingEvent:     "IMPRESSIONS",
		OptimizationGoal: "OFFSITE_CONVERSIONS",
	})
	if err != nil {
		t.Fatalf("LaunchPaid Meta full stack: %v", err)
	}
	if ref.ExternalID != "cmp_meta_1" || ref.AdSetID != "as_meta_1" || ref.CreativeID != "cr_meta_1" || ref.AdID != "ad_meta_1" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	wantPaths := []string{"/act_123/campaigns", "/act_123/adsets", "/act_123/adcreatives", "/act_123/ads"}
	if strings.Join(paths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("paths = %v, want %v", paths, wantPaths)
	}
	for _, want := range []string{"campaign_id=cmp_meta_1", "daily_budget=5000", "optimization_goal=OFFSITE_CONVERSIONS", "billing_event=IMPRESSIONS", "status=PAUSED"} {
		if !strings.Contains(adSetBody, want) {
			t.Fatalf("adset missing %q: %s", want, adSetBody)
		}
	}
	if !strings.Contains(adSetTargeting, `"publisher_platforms":["facebook","instagram"]`) {
		t.Fatalf("adset targeting missing publisher_platforms: %s", adSetTargeting)
	}
	if !strings.Contains(creativeBody, `"page_id":"pg_999"`) || !strings.Contains(creativeBody, `"link":"https://hanzo.ai/cloud"`) {
		t.Fatalf("creative story spec wrong: %s", creativeBody)
	}
	if !strings.Contains(adBody, "adset_id=as_meta_1") || !strings.Contains(adBody, "status=PAUSED") {
		t.Fatalf("ad body wrong: %s", adBody)
	}
}

func TestScalePaid_MetaInsightsAndDailyBudgetUpdate(t *testing.T) {
	stubToken(t, func(_ context.Context, _, _, _ string) ([]byte, error) { return []byte("META-TOK"), nil })
	var updatedPath, updatedDailyBudget string
	stubMeta(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/cmp_1/insights":
			_, _ = w.Write([]byte(`{"data":[{"spend":"100.00","actions":[{"action_type":"purchase","value":"5"}],"action_values":[{"action_type":"purchase","value":"400.00"}]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/as_1":
			_ = r.ParseForm()
			updatedPath = r.URL.Path
			updatedDailyBudget = r.Form.Get("daily_budget")
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	res, err := ScalePaid(context.Background(), "acme", ScalePlan{
		Platform:            "meta",
		Account:             "123",
		ExternalID:          "cmp_1",
		AdSetID:             "as_1",
		CurrentBudgetCents:  5000,
		TargetCPACents:      2500, // observed CPA = 10000/5 = 2000 <= 2500 -> scale up
		MaxDailyBudgetCents: 10000,
		ScaleFactor:         1.5,
	})
	if err != nil {
		t.Fatalf("ScalePaid meta: %v", err)
	}
	if res.Action != "scale_up" || !res.Applied || res.NewBudgetCents != 7500 || res.CPACents != 2000 || res.ROAS != 4.0 {
		t.Fatalf("unexpected scale result: %+v", res)
	}
	if updatedPath != "/as_1" || updatedDailyBudget != "7500" {
		t.Fatalf("meta daily_budget update mismatch: path=%q budget=%q", updatedPath, updatedDailyBudget)
	}
}

func TestRedditAdsV3_CreateSpendPauseAndScale(t *testing.T) {
	var gotProvider string
	stubToken(t, func(_ context.Context, _, provider, _ string) ([]byte, error) {
		gotProvider = provider
		return []byte("RD-TOK"), nil
	})
	var (
		gotPaths     []string
		pausedStatus string
		scaledBudget float64
		scaledPath   string
		reportSpend  = int64(50000000) // $50.00 in micros
		reportConv   = int64(5)        // CPA = $10.00 = 1000 cents
		reportRev    = int64(200000000)
	)
	stubRedditAds(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer RD-TOK" {
			t.Fatalf("missing bearer token: %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("User-Agent") != redditAdsUserAgent {
			t.Fatalf("missing Reddit User-Agent: %q", r.Header.Get("User-Agent"))
		}
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/ad_accounts/a2_99/campaigns":
			_, _ = w.Write([]byte(`{"data":{"id":"rd_cmp_1"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/ad_accounts/a2_99/ad_groups":
			_, _ = w.Write([]byte(`{"data":{"id":"rd_ag_1"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/ad_accounts/a2_99/ads":
			_, _ = w.Write([]byte(`{"data":{"id":"rd_ad_1"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/ad_accounts/a2_99/reports":
			_, _ = w.Write([]byte(strings.Join([]string{
				`{"data":{"metrics":[{"campaign_id":"rd_cmp_1","spend":`,
				jsonNum(reportSpend),
				`,"conversion_purchase_clicks":`,
				jsonNum(reportConv),
				`,"conversion_purchase_total_value":`,
				jsonNum(reportRev),
				`}]}}`,
			}, "")))
		case r.Method == http.MethodPatch && r.URL.Path == "/campaigns/rd_cmp_1":
			var body struct {
				Data map[string]any `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if st, _ := body.Data["configured_status"].(string); st != "" {
				pausedStatus = st
			}
			_, _ = w.Write([]byte(`{"data":{"id":"rd_cmp_1"}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/ad_groups/rd_ag_1":
			scaledPath = r.URL.Path
			var body struct {
				Data map[string]any `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			scaledBudget, _ = body.Data["goal_value"].(float64)
			_, _ = w.Write([]byte(`{"data":{"id":"rd_ag_1"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// 1. Launch Reddit campaign + ad_group + ad.
	ref, err := LaunchPaid(context.Background(), "acme", PaidPlan{
		Platform:    "reddit",
		Account:     "a2_99",
		Name:        "Reddit Launch",
		Objective:   "CONVERSIONS",
		BudgetCents: 4000,
		Placements:  []string{"feed", "conversation"},
		LandingURL:  "https://hanzo.ai",
	})
	if err != nil {
		t.Fatalf("LaunchPaid reddit: %v", err)
	}
	if gotProvider != "reddit_ads" || ref.ExternalID != "rd_cmp_1" || ref.AdSetID != "rd_ag_1" || ref.AdID != "rd_ad_1" || ref.Status != "paused" {
		t.Fatalf("unexpected reddit ref: prov=%q ref=%+v", gotProvider, ref)
	}

	// 2. Read spend -> 50000000 micros = 5000 cents.
	cents, err := PaidSpend(context.Background(), "acme", ref)
	if err != nil || cents != 5000 {
		t.Fatalf("PaidSpend reddit want 5000, got %d err=%v", cents, err)
	}

	// 3. Scale up (CPA 1000 <= target 1500) -> 4000 * 1.25 = 5000 cents = 50000000 micros.
	sr, err := ScalePaid(context.Background(), "acme", ScalePlan{
		Platform:            "reddit",
		Account:             "a2_99",
		ExternalID:          "rd_cmp_1",
		AdSetID:             "rd_ag_1",
		CurrentBudgetCents:  4000,
		TargetCPACents:      1500,
		MaxDailyBudgetCents: 10000,
		ScaleFactor:         1.25,
	})
	if err != nil {
		t.Fatalf("ScalePaid reddit: %v", err)
	}
	if sr.Action != "scale_up" || !sr.Applied || sr.NewBudgetCents != 5000 || scaledPath != "/ad_groups/rd_ag_1" || scaledBudget != 50000000 {
		t.Fatalf("unexpected reddit scale result: %+v scaledPath=%q scaledBudget=%v", sr, scaledPath, scaledBudget)
	}

	// 4. Pause Reddit campaign directly.
	if err := PausePaid(context.Background(), "acme", ref); err != nil {
		t.Fatalf("PausePaid reddit: %v", err)
	}
	if pausedStatus != "PAUSED" {
		t.Fatalf("reddit pause status want PAUSED, got %q", pausedStatus)
	}
}

func jsonNum(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestEvaluateScalingRule_SafetyAndBounds(t *testing.T) {
	// 1. Strong performance scales up bounded by max_daily_budget_cents.
	d := EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents:  5000,
		SpendCents:          4000,
		Conversions:         4, // CPA = 1000
		RevenueCents:        16000,
		TargetCPACents:      1500,
		MaxDailyBudgetCents: 6000,
		ScaleFactor:         1.5, // 5000 * 1.5 = 7500 -> clamped to 6000
	})
	if d.Action != "scale_up" || d.NewBudgetCents != 6000 {
		t.Fatalf("bounded scale up want (scale_up, 6000), got %+v", d)
	}

	// 2. Runaway ScaleFactor without MaxDailyBudgetCents is capped at 2x current budget.
	d = EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents: 2000,
		SpendCents:         1000,
		Conversions:        2,
		TargetCPACents:     1000,
		ScaleFactor:        10.0, // clamped to 2.0x = 4000
	})
	if d.Action != "scale_up" || d.NewBudgetCents != 4000 {
		t.Fatalf("unconfigured cap scale up want (scale_up, 4000), got %+v", d)
	}

	// 3. Mild underperformance (CPA 1.2x target) scales down safely, never below floor.
	d = EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents: 5000,
		SpendCents:         6000,
		Conversions:        5, // CPA = 1200 > 1000, <= 1500
		TargetCPACents:     1000,
	})
	if d.Action != "scale_down" || d.NewBudgetCents != 4000 {
		t.Fatalf("mild underperformance want (scale_down, 4000), got %+v", d)
	}

	// 4. Severe CPA (> 1.5x target) pauses safely.
	d = EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents: 5000,
		SpendCents:         4000,
		Conversions:        2, // CPA = 2000 > 1500
		TargetCPACents:     1000,
	})
	if d.Action != "pause" {
		t.Fatalf("severe CPA want pause, got %+v", d)
	}

	// 5. Zero conversions after >= 2x target CPA spend pauses safely.
	d = EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents: 5000,
		SpendCents:         2000,
		Conversions:        0,
		TargetCPACents:     1000,
	})
	if d.Action != "pause" {
		t.Fatalf("zero-conversion burn want pause, got %+v", d)
	}

	// 6. Hard overspend (> 2x max daily budget) circuit-breaker pauses safely.
	d = EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents:  5000,
		SpendCents:          12500,
		Conversions:         20,
		MaxDailyBudgetCents: 6000,
	})
	if d.Action != "pause" {
		t.Fatalf("hard overspend want pause, got %+v", d)
	}

	// 7. Severe ROAS (< 50% of MinROAS) pauses safely.
	d = EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents: 5000,
		SpendCents:         5000,
		Conversions:        2,
		RevenueCents:       4000, // ROAS 0.8 < 0.5*2.0
		MinROAS:            2.0,
	})
	if d.Action != "pause" {
		t.Fatalf("severe low ROAS want pause, got %+v", d)
	}
}
