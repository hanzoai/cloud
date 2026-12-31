package dns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	testCFZoneID   = "023e105f4ecef8ad9ca31a8372d0c353"
	testCFZoneID2  = "123e105f4ecef8ad9ca31a8372d0c354"
	testCFRecID1   = "372e67954025e0ba6aaa6d586b9e0b59"
	testCFRecID2   = "472e67954025e0ba6aaa6d586b9e0b60"
	testCFRecID3   = "572e67954025e0ba6aaa6d586b9e0b61"
	testCFAcctID   = "01a7362d577a6c3019a474fd6f485823"
)

func asAdmin(req *http.Request, org, user string) *http.Request {
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-Org-Id", org)
	req.Header.Set("X-User-IsOrgAdmin", "true")
	return req
}

func asMember(req *http.Request, org, user string) *http.Request {
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-Org-Id", org)
	return req
}

func withCFTokenFor(t *testing.T, fn func(ctx context.Context, org, prov, name string) ([]byte, error)) {
	t.Helper()
	prev := cfTokenFor
	cfTokenFor = fn
	t.Cleanup(func() { cfTokenFor = prev })
}

// fakeCFServer simulates Cloudflare API v4 for zones and dns_records, tracking
// every call's method, path, query, Authorization header, and body.
type fakeCFServer struct {
	*httptest.Server
	mu         sync.Mutex
	zones      map[string]map[string]any
	records    map[string]map[string]cfLiveRecord // zoneID -> recID -> record
	nextID     int
	calls      []fakeCFCall
	mutations  int
}

type fakeCFCall struct {
	Method string
	Path   string
	Query  string
	Auth   string
	Body   string
}

func newFakeCFServer() *fakeCFServer {
	f := &fakeCFServer{
		zones:   map[string]map[string]any{},
		records: map[string]map[string]cfLiveRecord{},
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

func (f *fakeCFServer) addZone(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.zones[id] = map[string]any{
		"id":     id,
		"name":   name,
		"status": "active",
	}
	if _, ok := f.records[id]; !ok {
		f.records[id] = map[string]cfLiveRecord{}
	}
}

func (f *fakeCFServer) addRecord(zoneID string, rec cfLiveRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.records[zoneID]; !ok {
		f.records[zoneID] = map[string]cfLiveRecord{}
	}
	f.records[zoneID][rec.ID] = rec
}

func (f *fakeCFServer) nextHexID() string {
	f.nextID++
	return fmt.Sprintf("aa00000000000000000000000000%04x", f.nextID)
}

func (f *fakeCFServer) snapshotRecords(zoneID string) []cfLiveRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]cfLiveRecord, 0, len(f.records[zoneID]))
	for _, r := range f.records[zoneID] {
		out = append(out, r)
	}
	return out
}

