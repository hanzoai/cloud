package ad

// provider.go is the ad-network EXECUTION edge: the ONE place /v1/ad consumes the
// connector plane. An ad campaign runs on a provider (Meta/Google/…) using the
// ORG'S OWN connector token — resolved at call time from KMS through the
// provider.TokenFor custody client, never held in this process, never in a
// manifest. This closes the gap the ads store left open: a stored AdCampaign is now
// LAUNCHABLE against the real provider, and it is what the /v1/campaign paid
// channel fans out to (plugin/campaign/clients.go adapts LaunchPaid/PaidSpend/PausePaid
// onto campaign.Channel).
//
// FAIL-CLOSED CUSTODY. Every operation resolves the org's token FIRST; any reason
// it cannot be produced — the org never connected the ad account, the integrations
// plane is unmounted, KMS is down — is errNotConnected, and NO provider call is
// made. The token rides the Authorization header only (never the URL, never a log,
// never argv), exactly the meta.go connector discipline.
//
// LEAST SURPRISE ON SPEND. A launch creates the campaign OBJECT on the provider;
// delivery (and therefore spend) does not begin until the ad-set/ad legs are wired
// (the documented ads follow-up), so a launch cannot silently burn budget. Spend is
// READ back from the provider's insights (PaidSpend) — the connector's reported
// number the /v1/campaign metrics plane joins with the analytics funnel.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/provider"
)

const (
	// accessTokenSecret is the KMS secret name every ad connector custodies its
	// long-lived token under (meta.go/google_marketing.go: "access_token").
	accessTokenSecret = "access_token"
	// launchTimeout bounds a single provider call so a slow ad edge never wedges a
	// launch or a metrics read.
	launchTimeout = 20 * time.Second
)

// platformConnector maps an ads Platform to its integrations connector id. The
// paid channel consumes the connector via TokenFor(org, <id>, "access_token").
// A platform with no entry has no connector wired → errUnsupportedPlatform (the
// token is never even sought), so the map is the ONE source of "which ad networks
// this deployment can run".
var platformConnector = map[string]string{
	"meta":      "meta_ads",
	"google":    "google_ads",
	"tiktok":    "tiktok_ads",
	"reddit":    "reddit_ads",
	"linkedin":  "linkedin_ads",
	"microsoft": "microsoft_ads",
}

var (
	// errNotConnected — the org has no usable connection for the platform (no
	// token, or the provider rejected it). Fail-closed: no spend, no fabrication.
	errNotConnected = errors.New("ads: ad account not connected for org")
	// errUnsupportedPlatform — a valid platform whose provider execution is not yet
	// wired (the connector may be connected; only the create/read impl is missing).
	errUnsupportedPlatform = errors.New("ads: paid execution not wired for platform")
	// errUpstream — the ad platform edge failed transiently (network / non-auth non-2xx).
	errUpstream = errors.New("ads: ad platform edge unavailable")
)

// tokenFor is the connector-custody client. It defaults to provider.TokenFor
// (the ONE KMS-backed token source) and is a package var ONLY so a test can exercise
// the provider path — the same reason meta.go's endpoints are package vars. It is
// never reassigned in production.
var tokenFor = provider.TokenFor

// metaAdsBase is the Meta Graph API base. A package var so a test points create /
// adset / creative / insights / scale / pause at an httptest server; never mutated in production.
var metaAdsBase = "https://graph.facebook.com/v21.0"

// redditAdsBase is the Reddit Ads API v3 base. A package var for httptest
// injection only; never mutated in production.
var (
	redditAdsBase      = "https://ads-api.reddit.com/api/v3"
	redditAdsUserAgent = "hanzo-cloud/1.0 (+https://hanzo.ai)"
)

// linkedinAdsBase is the LinkedIn Marketing REST API base (versioned via
// LinkedIn-Version header). A package var for httptest injection only.
var (
	linkedinAdsBase    = "https://api.linkedin.com/rest"
	linkedinAdsVersion = "202611"
)

// adHTTP is the ONE bounded client for provider calls.
var adHTTP = &http.Client{Timeout: launchTimeout}

// PaidPlan is the standalone contract for launching one ad campaign — the campaign
// paid channel adapts campaign.Plan onto it (plugin/campaign/clients.go). BudgetCents is
// the org's own (connector-paid) budget; ScheduleAt an optional start time.
type PaidPlan struct {
	Platform         string
	Account          string // provider ad-account ref (Meta: act_<id> or <id>)
	Name             string
	Objective        string // provider objective enum; defaulted per-provider when empty
	BudgetCents      int64
	DailyBudgetCents int64
	ScheduleAt       int64
	Placements       []string // e.g. ["facebook","instagram"] or ["reddit"]
	AdSetID          string
	CreativeID       string
	PageID           string
	InstagramActorID string
	LandingURL       string
	CreativeTitle    string
	CreativeBody     string
	ImageURL         string
	OptimizationGoal string
	BillingEvent     string
	Status           string // optional "ACTIVE" | "PAUSED"
	Targeting        map[string]any
}

// PaidRef is a launched ad campaign's durable handle: the provider-side id plus the
// platform/account needed to read spend, scale, or pause it.
type PaidRef struct {
	Platform   string
	Account    string
	ExternalID string
	AdSetID    string
	CreativeID string
	AdID       string
	Status     string
	Detail     string
}

// ScalePlan describes a scaling evaluation and/or daily budget update for a
// launched paid campaign.
type ScalePlan struct {
	Platform            string
	Account             string
	ExternalID          string
	AdSetID             string
	CurrentBudgetCents  int64
	DailyBudgetCents    int64
	TargetCPACents      int64
	MaxDailyBudgetCents int64
	ScaleFactor         float64
	MinROAS             float64
	DryRun              bool
}

// ScaleResult captures the live insights, rule decision, and applied provider mutation.
type ScaleResult struct {
	Platform            string
	Account             string
	ExternalID          string
	AdSetID             string
	Action              string // "scale_up" | "scale_down" | "pause" | "hold"
	Reason              string
	PreviousBudgetCents int64
	NewBudgetCents      int64
	SpendCents          int64
	Conversions         int64
	RevenueCents        int64
	CPACents            int64
	ROAS                float64
	DryRun              bool
	Applied             bool
}

// ScalingInput holds current campaign budget, live performance metrics, and
// guardrails evaluated by EvaluateScalingRule.
type ScalingInput struct {
	CurrentBudgetCents        int64
	RequestedDailyBudgetCents int64
	SpendCents                int64
	Conversions               int64
	RevenueCents              int64
	CPACents                  int64
	ROAS                      float64
	TargetCPACents            int64
	MaxDailyBudgetCents       int64
	ScaleFactor               float64
	MinROAS                   float64
}

// ScalingDecision is the pure bounded output of EvaluateScalingRule.
type ScalingDecision struct {
	Action         string // "scale_up" | "scale_down" | "pause" | "hold"
	Reason         string
	NewBudgetCents int64
}

const (
	minDailyBudgetCents int64   = 100 // $1.00/day safety floor
	defaultScaleFactor  float64 = 1.20
	minScaleUpFactor    float64 = 1.05
	maxScaleUpFactor    float64 = 2.00
	defaultScaleDown    float64 = 0.80
	minScaleDownFactor  float64 = 0.25
	maxScaleDownFactor  float64 = 0.95
)

