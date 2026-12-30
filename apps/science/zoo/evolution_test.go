package zoo

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cek"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"zap-proto.io/zip"
)

func makeMLDSA65PubHex(fill byte) string {
	return strings.Repeat(string([]byte{fill, fill}), mldsa65PubkeyHexLen/2)
}

func makeMLDSA65SigHex(fill byte) string {
	return strings.Repeat(string([]byte{fill, fill}), mldsa65SigHexLen/2)
}

func validTestFederatedEnvelope(nodeID, payloadSHA string, keyFill byte) map[string]any {
	return map[string]any{
		"schema_version":         FederatedDeltaEnvelopeSchema,
		"round_id":               "zen8-evolve-r1",
		"base_checkpoint_sha256": DefaultZen8GenesisBaseSHA256,
		"contributor_node_id":    nodeID,
		"opt_in_consent":         true,
		"payload_path":           "/Users/secretuser/private/delta.safetensors",
		"payload_sha256":         payloadSHA,
		"payload_encoding":       "bitdelta",
		"max_rel_frob":           0.04,
		"observed_l2_norm":       0.031,
		"hardware_arch":          "apple-m4-max-metal",
		"local_eval_summary": map[string]any{
			"sei_delta": 1.42,
			"steps":     120,
			"nested": map[string]any{
				"tags": []any{"verified", "clean"},
			},
		},
		"ml_dsa_65_pubkey_hex": makeMLDSA65PubHex(keyFill),
		"signature_hex":        makeMLDSA65SigHex(keyFill),
		"organization":         CanonicalOrgLocation,
		"url":                  CanonicalOrgURL,
	}
}

func TestZooEvolutionActiveRoundDiscoveryAndAdminGuard(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. Public GET /v1/zoo/evolution/rounds lists seeded zen8-evolve-r0 and zen8-evolve-r1.
	st, _, raw := doRequest(t, app, http.MethodGet, "/v1/zoo/evolution/rounds", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/evolution/rounds status = %d: %s", st, raw)
	}
	var listOut EvolutionRoundsOut
	if err := json.Unmarshal(raw, &listOut); err != nil {
		t.Fatalf("unmarshal rounds: %v", err)
	}
	if listOut.Total < 2 || listOut.ActiveRound == nil || listOut.ActiveRound.RoundID != "zen8-evolve-r1" {
		t.Fatalf("unexpected rounds response: %+v", listOut)
	}
	if listOut.ActiveRound.PromotionGate != FederatedPromotionGate {
		t.Fatalf("promotion_gate = %q, want %q", listOut.ActiveRound.PromotionGate, FederatedPromotionGate)
	}

	// 2. Public GET /v1/zoo/evolution/rounds/active returns zen8-evolve-r1 for node auto-discovery.
	st, _, raw = doRequest(t, app, http.MethodGet, "/v1/zoo/evolution/rounds/active", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/evolution/rounds/active status = %d: %s", st, raw)
	}
	var activeOut EvolutionRoundOut
	if err := json.Unmarshal(raw, &activeOut); err != nil {
		t.Fatalf("unmarshal active round: %v", err)
	}
	if activeOut.Round.RoundID != "zen8-evolve-r1" || activeOut.Round.Status != "active" {
		t.Fatalf("unexpected active round: %+v", activeOut.Round)
	}

	// 3. Unauthenticated POST /v1/zoo/evolution/rounds MUST fail closed with 401.
	newRound := map[string]any{
		"round_id":               "zen8-evolve-r2",
		"status":                 "active",
		"base_checkpoint_sha256": strings.Repeat("1", 64),
		"min_cosine":             0.30,
		"max_rel_frob":           0.05,
	}
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/rounds", newRound, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("unauth POST /evolution/rounds status = %d, want 401 (%s)", st, raw)
	}

	// 4. Non-admin org member POST /v1/zoo/evolution/rounds MUST fail closed with 403.
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/rounds", newRound, hanzoMemberHeaders())
	if st != http.StatusForbidden {
		t.Fatalf("non-admin POST /evolution/rounds status = %d, want 403 (%s)", st, raw)
	}

	// 5. CR/LF injection in round family/generation MUST fail closed with 422.
	badRound := map[string]any{
		"round_id":               "zen8-evolve-bad",
		"family":                 "zen\r\ninjected",
		"base_checkpoint_sha256": strings.Repeat("1", 64),
	}
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/rounds", badRound, superAdminHeaders())
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("CR/LF family round status = %d, want 422 (%s)", st, raw)
	}

	// 6. SuperAdmin POST /v1/zoo/evolution/rounds succeeds (201) and updates active round.
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/rounds", newRound, superAdminHeaders())
	if st != http.StatusCreated {
		t.Fatalf("admin POST /evolution/rounds status = %d, want 201 (%s)", st, raw)
	}
	var createdOut EvolutionRoundOut
	if err := json.Unmarshal(raw, &createdOut); err != nil {
		t.Fatalf("unmarshal created round: %v", err)
	}
	if createdOut.Round.RoundID != "zen8-evolve-r2" || createdOut.Round.MinCosine != 0.30 {
		t.Fatalf("unexpected created round: %+v", createdOut.Round)
	}
}

