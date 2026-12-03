package crm

import (
	"context"
	"strings"
	"testing"

	"github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/sdk/plane"
)

func enquiry(email string) FormFiling {
	return FormFiling{
		Ref: "form:resp_0001", Title: "Get a quote", Form: "f1", Public: "acme.enquiry", Kind: "form",
		Person: PersonID(email), Email: email, Name: "Ada Lovelace", Phone: "087 123 4567", Intake: true,
		Consent: &Consent{Question: "May we contact you?", Answer: "Yes"},
	}
}

// An intake response is a person and an opportunity linked to them, from a typed
// address nobody had verified, with the consent as given.
func TestAnEnquiryIsAPersonAndAnOpportunityOnArrival(t *testing.T) {
	ctx := open(t)
	if err := FileForm(ctx, org, enquiry("Ada@Example.com"), filedAt); err != nil {
		t.Fatalf("file: %v", err)
	}
	p := must(t, ctx, People, personID("ada@example.com"))
	if p["lifecycle"] != "lead" || p["source"] != "form:acme.enquiry" || jsonOf(p["name"]) != `{"firstName":"Ada","lastName":"Lovelace"}` {
		t.Fatalf("person = %v", p)
	}
	c, _ := p["consent"].(map[string]any)
	if c["question"] != "May we contact you?" || c["answer"] != "Yes" || c["response"] != "form:resp_0001" {
		t.Fatalf("consent = %v", p["consent"])
	}
	opp := must(t, ctx, Opportunities, recordID("opportunity", "form:resp_0001"))
	if opp["name"] != "Get a quote" || opp["contact"] != p["id"] || opp["stage"] != "new" {
		t.Fatalf("opportunity = %v", opp)
	}
	a, err := formOf(ctx, org, "form:resp_0001")
	if err != nil || a == nil || a["person"] != p["id"] || a["subject"] != "Get a quote" {
		t.Fatalf("the entry is on the person, not marked unverified: %v %v", a, err)
	}
	if n := count(t, ctx, ListMembers, ""); n != 0 {
		t.Fatalf("a claim joined %d lists", n)
	}
}

// A retry, or a second delivery of the same response, files once.
func TestAnEnquiryDeliveredTwiceIsFiledOnce(t *testing.T) {
	ctx := open(t)
	for range 3 {
		if err := FileForm(ctx, org, enquiry("ada@example.com"), filedAt); err != nil {
			t.Fatalf("file: %v", err)
		}
	}
	for collection, want := range map[string]int{People: 1, Opportunities: 1, Activities: 1} {
		if n := count(t, ctx, collection, ""); n != want {
			t.Errorf("%s = %d, want %d", collection, n, want)
		}
	}
	// A second response from the same address is a second opportunity on one person.
	again := enquiry("ada@example.com")
	again.Ref = "form:resp_0002"
	if err := FileForm(ctx, org, again, filedAt); err != nil {
		t.Fatal(err)
	}
	if p, o := count(t, ctx, People, ""), count(t, ctx, Opportunities, ""); p != 1 || o != 2 {
		t.Fatalf("people %d, opportunities %d; want 1 and 2", p, o)
	}
}

// A person the team holds keeps everything they have, their consent included; what
// is empty is filled.
func TestAnEnquiryNeverOverwritesAHeldPerson(t *testing.T) {
	ctx := open(t)
	held := map[string]any{
		"id": personID("ada@example.com"), "emails": email("ada@example.com"), "job_title": "CTO", "lifecycle": "customer",
		"name": name("Augusta King"), "consent": map[string]any{"answer": "No", "question": "Earlier"},
	}
	if err := upsert(ctx, org, "application", People, "", held); err != nil {
		t.Fatal(err)
	}
	if err := FileForm(ctx, org, enquiry("ada@example.com"), filedAt); err != nil {
		t.Fatalf("file: %v", err)
	}
	p := must(t, ctx, People, personID("ada@example.com"))
	if p["job_title"] != "CTO" || p["lifecycle"] != "customer" || jsonOf(p["name"]) != `{"firstName":"Augusta","lastName":"King"}` {
		t.Fatalf("a held person was overwritten: %v", p)
	}
	if c, _ := p["consent"].(map[string]any); c["answer"] != "No" || c["question"] != "Earlier" || c["response"] != nil {
		t.Fatalf("a held consent was overwritten: %v", p["consent"])
	}
	if n := count(t, ctx, People, ""); n != 1 {
		t.Fatalf("people = %d", n)
	}
}

// No consent given is none recorded, and a "No" is recorded as the No it is.
func TestConsentIsAsGivenNeverInvented(t *testing.T) {
	ctx := open(t)
	silent := enquiry("quiet@example.com")
	silent.Consent = nil
	refused := enquiry("no@example.com")
	refused.Ref, refused.Consent = "form:resp_0003", &Consent{Question: "May we contact you?", Answer: "No"}
	for _, d := range []FormFiling{silent, refused} {
		if err := FileForm(ctx, org, d, filedAt); err != nil {
			t.Fatal(err)
		}
	}
	if p := must(t, ctx, People, personID("quiet@example.com")); !empty(p["consent"]) {
		t.Fatalf("a consent was invented: %v", p["consent"])
	}
	if p := must(t, ctx, People, personID("no@example.com")); jsonOf(p["consent"]) == "" || !strings.Contains(jsonOf(p["consent"]), `"answer":"No"`) {
		t.Fatalf("a refusal was not kept as given: %v", p["consent"])
	}
}

