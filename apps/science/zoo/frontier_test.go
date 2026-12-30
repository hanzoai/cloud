package zoo

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cek"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

func doFrontierMethod(t *testing.T, app *zip.App, method, path string, headers map[string]string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, body)
	if payload != nil {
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
	return resp.StatusCode, raw
}

func doFrontierPOST(t *testing.T, app *zip.App, path string, headers map[string]string, payload any) (int, []byte) {
	return doFrontierMethod(t, app, http.MethodPost, path, headers, payload)
}

func TestFrontierHomeGenerationsAndTaxonomy(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. GET /v1/zoo returns typed JSON overview with all 8 generations + 6 specialist families.
	st, rawHome := doGET(t, app, "/v1/zoo")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo status = %d: %s", st, rawHome)
	}
	var home ZooHomeOut
	if err := json.Unmarshal(rawHome, &home); err != nil {
		t.Fatalf("unmarshal home: %v", err)
	}
	if len(home.Generations) != 8 || len(home.Specialists) != 6 {
		t.Fatalf("unexpected counts: gens=%d specs=%d", len(home.Generations), len(home.Specialists))
	}
	if home.KPIs.DualFormatCertified != 0 || home.KPIs.SpecialistModelsTotal != 48 {
		t.Fatalf("unexpected KPIs: %+v", home.KPIs)
	}

	// 2. GET /v1/zoo with Accept: text/html serves the embedded dashboard HTML.
	reqHTML := httptest.NewRequest(http.MethodGet, "/v1/zoo", nil)
	reqHTML.Header.Set("Accept", "text/html,application/xhtml+xml")
	respHTML, err := app.Test(reqHTML, zip.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("GET /v1/zoo HTML: %v", err)
	}
	_ = respHTML.Body.Close()
	if respHTML.StatusCode != http.StatusOK || !strings.Contains(respHTML.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /v1/zoo Accept:text/html got status=%d ct=%q", respHTML.StatusCode, respHTML.Header.Get("Content-Type"))
	}

	// 3. GET /v1/zoo/generations and /v1/zoo/generations/zen7.
	st, rawGens := doGET(t, app, "/v1/zoo/generations")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/generations status = %d", st)
	}
	var gens ZooGenerationsOut
	_ = json.Unmarshal(rawGens, &gens)
	if gens.Total != 14 {
		t.Fatalf("generations total = %d, want 14", gens.Total)
	}

	st, rawZen7 := doGET(t, app, "/v1/zoo/generations/zen7")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/generations/zen7 status = %d", st)
	}
	var gen7 ZooGenerationDetailOut
	_ = json.Unmarshal(rawZen7, &gen7)
	if gen7.Generation.ID != "zen7" || len(gen7.Models) != 4 {
		t.Fatalf("unexpected zen7 detail: id=%q models=%d", gen7.Generation.ID, len(gen7.Models))
	}
	for _, m := range gen7.Models {
		low := strings.ToLower(m.ID + " " + m.Name)
		if strings.Contains(low, "flash") || strings.Contains(low, "125b") || regexp.MustCompile(`zen[0-9]+\.[0-9]+`).MatchString(low) {
			t.Errorf("forbidden SKU in zen7: %s", m.ID)
		}
		if m.Certified {
			t.Errorf("core model %s falsely marked certified at seed", m.ID)
		}
	}

	// 4. Verify strict Zen 8 public redaction across public reads:
	//    zen8 accurately reflects Zen 8 Genesis's live public Apache-2.0 HF release
	//    (zenlm/zen8 106 GiB BF16 + zenlm/zen8-mlx-4bit 29 GiB MLX 4-bit) while
	//    strictly redacting all internal R&D, private evals, internal hostnames,
	//    LAN IPs, private claims, and unreleased formats.
	for _, p := range []string{"/v1/zoo", "/v1/zoo/generations", "/v1/zoo/generations/zen8", "/v1/zoo/models/zen8-adaptive-moe"} {
		st, body := doGET(t, app, p)
		if st != http.StatusOK {
			t.Fatalf("GET %s status = %d", p, st)
		}
		s := string(body)
		for _, secret := range []string{"sealed holdout", "TBD (Research Track)", "hanzo-engine Qwen3.5 GDN/mask", "BF16-teacher QAT recovery", "Zen8Loop", "0.0 GiB VRAM", ".plebank", "HIP-0311", "weights private", "Weights remain private"} {
			if strings.Contains(s, secret) {
				t.Errorf("public %s leaked internal detail or contradictory phrasing %q", p, secret)
			}
		}
	}
	st, rawPub8 := doGET(t, app, "/v1/zoo/models/zen8-adaptive-moe")
	var pub8 ModelDetailOut
	_ = json.Unmarshal(rawPub8, &pub8)
	if pub8.Model.Status != "private_research" || pub8.Model.Availability != Zen8PublicAvailability ||
		pub8.Model.License != Zen8PublicLicense || len(pub8.Model.HFRepos) != 2 ||
		pub8.Model.HFRepos[0] != "zenlm/zen8" || pub8.Model.HFRepos[1] != "zenlm/zen8-mlx-4bit" ||
		len(pub8.Model.Formats) != 0 || len(pub8.Model.Blockers) != 0 ||
		pub8.Model.Owner != "" || pub8.Model.ETA != "" || pub8.Model.ActiveJobID != "" ||
		pub8.Model.Notes != "" || len(pub8.Updates) != 0 ||
		pub8.Model.PublishedSummary != "" || len(pub8.Model.PublishedClaims) != 0 || pub8.Provenance != nil {
		t.Fatalf("public zen8-adaptive-moe leaked internals or wrong redaction: %+v", pub8.Model)
	}
	var pub8Env struct {
		Model map[string]any `json:"model"`
	}
	if err := json.Unmarshal(rawPub8, &pub8Env); err != nil {
		t.Fatalf("unmarshal pub8 map: %v", err)
	}
	if len(pub8Env.Model) != 6 || pub8Env.Model["id"] != "zen8-adaptive-moe" || pub8Env.Model["name"] != "Zen 8 Adaptive MoE" ||
		pub8Env.Model["status"] != "private_research" || pub8Env.Model["availability"] != Zen8PublicAvailability ||
		pub8Env.Model["license"] != Zen8PublicLicense {
		t.Fatalf("public zen8-adaptive-moe JSON keys must be strictly {id,name,status,availability,license,hf_repos}, got: %+v", pub8Env.Model)
	}

	// SuperAdmin with ?include_private=true sees full Zen 8 internals AND published_claims
	// with zero contradictory "weights private" phrasing.
	st, rawPriv8 := doGETHeaders(t, app, "/v1/zoo/models/zen8-adaptive-moe?include_private=true", superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("SuperAdmin zen8 status = %d", st)
	}
	if strings.Contains(strings.ToLower(string(rawPriv8)), "weights private") || strings.Contains(strings.ToLower(string(rawPriv8)), "weights remain private") {
		t.Fatalf("SuperAdmin zen8 contains contradictory 'weights private' phrasing: %s", rawPriv8)
	}
	var priv8 ModelDetailOut
	_ = json.Unmarshal(rawPriv8, &priv8)
	if priv8.Model.LoopingMode != "Zen8Loop" || len(priv8.Model.Formats) != 3 || len(priv8.Model.Blockers) == 0 || len(priv8.Model.PublishedClaims) != 4 {
		t.Fatalf("SuperAdmin zen8 missing internals or published claims: %+v", priv8.Model)
	}
}

