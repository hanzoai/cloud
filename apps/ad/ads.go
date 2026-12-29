package ad

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

const (
	// maxField caps a single text field so an unbounded body can't amplify the
	// shared DB or a list response. AdCampaign fields are short labels.
	maxField = 1024
	// defaultLimit / maxLimit bound list responses.
	defaultLimit = 200
	maxLimit     = 1000
)

// platforms is the ad-network vocabulary. A create/update with an unknown
// platform is rejected; empty defaults to meta.
var platforms = map[string]bool{
	"meta": true, "google": true, "tiktok": true, "x": true, "reddit": true, "linkedin": true,
}

// statuses is the campaign lifecycle. Empty defaults to draft.
var statuses = map[string]bool{
	"draft": true, "active": true, "paused": true, "completed": true,
}

// state is ads' own data; shared deps (logger, brand) live in the embedded
// cloud.Base, reached as s.Log / s.Brand.
type state struct {
	store *Store
}

// mounted is the active service so Shutdown can release the store.
var mounted *cloud.Service[state]

// Mount wires the ads surface onto app per HIP-0106. It keeps a package global
// (mounted) for Shutdown, so it constructs the Service value directly — the same
// "complex flavour" clients/crm uses.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("ad: nil app")
	}
	if cloud.DataDir() == "" {
		return fmt.Errorf("ad.Use:  empty DataDir")
	}
	store, err := openStore(cloud.DataDir())
	if err != nil {
		return fmt.Errorf("ad.Use:  open store: %w", err)
	}
	b := cloud.NewBase(deps, "ad")
	s := &cloud.Service[state]{Base: b, State: state{store: store}}
	mounted = s

	routes(app, s)

	b.Log.Info("ads mounted", "brand", cloud.Brand())
	return nil
}

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches the published document
// and the MCP tool list — Go drops comments at compile time. Run by
// `make -C apps/ads openapi`.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

// routes registers the ads surface: the campaign CRUD + the summary roll-up.
//
// Every route but one is a TYPED op — one registry entry, which is what the
// OpenAPI operation, the MCP tool, the CLI command and every generated SDK
// method are projected from. The exception is named at its registration below.
func routes(app cloud.Router, s *cloud.Service[state]) {
	// A typed op receives only a context, so the validated org it reads is parked
	// there by cloud.Bridge. This subsystem does not install it: the program's
	// composer does, once at the root, after the identity check that mints the org
	// and before any subsystem registers a route — an order only the composer can
	// hold.

	// Ops are declared ON THE GROUP: every *zip.Group is an OpTarget, and the op's
	// path is the group's prefix composed with the leaf — the identity every
	// projection keys on, resolved the same way by zipdoc.
	o := ops{s: s}

	g := app.Group("/v1/ad")
	g.Get("/summary", o.summary)

	g.Get("/campaigns", o.listCampaigns)
	g.Post("/campaigns", o.createCampaign, zip.WithStatus(http.StatusCreated))
	g.Get("/campaigns/:id", o.getCampaign)
	g.Put("/campaigns/:id", o.updateCampaign)
	g.Delete("/campaigns/:id", o.deleteCampaign)
	g.Post("/campaigns/:id/scale", o.scaleCampaign)

	// UNTYPED BY DESIGN — launch is deliberately BODY-TOLERANT. Its optional
	// {account} body is read with the Bind error DISCARDED
	// (`_ = c.Bind(&body)`, launchCampaign below), so a malformed or non-JSON
	// body launches the campaign on the stored account and answers 200 today. A
	// typed op cannot express that: zip v1.18.11's op.invoke unconditionally
	// jsonenc.Unmarshals any non-empty body and returns ErrBadRequest on failure
	// (zip/typed.go:239-243), turning that 200 into a 400. It converts when zip
	// can declare a body-tolerant op; until then this route publishes its address
	// and nothing else. apps/ad/typed_wire_test.go holds it as a CLOSED list.
	g.Raw(http.MethodPost, "/campaigns/:id/launch", cloud.Handle(s, launchCampaign))
}

