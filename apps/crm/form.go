package crm

// form.go — a completed response to one of the org's forms (/v1/form), on the
// timeline, and an event the org's site stated, on the timeline.
//
// A response is an activity of kind "form" titled by its form, keyed by
// "form:<response id>" so filing it twice is one entry. It is on the person the
// response is from when the forms service knew them (their CRM person id), and on
// the org's own timeline when it did not: an activity with no person, which the
// timeline holds as it holds any other. The person's address fills the person and
// never the entry: the person holds it.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/zap-proto/zip"
)

// PersonID is the CRM person an address is: one person per address, however many
// forms, lists, mails and events name it. It is the join key every surface that
// speaks of a person carries instead of the address.
func PersonID(address string) string { return personID(address) }

// FormFiling is one completed response as the timeline files it.
type FormFiling struct {
	// Ref is the entry's key, "form:<response id>".
	Ref string
	// Title is the form's title, Form its id, Public its public id, Kind its kind.
	Title, Form, Public, Kind string
	// Person is the CRM person; empty files on the org's own timeline.
	Person string
	// Email, Name and Company fill the person: created when missing, given only
	// the fields still empty when held.
	Email, Name, Company string
	// List is the list the person joins, by name; empty joins none.
	List string
	// Answers are each question and what was said.
	Answers []map[string]any
	// Hidden are the values the page passed in.
	Hidden map[string]string
	// Visitor is the page's visitor id, Subject the signed-in person's subject,
	// Path the page.
	Visitor, Subject, Path string
	// Verified is whether the person is the signed-in respondent. An unverified
	// filing is a claim someone typed: the entry says so, it is on the person
	// only when the CRM already holds them, and it changes nothing about them,
	// joins no list and records no consent.
	Verified bool
	// Phone is the phone number the respondent typed, as typed.
	Phone string
	// Consent is the respondent's answer to the form's consent question, exactly
	// as given; nil when the form asks none or it was left unanswered. It is
	// kept as said and never inferred.
	Consent *Consent
	// Intake files the response on arrival as a person (created, or matched by
	// address, else by phone, without overwriting what the CRM holds) and an
	// opportunity linked to them, even when the address is only a claim.
	Intake bool
}

// Consent is a consent question and the answer given to it.
type Consent struct{ Question, Answer string }

