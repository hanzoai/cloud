package zoo

import (
	"bufio"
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

	// 2. Public Zen species MUST list Zen 1..7 and STRICTLY REDACT Zen 8.
	zen := gotByID[SpeciesZen]
	if len(zen.Generations) != 7 {
		t.Fatalf("public zen generations = %d, want 7 (zen1..zen7)", len(zen.Generations))
	}
	for _, g := range zen.Generations {
		if g.ID == "zen8" || g.Visibility == "private" {
			t.Fatalf("public /v1/zoo/families leaked private generation %q", g.ID)
		}
	}

	// Public GET /v1/zoo/families/zen/generations/zen8 MUST return 404!
	st, _, _ = doRequest(t, app, http.MethodGet, "/v1/zoo/families/zen/generations/zen8", nil, nil)
	if st != http.StatusNotFound {
		t.Fatalf("public GET zen8 status = %d, want 404", st)
	}

	// Zero forbidden upstream names, private cluster hostnames, or 2-bit ternary pretenders anywhere in public payload!
	pubBody := strings.ToLower(string(raw))
	for _, forbidden := range []string{
		"qwen", "kimi", "glm", "alibaba", "moonshot", "zhipu", "laya",
		"dgx", "evo.local", "isis.local", "ra.local",
		"pq2_0", "q2_0", "mlx-2bit", "zen8",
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

	// 4. Authorized SuperAdmin ?include_private=true MUST see Zen 1..8 including Zen 8 and private Satori TTT!
	st, _, rawPriv := doRequest(t, app, http.MethodGet, "/v1/zoo/families?include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("super GET /v1/zoo/families?include_private=true status = %d: %s", st, rawPriv)
	}
	var privOut FamiliesOut
	if err := json.Unmarshal(rawPriv, &privOut); err != nil {
		t.Fatalf("unmarshal private families: %v", err)
	}
	var privZen *FamilySummary
	for i := range privOut.Data {
		if privOut.Data[i].ID == SpeciesZen {
			privZen = &privOut.Data[i]
			break
		}
	}
	if privZen == nil || len(privZen.Generations) != 8 {
		t.Fatalf("private zen generations = %d, want 8 (zen1..zen8)", len(privZen.Generations))
	}
	st, _, rawZen8 := doRequest(t, app, http.MethodGet, "/v1/zoo/families/zen/generations/zen8?include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("super GET zen8 status = %d: %s", st, rawZen8)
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
		FamilyZen1, FamilyZen2, FamilyZen3, FamilyZen4, FamilyZen5, FamilyZen6, FamilyZen7,
		FamilyKai, FamilyEnso, FamilySekai, FamilyJin, FamilySatori, FamilyZoo, FamilySearch, FamilyGuard, FamilyAgents,
	} {
		if mOut.ByFamily[fam] == 0 {
			t.Errorf("public /v1/zoo/models missing family %q (by_family=%+v)", fam, mOut.ByFamily)
		}
	}
	if mOut.ByFamily[FamilyZen8] != 0 {
		t.Errorf("public /v1/zoo/models leaked Zen 8: count=%d", mOut.ByFamily[FamilyZen8])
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

	// 4. Authorized PUT persists stage, dual-format 12/12 gate closure, docs & clears blockers.
	st, _, rawPut := doRequest(t, app1, http.MethodPut, "/v1/zoo/families/zen/generations/zen7", map[string]any{
		"stage":              "public",
		"bf16_gates_passed":  12,
		"quant_gates_passed": 12,
		"next_milestone":     "Zen 7 GA released across all formats",
		"blockers":           []string{},
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("authorized PUT zen7 status = %d: %s", st, rawPut)
	}
	var putOut GenerationDetailOut
	_ = json.Unmarshal(rawPut, &putOut)
	if !putOut.Generation.Gate.Certified || putOut.Generation.Stage != "public" || putOut.Generation.UpdatedBy != "researcher-1" {
		t.Fatalf("unexpected PUT result: %+v", putOut.Generation)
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
	st, _, rawPrivUpd := doRequest(t, app1, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/updates", map[string]any{
		"kind":       "training",
		"title":      "Zen 8 private adaptive wave",
		"body":       "Sealed holdout run",
		"visibility": "public", // forced to private because zen8 is private!
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("authorized POST zen8 update status = %d: %s", st, rawPrivUpd)
	}
	var privUpdOut PostUpdateOut
	_ = json.Unmarshal(rawPrivUpd, &privUpdOut)
	if privUpdOut.Update.Visibility != "private" {
		t.Fatalf("zen8 update visibility = %q, want forced private", privUpdOut.Update.Visibility)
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
	if genAfter.Generation.Stage != "public" || !genAfter.Generation.Gate.Certified || genAfter.Generation.NextMilestone != "Zen 7 GA released across all formats" {
		t.Fatalf("SQL override did not persist across restart: %+v", genAfter.Generation)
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

func TestEventDrivenSSEStreamAndDashboard(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})

	// 1. Dashboard returns HTTP 200 text/html with Global AI Zoo title and zero polling timers.
	st, hdr, htmlBody := doRequest(t, app, http.MethodGet, "/v1/zoo/dashboard", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/dashboard status = %d", st)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("dashboard Content-Type = %q, want text/html", ct)
	}
	html := string(htmlBody)
	for _, want := range []string{"Hanzo × Zoo — Global AI Zoo Dashboard", "/v1/zoo/stream", "EventSource", "Zen 1 → Zen 8"} {
		if !strings.Contains(html, want) {
			t.Errorf("dashboard HTML missing %q", want)
		}
	}
	if strings.Contains(html, "setInterval(") {
		t.Errorf("dashboard HTML must not use polling setInterval")
	}

	// 2. Anonymous ?include_private=true on SSE stream fails closed with 403.
	st, _, _ = doRequest(t, app, http.MethodGet, "/v1/zoo/stream?include_private=true", nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("anonymous private stream status = %d, want 403", st)
	}

	// 3. Real TCP SSE test: initial snapshot + live push on PUT and POST + private isolation!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()
	go func() { _ = app.Fiber().Listener(ln) }()
	defer func() {
		_ = Shutdown()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = app.ShutdownWithContext(shutCtx)
	}()

	type sseFrame struct {
		event string
		data  string
	}
	readStream := func(ctx context.Context, path string, headers map[string]string) (<-chan sseFrame, func()) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("SSE connect %s: %v", path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("SSE %s status = %d", path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
			t.Fatalf("SSE %s Content-Type = %q", path, ct)
		}
		ch := make(chan sseFrame, 16)
		go func() {
			defer resp.Body.Close()
			defer close(ch)
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 64*1024), 2*1024*1024)
			var ev, data string
			for sc.Scan() {
				line := sc.Text()
				if line == "" {
					if data != "" {
						ch <- sseFrame{event: ev, data: data}
					}
					ev, data = "", ""
					continue
				}
				if v, ok := strings.CutPrefix(line, "event:"); ok {
					ev = strings.TrimSpace(v)
				} else if v, ok := strings.CutPrefix(line, "data:"); ok {
					data = strings.TrimSpace(v)
				}
			}
		}()
		return ch, func() { _ = resp.Body.Close() }
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pubCh, closePub := readStream(ctx, "/v1/zoo/stream", nil)
	defer closePub()
	privCh, closePriv := readStream(ctx, "/v1/zoo/stream?include_private=true", superAdminHeaders())
	defer closePriv()

	// Both receive initial snapshot.
	select {
	case f := <-pubCh:
		if f.event != "snapshot" || strings.Contains(f.data, `"id":"zen8"`) {
			t.Fatalf("unexpected public snapshot: event=%q", f.event)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for public SSE snapshot")
	}
	select {
	case f := <-privCh:
		if f.event != "snapshot" || !strings.Contains(f.data, `"id":"zen8"`) {
			t.Fatalf("unexpected private snapshot: event=%q (missing zen8)", f.event)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for private SSE snapshot")
	}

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
	case f := <-privCh:
		if f.event != "status_update" || !strings.Contains(f.data, "Zen 8 private event") {
			t.Fatalf("private SSE got unexpected frame: %+v", f)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for private SSE zen8 event")
	}

	// Now trigger public PUT on zen7 -> pubCh's VERY NEXT frame MUST be generation_updated (proving Zen 8 private event was never sent to pubCh!).
	postHTTP(http.MethodPut, "/v1/zoo/families/zen/generations/zen7", map[string]any{
		"stage": "staged", "next_milestone": "Final dual-format signoff",
	}, hanzoMemberHeaders())

	select {
	case f := <-pubCh:
		if f.event != "generation_updated" || !strings.Contains(f.data, "Final dual-format signoff") {
			t.Fatalf("public SSE expected generation_updated (and no zen8 leak), got: %+v", f)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for public SSE generation_updated")
	}

	// Trigger public POST status update on kai-1 -> pubCh receives status_update immediately.
	postHTTP(http.MethodPost, "/v1/zoo/families/kai/generations/kai-1/updates", map[string]any{
		"kind": "release", "title": "Kai-1 7 SDKs live", "visibility": "public",
	}, hanzoMemberHeaders())

	select {
	case f := <-pubCh:
		if f.event != "status_update" || !strings.Contains(f.data, "Kai-1 7 SDKs live") {
			t.Fatalf("public SSE expected status_update, got: %+v", f)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for public SSE status_update")
	}
}
