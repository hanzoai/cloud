package tel

// A caller that loses the answer to "place this call" must be able to find out
// whether it was placed, and to retry without dialling twice. These hold the three
// things that let it: the same Idempotency-Key acts once, a clientRef is kept and
// listed by inside the org, and neither reaches across orgs.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zap-proto/zip"

	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/hanzoai/cloud/sdk/locus"
)

// doKeyed is do with the Idempotency-Key header the caller names.
func doKeyed(t *testing.T, app *zip.App, method, path, bearer, key, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

func idOf(t *testing.T, body string) string {
	t.Helper()
	var out struct {
		ID        string `json:"id"`
		ClientRef string `json:"clientRef"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.ID == "" {
		t.Fatalf("not a record: %q (%v)", body, err)
	}
	return out.ID
}

func callBody(org, extra string) string {
	return `{"from":"` + e164(org) + `","to":"+15559999999"` + extra + `}`
}

func TestACallUnderOneKeyIsDialledOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, iss, s, _ := tenants(t)
		spy := s.State.carrier.(*carrierSpy)
		tok := person(t, iss, home)

		c1, b1 := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, "k-1", callBody(home, `,"clientRef":"op-7"`))
		c2, b2 := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, "k-1", callBody(home, `,"clientRef":"op-7"`))
		if c1 != http.StatusCreated || c2 != http.StatusCreated {
			t.Fatalf("first %d %s, repeat %d %s, want 201 both", c1, b1, c2, b2)
		}
		if idOf(t, b1) != idOf(t, b2) {
			t.Fatalf("the repeat placed another call: %s then %s", b1, b2)
		}
		if spy.dialled != 1 {
			t.Fatalf("the carrier was dialled %d times, want 1", spy.dialled)
		}
	})
}

func TestACallKeyUsedForAnotherCallIsRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, iss, s, _ := tenants(t)
		spy := s.State.carrier.(*carrierSpy)
		tok := person(t, iss, home)

		if code, body := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, "k-1", callBody(home, "")); code != http.StatusCreated {
			t.Fatalf("first call = %d %s", code, body)
		}
		other := `{"from":"` + e164(home) + `","to":"+15558888888"}`
		if code, body := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, "k-1", other); code != http.StatusConflict {
			t.Fatalf("same key, another call = %d %s, want 409", code, body)
		}
		if spy.dialled != 1 {
			t.Fatalf("the carrier was dialled %d times, want 1", spy.dialled)
		}
	})
}

func TestACallWithoutAKeyIsDialledEachTime(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, iss, s, _ := tenants(t)
		spy := s.State.carrier.(*carrierSpy)
		tok := person(t, iss, home)

		doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, "", callBody(home, ""))
		doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, "", callBody(home, ""))
		if spy.dialled != 2 {
			t.Fatalf("without a key the carrier was dialled %d times, want 2", spy.dialled)
		}
	})
}

// A refusal by the carrier made no call, so the key is free to be tried again.
func TestAKeyIsFreedWhenNothingWasPlaced(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, iss, s, _ := tenants(t)
		spy := s.State.carrier.(*carrierSpy)
		tok := person(t, iss, home)

		spy.refuse = true
		if code, body := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, "k-1", callBody(home, "")); code != http.StatusBadGateway {
			t.Fatalf("refused call = %d %s, want 502", code, body)
		}
		spy.refuse = false
		if code, body := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, "k-1", callBody(home, "")); code != http.StatusCreated {
			t.Fatalf("the retry under the same key = %d %s, want 201", code, body)
		}
		if spy.dialled != 1 {
			t.Fatalf("the carrier was dialled %d times, want 1", spy.dialled)
		}
	})
}

func TestAKeyBelongsToOneOrg(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, iss, s, _ := tenants(t)
		spy := s.State.carrier.(*carrierSpy)

		_, a := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", person(t, iss, home), "shared", callBody(home, ""))
		code, b := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", person(t, iss, victim), "shared", callBody(victim, ""))
		if code != http.StatusCreated {
			t.Fatalf("another org with the same key = %d %s, want its own 201", code, b)
		}
		if idOf(t, a) == idOf(t, b) {
			t.Fatalf("another org was answered this org's call %s", a)
		}
		if spy.dialled != 2 {
			t.Fatalf("the carrier was dialled %d times, want 2", spy.dialled)
		}
	})
}

func TestACallIsListedByItsClientRefInsideItsOrg(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, iss, _, _ := tenants(t)
		mine, theirs := person(t, iss, home), person(t, iss, victim)

		code, made := do(t, app, http.MethodPost, "/v1/tel/calls", mine, "", callBody(home, `,"clientRef":"op-7"`))
		if code != http.StatusCreated || !strings.Contains(made, `"clientRef":"op-7"`) {
			t.Fatalf("place = %d %s, want 201 carrying clientRef", code, made)
		}
		do(t, app, http.MethodPost, "/v1/tel/calls", theirs, "", callBody(victim, `,"clientRef":"op-7"`))
		do(t, app, http.MethodPost, "/v1/tel/calls", mine, "", callBody(home, `,"clientRef":"op-8"`))

		_, found := do(t, app, http.MethodGet, "/v1/tel/calls?clientRef=op-7", mine, "", "")
		if got := ids(t, found); len(got) != 1 || got[0] != idOf(t, made) {
			t.Fatalf("?clientRef=op-7 listed %v, want only %s", got, idOf(t, made))
		}
		if _, none := do(t, app, http.MethodGet, "/v1/tel/calls?clientRef=never-made", mine, "", ""); len(ids(t, none)) != 0 {
			t.Fatalf("a reference nobody used listed %s", none)
		}
		if _, all := do(t, app, http.MethodGet, "/v1/tel/calls", mine, "", ""); len(ids(t, all)) != 3 {
			t.Fatalf("the unfiltered list = %s, want the seeded call and the two made", all)
		}
	})
}

func TestAClientRefIsBounded(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, iss, s, _ := tenants(t)
		spy := s.State.carrier.(*carrierSpy)
		tok := person(t, iss, home)

		long := strings.Repeat("x", 129)
		for name, extra := range map[string]string{
			"long ref": `,"clientRef":"` + long + `"`,
			"control":  `,"clientRef":"a\u0000b"`,
		} {
			if code, body := do(t, app, http.MethodPost, "/v1/tel/calls", tok, "", callBody(home, extra)); code != http.StatusBadRequest {
				t.Errorf("%s: %d %s, want 400", name, code, body)
			}
		}
		if code, body := doKeyed(t, app, http.MethodPost, "/v1/tel/calls", tok, long, callBody(home, "")); code != http.StatusBadRequest {
			t.Errorf("a 129-character key: %d %s, want 400", code, body)
		}
		if code, body := do(t, app, http.MethodGet, "/v1/tel/calls?clientRef="+long, tok, "", ""); code != http.StatusBadRequest {
			t.Errorf("a 129-character reference to list by: %d %s, want 400", code, body)
		}
		if spy.dialled != 0 {
			t.Fatalf("a refused request dialled %d times", spy.dialled)
		}
	})
}

func TestAMessageUnderOneKeyIsSentOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, iss, s, _ := tenants(t)
		spy := s.State.carrier.(*carrierSpy)
		tok := person(t, iss, home)
		msg := `{"from":"` + e164(home) + `","to":"+15559999999","text":"your survey is booked","clientRef":"sms-1"}`

		c1, b1 := doKeyed(t, app, http.MethodPost, "/v1/tel/messages", tok, "k-1", msg)
		c2, b2 := doKeyed(t, app, http.MethodPost, "/v1/tel/messages", tok, "k-1", msg)
		if c1 != http.StatusCreated || c2 != http.StatusCreated || idOf(t, b1) != idOf(t, b2) {
			t.Fatalf("first %d %s, repeat %d %s, want the same message twice", c1, b1, c2, b2)
		}
		if spy.bought != 1 {
			t.Fatalf("the carrier sent %d messages, want 1", spy.bought)
		}
		other := strings.Replace(msg, "booked", "cancelled", 1)
		if code, body := doKeyed(t, app, http.MethodPost, "/v1/tel/messages", tok, "k-1", other); code != http.StatusConflict {
			t.Fatalf("same key, another message = %d %s, want 409", code, body)
		}
		_, found := do(t, app, http.MethodGet, "/v1/tel/messages?clientRef=sms-1", tok, "", "")
		if got := ids(t, found); len(got) != 1 || got[0] != idOf(t, b1) {
			t.Fatalf("?clientRef=sms-1 listed %v, want only %s", got, idOf(t, b1))
		}
		_, theirs := do(t, app, http.MethodGet, "/v1/tel/messages?clientRef=sms-1", person(t, iss, victim), "", "")
		if len(ids(t, theirs)) != 0 {
			t.Fatalf("another org found this org's message by reference: %s", theirs)
		}
	})
}

// A file from before callers could name their records gains the column in place,
// keeps its rows, and lists them (they have no reference).
func TestAnOlderStoreGainsTheReferenceColumn(t *testing.T) {
	t.Setenv(locus.Env, "") // built by hand, so on SQLite: hanzo-sql has no such file
	dir := t.TempDir()
	s, err := openStore(dir, testMaster)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{
		`DROP INDEX tel_calls_ref`, `ALTER TABLE tel_calls DROP COLUMN client_ref`,
		`DROP INDEX tel_messages_ref`, `ALTER TABLE tel_messages DROP COLUMN client_ref`,
		`INSERT INTO tel_calls (org, id, from_no, to_no, status, started) VALUES ('acme', 'c_old', '+14155550123', '+14155550100', 'completed', 1)`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		s, err = openStore(dir, testMaster)
		if err != nil {
			t.Fatalf("open %d: %v", pass, err)
		}
		if got, err := s.Calls(ctx, "acme", ""); err != nil || len(got) != 1 || got[0].ID != "c_old" || got[0].ClientRef != "" {
			t.Fatalf("pass %d: the older call: %+v, %v", pass, got, err)
		}
		if err := s.PutCall(ctx, Call{Org: "acme", ID: "c_new", From: "+14155550123", To: "+14155550100", ClientRef: "r"}); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		if got, err := s.Calls(ctx, "acme", "r"); err != nil || len(got) != 1 || got[0].ID != "c_new" {
			t.Fatalf("pass %d: by reference: %+v, %v", pass, got, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