func TestFrontierDualFormat12GateCertificationAndSQLPersistence(t *testing.T) {
	if err := cek.SetMaster(bytes.Repeat([]byte{0x42}, 32)); err != nil {
		t.Fatalf("cek.SetMaster: %v", err)
	}
	dir := t.TempDir()
	mountPersist := func() *zip.App {
		t.Setenv("CLOUD_DATA_DIR", dir)
		app := zip.New(zip.Config{
			AppName:               "zoo-frontier-sql-test",
			DisableStartupMessage: true,
			ErrorHandler:          cloud.ErrorHandler,
		})
		app.Use(cloud.Bridge())
		if err := UseWithOptions(app, cloud.Deps{}, Options{
			Research: stubResearch{data: fixtureResearch()},
			Models:   stubModels{rows: fixtureCatalog()},
			Chain:    stubChain{snap: fixtureChain()},
			DataDir:  dir,
		}); err != nil {
			t.Fatalf("UseWithOptions: %v", err)
		}
		return app
	}

	app := mountPersist()
	defer func() { _ = Shutdown() }()

	// Unauthenticated writes MUST fail closed (401).
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/v1/zoo/models/zen1-7b/status", ZooStatusUpdateIn{Status: "in_gate"}},
		{"/v1/zoo/models/zen1-7b/gates", ZooGateUpdateIn{Format: "bf16", Gates: []ZooGatePatch{{Gate: "G7", Status: "pass"}}}},
		{"/v1/zoo/updates", ZooUpdatePostIn{Title: "t", Message: "m"}},
	} {
		if st, _ := doFrontierPOST(t, app, tc.path, nil, tc.body); st != http.StatusUnauthorized {
			t.Fatalf("anonymous POST %s = %d, want 401", tc.path, st)
		}
	}

	writerHdrs := map[string]string{
		"X-Org-Id":          "hanzo",
		"X-User-Id":         "operator-1",
		"X-User-Owner":      "hanzo",
		"X-User-IsOrgAdmin": "true",
	}

	// 0. Baseline seeded zen1-7b MUST start uncertified (0/12 SHA-bound passes until one-gate receipts are recorded).
	st, rawSeed := doGETHeaders(t, app, "/v1/zoo/models/zen1-7b?include_private=true", writerHdrs)
	if st != http.StatusOK {
		t.Fatalf("seed GET zen1-7b = %d: %s", st, rawSeed)
	}
	var seedDet ModelDetailOut
	_ = json.Unmarshal(rawSeed, &seedDet)
	if seedDet.Model.Certified || seedDet.Model.GatesSummary.MasterPassed != 0 || seedDet.Model.GatesSummary.QuantPassed != 0 {
		t.Fatalf("expected uncertified seed (0/12 BF16, 0/12 MLX4) for zen1-7b, got cert=%v summary=%+v", seedDet.Model.Certified, seedDet.Model.GatesSummary)
	}

	bf16SHA := "sha256:000000000000000000000000000000000000000000000000000000000000bf16"
	mlxSHA := "sha256:000000000000000000000000000000000000000000000000000000000000a104"
	mlxRev := "1a75c38a6f3e5538d7eee40f897ea956ac066669"
	all12WithSHA := func(sha, rev string) []ZooGatePatch {
		out := make([]ZooGatePatch, 0, len(CanonicalOneGates))
		for _, gs := range CanonicalOneGates {
			out = append(out, ZooGatePatch{
				Gate:             gs.ID,
				Status:           "pass",
				ReceiptRef:       "sha256:rcpt-" + gs.ID,
				MeasuredSHA256:   sha,
				ArtifactRevision: rev,
			})
		}
		return out
	}

	// 1. Pass 12/12 on BF16 ONLY -> MUST NOT set certified=true yet!
	st, rawBF16 := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "bf16",
		GateBinary:       "one-gate",
		CheckpointSHA256: bf16SHA,
		Gates:            all12WithSHA(bf16SHA, ""),
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 gates POST = %d: %s", st, rawBF16)
	}
	var afterBF16 ModelDetailOut
	_ = json.Unmarshal(rawBF16, &afterBF16)
	if afterBF16.Model.Certified || afterBF16.Model.GatesSummary.MasterPassed != 12 || afterBF16.Model.GatesSummary.QuantPassed != 0 {
		t.Fatalf("expected certified=false with 12/12 BF16 and 0/12 quant, got cert=%v summary=%+v", afterBF16.Model.Certified, afterBF16.Model.GatesSummary)
	}

	// 2. Pass 12/12 on paired MLX 4-bit -> BOTH paired formats 12/12 -> certified MUST flip true!
	st, rawMLX := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "mlx-4bit",
		GateBinary:       "one-gate",
		CheckpointSHA256: mlxSHA,
		ArtifactRevision: mlxRev,
		Gates:            all12WithSHA(mlxSHA, mlxRev),
	})
	if st != http.StatusOK {
		t.Fatalf("MLX gates POST = %d: %s", st, rawMLX)
	}
	var afterMLX ModelDetailOut
	_ = json.Unmarshal(rawMLX, &afterMLX)
	if !afterMLX.Model.Certified || afterMLX.Model.Status != "certified" {
		t.Fatalf("expected certified=true after dual-format 12/12, got cert=%v status=%q", afterMLX.Model.Certified, afterMLX.Model.Status)
	}

	// 3. Update status + post milestone update.
	jobID := "gpu-job-zen1-cert"
	emptyBlockers := []string{}
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/status", writerHdrs, ZooStatusUpdateIn{
		Owner: "zen-release-bot", ETA: "2026-12-27", ActiveJobID: &jobID, Blockers: &emptyBlockers, Summary: "Dual-format certified",
	}); st != http.StatusOK {
		t.Fatalf("status POST = %d: %s", st, body)
	}
	if st, body := doFrontierPOST(t, app, "/v1/zoo/updates", writerHdrs, ZooUpdatePostIn{
		Family: "zen1", ModelSlug: "zen1-7b", Kind: "release", Title: "Zen 1 7B paired 12/12", Message: "Verified on NVIDIA GB10 122GB + Apple M4 Max 128GB",
	}); st != http.StatusCreated {
		t.Fatalf("updates POST = %d, want 201: %s", st, body)
	}

	// 4. Restart and verify durable SQL persistence AND public/internal firewall!
	_ = Shutdown()
	app2 := mountPersist()
	defer func() { _ = Shutdown() }()

	// Public unauthenticated read sees certified=true, NEVER internal owner/job/blockers/notes/unpublished gates.
	st, rawPubReloaded := doGET(t, app2, "/v1/zoo/models/zen1-7b")
	if st != http.StatusOK {
		t.Fatalf("reloaded public GET = %d: %s", st, rawPubReloaded)
	}
	var pubReloaded ModelDetailOut
	_ = json.Unmarshal(rawPubReloaded, &pubReloaded)
	if !pubReloaded.Model.Certified {
		t.Fatalf("expected certified=true on public read after restart")
	}
	if pubReloaded.Model.Owner != "" || pubReloaded.Model.ActiveJobID != "" || pubReloaded.Model.ETA != "" || len(pubReloaded.Model.Blockers) != 0 || len(pubReloaded.Model.Formats) != 0 {
		t.Fatalf("public read leaked internal fields: owner=%q job=%q eta=%q blockers=%v formats=%d",
			pubReloaded.Model.Owner, pubReloaded.Model.ActiveJobID, pubReloaded.Model.ETA, pubReloaded.Model.Blockers, len(pubReloaded.Model.Formats))
	}

	// Authenticated internal workspace read sees full persisted state including owner, active job, gates, and internal updates!
	st, rawReloaded := doGETHeaders(t, app2, "/v1/zoo/models/zen1-7b?include_private=true", writerHdrs)
	if st != http.StatusOK {
		t.Fatalf("reloaded internal GET = %d: %s", st, rawReloaded)
	}
	var reloaded ModelDetailOut
	_ = json.Unmarshal(rawReloaded, &reloaded)
	if !reloaded.Model.Certified || reloaded.Model.Owner != "zen-release-bot" || reloaded.Model.ActiveJobID != jobID || len(reloaded.Updates) < 2 {
		t.Fatalf("state did not persist across restart: cert=%v owner=%q job=%q updates=%d",
			reloaded.Model.Certified, reloaded.Model.Owner, reloaded.Model.ActiveJobID, len(reloaded.Updates))
	}
}