func (f *fakeCFServer) serve(w http.ResponseWriter, r *http.Request) {
	rawBody, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, fakeCFCall{
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Auth:   r.Header.Get("Authorization"),
		Body:   string(rawBody),
	})
	if r.Method != http.MethodGet {
		f.mutations++
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	p := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.Split(p, "/")

	switch {
	// /zones
	case len(parts) == 1 && parts[0] == "zones":
		switch r.Method {
		case http.MethodGet:
			nameFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("name")))
			f.mu.Lock()
			var list []map[string]any
			for _, z := range f.zones {
				if nameFilter != "" && strings.ToLower(fmt.Sprint(z["name"])) != nameFilter {
					continue
				}
				list = append(list, z)
			}
			f.mu.Unlock()
			if list == nil {
				list = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  list,
				"result_info": map[string]any{
					"page":        1,
					"per_page":    50,
					"total_pages": 1,
					"total_count": len(list),
				},
			})
			return
		case http.MethodPost:
			var in map[string]any
			_ = json.Unmarshal(rawBody, &in)
			f.mu.Lock()
			id := f.nextHexID()
			z := map[string]any{
				"id":     id,
				"name":   in["name"],
				"status": "pending",
			}
			f.zones[id] = z
			f.records[id] = map[string]cfLiveRecord{}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": z})
			return
		}

	// /zones/:id
	case len(parts) == 2 && parts[0] == "zones":
		zoneID := parts[1]
		f.mu.Lock()
		z, ok := f.zones[zoneID]
		if !ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"errors":  []map[string]any{{"code": 7003, "message": "zone not found"}},
			})
			return
		}
		if r.Method == http.MethodDelete {
			delete(f.zones, zoneID)
			delete(f.records, zoneID)
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": map[string]any{"id": zoneID}})
			return
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": z})
		return

	// /zones/:id/dns_records
	case len(parts) == 3 && parts[0] == "zones" && parts[2] == "dns_records":
		zoneID := parts[1]
		f.mu.Lock()
		if _, ok := f.zones[zoneID]; !ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"errors":  []map[string]any{{"code": 7003, "message": "zone not found"}},
			})
			return
		}
		switch r.Method {
		case http.MethodGet:
			typeFilter := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("type")))
			list := make([]cfLiveRecord, 0, len(f.records[zoneID]))
			for _, rec := range f.records[zoneID] {
				if typeFilter != "" && strings.ToUpper(rec.Type) != typeFilter {
					continue
				}
				list = append(list, rec)
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  list,
				"result_info": map[string]any{
					"page":        1,
					"per_page":    100,
					"total_pages": 1,
					"total_count": len(list),
				},
			})
			return
		case http.MethodPost:
			var rec cfLiveRecord
			_ = json.Unmarshal(rawBody, &rec)
			rec.ID = f.nextHexID()
			if rec.TTL == 0 || rec.Proxied {
				rec.TTL = 1
			}
			f.records[zoneID][rec.ID] = rec
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": rec})
			return
		}
		f.mu.Unlock()

	// /zones/:id/dns_records/:rec
	case len(parts) == 4 && parts[0] == "zones" && parts[2] == "dns_records":
		zoneID, recID := parts[1], parts[3]
		f.mu.Lock()
		recs, zok := f.records[zoneID]
		if !zok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"errors":  []map[string]any{{"code": 7003, "message": "zone not found"}},
			})
			return
		}
		rec, rok := recs[recID]
		if !rok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"errors":  []map[string]any{{"code": 81044, "message": "record does not exist"}},
			})
			return
		}
		switch r.Method {
		case http.MethodGet:
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": rec})
			return
		case http.MethodPut, http.MethodPatch:
			var patch map[string]any
			_ = json.Unmarshal(rawBody, &patch)
			if v, ok := patch["type"].(string); ok && v != "" {
				rec.Type = v
			}
			if v, ok := patch["name"].(string); ok && v != "" {
				rec.Name = v
			}
			if v, ok := patch["content"].(string); ok && v != "" {
				rec.Content = v
			}
			if v, ok := patch["proxied"].(bool); ok {
				rec.Proxied = v
			}
			if v, ok := patch["ttl"].(float64); ok {
				rec.TTL = int(v)
			}
			if rec.Proxied {
				rec.TTL = 1
			}
			if v, ok := patch["priority"].(float64); ok {
				p := int(v)
				rec.Priority = &p
			}
			if v, ok := patch["comment"].(string); ok {
				rec.Comment = v
			}
			recs[recID] = rec
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": rec})
			return
		case http.MethodDelete:
			delete(recs, recID)
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": map[string]any{"id": recID}})
			return
		}
		f.mu.Unlock()
	}

	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"code": 404, "message": "not found"}}})
}