// EvaluateScalingRule computes a bounded daily budget adjustment or safety pause
// from current spend, conversions, CPA/ROAS, target CPA, and max daily budget.
func EvaluateScalingRule(in ScalingInput) ScalingDecision {
	cur := nonNeg(in.CurrentBudgetCents)
	spend := nonNeg(in.SpendCents)
	conv := nonNeg(in.Conversions)
	cpa := nonNeg(in.CPACents)
	if cpa == 0 && conv > 0 && spend > 0 {
		cpa = spend / conv
	}
	roas := in.ROAS
	if roas == 0 && spend > 0 && in.RevenueCents > 0 {
		roas = float64(in.RevenueCents) / float64(spend)
	}
	targetCPA := nonNeg(in.TargetCPACents)
	maxCap := nonNeg(in.MaxDailyBudgetCents)

	// 1. Hard overspend circuit breaker (spend > 2x configured max daily cap).
	if maxCap > 0 && spend > maxCap*2 {
		return ScalingDecision{
			Action:         "pause",
			Reason:         "spend exceeded 2x max daily budget ceiling",
			NewBudgetCents: cur,
		}
	}
	// 2. Zero-conversion overspend guard (>= 2x target CPA spent with 0 conversions).
	if targetCPA > 0 && conv == 0 && spend >= targetCPA*2 {
		return ScalingDecision{
			Action:         "pause",
			Reason:         "zero conversions after spending at least 2x target CPA",
			NewBudgetCents: cur,
		}
	}
	// 3. Severe CPA breach (> 1.5x target CPA).
	if targetCPA > 0 && conv > 0 && cpa > (targetCPA*3)/2 {
		return ScalingDecision{
			Action:         "pause",
			Reason:         "CPA exceeded 1.5x target CPA threshold",
			NewBudgetCents: cur,
		}
	}
	// 4. Severe ROAS underperformance (< 50% of min ROAS).
	if in.MinROAS > 0 && spend > 0 && roas < in.MinROAS*0.5 {
		return ScalingDecision{
			Action:         "pause",
			Reason:         "ROAS fell below 50% of minimum threshold",
			NewBudgetCents: cur,
		}
	}
	// 5. Overspend past max cap while missing performance targets.
	if maxCap > 0 && spend > maxCap && ((targetCPA > 0 && (conv == 0 || cpa > targetCPA)) || (in.MinROAS > 0 && roas < in.MinROAS)) {
		return ScalingDecision{
			Action:         "pause",
			Reason:         "spend exceeded max daily budget while underperforming target",
			NewBudgetCents: cur,
		}
	}

	clampCap := func(v int64, autoCap int64) int64 {
		if v < minDailyBudgetCents {
			v = minDailyBudgetCents
		}
		if maxCap > 0 && v > maxCap {
			v = maxCap
		} else if maxCap == 0 && autoCap > 0 && v > autoCap {
			v = autoCap
		}
		return v
	}

	// 6. Mild underperformance -> bounded scale down.
	underperformingCPA := targetCPA > 0 && conv > 0 && cpa > targetCPA
	underperformingROAS := in.MinROAS > 0 && spend > 0 && roas < in.MinROAS
	if underperformingCPA || underperformingROAS {
		down := defaultScaleDown
		if in.ScaleFactor > 0 && in.ScaleFactor < 1 {
			down = math.Min(maxScaleDownFactor, math.Max(minScaleDownFactor, in.ScaleFactor))
		}
		base := max(cur, minDailyBudgetCents)
		next := clampCap(int64(math.Round(float64(base)*down)), 0)
		if cur > 0 && next < cur {
			return ScalingDecision{
				Action:         "scale_down",
				Reason:         "underperforming target; scaled daily budget down safely",
				NewBudgetCents: next,
			}
		}
		return ScalingDecision{
			Action:         "hold",
			Reason:         "underperforming target already at minimum daily budget floor",
			NewBudgetCents: cur,
		}
	}

	// 7. Explicit daily budget request (clamped to max_daily_budget_cents when set).
	if in.RequestedDailyBudgetCents > 0 {
		next := clampCap(in.RequestedDailyBudgetCents, 0)
		switch {
		case next > cur:
			return ScalingDecision{Action: "scale_up", Reason: "applied requested daily budget increase within cap", NewBudgetCents: next}
		case next < cur:
			return ScalingDecision{Action: "scale_down", Reason: "applied requested daily budget reduction", NewBudgetCents: next}
		default:
			return ScalingDecision{Action: "hold", Reason: "requested daily budget matches current budget", NewBudgetCents: cur}
		}
	}

	// 8. Strong performance -> bounded scale up.
	goodCPA := targetCPA > 0 && conv > 0 && cpa <= targetCPA
	goodROAS := in.MinROAS > 0 && spend > 0 && roas >= in.MinROAS
	if (goodCPA && (in.MinROAS <= 0 || roas >= in.MinROAS)) || (targetCPA == 0 && goodROAS) {
		up := in.ScaleFactor
		if up <= 1.0 {
			up = defaultScaleFactor
		}
		up = math.Min(maxScaleUpFactor, math.Max(minScaleUpFactor, up))
		base := max(cur, minDailyBudgetCents)
		autoCap := base * 2
		next := clampCap(int64(math.Round(float64(base)*up)), autoCap)
		if next > cur {
			return ScalingDecision{
				Action:         "scale_up",
				Reason:         "hitting performance targets; scaled daily budget up within bounds",
				NewBudgetCents: next,
			}
		}
		return ScalingDecision{
			Action:         "hold",
			Reason:         "hitting performance targets; already at max daily budget ceiling",
			NewBudgetCents: cur,
		}
	}

	return ScalingDecision{
		Action:         "hold",
		Reason:         "insufficient performance signal to adjust budget",
		NewBudgetCents: cur,
	}
}

// adToken resolves (connectorID, token) for a platform, fail-closed. An unmapped
// platform never reaches KMS. An empty/absent token is errNotConnected.
func adToken(ctx context.Context, org, platform string) (string, string, error) {
	connectorID, ok := platformConnector[strings.ToLower(strings.TrimSpace(platform))]
	if !ok {
		return "", "", fmt.Errorf("%w: %s", errUnsupportedPlatform, platform)
	}
	tok, err := tokenFor(ctx, org, connectorID, accessTokenSecret)
	if err != nil || len(strings.TrimSpace(string(tok))) == 0 {
		return connectorID, "", errNotConnected
	}
	return connectorID, strings.TrimSpace(string(tok)), nil
}

// LaunchPaid creates the ad campaign on its provider using the org's connector
// token. Fail-closed: it resolves the token BEFORE any provider call. Meta,
// Reddit, and LinkedIn are executed for real; other connected platforms return
// errUnsupportedPlatform.
func LaunchPaid(ctx context.Context, org string, p PaidPlan) (PaidRef, error) {
	platform := strings.ToLower(strings.TrimSpace(p.Platform))
	connectorID, token, err := adToken(ctx, org, platform)
	if err != nil {
		return PaidRef{}, err
	}
	switch platform {
	case "meta":
		return metaCreateCampaign(ctx, token, p)
	case "reddit":
		return redditCreateCampaign(ctx, token, p)
	case "linkedin":
		return linkedinCreateCampaign(ctx, token, p)
	default:
		return PaidRef{}, fmt.Errorf("%w: %s (connector %s connected)", errUnsupportedPlatform, platform, connectorID)
	}
}