func TestPublicInternalFirewallAcrossAllModels(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. Public /v1/zoo MUST strip blockers, active jobs, ETA, WIP gates, and internal dev updates.
	st, rawHome := doGET(t, app, "/v1/zoo")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo = %d", st)
	}
	var home ZooHomeOut
	_ = json.Unmarshal(rawHome, &home)
	if home.KPIs.OpenBlockers != 0 || home.KPIs.ActiveJobs != 0 || home.GPU.ActiveJobs != 0 {
		t.Fatalf("public /v1/zoo leaked internal KPIs: kpis=%+v gpu=%+v", home.KPIs, home.GPU)
	}
	for _, g := range append(home.Generations, home.Specialists...) {
		if g.OpenBlockers != 0 || len(g.Blockers) != 0 || g.ETA != "" || g.GatesPassed != 0 || g.FormatsPassed != 0 {
			t.Errorf("public generation %s leaked internal ops/WIP gates: %+v", g.ID, g)
		}
	}
	for _, u := range home.RecentUpdates {
		if !isPublicAnnouncementKind(u.Kind) || u.Visibility != "public" {
			t.Errorf("public /v1/zoo leaked internal update: %+v", u)
		}
	}

	// 2. Public /v1/zoo/models MUST NEVER leak blockers, owner, ETA, active_job_id, notes, or WIP/failing gates for ANY model.
	st, rawModels := doGET(t, app, "/v1/zoo/models")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/models = %d", st)
	}
	var mOut ModelsOut
	_ = json.Unmarshal(rawModels, &mOut)
	for _, m := range mOut.Data {
		if len(m.Blockers) != 0 || m.Owner != "" || m.ETA != "" || m.ActiveJobID != "" || m.Notes != "" {
			t.Errorf("public model %s leaked internal fields: owner=%q eta=%q job=%q notes=%q blockers=%v",
				m.ID, m.Owner, m.ETA, m.ActiveJobID, m.Notes, m.Blockers)
		}
		if len(m.Formats) != 0 || m.GatesSummary != nil {
			t.Errorf("public uncertified model %s leaked WIP/failing formats/gates", m.ID)
		}
	}

	// 3. Public /v1/zoo/generations/:gen for zen1..zen7 and specialists MUST strip all internal ops and failing/WIP gates.
	for _, gen := range []string{"zen1", "zen5", "zen6", "zen7", "vision-image", "agents-domain"} {
		st, rawGen := doGET(t, app, "/v1/zoo/generations/"+gen)
		if st != http.StatusOK {
			t.Fatalf("GET /v1/zoo/generations/%s = %d", gen, st)
		}
		var gd ZooGenerationDetailOut
		_ = json.Unmarshal(rawGen, &gd)
		if len(gd.Generation.Blockers) != 0 || gd.Generation.OpenBlockers != 0 || gd.Generation.ETA != "" {
			t.Errorf("public generation %s leaked blockers/ETA: %+v", gen, gd.Generation)
		}
		for _, m := range gd.Models {
			if len(m.Blockers) != 0 || m.Owner != "" || m.ETA != "" || m.ActiveJobID != "" || m.Notes != "" || len(m.Formats) != 0 {
				t.Errorf("public model %s in %s leaked internals: %+v", m.ID, gen, m)
			}
		}
		for _, u := range gd.Updates {
			if !isPublicAnnouncementKind(u.Kind) {
				t.Errorf("public generation %s leaked internal update: %+v", gen, u)
			}
		}
	}

	// 4. Authenticated internal workspace read of zen6-mini-2b DOES see failing G11, blockers, owner, ETA, and notes.
	st, rawInt := doGETHeaders(t, app, "/v1/zoo/models/zen6-mini-2b?include_private=true", hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("internal GET zen6-mini-2b = %d", st)
	}
	var intDet ModelDetailOut
	_ = json.Unmarshal(rawInt, &intDet)
	if intDet.Model.Owner == "" || intDet.Model.ETA == "" || len(intDet.Model.Blockers) == 0 || len(intDet.Model.Formats) == 0 {
		t.Fatalf("internal zen6-mini-2b missing expected workspace fields: %+v", intDet.Model)
	}
}