func TestCloudflareFailClosedAuthAndOrgAdmin(t *testing.T) {
	cf := newFakeCFServer()
	defer cf.Close()
	cf.addZone(testCFZoneID, "hanzo.ai")
	cf.addRecord(testCFZoneID, cfLiveRecord{ID: testCFRecID1, Type: "A", Name: "api.hanzo.ai", Content: "203.0.113.1", TTL: 1, Proxied: true})
	t.Setenv("CLOUDFLARE_API_BASE", cf.URL)

	var tokenLookups atomic.Int32
	withCFTokenFor(t, func(_ context.Context, org, prov, name string) ([]byte, error) {
		tokenLookups.Add(1)
		if prov != "cloudflare" || name != "api_token" {
			t.Errorf("unexpected token coordinates: prov=%q name=%q", prov, name)
		}
		if org == "orgA" {
			return []byte("cf-tok-orgA"), nil
		}
		return nil, errors.New("not connected")
	})

	app := dnsApp(t, "http://127.0.0.1:1")

	// 1. Forged X-Org-Id (no X-User-Id), even with forged X-User-IsOrgAdmin -> 401 before KMS.
	forged := httptest.NewRequest(http.MethodPost, "/v1/edge/dns/zones?provider=cloudflare", strings.NewReader(`{"name":"evil.com"}`))
	forged.Header.Set("X-Org-Id", "orgA")
	forged.Header.Set("X-User-IsOrgAdmin", "true")
	res, _ := do(t, app, forged)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged request status = %d, want 401", res.StatusCode)
	}
	if tokenLookups.Load() != 0 || len(cf.calls) != 0 {
		t.Fatalf("forged request reached KMS (%d) or CF (%d)", tokenLookups.Load(), len(cf.calls))
	}

	// 2. Validated user with empty org -> 403 before KMS.
	noOrg := httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones?provider=cloudflare", nil)
	noOrg.Header.Set("X-User-Id", "user-no-org")
	res, _ = do(t, app, noOrg)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("no-org status = %d, want 403", res.StatusCode)
	}
	if tokenLookups.Load() != 0 {
		t.Fatalf("no-org request touched KMS: %d", tokenLookups.Load())
	}

	// 3. Non-admin member is refused 403 on EVERY write verb (including sync dry_run) BEFORE KMS lookup.
	writeCases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/edge/dns/zones?provider=cloudflare", `{"name":"hanzo.ai"}`},
		{http.MethodDelete, "/v1/edge/dns/zones/" + testCFZoneID + "?provider=cloudflare", ""},
		{http.MethodPost, "/v1/edge/dns/zones/" + testCFZoneID + "/records?provider=cloudflare", `{"type":"A","name":"a.hanzo.ai","content":"1.2.3.4"}`},
		{http.MethodPut, "/v1/edge/dns/zones/" + testCFZoneID + "/records/" + testCFRecID1 + "?provider=cloudflare", `{"type":"A","name":"a.hanzo.ai","content":"1.2.3.5"}`},
		{http.MethodPatch, "/v1/edge/dns/zones/" + testCFZoneID + "/records/" + testCFRecID1 + "?provider=cloudflare", `{"content":"1.2.3.6"}`},
		{http.MethodDelete, "/v1/edge/dns/zones/" + testCFZoneID + "/records/" + testCFRecID1 + "?provider=cloudflare", ""},
		{http.MethodPost, "/v1/edge/dns/sync?provider=cloudflare", `{"zone_id":"` + testCFZoneID + `","records":[],"dry_run":true}`},
		{http.MethodPost, "/v1/edge/dns/sync", `{"provider":"cloudflare","zone_id":"` + testCFZoneID + `","records":[],"dry_run":false}`},
	}
	for _, tc := range writeCases {
		req := asMember(httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)), "orgA", "orgA/member")
		res, body := do(t, app, req)
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s as non-admin: status = %d (body=%s), want 403", tc.method, tc.path, res.StatusCode, body)
		}
	}
	if tokenLookups.Load() != 0 || len(cf.calls) != 0 {
		t.Fatalf("non-admin writes touched KMS (%d) or CF (%d)", tokenLookups.Load(), len(cf.calls))
	}

	// 4. Non-admin member CAN read zones and records, and receives X-Hanzo-Org.
	readPaths := []string{
		"/v1/edge/dns/zones?provider=cloudflare",
		"/v1/edge/dns/zones/" + testCFZoneID + "?provider=cloudflare",
		"/v1/edge/dns/zones/" + testCFZoneID + "/records?provider=cloudflare",
		"/v1/edge/dns/zones/" + testCFZoneID + "/records/" + testCFRecID1 + "?provider=cloudflare",
	}
	for _, path := range readPaths {
		res, body := do(t, app, asMember(httptest.NewRequest(http.MethodGet, path, nil), "orgA", "orgA/member"))
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s as member: status = %d (body=%s), want 200", path, res.StatusCode, body)
		}
		if got := res.Header.Get(actingOrgHeader); got != "orgA" {
			t.Fatalf("GET %s %s = %q, want orgA", path, actingOrgHeader, got)
		}
	}
}

