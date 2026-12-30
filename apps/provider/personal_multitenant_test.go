package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

func cfReqAs(t *testing.T, app *zip.App, method, path, org, user string, admin bool, body any) httpResult {
	t.Helper()
	var rqBody []byte
	if body != nil {
		rqBody, _ = json.Marshal(body)
	}
	rq := httptest.NewRequest(method, path, bytes.NewReader(rqBody))
	if body != nil {
		rq.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		rq.Header.Set("X-Org-Id", org)
		if user != "" {
			rq.Header.Set("X-User-Id", user)
		}
		if admin {
			rq.Header.Set("X-User-IsOrgAdmin", "true")
		}
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	return httpResult{Code: resp.StatusCode, Location: resp.Header.Get("Location"), Body: buf.Bytes()}
}

func TestPersonalMultiUserConnectionsIsolateSecretsAndMultiplex(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		srv := tokenEndpoint(t)
		t.Setenv("DEMO_ID", "id")
		t.Setenv("DEMO_SECRET", "sec")
		sp := refreshing(srv, false)
		sp.perTarget = true
		var connectCalls sync.Mutex
		expandN := 0
		sp.expand = func(_ context.Context, _ OAuthConfig, _ string, _ identity) ([]socialGrant, error) {
			connectCalls.Lock()
			expandN++
			n := expandN
			connectCalls.Unlock()
			if n == 1 {
				// First member (antje): personal grant + shared company page using antje's token
				return []socialGrant{
					{ExternalID: "mem-antje", AccountLabel: "Antje Worring", Kind: "personal", Token: "tok-antje", Refresh: "refresh-1", ExpiresAt: time.Now().Add(time.Hour).Unix()},
					{ExternalID: "org-hanzo", AccountLabel: "Hanzo AI", Kind: "page", Token: "tok-antje-org", ExpiresAt: 0},
				}, nil
			}
			// Second member (zach): personal grant + shared company page using zach's token
			return []socialGrant{
				{ExternalID: "mem-zach", AccountLabel: "Zach Kelling", Kind: "personal", Token: "tok-zach", Refresh: "ref-zach", ExpiresAt: time.Now().Add(time.Hour).Unix()},
				{ExternalID: "org-hanzo", AccountLabel: "Hanzo AI", Kind: "page", Token: "tok-zach-org", ExpiresAt: 0},
			}, nil
		}
		demoProv := oauthProvider(sp)
		demoProv.AdminOnly = true
		registry["demo"] = demoProv
		t.Cleanup(func() { delete(registry, "demo") })
		app := newApp(t, newKMS(t))

		// 1. Non-admin member cannot connect shared org-wide connector without personal:true.
		if r := cfReqAs(t, app, http.MethodPost, "/v1/provider/demo/connect", "hanzo", "u-antje", false, map[string]any{}); r.Code != http.StatusForbidden {
			t.Fatalf("non-admin org connect = %d %s, want 403", r.Code, r.Body)
		}

		// 2. Non-admin member CAN connect their OWN personal account (`personal: true`).
		rAntje := cfReqAs(t, app, http.MethodPost, "/v1/provider/demo/connect", "hanzo", "u-antje", false, map[string]any{"personal": true})
		if rAntje.Code != http.StatusOK {
			t.Fatalf("antje personal connect = %d %s", rAntje.Code, rAntje.Body)
		}
		qAntje := mustQuery(t, authorizeURLOf(t, rAntje.Body))
		cbAntje := req(t, app, http.MethodGet, "/v1/provider/demo/callback?code=c1&state="+url.QueryEscape(qAntje.Get("state")), "", nil)
		if cbAntje.Code != http.StatusFound || !strings.Contains(cbAntje.Location, "connected=demo") {
			t.Fatalf("antje callback = %d loc=%q", cbAntje.Code, cbAntje.Location)
		}

		// Second member in the SAME org connects THEIR personal account (`personal: true`).
		rZach := cfReqAs(t, app, http.MethodPost, "/v1/provider/demo/connect", "hanzo", "u-zach", false, map[string]any{"personal": true})
		if rZach.Code != http.StatusOK {
			t.Fatalf("zach personal connect = %d %s", rZach.Code, rZach.Body)
		}
		qZach := mustQuery(t, authorizeURLOf(t, rZach.Body))
		cbZach := req(t, app, http.MethodGet, "/v1/provider/demo/callback?code=c2&state="+url.QueryEscape(qZach.Get("state")), "", nil)
		if cbZach.Code != http.StatusFound || !strings.Contains(cbZach.Location, "connected=demo") {
			t.Fatalf("zach callback = %d loc=%q", cbZach.Code, cbZach.Location)
		}

		// 3. Secrets are isolated in per-user KMS namespaces (/orgs/hanzo/users/{user}/connectors/demo/{label}).
		antjePath, err := userPath("hanzo", "u-antje", "demo", "mem-antje")
		if err != nil {
			t.Fatal(err)
		}
		zachPath, err := userPath("hanzo", "u-zach", "demo", "mem-zach")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := kmsGet(mounted, antjePath, accessSecret); err != nil || string(got) != "tok-antje" {
			t.Fatalf("antje kms secret = %q %v", got, err)
		}
		if got, err := kmsGet(mounted, zachPath, accessSecret); err != nil || string(got) != "tok-zach" {
			t.Fatalf("zach kms secret = %q %v", got, err)
		}

		// 4. Provider view isolates personal accounts per caller.
		vAntje := cfReqAs(t, app, http.MethodGet, "/v1/provider/demo", "hanzo", "u-antje", false, nil)
		var cardAntje providerView
		_ = json.Unmarshal(vAntje.Body, &cardAntje)
		if len(cardAntje.Accounts) != 2 {
			t.Fatalf("antje accounts = %+v", cardAntje.Accounts)
		}
		for _, a := range cardAntje.Accounts {
			if a.ExternalID == "mem-zach" || !a.Personal {
				t.Fatalf("antje saw wrong account in card: %+v", a)
			}
		}

		vZach := cfReqAs(t, app, http.MethodGet, "/v1/provider/demo", "hanzo", "u-zach", false, nil)
		var cardZach providerView
		_ = json.Unmarshal(vZach.Body, &cardZach)
		for _, a := range cardZach.Accounts {
			if a.ExternalID == "mem-antje" || !a.Personal {
				t.Fatalf("zach saw antje's personal account in card: %+v", a)
			}
		}

		// 5. Token multiplexing & cross-user isolation via ForCaller (same pattern as /v1/mcp).
		antjeCtx := cloud.ForCaller(context.Background(), "hanzo", "u-antje")
		zachCtx := cloud.ForCaller(context.Background(), "hanzo", "u-zach")
		if tok, err := tokenForTarget(mounted, antjeCtx, "hanzo", "demo", "mem-antje", accessSecret); err != nil || string(tok) != "tok-antje" {
			t.Fatalf("antje token = %q %v", tok, err)
		}
		if tok, err := tokenForTarget(mounted, antjeCtx, "hanzo", "demo", "org-hanzo", accessSecret); err != nil || string(tok) != "tok-antje-org" {
			t.Fatalf("antje shared page token = %q %v", tok, err)
		}
		if tok, err := tokenForTarget(mounted, zachCtx, "hanzo", "demo", "org-hanzo", accessSecret); err != nil || string(tok) != "tok-zach-org" {
			t.Fatalf("zach shared page token = %q %v", tok, err)
		}
		if _, err := tokenForTarget(mounted, antjeCtx, "hanzo", "demo", "mem-zach", accessSecret); err == nil {
			t.Fatal("antje accessed zach's personal token; must fail closed")
		}
		if _, err := tokenForTarget(mounted, cloud.For(context.Background(), "hanzo"), "hanzo", "demo", "mem-antje", accessSecret); err == nil {
			t.Fatal("userless org call accessed antje's personal token; must fail closed")
		}

		// 6. Per-user refresh updates only the owner's row and KMS subpath.
		for _, c := range Connections("hanzo", "demo") {
			if c.User == "u-antje" && c.ExternalID == "mem-antje" {
				c.ExpiresAt = time.Now().Add(5 * time.Second).Unix()
				if err := mounted.State.store.Upsert(context.Background(), c); err != nil {
					t.Fatal(err)
				}
			}
		}
		// tokenEndpoint rotates "refresh-1" to a fresh "access-N" token; verify it no longer equals "tok-antje".
		if tok, err := tokenForTarget(mounted, antjeCtx, "hanzo", "demo", "mem-antje", accessSecret); err != nil || !strings.HasPrefix(string(tok), "access-") {
			t.Fatalf("antje refreshed token = %q %v", tok, err)
		}
		if tok, err := tokenForTarget(mounted, zachCtx, "hanzo", "demo", "mem-zach", accessSecret); err != nil || string(tok) != "tok-zach" {
			t.Fatalf("zach token unexpectedly mutated on antje refresh: %q %v", tok, err)
		}

		// 7. Personal disconnect deletes ONLY the caller's personal secrets & rows.
		if r := cfReqAs(t, app, http.MethodPost, "/v1/provider/demo/disconnect", "hanzo", "u-zach", false, nil); r.Code != http.StatusForbidden {
			t.Fatalf("non-admin non-personal disconnect = %d %s, want 403", r.Code, r.Body)
		}
		if r := cfReqAs(t, app, http.MethodPost, "/v1/provider/demo/disconnect", "hanzo", "u-antje", false, map[string]any{"personal": true}); r.Code != http.StatusOK {
			t.Fatalf("antje personal disconnect = %d %s", r.Code, r.Body)
		}
		if _, err := kmsGet(mounted, antjePath, accessSecret); err == nil {
			t.Fatal("antje's personal secret survived personal disconnect")
		}
		if tok, err := tokenForTarget(mounted, zachCtx, "hanzo", "demo", "mem-zach", accessSecret); err != nil || string(tok) != "tok-zach" {
			t.Fatalf("zach's personal token damaged by antje's disconnect: %q %v", tok, err)
		}
	})
}