// PaidSpend reads the provider-reported spend (minor units) for a launched ad
// campaign. Fail-closed on the token; honest error when the platform is unsupported.
func PaidSpend(ctx context.Context, org string, ref PaidRef) (int64, error) {
	platform := strings.ToLower(strings.TrimSpace(ref.Platform))
	_, token, err := adToken(ctx, org, platform)
	if err != nil {
		return 0, err
	}
	switch platform {
	case "meta":
		return metaCampaignSpend(ctx, token, ref.ExternalID)
	case "reddit":
		return redditCampaignSpend(ctx, token, ref)
	case "linkedin":
		return linkedinCampaignSpend(ctx, token, ref.ExternalID)
	default:
		return 0, fmt.Errorf("%w: %s", errUnsupportedPlatform, platform)
	}
}

// PausePaid pauses a launched ad campaign on its provider. Fail-closed on the token.
func PausePaid(ctx context.Context, org string, ref PaidRef) error {
	platform := strings.ToLower(strings.TrimSpace(ref.Platform))
	_, token, err := adToken(ctx, org, platform)
	if err != nil {
		return err
	}
	switch platform {
	case "meta":
		return metaPauseCampaign(ctx, token, ref.ExternalID)
	case "reddit":
		return redditPauseCampaign(ctx, token, ref)
	case "linkedin":
		return linkedinPauseCampaign(ctx, token, ref)
	default:
		return fmt.Errorf("%w: %s", errUnsupportedPlatform, platform)
	}
}

// ScalePaid reads live campaign insights, runs bounded automated scaling rule
// evaluation, and updates daily budget or pauses on the provider (unless DryRun).
// Fail-closed on the org's connector token before any provider call.
func ScalePaid(ctx context.Context, org string, p ScalePlan) (ScaleResult, error) {
	platform := strings.ToLower(strings.TrimSpace(p.Platform))
	_, token, err := adToken(ctx, org, platform)
	if err != nil {
		return ScaleResult{}, err
	}
	switch platform {
	case "meta":
		return metaScaleCampaign(ctx, token, p)
	case "reddit":
		return redditScaleCampaign(ctx, token, p)
	default:
		return ScaleResult{}, fmt.Errorf("%w: %s", errUnsupportedPlatform, platform)
	}
}

// ── Meta (Facebook/Instagram) ad campaign execution ─────────────────────────

// metaErr is Meta's Graph API error envelope.
type metaErr struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    int    `json:"code"`
}

// metaAcct normalizes a Meta ad-account ref to the act_<id> form the campaigns
// edge expects. Empty stays empty (caller rejects).
func metaAcct(account string) string {
	a := strings.TrimSpace(account)
	if a == "" {
		return ""
	}
	if strings.HasPrefix(a, "act_") {
		return a
	}
	return "act_" + a
}

func metaCampaignStatus(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PAUSED":
		return "PAUSED"
	default:
		return "ACTIVE"
	}
}

func metaDeliveryStatus(status string) string {
	if strings.EqualFold(strings.TrimSpace(status), "ACTIVE") {
		return "ACTIVE"
	}
	return "PAUSED"
}

func metaOptimizationGoal(objective string) string {
	switch strings.ToUpper(strings.TrimSpace(objective)) {
	case "OUTCOME_SALES", "CONVERSIONS", "WEBSITE_CONVERSIONS":
		return "OFFSITE_CONVERSIONS"
	case "OUTCOME_LEADS", "LEAD_GENERATION":
		return "LEAD_GENERATION"
	case "OUTCOME_AWARENESS", "BRAND_AWARENESS":
		return "REACH"
	case "OUTCOME_ENGAGEMENT", "ENGAGEMENT":
		return "POST_ENGAGEMENT"
	default:
		return "LINK_CLICKS"
	}
}

func metaPublisherPlatforms(placements []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, raw := range placements {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "facebook", "fb":
			add("facebook")
		case "instagram", "ig":
			add("instagram")
		case "audience_network":
			add("audience_network")
		case "messenger":
			add("messenger")
		case "meta":
			add("facebook")
			add("instagram")
		}
	}
	if len(out) == 0 {
		return []string{"facebook", "instagram"}
	}
	return out
}

func metaNeedsDeliveryLegs(p PaidPlan) bool {
	return len(p.Placements) > 0 ||
		strings.TrimSpace(p.AdSetID) != "" ||
		strings.TrimSpace(p.CreativeID) != "" ||
		strings.TrimSpace(p.PageID) != "" ||
		strings.TrimSpace(p.LandingURL) != "" ||
		strings.TrimSpace(p.CreativeBody) != "" ||
		strings.TrimSpace(p.CreativeTitle) != "" ||
		strings.TrimSpace(p.ImageURL) != "" ||
		strings.TrimSpace(p.OptimizationGoal) != "" ||
		strings.TrimSpace(p.BillingEvent) != "" ||
		p.DailyBudgetCents > 0 ||
		len(p.Targeting) > 0
}

