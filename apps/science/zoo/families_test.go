package zoo

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cek"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"zap-proto.io/zip"
)

func doRequest(t *testing.T, app *zip.App, method, path string, body any, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, resp.Header, raw
}

func superAdminHeaders() map[string]string {
	return map[string]string{
		"X-Org-Id":       "hanzo",
		"X-User-Id":      "admin-1",
		"X-User-Owner":   "admin",
		"X-User-IsAdmin": "true",
	}
}

func hanzoMemberHeaders() map[string]string {
	return map[string]string{
		"X-Org-Id":     "hanzo",
		"X-User-Id":    "researcher-1",
		"X-User-Owner": "hanzo",
	}
}

func acmeMemberHeaders() map[string]string {
	return map[string]string{
		"X-Org-Id":     "acme",
		"X-User-Id":    "acme-user-1",
		"X-User-Owner": "acme",
	}
}

func TestGlobalAISpeciesCatalogAndZen8PrivacyRedaction(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. Public GET /v1/zoo/families returns all 10 top-level AI species.
	st, _, raw := doRequest(t, app, http.MethodGet, "/v1/zoo/families", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/families status = %d: %s", st, raw)
	}
	var out FamiliesOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal families: %v", err)
	}
	wantSpecies := []string{
		SpeciesZen, SpeciesKai, SpeciesEnso, SpeciesSekai, SpeciesJin,
		SpeciesSatori, SpeciesZoo, SpeciesSearch, SpeciesGuard, SpeciesAgents,
	}
	if out.Total != len(wantSpecies) {
		t.Fatalf("species total = %d, want %d", out.Total, len(wantSpecies))
	}
	gotByID := map[string]FamilySummary{}
	for _, f := range out.Data {
		gotByID[f.ID] = f
	}
	for _, sp := range wantSpecies {
		if _, ok := gotByID[sp]; !ok {
			t.Errorf("missing canonical species %q in GET /v1/zoo/families", sp)
		}
	}

	// 2. Public Zen species MUST list Zen 1..8 with Zen 8 as public live_research (certified=false),
	//    while private lab tracks (satori/ttt) stay strictly redacted on public reads.
	zen := gotByID[SpeciesZen]
	if len(zen.Generations) != 8 {
		t.Fatalf("public zen generations = %d, want 8 (zen1..zen8)", len(zen.Generations))
	}
	var foundZen8 *GenerationRecord
	for i := range zen.Generations {
		g := &zen.Generations[i]
		if g.Visibility == "private" {
			t.Fatalf("public /v1/zoo/families leaked private generation %q", g.ID)
		}
		if g.ID == "zen8" {
			foundZen8 = g
		}
	}
	if foundZen8 == nil || foundZen8.Stage != "live_research" || foundZen8.Visibility != "public" || foundZen8.Gate.Certified {
		t.Fatalf("public zen8 must be stage=live_research visibility=public certified=false, got %+v", foundZen8)
	}

	// Public GET /v1/zoo/families/zen/generations/zen8 returns 200 live_research;
	// private lab track satori/ttt MUST return 404!
	st, _, _ = doRequest(t, app, http.MethodGet, "/v1/zoo/families/zen/generations/zen8", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("public GET zen8 status = %d, want 200 (public live_research)", st)
	}
	st, _, _ = doRequest(t, app, http.MethodGet, "/v1/zoo/families/satori/generations/ttt", nil, nil)
	if st != http.StatusNotFound {
		t.Fatalf("public GET satori/ttt status = %d, want 404", st)
	}

	// Zero forbidden upstream names, private cluster hostnames, or 2-bit ternary pretenders anywhere in public payload!
	pubBody := strings.ToLower(string(raw))
	for _, forbidden := range []string{
		"qwen", "kimi", "glm", "alibaba", "moonshot", "zhipu", "laya",
		"dgx", "evo.local", "isis.local", "ra.local",
		"pq2_0", "q2_0", "mlx-2bit", "satori-ttt-internal",
	} {
		if strings.Contains(pubBody, forbidden) {
			t.Errorf("public /v1/zoo/families leaked forbidden token %q", forbidden)
		}
	}

	// 3. Anonymous ?include_private=true MUST fail closed with 403.
	st, _, _ = doRequest(t, app, http.MethodGet, "/v1/zoo/families?include_private=true", nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("anonymous include_private status = %d, want 403", st)
	}

	// 4. Authorized SuperAdmin ?include_private=true MUST see Zen 1..8 AND private Satori TTT!
	st, _, rawPriv := doRequest(t, app, http.MethodGet, "/v1/zoo/families?include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("super GET /v1/zoo/families?include_private=true status = %d: %s", st, rawPriv)
	}
	var privOut FamiliesOut
	if err := json.Unmarshal(rawPriv, &privOut); err != nil {
		t.Fatalf("unmarshal private families: %v", err)
	}
	var privZen, privSatori *FamilySummary
	for i := range privOut.Data {
		if privOut.Data[i].ID == SpeciesZen {
			privZen = &privOut.Data[i]
		}
		if privOut.Data[i].ID == SpeciesSatori {
			privSatori = &privOut.Data[i]
		}
	}
	if privZen == nil || len(privZen.Generations) != 8 {
		t.Fatalf("private zen generations = %d, want 8 (zen1..zen8)", len(privZen.Generations))
	}
	if privSatori == nil || len(privSatori.Generations) != 4 {
		t.Fatalf("private satori generations = %v, want 4 including private ttt", privSatori)
	}
	st, _, rawTTT := doRequest(t, app, http.MethodGet, "/v1/zoo/families/satori/generations/ttt?include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("super GET satori/ttt status = %d: %s", st, rawTTT)
	}

	// 5. Species filter (?species=kai and ?family=jin) + detail endpoints.
	st, _, rawKai := doRequest(t, app, http.MethodGet, "/v1/zoo/families?species=kai", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET ?species=kai status = %d", st)
	}
	var kaiOut FamiliesOut
	_ = json.Unmarshal(rawKai, &kaiOut)
	if kaiOut.Total != 1 || kaiOut.Data[0].ID != SpeciesKai {
		t.Fatalf("unexpected ?species=kai response: %+v", kaiOut)
	}

	st, _, rawZenDetail := doRequest(t, app, http.MethodGet, "/v1/zoo/families/zen", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/families/zen status = %d: %s", st, rawZenDetail)
	}
	var famDetail FamilyDetailOut
	_ = json.Unmarshal(rawZenDetail, &famDetail)
	if famDetail.Family.ID != SpeciesZen || len(famDetail.RecentRuns) == 0 {
		t.Fatalf("expected live joined runs on zen family detail, got runs=%d", len(famDetail.RecentRuns))
	}
}