// launch's prose, declared beside the wire fact that keeps it untyped. A typed
// op's prose is lifted from its doc comment by zipdoc; this route has no typed op
// to lift from, so without a Describe it publishes an operationId and nothing
// else — an SDK method that cannot explain itself and a CLI command with no help
// text. Declared through the same registry Register uses, so it renders only
// while the router actually serves the route.
func init() {
	spec.Describe("/v1/ad/campaigns/:id/launch", http.MethodPost,
		"Run one of your stored campaigns on its ad network",
		"Creates the campaign on its platform under the CALLER ORG'S own connected ad account, "+
			"records the provider campaign id, flips the stored campaign to active and answers the "+
			"updated record. No ad-network token is held here: it is resolved from KMS through the "+
			"org's connector at launch time, BEFORE any provider call, so an org that has not "+
			"connected that platform gets 424 and no spend can ever start on a connection the org "+
			"did not make. Meta, Reddit, and LinkedIn are executed for real; a campaign on a platform "+
			"whose provider is not wired yet answers 501 even when the connector is connected, and an "+
			"edge failure at the platform is 502. The optional body overrides target account, "+
			"placements, creative, landing URL, page ID, or targeting for this launch and is TOLERANT "+
			"— a malformed or non-JSON body is ignored and the campaign launches on its stored "+
			"settings rather than being refused. A campaign id another org owns reads as not found.")
}

// ops binds the store to the typed ads ops. A TypedHandler is
// func(context.Context, *In) (*Out, error) — no parameter for the service — so it
// arrives as a RECEIVER and every op is a method value, which is also the only
// bound form cmd/zipdoc can lift prose from.
type ops struct{ s *cloud.Service[state] }

// ---- shared helpers (mirror clients/crm) ----

func idParam(c *zip.Ctx) string { return strings.TrimSpace(c.Param("id")) }

// clampLimit bounds a requested page size to (0, maxLimit], defaulting anything
// that is not a positive integer. A query value zip could not parse as an int
// arrives here as 0, which is exactly the "absent or unusable" case the untyped
// strconv.Atoi branch answered with the default — so the wire is unchanged.
func clampLimit(n int) int {
	if n <= 0 {
		return defaultLimit
	}
	if n > maxLimit {
		return maxLimit
	}
	return n
}

// normPlatform lower-cases + defaults (empty → meta) and validates against the
// fixed vocabulary.
func normPlatform(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "meta", true
	}
	return v, platforms[v]
}

// normStatus lower-cases + defaults (empty → draft) and validates against the
// fixed lifecycle vocabulary.
func normStatus(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "draft", true
	}
	return v, statuses[v]
}