// metaCreateCampaign POSTs a campaign to /act_<id>/campaigns, and when
// placements, targeting, creative, landing URL, or page ID are supplied, creates
// the AdSet (with publisher_platforms), AdCreative, and Ad. Campaign-only calls
// remain backwards-compatible with existing single-step launch callers.
func metaCreateCampaign(ctx context.Context, token string, p PaidPlan) (PaidRef, error) {
	account := metaAcct(p.Account)
	if account == "" {
		return PaidRef{}, fmt.Errorf("meta: ad account (account) is required")
	}
	objective := strings.TrimSpace(p.Objective)
	if objective == "" {
		objective = "OUTCOME_TRAFFIC"
	}
	form := url.Values{
		"name":                  {strings.TrimSpace(p.Name)},
		"objective":             {objective},
		"status":                {metaCampaignStatus(p.Status)},
		"special_ad_categories": {"[]"},
	}
	var out struct {
		ID    string   `json:"id"`
		Error *metaErr `json:"error"`
	}
	if err := metaPost(ctx, metaAdsBase+"/"+account+"/campaigns", token, form, &out); err != nil {
		return PaidRef{}, err
	}
	if out.Error != nil {
		return PaidRef{}, fmt.Errorf("meta create campaign: %s", out.Error.Message)
	}
	if strings.TrimSpace(out.ID) == "" {
		return PaidRef{}, fmt.Errorf("meta create campaign returned no id")
	}

	ref := PaidRef{Platform: "meta", Account: account, ExternalID: out.ID, Status: "live"}
	if !metaNeedsDeliveryLegs(p) {
		return ref, nil
	}

	deliveryStatus := metaDeliveryStatus(p.Status)
	adSetID := strings.TrimSpace(p.AdSetID)
	if adSetID == "" {
		budgetCents := p.DailyBudgetCents
		if budgetCents <= 0 {
			budgetCents = p.BudgetCents
		}
		if budgetCents <= 0 {
			budgetCents = 1000
		}
		targeting := map[string]any{}
		for k, v := range p.Targeting {
			targeting[k] = v
		}
		if _, hasGeo := targeting["geo_locations"]; !hasGeo {
			targeting["geo_locations"] = map[string]any{"countries": []string{"US"}}
		}
		if len(p.Placements) > 0 {
			targeting["publisher_platforms"] = metaPublisherPlatforms(p.Placements)
		} else if _, hasPub := targeting["publisher_platforms"]; !hasPub {
			targeting["publisher_platforms"] = []string{"facebook", "instagram"}
		}
		targetingJSON, err := json.Marshal(targeting)
		if err != nil {
			return PaidRef{}, fmt.Errorf("meta targeting encode: %w", err)
		}
		adSetForm := url.Values{
			"name":              {strings.TrimSpace(p.Name) + " AdSet"},
			"campaign_id":       {out.ID},
			"daily_budget":      {strconv.FormatInt(budgetCents, 10)},
			"billing_event":     {cmp.Or(strings.TrimSpace(p.BillingEvent), "IMPRESSIONS")},
			"optimization_goal": {cmp.Or(strings.TrimSpace(p.OptimizationGoal), metaOptimizationGoal(objective))},
			"targeting":         {string(targetingJSON)},
			"status":            {deliveryStatus},
		}
		var asOut struct {
			ID    string   `json:"id"`
			Error *metaErr `json:"error"`
		}
		if err := metaPost(ctx, metaAdsBase+"/"+account+"/adsets", token, adSetForm, &asOut); err != nil {
			return PaidRef{}, err
		}
		if asOut.Error != nil {
			return PaidRef{}, fmt.Errorf("meta create adset: %s", asOut.Error.Message)
		}
		if strings.TrimSpace(asOut.ID) == "" {
			return PaidRef{}, fmt.Errorf("meta create adset returned no id")
		}
		adSetID = asOut.ID
	}
	ref.AdSetID = adSetID

	creativeID := strings.TrimSpace(p.CreativeID)
	if creativeID == "" && strings.TrimSpace(p.PageID) != "" &&
		(strings.TrimSpace(p.LandingURL) != "" || strings.TrimSpace(p.CreativeBody) != "" || strings.TrimSpace(p.ImageURL) != "") {
		linkData := map[string]any{
			"link":    cmp.Or(strings.TrimSpace(p.LandingURL), "https://hanzo.ai"),
			"message": strings.TrimSpace(p.CreativeBody),
		}
		if title := strings.TrimSpace(p.CreativeTitle); title != "" {
			linkData["name"] = title
		}
		if pic := strings.TrimSpace(p.ImageURL); pic != "" {
			linkData["picture"] = pic
		}
		storySpec := map[string]any{
			"page_id":   strings.TrimSpace(p.PageID),
			"link_data": linkData,
		}
		if ig := strings.TrimSpace(p.InstagramActorID); ig != "" {
			storySpec["instagram_user_id"] = ig
		}
		specJSON, err := json.Marshal(storySpec)
		if err != nil {
			return PaidRef{}, fmt.Errorf("meta creative encode: %w", err)
		}
		crForm := url.Values{
			"name":              {strings.TrimSpace(p.Name) + " Creative"},
			"object_story_spec": {string(specJSON)},
		}
		var crOut struct {
			ID    string   `json:"id"`
			Error *metaErr `json:"error"`
		}
		if err := metaPost(ctx, metaAdsBase+"/"+account+"/adcreatives", token, crForm, &crOut); err != nil {
			return PaidRef{}, err
		}
		if crOut.Error != nil {
			return PaidRef{}, fmt.Errorf("meta create adcreative: %s", crOut.Error.Message)
		}
		if strings.TrimSpace(crOut.ID) == "" {
			return PaidRef{}, fmt.Errorf("meta create adcreative returned no id")
		}
		creativeID = crOut.ID
	}
	ref.CreativeID = creativeID

	if adSetID != "" && creativeID != "" {
		creativeRef, _ := json.Marshal(map[string]string{"creative_id": creativeID})
		adForm := url.Values{
			"name":     {strings.TrimSpace(p.Name) + " Ad"},
			"adset_id": {adSetID},
			"creative": {string(creativeRef)},
			"status":   {deliveryStatus},
		}
		var adOut struct {
			ID    string   `json:"id"`
			Error *metaErr `json:"error"`
		}
		if err := metaPost(ctx, metaAdsBase+"/"+account+"/ads", token, adForm, &adOut); err != nil {
			return PaidRef{}, err
		}
		if adOut.Error != nil {
			return PaidRef{}, fmt.Errorf("meta create ad: %s", adOut.Error.Message)
		}
		ref.AdID = strings.TrimSpace(adOut.ID)
	}
	return ref, nil
}

type metaInsightMetrics struct {
	SpendCents   int64
	Conversions  int64
	RevenueCents int64
	CPACents     int64
	ROAS         float64
}

func metaReadInsights(ctx context.Context, token, objectID string) (metaInsightMetrics, error) {
	if strings.TrimSpace(objectID) == "" {
		return metaInsightMetrics{}, nil
	}
	var out struct {
		Data []struct {
			Spend              string `json:"spend"`
			Conversions        string `json:"conversions"`
			Revenue            string `json:"revenue"`
			ROAS               string `json:"roas"`
			CPA                string `json:"cpa"`
			Actions            []struct {
				ActionType string `json:"action_type"`
				Value      string `json:"value"`
			} `json:"actions"`
			ActionValues []struct {
				ActionType string `json:"action_type"`
				Value      string `json:"value"`
			} `json:"action_values"`
			PurchaseROAS []struct {
				ActionType string `json:"action_type"`
				Value      string `json:"value"`
			} `json:"purchase_roas"`
			CostPerActionType []struct {
				ActionType string `json:"action_type"`
				Value      string `json:"value"`
			} `json:"cost_per_action_type"`
		} `json:"data"`
		Error *metaErr `json:"error"`
	}
	u := fmt.Sprintf("%s/%s/insights?fields=spend,actions,action_values,purchase_roas,cost_per_action_type",
		strings.TrimRight(metaAdsBase, "/"), url.PathEscape(strings.TrimSpace(objectID)))
	if err := metaGet(ctx, u, token, &out); err != nil {
		return metaInsightMetrics{}, err
	}
	if out.Error != nil {
		return metaInsightMetrics{}, fmt.Errorf("meta insights: %s", out.Error.Message)
	}
	if len(out.Data) == 0 {
		return metaInsightMetrics{}, nil
	}
	row := out.Data[0]
	var m metaInsightMetrics
	if dollars, err := strconv.ParseFloat(strings.TrimSpace(row.Spend), 64); err == nil && dollars > 0 {
		m.SpendCents = int64(dollars*100 + 0.5)
	}
	if c, err := strconv.ParseFloat(strings.TrimSpace(row.Conversions), 64); err == nil && c > 0 {
		m.Conversions = int64(math.Round(c))
	}
	if m.Conversions == 0 {
		for _, a := range row.Actions {
			if isMetaConversionAction(a.ActionType) {
				if v, err := strconv.ParseFloat(strings.TrimSpace(a.Value), 64); err == nil && v > 0 {
					m.Conversions += int64(math.Round(v))
				}
			}
		}
	}
	if rev, err := strconv.ParseFloat(strings.TrimSpace(row.Revenue), 64); err == nil && rev > 0 {
		m.RevenueCents = int64(rev*100 + 0.5)
	}
	if m.RevenueCents == 0 {
		for _, av := range row.ActionValues {
			if isMetaConversionAction(av.ActionType) {
				if v, err := strconv.ParseFloat(strings.TrimSpace(av.Value), 64); err == nil && v > 0 {
					m.RevenueCents += int64(v*100 + 0.5)
				}
			}
		}
	}
	if m.Conversions > 0 && m.SpendCents > 0 {
		m.CPACents = m.SpendCents / m.Conversions
	} else if cpa, err := strconv.ParseFloat(strings.TrimSpace(row.CPA), 64); err == nil && cpa > 0 {
		m.CPACents = int64(cpa*100 + 0.5)
	} else {
		for _, ca := range row.CostPerActionType {
			if isMetaConversionAction(ca.ActionType) {
				if v, err := strconv.ParseFloat(strings.TrimSpace(ca.Value), 64); err == nil && v > 0 {
					m.CPACents = int64(v*100 + 0.5)
					break
				}
			}
		}
	}
	if m.SpendCents > 0 && m.RevenueCents > 0 {
		m.ROAS = math.Round((float64(m.RevenueCents)/float64(m.SpendCents))*100) / 100
	} else if r, err := strconv.ParseFloat(strings.TrimSpace(row.ROAS), 64); err == nil && r > 0 {
		m.ROAS = r
	} else if len(row.PurchaseROAS) > 0 {
		if r, err := strconv.ParseFloat(strings.TrimSpace(row.PurchaseROAS[0].Value), 64); err == nil && r > 0 {
			m.ROAS = r
		}
	}
	return m, nil
}