// FileForm files one completed response at the moment it was completed: the
// person (and their place on the list) when a signed-in respondent names one,
// then the entry. A claim is filed on the person it names only when the CRM
// already holds them, marked unverified, and on the org's own timeline otherwise.
func FileForm(ctx context.Context, org string, d FormFiling, at time.Time) error {
	on := d.Person
	startup := isStartupApplication(d)
	switch {
	case startup:
		id, err := startupApplication(ctx, org, d, at)
		if err != nil {
			return err
		}
		if id != "" {
			on = id
		}
	case d.Intake:
		id, err := intake(ctx, org, d, at)
		if err != nil {
			return err
		}
		if id != "" {
			on = id
		}
	case !d.Verified && on != "":
		held, err := get(ctx, org, People, on)
		if err != nil {
			return err
		}
		if held == nil {
			on = ""
		}
	}
	if d.Verified && d.Person != "" && d.Email != "" {
		p := map[string]any{"id": d.Person, "emails": email(d.Email), "lifecycle": "lead", "source": "form:" + d.Public}
		if n := strings.TrimSpace(d.Name); n != "" {
			p["name"] = name(n)
		}
		if err := person(ctx, org, "application", p); err != nil {
			return err
		}
		if l := strings.TrimSpace(d.List); l != "" {
			list := map[string]any{"id": recordID("list", strings.ToLower(l)), "name": l, "object": "people", "purpose": "People who joined it through a form"}
			if err := record(ctx, org, "application", Lists, list); err != nil {
				return err
			}
			if err := record(ctx, org, "application", ListMembers, map[string]any{
				"id": recordID("member", list["id"].(string)+d.Person), "list": list["id"], "person": d.Person,
				"source": "api", "consent_at": stamp(at),
			}); err != nil {
				return err
			}
		}
	}
	data := map[string]any{"kind": d.Kind, "form": d.Form, "public_id": d.Public, "verified": d.Verified}
	set(data, "company", strings.TrimSpace(d.Company))
	set(data, "phone", strings.TrimSpace(d.Phone))
	if d.Consent != nil {
		data["consent"] = map[string]any{"question": d.Consent.Question, "answer": d.Consent.Answer}
	}
	set(data, "visitor", d.Visitor)
	set(data, "account", d.Subject)
	set(data, "path", d.Path)
	if d.Path != "" {
		set(data, "source", d.Path)
	} else if d.Public != "" {
		set(data, "source", "form:"+d.Public)
	}
	if p := strings.TrimSpace(d.Hidden["program"]); p != "" {
		set(data, "program", p)
	} else {
		pub := strings.ToLower(d.Public)
		switch {
		case strings.HasSuffix(pub, ".help-chat") || strings.HasSuffix(pub, ".support"):
			data["program"] = "support"
		case strings.HasSuffix(pub, ".sales-chat"):
			data["program"] = "chat"
		case strings.HasSuffix(pub, "-feedback"):
			data["program"] = "feedback"
		case strings.HasSuffix(pub, ".startups-apply"):
			data["program"] = "startups"
		}
	}
	if len(d.Answers) > 0 {
		data["answers"] = d.Answers
	}
	if len(d.Hidden) > 0 {
		data["hidden"] = d.Hidden
	}
	subject := d.Title
	if !d.Verified && d.Person != "" && !d.Intake && !startup {
		subject = "Unverified: " + d.Title
	}
	a := map[string]any{
		"source_id": d.Ref,
		"kind":      "form",
		"direction": "in",
		"channel":   "web",
		"subject":   subject,
		"at":        stamp(at),
		"data":      data,
	}
	set(a, "person", on)
	if len(d.Answers) > 0 {
		v, _ := d.Answers[0]["answer"].(string)
		set(a, "snippet", snippet(v))
	}
	return form(ctx, org, "application", a)
}

// EventFiling is one event the org's site stated, as the timeline files it.
type EventFiling struct {
	// Ref is the entry's key, "event:<event id>".
	Ref string
	// Person is the CRM person the event is from. Required.
	Person string
	// Email fills the person when it is the address the event named.
	Email string
	// Kind is the activity's kind, one of the timeline's kinds; Title its subject.
	Kind, Title string
	// Data is what of the event the entry keeps.
	Data map[string]any
}

// FileEvent files one event on its person's timeline, once.
func FileEvent(ctx context.Context, org string, d EventFiling, at time.Time) error {
	if d.Email != "" {
		if err := person(ctx, org, "application", map[string]any{"id": d.Person, "emails": email(d.Email), "lifecycle": "lead", "source": "event"}); err != nil {
			return err
		}
	} else if held, err := get(ctx, org, People, d.Person); err != nil || held == nil {
		return errNoPerson(err)
	}
	return form(ctx, org, "application", map[string]any{
		"source_id": d.Ref,
		"kind":      d.Kind,
		"direction": "in",
		"channel":   "web",
		"subject":   d.Title,
		"at":        stamp(at),
		"person":    d.Person,
		"data":      d.Data,
	})
}

// ErrNoPerson is an event naming a person the CRM does not hold.
var ErrNoPerson = errors.New("crm: the event names no person the CRM holds")

// errNoPerson is a read that failed, or else the person missing.
func errNoPerson(err error) error {
	if err != nil {
		return err
	}
	return ErrNoPerson
}

// Kinds are the kinds an activity on the timeline may be, as module crm
// declares them.
var Kinds = []string{"email", "sms", "whatsapp", "chat", "call", "meeting", "note", "form", "order", "task", "booking", "system"}

