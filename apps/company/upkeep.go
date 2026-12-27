package company

import (
	"context"
	"fmt"
	"time"
)

// Obligation is one recurring thing an entity owes to stay in good standing.
type Obligation struct {
	// Code names the obligation so a caller can branch without reading prose.
	Code string `json:"code"`
	// Label is what the payer sees.
	Label string `json:"label"`
	// AmountCents is what it costs each period.
	AmountCents int64 `json:"amountCents"`
	// Every is how often it falls due — "yearly" for every obligation known here.
	Every string `json:"every"`
	// PassThrough marks money we collect and remit to the state rather than keep.
	PassThrough bool `json:"passThrough,omitempty"`
	// Source names the authority that publishes a pass-through amount.
	Source string `json:"source,omitempty"`
	// AsOf is when that amount was last checked against its source, RFC 3339 date.
	AsOf string `json:"asOf,omitempty"`
	// Stale reports that AsOf is older than the review window.
	Stale bool `json:"stale,omitempty"`
	// Minimum marks a floor rather than a fixed price.
	Minimum bool `json:"minimum,omitempty"`
}

// Upkeep is what keeping one entity costs for one period, itemised.
type Upkeep struct {
	// Structure is the entity this prices.
	Structure Structure `json:"structure"`
	// Jurisdiction is the state whose obligations these are.
	Jurisdiction Jurisdiction `json:"jurisdiction"`
	// YearlyCents is the sum of the obligations.
	YearlyCents int64 `json:"yearlyCents"`
	// AtLeast is true when any obligation is a minimum.
	AtLeast bool `json:"atLeast,omitempty"`
	// Currency is the ISO 4217 code for every amount here.
	Currency string `json:"currency"`
	// Obligations lists every recurring line that makes up YearlyCents.
	Obligations []Obligation `json:"obligations"`
}

type obligation struct {
	structure Structure
	code      string
	label     string
	cents     int64
	source    string
	asOf      string
	minimum   bool
}

var stateObligations = map[Jurisdiction][]obligation{
	JurisdictionDE: {
		{structure: StructureLLC, code: "franchise_tax", label: "Delaware LLC franchise tax", cents: 30000,
			source: "Delaware Division of Corporations", asOf: "2026-08-21"},
		{structure: StructureDAOLLC, code: "franchise_tax", label: "Delaware LLC franchise tax", cents: 30000,
			source: "Delaware Division of Corporations", asOf: "2026-08-21"},
		{structure: StructureCCorp, code: "franchise_tax", label: "Delaware corporate franchise tax", cents: 17500,
			source: "Delaware Division of Corporations", asOf: "2026-08-21", minimum: true},
		{structure: StructureCCorp, code: "annual_report", label: "Delaware annual report", cents: 5000,
			source: "Delaware Division of Corporations", asOf: "2026-08-21"},
	},
	JurisdictionWY: {
		{code: "annual_report", label: "Wyoming annual report", cents: 6000,
			source: "Wyoming Secretary of State", asOf: "2026-08-21", minimum: true},
	},
}

const upkeepReviewWindow = 365 * 24 * time.Hour

func upkeepStale(asOf string, now time.Time) bool {
	if asOf == "" {
		return false
	}
	t, err := time.Parse("2006-01-02", asOf)
	if err != nil {
		return true
	}
	return now.Sub(t) > upkeepReviewWindow
}

// UpkeepOf itemises what keeping this entity costs each year.
func UpkeepOf(s Structure, j Jurisdiction, agentOfRecord bool) (*Upkeep, error) {
	rows, ok := stateObligations[j]
	if !ok {
		return nil, fmt.Errorf("company: no recurring obligations known for %s — refusing to report that an entity there costs nothing to keep", j)
	}
	now := time.Now()
	c := &Upkeep{Structure: s, Jurisdiction: j, Currency: "usd"}

	for _, r := range rows {
		if r.structure != "" && r.structure != s {
			continue
		}
		c.Obligations = append(c.Obligations, Obligation{
			Code: r.code, Label: r.label, AmountCents: r.cents, Every: "yearly",
			PassThrough: true, Source: r.source, AsOf: r.asOf,
			Stale: upkeepStale(r.asOf, now), Minimum: r.minimum,
		})
	}
	if agentOfRecord {
		c.Obligations = append(c.Obligations, Obligation{
			Code: "agent_of_record", Label: "Agent of record", AmountCents: agentFeeCents(), Every: "yearly",
		})
	}
	for _, o := range c.Obligations {
		c.YearlyCents += o.AmountCents
		if o.Minimum {
			c.AtLeast = true
		}
	}
	return c, nil
}

type upkeepIn struct {
	// Structure is the entity kind: c-corp, llc or dao-llc.
	Structure Structure `json:"structure"`
	// Jurisdiction is the state the entity stands in.
	Jurisdiction Jurisdiction `json:"jurisdiction"`
	// AgentOfRecord includes our agent fee, which most entities owe someone.
	AgentOfRecord bool `json:"agentOfRecord,omitempty"`
}

// upkeep reports what keeping this entity costs every year, itemised.
//
// Each state line carries the authority that publishes it and the date it was
// checked, and a franchise tax that scales is marked a minimum rather than
// quoted as final.
func (ops) upkeep(_ context.Context, in *upkeepIn) (*Upkeep, error) {
	if in == nil {
		return nil, fmt.Errorf("company: an upkeep states a structure and a jurisdiction")
	}
	return UpkeepOf(in.Structure, in.Jurisdiction, in.AgentOfRecord)
}
