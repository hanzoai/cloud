package captable

// writes.go is the BODY-CARRYING half of captable's typed plane: the thirteen
// writes whose request carries a JSON body.
//
// Every body field is declared as a scalar (or a scalarList), which keeps
// the caller's JSON token exactly as sent. The engine is the ONLY validator: it
// accepts a number or a numeric string wherever it reads a number, and answers its
// own {success, message, errors} envelope for a bad one. A Go float64 field would
// refuse a numeric string with a 400 the route has never sent, and has nowhere to
// carry a rejected token onward, so a typed numeric field would change both what
// the route accepts and how it says no.
//
// goja.Body assembles ONLY the fields an In type declares, so a field the engine
// reads but the type omits is dropped silently and the write is accepted as a
// smaller one. Every field an engine route reads is therefore declared on its In.
//
// One ordering differs from a handler that reads the raw body: zip decodes the
// body before the op runs, so a caller with no org whose body is malformed JSON, or
// whose body exceeds maxBody, sees zip's 400 or the 413 rather than the 403.
// A request that HAS a tenant is answered in the order below: CSRF, tenant,
// body size, engine.

import (
	"context"
	"net/http"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// write is the ONE response path for a body-carrying typed op: refuse a change a
// page carried with the caller's cookie (cloud.CSRF), resolve the tenant for a
// caller who manages it, refuse an oversized body with a 413, run the engine route
// on the caller's tenant with the assembled body, and decode the 2xx answer into
// out. A non-2xx is the engine's own, returned through goja.BundleErr exactly as
// the reads do.
func (o ops) write(ctx context.Context, route string, size sizedIn, params map[string]string, fields map[string]bodyField, out any) error {
	if err := cloud.CSRF(ctx); err != nil {
		return err
	}
	org, err := tenant(ctx)
	if err != nil {
		return err
	}
	// After the tenant, before the work.
	if size.Oversize() {
		return zip.Errorf(http.StatusRequestEntityTooLarge, "request body too large")
	}
	body, err := assembleBody(fields)
	if err != nil {
		o.s.Log.Error("captable body assembly failed", "route", route, "err", err)
		return zip.Errorf(http.StatusInternalServerError, "captable dispatch failed")
	}
	return o.run(ctx, org, route, params, body, out)
}

// captableUpdated is the answer to a successful cap-table update: the engine's
// {success, message} envelope, whose fields are declared in alphabetical json
// order so the typed answer matches the engine's bytes.
type captableUpdated struct {
	// Message is the human sentence the cap table wrote, e.g. "Company updated".
	Message string `json:"message"`
	// Success is true when the update was applied.
	Success bool `json:"success"`
}

// ---- the company record ----

// captableCompanyUpdate is the company details a tenant can set on its cap-table
// root record.
type captableCompanyUpdate struct {
	sizedIn
	// IncorporationCountry is the ISO country the entity is incorporated in.
	// Optional; omitted, null or empty clears it. Any JSON scalar is accepted
	// and stored as its text.
	IncorporationCountry scalar `json:"incorporationCountry,omitempty"`
	// IncorporationState is the state or province of incorporation. Optional;
	// omitted, null or empty clears it. Any JSON scalar is accepted and stored
	// as its text.
	IncorporationState scalar `json:"incorporationState,omitempty"`
	// IncorporationType is the entity kind, e.g. LLC or C_CORP. Optional;
	// omitted, null or empty clears it. Any JSON scalar is accepted and stored
	// as its text.
	IncorporationType scalar `json:"incorporationType,omitempty"`
	// Name is the company's legal name. Required, and it must be a non-empty
	// string — anything else is refused with the cap table's own validation
	// error.
	Name scalar `json:"name,omitempty"`
}

// UnmarshalJSON keeps the caller's tokens and records the body size; it refuses
// nothing, leaving every judgement to the engine. See sizedIn.Fill.
func (in *captableCompanyUpdate) UnmarshalJSON(b []byte) error {
	type body captableCompanyUpdate // sheds the method, so this does not recurse
	var v body
	in.Fill(maxBody, b, &v)
	v.sizedIn = in.sizedIn
	*in = captableCompanyUpdate(v)
	return nil
}

// UpdateCompany sets the caller org's company name and incorporation details.
// The name is required; the three incorporation fields are optional and each is
// stored as empty when omitted, so a call that sends only a name CLEARS them.
// The company row itself is seeded when the tenant's store first opens, so this
// never creates one.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) updateCompany(ctx context.Context, in *captableCompanyUpdate) (*captableUpdated, error) {
	var out captableUpdated
	err := o.write(ctx, "company.update", in.sizedIn, nil, map[string]bodyField{
		"incorporationCountry": in.IncorporationCountry,
		"incorporationState":   in.IncorporationState,
		"incorporationType":    in.IncorporationType,
		"name":                 in.Name,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- one stakeholder, partially ----

// captableStakeholderPatch is the fields of one stakeholder a caller can change.
// EVERY field is optional and independent: a key that is absent is left alone,
// and a key that is present is written as sent — including an explicit null,
// which clears the column. A request that names none of them is refused.
type captableStakeholderPatch struct {
	sizedIn
	// City is the stakeholder's city.
	City scalar `json:"city,omitempty"`
	// CurrentRelationship is how the stakeholder relates to the company, e.g.
	// FOUNDER, INVESTOR or EMPLOYEE. This route stores it as sent — unlike
	// adding a stakeholder, it is not checked against the vocabulary.
	CurrentRelationship scalar `json:"currentRelationship,omitempty"`
	// Email is the stakeholder's email. This route stores it as sent — unlike
	// adding a stakeholder, it is not checked for shape or uniqueness.
	Email scalar `json:"email,omitempty"`
	// ID is the stakeholder to update. It is the path segment: the URL is the
	// addressing authority, and the org it is resolved in comes from the
	// caller's principal, so an id from another tenant is simply not found.
	ID string `json:"id"`
	// InstitutionName names the institution, when the stakeholder is one.
	InstitutionName scalar `json:"institutionName,omitempty"`
	// Name is the stakeholder's full name.
	Name scalar `json:"name,omitempty"`
	// StakeholderType is INDIVIDUAL or INSTITUTION. This route stores it as
	// sent — unlike adding a stakeholder, it is not checked against the
	// vocabulary.
	StakeholderType scalar `json:"stakeholderType,omitempty"`
	// State is the stakeholder's state or province.
	State scalar `json:"state,omitempty"`
	// StreetAddress is the stakeholder's street address.
	StreetAddress scalar `json:"streetAddress,omitempty"`
	// TaxID is the stakeholder's tax identifier.
	TaxID scalar `json:"taxId,omitempty"`
	// Zipcode is the stakeholder's postal code.
	Zipcode scalar `json:"zipcode,omitempty"`
}

// UnmarshalJSON keeps the caller's tokens and records the body size; it refuses
// nothing, leaving every judgement to the engine. See sizedIn.Fill.
func (in *captableStakeholderPatch) UnmarshalJSON(b []byte) error {
	type body captableStakeholderPatch // sheds the method, so this does not recurse
	var v body
	in.Fill(maxBody, b, &v)
	v.sizedIn = in.sizedIn
	*in = captableStakeholderPatch(v)
	return nil
}

// UpdateStakeholder changes one of the caller org's stakeholders. It is a
// PARTIAL update: only the fields the request names are written, and a field
// sent as null clears that column. A request that names no updatable field is
// refused, and an id this org does not hold is not found.
//
// The values are stored as sent. Unlike adding a stakeholder, this route does
// not check the email's shape or the type and relationship vocabularies, so it
// can record a value that adding one would have rejected.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) updateStakeholder(ctx context.Context, in *captableStakeholderPatch) (*captableUpdated, error) {
	var out captableUpdated
	err := o.write(ctx, "stakeholders.update", in.sizedIn, map[string]string{"id": in.ID}, map[string]bodyField{
		"city":                in.City,
		"currentRelationship": in.CurrentRelationship,
		"email":               in.Email,
		"institutionName":     in.InstitutionName,
		"name":                in.Name,
		"stakeholderType":     in.StakeholderType,
		"state":               in.State,
		"streetAddress":       in.StreetAddress,
		"taxId":               in.TaxID,
		"zipcode":             in.Zipcode,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- closing a round ----

// captableRoundCloseRequest closes one of the caller org's open rounds.
type captableRoundCloseRequest struct {
	sizedIn
	// CloseDate is the date to record the round as closed on. Optional: omitted,
	// null or empty records TODAY. Any JSON scalar is accepted and stored as its
	// text, and the text is stored unparsed, so a caller that wants an ISO date
	// sends one.
	CloseDate scalar `json:"closeDate,omitempty"`
	// ID is the round to close. It is the path segment: the URL is the
	// addressing authority, and the org it is resolved in comes from the
	// caller's principal, so an id from another tenant is simply not found.
	ID string `json:"id"`
}

// UnmarshalJSON keeps the caller's tokens and records the body size; it refuses
// nothing, leaving every judgement to the engine. See sizedIn.Fill.
func (in *captableRoundCloseRequest) UnmarshalJSON(b []byte) error {
	type body captableRoundCloseRequest // sheds the method, so this does not recurse
	var v body
	in.Fill(maxBody, b, &v)
	v.sizedIn = in.sizedIn
	*in = captableRoundCloseRequest(v)
	return nil
}

// CloseRound closes one of the caller org's fundraising rounds, recording the
// close date and moving its status to CLOSED. Only an OPEN round can be closed:
// a round that is already closed — like an id this org does not hold — is not
// found. Closing a round does not change what was invested in it.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) closeRound(ctx context.Context, in *captableRoundCloseRequest) (*captableUpdated, error) {
	var out captableUpdated
	err := o.write(ctx, "rounds.close", in.sizedIn, map[string]string{"id": in.ID}, map[string]bodyField{
		"closeDate": in.CloseDate,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- a share transfer, and an investment into an open round ----
//
// Each In below declares every field its engine route reads, under the name the
// engine reads it by. goja.Body assembles only declared fields, so a name that does
// not match the engine's is dropped silently rather than refused.

// captableShareTransfer moves shares from the holder of one certificate to another
// stakeholder.
type captableShareTransfer struct {
	sizedIn
	// ShareID is the certificate being transferred. Required, and it must name a
	// share in the caller org's own company — a share id from another tenant
	// resolves to not-found rather than to another company's certificate.
	ShareID scalar `json:"shareId"`
	// ToStakeholderID is who receives them. Required, and it must reference a
	// stakeholder of the SAME company; one that does not is refused 400 rather
	// than creating a dangling holder.
	ToStakeholderID scalar `json:"toStakeholderId"`
	// Quantity is how many shares to move. OPTIONAL, and its absence is not zero:
	// omitted or null transfers the WHOLE certificate. A value outside 1..held is
	// refused, so a partial transfer can never over-issue.
	//
	// A full transfer REASSIGNS the certificate and mints no new one; a partial
	// transfer splits it and answers with the new share's id. That is the fact a
	// caller needs from the answer, not from this comment.
	Quantity scalar `json:"quantity,omitempty"`
	// CertificateID names the NEW certificate a partial transfer issues, and is
	// required for one — a partial transfer without it is refused 400. It is unused
	// by a full transfer, which reassigns the existing certificate.
	//
	// It must be unique within the company; reusing one is refused 409. Declaring
	// it is not optional in the way the tag suggests: omitting this field from the
	// Go type would leave `quantity` accepted and every PARTIAL transfer answering
	// "certificateId is required" with no way for a caller to supply it — the
	// silent-drop failure this whole conversion was blocked on, one field wide.
	CertificateID scalar `json:"certificateId,omitempty"`
	// Date is when the transfer took effect, YYYY-MM-DD. Optional: omitted, it is
	// recorded as today. It is the date the ledger gives the transfer.
	Date scalar `json:"date,omitempty"`
	// PricePerShare is what the recipient paid per share. Optional: omitted, the
	// certificate's own recorded price is used. It is recorded on the ledger entry;
	// the certificates keep the price they were issued at.
	PricePerShare scalar `json:"pricePerShare,omitempty"`
}

// UnmarshalJSON records the body without judging it, so the 413 is decided on SIZE
// before the shape is considered.
func (in *captableShareTransfer) UnmarshalJSON(b []byte) error {
	type v captableShareTransfer
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableShareTransfer(out)
	return nil
}

// TransferShares moves shares from one stakeholder to another.
//
// Omit `quantity` to transfer the whole certificate, which REASSIGNS it and mints
// no new share. Send a quantity below the amount held to SPLIT it — the source
// certificate keeps the remainder, and a split additionally requires
// `certificateId` for the new certificate, which must be unique in the company.
// A quantity outside 1..held is refused, so a transfer can never over-issue, and
// so is a transfer to the holder the certificate is already with.
//
// Every transfer writes a durable record — from holder, to holder, class,
// quantity, price, date and the certificate it landed on — which
// GET /v1/captable/ledger reads, in the same transaction as the move. `date`
// defaults to today and `pricePerShare` to the certificate's own price.
//
// Both outcomes answer 200: a transfer records a movement between holders and
// mints no security of its own, which is why this is not a 201 the way an
// investment is.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) transferShares(ctx context.Context, in *captableShareTransfer) (*captableTransferred, error) {
	var out captableTransferred
	err := o.write(ctx, "shares.transfer", in.sizedIn, nil, map[string]bodyField{
		"shareId":         in.ShareID,
		"toStakeholderId": in.ToStakeholderID,
		"quantity":        in.Quantity,
		"certificateId":   in.CertificateID,
		"date":            in.Date,
		"pricePerShare":   in.PricePerShare,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableTransferred is what a transfer answers.
type captableTransferred struct {
	// Message is the human sentence the cap table wrote, e.g. "Share transferred".
	Message string `json:"message"`
	// NewShareID names the certificate a PARTIAL transfer created. It is null on a
	// full transfer, which reassigns the existing certificate instead of splitting
	// it — so null here means "no new certificate", never "the transfer failed".
	NewShareID *string `json:"newShareId"`
	// Success is true when the transfer was applied.
	Success bool `json:"success"`
	// Transferred is how many shares moved.
	Transferred int64 `json:"transferred"`
}

// captableInvestmentIn is one investor's money into an OPEN round.
type captableInvestmentIn struct {
	sizedIn
	// ID is the round to invest in. The URL is the addressing authority — a path
	// segment binds after the body and after the query — so the address decides
	// which round is written whatever a body claims.
	ID string `json:"id"`
	// StakeholderID is the investor. Required, and it must reference a stakeholder
	// of the same company.
	StakeholderID scalar `json:"stakeholderId"`
	// Amount is the money invested, in the round's own currency. Required and must
	// be positive.
	Amount scalar `json:"amount"`
	// Date is when the investment was made, YYYY-MM-DD. Optional: omitted, it is
	// recorded as today.
	Date scalar `json:"date,omitempty"`
	// Comments is a free-text note kept with the investment. Optional.
	Comments scalar `json:"comments,omitempty"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE.
func (in *captableInvestmentIn) UnmarshalJSON(b []byte) error {
	type v captableInvestmentIn
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableInvestmentIn(out)
	return nil
}

// AddInvestment records one investor's money into an open round.
//
// The round must be OPEN; investing into a closed one is refused. Where the round
// carries a price per share, the investment also issues the shares it buys and the
// answer names them.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) addInvestment(ctx context.Context, in *captableInvestmentIn) (*captableInvested, error) {
	var out captableInvested
	err := o.write(ctx, "rounds.investments.add", in.sizedIn, map[string]string{"id": in.ID},
		map[string]bodyField{
			"stakeholderId": in.StakeholderID,
			"amount":        in.Amount,
			"date":          in.Date,
			"comments":      in.Comments,
		}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableInvested is what an investment answers.
type captableInvested struct {
	// ID is the investment record's id.
	ID string `json:"id"`
	// Message is the human sentence the cap table wrote.
	Message string `json:"message"`
	// NewShareID names the certificate the investment issued, when the round
	// carries a price per share. Null when the round prices later, which is a
	// recorded investment and not a failure.
	NewShareID *string `json:"newShareId"`
	// SharesIssued is the whole share count issued by a priced round investment
	// (0 for a non-priced round).
	SharesIssued int64 `json:"sharesIssued"`
	// Success is true when the investment was recorded.
	Success bool `json:"success"`
}

// ---- the remaining equity writes ----
//
// Eight ops, each answering the status its route declares in captable.go: a create
// answers 201, and amending a share class answers 200 because replacing terms mints
// nothing.

// captableShareClassIn is the body of createShareClass.
//
// Every field is one the "shareClasses.create" engine route reads.
type captableShareClassIn struct {
	sizedIn
	// ClassType is COMMON or PREFERRED.
	ClassType scalar `json:"classType"`
	// Name is the share class's name, e.g. "Series A Preferred".
	Name scalar `json:"name"`
	// InitialSharesAuthorized is how many shares this class may issue. A whole number.
	InitialSharesAuthorized scalar `json:"initialSharesAuthorized"`
	// BoardApprovalDate is when the board approved the class, YYYY-MM-DD.
	BoardApprovalDate scalar `json:"boardApprovalDate"`
	// StockholderApprovalDate is when the stockholders approved it, YYYY-MM-DD.
	StockholderApprovalDate scalar `json:"stockholderApprovalDate"`
	// VotesPerShare is how many votes one share of this class carries. A whole number; 0 for non-voting.
	VotesPerShare scalar `json:"votesPerShare"`
	// ParValue is the nominal per-share value on the certificate, in the company's currency.
	ParValue scalar `json:"parValue"`
	// PricePerShare is the issue price for this class, in the company's currency.
	PricePerShare scalar `json:"pricePerShare"`
	// Seniority is the class's rank in the liquidation order. The cap table records it; it does not compute a waterfall.
	Seniority scalar `json:"seniority"`
	// ConversionRights is CONVERTS_TO_FUTURE_ROUND or CONVERTS_TO_SHARE_CLASS_ID. The second requires convertsToShareClassId.
	ConversionRights scalar `json:"conversionRights"`
	// ConvertsToShareClassID names the class this one converts into. Required when conversionRights is CONVERTS_TO_SHARE_CLASS_ID, ignored otherwise.
	ConvertsToShareClassID scalar `json:"convertsToShareClassId,omitempty"`
	// LiquidationPreferenceMultiple is the multiple of invested capital paid out before junior classes — 1 for a 1x preference.
	LiquidationPreferenceMultiple scalar `json:"liquidationPreferenceMultiple"`
	// ParticipationCapMultiple caps participation after the preference is paid, as a multiple of invested capital. 0 for no cap.
	ParticipationCapMultiple scalar `json:"participationCapMultiple"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE rather than about shape.
func (in *captableShareClassIn) UnmarshalJSON(b []byte) error {
	type v captableShareClassIn
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableShareClassIn(out)
	return nil
}

// CreateShareClass defines a new class of shares.
//
// Every field but convertsToShareClassId is required — a class is the instrument
// every later issuance prices against, so a partially-specified one would silently
// mis-value every share issued into it. `seniority` orders liquidation preference
// with LOWER first.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) createShareClass(ctx context.Context, in *captableShareClassIn) (*captableCreated, error) {
	var out captableCreated
	err := o.write(ctx, "shareClasses.create", in.sizedIn, nil, map[string]bodyField{
		"classType":                     in.ClassType,
		"name":                          in.Name,
		"initialSharesAuthorized":       in.InitialSharesAuthorized,
		"boardApprovalDate":             in.BoardApprovalDate,
		"stockholderApprovalDate":       in.StockholderApprovalDate,
		"votesPerShare":                 in.VotesPerShare,
		"parValue":                      in.ParValue,
		"pricePerShare":                 in.PricePerShare,
		"seniority":                     in.Seniority,
		"conversionRights":              in.ConversionRights,
		"convertsToShareClassId":        in.ConvertsToShareClassID,
		"liquidationPreferenceMultiple": in.LiquidationPreferenceMultiple,
		"participationCapMultiple":      in.ParticipationCapMultiple,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableShareClassAmend is the body of amendShareClass.
//
// Every field is one the "shareClasses.update" engine route reads.
type captableShareClassAmend struct {
	sizedIn
	// ID addresses the resource. The URL is the addressing authority — a path
	// segment binds after the body and after the query — so the address decides
	// which row is written whatever a body claims.
	ID string `json:"id"`
	// ClassType is COMMON or PREFERRED.
	ClassType scalar `json:"classType"`
	// Name is the share class's name, e.g. "Series A Preferred".
	Name scalar `json:"name"`
	// InitialSharesAuthorized is how many shares this class may issue. A whole number.
	InitialSharesAuthorized scalar `json:"initialSharesAuthorized"`
	// BoardApprovalDate is when the board approved the class, YYYY-MM-DD.
	BoardApprovalDate scalar `json:"boardApprovalDate"`
	// StockholderApprovalDate is when the stockholders approved it, YYYY-MM-DD.
	StockholderApprovalDate scalar `json:"stockholderApprovalDate"`
	// VotesPerShare is how many votes one share of this class carries. A whole number; 0 for non-voting.
	VotesPerShare scalar `json:"votesPerShare"`
	// ParValue is the nominal per-share value on the certificate, in the company's currency.
	ParValue scalar `json:"parValue"`
	// PricePerShare is the issue price for this class, in the company's currency.
	PricePerShare scalar `json:"pricePerShare"`
	// Seniority is the class's rank in the liquidation order. The cap table records it; it does not compute a waterfall.
	Seniority scalar `json:"seniority"`
	// ConversionRights is CONVERTS_TO_FUTURE_ROUND or CONVERTS_TO_SHARE_CLASS_ID. The second requires convertsToShareClassId.
	ConversionRights scalar `json:"conversionRights"`
	// ConvertsToShareClassID names the class this one converts into. Required when conversionRights is CONVERTS_TO_SHARE_CLASS_ID, ignored otherwise.
	ConvertsToShareClassID scalar `json:"convertsToShareClassId,omitempty"`
	// LiquidationPreferenceMultiple is the multiple of invested capital paid out before junior classes — 1 for a 1x preference.
	LiquidationPreferenceMultiple scalar `json:"liquidationPreferenceMultiple"`
	// ParticipationCapMultiple caps participation after the preference is paid, as a multiple of invested capital. 0 for no cap.
	ParticipationCapMultiple scalar `json:"participationCapMultiple"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE rather than about shape.
func (in *captableShareClassAmend) UnmarshalJSON(b []byte) error {
	type v captableShareClassAmend
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableShareClassAmend(out)
	return nil
}

// AmendShareClass replaces one share class's terms.
//
// It is a full REPLACE and not a merge, despite the PATCH: every field is written
// as sent, so a field omitted is written empty rather than left alone. Send the
// whole class. The method is PATCH because the resource is addressed by id, not
// because the body is partial — and getting that backwards silently blanks terms
// every later issuance prices against.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) amendShareClass(ctx context.Context, in *captableShareClassAmend) (*captableUpdated, error) {
	var out captableUpdated
	err := o.write(ctx, "shareClasses.update", in.sizedIn, map[string]string{"id": in.ID}, map[string]bodyField{
		"classType":                     in.ClassType,
		"name":                          in.Name,
		"initialSharesAuthorized":       in.InitialSharesAuthorized,
		"boardApprovalDate":             in.BoardApprovalDate,
		"stockholderApprovalDate":       in.StockholderApprovalDate,
		"votesPerShare":                 in.VotesPerShare,
		"parValue":                      in.ParValue,
		"pricePerShare":                 in.PricePerShare,
		"seniority":                     in.Seniority,
		"conversionRights":              in.ConversionRights,
		"convertsToShareClassId":        in.ConvertsToShareClassID,
		"liquidationPreferenceMultiple": in.LiquidationPreferenceMultiple,
		"participationCapMultiple":      in.ParticipationCapMultiple,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableEquityPlanIn is the body of createEquityPlan.
//
// Every field is one the "equityPlans.create" engine route reads.
type captableEquityPlanIn struct {
	sizedIn
	// Name is the plan's name, e.g. "2026 Stock Option Plan".
	Name scalar `json:"name"`
	// BoardApprovalDate is when the board adopted the plan, YYYY-MM-DD.
	BoardApprovalDate scalar `json:"boardApprovalDate"`
	// InitialSharesReserved is how many shares the plan may grant. A whole number.
	InitialSharesReserved scalar `json:"initialSharesReserved"`
	// ShareClassID is the class the plan grants from. It must name a class of THIS company.
	ShareClassID scalar `json:"shareClassId"`
	// DefaultCancellatonBehavior is what happens to cancelled grants: RETIRE, RETURN_TO_POOL, HOLD_AS_CAPITAL_STOCK or DEFINED_PER_PLAN_SECURITY.
	//
	// The key is spelled `defaultCancellatonBehavior` — one `l` — because that is
	// the wire, and correcting it here would silently drop the field.
	DefaultCancellatonBehavior scalar `json:"defaultCancellatonBehavior"`
	// PlanEffectiveDate is when the plan takes effect, YYYY-MM-DD. Optional.
	PlanEffectiveDate scalar `json:"planEffectiveDate,omitempty"`
	// Comments is a free-text note kept with the plan. Optional.
	Comments scalar `json:"comments,omitempty"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE rather than about shape.
func (in *captableEquityPlanIn) UnmarshalJSON(b []byte) error {
	type v captableEquityPlanIn
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableEquityPlanIn(out)
	return nil
}

// CreateEquityPlan opens an equity plan that options are granted from.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) createEquityPlan(ctx context.Context, in *captableEquityPlanIn) (*captableCreated, error) {
	var out captableCreated
	err := o.write(ctx, "equityPlans.create", in.sizedIn, nil, map[string]bodyField{
		"name":                       in.Name,
		"boardApprovalDate":          in.BoardApprovalDate,
		"initialSharesReserved":      in.InitialSharesReserved,
		"shareClassId":               in.ShareClassID,
		"defaultCancellatonBehavior": in.DefaultCancellatonBehavior,
		"planEffectiveDate":          in.PlanEffectiveDate,
		"comments":                   in.Comments,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableShareIn is the body of issueShares.
//
// Every field is one the "shares.add" engine route reads.
type captableShareIn struct {
	sizedIn
	// StakeholderID is who receives the shares. It must name a stakeholder of THIS company.
	StakeholderID scalar `json:"stakeholderId"`
	// ShareClassID is the class being issued. It must name a class of THIS company.
	ShareClassID scalar `json:"shareClassId"`
	// CertificateID is the certificate number. It must be UNIQUE within the company; reusing one is refused 409.
	CertificateID scalar `json:"certificateId"`
	// Quantity is how many shares to issue. A whole number above 0.
	Quantity scalar `json:"quantity"`
	// Status is ACTIVE, DRAFT, SIGNED or PENDING.
	Status scalar `json:"status"`
	// PricePerShare is what was paid per share. Optional.
	PricePerShare scalar `json:"pricePerShare,omitempty"`
	// CapitalContribution is cash paid for the shares. Optional.
	CapitalContribution scalar `json:"capitalContribution,omitempty"`
	// IPContribution is intellectual property assigned as consideration, valued in the company's currency. Optional.
	IPContribution scalar `json:"ipContribution,omitempty"`
	// DebtCancelled is debt forgiven as consideration. Optional.
	DebtCancelled scalar `json:"debtCancelled,omitempty"`
	// OtherContributions is any other consideration, valued in the company's currency. Optional.
	OtherContributions scalar `json:"otherContributions,omitempty"`
	// CliffYears is how long before ANY of the grant vests. A whole number; 0 for no cliff.
	CliffYears scalar `json:"cliffYears"`
	// VestingYears is the total vesting period. A whole number; 0 for fully vested at issue.
	VestingYears scalar `json:"vestingYears"`
	// CompanyLegends are the restrictive legends printed on the certificate.
	//
	// A LIST, and it must be sent as one: the engine substitutes an EMPTY list for
	// anything that is not an array, so a single string would be accepted and
	// silently discarded — the certificate issued with no legends and nothing
	// reporting it.
	CompanyLegends scalarList `json:"companyLegends"`
	// IssueDate is when the shares were issued, YYYY-MM-DD.
	IssueDate scalar `json:"issueDate"`
	// Rule144Date is when the Rule 144 holding period starts, YYYY-MM-DD. Optional.
	Rule144Date scalar `json:"rule144Date,omitempty"`
	// VestingStartDate is when vesting begins, YYYY-MM-DD. Optional; defaults to the issue date.
	VestingStartDate scalar `json:"vestingStartDate,omitempty"`
	// BoardApprovalDate is when the board approved the issuance, YYYY-MM-DD.
	BoardApprovalDate scalar `json:"boardApprovalDate"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE rather than about shape.
func (in *captableShareIn) UnmarshalJSON(b []byte) error {
	type v captableShareIn
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableShareIn(out)
	return nil
}

// IssueShares issues a share certificate to a stakeholder.
//
// The certificate id must be UNIQUE within the company — a duplicate is refused
// 409, not silently merged — and both the stakeholder and the share class must
// belong to this company, so an id from another tenant is a 400 rather than a
// cross-company issuance.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) issueShares(ctx context.Context, in *captableShareIn) (*captableCreated, error) {
	var out captableCreated
	err := o.write(ctx, "shares.add", in.sizedIn, nil, map[string]bodyField{
		"stakeholderId":       in.StakeholderID,
		"shareClassId":        in.ShareClassID,
		"certificateId":       in.CertificateID,
		"quantity":            in.Quantity,
		"status":              in.Status,
		"pricePerShare":       in.PricePerShare,
		"capitalContribution": in.CapitalContribution,
		"ipContribution":      in.IPContribution,
		"debtCancelled":       in.DebtCancelled,
		"otherContributions":  in.OtherContributions,
		"cliffYears":          in.CliffYears,
		"vestingYears":        in.VestingYears,
		"companyLegends":      in.CompanyLegends,
		"issueDate":           in.IssueDate,
		"rule144Date":         in.Rule144Date,
		"vestingStartDate":    in.VestingStartDate,
		"boardApprovalDate":   in.BoardApprovalDate,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableOptionIn is the body of grantOptions.
//
// Every field is one the "options.add" engine route reads.
type captableOptionIn struct {
	sizedIn
	// GrantID is the grant's identifier. It must be UNIQUE within the company; reusing one is refused 409.
	GrantID scalar `json:"grantId"`
	// StakeholderID is who receives the grant. It must name a stakeholder of THIS company.
	StakeholderID scalar `json:"stakeholderId"`
	// EquityPlanID is the plan the options come from. It must name a plan of THIS company.
	EquityPlanID scalar `json:"equityPlanId"`
	// Quantity is how many options to grant. A whole number above 0.
	Quantity scalar `json:"quantity"`
	// ExercisePrice is the strike price per share, in the company's currency.
	ExercisePrice scalar `json:"exercisePrice"`
	// Type is ISO, NSO or RSU.
	Type scalar `json:"type"`
	// Status is DRAFT, ACTIVE, EXERCISED, EXPIRED or CANCELLED.
	Status scalar `json:"status"`
	// CliffYears is how long before ANY of the grant vests. A whole number; 0 for no cliff.
	CliffYears scalar `json:"cliffYears"`
	// VestingYears is the total vesting period. A whole number.
	VestingYears scalar `json:"vestingYears"`
	// IssueDate is when the grant was made, YYYY-MM-DD.
	IssueDate scalar `json:"issueDate"`
	// ExpirationDate is when unexercised options lapse, YYYY-MM-DD.
	ExpirationDate scalar `json:"expirationDate"`
	// VestingStartDate is when vesting begins, YYYY-MM-DD.
	VestingStartDate scalar `json:"vestingStartDate"`
	// BoardApprovalDate is when the board approved the grant, YYYY-MM-DD.
	BoardApprovalDate scalar `json:"boardApprovalDate"`
	// Rule144Date is when the Rule 144 holding period starts, YYYY-MM-DD.
	Rule144Date scalar `json:"rule144Date"`
	// Notes is a free-text note kept with the grant. Optional.
	Notes scalar `json:"notes,omitempty"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE rather than about shape.
func (in *captableOptionIn) UnmarshalJSON(b []byte) error {
	type v captableOptionIn
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableOptionIn(out)
	return nil
}

// GrantOptions grants options to a stakeholder from an equity plan.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) grantOptions(ctx context.Context, in *captableOptionIn) (*captableCreated, error) {
	var out captableCreated
	err := o.write(ctx, "options.add", in.sizedIn, nil, map[string]bodyField{
		"grantId":           in.GrantID,
		"stakeholderId":     in.StakeholderID,
		"equityPlanId":      in.EquityPlanID,
		"quantity":          in.Quantity,
		"exercisePrice":     in.ExercisePrice,
		"type":              in.Type,
		"status":            in.Status,
		"cliffYears":        in.CliffYears,
		"vestingYears":      in.VestingYears,
		"issueDate":         in.IssueDate,
		"expirationDate":    in.ExpirationDate,
		"vestingStartDate":  in.VestingStartDate,
		"boardApprovalDate": in.BoardApprovalDate,
		"rule144Date":       in.Rule144Date,
		"notes":             in.Notes,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableSafeIn is the body of recordSafe.
//
// Every field is one the "safes.create" engine route reads.
type captableSafeIn struct {
	sizedIn
	// PublicID is the SAFE's identifier. It must be UNIQUE within the company; reusing one is refused 409.
	PublicID scalar `json:"publicId"`
	// StakeholderID is the investor. It must name a stakeholder of THIS company.
	StakeholderID scalar `json:"stakeholderId"`
	// Capital is the money invested, in the company's currency.
	Capital scalar `json:"capital"`
	// Type is PRE_MONEY or POST_MONEY — which side of the new money the cap is measured on.
	Type scalar `json:"type"`
	// Status is DRAFT, ACTIVE, PENDING, EXPIRED or CANCELLED.
	Status scalar `json:"status"`
	// IssueDate is when the SAFE was signed, YYYY-MM-DD.
	IssueDate scalar `json:"issueDate"`
	// BoardApprovalDate is when the board approved it, YYYY-MM-DD.
	BoardApprovalDate scalar `json:"boardApprovalDate"`
	// ValuationCap is the valuation the SAFE converts at, at most. Optional; omit for an uncapped SAFE.
	ValuationCap scalar `json:"valuationCap,omitempty"`
	// DiscountRate is the discount to the next round's price, as a percentage. Optional.
	DiscountRate scalar `json:"discountRate,omitempty"`
	// AdditionalTerms is free text for anything the fields above do not carry. Optional.
	AdditionalTerms scalar `json:"additionalTerms,omitempty"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE rather than about shape.
func (in *captableSafeIn) UnmarshalJSON(b []byte) error {
	type v captableSafeIn
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableSafeIn(out)
	return nil
}

// RecordSafe records a SAFE — a simple agreement for future equity.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) recordSafe(ctx context.Context, in *captableSafeIn) (*captableCreated, error) {
	var out captableCreated
	err := o.write(ctx, "safes.create", in.sizedIn, nil, map[string]bodyField{
		"publicId":          in.PublicID,
		"stakeholderId":     in.StakeholderID,
		"capital":           in.Capital,
		"type":              in.Type,
		"status":            in.Status,
		"issueDate":         in.IssueDate,
		"boardApprovalDate": in.BoardApprovalDate,
		"valuationCap":      in.ValuationCap,
		"discountRate":      in.DiscountRate,
		"additionalTerms":   in.AdditionalTerms,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableConvertibleIn is the body of recordConvertible.
//
// Every field is one the "convertibles.create" engine route reads.
type captableConvertibleIn struct {
	sizedIn
	// PublicID is the note's identifier. It must be UNIQUE within the company; reusing one is refused 409.
	PublicID scalar `json:"publicId"`
	// StakeholderID is the lender. It must name a stakeholder of THIS company.
	StakeholderID scalar `json:"stakeholderId"`
	// Capital is the principal lent, in the company's currency.
	Capital scalar `json:"capital"`
	// Type is CCD, OCD or NOTE.
	Type scalar `json:"type"`
	// Status is DRAFT, ACTIVE, PENDING, EXPIRED or CANCELLED.
	Status scalar `json:"status"`
	// IssueDate is when the note was issued, YYYY-MM-DD.
	IssueDate scalar `json:"issueDate"`
	// BoardApprovalDate is when the board approved it, YYYY-MM-DD.
	BoardApprovalDate scalar `json:"boardApprovalDate"`
	// ConversionCap is the valuation the note converts at, at most. Optional.
	ConversionCap scalar `json:"conversionCap,omitempty"`
	// DiscountRate is the discount to the next round's price, as a percentage. Optional.
	DiscountRate scalar `json:"discountRate,omitempty"`
	// InterestRate is the annual interest the principal accrues, as a percentage. Optional.
	InterestRate scalar `json:"interestRate,omitempty"`
	// AdditionalTerms is free text for anything the fields above do not carry. Optional.
	AdditionalTerms scalar `json:"additionalTerms,omitempty"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE rather than about shape.
func (in *captableConvertibleIn) UnmarshalJSON(b []byte) error {
	type v captableConvertibleIn
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableConvertibleIn(out)
	return nil
}

// RecordConvertible records a convertible note.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) recordConvertible(ctx context.Context, in *captableConvertibleIn) (*captableCreated, error) {
	var out captableCreated
	err := o.write(ctx, "convertibles.create", in.sizedIn, nil, map[string]bodyField{
		"publicId":          in.PublicID,
		"stakeholderId":     in.StakeholderID,
		"capital":           in.Capital,
		"type":              in.Type,
		"status":            in.Status,
		"issueDate":         in.IssueDate,
		"boardApprovalDate": in.BoardApprovalDate,
		"conversionCap":     in.ConversionCap,
		"discountRate":      in.DiscountRate,
		"interestRate":      in.InterestRate,
		"additionalTerms":   in.AdditionalTerms,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableRoundIn is the body of openRound.
//
// Every field is one the "rounds.create" engine route reads.
type captableRoundIn struct {
	sizedIn
	// Name is the round's name, e.g. "Series A".
	Name scalar `json:"name"`
	// RoundType is PRICED, SAFE, CONVERTIBLE or CONVERTIBLE_NOTE. Only PRICED takes a share class and a price.
	RoundType scalar `json:"roundType"`
	// TargetAmount is how much the round aims to raise, in the company's currency.
	TargetAmount scalar `json:"targetAmount"`
	// ShareClassID is the class investors receive. It must name a class of THIS company.
	ShareClassID scalar `json:"shareClassId"`
	// PricePerShare is the price investors pay per share. An investment into a round with a price ISSUES the shares it buys; one into a round priced later records the money alone.
	PricePerShare scalar `json:"pricePerShare"`
	// PreMoneyValuation is the company's valuation before the new money. Optional.
	PreMoneyValuation scalar `json:"preMoneyValuation,omitempty"`
}

// UnmarshalJSON records the body without judging it, so the 413 stays a decision
// about SIZE rather than about shape.
func (in *captableRoundIn) UnmarshalJSON(b []byte) error {
	type v captableRoundIn
	var out v
	in.Fill(maxBody, b, &out)
	out.sizedIn = in.sizedIn
	*in = captableRoundIn(out)
	return nil
}

// OpenRound opens a priced round that investments can be added to.
//
// The round opens OPEN; investing into a closed one is refused.
//
// Only a SuperAdmin or an admin of the org may call it; a member who is neither is
// refused 403.
func (o ops) openRound(ctx context.Context, in *captableRoundIn) (*captableCreated, error) {
	var out captableCreated
	err := o.write(ctx, "rounds.create", in.sizedIn, nil, map[string]bodyField{
		"name":              in.Name,
		"roundType":         in.RoundType,
		"targetAmount":      in.TargetAmount,
		"shareClassId":      in.ShareClassID,
		"pricePerShare":     in.PricePerShare,
		"preMoneyValuation": in.PreMoneyValuation,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// captableCreated is what a create answers: the id of the row it wrote, plus the
// cap table's own sentence.
//
// The id is the fact a caller needs — every later write addresses the row by it —
// and it is the reason a create cannot answer the bare {message, success} an
// update does.
type captableCreated struct {
	// ID is the created row's id.
	ID string `json:"id"`
	// Message is the human sentence the cap table wrote, e.g. "Share issued".
	Message string `json:"message"`
	// Success is true when the row was written.
	Success bool `json:"success"`
}