func TestEditorialPublishGateAndClaimRetraction(t *testing.T) {
	if err := cek.SetMaster(bytes.Repeat([]byte{0x42}, 32)); err != nil {
		t.Fatalf("cek.SetMaster: %v", err)
	}
	dir := t.TempDir()
	mountPersist := func() *zip.App {
		t.Setenv("CLOUD_DATA_DIR", dir)
		app := zip.New(zip.Config{
			AppName:               "zoo-editorial-gate-test",
			DisableStartupMessage: true,
			ErrorHandler:          cloud.ErrorHandler,
		})
		app.Use(cloud.Bridge())
		if err := UseWithOptions(app, cloud.Deps{}, Options{
			Research: stubResearch{data: fixtureResearch()},
			Models:   stubModels{rows: fixtureCatalog()},
			Chain:    stubChain{snap: fixtureChain()},
			DataDir:  dir,
		}); err != nil {
			t.Fatalf("UseWithOptions: %v", err)
		}
		return app
	}

	app := mountPersist()
	defer func() { _ = Shutdown() }()

	writerHdrs := map[string]string{
		"X-Org-Id":          "hanzo",
		"X-User-Id":         "editor-1",
		"X-User-Owner":      "hanzo",
		"X-User-IsOrgAdmin": "true",
	}
	pubReceiptsTrue := true

	// 1. Unauthenticated POST /publish and DELETE /publish/:claim_id MUST fail closed with 401.
	if st, _ := doFrontierPOST(t, app, "/v1/zoo/models/zen7-35b-a3b/publish", nil, ZooPublishUpdateIn{
		PublishedClaims: []ZooPublishClaimIn{{Label: "Arch", Value: "MoE", Track: "architecture"}},
	}); st != http.StatusUnauthorized {
		t.Fatalf("anonymous POST /publish = %d, want 401", st)
	}
	if st, _ := doFrontierMethod(t, app, http.MethodDelete, "/v1/zoo/models/zen8-adaptive-moe/publish/zen8-release-gate", nil, nil); st != http.StatusUnauthorized {
		t.Fatalf("anonymous DELETE /publish/:claim_id = %d, want 401", st)
	}

	// 2. Reject invalid track with 422.
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen7-35b-a3b/publish", writerHdrs, ZooPublishUpdateIn{
		PublishedClaims: []ZooPublishClaimIn{{Label: "Bad", Value: "X", Track: "unverified_track"}},
	}); st != http.StatusUnprocessableEntity {
		t.Fatalf("invalid track POST /publish = %d, want 422: %s", st, body)
	}

	// 3. Refuse publish_gate_receipts=true with 422 when model has NOT cleared dual-format 12/12 certification!
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen7-35b-a3b/publish", writerHdrs, ZooPublishUpdateIn{
		PublishGateReceipts: &pubReceiptsTrue,
	}); st != http.StatusUnprocessableEntity {
		t.Fatalf("uncertified publish_gate_receipts=true = %d, want 422: %s", st, body)
	}

	// 4. Publish a curated claim + summary on zen7-35b-a3b -> persists and appears on public reads!
	summary := "Zen 7 35B-A3B Flagship sparse MoE architecture with Layer-2 PLE."
	st, rawPub := doFrontierPOST(t, app, "/v1/zoo/models/zen7-35b-a3b/publish", writerHdrs, ZooPublishUpdateIn{
		PublishedSummary: &summary,
		PublishedClaims: []ZooPublishClaimIn{
			{
				ID:          "zen7-active-params",
				Label:       "Active Parameter Footprint",
				Value:       "3B active / 35B total routed MoE + Layer-2 PLE",
				Track:       "weight_only",
				Methodology: "Canonical 16-bit BF16 master architecture spec",
				ReceiptRef:  "hip:0311-weight-only",
			},
		},
	})
	if st != http.StatusOK {
		t.Fatalf("POST /publish zen7-35b-a3b = %d: %s", st, rawPub)
	}

	// Verify public read returns curated claim + summary, still zero internal fields/formats.
	st, rawGet := doGET(t, app, "/v1/zoo/models/zen7-35b-a3b")
	if st != http.StatusOK {
		t.Fatalf("public GET zen7-35b-a3b = %d", st)
	}
	var got ModelDetailOut
	_ = json.Unmarshal(rawGet, &got)
	if got.Model.PublishedSummary != summary || len(got.Model.PublishedClaims) != 1 || got.Model.PublishedClaims[0].ID != "zen7-active-params" {
		t.Fatalf("public GET missing published claim: %+v", got.Model)
	}
	if len(got.Model.Formats) != 0 || len(got.Model.Blockers) != 0 || got.Model.Owner != "" {
		t.Fatalf("public GET leaked internal fields alongside published claim: %+v", got.Model)
	}

	// 5. Certify zen1-7b dual-format 12/12 with valid 64-hex SHAs, then enable publish_gate_receipts=true -> succeeds (200) & exposes ONLY 12/12 certified formats!
	fmtSHAs := map[string]string{
		"bf16":     "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		"mlx-4bit": "sha256:2222222222222222222222222222222222222222222222222222222222222222",
	}
	fmtRevs := map[string]string{
		"bf16":     "",
		"mlx-4bit": "1a75c38a6f3e5538d7eee40f897ea956ac066669",
	}
	for _, fmtName := range []string{"bf16", "mlx-4bit"} {
		sha := fmtSHAs[fmtName]
		rev := fmtRevs[fmtName]
		gates12 := make([]ZooGatePatch, 0, len(CanonicalOneGates))
		for _, gs := range CanonicalOneGates {
			gates12 = append(gates12, ZooGatePatch{Gate: gs.ID, Status: "pass", ReceiptRef: "sha256:" + gs.ID, MeasuredSHA256: sha, ArtifactRevision: rev})
		}
		if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
			Format: fmtName, GateBinary: "one-gate", CheckpointSHA256: sha, ArtifactRevision: rev, Gates: gates12,
		}); st != http.StatusOK {
			t.Fatalf("certify %s = %d: %s", fmtName, st, body)
		}
	}
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/publish", writerHdrs, ZooPublishUpdateIn{
		PublishGateReceipts: &pubReceiptsTrue,
	}); st != http.StatusOK {
		t.Fatalf("certified publish_gate_receipts=true = %d: %s", st, body)
	}
	st, rawCert := doGET(t, app, "/v1/zoo/models/zen1-7b")
	var certOut ModelDetailOut
	_ = json.Unmarshal(rawCert, &certOut)
	if !certOut.Model.Certified || !certOut.Model.PublishGateReceipts || len(certOut.Model.Formats) != 2 {
		t.Fatalf("expected 2 certified public formats after editorial sign-off, got cert=%v pub=%v fmts=%d",
			certOut.Model.Certified, certOut.Model.PublishGateReceipts, len(certOut.Model.Formats))
	}

	// 6. Retract published claim via DELETE /v1/zoo/models/zen7-35b-a3b/publish/zen7-active-params -> immediately gone from public view!
	if st, body := doFrontierMethod(t, app, http.MethodDelete, "/v1/zoo/models/zen7-35b-a3b/publish/zen7-active-params", writerHdrs, nil); st != http.StatusOK {
		t.Fatalf("DELETE claim = %d: %s", st, body)
	}
	if st, _ := doFrontierMethod(t, app, http.MethodDelete, "/v1/zoo/models/zen7-35b-a3b/publish/zen7-active-params", writerHdrs, nil); st != http.StatusNotFound {
		t.Fatalf("DELETE missing claim = %d, want 404", st)
	}

	// Restart and confirm retraction + certified publication persisted durably in SQL!
	_ = Shutdown()
	app2 := mountPersist()
	defer func() { _ = Shutdown() }()

	st, rawAfterRetract := doGET(t, app2, "/v1/zoo/models/zen7-35b-a3b")
	var afterRetract ModelDetailOut
	_ = json.Unmarshal(rawAfterRetract, &afterRetract)
	if len(afterRetract.Model.PublishedClaims) != 0 || afterRetract.Model.PublishedSummary != summary {
		t.Fatalf("retraction/summary did not persist across restart: claims=%d summary=%q", len(afterRetract.Model.PublishedClaims), afterRetract.Model.PublishedSummary)
	}
}