// nonNeg clamps a signed amount to >= 0 (budget/spend are minor units, never negative).
func nonNeg(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

// normPlacements trims, lower-cases, deduplicates, and caps placement tokens.
func normPlacements(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	const maxPlacements = 16
	out := make([]string, 0, min(len(in), maxPlacements))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		v := strings.ToLower(text.Trim(raw, 64))
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) >= maxPlacements {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func nonNegFloat(f float64) float64 {
	if f < 0 {
		return 0
	}
	return f
}

// mapErr maps a store sentinel error to the right HTTP error. Non-sentinel errors
// become a 500 with the wrapped message.
func mapErr(err error, notFoundMsg string) error {
	switch err {
	case errNotFound:
		return zip.ErrNotFound(notFoundMsg)
	case errConflict:
		return zip.ErrConflict("already exists")
	default:
		return zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
}

// ---- campaigns ----

// campaignRef addresses one campaign. The id is the path segment: the URL is the
// addressing authority, so it binds from there whatever a body says — which is
// also what the untyped handlers did, reading c.Param("id") and ignoring any
// body id. `json:"-"` keeps it out of the body entirely, so a request cannot
// even name a second target.
type campaignRef struct {
	// ID is the campaign to act on, from the path.
	ID string `json:"-" url:"id"`
}

// campaignInput is the user-owned half of a campaign — everything a create or an
// update reads off the wire. The server owns the rest (id, org, externalId,
// createdAt, updatedAt) and a request property the server always discards is one
// a generated client should never offer, so they are absent here rather than
// present-and-ignored the way binding the whole row made them.
//
// `url:"-"` on every field is what keeps this a BODY: zip's binder fills an In
// field from the query string as well as the body, and these routes have never
// taken a campaign's fields there — without the opt-out `?status=active` would
// silently overwrite what the body asked for.
type campaignInput struct {
	// Name is the campaign's display label. Required; trimmed and bounded to 1024 bytes.
	Name string `json:"name" url:"-"`
	// Platform is the ad network: meta, google, tiktok, x, reddit or linkedin. Empty defaults to meta.
	Platform string `json:"platform" url:"-"`
	// Account is the provider ad-account this campaign runs on (Meta act_<id>, Reddit account id, LinkedIn sponsored account). Optional.
	Account string `json:"account" url:"-"`
	// Placements lists target ad surfaces (e.g. facebook, instagram, reddit). Optional.
	Placements []string `json:"placements" url:"-"`
	// AdSetID is an existing provider ad set or ad group identifier. Optional.
	AdSetID string `json:"adset_id" url:"-"`
	// CreativeID is an existing provider creative identifier. Optional.
	CreativeID string `json:"creative_id" url:"-"`
	// PageID is the Facebook Page identifier used to publish Meta ad creatives. Optional.
	PageID string `json:"page_id" url:"-"`
	// LandingURL is the destination URL promoted by the campaign's ad creatives. Optional.
	LandingURL string `json:"landing_url" url:"-"`
	// TargetCPACents is the target CPA threshold in MINOR units (cents) for automated scaling rules. Optional.
	TargetCPACents int64 `json:"target_cpa_cents" url:"-"`
	// MaxDailyBudgetCents is the hard ceiling on daily budget in MINOR units (cents) during scaling. Optional.
	MaxDailyBudgetCents int64 `json:"max_daily_budget_cents" url:"-"`
	// ScaleFactor is the multiplier applied when scaling budget up or down (e.g. 1.20). Optional.
	ScaleFactor float64 `json:"scale_factor" url:"-"`
	// Status is the lifecycle state: draft, active, paused or completed. Empty defaults to draft.
	Status string `json:"status" url:"-"`
	// Objective is the campaign goal as the provider names it. Optional, bounded to 1024 bytes.
	Objective string `json:"objective" url:"-"`
	// Budget is the campaign budget in MINOR units (cents). Negative values clamp to 0.
	Budget int64 `json:"budget" url:"-"`
	// Spend is the amount spent so far in MINOR units (cents). Negative values clamp to 0.
	Spend int64 `json:"spend" url:"-"`
}

// updateCampaignIn is campaignInput addressed at one existing campaign.
//
// The fields are spelled out rather than embedded because zipdoc keys a field's
// prose on the OUTER type's name, so an embedded carrier publishes its shape
// with no prose on any field of it.
type updateCampaignIn struct {
	// ID is the campaign to update, from the path.
	ID string `json:"-" url:"id"`
	// Name is the campaign's display label. Required; trimmed and bounded to 1024 bytes.
	Name string `json:"name" url:"-"`
	// Platform is the ad network: meta, google, tiktok, x, reddit or linkedin. Empty defaults to meta.
	Platform string `json:"platform" url:"-"`
	// Account is the provider ad-account this campaign runs on (Meta act_<id>, Reddit account id, LinkedIn sponsored account). Optional.
	Account string `json:"account" url:"-"`
	// Placements lists target ad surfaces (e.g. facebook, instagram, reddit). Optional.
	Placements []string `json:"placements" url:"-"`
	// AdSetID is an existing provider ad set or ad group identifier. Optional.
	AdSetID string `json:"adset_id" url:"-"`
	// CreativeID is an existing provider creative identifier. Optional.
	CreativeID string `json:"creative_id" url:"-"`
	// PageID is the Facebook Page identifier used to publish Meta ad creatives. Optional.
	PageID string `json:"page_id" url:"-"`
	// LandingURL is the destination URL promoted by the campaign's ad creatives. Optional.
	LandingURL string `json:"landing_url" url:"-"`
	// TargetCPACents is the target CPA threshold in MINOR units (cents) for automated scaling rules. Optional.
	TargetCPACents int64 `json:"target_cpa_cents" url:"-"`
	// MaxDailyBudgetCents is the hard ceiling on daily budget in MINOR units (cents) during scaling. Optional.
	MaxDailyBudgetCents int64 `json:"max_daily_budget_cents" url:"-"`
	// ScaleFactor is the multiplier applied when scaling budget up or down (e.g. 1.20). Optional.
	ScaleFactor float64 `json:"scale_factor" url:"-"`
	// Status is the lifecycle state: draft, active, paused or completed. Empty defaults to draft.
	Status string `json:"status" url:"-"`
	// Objective is the campaign goal as the provider names it. Optional, bounded to 1024 bytes.
	Objective string `json:"objective" url:"-"`
	// Budget is the campaign budget in MINOR units (cents). Negative values clamp to 0.
	Budget int64 `json:"budget" url:"-"`
	// Spend is the amount spent so far in MINOR units (cents). Negative values clamp to 0.
	Spend int64 `json:"spend" url:"-"`
}

// scaleCampaignIn evaluates automated scaling rules and/or adjusts daily budget
// for a launched campaign.
type scaleCampaignIn struct {
	// ID is the campaign to scale, from the path.
	ID string `json:"-" url:"id"`
	// DailyBudgetCents sets an explicit target daily budget in MINOR units (cents), clamped to max_daily_budget_cents when configured.
	DailyBudgetCents int64 `json:"daily_budget_cents" url:"-"`
	// TargetCPACents overrides the campaign's stored target CPA in MINOR units (cents) for this scaling evaluation.
	TargetCPACents int64 `json:"target_cpa_cents" url:"-"`
	// MaxDailyBudgetCents overrides the campaign's hard upper ceiling on daily budget in MINOR units (cents).
	MaxDailyBudgetCents int64 `json:"max_daily_budget_cents" url:"-"`
	// ScaleFactor overrides the bounded multiplier used when scaling budget up or down (e.g. 1.25).
	ScaleFactor float64 `json:"scale_factor" url:"-"`
	// MinROAS specifies the minimum acceptable return on ad spend (revenue / spend) before scaling down or pausing.
	MinROAS float64 `json:"min_roas" url:"-"`
	// DryRun evaluates rules and reads live insights without mutating the provider or stored campaign when true.
	DryRun bool `json:"dry_run" url:"-"`
}

// adScaleOut reports the scaling evaluation, live provider insights, and updated campaign.
type adScaleOut struct {
	// Campaign is the stored campaign row after applying (or previewing) the scaling action.
	Campaign AdCampaign `json:"campaign"`
	// Action is the rule outcome: scale_up, scale_down, pause or hold.
	Action string `json:"action"`
	// Reason explains why the scaling rule chose this action.
	Reason string `json:"reason"`
	// PreviousBudgetCents is the campaign budget in MINOR units (cents) before scaling.
	PreviousBudgetCents int64 `json:"previous_budget_cents"`
	// NewBudgetCents is the resulting daily budget in MINOR units (cents).
	NewBudgetCents int64 `json:"new_budget_cents"`
	// SpendCents is the live provider-reported spend in MINOR units (cents).
	SpendCents int64 `json:"spend_cents"`
	// Conversions is the live provider-reported conversion count used in CPA evaluation.
	Conversions int64 `json:"conversions"`
	// CPACents is the observed cost per acquisition in MINOR units (cents), or 0 when conversions is 0.
	CPACents int64 `json:"cpa_cents"`
	// ROAS is the observed return on ad spend ratio (revenue / spend).
	ROAS float64 `json:"roas"`
	// DryRun is true when the call evaluated rules without applying changes.
	DryRun bool `json:"dry_run"`
	// Applied is true when a budget update or pause was executed against the ad provider.
	Applied bool `json:"applied"`
}

// listCampaignsIn narrows the org's campaign listing. Both fields come from the
// query string.
type listCampaignsIn struct {
	// Status filters to one lifecycle state (draft, active, paused, completed).
	// Empty returns every campaign the org has.
	Status string `json:"status"`
	// Limit caps how many campaigns come back: default 200, maximum 1000. A
	// value that is not a positive integer reads as the default.
	Limit int `json:"limit"`
}

// campaignList is the org's campaigns as one listing answers them.
type campaignList struct {
	// Data is the matching campaigns, newest-updated first.
	Data []AdCampaign `json:"data"`
}

// adSummary is the org's ad spend at a glance. Amounts are MINOR units (cents).
type adSummary struct {
	// Active is how many of those campaigns are in the active state.
	Active int `json:"active"`
	// Budget is the summed budget of every campaign in the org, in cents.
	Budget int64 `json:"budget"`
	// Campaigns is how many campaigns the org has, in every state.
	Campaigns int `json:"campaigns"`
	// Spend is the summed spend of every campaign in the org, in cents.
	Spend int64 `json:"spend"`
}

// createCampaign registers a new ad campaign for the caller's org and answers
// 201 with the stored row. It only records the campaign — nothing is sent to the
// ad network until POST /v1/ad/campaigns/{id}/launch runs it. The org is
// stamped by the server from the validated principal, so a body can never place
// a campaign in another tenant.
//
// Example: {"name": "Spring Launch", "platform": "meta", "objective": "conversions", "budget": 50000}
func (o ops) createCampaign(ctx context.Context, in *campaignInput) (*AdCampaign, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	name := text.Trim(in.Name, maxField)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	platform, okPl := normPlatform(in.Platform)
	if !okPl {
		return nil, zip.ErrBadRequest("platform must be one of meta, google, tiktok, x, reddit, linkedin")
	}
	status, okSt := normStatus(in.Status)
	if !okSt {
		return nil, zip.ErrBadRequest("status must be one of draft, active, paused, completed")
	}
	now := time.Now().Unix()
	camp := AdCampaign{
		ID: mint.ID("camp"), Org: org, Name: name, Platform: platform, Account: text.Trim(in.Account, maxField),
		Placements: normPlacements(in.Placements), AdSetID: text.Trim(in.AdSetID, maxField),
		CreativeID: text.Trim(in.CreativeID, maxField), PageID: text.Trim(in.PageID, maxField),
		LandingURL: text.Trim(in.LandingURL, maxField), TargetCPACents: nonNeg(in.TargetCPACents),
		MaxDailyBudgetCents: nonNeg(in.MaxDailyBudgetCents), ScaleFactor: nonNegFloat(in.ScaleFactor),
		Status: status, Objective: text.Trim(in.Objective, maxField), Budget: nonNeg(in.Budget), Spend: nonNeg(in.Spend),
		CreatedAt: now, UpdatedAt: now,
	}
	saved, err := o.s.State.store.CreateCampaign(ctx, camp)
	if err != nil {
		return nil, mapErr(err, "")
	}
	return &saved, nil
}

// listCampaigns returns the caller org's ad campaigns, most recently updated
// first, optionally narrowed to one lifecycle status. The listing is bounded by
// the org: another tenant's campaigns are not reachable from here at all.
//
// Example: {"status": "active", "limit": 50}
func (o ops) listCampaigns(ctx context.Context, in *listCampaignsIn) (*campaignList, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	status := strings.ToLower(strings.TrimSpace(in.Status))
	rows, err := o.s.State.store.ListCampaigns(ctx, org, status, clampLimit(in.Limit))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list: %v", err)
	}
	return &campaignList{Data: rows}, nil
}

// getCampaign returns one of the caller org's campaigns. An id another org owns
// reads as not found, so the response cannot confirm that it exists.
//
// Example: {"id": "camp_2f9c1d"}
func (o ops) getCampaign(ctx context.Context, in *campaignRef) (*AdCampaign, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	camp, err := o.s.State.store.GetCampaign(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mapErr(err, "campaign not found")
	}
	return &camp, nil
}

// updateCampaign replaces the user-owned fields of one of the caller org's
// campaigns and answers the stored row. It is a full replace, not a patch: every
// field is written from the request, so an omitted one is cleared. externalId is
// launch-owned and is never touched here, so editing a campaign cannot break its
// link to a live provider execution.
//
// Example: {"id": "camp_2f9c1d", "name": "Spring Launch", "platform": "meta", "status": "paused", "budget": 75000}
func (o ops) updateCampaign(ctx context.Context, in *updateCampaignIn) (*AdCampaign, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	name := text.Trim(in.Name, maxField)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	platform, okPl := normPlatform(in.Platform)
	if !okPl {
		return nil, zip.ErrBadRequest("platform must be one of meta, google, tiktok, x, reddit, linkedin")
	}
	status, okSt := normStatus(in.Status)
	if !okSt {
		return nil, zip.ErrBadRequest("status must be one of draft, active, paused, completed")
	}
	camp := AdCampaign{
		ID: strings.TrimSpace(in.ID), Org: org, Name: name, Platform: platform, Account: text.Trim(in.Account, maxField),
		Placements: normPlacements(in.Placements), AdSetID: text.Trim(in.AdSetID, maxField),
		CreativeID: text.Trim(in.CreativeID, maxField), PageID: text.Trim(in.PageID, maxField),
		LandingURL: text.Trim(in.LandingURL, maxField), TargetCPACents: nonNeg(in.TargetCPACents),
		MaxDailyBudgetCents: nonNeg(in.MaxDailyBudgetCents), ScaleFactor: nonNegFloat(in.ScaleFactor),
		Status: status, Objective: text.Trim(in.Objective, maxField), Budget: nonNeg(in.Budget), Spend: nonNeg(in.Spend),
		UpdatedAt: time.Now().Unix(),
	}
	saved, err := o.s.State.store.UpdateCampaign(ctx, camp)
	if err != nil {
		return nil, mapErr(err, "campaign not found")
	}
	return &saved, nil
}

// deleteCampaign removes one of the caller org's campaigns and answers 204 with
// no body. It deletes the stored record only: a campaign already launched keeps
// running on the ad network, which must be stopped there. An id another org owns
// reads as not found.
//
// Example: {"id": "camp_2f9c1d"}
func (o ops) deleteCampaign(ctx context.Context, in *campaignRef) (*cloud.Unit, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	deleted, err := o.s.State.store.DeleteCampaign(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "delete: %v", err)
	}
	if !deleted {
		return nil, zip.ErrNotFound("campaign not found")
	}
	return nil, nil
}

// scaleCampaign evaluates live provider insights (CPA/ROAS/spend) and applies
// a bounded daily budget adjustment or safety pause on overspend/underperformance
// for one launched campaign belonging to the caller's org.
//
// Example: {"id": "camp_2f9c1d", "target_cpa_cents": 2500, "max_daily_budget_cents": 100000, "scale_factor": 1.25}
func (o ops) scaleCampaign(ctx context.Context, in *scaleCampaignIn) (*adScaleOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	camp, err := o.s.State.store.GetCampaign(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mapErr(err, "campaign not found")
	}
	if strings.TrimSpace(camp.ExternalID) == "" {
		return nil, zip.ErrBadRequest("campaign must be launched before scaling")
	}
	targetCPA := nonNeg(in.TargetCPACents)
	if targetCPA == 0 {
		targetCPA = camp.TargetCPACents
	}
	maxDaily := nonNeg(in.MaxDailyBudgetCents)
	if maxDaily == 0 {
		maxDaily = camp.MaxDailyBudgetCents
	}
	scaleFactor := nonNegFloat(in.ScaleFactor)
	if scaleFactor == 0 {
		scaleFactor = camp.ScaleFactor
	}
	res, serr := ScalePaid(ctx, org, ScalePlan{
		Platform:            camp.Platform,
		Account:             camp.Account,
		ExternalID:          camp.ExternalID,
		AdSetID:             camp.AdSetID,
		CurrentBudgetCents:  camp.Budget,
		DailyBudgetCents:    nonNeg(in.DailyBudgetCents),
		TargetCPACents:      targetCPA,
		MaxDailyBudgetCents: maxDaily,
		ScaleFactor:         scaleFactor,
		MinROAS:             nonNegFloat(in.MinROAS),
		DryRun:              in.DryRun,
	})
	if serr != nil {
		return nil, mapProviderErr(serr)
	}
	updated := camp
	if !in.DryRun && res.Applied {
		nextStatus := camp.Status
		if res.Action == "pause" {
			nextStatus = "paused"
		}
		nextBudget := camp.Budget
		if res.NewBudgetCents > 0 && res.Action != "pause" {
			nextBudget = res.NewBudgetCents
		}
		nextSpend := max(camp.Spend, res.SpendCents)
		saved, uerr := o.s.State.store.ApplyScale(ctx, org, camp.ID, nextBudget, nextStatus, nextSpend, targetCPA, maxDaily, scaleFactor, time.Now().Unix())
		if uerr != nil {
			return nil, mapErr(uerr, "campaign not found")
		}
		updated = saved
	}
	return &adScaleOut{
		Campaign:            updated,
		Action:              res.Action,
		Reason:              res.Reason,
		PreviousBudgetCents: res.PreviousBudgetCents,
		NewBudgetCents:      res.NewBudgetCents,
		SpendCents:          res.SpendCents,
		Conversions:         res.Conversions,
		CPACents:            res.CPACents,
		ROAS:                res.ROAS,
		DryRun:              res.DryRun,
		Applied:             res.Applied,
	}, nil
}

// ---- launch (consumes the connector plane) ----

// launchCampaign runs a stored ad campaign on its provider using the ORG'S
// connected ad-account token. It is the standalone proof that /v1/ad consumes the
// connector plane: no token is held here — LaunchPaid (provider.go) resolves it
// from KMS through provider.TokenFor and FAILS CLOSED when the org has not
// connected the platform (424), so a launch can never spend on a connection the
// org did not make. On success the provider campaign id is recorded (MarkLaunched)
// and the campaign goes active. An optional body sets/overrides the target ad
// account, placements, creative, landing URL, page ID, or targeting for the launch.
func launchCampaign(s *cloud.Service[state], c *zip.Ctx) error {
	org, ok := principal.Org(c)
	if !ok {
		return principal.Refused(c)
	}
	camp, err := s.State.store.GetCampaign(c.Context(), org, idParam(c))
	if err != nil {
		return mapErr(err, "campaign not found")
	}
	var body struct {
		Account          string         `json:"account"`
		Placements       []string       `json:"placements"`
		AdSetID          string         `json:"adset_id"`
		CreativeID       string         `json:"creative_id"`
		PageID           string         `json:"page_id"`
		InstagramActorID string         `json:"instagram_actor_id"`
		LandingURL       string         `json:"landing_url"`
		CreativeTitle    string         `json:"creative_title"`
		CreativeBody     string         `json:"creative_body"`
		ImageURL         string         `json:"image_url"`
		OptimizationGoal string         `json:"optimization_goal"`
		BillingEvent     string         `json:"billing_event"`
		DailyBudgetCents int64          `json:"daily_budget_cents"`
		Status           string         `json:"status"`
		Targeting        map[string]any `json:"targeting"`
	}
	_ = c.Bind(&body)
	account := text.Trim(body.Account, maxField)
	if account == "" {
		account = camp.Account
	}
	placements := normPlacements(body.Placements)
	if len(placements) == 0 {
		placements = camp.Placements
	}
	adsetID := text.Trim(body.AdSetID, maxField)
	if adsetID == "" {
		adsetID = camp.AdSetID
	}
	creativeID := text.Trim(body.CreativeID, maxField)
	if creativeID == "" {
		creativeID = camp.CreativeID
	}
	pageID := text.Trim(body.PageID, maxField)
	if pageID == "" {
		pageID = camp.PageID
	}
	landingURL := text.Trim(body.LandingURL, maxField)
	if landingURL == "" {
		landingURL = camp.LandingURL
	}
	ref, lerr := LaunchPaid(c.Context(), org, PaidPlan{
		Platform:         camp.Platform,
		Account:          account,
		Name:             camp.Name,
		Objective:        camp.Objective,
		BudgetCents:      camp.Budget,
		DailyBudgetCents: nonNeg(body.DailyBudgetCents),
		Placements:       placements,
		AdSetID:          adsetID,
		CreativeID:       creativeID,
		PageID:           pageID,
		InstagramActorID: text.Trim(body.InstagramActorID, maxField),
		LandingURL:       landingURL,
		CreativeTitle:    text.Trim(body.CreativeTitle, maxField),
		CreativeBody:     text.Trim(body.CreativeBody, maxField),
		ImageURL:         text.Trim(body.ImageURL, maxField),
		OptimizationGoal: text.Trim(body.OptimizationGoal, maxField),
		BillingEvent:     text.Trim(body.BillingEvent, maxField),
		Status:           text.Trim(body.Status, maxField),
		Targeting:        body.Targeting,
	})
	if lerr != nil {
		return mapProviderErr(lerr)
	}
	saved, err := s.State.store.MarkLaunchedWithAssets(
		c.Context(), org, camp.ID, ref.Account, ref.ExternalID, ref.AdSetID, ref.CreativeID, placements, time.Now().Unix(),
	)
	if err != nil {
		return mapErr(err, "campaign not found")
	}
	return c.JSON(http.StatusOK, saved)
}

// mapProviderErr renders a provider-execution error as the honest HTTP status: a
// missing/rejected connection is 424 (connect the account first), an unwired
// platform is 501, a transient edge failure is 502.
func mapProviderErr(err error) error {
	switch {
	case errors.Is(err, errNotConnected):
		return zip.Errorf(http.StatusFailedDependency, "connect your ad account for this platform first")
	case errors.Is(err, errUnsupportedPlatform):
		return zip.Errorf(http.StatusNotImplemented, "%v", err)
	case errors.Is(err, errUpstream):
		return zip.Errorf(http.StatusBadGateway, "%v", err)
	default:
		return zip.Errorf(http.StatusBadRequest, "%v", err)
	}
}

// ---- summary ----

// summary rolls the caller org's ad campaigns up into four numbers: how many
// campaigns exist, how many are active, and the summed budget and spend across
// all of them. Budget and spend are MINOR units (cents), the same units the
// campaign rows carry. It counts only this org's campaigns.
func (o ops) summary(ctx context.Context, _ *cloud.Unit) (*adSummary, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	total, active, budget, spend, err := o.s.State.store.Counts(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "summary: %v", err)
	}
	return &adSummary{Campaigns: total, Active: active, Budget: budget, Spend: spend}, nil
}

// Shutdown closes the ads store. Idempotent.
func Shutdown() error {
	if mounted == nil || mounted.State.store == nil {
		return nil
	}
	err := mounted.State.store.Close()
	mounted = nil
	return err
}