func isMetaConversionAction(actionType string) bool {
	at := strings.ToLower(strings.TrimSpace(actionType))
	return at == "purchase" ||
		at == "omni_purchase" ||
		at == "lead" ||
		at == "complete_registration" ||
		strings.HasPrefix(at, "offsite_conversion.")
}

func metaScaleCampaign(ctx context.Context, token string, p ScalePlan) (ScaleResult, error) {
	campaignID := strings.TrimSpace(p.ExternalID)
	adSetID := strings.TrimSpace(p.AdSetID)
	targetID := cmp.Or(adSetID, campaignID)
	if targetID == "" {
		return ScaleResult{}, fmt.Errorf("meta: campaign or adset id required")
	}
	insights, err := metaReadInsights(ctx, token, cmp.Or(campaignID, adSetID))
	if err != nil {
		return ScaleResult{}, err
	}
	decision := EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents:        p.CurrentBudgetCents,
		RequestedDailyBudgetCents: p.DailyBudgetCents,
		SpendCents:                insights.SpendCents,
		Conversions:               insights.Conversions,
		RevenueCents:              insights.RevenueCents,
		CPACents:                  insights.CPACents,
		ROAS:                      insights.ROAS,
		TargetCPACents:            p.TargetCPACents,
		MaxDailyBudgetCents:       p.MaxDailyBudgetCents,
		ScaleFactor:               p.ScaleFactor,
		MinROAS:                   p.MinROAS,
	})
	res := ScaleResult{
		Platform:            "meta",
		Account:             metaAcct(p.Account),
		ExternalID:          campaignID,
		AdSetID:             adSetID,
		Action:              decision.Action,
		Reason:              decision.Reason,
		PreviousBudgetCents: p.CurrentBudgetCents,
		NewBudgetCents:      decision.NewBudgetCents,
		SpendCents:          insights.SpendCents,
		Conversions:         insights.Conversions,
		RevenueCents:        insights.RevenueCents,
		CPACents:            insights.CPACents,
		ROAS:                insights.ROAS,
		DryRun:              p.DryRun,
	}
	if p.DryRun {
		return res, nil
	}
	switch decision.Action {
	case "pause":
		if err := metaPauseCampaign(ctx, token, targetID); err != nil {
			return ScaleResult{}, err
		}
		res.Applied = true
	case "scale_up", "scale_down":
		var out struct {
			Success bool     `json:"success"`
			Error   *metaErr `json:"error"`
		}
		form := url.Values{"daily_budget": {strconv.FormatInt(decision.NewBudgetCents, 10)}}
		if err := metaPost(ctx, metaAdsBase+"/"+url.PathEscape(targetID), token, form, &out); err != nil {
			return ScaleResult{}, err
		}
		if out.Error != nil {
			return ScaleResult{}, fmt.Errorf("meta scale: %s", out.Error.Message)
		}
		res.Applied = true
	}
	return res, nil
}

// metaCampaignSpend reads spend from /{campaignID}/insights?fields=spend. Meta
// reports spend in the account currency's major unit as a string; it is converted
// to minor units (cents). No insights row (campaign hasn't spent) → 0.
func metaCampaignSpend(ctx context.Context, token, campaignID string) (int64, error) {
	if strings.TrimSpace(campaignID) == "" {
		return 0, nil
	}
	var out struct {
		Data []struct {
			Spend string `json:"spend"`
		} `json:"data"`
		Error *metaErr `json:"error"`
	}
	if err := metaGet(ctx, metaAdsBase+"/"+campaignID+"/insights?fields=spend", token, &out); err != nil {
		return 0, err
	}
	if out.Error != nil {
		return 0, fmt.Errorf("meta insights: %s", out.Error.Message)
	}
	if len(out.Data) == 0 {
		return 0, nil
	}
	dollars, err := strconv.ParseFloat(strings.TrimSpace(out.Data[0].Spend), 64)
	if err != nil || dollars < 0 {
		return 0, nil
	}
	return int64(dollars*100 + 0.5), nil
}

// metaPauseCampaign POSTs status=PAUSED to /{campaignID}.
func metaPauseCampaign(ctx context.Context, token, campaignID string) error {
	if strings.TrimSpace(campaignID) == "" {
		return fmt.Errorf("meta: campaign id required")
	}
	var out struct {
		Success bool     `json:"success"`
		Error   *metaErr `json:"error"`
	}
	if err := metaPost(ctx, metaAdsBase+"/"+campaignID, token, url.Values{"status": {"PAUSED"}}, &out); err != nil {
		return err
	}
	if out.Error != nil {
		return fmt.Errorf("meta pause: %s", out.Error.Message)
	}
	return nil
}

// ── bounded HTTP (token on the Authorization header only) ────────────────────

func metaPost(ctx context.Context, endpoint, token string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("%w: %v", errUpstream, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return adDo(req, out)
}

func metaGet(ctx context.Context, endpoint, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", errUpstream, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return adDo(req, out)
}

// adDo runs a bounded provider request and decodes the JSON body. A 401/403 is
// fail-closed as errNotConnected (the org's token is invalid/revoked — the
// connection is not usable); any other non-2xx or transport error is errUpstream.
// The body is bounded so a hostile edge cannot amplify memory.
func adDo(req *http.Request, out any) error {
	resp, err := adHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errUpstream, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errNotConnected
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%w: %d", errUpstream, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: decode: %v", errUpstream, err)
	}
	return nil
}

// ── LinkedIn Marketing REST API (v202611) campaign execution ─────────────────

// linkedinAcctID normalizes a LinkedIn sponsored account ref ("560774110" or
// "urn:li:sponsoredAccount:560774110") to its bare numeric id.
func linkedinAcctID(account string) string {
	a := strings.TrimSpace(account)
	a = strings.TrimPrefix(a, "urn:li:sponsoredAccount:")
	return strings.TrimSpace(a)
}

func linkedinObjective(objective string) string {
	switch strings.ToUpper(strings.TrimSpace(objective)) {
	case "WEBSITE_CONVERSIONS", "CONVERSIONS", "OUTCOME_SALES":
		return "WEBSITE_CONVERSIONS"
	case "LEAD_GENERATION", "LEADS", "OUTCOME_LEADS":
		return "LEAD_GENERATION"
	case "BRAND_AWARENESS", "AWARENESS", "OUTCOME_AWARENESS":
		return "BRAND_AWARENESS"
	case "ENGAGEMENT", "OUTCOME_ENGAGEMENT":
		return "ENGAGEMENT"
	case "VIDEO_VIEWS":
		return "VIDEO_VIEWS"
	default:
		return "WEBSITE_VISITS"
	}
}