// A phone-only enquiry is a person known by their number; the same number again is
// the same person, and a bad number never costs the lead.
func TestAPhoneKnowsAPerson(t *testing.T) {
	ctx := open(t)
	d := FormFiling{Ref: "form:resp_0004", Title: "Call me", Public: "acme.call", Kind: "form", Phone: "00353 87 123 4567", Name: "Grace", Intake: true}
	if err := FileForm(ctx, org, d, filedAt); err != nil {
		t.Fatal(err)
	}
	d.Ref, d.Phone = "form:resp_0005", "+353871234567"
	if err := FileForm(ctx, org, d, filedAt); err != nil {
		t.Fatal(err)
	}
	if p, o := count(t, ctx, People, ""), count(t, ctx, Opportunities, ""); p != 1 || o != 2 {
		t.Fatalf("one number, one person: people %d, opportunities %d", p, o)
	}
	if got := telephone("00353 87 123 4567"); got != "+353871234567" {
		t.Fatalf("telephone = %q", got)
	}
	if got := telephone("12"); got != "" {
		t.Fatalf("a short number is none: %q", got)
	}
}

// An enquiry names no person to file and no phone: it is the org's own timeline
// entry, no person, no opportunity.
func TestAnEnquiryNamingNobodyIsTheOrgsOwn(t *testing.T) {
	ctx := open(t)
	d := FormFiling{Ref: "form:resp_0006", Title: "Hello", Public: "acme.enquiry", Kind: "form", Intake: true}
	if err := FileForm(ctx, org, d, filedAt); err != nil {
		t.Fatal(err)
	}
	if p, o := count(t, ctx, People, ""), count(t, ctx, Opportunities, ""); p != 0 || o != 0 {
		t.Fatalf("people %d, opportunities %d", p, o)
	}
}

// A response is filed in the org that owns the form and in no other.
func TestAnEnquiryIsFiledOnlyInItsOwnOrg(t *testing.T) {
	ctx := open(t)
	if err := Install(ctx, "other"); err != nil {
		t.Fatal(err)
	}
	if err := FileForm(ctx, org, enquiry("ada@example.com"), filedAt); err != nil {
		t.Fatal(err)
	}
	for _, collection := range []string{People, Opportunities, Activities} {
		page, err := listFn(plane.For(context.Background(), "other"), &client.BaseListIn{Collection: collection, PerPage: 1})
		if err != nil || page.TotalItems != 0 {
			t.Fatalf("org other holds %s: %v %v", collection, page, err)
		}
	}
}

// A Startup Program form response (even unverified) files both a person lead and
// an idempotent application record linked to that person, without overwriting held fields.
func TestStartupApplicationCreatesApplicationAndPerson(t *testing.T) {
	ctx := open(t)
	d := FormFiling{
		Ref: "form:resp_startup_1", Title: "Hanzo Startup Program application",
		Form: "33b2fa30185c150", Public: "acme.startups-apply", Kind: "form",
		Person: PersonID("founder@startup.example"), Email: "Founder@Startup.Example",
		Name: "Grace Hopper", Company: "Compiler Labs", Verified: false,
		Answers: []map[string]any{
			{"question": "Company name", "answer": "Compiler Labs"},
			{"question": "Website", "answer": "compiler.example"},
			{"question": "Your name", "answer": "Grace Hopper"},
			{"question": "Email", "answer": "Founder@Startup.Example"},
			{"question": "Your role", "answer": "CEO"},
			{"question": "Company stage", "answer": "Seed"},
			{"question": "Tier-1 funds", "answer": "Sequoia, Techstars"},
			{"question": "What are you building?", "answer": "Next-gen AI compilers"},
		},
	}
	// Deliver twice to verify idempotency.
	for range 2 {
		if err := FileForm(ctx, org, d, filedAt); err != nil {
			t.Fatalf("FileForm: %v", err)
		}
	}
	if n := count(t, ctx, People, ""); n != 1 {
		t.Fatalf("people = %d, want 1", n)
	}
	if n := count(t, ctx, Applications, ""); n != 1 {
		t.Fatalf("applications = %d, want 1", n)
	}
	p := must(t, ctx, People, personID("founder@startup.example"))
	if p["lifecycle"] != "lead" || p["job_title"] != "CEO" {
		t.Fatalf("person = %v", p)
	}
	app := must(t, ctx, Applications, recordID("application", "form:resp_startup_1"))
	if app["company"] != "Compiler Labs" || app["stage"] != "applied" || app["tier1"] != true || app["promoted_contact"] != p["id"] {
		t.Fatalf("application = %v", app)
	}
	meta, _ := app["metadata"].(map[string]any)
	if meta["fundingStage"] != "Seed" || meta["building"] != "Next-gen AI compilers" {
		t.Fatalf("metadata = %v", meta)
	}
	a, err := formOf(ctx, org, "form:resp_startup_1")
	if err != nil || a == nil || a["person"] != p["id"] || a["subject"] != "Hanzo Startup Program application" {
		t.Fatalf("activity = %v, err = %v", a, err)
	}
}
