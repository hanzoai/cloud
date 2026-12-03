package billing

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hanzoai/cloud/client"
)

// Raising, issuing, collecting and voiding an invoice are the merchant's acts, and
// the merchant is the org's admin. A member is refused before commerce is asked.
// In the shared signup org every member is a stranger to the next, and collect
// spends the credits and prepaid balance of whichever customer the invoice names —
// so a member who could raise one naming a neighbour could spend the neighbour's
// wallet.
//
// Each row is a pair: the admin must get past the check, or the member's refusal
// would pass against an op that refuses everyone.
func TestOnlyAnOrgAdminActsOnInvoices(t *testing.T) {
	app := mountApp(t)
	for _, addr := range []string{
		"POST /v1/billing/invoices",
		"POST /v1/billing/invoices/{id}/issue",
		"POST /v1/billing/invoices/{id}/collect",
		"POST /v1/billing/invoices/{id}/void",
	} {
		method, path := split(addr)
		member := drive(t, app, method, path, map[string]string{"Authorization": "Bearer sk-test"})
		if !strings.Contains(member, "Only an admin of acme can act on its invoices. Ask an admin to do it.") {
			t.Errorf("%s as a member answered %q — a member must not act on invoices", addr, clip(member))
		}
		admin := drive(t, app, method, path, map[string]string{
			"Authorization":     "Bearer sk-test",
			"X-User-IsOrgAdmin": "true",
		})
		if strings.Contains(admin, "Only an admin of") {
			t.Errorf("%s as the org admin answered %q — the check refuses everyone", addr, clip(admin))
		}
	}
}

func TestInvoiceIdempotencyAndClientRefCrossPlane(t *testing.T) {
	s := standIn(t)
	app := mountApp(t)

	adminHeaders := func(extra map[string]string) map[string]string {
		h := map[string]string{
			"X-User-Id":         "alice",
			"X-Org-Id":          "acme",
			"X-User-Owner":      "acme",
			"X-User-IsOrgAdmin": "true",
		}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}

	// 1. Standard Idempotency-Key header + clientRef cross the plane to commerce.
	code, body := act(t, app, http.MethodPost, "/v1/billing/invoices",
		`{"userId":"cust-1","customerEmail":"a@example.invalid","currency":"eur","clientRef":"op-7","lines":[{"description":"Survey","amount":4500}]}`,
		adminHeaders(map[string]string{"Idempotency-Key": "idem-std-1"}))
	if code != http.StatusCreated {
		t.Fatalf("raise with Idempotency-Key: status %d body %s", code, body)
	}
	s.mu.Lock()
	raises := s.seen[client.BillingInvoiceRaise]
	s.mu.Unlock()
	if len(raises) != 1 {
		t.Fatalf("expected 1 raise on plane, got %d", len(raises))
	}
	gotRaise := raises[0].(client.RaiseIn)
	if gotRaise.IdempotencyKey != "idem-std-1" || gotRaise.ClientRef != "op-7" {
		t.Fatalf("plane RaiseIn lost key or clientRef: %+v", gotRaise)
	}

	// 2. X-Idempotency-Key header is also honoured.
	code, body = act(t, app, http.MethodPost, "/v1/billing/invoices",
		`{"userId":"cust-1","currency":"eur","clientRef":"op-8","lines":[{"description":"Survey","amount":4500}]}`,
		adminHeaders(map[string]string{"X-Idempotency-Key": "idem-x-2"}))
	if code != http.StatusCreated {
		t.Fatalf("raise with X-Idempotency-Key: status %d body %s", code, body)
	}
	s.mu.Lock()
	gotRaiseX := s.seen[client.BillingInvoiceRaise][1].(client.RaiseIn)
	s.mu.Unlock()
	if gotRaiseX.IdempotencyKey != "idem-x-2" || gotRaiseX.ClientRef != "op-8" {
		t.Fatalf("plane RaiseIn lost X-Idempotency-Key or clientRef: %+v", gotRaiseX)
	}

	// 3. Disagreeing Idempotency-Key and X-Idempotency-Key headers, or header vs body key, fail closed (400).
	code, _ = act(t, app, http.MethodPost, "/v1/billing/invoices",
		`{"userId":"cust-1","lines":[{"description":"Survey","amount":4500}]}`,
		adminHeaders(map[string]string{"Idempotency-Key": "k-a", "X-Idempotency-Key": "k-b"}))
	if code != http.StatusBadRequest {
		t.Fatalf("conflicting idempotency headers answered %d, want 400", code)
	}
	code, _ = act(t, app, http.MethodPost, "/v1/billing/invoices",
		`{"userId":"cust-1","idempotencyKey":"k-body","lines":[{"description":"Survey","amount":4500}]}`,
		adminHeaders(map[string]string{"Idempotency-Key": "k-hdr"}))
	if code != http.StatusBadRequest {
		t.Fatalf("conflicting header and body idempotency keys answered %d, want 400", code)
	}

	// 4. Org admin listing by ?clientRef=op-7 searches the org without pinning Subject to the admin's own wallet,
	// whereas a non-admin member (and any caller in the shared signup org) stays pinned to their own billing Subject.
	code, body = act(t, app, http.MethodGet, "/v1/billing/invoices?clientRef=op-7", "", adminHeaders(nil))
	if code != http.StatusOK {
		t.Fatalf("admin list by clientRef: status %d body %s", code, body)
	}
	memberHeaders := map[string]string{
		"X-User-Id":    "bob",
		"X-Org-Id":     "acme",
		"X-User-Owner": "acme",
	}
	code, body = act(t, app, http.MethodGet, "/v1/billing/invoices?clientRef=op-7", "", memberHeaders)
	if code != http.StatusOK {
		t.Fatalf("member list by clientRef: status %d body %s", code, body)
	}
	signupHeaders := map[string]string{
		"X-User-Id":         "carol",
		"X-Org-Id":          "hanzo",
		"X-User-Owner":      "hanzo",
		"X-User-IsOrgAdmin": "true",
	}
	code, body = act(t, app, http.MethodGet, "/v1/billing/invoices?clientRef=op-7", "", signupHeaders)
	if code != http.StatusOK {
		t.Fatalf("signup-org list by clientRef: status %d body %s", code, body)
	}
	s.mu.Lock()
	lists := s.seen[client.BillingInvoices]
	s.mu.Unlock()
	if len(lists) != 3 {
		t.Fatalf("expected 3 list calls on plane, got %d", len(lists))
	}
	adminList := lists[0].(client.InvoicesIn)
	memberList := lists[1].(client.InvoicesIn)
	signupList := lists[2].(client.InvoicesIn)
	if adminList.ClientRef != "op-7" || adminList.Subject != "" {
		t.Fatalf("admin clientRef lookup must clear wallet Subject so customer invoices are found, got %+v", adminList)
	}
	if memberList.ClientRef != "op-7" || memberList.Subject == "" {
		t.Fatalf("non-admin member must stay pinned to their own wallet Subject, got %+v", memberList)
	}
	if signupList.ClientRef != "op-7" || signupList.Subject == "" {
		t.Fatalf("shared signup-org caller must stay pinned to their own wallet Subject, got %+v", signupList)
	}
}