func linkedinCampaignGroupURN(ctx context.Context, token, acctID string) (string, error) {
	var groups struct {
		Elements []struct {
			ID int64 `json:"id"`
		} `json:"elements"`
	}
	u := fmt.Sprintf("%s/adAccounts/%s/adCampaignGroups?q=search&count=1",
		strings.TrimRight(linkedinAdsBase, "/"), url.PathEscape(acctID))
	if _, err := linkedinReq(ctx, http.MethodGet, u, token, nil, nil, &groups); err != nil {
		return "", err
	}
	if len(groups.Elements) > 0 && groups.Elements[0].ID > 0 {
		return fmt.Sprintf("urn:li:sponsoredCampaignGroup:%d", groups.Elements[0].ID), nil
	}
	createBody := map[string]any{
		"account": "urn:li:sponsoredAccount:" + acctID,
		"name":    "Hanzo Campaigns",
		"status":  "ACTIVE",
	}
	var created struct {
		ID int64 `json:"id"`
	}
	hdr, err := linkedinReq(ctx, http.MethodPost,
		fmt.Sprintf("%s/adAccounts/%s/adCampaignGroups", strings.TrimRight(linkedinAdsBase, "/"), url.PathEscape(acctID)),
		token, nil, createBody, &created)
	if err != nil {
		return "", err
	}
	if id := strings.TrimSpace(hdr.Get("X-Restli-Id")); id != "" {
		return "urn:li:sponsoredCampaignGroup:" + id, nil
	}
	if created.ID > 0 {
		return fmt.Sprintf("urn:li:sponsoredCampaignGroup:%d", created.ID), nil
	}
	return "", fmt.Errorf("linkedin: campaign group creation returned no id")
}

// linkedinCreateCampaign creates a PAUSED Sponsored Campaign under the org's
// LinkedIn ad account so spend never starts silently before creatives are attached.
func linkedinCreateCampaign(ctx context.Context, token string, p PaidPlan) (PaidRef, error) {
	acctID := linkedinAcctID(p.Account)
	if acctID == "" {
		return PaidRef{}, fmt.Errorf("linkedin: ad account (account) is required")
	}
	groupURN, err := linkedinCampaignGroupURN(ctx, token, acctID)
	if err != nil {
		return PaidRef{}, err
	}
	budgetCents := p.BudgetCents
	if budgetCents < 1000 {
		budgetCents = 1000 // LinkedIn minimum daily budget ($10.00)
	}
	body := map[string]any{
		"account":       "urn:li:sponsoredAccount:" + acctID,
		"campaignGroup": groupURN,
		"name":          strings.TrimSpace(p.Name),
		"status":        "PAUSED",
		"type":          "SPONSORED_UPDATES",
		"costType":      "CPM",
		"objectiveType": linkedinObjective(p.Objective),
		"dailyBudget": map[string]string{
			"currencyCode": "USD",
			"amount":       fmt.Sprintf("%.2f", float64(budgetCents)/100.0),
		},
		"locale": map[string]string{"country": "US", "language": "en"},
	}
	var out struct {
		ID json.Number `json:"id"`
	}
	u := fmt.Sprintf("%s/adAccounts/%s/adCampaigns", strings.TrimRight(linkedinAdsBase, "/"), url.PathEscape(acctID))
	hdr, err := linkedinReq(ctx, http.MethodPost, u, token, nil, body, &out)
	if err != nil {
		return PaidRef{}, err
	}
	extID := strings.TrimSpace(hdr.Get("X-Restli-Id"))
	if extID == "" {
		extID = strings.TrimSpace(out.ID.String())
	}
	if extID == "" {
		return PaidRef{}, fmt.Errorf("linkedin create campaign returned no id")
	}
	return PaidRef{Platform: "linkedin", Account: acctID, ExternalID: extID, Status: "paused"}, nil
}

// linkedinCampaignSpend reads lifetime spend from /rest/adAnalytics for one
// sponsored campaign and converts costInLocalCurrency into minor units (cents).
func linkedinCampaignSpend(ctx context.Context, token, campaignID string) (int64, error) {
	id := strings.TrimPrefix(strings.TrimSpace(campaignID), "urn:li:sponsoredCampaign:")
	if id == "" {
		return 0, nil
	}
	urn := url.QueryEscape("urn:li:sponsoredCampaign:" + id)
	u := fmt.Sprintf("%s/adAnalytics?q=analytics&pivot=CAMPAIGN&dateRange=(start:(year:2020,month:1,day:1))&timeGranularity=ALL&campaigns=List(%s)&fields=costInLocalCurrency",
		strings.TrimRight(linkedinAdsBase, "/"), urn)
	var out struct {
		Elements []struct {
			CostInLocalCurrency string `json:"costInLocalCurrency"`
		} `json:"elements"`
	}
	if _, err := linkedinReq(ctx, http.MethodGet, u, token, nil, nil, &out); err != nil {
		return 0, err
	}
	var total int64
	for _, el := range out.Elements {
		dollars, err := strconv.ParseFloat(strings.TrimSpace(el.CostInLocalCurrency), 64)
		if err == nil && dollars > 0 {
			total += int64(dollars*100 + 0.5)
		}
	}
	return total, nil
}

// linkedinPauseCampaign issues a Rest.li PARTIAL_UPDATE setting status=PAUSED.
func linkedinPauseCampaign(ctx context.Context, token string, ref PaidRef) error {
	acctID := linkedinAcctID(ref.Account)
	campID := strings.TrimPrefix(strings.TrimSpace(ref.ExternalID), "urn:li:sponsoredCampaign:")
	if acctID == "" || campID == "" {
		return fmt.Errorf("linkedin: account and campaign id required")
	}
	u := fmt.Sprintf("%s/adAccounts/%s/adCampaigns/%s",
		strings.TrimRight(linkedinAdsBase, "/"), url.PathEscape(acctID), url.PathEscape(campID))
	patch := map[string]any{"patch": map[string]any{"$set": map[string]string{"status": "PAUSED"}}}
	_, err := linkedinReq(ctx, http.MethodPost, u, token, map[string]string{"X-RestLi-Method": "PARTIAL_UPDATE"}, patch, nil)
	return err
}

func linkedinReq(ctx context.Context, method, endpoint, token string, extraHeaders map[string]string, payload any, out any) (http.Header, error) {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("%w: encode: %v", errUpstream, err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUpstream, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("LinkedIn-Version", linkedinAdsVersion)
	req.Header.Set("X-Restli-Protocol-Version", "2.0.0")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := adHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUpstream, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, errNotConnected
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: %d", errUpstream, resp.StatusCode)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("%w: decode: %v", errUpstream, err)
		}
	}
	return resp.Header, nil
}

// ── Reddit Ads API v3 campaign execution ────────────────────────────────────

func redditObjective(objective string) string {
	switch strings.ToUpper(strings.TrimSpace(objective)) {
	case "CONVERSIONS", "WEBSITE_CONVERSIONS", "OUTCOME_SALES", "SALES":
		return "CONVERSIONS"
	case "AWARENESS", "BRAND_AWARENESS", "OUTCOME_AWARENESS", "IMPRESSIONS":
		return "IMPRESSIONS"
	case "APP_INSTALLS":
		return "APP_INSTALLS"
	case "VIDEO_VIEWS", "VIDEO_VIEWABLE_IMPRESSIONS":
		return "VIDEO_VIEWABLE_IMPRESSIONS"
	case "CATALOG_SALES":
		return "CATALOG_SALES"
	default:
		return "CLICKS"
	}
}