// intake files a response on arrival as the person it is from and an opportunity
// linked to them, and answers the person's id ("" when the response names neither
// an address nor a phone, which files on the org's own timeline).
//
// The person is the address's (one person per address, however many forms), else
// the phone's. A person the CRM holds keeps every field they have: a field still
// empty is filled and nothing else, their consent included. The opportunity's id
// is derived from the response's reference, so a retry or a duplicate delivery
// is the one opportunity.
//
// A phone number that does not meet the person's phone field is kept on the
// timeline entry as typed and never costs the lead.
func intake(ctx context.Context, org string, d FormFiling, at time.Time) (string, error) {
	address, tel := strings.TrimSpace(d.Email), telephone(d.Phone)
	var id string
	switch {
	case address != "":
		id = personID(address)
	case tel != "":
		id = recordID("person", "tel:"+tel)
	default:
		return "", nil
	}
	p := map[string]any{"id": id, "lifecycle": "lead", "source": "form:" + d.Public}
	set(p, "emails", email(strings.ToLower(address)))
	if n := strings.TrimSpace(d.Name); n != "" {
		p["name"] = name(n)
	}
	if err := person(ctx, org, "application", p); err != nil {
		return "", err
	}
	if c := d.Consent; c != nil {
		held, err := get(ctx, org, People, id)
		if err != nil {
			return "", err
		}
		if held != nil && empty(held["consent"]) {
			given := map[string]any{"question": c.Question, "answer": c.Answer, "form": d.Public, "response": d.Ref, "at": stamp(at)}
			if err := upsert(ctx, org, "application", People, "", map[string]any{"id": id, "consent": given}); err != nil {
				return "", err
			}
		}
	}
	if tel != "" {
		err := person(ctx, org, "application", map[string]any{"id": id, "phones": map[string]any{"primaryPhoneNumber": tel}})
		var he *zip.HTTPError
		if err != nil && !(errors.As(err, &he) && he.Status == http.StatusBadRequest) {
			return "", err
		}
	}
	opp := map[string]any{"id": recordID("opportunity", d.Ref), "name": d.Title, "pipeline": "sales", "stage": "new", "contact": id}
	if err := record(ctx, org, "application", Opportunities, opp); err != nil {
		return "", err
	}
	return id, nil
}

// telephone is a typed phone number as the CRM matches one: digits, with a leading
// plus kept and a leading 00 read as one; "" when it has fewer than seven digits.
func telephone(s string) string {
	var b strings.Builder
	for i, r := range strings.TrimSpace(s) {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && i == 0:
			b.WriteRune(r)
		}
	}
	n := b.String()
	if strings.HasPrefix(n, "00") {
		n = "+" + n[2:]
	}
	if len(strings.TrimPrefix(n, "+")) < 7 {
		return ""
	}
	return n
}

// isStartupApplication reports whether a form filing is a Startup Program application.
func isStartupApplication(d FormFiling) bool {
	pub := strings.ToLower(strings.TrimSpace(d.Public))
	if strings.HasSuffix(pub, ".startups-apply") || pub == "startups-apply" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(d.Hidden["program"]), "startups")
}

// answerLookup finds the first non-empty answer whose question matches any candidate label.
func answerLookup(answers []map[string]any, questions ...string) string {
	for _, qa := range answers {
		q, _ := qa["question"].(string)
		q = strings.ToLower(strings.TrimSpace(q))
		if q == "" {
			continue
		}
		for _, want := range questions {
			if q == strings.ToLower(want) {
				if v, ok := qa["answer"].(string); ok && strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v)
				}
			}
		}
	}
	return ""
}

