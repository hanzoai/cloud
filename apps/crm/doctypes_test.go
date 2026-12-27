package crm

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/framework"
	"hanzo.ai/cloud/harness/planetest"
	"hanzo.ai/cloud/sdk"
	_ "hanzo.ai/cloud/sdk/kit/master"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestDocTypesValid proves every CRM DocType is a well-formed schema and that
// every FieldLink target resolves within the crm module.
func TestDocTypesValid(t *testing.T) {
	dts := DocTypes()
	addrs := map[string]framework.DocType{}
	for _, dt := range dts {
		if err := dt.Validate(); err != nil {
			t.Fatalf("crm DocType %q invalid: %v", dt.Name, err)
		}
		addrs[dt.ID().String()] = dt
	}
	for _, dt := range dts {
		for _, f := range dt.Fields {
			if f.Fieldtype == framework.FieldLink {
				if _, ok := addrs[f.Options]; !ok {
					t.Fatalf("%s.%s links to %q which is not a CRM DocType", dt.Name, f.Fieldname, f.Options)
				}
			}
		}
	}
}

// TestCRMModelSpec locks the canonical CRM framework model, including
// individual Interaction, Outreach, Conversation, and Campaign tracking linked
// to Contact.
func TestCRMModelSpec(t *testing.T) {
	byName := map[string]framework.DocType{}
	for _, dt := range DocTypes() {
		if dt.Module != Module {
			t.Fatalf("%s: module want %q, got %q", dt.Name, Module, dt.Module)
		}
		byName[dt.Name] = dt
	}
	wantTypes := []string{
		"Company", "Contact", "Lead", "Deal",
		"Campaign", "Conversation", "Interaction", "Outreach",
	}
	for _, want := range wantTypes {
		if _, ok := byName[want]; !ok {
			t.Fatalf("missing CRM DocType %q", want)
		}
	}
	// Individual interactions, outreach touches, and conversations must link to Contact.
	for _, name := range []string{"Conversation", "Interaction", "Outreach"} {
		dt := byName[name]
		contact, ok := crmFieldOf(dt, "contact")
		if !ok || contact.Fieldtype != framework.FieldLink || contact.Options != DocTypeContact.String() || !contact.Reqd {
			t.Fatalf("%s.contact must be a required Link to %s, got %+v", name, DocTypeContact, contact)
		}
		if _, ok := crmFieldOf(dt, "channel"); !ok {
			t.Fatalf("%s missing channel field", name)
		}
		if _, ok := crmFieldOf(dt, "provider"); !ok {
			t.Fatalf("%s missing provider field", name)
		}
	}
	// Outreach links to Campaign and carries delivery/reply status.
	camp, ok := crmFieldOf(byName["Outreach"], "campaign")
	if !ok || camp.Fieldtype != framework.FieldLink || camp.Options != DocTypeCampaign.String() {
		t.Fatalf("Outreach.campaign must Link to %s, got %+v", DocTypeCampaign, camp)
	}
	status, ok := crmFieldOf(byName["Outreach"], "status")
	if !ok || status.Fieldtype != framework.FieldSelect || status.Default != "draft" {
		t.Fatalf("Outreach.status must be a Select defaulting to draft, got %+v", status)
	}
	// Interaction links to Conversation and Outreach and tracks thread/external ids.
	for _, link := range []struct {
		field string
		want  framework.ID
	}{
		{"conversation", DocTypeConversation},
		{"outreach", DocTypeOutreach},
		{"deal", DocTypeDeal},
	} {
		f, ok := crmFieldOf(byName["Interaction"], link.field)
		if !ok || f.Fieldtype != framework.FieldLink || f.Options != link.want.String() {
			t.Fatalf("Interaction.%s must Link to %s, got %+v", link.field, link.want, f)
		}
	}
}

func crmFieldOf(dt framework.DocType, name string) (framework.DocField, bool) {
	for _, f := range dt.Fields {
		if f.Fieldname == name {
			return f, true
		}
	}
	return framework.DocField{}, false
}

