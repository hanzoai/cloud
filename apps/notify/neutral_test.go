// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package notify

import (
	"errors"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
)

func (f *fakeSMTP) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.accepted...)
}

// mailer is a service where each named org holds the fake server's account.
func mailer(f *fakeSMTP, orgs ...string) *service {
	m := map[string]string{}
	for _, org := range orgs {
		m["orgs/"+org+"/notify/mail/smtp-host"] = f.host
		m["orgs/"+org+"/notify/mail/smtp-port"] = f.port
		m["orgs/"+org+"/notify/mail/sender-email"] = org + "@example.com"
	}
	return &service{kms: fakeKMS{m: m}}
}

func code(org string) *client.Send {
	return &client.Send{Org: org, Channel: "email", To: "ada@example.com", Subject: "Your Acme sign-in link",
		Body: "<p>Acme</p>", Text: "Acme says 123456", Neutral: "Your verification code is 123456."}
}

func TestACodeOfAnOrgWithNoAccountIsSentByHomeInNeutralWords(t *testing.T) {
	t.Setenv("IAM_ORG", "home")
	f := startFakeSMTP(t)
	if _, err := send(t.Context(), mailer(f, "home"), code("acme")); err != nil {
		t.Fatal(err)
	}
	got := f.messages()
	if len(got) != 1 || !strings.Contains(got[0], "Your verification code is 123456.") {
		t.Fatalf("delivered %q, want the neutral wording once", got)
	}
	if strings.Contains(got[0], "Acme") || !strings.Contains(got[0], "home@example.com") {
		t.Errorf("delivered %q, want home's address and no word of the org's", got[0])
	}
}

func TestAnOrgWithAnAccountSendsItsOwnWords(t *testing.T) {
	t.Setenv("IAM_ORG", "home")
	f := startFakeSMTP(t)
	if _, err := send(t.Context(), mailer(f, "home", "acme"), code("acme")); err != nil {
		t.Fatal(err)
	}
	if got := f.messages(); len(got) != 1 || !strings.Contains(got[0], "acme@example.com") {
		t.Fatalf("delivered %q, want the org's own account", got)
	}
}

func TestAMessageWithoutNeutralWordsNeverLeavesThroughHome(t *testing.T) {
	t.Setenv("IAM_ORG", "home")
	f := startFakeSMTP(t)
	in := code("acme")
	in.Neutral = ""
	if _, err := send(t.Context(), mailer(f, "home"), in); !errors.Is(err, errNoAccount) {
		t.Fatalf("err = %v, want errNoAccount", err)
	}
	if got := f.messages(); len(got) != 0 {
		t.Fatalf("delivered %q, want nothing", got)
	}
}