// startupApplication files a Startup Program application on arrival (even before
// email verification): it upserts the applicant as a person lead (never overwriting
// held fields) and creates an idempotent record in the applications collection.
func startupApplication(ctx context.Context, org string, d FormFiling, at time.Time) (string, error) {
	address := strings.ToLower(strings.TrimSpace(d.Email))
	if address == "" {
		address = strings.ToLower(answerLookup(d.Answers, "Email", "Work email"))
	}
	contactName := strings.TrimSpace(d.Name)
	if contactName == "" {
		contactName = answerLookup(d.Answers, "Your name", "Full name", "Name")
	}
	companyName := strings.TrimSpace(d.Company)
	if companyName == "" {
		companyName = answerLookup(d.Answers, "Company name", "Company")
	}
	website := answerLookup(d.Answers, "Website", "Company website", "URL")
	role := answerLookup(d.Answers, "Your role", "Role", "Title")
	fundingStage := answerLookup(d.Answers, "Company stage", "Funding stage", "Stage")
	investors := answerLookup(d.Answers, "Investors (funds, angels)", "Investors")
	tier1Str := answerLookup(d.Answers, "Tier-1 funds", "Tier-1 investors")
	amountRaised := answerLookup(d.Answers, "Amount raised")
	teamSize := answerLookup(d.Answers, "Team size")
	building := answerLookup(d.Answers, "What are you building?", "What are you building")
	useCases := answerLookup(d.Answers, "What will you use Hanzo for?")
	infraSpend := answerLookup(d.Answers, "Current infra / compute spend per month", "Infra spend")
	byoCompute := answerLookup(d.Answers, "I want to bring my own compute", "BYO compute")
	byoHardware := answerLookup(d.Answers, "What hardware do you have?", "BYO hardware")
	techstars := answerLookup(d.Answers, "Techstars affiliation", "Techstars")
	heardVia := answerLookup(d.Answers, "How did you hear about us?", "Heard via")

	var pid string
	if address != "" {
		pid = personID(address)
		p := map[string]any{
			"id":        pid,
			"emails":    email(address),
			"lifecycle": "lead",
			"source":    "form:" + d.Public,
		}
		if contactName != "" {
			p["name"] = name(contactName)
		}
		set(p, "job_title", role)
		if err := person(ctx, org, "application", p); err != nil {
			return "", err
		}
	}

	if companyName == "" {
		if contactName != "" {
			companyName = contactName
		} else if _, dom, ok := strings.Cut(address, "@"); ok && dom != "" {
			companyName = dom
		} else {
			companyName = "Unknown"
		}
	}

	meta := map[string]any{
		"form":         d.Form,
		"public_id":    d.Public,
		"response_ref": d.Ref,
		"verified":     d.Verified,
	}
	set(meta, "fundingStage", fundingStage)
	set(meta, "investors", investors)
	set(meta, "tier1Investors", tier1Str)
	set(meta, "amountRaised", amountRaised)
	set(meta, "teamSize", teamSize)
	set(meta, "building", building)
	set(meta, "useCases", useCases)
	set(meta, "infraSpend", infraSpend)
	set(meta, "byoCompute", byoCompute)
	set(meta, "byoHardware", byoHardware)
	set(meta, "techstarsBatch", techstars)
	set(meta, "heardVia", heardVia)
	set(meta, "path", d.Path)
	if len(d.Hidden) > 0 {
		meta["hidden"] = d.Hidden
	}

	note := "Submitted via " + d.Public
	if strings.TrimSpace(d.Title) != "" {
		note = "Submitted via " + strings.TrimSpace(d.Title)
	}
	app := map[string]any{
		"id":           recordID("application", d.Ref),
		"company":      companyName,
		"contact_name": contactName,
		"role":         role,
		"stage":        "applied",
		"tier1":        tier1Str != "",
		"metadata":     meta,
		"events": []map[string]any{{
			"from": "",
			"to":   "applied",
			"at":   at.UTC().Unix(),
			"by":   "form:" + d.Public,
			"note": note,
		}},
	}
	set(app, "emails", email(address))
	set(app, "website", link(website, companyName))
	set(app, "promoted_contact", pid)
	if err := record(ctx, org, "application", Applications, app); err != nil {
		return "", err
	}
	return pid, nil
}