func TestSocialPostMultiplexesPersonalTokensAcrossUsersViaMCPContext(t *testing.T) {
	var mu sync.Mutex
	var usedAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/li/v2/userinfo":
			mu.Lock()
			usedAuth = append(usedAuth, r.Header.Get("Authorization"))
			mu.Unlock()
			if r.Header.Get("Authorization") == "Bearer tok-antje-li" {
				_, _ = w.Write([]byte(`{"sub":"antje-1"}`))
				return
			}
			_, _ = w.Write([]byte(`{"sub":"zach-2"}`))
		case "/li/v2/ugcPosts":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			usedAuth = append(usedAuth, r.Header.Get("Authorization")+":"+string(body))
			mu.Unlock()
			w.Header().Set("X-Restli-Id", "urn:li:share:99")
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	ol := linkedinAPI
	linkedinAPI = srv.URL + "/li"
	t.Cleanup(func() { linkedinAPI = ol })

	newApp(t, newKMS(t))
	antje := Connection{Org: "hanzo", User: "u-antje", Provider: "linkedin", Label: "antje-1", ExternalID: "antje-1", AccountLabel: "Antje Worring"}
	zach := Connection{Org: "hanzo", User: "u-zach", Provider: "linkedin", Label: "zach-2", ExternalID: "zach-2", AccountLabel: "Zach Kelling"}
	for _, item := range []struct {
		c   Connection
		tok string
	}{
		{antje, "tok-antje-li"},
		{zach, "tok-zach-li"},
	} {
		p, err := connCustodyPath(registry["linkedin"], item.c)
		if err != nil {
			t.Fatal(err)
		}
		if err := kmsPut(mounted, p, accessSecret, []byte(item.tok)); err != nil {
			t.Fatal(err)
		}
		if err := mounted.State.store.Upsert(context.Background(), item.c); err != nil {
			t.Fatal(err)
		}
	}

	// Each user posts with empty Account; pickConnFor multiplexes cleanly to their own personal token.
	out1, err := planePost(cloud.ForCaller(context.Background(), "hanzo", "u-antje"), &client.SocialPostIn{To: "linkedin", Text: "Hey from Antje"})
	if err != nil || out1.Error != "" || out1.URL == "" {
		t.Fatalf("antje post = %+v %v", out1, err)
	}
	out2, err := planePost(cloud.ForCaller(context.Background(), "hanzo", "u-zach"), &client.SocialPostIn{To: "linkedin", Text: "Hey from Zach"})
	if err != nil || out2.Error != "" || out2.URL == "" {
		t.Fatalf("zach post = %+v %v", out2, err)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(usedAuth, "\n")
	if !strings.Contains(joined, "Bearer tok-antje-li") || !strings.Contains(joined, "urn:li:person:antje-1") {
		t.Fatalf("antje post did not use antje personal token: %s", joined)
	}
	if !strings.Contains(joined, "Bearer tok-zach-li") || !strings.Contains(joined, "urn:li:person:zach-2") {
		t.Fatalf("zach post did not use zach personal token: %s", joined)
	}
}