func TestCloudflareFailClosedUnconnectedAndKMSDown(t *testing.T) {
	cf := newFakeCFServer()
	defer cf.Close()
	t.Setenv("CLOUDFLARE_API_BASE", cf.URL)

	withCFTokenFor(t, func(_ context.Context, org, _, _ string) ([]byte, error) {
		switch org {
		case "org-kms-down":
			return nil, errors.New("kms: master key missing: secret-internal-detail")
		case "org-empty":
			return []byte("   \n\t "), nil
		default:
			return nil, errors.New("integrations: cloudflare not connected for org")
		}
	})

	app := dnsApp(t, "http://127.0.0.1:1")

	for _, org := range []string{"org-unconnected", "org-kms-down", "org-empty"} {
		res, body := do(t, app, asMember(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones?provider=cloudflare", nil), org, org+"/alice"))
		if res.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("org %s: status = %d (body=%s), want 503", org, res.StatusCode, body)
		}
		if !strings.Contains(body, "cloudflare is not connected for this org") {
			t.Fatalf("org %s: body = %q, want canonical 503 message", org, body)
		}
		if strings.Contains(body, "secret-internal-detail") {
			t.Fatalf("org %s: body leaked internal KMS error: %q", org, body)
		}
		if res.Header.Get(actingOrgHeader) != "" {
			t.Fatalf("org %s: must not stamp %s on 503", org, actingOrgHeader)
		}
	}
	if len(cf.calls) != 0 {
		t.Fatalf("CF received %d calls for unconnected orgs, want 0", len(cf.calls))
	}
}

func TestCloudflareTenantIsolationTokenHygieneAndNoRedirect(t *testing.T) {
	const (
		tokA = "cf-secret-token-AAA-never-leak"
		tokB = "cf-secret-token-BBB-never-leak"
	)

	cf := newFakeCFServer()
	defer cf.Close()
	cf.addZone(testCFZoneID, "hanzo.ai")
	t.Setenv("CLOUDFLARE_API_BASE", cf.URL)

	withCFTokenFor(t, func(_ context.Context, org, prov, name string) ([]byte, error) {
		if prov != "cloudflare" || name != "api_token" {
			return nil, errors.New("bad coordinates")
		}
		switch org {
		case "orgA":
			return []byte(tokA), nil
		case "orgB":
			return []byte(tokB), nil
		default:
			return nil, errors.New("not connected")
		}
	})

	app := dnsApp(t, "http://127.0.0.1:1")

	// Org A gets org A's token and X-Hanzo-Org: orgA.
	resA, bodyA := do(t, app, asMember(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones?provider=cloudflare", nil), "orgA", "orgA/dave"))
	if resA.StatusCode != http.StatusOK || resA.Header.Get(actingOrgHeader) != "orgA" {
		t.Fatalf("orgA status=%d orgHdr=%q body=%s", resA.StatusCode, resA.Header.Get(actingOrgHeader), bodyA)
	}
	if strings.Contains(bodyA, tokA) || strings.Contains(bodyA, tokB) {
		t.Fatalf("response leaked token: %s", bodyA)
	}

	// Org B gets org B's token and X-Hanzo-Org: orgB.
	resB, bodyB := do(t, app, asMember(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones?provider=cloudflare", nil), "orgB", "orgB/eve"))
	if resB.StatusCode != http.StatusOK || resB.Header.Get(actingOrgHeader) != "orgB" {
		t.Fatalf("orgB status=%d orgHdr=%q body=%s", resB.StatusCode, resB.Header.Get(actingOrgHeader), bodyB)
	}
	if strings.Contains(bodyB, tokA) || strings.Contains(bodyB, tokB) {
		t.Fatalf("response leaked token: %s", bodyB)
	}

	if len(cf.calls) != 2 || cf.calls[0].Auth != "Bearer "+tokA || cf.calls[1].Auth != "Bearer "+tokB {
		t.Fatalf("upstream auth headers mismatch: %+v", cf.calls)
	}

	// Redirect from Cloudflare must NEVER be followed (prevents Bearer exfiltration).
	var redirHits atomic.Int32
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirHits.Add(1)
		w.Header().Set("Location", "https://evil.example/steal")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirSrv.Close()
	t.Setenv("CLOUDFLARE_API_BASE", redirSrv.URL)

	resR, bodyR := do(t, app, asMember(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones?provider=cloudflare", nil), "orgA", "orgA/dave"))
	if resR.StatusCode != http.StatusBadGateway {
		t.Fatalf("redirect status = %d (body=%s), want 502", resR.StatusCode, bodyR)
	}
	if redirHits.Load() != 1 {
		t.Fatalf("redirect hits = %d, want 1 (must never follow redirects)", redirHits.Load())
	}
	if strings.Contains(bodyR, tokA) {
		t.Fatalf("error response leaked token: %s", bodyR)
	}
}

func TestCloudflarePathTraversalAndIDValidation(t *testing.T) {
	cf := newFakeCFServer()
	defer cf.Close()
	t.Setenv("CLOUDFLARE_API_BASE", cf.URL)

	withCFTokenFor(t, func(_ context.Context, org, _, _ string) ([]byte, error) {
		return []byte("cf-tok-" + org), nil
	})

	app := dnsApp(t, "http://127.0.0.1:1")

	badPaths := []string{
		"/v1/edge/dns/zones/../../accounts?provider=cloudflare",
		"/v1/edge/dns/zones/..%2f..%2faccounts?provider=cloudflare",
		"/v1/edge/dns/zones/%252e%252e/records?provider=cloudflare",
		"/v1/edge/dns/zones/bad..zone/records?provider=cloudflare",
		"/v1/edge/dns/zones/not_a_valid_zone!/records?provider=cloudflare",
		"/v1/edge/dns/zones/singlelabel/records?provider=cloudflare",
		"/v1/edge/dns/zones/" + testCFZoneID + "/records/not-32-hex?provider=cloudflare",
		"/v1/edge/dns/zones/" + testCFZoneID + "/records/023e105f4ecef8ad9ca31a8372d0c35g?provider=cloudflare",
		"/v1/edge/dns/zones/" + testCFZoneID + "/records/..%2fother?provider=cloudflare",
	}
	for _, p := range badPaths {
		res, _ := do(t, app, asAdmin(httptest.NewRequest(http.MethodGet, p, nil), "orgA", "orgA/admin"))
		if res.StatusCode != http.StatusBadRequest && res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %q status = %d, want 400 or 404", p, res.StatusCode)
		}
	}

	// Traversal / invalid zone in POST /v1/edge/dns/sync body -> 400, 0 CF hits.
	badSyncBodies := []string{
		`{"zone":"../accounts","records":[]}`,
		`{"zone_id":"not-hex-id","records":[]}`,
		`{"zone_id":"` + testCFZoneID + `","zone":"bad..zone","records":[]}`,
		`{"records":[]}`,
	}
	for _, body := range badSyncBodies {
		res, respBody := do(t, app, asAdmin(httptest.NewRequest(http.MethodPost, "/v1/edge/dns/sync?provider=cloudflare", strings.NewReader(body)), "orgA", "orgA/admin"))
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /v1/edge/dns/sync body=%s status=%d (resp=%s), want 400", body, res.StatusCode, respBody)
		}
	}

	if len(cf.calls) != 0 {
		t.Fatalf("CF received %d calls for invalid/traversal inputs, want 0", len(cf.calls))
	}
}

func TestCloudflareFullCRUDZonesAndRecords(t *testing.T) {
	cf := newFakeCFServer()
	defer cf.Close()
	cf.addZone(testCFZoneID, "hanzo.ai")
	cf.addRecord(testCFZoneID, cfLiveRecord{
		ID:      testCFRecID1,
		Type:    "A",
		Name:    "api.hanzo.ai",
		Content: "203.0.113.10",
		Proxied: true,
		TTL:     1,
	})
	t.Setenv("CLOUDFLARE_API_BASE", cf.URL)

	withCFTokenFor(t, func(_ context.Context, org, _, _ string) ([]byte, error) {
		return []byte("cf-tok-" + org), nil
	})
	app := dnsApp(t, "http://127.0.0.1:1")

	// 1. GET /v1/edge/dns/zones?provider=cloudflare&status=active
	res, body := do(t, app, asMember(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones?provider=cloudflare&status=active", nil), "orgA", "orgA/dave"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `"hanzo.ai"`) || res.Header.Get(actingOrgHeader) != "orgA" {
		t.Fatalf("list zones: status=%d hdr=%q body=%s", res.StatusCode, res.Header.Get(actingOrgHeader), body)
	}

	// 2. POST /v1/edge/dns/zones via body `"provider":"cloudflare"` (no query param).
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodPost, "/v1/edge/dns/zones",
		strings.NewReader(`{"provider":"cloudflare","zone":"zoo.ngo","account_id":"`+testCFAcctID+`"}`)), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusCreated || !strings.Contains(body, `"zoo.ngo"`) {
		t.Fatalf("create zone: status=%d body=%s", res.StatusCode, body)
	}
	var createdZone struct {
		Zone struct {
			ID string `json:"id"`
		} `json:"zone"`
	}
	_ = json.Unmarshal([]byte(body), &createdZone)
	if createdZone.Zone.ID == "" {
		t.Fatalf("create zone returned no id: %s", body)
	}

	// 3. GET /v1/edge/dns/zones/hanzo.ai?provider=cloudflare (by domain name!).
	res, body = do(t, app, asMember(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones/hanzo.ai?provider=cloudflare", nil), "orgA", "orgA/dave"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, testCFZoneID) {
		t.Fatalf("get zone by name: status=%d body=%s", res.StatusCode, body)
	}

	// 4. GET /v1/edge/dns/zones/hanzo.ai/records?provider=cloudflare&type=A
	res, body = do(t, app, asMember(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones/hanzo.ai/records?provider=cloudflare&type=A", nil), "orgA", "orgA/dave"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `"api.hanzo.ai"`) {
		t.Fatalf("list records by zone name: status=%d body=%s", res.StatusCode, body)
	}

	// 5. POST /v1/edge/dns/zones/:zone/records (via body provider:"cloudflare"; strips "provider" before CF).
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodPost, "/v1/edge/dns/zones/"+testCFZoneID+"/records",
		strings.NewReader(`{"provider":"cloudflare","type":"cname","name":"www.hanzo.ai","content":"hanzo.ai","proxied":true}`)), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusCreated || !strings.Contains(body, `"www.hanzo.ai"`) {
		t.Fatalf("create record: status=%d body=%s", res.StatusCode, body)
	}
	var createdRec struct {
		Record struct {
			ID string `json:"id"`
		} `json:"record"`
	}
	_ = json.Unmarshal([]byte(body), &createdRec)
	lastBody := cf.calls[len(cf.calls)-1].Body
	if strings.Contains(lastBody, `"provider"`) {
		t.Fatalf("create record leaked provider field to Cloudflare: %s", lastBody)
	}

	// 6. GET single record.
	res, body = do(t, app, asMember(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones/"+testCFZoneID+"/records/"+createdRec.Record.ID+"?provider=cloudflare", nil), "orgA", "orgA/dave"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, createdRec.Record.ID) {
		t.Fatalf("get record: status=%d body=%s", res.StatusCode, body)
	}

	// 7. PATCH record.
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodPatch, "/v1/edge/dns/zones/"+testCFZoneID+"/records/"+createdRec.Record.ID+"?provider=cloudflare",
		strings.NewReader(`{"content":"edge.hanzo.ai"}`)), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `"edge.hanzo.ai"`) {
		t.Fatalf("patch record: status=%d body=%s", res.StatusCode, body)
	}
	if cf.calls[len(cf.calls)-1].Method != http.MethodPatch {
		t.Fatalf("patch method = %s, want PATCH", cf.calls[len(cf.calls)-1].Method)
	}

	// 8. PUT record (via body provider:"cloudflare").
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodPut, "/v1/edge/dns/zones/"+testCFZoneID+"/records/"+createdRec.Record.ID,
		strings.NewReader(`{"provider":"cloudflare","type":"CNAME","name":"www.hanzo.ai","content":"cdn.hanzo.ai","proxied":false,"ttl":300}`)), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `"cdn.hanzo.ai"`) {
		t.Fatalf("put record: status=%d body=%s", res.StatusCode, body)
	}
	if cf.calls[len(cf.calls)-1].Method != http.MethodPut {
		t.Fatalf("put method = %s, want PUT", cf.calls[len(cf.calls)-1].Method)
	}

	// 9. DELETE record.
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodDelete, "/v1/edge/dns/zones/"+testCFZoneID+"/records/"+createdRec.Record.ID+"?provider=cloudflare", nil), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `"deleted":true`) {
		t.Fatalf("delete record: status=%d body=%s", res.StatusCode, body)
	}

	// 10. DELETE zone.
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodDelete, "/v1/edge/dns/zones/"+createdZone.Zone.ID+"?provider=cloudflare", nil), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `"deleted":true`) {
		t.Fatalf("delete zone: status=%d body=%s", res.StatusCode, body)
	}
}

