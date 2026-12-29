package main

import (
	"context"
	"encoding/json"
	"time"

	"hanzo.ai/cloud/apps/ad"
	"hanzo.ai/cloud/apps/campaign"
	"hanzo.ai/cloud/apps/science/experiment"
	"hanzo.ai/cloud/sdk/principal"
)

// The cross-subsystem clients campaign owns, wired in ITS OWN composition root.
//
// These used to live in package apps (wire_clients.go), which the whole fleet
// linked. campaign never imports ads and ads never imports campaign; this main
// is the ONE place that imports both, so it adapts ads' connector-consuming
// execution funcs onto campaign's primitive-typed channel client. Same injected-
// function decoupling the coding dispatcher uses. init() runs once at load.
func init() {
	// GTM PAID channel: the /v1/campaign orchestrator fans out to executors that
	// satisfy campaign.Channel; this adapts ads' provider.go funcs (each resolves
	// the org's ad token through provider.TokenFor and fails closed) onto the
	// primitive-typed channel client.
	campaign.RegisterChannel(campaign.NewChannelWithScale(campaign.KindPaid,
		func(ctx context.Context, org string, p campaign.Plan) (campaign.Ref, error) {
			r, err := ad.LaunchPaid(ctx, org, ad.PaidPlan{
				Platform: p.Platform, Account: p.Account, Name: p.Name,
				Objective: p.Objective, BudgetCents: p.BudgetCents, ScheduleAt: p.ScheduleAt,
				Placements: p.Placements,
			})
			return campaign.Ref{
				Platform: r.Platform, Account: r.Account, ExternalID: r.ExternalID,
				AdSetID: r.AdSetID, CreativeID: r.CreativeID, Status: r.Status, Detail: r.Detail,
			}, err
		},
		func(ctx context.Context, org string, ref campaign.Ref) (int64, error) {
			return ad.PaidSpend(ctx, org, ad.PaidRef{Platform: ref.Platform, Account: ref.Account, ExternalID: ref.ExternalID, AdSetID: ref.AdSetID})
		},
		func(ctx context.Context, org string, ref campaign.Ref) error {
			return ad.PausePaid(ctx, org, ad.PaidRef{Platform: ref.Platform, Account: ref.Account, ExternalID: ref.ExternalID, AdSetID: ref.AdSetID})
		},
		func(ctx context.Context, org string, p campaign.ScalePlan) (campaign.ScaleResult, error) {
			sr, err := ad.ScalePaid(ctx, org, ad.ScalePlan{
				Platform: p.Platform, Account: p.Account, ExternalID: p.ExternalID, AdSetID: p.AdSetID,
				CurrentBudgetCents: p.CurrentBudgetCents, DailyBudgetCents: p.DailyBudgetCents,
				TargetCPACents: p.TargetCPACents, MaxDailyBudgetCents: p.MaxDailyBudgetCents,
				ScaleFactor: p.ScaleFactor, MinROAS: p.MinROAS, DryRun: p.DryRun,
			})
			return campaign.ScaleResult{
				Platform: sr.Platform, Account: sr.Account, ExternalID: sr.ExternalID, AdSetID: sr.AdSetID,
				Action: sr.Action, Reason: sr.Reason, PreviousBudgetCents: sr.PreviousBudgetCents,
				NewBudgetCents: sr.NewBudgetCents, SpendCents: sr.SpendCents, Conversions: sr.Conversions,
				RevenueCents: sr.RevenueCents, CPACents: sr.CPACents, ROAS: sr.ROAS,
				DryRun: sr.DryRun, Applied: sr.Applied,
			}, err
		},
	))

	// GTM creative A/B composes the merged EXPERIMENT primitive (clients/experiments)
	// — campaign never reinvents bucketing or measurement. Assign resolves the
	// subject's variant (creative) from the experiment's flag; Analyze is pull-model
	// (it reads the metric from analytics itself), returned as opaque JSON so
	// campaign stays decoupled from the analysis type. Campaign-linked experiments
	// live in the org's default project. Both are nil-safe upstream: an org that
	// never created a "campaign:<id>" experiment runs a single creative (Assign
	// errors → "" → Content[0]).
	campaign.SetExperiment(
		func(ctx context.Context, org, experimentID, subject string) (string, error) {
			a, err := experiment.Assign(ctx, org, principal.DefaultProject, experimentID, subject, nil)
			if err != nil {
				return "", err
			}
			return a.Variant, nil
		},
		func(ctx context.Context, org, experimentID string, start, end time.Time) (json.RawMessage, error) {
			an, err := experiment.Analyze(ctx, org, principal.DefaultProject, experimentID, start, end, 0.05)
			if err != nil {
				return nil, err
			}
			return json.Marshal(an)
		},
	)
}