func TestZooEvolutionDeltaSubmissionGuardsSybilAndSSE(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	pubMsgs := make(chan bus.Message, 16)
	sub, err := bus.Subscribe(zooPublicSubject("hanzo"), pubMsgs)
	if err != nil {
		t.Fatalf("subscribe public bus: %v", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	sha1 := strings.Repeat("a", 64)
	sha2 := strings.Repeat("b", 64)
	sha3 := strings.Repeat("c", 64)
	sha4 := strings.Repeat("d", 64)

	// 1. Unauthenticated POST /deltas -> 401.
	st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/deltas", validTestFederatedEnvelope("zoo-node-1", sha1, 'a'), nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("unauth POST /deltas status = %d, want 401 (%s)", st, raw)
	}

	// 2. opt_in_consent: false -> 422.
	noConsent := validTestFederatedEnvelope("zoo-node-no-consent", sha1, 'a')
	noConsent["opt_in_consent"] = false
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/deltas", noConsent, hanzoMemberHeaders())
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("opt_in_consent=false status = %d, want 422 (%s)", st, raw)
	}

	// 3. Reject synthetic PII street/suite, synthetic ZIP, Co-CEO, CR/LF, bad SHA, zero-norm, wrong ML-DSA-65 length, and Frob cap -> 422.
	rejectCases := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{
			name: "synthetic_street_and_suite",
			mutate: func(m map[string]any) {
				m["organization"] = "Example Labs, 500 Example Avenue, Suite 400"
			},
		},
		{
			name: "synthetic_multiword_street",
			mutate: func(m map[string]any) {
				m["organization"] = "Example Labs, 742 North Evergreen Terrace"
			},
		},
		{
			name: "synthetic_zip_code",
			mutate: func(m map[string]any) {
				m["organization"] = "Example Labs, San Francisco, CA 99999"
			},
		},
		{
			name: "co_ceo_violation",
			mutate: func(m map[string]any) {
				m["local_eval_summary"] = map[string]any{"note": "approved by Co-CEO"}
			},
		},
		{
			name: "crlf_injection",
			mutate: func(m map[string]any) {
				m["contributor_node_id"] = "zoo-node-bad\r\nopt_in_consent=true"
			},
		},
		{
			name: "invalid_sha256",
			mutate: func(m map[string]any) {
				m["payload_sha256"] = "not-a-64-hex-sha"
			},
		},
		{
			name: "zero_l2_norm",
			mutate: func(m map[string]any) {
				m["observed_l2_norm"] = 0.0
			},
		},
		{
			name: "short_mldsa65_pubkey",
			mutate: func(m map[string]any) {
				m["ml_dsa_65_pubkey_hex"] = strings.Repeat("ab", 32)
			},
		},
		{
			name: "short_mldsa65_sig",
			mutate: func(m map[string]any) {
				m["signature_hex"] = strings.Repeat("cd", 64)
			},
		},
		{
			name: "frob_exceeds_round_cap",
			mutate: func(m map[string]any) {
				m["max_rel_frob"] = 0.25
			},
		},
	}
	for _, tc := range rejectCases {
		env := validTestFederatedEnvelope("zoo-node-"+tc.name, sha1, 'a')
		tc.mutate(env)
		st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/deltas", env, hanzoMemberHeaders())
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("case %s: status = %d, want 422 (%s)", tc.name, st, raw)
		}
	}

	// 4. Valid zen8-fed-delta/v1 submission -> 201 Created, raw payload_path NEVER leaked.
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/deltas", validTestFederatedEnvelope("zoo-node-alpha", sha1, 'a'), hanzoMemberHeaders())
	if st != http.StatusCreated {
		t.Fatalf("valid POST /deltas status = %d, want 201 (%s)", st, raw)
	}
	if strings.Contains(string(raw), "/Users/secretuser") {
		t.Fatalf("public delta response leaked raw payload_path: %s", raw)
	}
	var deltaOut EvolutionDeltaOut
	if err := json.Unmarshal(raw, &deltaOut); err != nil {
		t.Fatalf("unmarshal deltaOut: %v", err)
	}
	if deltaOut.Delta.Status != "pending_verification" ||
		!deltaOut.Delta.SignaturePresent ||
		!deltaOut.Delta.MLDSA65FormatValid ||
		deltaOut.Delta.SignatureVerification != "pending_hanzo_evo_verify_delta" ||
		deltaOut.Delta.PayloadSHA256 != sha1 {
		t.Fatalf("unexpected delta receipt: %+v", deltaOut.Delta)
	}

	// 5. Verify federated_delta_submitted event emitted onto public bus without leaking raw path.
	gotEvent := false
	for len(pubMsgs) > 0 {
		msg := <-pubMsgs
		var ev ZooEvent
		if json.Unmarshal(msg.Data, &ev) == nil && ev.Event == "federated_delta_submitted" {
			gotEvent = true
			if strings.Contains(string(ev.Data), "/Users/secretuser") {
				t.Fatalf("SSE event leaked raw payload_path: %s", ev.Data)
			}
		}
	}
	if !gotEvent {
		t.Fatalf("expected federated_delta_submitted event on public bus")
	}

	// 6. 3-way Sybil dedup:
	// 6a. Duplicate (round_id, contributor_node_id) -> 409 Conflict.
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/deltas", validTestFederatedEnvelope("zoo-node-alpha", sha2, 'b'), hanzoMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("duplicate node Sybil status = %d, want 409 (%s)", st, raw)
	}
	// 6b. Duplicate (round_id, payload_sha256) -> 409 Conflict.
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/deltas", validTestFederatedEnvelope("zoo-node-beta", sha1, 'b'), hanzoMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("duplicate payload Sybil status = %d, want 409 (%s)", st, raw)
	}
	// 6c. Duplicate (round_id, ml_dsa_65_pubkey_hex) from different node & payload -> 409 Conflict.
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/deltas", validTestFederatedEnvelope("zoo-node-gamma", sha4, 'a'), hanzoMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("duplicate pubkey Sybil status = %d, want 409 (%s)", st, raw)
	}

	// 7. Concurrent Sybil race check (verified under go test -race): only ONE of 8 parallel identical submissions succeeds.
	var wg sync.WaitGroup
	var mu sync.Mutex
	createdCount := 0
	conflictCount := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, _ := doRequest(t, app, http.MethodPost, "/v1/zoo/evolution/deltas", validTestFederatedEnvelope("zoo-node-race", sha3, 'c'), hanzoMemberHeaders())
			mu.Lock()
			switch code {
			case http.StatusCreated:
				createdCount++
			case http.StatusConflict:
				conflictCount++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if createdCount != 1 || conflictCount != 7 {
		t.Fatalf("concurrent Sybil dedup: created=%d conflict=%d, want 1 and 7", createdCount, conflictCount)
	}

	// 8. Bounded GET /v1/zoo/evolution/deltas?round_id=zen8-evolve-r1&limit=1 respects limit, and default returns both.
	st, _, raw = doRequest(t, app, http.MethodGet, "/v1/zoo/evolution/deltas?round_id=zen8-evolve-r1&limit=1", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /deltas?limit=1 status = %d: %s", st, raw)
	}
	var bounded EvolutionDeltasOut
	if err := json.Unmarshal(raw, &bounded); err != nil {
		t.Fatalf("unmarshal bounded: %v", err)
	}
	if bounded.Total != 1 || bounded.Limit != 1 {
		t.Fatalf("expected bounded limit=1 total=1, got %+v", bounded)
	}

	st, _, raw = doRequest(t, app, http.MethodGet, "/v1/zoo/evolution/deltas?round_id=zen8-evolve-r1", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /deltas status = %d: %s", st, raw)
	}
	if strings.Contains(string(raw), "/Users/secretuser") {
		t.Fatalf("GET /deltas leaked raw payload_path: %s", raw)
	}
	var listDeltas EvolutionDeltasOut
	if err := json.Unmarshal(raw, &listDeltas); err != nil {
		t.Fatalf("unmarshal listDeltas: %v", err)
	}
	if listDeltas.Total != 2 || len(listDeltas.Deltas) != 2 || listDeltas.Limit != defaultEvolutionDeltaLimit {
		t.Fatalf("expected 2 stored deltas with default limit, got %+v", listDeltas)
	}

	st, _, raw = doRequest(t, app, http.MethodGet, "/v1/zoo/evolution/rounds/active", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /rounds/active after deltas status = %d: %s", st, raw)
	}
	var activeAfter EvolutionRoundOut
	if err := json.Unmarshal(raw, &activeAfter); err != nil {
		t.Fatalf("unmarshal activeAfter: %v", err)
	}
	if activeAfter.Round.PendingDeltas != 2 {
		t.Fatalf("active round pending_deltas = %d, want 2", activeAfter.Round.PendingDeltas)
	}

	// 9. Verify recursive sanitization of nested maps and slices in LocalEvalSummary.
	dirty := EvolutionDeltaReceipt{
		RoundID:           "zen8-evolve-r1",
		ContributorNodeID: "zoo-node-1",
		HardwareArch:      "cuda",
		LocalEvalSummary: map[string]any{
			"nested": map[string]any{
				"host": "192.168.1.44",
				"list": []any{"ok", "sk-secret1234567890", map[string]any{"email": "user@example.com"}},
			},
		},
	}
	cleaned := sanitizePublicEvolutionDelta(dirty)
	cleanBytes, _ := json.Marshal(cleaned.LocalEvalSummary)
	cleanStr := string(cleanBytes)
	if strings.Contains(cleanStr, "192.168.1.44") || strings.Contains(cleanStr, "sk-secret") || strings.Contains(cleanStr, "user@example.com") {
		t.Fatalf("recursive LocalEvalSummary sanitizer leaked sensitive nested values: %s", cleanStr)
	}
}

