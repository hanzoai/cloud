package form

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hanzoai/cloud/apps/crm"
	"github.com/hanzoai/cloud/client"
	basepeer "github.com/hanzoai/cloud/client/base"
	"github.com/hanzoai/cloud/sdk/plane"
	forms "github.com/hanzoai/form"
)

// website is an installer's enquiry form: a typed address, a phone and a consent
// question, filed as a person and an opportunity on arrival, answered only from
// the installer's own site.
var website = map[string]any{
	"slug": "enquiry", "title": "Get a quote",
	"fields": []any{
		map[string]any{"ref": "name", "type": "short_text", "title": "Your name"},
		map[string]any{"ref": "email", "type": "email", "title": "Your email"},
		map[string]any{"ref": "phone", "type": "phone", "title": "Your phone"},
		map[string]any{"ref": "ok", "type": "yes_no", "title": "May we contact you?"},
	},
	"settings": map[string]any{"origins": []any{"https://solar.example.com"}},
	"sinks":    map[string]any{"crm": map[string]any{"email": "email", "name": "name", "phone": "phone", "consent": "ok", "intake": true}},
}

func enquiry(token string) map[string]any {
	return map[string]any{"token": token, "answers": []any{
		map[string]any{"field": "name", "text": "Ada Lovelace"},
		map[string]any{"field": "email", "text": "ada@example.com"},
		map[string]any{"field": "phone", "text": "087 123 4567"},
		map[string]any{"field": "ok", "boolean": true},
	}}
}

func total(t *testing.T, org, collection string) int {
	t.Helper()
	page, err := basepeer.BaseList(plane.For(context.Background(), org), &client.BaseListIn{Collection: collection, PerPage: 1})
	if err != nil {
		return 0
	}
	return page.TotalItems
}

// An enquiry from the form's own site is a lead the moment it arrives: a person
// and an opportunity in the form's org, once however often it is delivered, with
// the consent as the visitor gave it. Another org holds nothing of it.
func TestAnEnquiryIsALeadOnArrival(t *testing.T) {
	r := mount(t)
	if code, body := r.do("POST", "/v1/form/forms", website, admin); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	from := map[string]string{"Origin": "https://solar.example.com"}
	var receipt forms.Receipt
	for range 2 {
		code, body := r.do("POST", "/v1/form/public/acme.enquiry/responses", enquiry("enq_00000001"), from)
		if code != http.StatusCreated {
			t.Fatalf("submit: %d %s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &receipt)
	}
	a := activity(t, "acme", "form:"+receipt.ID)
	ctx := plane.For(context.Background(), "acme")
	got, err := basepeer.BaseGet(ctx, &client.BaseGetIn{Collection: crm.People, ID: crm.PersonID("ada@example.com")})
	if err != nil || a["person"] != crm.PersonID("ada@example.com") {
		t.Fatalf("the person: %v, entry on %v", err, a["person"])
	}
	var p map[string]any
	_ = json.Unmarshal(got.Record, &p)
	if c, _ := p["consent"].(map[string]any); c["answer"] != "Yes" || c["question"] != "May we contact you?" {
		t.Fatalf("consent = %v", p["consent"])
	}
	if people, opps := total(t, "acme", crm.People), total(t, "acme", crm.Opportunities); people != 1 || opps != 1 {
		t.Fatalf("people %d, opportunities %d; a duplicate delivery files once", people, opps)
	}
	if n := total(t, "other", crm.People) + total(t, "other", crm.Opportunities); n != 0 {
		t.Fatalf("another org holds %d records of it", n)
	}
}

// A page that is not the form's own site is refused, and nothing is stored.
func TestAnEnquiryFromAnotherSiteIsRefused(t *testing.T) {
	r := mount(t)
	if code, body := r.do("POST", "/v1/form/forms", website, admin); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	for _, hdr := range []map[string]string{{"Origin": "https://evil.example.com"}, nil} {
		if code, body := r.do("POST", "/v1/form/public/acme.enquiry/responses", enquiry("enq_00000002"), hdr); code != http.StatusForbidden {
			t.Fatalf("%v: %d %s", hdr, code, body)
		}
	}
	if n := total(t, "acme", crm.People) + total(t, "acme", forms.Responses); n != 0 {
		t.Fatalf("a refused submission left %d records", n)
	}
}

// Submitting an org's startups-apply form (even unverified) files both an
// application record and a person lead in that org's Base, idempotently.
func TestStartupsApplyFilesApplicationAndPerson(t *testing.T) {
	r := mount(t)
	startupsForm := map[string]any{
		"slug": "startups-apply", "title": "Hanzo Startup Program application",
		"fields": []any{
			map[string]any{"ref": "company", "type": "short_text", "title": "Company name", "required": true},
			map[string]any{"ref": "website", "type": "short_text", "title": "Website"},
			map[string]any{"ref": "contact_name", "type": "short_text", "title": "Your name", "required": true},
			map[string]any{"ref": "email", "type": "email", "title": "Email", "required": true},
			map[string]any{"ref": "role", "type": "short_text", "title": "Your role"},
			map[string]any{"ref": "building", "type": "long_text", "title": "What are you building?"},
		},
		"sinks": map[string]any{"crm": map[string]any{"name": "contact_name", "email": "email", "company": "company"}},
	}
	if code, body := r.do("POST", "/v1/form/forms", startupsForm, admin); code != http.StatusCreated {
		t.Fatalf("create startups form: %d %s", code, body)
	}
	sub := map[string]any{"token": "stu_00000001", "answers": []any{
		map[string]any{"field": "company", "text": "Nova AI"},
		map[string]any{"field": "website", "text": "https://nova.example"},
		map[string]any{"field": "contact_name", "text": "Ada Lovelace"},
		map[string]any{"field": "email", "text": "ada@nova.example"},
		map[string]any{"field": "role", "text": "Founder"},
		map[string]any{"field": "building", "text": "Autonomous infrastructure"},
	}}
	var receipt forms.Receipt
	for range 2 {
		code, body := r.do("POST", "/v1/form/public/acme.startups-apply/responses", sub, nil)
		if code != http.StatusCreated {
			t.Fatalf("submit: %d %s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &receipt)
	}
	a := activity(t, "acme", "form:"+receipt.ID)
	if a["person"] != crm.PersonID("ada@nova.example") {
		t.Fatalf("activity person = %v, want %s", a["person"], crm.PersonID("ada@nova.example"))
	}
	if people, apps := total(t, "acme", crm.People), total(t, "acme", crm.Applications); people != 1 || apps != 1 {
		t.Fatalf("people=%d applications=%d; want 1 and 1", people, apps)
	}
	if otherApps := total(t, "other", crm.Applications); otherApps != 0 {
		t.Fatalf("other org applications=%d; want 0", otherApps)
	}
}
