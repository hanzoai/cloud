# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package ad

struct AdCampaign {
    ID                  text       @0
    Org                 text       @8
    Name                text       @16
    Platform            text       @24
    Account             text       @32
    ExternalID          text       @40
    AdSetID             text       @48
    CreativeID          text       @56
    Placements          list<text> @64
    PageID              text       @72
    LandingURL          text       @80
    TargetCPACents      i64        @88
    MaxDailyBudgetCents i64        @96
    ScaleFactor         f64        @104
    Status              text       @112
    Objective           text       @120
    Budget              i64        @128
    Spend               i64        @136
    CreatedAt           i64        @144
    UpdatedAt           i64        @152
}

struct adScaleOut {
    Campaign            bytes @0
    Action              text  @8
    Reason              text  @16
    PreviousBudgetCents i64   @24
    NewBudgetCents      i64   @32
    SpendCents          i64   @40
    Conversions         i64   @48
    CPACents            i64   @56
    ROAS                f64   @64
    DryRun              bool  @72
    Applied             bool  @73
}

struct adSummary {
    Active    i64 @0
    Budget    i64 @8
    Campaigns i64 @16
    Spend     i64 @24
}

struct campaignInput {
    Name                text       @0
    Platform            text       @8
    Account             text       @16
    Placements          list<text> @24
    AdSetID             text       @32
    CreativeID          text       @40
    PageID              text       @48
    LandingURL          text       @56
    TargetCPACents      i64        @64
    MaxDailyBudgetCents i64        @72
    ScaleFactor         f64        @80
    Status              text       @88
    Objective           text       @96
    Budget              i64        @104
    Spend               i64        @112
}

struct campaignList {
    Data list<bytes> @0
}

struct campaignRef {
    ID text @0
}

struct listCampaignsIn {
    Status text @0
    Limit  i64  @8
}

struct scaleCampaignIn {
    ID                  text @0
    DailyBudgetCents    i64  @8
    TargetCPACents      i64  @16
    MaxDailyBudgetCents i64  @24
    ScaleFactor         f64  @32
    MinROAS             f64  @40
    DryRun              bool @48
}

struct updateCampaignIn {
    ID                  text       @0
    Name                text       @8
    Platform            text       @16
    Account             text       @24
    Placements          list<text> @32
    AdSetID             text       @40
    CreativeID          text       @48
    PageID              text       @56
    LandingURL          text       @64
    TargetCPACents      i64        @72
    MaxDailyBudgetCents i64        @80
    ScaleFactor         f64        @88
    Status              text       @96
    Objective           text       @104
    Budget              i64        @112
    Spend               i64        @120
}

interface ad {
    # Removes one of the caller org's campaigns and answers 204 with
    # no body. It deletes the stored record only: a campaign already launched keeps
    # running on the ad network, which must be stopped there. An id another org owns
    # reads as not found.
    delete_ad_campaigns_by_id(req: campaignRef)
    # Returns the caller org's ad campaigns, most recently updated
    # first, optionally narrowed to one lifecycle status. The listing is bounded by
    # the org: another tenant's campaigns are not reachable from here at all.
    get_ad_campaigns(req: listCampaignsIn) returns (rep: campaignList)
    # Returns one of the caller org's campaigns. An id another org owns
    # reads as not found, so the response cannot confirm that it exists.
    get_ad_campaigns_by_id(req: campaignRef) returns (rep: AdCampaign)
    # Rolls the caller org's ad campaigns up into four numbers: how many
    # campaigns exist, how many are active, and the summed budget and spend across
    # all of them. Budget and spend are MINOR units (cents), the same units the
    # campaign rows carry. It counts only this org's campaigns.
    get_ad_summary() returns (rep: adSummary)
    # Registers a new ad campaign for the caller's org and answers
    # 201 with the stored row. It only records the campaign — nothing is sent to the
    # ad network until POST /v1/ad/campaigns/{id}/launch runs it. The org is
    # stamped by the server from the validated principal, so a body can never place
    # a campaign in another tenant.
    post_ad_campaigns(req: campaignInput) returns (rep: AdCampaign)
    # Evaluates live provider insights (CPA/ROAS/spend) and applies
    # a bounded daily budget adjustment or safety pause on overspend/underperformance
    # for one launched campaign belonging to the caller's org.
    post_ad_campaigns_by_id_scale(req: scaleCampaignIn) returns (rep: adScaleOut)
    # Replaces the user-owned fields of one of the caller org's
    # campaigns and answers the stored row. It is a full replace, not a patch: every
    # field is written from the request, so an omitted one is cleared. externalId is
    # launch-owned and is never touched here, so editing a campaign cannot break its
    # link to a live provider execution.
    put_ad_campaigns_by_id(req: updateCampaignIn) returns (rep: AdCampaign)
}

# ---------------------------------------------------------------------
# 7 op(s) here. What follows is what this schema does not carry.
#
# opaque (2) — crosses, arrives without its name:
#   adScaleOut.Campaign  ad.AdCampaign
#   campaignList.Data  ad.AdCampaign (list element)