func TestCloudflareSyncDryRunApplyIdempotencyAndPrune(t *testing.T) {
	cf := newFakeCFServer()
	defer cf.Close()
	cf.addZone(testCFZoneID, "hanzo.ai")
	cf.addRecord(testCFZoneID, cfLiveRecord{
		ID:      testCFRecID1,
		Type:    "A",
		Name:    "api.hanzo.ai",
		Content: "203.0.113.1",
		Proxied: true,
		TTL:     1,
	})
	cf.addRecord(testCFZoneID, cfLiveRecord{
		ID:      testCFRecID2,
		Type:    "A",
		Name:    "app.hanzo.ai",
		Content: "203.0.113.2",
		Proxied: false,
		TTL:     300,
	})
	cf.addRecord(testCFZoneID, cfLiveRecord{
		ID:      testCFRecID3,
		Type:    "TXT",
		Name:    "hanzo.ai",
		Content: "google-site-verification=unmanaged-keep",
		Proxied: false,
		TTL:     300,
	})
	t.Setenv("CLOUDFLARE_API_BASE", cf.URL)

	withCFTokenFor(t, func(_ context.Context, org, _, _ string) ([]byte, error) {
		return []byte("cf-tok-" + org), nil
	})
	app := dnsApp(t, "http://127.0.0.1:1")

	syncPayload := `{
		"zone": "hanzo.ai",
		"dry_run": true,
		"records": [
			{"type": "A", "name": "api", "content": "203.0.113.1", "proxied": true, "ttl": 1},
			{"type": "A", "name": "app.hanzo.ai", "content": "203.0.113.99", "proxied": true, "ttl": 1},
			{"type": "CNAME", "name": "www", "content": "hanzo.ai", "proxied": true},
			{"type": "MX", "name": "@", "content": "mail.hanzo.ai", "priority": 10, "ttl": 300}
		]
	}`

	// 1. Dry-run: computes exact diff, performs ZERO mutations.
	res, body := do(t, app, asAdmin(httptest.NewRequest(http.MethodPost, "/v1/edge/dns/sync?provider=cloudflare", strings.NewReader(syncPayload)), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("dry_run sync status=%d body=%s", res.StatusCode, body)
	}
	if res.Header.Get(actingOrgHeader) != "orgA" {
		t.Fatalf("dry_run %s = %q, want orgA", actingOrgHeader, res.Header.Get(actingOrgHeader))
	}
	var dry cfSyncResponse
	if err := json.Unmarshal([]byte(body), &dry); err != nil {
		t.Fatalf("unmarshal dry_run response: %v (body=%s)", err, body)
	}
	if !dry.DryRun || dry.Zone != "hanzo.ai" || dry.ZoneID != testCFZoneID {
		t.Fatalf("unexpected dry_run header: %+v", dry)
	}
	if dry.Created != 2 || dry.Updated != 1 || dry.Unchanged != 1 || dry.Deleted != 0 {
		t.Fatalf("dry_run counts = created:%d updated:%d unchanged:%d deleted:%d, want 2/1/1/0",
			dry.Created, dry.Updated, dry.Unchanged, dry.Deleted)
	}
	for _, a := range dry.Actions {
		if a.Applied {
			t.Fatalf("dry_run action unexpectedly marked applied: %+v", a)
		}
	}
	if cf.mutations != 0 {
		t.Fatalf("dry_run performed %d mutations on Cloudflare, want 0", cf.mutations)
	}

	// 2. Apply (dry_run: false, provider in body): creates 2, updates 1, leaves unmanaged TXT intact!
	applyPayload := strings.Replace(syncPayload, `"dry_run": true,`, `"provider": "cloudflare", "dry_run": false,`, 1)
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodPost, "/v1/edge/dns/sync", strings.NewReader(applyPayload)), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("apply sync status=%d body=%s", res.StatusCode, body)
	}
	var applied cfSyncResponse
	if err := json.Unmarshal([]byte(body), &applied); err != nil {
		t.Fatalf("unmarshal apply response: %v", err)
	}
	if applied.DryRun || applied.Created != 2 || applied.Updated != 1 || applied.Unchanged != 1 || applied.Deleted != 0 {
		t.Fatalf("apply counts = %+v, want dry_run=false 2/1/1/0", applied)
	}
	if cf.mutations != 3 {
		t.Fatalf("apply performed %d mutations, want 3 (2 POST + 1 PUT)", cf.mutations)
	}
	// Verify unmanaged TXT record was NOT deleted.
	recs := cf.snapshotRecords(testCFZoneID)
	foundUnmanaged := false
	for _, r := range recs {
		if r.ID == testCFRecID3 && r.Content == "google-site-verification=unmanaged-keep" {
			foundUnmanaged = true
		}
	}
	if !foundUnmanaged {
		t.Fatalf("unmanaged TXT record was deleted without prune:true! records=%+v", recs)
	}

	// 3. Re-run apply: 100% idempotent — 0 creates, 0 updates, 4 unchanged, 0 new mutations.
	mutBefore := cf.mutations
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodPost, "/v1/edge/dns/sync?provider=cloudflare", strings.NewReader(applyPayload)), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("idempotent sync status=%d body=%s", res.StatusCode, body)
	}
	var idem cfSyncResponse
	_ = json.Unmarshal([]byte(body), &idem)
	if idem.Created != 0 || idem.Updated != 0 || idem.Unchanged != 4 || idem.Deleted != 0 {
		t.Fatalf("idempotent re-run counts = %+v, want 0/0/4/0", idem)
	}
	if cf.mutations != mutBefore {
		t.Fatalf("idempotent re-run sent %d extra mutations, want 0", cf.mutations-mutBefore)
	}

	// 4. Explicit prune: true removes the unmanaged TXT record.
	prunePayload := strings.Replace(applyPayload, `"dry_run": false,`, `"dry_run": false, "prune": true,`, 1)
	res, body = do(t, app, asAdmin(httptest.NewRequest(http.MethodPost, "/v1/edge/dns/sync?provider=cloudflare", strings.NewReader(prunePayload)), "orgA", "orgA/admin"))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("prune sync status=%d body=%s", res.StatusCode, body)
	}
	var pruned cfSyncResponse
	_ = json.Unmarshal([]byte(body), &pruned)
	if pruned.Created != 0 || pruned.Updated != 0 || pruned.Unchanged != 4 || pruned.Deleted != 1 {
		t.Fatalf("prune counts = %+v, want 0/0/4/1", pruned)
	}
	for _, r := range cf.snapshotRecords(testCFZoneID) {
		if r.ID == testCFRecID3 {
			t.Fatalf("unmanaged record %s still exists after prune:true", testCFRecID3)
		}
	}
}