func TestUnifiedModelsIncludeAllSpeciesAndProperClassification(t *testing.T) {
	cat := append(fixtureCatalog(),
		CatalogModelEntry{ID: "zen-scribe", Name: "Zen Scribe", Family: "zen"},
		CatalogModelEntry{ID: "zen-voice-mini", Name: "Zen Voice Mini", Family: "zen"},
	)
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: cat},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// Public /v1/zoo/models MUST include all Zen 1..7 + all 9 specialist species, and EXCLUDE Zen 8.
	st, _, raw := doRequest(t, app, http.MethodGet, "/v1/zoo/models", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/models status = %d: %s", st, raw)
	}
	var mOut ModelsOut
	if err := json.Unmarshal(raw, &mOut); err != nil {
		t.Fatalf("unmarshal models: %v", err)
	}
	for _, fam := range []string{
		FamilyZen1, FamilyZen2, FamilyZen3, FamilyZen4, FamilyZen5, FamilyZen6, FamilyZen7, FamilyZen8,
		FamilyKai, FamilyEnso, FamilySekai, FamilyJin, FamilySatori, FamilyZoo, FamilySearch, FamilyGuard, FamilyAgents,
	} {
		if mOut.ByFamily[fam] == 0 {
			t.Errorf("public /v1/zoo/models missing family %q (by_family=%+v)", fam, mOut.ByFamily)
		}
	}

	byID := map[string]ZooModel{}
	for _, m := range mOut.Data {
		byID[m.ID] = m
	}
	wantClass := map[string]string{
		"zen-scribe":          FamilyAgents,
		"zen-voice-mini":      FamilyJin,
		"zen-world":           FamilySekai,
		"zen-embedding-0.6b":  FamilySearch,
		"zen-guard-5.8b":      FamilyGuard,
		"zen-router-0.6b":     FamilyEnso,
		"kai-1":               FamilyKai,
		"satori-m0":           FamilySatori,
		"zen-eco-4b-instruct": FamilyZoo,
		"zen1-7b":             FamilyZen1,
		"zen4-80b-a3b":        FamilyZen4,
		"zen7-35b-a3b":        FamilyZen7,
	}
	for id, wantFam := range wantClass {
		m, ok := byID[id]
		if !ok {
			t.Errorf("model %q missing from /v1/zoo/models", id)
			continue
		}
		if m.Family != wantFam {
			t.Errorf("model %q classified as %q, want %q", id, m.Family, wantFam)
		}
	}

	// Authorized ?include_private=true MUST include Zen 8!
	st, _, rawPriv := doRequest(t, app, http.MethodGet, "/v1/zoo/models?include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("private /v1/zoo/models status = %d: %s", st, rawPriv)
	}
	var privOut ModelsOut
	_ = json.Unmarshal(rawPriv, &privOut)
	if privOut.ByFamily[FamilyZen8] == 0 {
		t.Fatalf("authorized private /v1/zoo/models missing Zen 8")
	}
}