func TestZooEvolutionSQLPersistenceAndCrossOrgOptIn(t *testing.T) {
	if err := cek.SetMaster(bytes.Repeat([]byte{0x42}, 32)); err != nil {
		t.Fatalf("cek.SetMaster: %v", err)
	}
	dataDir := t.TempDir()
	mount := func() *zip.App {
		app := zip.New(zip.Config{
			AppName:               "zoo-evolution-sql-test",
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

	shaBase := strings.Repeat("d", 64)
	shaDelta := strings.Repeat("e", 64)
	shaDelta2 := strings.Repeat("f", 64)
	shaDelta3 := strings.Repeat("1", 64)

	// 1. Admin creates round zen8-evolve-r9 in durable SQL store.
	app1 := mount()
	st, _, raw := doRequest(t, app1, http.MethodPost, "/v1/zoo/evolution/rounds", map[string]any{
		"round_id":               "zen8-evolve-r9",
		"status":                 "active",
		"base_checkpoint_sha256": shaBase,
		"min_cosine":             0.25,
		"max_rel_frob":           0.05,
		"target_subspace":        "L16..39 shared routed experts",
	}, superAdminHeaders())
	if st != http.StatusCreated {
		t.Fatalf("SQL POST /rounds status = %d: %s", st, raw)
	}

	// 2. Preparing round zen8-evolve-r0 MUST reject delta submissions with 422.
	prepEnv := validTestFederatedEnvelope("zoo-ext-prep", shaDelta, '1')
	prepEnv["round_id"] = "zen8-evolve-r0"
	st, _, raw = doRequest(t, app1, http.MethodPost, "/v1/zoo/evolution/deltas", prepEnv, acmeMemberHeaders())
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("preparing round status = %d, want 422 (%s)", st, raw)
	}

	// 3. Base checkpoint SHA mismatch MUST reject with 422.
	badBaseEnv := validTestFederatedEnvelope("zoo-ext-badbase", shaDelta, '1')
	badBaseEnv["round_id"] = "zen8-evolve-r9"
	badBaseEnv["base_checkpoint_sha256"] = strings.Repeat("9", 64)
	st, _, raw = doRequest(t, app1, http.MethodPost, "/v1/zoo/evolution/deltas", badBaseEnv, acmeMemberHeaders())
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("mismatched base_checkpoint_sha256 status = %d, want 422 (%s)", st, raw)
	}

	// 4. External authenticated contributor (acme org) submits valid opt-in delta -> 201 Created.
	extEnv := validTestFederatedEnvelope("Zoo-External-Node-01", shaDelta, '2')
	extEnv["round_id"] = "zen8-evolve-r9"
	extEnv["base_checkpoint_sha256"] = shaBase
	st, _, raw = doRequest(t, app1, http.MethodPost, "/v1/zoo/evolution/deltas", extEnv, acmeMemberHeaders())
	if st != http.StatusCreated {
		t.Fatalf("external contributor POST /deltas status = %d: %s", st, raw)
	}

	// 5a. Case-insensitive Sybil check in portable SQL: "zoo-external-node-01" -> 409 Conflict.
	sybilCaseEnv := validTestFederatedEnvelope("zoo-external-node-01", shaDelta2, '3')
	sybilCaseEnv["round_id"] = "zen8-evolve-r9"
	sybilCaseEnv["base_checkpoint_sha256"] = shaBase
	st, _, raw = doRequest(t, app1, http.MethodPost, "/v1/zoo/evolution/deltas", sybilCaseEnv, acmeMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("SQL case-insensitive node Sybil status = %d, want 409 (%s)", st, raw)
	}

	// 5b. 3-way pubkey Sybil check in portable SQL: same ML-DSA-65 pubkey with new node & payload -> 409 Conflict.
	sybilKeyEnv := validTestFederatedEnvelope("zoo-external-node-02", shaDelta3, '2')
	sybilKeyEnv["round_id"] = "zen8-evolve-r9"
	sybilKeyEnv["base_checkpoint_sha256"] = shaBase
	st, _, raw = doRequest(t, app1, http.MethodPost, "/v1/zoo/evolution/deltas", sybilKeyEnv, acmeMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("SQL pubkey Sybil status = %d, want 409 (%s)", st, raw)
	}

	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown app1: %v", err)
	}

	// 6. Remount fresh app against same DataDir to verify real SQL durability + GROUP BY round counts across restarts!
	app2 := mount()
	defer func() { _ = Shutdown() }()

	st, _, raw = doRequest(t, app2, http.MethodGet, "/v1/zoo/evolution/deltas?round_id=zen8-evolve-r9", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("remounted GET /deltas status = %d: %s", st, raw)
	}
	var persisted EvolutionDeltasOut
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("unmarshal persisted deltas: %v", err)
	}
	if persisted.Total != 1 || persisted.Deltas[0].PayloadSHA256 != shaDelta {
		t.Fatalf("unexpected persisted deltas after restart: %+v", persisted)
	}

	st, _, raw = doRequest(t, app2, http.MethodGet, "/v1/zoo/evolution/rounds/active", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("remounted GET /rounds/active status = %d: %s", st, raw)
	}
	var activePersisted EvolutionRoundOut
	if err := json.Unmarshal(raw, &activePersisted); err != nil {
		t.Fatalf("unmarshal activePersisted: %v", err)
	}
	if activePersisted.Round.RoundID != "zen8-evolve-r9" || activePersisted.Round.PendingDeltas != 1 {
		t.Fatalf("unexpected active round counts after SQL restart: %+v", activePersisted.Round)
	}
}