func TestCloudflareDoesNotAffectDefaultHanzoDNS(t *testing.T) {
	up := newStubDNS()
	defer up.Close()
	up.zonesByOrg["orgA"] = "sovereign.hanzo.ai"

	var cfLookups atomic.Int32
	withCFTokenFor(t, func(_ context.Context, _, _, _ string) ([]byte, error) {
		cfLookups.Add(1)
		return []byte("cf-tok"), nil
	})

	app := dnsApp(t, up.URL)

	// Default (no provider param) -> Hanzo DNS control plane.
	res, body := do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones", nil), "orgA", "orgA/dave", "jwt-tok"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "sovereign.hanzo.ai") {
		t.Fatalf("default GET /v1/edge/dns/zones: status=%d body=%s", res.StatusCode, body)
	}

	// Explicit ?provider=hanzo -> Hanzo DNS control plane.
	res, body = do(t, app, as(httptest.NewRequest(http.MethodGet, "/v1/edge/dns/zones?provider=hanzo", nil), "orgA", "orgA/dave", "jwt-tok"))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "sovereign.hanzo.ai") {
		t.Fatalf("provider=hanzo GET /v1/edge/dns/zones: status=%d body=%s", res.StatusCode, body)
	}

	// Health always probes Hanzo DNS control plane (unauthenticated).
	res, _ = do(t, app, httptest.NewRequest(http.MethodGet, "/v1/edge/dns/health?provider=cloudflare", nil))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/edge/dns/health status=%d, want 200", res.StatusCode)
	}

	if cfLookups.Load() != 0 {
		t.Fatalf("cfTokenFor called %d times on Hanzo DNS requests, want 0", cfLookups.Load())
	}
}