func redditConfiguredStatus(status string) string {
	if strings.EqualFold(strings.TrimSpace(status), "ACTIVE") {
		return "ACTIVE"
	}
	return "PAUSED"
}

func redditPlacements(placements []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, raw := range placements {
		switch strings.ToUpper(strings.TrimSpace(raw)) {
		case "FEED", "REDDIT":
			add("FEED")
		case "CONVERSATION", "COMMENTS":
			add("CONVERSATION")
		}
	}
	if len(out) == 0 {
		return []string{"FEED", "CONVERSATION"}
	}
	return out
}

func redditNeedsAdGroup(p PaidPlan) bool {
	return len(p.Placements) > 0 ||
		strings.TrimSpace(p.LandingURL) != "" ||
		strings.TrimSpace(p.CreativeBody) != "" ||
		strings.TrimSpace(p.CreativeID) != "" ||
		len(p.Targeting) > 0
}

// redditCreateCampaign creates a campaign (and optional AdGroup/Ad when placements
// or creative details are provided) via Reddit Ads API v3. Defaults to
// configured_status=PAUSED unless ACTIVE is explicitly requested.
func redditCreateCampaign(ctx context.Context, token string, p PaidPlan) (PaidRef, error) {
	acctID := strings.TrimSpace(p.Account)
	if acctID == "" {
		return PaidRef{}, fmt.Errorf("reddit: ad account (account) is required")
	}
	cfgStatus := redditConfiguredStatus(p.Status)
	budgetCents := p.DailyBudgetCents
	if budgetCents <= 0 {
		budgetCents = p.BudgetCents
	}
	campData := map[string]any{
		"name":              strings.TrimSpace(p.Name),
		"objective":         redditObjective(p.Objective),
		"configured_status": cfgStatus,
	}
	if budgetCents > 0 {
		campData["goal_type"] = "DAILY_SPEND"
		campData["goal_value"] = budgetCents * 10000 // micro-currency (1 cent = 10,000 micros)
	}
	var out struct {
		ID   string `json:"id"`
		Data *struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	u := fmt.Sprintf("%s/ad_accounts/%s/campaigns", strings.TrimRight(redditAdsBase, "/"), url.PathEscape(acctID))
	if err := redditReq(ctx, http.MethodPost, u, token, map[string]any{"data": campData}, &out); err != nil {
		return PaidRef{}, err
	}
	campID := strings.TrimSpace(out.ID)
	if out.Data != nil && strings.TrimSpace(out.Data.ID) != "" {
		campID = strings.TrimSpace(out.Data.ID)
	}
	if campID == "" {
		return PaidRef{}, fmt.Errorf("reddit create campaign returned no id")
	}

	refStatus := "paused"
	if cfgStatus == "ACTIVE" {
		refStatus = "live"
	}
	ref := PaidRef{Platform: "reddit", Account: acctID, ExternalID: campID, Status: refStatus}

	adGroupID := strings.TrimSpace(p.AdSetID)
	if adGroupID == "" && redditNeedsAdGroup(p) {
		agBudget := budgetCents
		if agBudget <= 0 {
			agBudget = 500 // $5.00/day safe floor
		}
		agData := map[string]any{
			"campaign_id":       campID,
			"name":              strings.TrimSpace(p.Name) + " AdGroup",
			"configured_status": cfgStatus,
			"bid_strategy":      "MAXIMIZE_VOLUME",
			"goal_type":         "DAILY_SPEND",
			"goal_value":        agBudget * 10000,
			"placements":        redditPlacements(p.Placements),
		}
		if len(p.Targeting) > 0 {
			agData["targeting"] = p.Targeting
		}
		var agOut struct {
			ID   string `json:"id"`
			Data *struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		agURL := fmt.Sprintf("%s/ad_accounts/%s/ad_groups", strings.TrimRight(redditAdsBase, "/"), url.PathEscape(acctID))
		if err := redditReq(ctx, http.MethodPost, agURL, token, map[string]any{"data": agData}, &agOut); err != nil {
			return PaidRef{}, err
		}
		if agOut.Data != nil && strings.TrimSpace(agOut.Data.ID) != "" {
			adGroupID = strings.TrimSpace(agOut.Data.ID)
		} else {
			adGroupID = strings.TrimSpace(agOut.ID)
		}
		if adGroupID == "" {
			return PaidRef{}, fmt.Errorf("reddit create ad_group returned no id")
		}
	}
	ref.AdSetID = adGroupID

	if adGroupID != "" && (strings.TrimSpace(p.LandingURL) != "" || strings.TrimSpace(p.CreativeBody) != "" || strings.TrimSpace(p.CreativeID) != "") {
		adData := map[string]any{
			"ad_group_id":       adGroupID,
			"name":              strings.TrimSpace(p.Name) + " Ad",
			"configured_status": cfgStatus,
		}
		if cid := strings.TrimSpace(p.CreativeID); cid != "" {
			adData["post_id"] = cid
			ref.CreativeID = cid
		}
		if u := strings.TrimSpace(p.LandingURL); u != "" {
			adData["click_url"] = u
		}
		if body := strings.TrimSpace(p.CreativeBody); body != "" {
			adData["headline"] = cmp.Or(strings.TrimSpace(p.CreativeTitle), strings.TrimSpace(p.Name))
			adData["body"] = body
		}
		var adOut struct {
			ID   string `json:"id"`
			Data *struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		adURL := fmt.Sprintf("%s/ad_accounts/%s/ads", strings.TrimRight(redditAdsBase, "/"), url.PathEscape(acctID))
		if err := redditReq(ctx, http.MethodPost, adURL, token, map[string]any{"data": adData}, &adOut); err != nil {
			return PaidRef{}, err
		}
		if adOut.Data != nil && strings.TrimSpace(adOut.Data.ID) != "" {
			ref.AdID = strings.TrimSpace(adOut.Data.ID)
		} else {
			ref.AdID = strings.TrimSpace(adOut.ID)
		}
	}
	return ref, nil
}

type redditReportRow struct {
	CampaignID                   string          `json:"campaign_id"`
	Spend                        json.RawMessage `json:"spend"`
	SpendMicro                   json.RawMessage `json:"spend_micro"`
	Conversions                  json.RawMessage `json:"conversions"`
	ConversionPurchaseClicks     json.RawMessage `json:"conversion_purchase_clicks"`
	ConversionSignUpClicks       json.RawMessage `json:"conversion_sign_up_clicks"`
	Revenue                      json.RawMessage `json:"revenue"`
	ConversionPurchaseTotalValue json.RawMessage `json:"conversion_purchase_total_value"`
	ROAS                         json.RawMessage `json:"roas"`
	CPA                          json.RawMessage `json:"cpa"`
}

func parseRedditMoneyCents(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		s = strings.Trim(s, `"`)
	}
	// Decimal representation in major currency units (dollars).
	if strings.Contains(s, ".") {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f <= 0 {
			return 0
		}
		return int64(f*100 + 0.5)
	}
	// Integer representation in Reddit micro-currency (1 USD = 1,000,000 micros).
	micros, err := strconv.ParseInt(s, 10, 64)
	if err != nil || micros <= 0 {
		return 0
	}
	return (micros + 5000) / 10000
}

func parseRedditInt64(raw json.RawMessage) int64 {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" || s == "null" {
		return 0
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil && v > 0 {
		return v
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		return int64(math.Round(f))
	}
	return 0
}

func parseRedditFloat(raw json.RawMessage) float64 {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" || s == "null" {
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0
	}
	return f
}

func redditReadMetrics(ctx context.Context, token string, ref PaidRef) (metaInsightMetrics, error) {
	acctID := strings.TrimSpace(ref.Account)
	campID := strings.TrimSpace(ref.ExternalID)
	if acctID == "" || campID == "" {
		return metaInsightMetrics{}, fmt.Errorf("reddit: ad account and campaign id required")
	}
	now := time.Now().UTC()
	reqBody := map[string]any{
		"data": map[string]any{
			"breakdowns": []string{"CAMPAIGN_ID"},
			"fields":     []string{"SPEND", "IMPRESSIONS", "CLICKS", "CONVERSION_PURCHASE_CLICKS", "CONVERSION_PURCHASE_TOTAL_VALUE", "CONVERSION_SIGN_UP_CLICKS"},
			"starts_at":  now.Add(-30 * 24 * time.Hour).Format(time.RFC3339),
			"ends_at":    now.Format(time.RFC3339),
			"filter":     map[string]any{"campaign_ids": []string{campID}},
		},
	}
	var respEnv struct {
		Data json.RawMessage `json:"data"`
	}
	u := fmt.Sprintf("%s/ad_accounts/%s/reports", strings.TrimRight(redditAdsBase, "/"), url.PathEscape(acctID))
	if err := redditReq(ctx, http.MethodPost, u, token, reqBody, &respEnv); err != nil {
		return metaInsightMetrics{}, err
	}
	var rows []redditReportRow
	if len(respEnv.Data) > 0 {
		var wrapped struct {
			Metrics []redditReportRow `json:"metrics"`
		}
		if json.Unmarshal(respEnv.Data, &wrapped) == nil && len(wrapped.Metrics) > 0 {
			rows = wrapped.Metrics
		} else {
			_ = json.Unmarshal(respEnv.Data, &rows)
		}
	}
	var m metaInsightMetrics
	for _, row := range rows {
		if row.CampaignID != "" && row.CampaignID != campID {
			continue
		}
		if sc := parseRedditMoneyCents(row.SpendMicro); sc > 0 {
			m.SpendCents += sc
		} else {
			m.SpendCents += parseRedditMoneyCents(row.Spend)
		}
		if c := parseRedditInt64(row.Conversions); c > 0 {
			m.Conversions += c
		} else {
			m.Conversions += parseRedditInt64(row.ConversionPurchaseClicks) + parseRedditInt64(row.ConversionSignUpClicks)
		}
		if rv := parseRedditMoneyCents(row.ConversionPurchaseTotalValue); rv > 0 {
			m.RevenueCents += rv
		} else {
			m.RevenueCents += parseRedditMoneyCents(row.Revenue)
		}
		if m.ROAS == 0 {
			m.ROAS = parseRedditFloat(row.ROAS)
		}
		if m.CPACents == 0 {
			m.CPACents = parseRedditMoneyCents(row.CPA)
		}
	}
	if m.Conversions > 0 && m.SpendCents > 0 {
		m.CPACents = m.SpendCents / m.Conversions
	}
	if m.SpendCents > 0 && m.RevenueCents > 0 {
		m.ROAS = math.Round((float64(m.RevenueCents)/float64(m.SpendCents))*100) / 100
	}
	return m, nil
}

// redditCampaignSpend reads campaign spend via Reddit Ads v3 reports and
// converts micro-currency into minor units (cents).
func redditCampaignSpend(ctx context.Context, token string, ref PaidRef) (int64, error) {
	m, err := redditReadMetrics(ctx, token, ref)
	if err != nil {
		return 0, err
	}
	return m.SpendCents, nil
}

// redditPauseCampaign PATCHes configured_status=PAUSED on /campaigns/{id}.
func redditPauseCampaign(ctx context.Context, token string, ref PaidRef) error {
	campID := strings.TrimSpace(ref.ExternalID)
	if campID == "" {
		return fmt.Errorf("reddit: campaign id required")
	}
	u := fmt.Sprintf("%s/campaigns/%s", strings.TrimRight(redditAdsBase, "/"), url.PathEscape(campID))
	payload := map[string]any{"data": map[string]any{"configured_status": "PAUSED"}}
	return redditReq(ctx, http.MethodPatch, u, token, payload, nil)
}

// redditScaleCampaign reads live Reddit Ads v3 metrics, evaluates the bounded
// scaling rule, and updates goal_value (or pauses) on the ad group or campaign.
func redditScaleCampaign(ctx context.Context, token string, p ScalePlan) (ScaleResult, error) {
	acctID := strings.TrimSpace(p.Account)
	campID := strings.TrimSpace(p.ExternalID)
	adGroupID := strings.TrimSpace(p.AdSetID)
	if acctID == "" || campID == "" {
		return ScaleResult{}, fmt.Errorf("reddit: ad account and campaign id required")
	}
	metrics, err := redditReadMetrics(ctx, token, PaidRef{Platform: "reddit", Account: acctID, ExternalID: campID})
	if err != nil {
		return ScaleResult{}, err
	}
	decision := EvaluateScalingRule(ScalingInput{
		CurrentBudgetCents:        p.CurrentBudgetCents,
		RequestedDailyBudgetCents: p.DailyBudgetCents,
		SpendCents:                metrics.SpendCents,
		Conversions:               metrics.Conversions,
		RevenueCents:              metrics.RevenueCents,
		CPACents:                  metrics.CPACents,
		ROAS:                      metrics.ROAS,
		TargetCPACents:            p.TargetCPACents,
		MaxDailyBudgetCents:       p.MaxDailyBudgetCents,
		ScaleFactor:               p.ScaleFactor,
		MinROAS:                   p.MinROAS,
	})
	res := ScaleResult{
		Platform:            "reddit",
		Account:             acctID,
		ExternalID:          campID,
		AdSetID:             adGroupID,
		Action:              decision.Action,
		Reason:              decision.Reason,
		PreviousBudgetCents: p.CurrentBudgetCents,
		NewBudgetCents:      decision.NewBudgetCents,
		SpendCents:          metrics.SpendCents,
		Conversions:         metrics.Conversions,
		RevenueCents:        metrics.RevenueCents,
		CPACents:            metrics.CPACents,
		ROAS:                metrics.ROAS,
		DryRun:              p.DryRun,
	}
	if p.DryRun {
		return res, nil
	}
	switch decision.Action {
	case "pause":
		if err := redditPauseCampaign(ctx, token, PaidRef{Platform: "reddit", Account: acctID, ExternalID: campID}); err != nil {
			return ScaleResult{}, err
		}
		res.Applied = true
	case "scale_up", "scale_down":
		var u string
		if adGroupID != "" {
			u = fmt.Sprintf("%s/ad_groups/%s", strings.TrimRight(redditAdsBase, "/"), url.PathEscape(adGroupID))
		} else {
			u = fmt.Sprintf("%s/campaigns/%s", strings.TrimRight(redditAdsBase, "/"), url.PathEscape(campID))
		}
		payload := map[string]any{
			"data": map[string]any{
				"goal_type":  "DAILY_SPEND",
				"goal_value": decision.NewBudgetCents * 10000,
			},
		}
		if err := redditReq(ctx, http.MethodPatch, u, token, payload, nil); err != nil {
			return ScaleResult{}, err
		}
		res.Applied = true
	}
	return res, nil
}

func redditReq(ctx context.Context, method, endpoint, token string, payload any, out any) error {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("%w: encode: %v", errUpstream, err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("%w: %v", errUpstream, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", redditAdsUserAgent)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return adDo(req, out)
}