// TestCRMFrameworkRoundTrip exercises the CRM module over the real framework
// HTTP surface: install crm, create Company -> Contact -> Campaign ->
// Conversation -> Outreach -> Interaction -> Deal -> Lead, verify Link
// integrity rejects dangling Contact references (422), and verify filtering
// individual interactions and outreach touches by contact.
func TestCRMFrameworkRoundTrip(t *testing.T) {
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	planetest.Manager(t)
	planetest.Entitled(t, func(_, product string) bool { return product == Module })
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := framework.Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("mount framework: %v", err)
	}
	t.Cleanup(func() { _ = framework.Shutdown() })
	const tenant = "acme"

	if code, body := fwCall(t, app, http.MethodPost, "/v1/framework/modules/crm/install", tenant, nil); code != http.StatusOK {
		t.Fatalf("install crm want 200, got %d (%s)", code, body)
	}

	companyName := fwCreate(t, app, tenant, DocTypeCompany, map[string]any{
		"name": "Analytical Engines", "domain": "analytical.co", "size": "1-49",
	})
	contactName := fwCreate(t, app, tenant, DocTypeContact, map[string]any{
		"name": "Ada Lovelace", "email": "ada@analytical.co", "company": companyName,
	})
	campaignName := fwCreate(t, app, tenant, DocTypeCampaign, map[string]any{
		"title": "Q4 Founder Outreach", "slug": "q4-founder-outreach", "channel": "email", "status": "active",
	})
	if campaignName != "q4-founder-outreach" {
		t.Fatalf("campaign autoname want q4-founder-outreach, got %q", campaignName)
	}
	convName := fwCreate(t, app, tenant, DocTypeConversation, map[string]any{
		"subject": "Partner intro", "contact": contactName, "company": companyName,
		"channel": "linkedin", "provider": "linkedin", "external_thread_id": "thr_001",
	})
	outreachName := fwCreate(t, app, tenant, DocTypeOutreach, map[string]any{
		"subject": "Quick hello", "contact": contactName, "company": companyName,
		"campaign": campaignName, "conversation": convName,
		"channel": "linkedin", "provider": "linkedin", "status": "sent",
		"external_id": "msg_out_1", "thread_id": "thr_001",
	})
	dealName := fwCreate(t, app, tenant, DocTypeDeal, map[string]any{
		"title": "Enterprise Seat Expansion", "contact": contactName, "company": companyName, "stage": "qualified",
	})
	_ = fwCreate(t, app, tenant, DocTypeLead, map[string]any{
		"title": "Ada inbound", "email": "ada@analytical.co", "contact": contactName, "company": companyName, "program": "beta",
	})
	_ = fwCreate(t, app, tenant, DocTypeInteraction, map[string]any{
		"subject": "Re: Quick hello", "contact": contactName, "company": companyName,
		"deal": dealName, "conversation": convName, "outreach": outreachName,
		"kind": "dm", "direction": "in", "channel": "linkedin", "provider": "linkedin",
		"external_id": "msg_in_2", "thread_id": "thr_001", "body": "Let's talk Tuesday.",
	})

	// Filtering individual interactions and outreach touches by Contact returns the recorded items.
	if n := fwListCount(t, app, tenant, "/v1/framework/"+DocTypeInteraction.String()+`?filters={"contact":"`+contactName+`"}`); n != 1 {
		t.Fatalf("interactions for contact want 1, got %d", n)
	}
	if n := fwListCount(t, app, tenant, "/v1/framework/"+DocTypeOutreach.String()+`?filters={"contact":"`+contactName+`","status":"sent"}`); n != 1 {
		t.Fatalf("sent outreach for contact want 1, got %d", n)
	}

	// Dangling Contact links are refused with 422 on both Interaction and Outreach.
	for _, dt := range []framework.ID{DocTypeInteraction, DocTypeOutreach} {
		code, _ := fwCall(t, app, http.MethodPost, "/v1/framework/"+dt.String(), tenant, map[string]any{
			"subject": "Ghost touch", "contact": "nonexistent-contact", "channel": "email", "provider": "resend",
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("%s dangling contact link want 422, got %d", dt, code)
		}
	}
}

func fwCreate(t *testing.T, app *zip.App, tenant string, dt framework.ID, body map[string]any) string {
	t.Helper()
	code, raw := fwCall(t, app, http.MethodPost, "/v1/framework/"+dt.String(), tenant, body)
	if code != http.StatusCreated {
		t.Fatalf("create %s want 201, got %d (%s)", dt, code, raw)
	}
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	name, _ := doc["name"].(string)
	if name == "" {
		t.Fatalf("created %s has empty name: %s", dt, raw)
	}
	return name
}

func fwCall(t *testing.T, app *zip.App, method, path, tenant string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Org-Id", tenant)
	req.Header.Set("X-User-Id", "u_"+tenant)
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func fwListCount(t *testing.T, app *zip.App, tenant, path string) int {
	t.Helper()
	code, body := fwCall(t, app, http.MethodGet, path, tenant, nil)
	if code != http.StatusOK {
		t.Fatalf("list %s want 200, got %d (%s)", path, code, body)
	}
	var res struct {
		Data []map[string]any `json:"data"`
	}
	_ = json.Unmarshal(body, &res)
	return len(res.Data)
}