func TestEmptySHASeedFormatsHaveZeroPassedGates(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	checkModel := func(t *testing.T, source string, m ZooModel) {
		t.Helper()
		if m.Certified {
			t.Errorf("%s model %s has Certified=true with no recorded SHA-bound receipts", source, m.ID)
		}
		if m.GatesSummary != nil {
			if m.GatesSummary.MasterPassed != 0 || m.GatesSummary.QuantPassed != 0 || m.GatesSummary.FormatsCertified != 0 || m.GatesSummary.PairedCertified {
				t.Errorf("%s model %s has non-zero GatesSummary on unverified seed: %+v", source, m.ID, m.GatesSummary)
			}
		}
		for _, f := range m.Formats {
			if strings.TrimSpace(f.CheckpointSHA256) == "" {
				if f.GatesPassed != 0 || f.Certified {
					t.Errorf("%s model %s format %q has empty CheckpointSHA256 but GatesPassed=%d Certified=%v",
						source, m.ID, f.Format, f.GatesPassed, f.Certified)
				}
				for _, g := range f.Gates {
					if g.Status == "pass" {
						t.Errorf("%s model %s format %q gate %s has Status=pass with empty CheckpointSHA256",
							source, m.ID, f.Format, g.Gate)
					}
				}
			}
		}
	}

	// 1. Both public and authenticated /v1/zoo/models MUST have 0 passed gates and Certified=false for empty CheckpointSHA256 formats.
	for _, tc := range []struct {
		name string
		path string
		hdrs map[string]string
	}{
		{"public GET /v1/zoo/models", "/v1/zoo/models", nil},
		{"private GET /v1/zoo/models?include_private=true", "/v1/zoo/models?include_private=true", superAdminHeaders()},
	} {
		st, raw := doGETHeaders(t, app, tc.path, tc.hdrs)
		if st != http.StatusOK {
			t.Fatalf("%s status = %d: %s", tc.name, st, raw)
		}
		var out ModelsOut
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.name, err)
		}
		if out.Total == 0 {
			t.Fatalf("%s returned 0 models", tc.name)
		}
		for _, m := range out.Data {
			checkModel(t, tc.name, m)
		}
	}

	// 2. Both public and authenticated /v1/zoo/generations and /v1/zoo/generations/:gen MUST have 0 passed gates for empty CheckpointSHA256 formats.
	for _, tc := range []struct {
		name   string
		suffix string
		hdrs   map[string]string
	}{
		{"public GET /v1/zoo/generations", "", nil},
		{"private GET /v1/zoo/generations?include_private=true", "?include_private=true", superAdminHeaders()},
	} {
		st, raw := doGETHeaders(t, app, "/v1/zoo/generations"+tc.suffix, tc.hdrs)
		if st != http.StatusOK {
			t.Fatalf("%s status = %d: %s", tc.name, st, raw)
		}
		var gens ZooGenerationsOut
		if err := json.Unmarshal(raw, &gens); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.name, err)
		}
		allGens := append(append([]ZooGenerationSummary{}, gens.Core...), gens.Specialists...)
		if len(allGens) != 14 {
			t.Fatalf("%s returned %d generations, want 14", tc.name, len(allGens))
		}
		for _, g := range allGens {
			if g.GatesPassed != 0 || g.FormatsPassed != 0 || g.ModelsCertified != 0 {
				t.Errorf("%s generation %s has non-zero seed counts: gates_passed=%d formats_passed=%d models_certified=%d",
					tc.name, g.ID, g.GatesPassed, g.FormatsPassed, g.ModelsCertified)
			}
			detPath := "/v1/zoo/generations/" + g.ID + tc.suffix
			stDet, rawDet := doGETHeaders(t, app, detPath, tc.hdrs)
			if stDet != http.StatusOK {
				t.Fatalf("GET %s status = %d: %s", detPath, stDet, rawDet)
			}
			var gd ZooGenerationDetailOut
			if err := json.Unmarshal(rawDet, &gd); err != nil {
				t.Fatalf("unmarshal %s: %v", detPath, err)
			}
			if gd.Generation.GatesPassed != 0 || gd.Generation.FormatsPassed != 0 || gd.Generation.ModelsCertified != 0 {
				t.Errorf("GET %s generation summary has non-zero seed counts: %+v", detPath, gd.Generation)
			}
			for _, m := range gd.Models {
				checkModel(t, detPath, m)
			}
		}
	}
}
