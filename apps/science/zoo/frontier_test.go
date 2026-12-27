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

func doFrontierPOST(t *testing.T, app *zip.App, path string, headers map[string]string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(b)
	}
	req := httptest.NewRequest(http.MethodPost, path, body)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read POST %s: %v", path, err)
	}
	return resp.StatusCode, raw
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

	// 4. Verify Zen 8 strict public redaction on /v1/zoo, /v1/zoo/generations/zen8, /v1/zoo/models/zen8-adaptive-moe.
	for _, p := range []string{"/v1/zoo", "/v1/zoo/generations", "/v1/zoo/generations/zen8", "/v1/zoo/models/zen8-adaptive-moe"} {
		st, body := doGET(t, app, p)
		if st != http.StatusOK {
			t.Fatalf("GET %s status = %d", p, st)
		}
		s := string(body)
		for _, secret := range []string{"Zen8Loop", "BitDelta", ".plebank", "HIP-0311", "sealed holdout"} {
			if strings.Contains(s, secret) {
				t.Errorf("public %s leaked private Zen 8 detail %q", p, secret)
			}
		}
	}
	st, rawPub8 := doGET(t, app, "/v1/zoo/models/zen8-adaptive-moe")
	var pub8 ModelDetailOut
	_ = json.Unmarshal(rawPub8, &pub8)
	if pub8.Model.Status != "private_research" || pub8.Model.Availability != "Private research" || len(pub8.Model.Formats) != 0 || len(pub8.Model.Blockers) != 0 {
		t.Fatalf("public zen8-adaptive-moe not strictly redacted: %+v", pub8.Model)
	}

	// SuperAdmin with ?include_private=true sees full Zen 8 internals.
	st, rawPriv8 := doGETHeaders(t, app, "/v1/zoo/models/zen8-adaptive-moe?include_private=true", superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("SuperAdmin zen8 status = %d", st)
	}
	var priv8 ModelDetailOut
	_ = json.Unmarshal(rawPriv8, &priv8)
	if priv8.Model.LoopingMode != "Zen8Loop" || len(priv8.Model.Formats) != 2 {
		t.Fatalf("SuperAdmin zen8 missing internals: %+v", priv8.Model)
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

	writerHdrs := map[string]string{"X-Org-Id": "hanzo", "X-User-Id": "operator-1", "X-User-Owner": "hanzo"}
	passRemaining := []ZooGatePatch{
		{Gate: "G7", Status: "pass", ReceiptRef: "sha256:rcpt-g7"},
		{Gate: "G10", Status: "pass", ReceiptRef: "sha256:rcpt-g10"},
		{Gate: "G11", Status: "pass", ReceiptRef: "sha256:rcpt-g11"},
	}

	// 1. Pass 12/12 on BF16 ONLY -> MUST NOT set certified=true yet!
	st, rawBF16 := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "bf16",
		GateBinary:       "one-gate",
		CheckpointSHA256: "sha256:bf16master0001",
		Gates:            passRemaining,
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 gates POST = %d: %s", st, rawBF16)
	}
	var afterBF16 ModelDetailOut
	_ = json.Unmarshal(rawBF16, &afterBF16)
	if afterBF16.Model.Certified || afterBF16.Model.GatesSummary.MasterPassed != 12 || afterBF16.Model.GatesSummary.QuantPassed != 9 {
		t.Fatalf("expected certified=false with 12/12 BF16 and 9/12 quant, got cert=%v summary=%+v", afterBF16.Model.Certified, afterBF16.Model.GatesSummary)
	}

	// 2. Pass 12/12 on paired MLX 4-bit -> BOTH paired formats 12/12 -> certified MUST flip true!
	st, rawMLX := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "mlx-4bit",
		GateBinary:       "one-gate",
		CheckpointSHA256: "sha256:mlx4bit0001",
		Gates:            passRemaining,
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

	// 4. Restart and verify durable SQL persistence!
	_ = Shutdown()
	app2 := mountPersist()
	defer func() { _ = Shutdown() }()

	st, rawReloaded := doGET(t, app2, "/v1/zoo/models/zen1-7b")
	if st != http.StatusOK {
		t.Fatalf("reloaded GET = %d: %s", st, rawReloaded)
	}
	var reloaded ModelDetailOut
	_ = json.Unmarshal(rawReloaded, &reloaded)
	if !reloaded.Model.Certified || reloaded.Model.Owner != "zen-release-bot" || reloaded.Model.ActiveJobID != jobID || len(reloaded.Updates) < 2 {
		t.Fatalf("state did not persist across restart: cert=%v owner=%q job=%q updates=%d",
			reloaded.Model.Certified, reloaded.Model.Owner, reloaded.Model.ActiveJobID, len(reloaded.Updates))
	}
}