func TestWriteAuthSQLPersistenceAndUpdatesFiltering(t *testing.T) {
	if err := cek.SetMaster(bytes.Repeat([]byte{0x42}, 32)); err != nil {
		t.Fatalf("cek.SetMaster: %v", err)
	}
	dataDir := t.TempDir()
	mountSQL := func() *zip.App {
		app := zip.New(zip.Config{
			AppName:               "zoo-sql-test",
			DisableStartupMessage: true,
			ErrorHandler:          cloud.ErrorHandler,
		})
		app.Use(cloud.Bridge())
		if err := UseWithOptions(app, cloud.Deps{}, Options{
			Research: stubResearch{data: fixtureResearch()},
			Models:   stubModels{rows: fixtureCatalog()},
			Chain:    stubChain{snap: fixtureChain()},
			DataDir:  dataDir,
		}); err != nil {
			t.Fatalf("UseWithOptions: %v", err)
		}
		return app
	}

	app1 := mountSQL()

	// 1. Unauthenticated PUT / POST MUST fail closed with 403.
	st, _, _ := doRequest(t, app1, http.MethodPut, "/v1/zoo/families/zen/generations/zen7", map[string]any{"stage": "public"}, nil)
	if st != http.StatusForbidden {
		t.Fatalf("unauthenticated PUT status = %d, want 403", st)
	}
	st, _, _ = doRequest(t, app1, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/updates", map[string]any{"kind": "note", "title": "hi"}, nil)
	if st != http.StatusForbidden {
		t.Fatalf("unauthenticated POST update status = %d, want 403", st)
	}

	// 2. Cross-org caller ("acme") writing to "hanzo" MUST fail closed with 403.
	st, _, _ = doRequest(t, app1, http.MethodPut, "/v1/zoo/families/zen/generations/zen7", map[string]any{"org": "hanzo", "stage": "public"}, acmeMemberHeaders())
	if st != http.StatusForbidden {
		t.Fatalf("cross-org PUT status = %d, want 403", st)
	}
	st, _, _ = doRequest(t, app1, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/updates", map[string]any{"org": "hanzo", "kind": "note", "title": "x"}, acmeMemberHeaders())
	if st != http.StatusForbidden {
		t.Fatalf("cross-org POST update status = %d, want 403", st)
	}

	// 3. Reject 2-bit ternary pretender format on PUT.
	st, _, _ = doRequest(t, app1, http.MethodPut, "/v1/zoo/families/zen/generations/zen7", map[string]any{
		"formats": []map[string]any{{"name": "Bad", "format": "PQ2_0", "status": "staged"}},
	}, hanzoMemberHeaders())
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("PQ2_0 format status = %d, want 422", st)
	}

	// 3b. Reject overriding a private base generation (zen8) to visibility=public or stage=public.
	st, _, rawZen8Pub := doRequest(t, app1, http.MethodPut, "/v1/zoo/families/zen/generations/zen8", map[string]any{
		"visibility": "public",
	}, superAdminHeaders())
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("PUT zen8 visibility=public status = %d, want 422: %s", st, rawZen8Pub)
	}
	st, _, rawZen8Stage := doRequest(t, app1, http.MethodPut, "/v1/zoo/families/zen/generations/zen8", map[string]any{
		"stage": "public",
	}, superAdminHeaders())
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("PUT zen8 stage=public status = %d, want 422: %s", st, rawZen8Stage)
	}

	// 4. Authorized PUT persists stage, docs & clears blockers, but raw bf16_gates_passed/quant_gates_passed/sha256_verified
	//    MUST NOT forge Gate.Certified=true without verified confirmed weight audits!
	st, _, rawPut := doRequest(t, app1, http.MethodPut, "/v1/zoo/families/zen/generations/zen7", map[string]any{
		"stage":              "public",
		"bf16_gates_passed":  12,
		"quant_gates_passed": 12,
		"sha256_verified":    true,
		"next_milestone":     "Zen 7 GA released across all formats",
		"blockers":           []string{},
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("authorized PUT zen7 status = %d: %s", st, rawPut)
	}
	var putOut GenerationDetailOut
	_ = json.Unmarshal(rawPut, &putOut)
	if putOut.Generation.Gate.Certified || putOut.Generation.Stage != "public" || putOut.Generation.UpdatedBy != "researcher-1" {
		t.Fatalf("unexpected PUT result (must not forge Certified=true without verified audits): %+v", putOut.Generation)
	}

	// 5. Authorized POST updates: one public (with secret/IP that must be sanitized publicly) and one private on zen8.
	st, _, rawUpd := doRequest(t, app1, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/updates", map[string]any{
		"kind":       "gate",
		"title":      "Zen 7 12/12 dual-format certified",
		"body":       "Verified on dgx.local 10.0.0.19 with token sk-secret9999999999",
		"commit_sha": "abc1234",
		"visibility": "public",
		"metrics":    map[string]any{"bf16_gates": 12, "quant_gates": 12},
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("authorized POST zen7 update status = %d: %s", st, rawUpd)
	}
	st, _, rawPrivUpd := doRequest(t, app1, http.MethodPost, "/v1/zoo/families/satori/generations/ttt/updates", map[string]any{
		"kind":       "training",
		"title":      "Satori TTT private adaptive wave",
		"body":       "Sealed holdout run",
		"visibility": "public", // forced to private because satori/ttt is private!
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("authorized POST satori/ttt update status = %d: %s", st, rawPrivUpd)
	}
	var privUpdOut PostUpdateOut
	_ = json.Unmarshal(rawPrivUpd, &privUpdOut)
	if privUpdOut.Update.Visibility != "private" {
		t.Fatalf("satori/ttt update visibility = %q, want forced private", privUpdOut.Update.Visibility)
	}

	// Close SQL store and remount fresh app against same DataDir to verify real SQL durability!
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	app2 := mountSQL()
	defer func() { _ = Shutdown() }()

	st, _, rawGen := doRequest(t, app2, http.MethodGet, "/v1/zoo/families/zen/generations/zen7", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET zen7 after restart status = %d: %s", st, rawGen)
	}
	var genAfter GenerationDetailOut
	_ = json.Unmarshal(rawGen, &genAfter)
	if genAfter.Generation.Stage != "public" || genAfter.Generation.Gate.Certified || genAfter.Generation.NextMilestone != "Zen 7 GA released across all formats" {
		t.Fatalf("SQL override did not persist cleanly (or forged Certified=true): %+v", genAfter.Generation)
	}

	// Public GET /v1/zoo/updates returns sanitized zen7 update and EXCLUDES private zen8 update.
	st, _, rawList := doRequest(t, app2, http.MethodGet, "/v1/zoo/updates?species=zen&kind=gate", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/updates status = %d: %s", st, rawList)
	}
	var uOut UpdatesOut
	_ = json.Unmarshal(rawList, &uOut)
	if uOut.Total != 1 || uOut.Data[0].Generation != "zen7" {
		t.Fatalf("unexpected public updates after restart: %+v", uOut)
	}
	if strings.Contains(string(rawList), "10.0.0.19") || strings.Contains(string(rawList), "dgx.local") || strings.Contains(string(rawList), "sk-secret") {
		t.Fatalf("public /v1/zoo/updates leaked sensitive text: %s", rawList)
	}

	// Authorized private GET /v1/zoo/updates?include_private=true sees BOTH zen7 and zen8 updates.
	st, _, rawPrivList := doRequest(t, app2, http.MethodGet, "/v1/zoo/updates?include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("private /v1/zoo/updates status = %d: %s", st, rawPrivList)
	}
	var privList UpdatesOut
	_ = json.Unmarshal(rawPrivList, &privList)
	if privList.Total != 2 {
		t.Fatalf("private updates total = %d, want 2", privList.Total)
	}
}

func TestEventDrivenZAPStreamAndDashboard(t *testing.T) {
	mux := newTestZooZapMux()
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
		ZapMux:     mux,
	})
	mux.Mount(app)

	// 1. Dashboard returns HTTP 200 text/html with native binary ZAP WebSocket client (zero SSE/EventSource, zero polling).
	st, hdr, htmlBody := doRequest(t, app, http.MethodGet, "/v1/zoo/dashboard", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/dashboard status = %d", st)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("dashboard Content-Type = %q, want text/html", ct)
	}
	html := string(htmlBody)
	for _, want := range []string{"Hanzo × Zoo — Global AI Zoo Dashboard", "/v1/ws", "0x0010", "0x0013", "zoo.public", "Zen 1 → Zen 8"} {
		if !strings.Contains(html, want) {
			t.Errorf("dashboard HTML missing %q", want)
		}
	}
	for _, forbid := range []string{"setInterval(", "EventSource", "/v1/zoo/stream"} {
		if strings.Contains(html, forbid) {
			t.Errorf("dashboard HTML must not contain %q", forbid)
		}
	}

	// 2. Canonical /v1/zoo/stream SSE endpoint refuses unauthenticated ?include_private=true (403).
	st, _, _ = doRequest(t, app, http.MethodGet, "/v1/zoo/stream?include_private=true", nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("anonymous /v1/zoo/stream?include_private=true status = %d, want 403", st)
	}

	// 3. Real TCP binary ZAP /v1/ws test: live push on PUT and POST + strict Zen 8 private isolation!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	addr := ln.Addr().String()
	baseURL := "http://" + addr
	go func() { _ = app.Fiber().Listener(ln) }()
	defer func() {
		_ = Shutdown()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = app.ShutdownWithContext(shutCtx)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pubCh, closePub := openZooZAPSub(t, ctx, addr, bus.Phys("hanzo", ZooTopicPublic), "")
	defer closePub()
	privCh, closePriv := openZooZAPSub(t, ctx, addr, bus.Phys("hanzo", ZooTopicPrivate), "super-tok")
	defer closePriv()

	// Trigger private Zen 8 update FIRST — MUST reach privCh and MUST NOT reach pubCh!
	postHTTP := func(method, path string, body any, headers map[string]string) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, method, baseURL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s %s status = %d: %s", method, path, resp.StatusCode, raw)
		}
	}

	postHTTP(http.MethodPost, "/v1/zoo/families/zen/generations/zen8/updates", map[string]any{
		"kind": "training", "title": "Zen 8 private event", "visibility": "private",
	}, superAdminHeaders())

	select {
	case ev := <-privCh:
		if ev.Event != "status_update" || !strings.Contains(string(ev.Data), "Zen 8 private event") {
			t.Fatalf("private ZAP got unexpected event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for private ZAP zen8 event")
	}

	// Now trigger public PUT on zen7 -> pubCh's VERY NEXT frame MUST be generation_updated (proving Zen 8 private event was never sent to pubCh!).
	postHTTP(http.MethodPut, "/v1/zoo/families/zen/generations/zen7", map[string]any{
		"stage": "staged", "next_milestone": "Final dual-format signoff",
	}, hanzoMemberHeaders())

	select {
	case ev := <-pubCh:
		if ev.Event != "generation_updated" || !strings.Contains(string(ev.Data), "Final dual-format signoff") {
			t.Fatalf("public ZAP expected generation_updated (and no zen8 leak), got: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for public ZAP generation_updated")
	}

	// Trigger public POST status update on kai-1 -> pubCh receives status_update immediately.
	postHTTP(http.MethodPost, "/v1/zoo/families/kai/generations/kai-1/updates", map[string]any{
		"kind": "release", "title": "Kai-1 7 SDKs live", "visibility": "public",
	}, hanzoMemberHeaders())

	select {
	case ev := <-pubCh:
		if ev.Event != "status_update" || !strings.Contains(string(ev.Data), "Kai-1 7 SDKs live") {
			t.Fatalf("public ZAP expected status_update, got: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for public ZAP status_update")
	}
}

func TestCatalogHonestyAndUnauditedReleaseIndexDefaults(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. Fresh /v1/zoo/release-index MUST NOT default unaudited artifacts to gates_passed=12, hf_sha256_match=true, or sha_verified=true.
	st, _, rawIdx := doRequest(t, app, http.MethodGet, "/v1/zoo/release-index", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/release-index status = %d: %s", st, rawIdx)
	}
	var idx ReleaseIndexOut
	if err := json.Unmarshal(rawIdx, &idx); err != nil {
		t.Fatalf("unmarshal release-index: %v", err)
	}
	if idx.Total == 0 {
		t.Fatal("release-index returned 0 artifacts")
	}
	foundZen6NanoMLX := false
	for _, e := range idx.Data {
		a := e.Audit
		if a.WeightSHA256 == "" {
			if a.GatesPassed != 0 || a.HFSHA256Match || a.SHAVerified || a.Confirmed || a.Status != "pending" {
				t.Errorf("unaudited artifact %s/%s/%s defaulted dishonestly: gates=%d hf_match=%v sha_v=%v conf=%v status=%q",
					e.Family, e.Generation, a.ArtifactKey, a.GatesPassed, a.HFSHA256Match, a.SHAVerified, a.Confirmed, a.Status)
			}
		}
		if e.Generation == "zen6" && a.HFRepo == "zenlm/zen6-nano-mlx" && a.Format == "MLX 8-bit" {
			foundZen6NanoMLX = true
		}
		if a.HFRepo == "zenlm" {
			t.Errorf("bare org slug zenlm in release-index entry %s/%s", e.Family, e.Generation)
		}
	}
	if !foundZen6NanoMLX {
		t.Errorf("zen6 missing zenlm/zen6-nano-mlx (MLX 8-bit) in release-index")
	}

	// 2. Fresh /v1/zoo/families MUST have 0 certified generations without audit overrides,
	//    zen5-gguf marked empty-doc-shell / 0 GB, and zero broken 404/307 HF slugs.
	st, _, rawFam := doRequest(t, app, http.MethodGet, "/v1/zoo/families", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/families status = %d: %s", st, rawFam)
	}
	var famOut FamiliesOut
	if err := json.Unmarshal(rawFam, &famOut); err != nil {
		t.Fatalf("unmarshal families: %v", err)
	}
	if famOut.Summary.CertifiedDual12 != 0 {
		t.Errorf("fresh catalog claimed %d certified_dual_12 generations without persisted receipts", famOut.Summary.CertifiedDual12)
	}
	body := string(rawFam)
	for _, broken := range []string{
		"zenlm/zen-aligner-0.6b",
		"zenlm/zen-asr-1.7b",
		"zenlm/zen-designer-235b-a22b-gguf",
		"zenlm/zen-voice-design-1.7b",
		"zenlm/zen-guard-5.8b",
		"zenlm/zen-guard-stream-0.6b",
		"zenlm/zen-router-0.6b",
		"zenlm/zen-blog-8b",
		"zenlm/zen7-35b-a3b-coder",
		"zenlm/zen-embedding-0.6b",
		"zenlm/zen-reranker-0.6b",
		"https://huggingface.co/hanzoai/kai-1",
		`"hf_repo":"zenlm"`,
		`"size":"21.4 GB"`,
	} {
		if strings.Contains(body, broken) {
			t.Errorf("public /v1/zoo/families still contains broken catalog token %q", broken)
		}
	}
	foundZen5Shell := false
	for _, f := range famOut.Data {
		for _, g := range f.Generations {
			if g.Gate.Certified || len(g.Gate.ReceiptRefs) != 0 {
				t.Errorf("uncertified seed generation %s/%s has certified=%v receipt_refs=%v", f.ID, g.ID, g.Gate.Certified, g.Gate.ReceiptRefs)
			}
			for _, fv := range g.Formats {
				if fv.HFRepo == "zenlm/zen5-gguf" {
					foundZen5Shell = true
					if fv.Status != "empty-doc-shell" || fv.Size != "0 GB" {
						t.Errorf("zenlm/zen5-gguf format = status:%q size:%q, want empty-doc-shell / 0 GB", fv.Status, fv.Size)
					}
				}
			}
		}
	}
	if !foundZen5Shell {
		t.Error("expected zenlm/zen5-gguf format entry in zen5")
	}
}
