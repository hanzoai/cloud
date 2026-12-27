package network

// The wire, through the REAL router. Before the typed migration this package had
// no route-level test at all — only the pure helpers below it — so nothing here
// measured the two things a caller actually depends on: the org gate, and the
// honest-empty degradation a console load relies on.
//
// It drives shareRoutes(), which is exactly what Mount calls, so a route or a
// middleware added there is exercised here rather than in a reconstruction of it.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// compose installs what a host installs. A subsystem never installs cloud.Bridge
// (routes says why): the program's composer owns it — serve.go in production — so
// a test app owes the same install, else every org-scoped op answers 403 for a
// reason no composed program has.
func shareCompose(app *zip.App) { app.Use(cloud.Bridge()) }

// mountShare builds the share surface over an in-memory controller.
func mountShare(t *testing.T, cl controller) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	shareCompose(app)
	s := &cloud.Service[shareState]{Base: cloud.NewBase(cloud.Deps{}, "share"), State: shareState{cl: cl}}
	shareRoutes(app, s)
	return app
}

// call drives one request. org == "" means no validated principal at all —
// principal.Org needs X-User-Id, which the gateway mints ONLY from a verified
// credential.
func shareCall(t *testing.T, app *zip.App, method, path, org string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u-"+org)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// TestSharesAnswerAtBothPathForms — the collection is declared at /v1/share, with
// no trailing slash, and fiber's non-strict routing means /v1/share/ still reaches
// it. Both forms must answer identically: the document now names ONE path, and a
// client that had been calling the other must not break.
func TestSharesAnswerAtBothPathForms(t *testing.T) {
	app := mountShare(t, &fakeController{configuredV: true, tokenV: "tok"})
	for _, p := range []string{"/v1/network/share", "/v1/network/share/"} {
		code, body := shareCall(t, app, http.MethodGet, p, "acme")
		if code != http.StatusOK {
			t.Fatalf("GET %s want 200, got %d (%s)", p, code, body)
		}
	}
}

// TestReadsFailClosedWithoutAValidatedPrincipal — a caller with no verified
// credential reads nothing and provisions nothing.
func TestShareReadsFailClosedWithoutAValidatedPrincipal(t *testing.T) {
	app := mountShare(t, &fakeController{configuredV: true, tokenV: "tok"})
	if code, _ := shareCall(t, app, http.MethodGet, "/v1/network/share", ""); code != http.StatusUnauthorized {
		t.Errorf("unauth GET /v1/share want 401, got %d", code)
	}
	if code, _ := shareCall(t, app, http.MethodPost, "/v1/network/share/enable", ""); code != http.StatusUnauthorized {
		t.Errorf("unauth POST /v1/share/enable want 401, got %d", code)
	}
}

// TestUnconfiguredDeployment — the list degrades to an honest EMPTY list at 200 so
// the console never error-toasts on load, while the write fails closed at 503. The
// asymmetry is the contract: a read that cannot answer says "none", a write that
// cannot act says so.
func TestShareUnconfiguredDeployment(t *testing.T) {
	app := mountShare(t, &fakeController{configuredV: false})

	code, body := shareCall(t, app, http.MethodGet, "/v1/network/share", "acme")
	if code != http.StatusOK {
		t.Fatalf("unconfigured GET want 200, got %d (%s)", code, body)
	}
	if got := string(body); got != `{"shares":[]}` {
		t.Errorf("unconfigured GET body = %s, want {\"shares\":[]} — an empty LIST, never null", got)
	}

	if code, _ := shareCall(t, app, http.MethodPost, "/v1/network/share/enable", "acme"); code != http.StatusServiceUnavailable {
		t.Errorf("unconfigured POST /v1/share/enable want 503, got %d", code)
	}
}

// TestListDegradesWhenNotProvisioned — an org that has never enabled a share has no
// account, and that is an empty list rather than an error.
func TestShareListDegradesWhenNotProvisioned(t *testing.T) {
	app := mountShare(t, &fakeController{configuredV: true, tokenErr: errors.New("no account")})
	code, body := shareCall(t, app, http.MethodGet, "/v1/network/share", "acme")
	if code != http.StatusOK || string(body) != `{"shares":[]}` {
		t.Fatalf("unprovisioned GET = %d %s, want 200 {\"shares\":[]}", code, body)
	}
}

// TestEnableShape — the credential answer the `hanzo share` CLI parses.
func TestShareEnableShape(t *testing.T) {
	t.Setenv("SHARE_URL_TEMPLATE", "https://share-{token}.hanzo.app")
	app := mountShare(t, &fakeController{configuredV: true, tokenV: "acct-tok"})
	code, body := shareCall(t, app, http.MethodPost, "/v1/network/share/enable", "acme")
	if code != http.StatusOK {
		t.Fatalf("enable want 200, got %d (%s)", code, body)
	}
	var got enableResp
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("shape: %v (%s)", err, body)
	}
	if got.AccountToken != "acct-tok" {
		t.Errorf("accountToken = %q, want the controller's", got.AccountToken)
	}
	if got.URLTemplate != "https://share-{token}.hanzo.app" {
		t.Errorf("urlTemplate = %q", got.URLTemplate)
	}
}

// TestListProjectsEveryEnvironmentsShares — the list flattens across environments,
// which is what makes it the org's shares rather than one machine's.
func TestShareListProjectsEveryEnvironmentsShares(t *testing.T) {
	t.Setenv("SHARE_URL_TEMPLATE", "https://share-{token}.hanzo.app")
	// overviewResp's rows are anonymous structs, so build the value the only way a
	// caller ever does: from the controller's own JSON.
	var ov overviewResp
	if err := json.Unmarshal([]byte(`{"environments":[
	  {"shares":[{"token":"aaa","backendMode":"proxy","backendProxyEndpoint":"http://localhost:3000","createdAt":7}]},
	  {"shares":[{"token":"bbb"}]}]}`), &ov); err != nil {
		t.Fatalf("overview fixture: %v", err)
	}
	app := mountShare(t, &fakeController{configuredV: true, tokenV: "tok", overviewV: ov})
	code, body := shareCall(t, app, http.MethodGet, "/v1/network/share", "acme")
	if code != http.StatusOK {
		t.Fatalf("list want 200, got %d (%s)", code, body)
	}
	var got sharesOut
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("shape: %v (%s)", err, body)
	}
	if len(got.Shares) != 2 {
		t.Fatalf("want 2 shares across 2 environments, got %d (%s)", len(got.Shares), body)
	}
	if got.Shares[0].Token != "aaa" || got.Shares[0].URL != "https://share-aaa.hanzo.app" {
		t.Errorf("share[0] = %+v", got.Shares[0])
	}
	if got.Shares[0].Backend != "http://localhost:3000" || got.Shares[0].CreatedAt != 7 {
		t.Errorf("share[0] backend/createdAt = %+v", got.Shares[0])
	}
}
