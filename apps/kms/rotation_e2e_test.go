// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package kms

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	luxlog "lux.network/log"
)

// rotE2EVersionedGCPHSM models real Google Cloud KMS symmetric key version
// rotation: :encrypt seals with the current primary version (embedding version
// ID in the ciphertext envelope); :decrypt inspects the version ID and fails
// closed if that version is revoked/disabled or if AAD does not match.
type rotE2EVersionedGCPHSM struct {
	server        *httptest.Server
	keyName       string
	expectedToken string

	mu       sync.RWMutex
	primary  uint32
	versions map[uint32][]byte // version -> 32-byte HSM KEK
	revoked  map[uint32]bool
}

func newRotE2EVersionedGCPHSM(t *testing.T, keyName, expectedToken string) *rotE2EVersionedGCPHSM {
	t.Helper()
	m := &rotE2EVersionedGCPHSM{
		keyName:       keyName,
		expectedToken: expectedToken,
		primary:       1,
		versions:      map[uint32][]byte{1: random32(t)},
		revoked:       map[uint32]bool{},
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *rotE2EVersionedGCPHSM) rotatePrimary(t *testing.T) uint32 {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.primary + 1
	m.versions[next] = random32(t)
	m.primary = next
	return next
}

func (m *rotE2EVersionedGCPHSM) revokeVersion(ver uint32) {
	m.mu.Lock()
	m.revoked[ver] = true
	m.mu.Unlock()
}

func (m *rotE2EVersionedGCPHSM) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+m.expectedToken {
		http.Error(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`, http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/v1/" + m.keyName + ":encrypt":
		m.handleEncrypt(w, r)
	case "/v1/" + m.keyName + ":decrypt":
		m.handleDecrypt(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (m *rotE2EVersionedGCPHSM) handleEncrypt(w http.ResponseWriter, r *http.Request) {
	var req gcpEncryptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	pt, err := base64.StdEncoding.DecodeString(req.Plaintext)
	if err != nil || req.PlaintextCrc32c != formatCRC32C(pt) {
		http.Error(w, "bad plaintext or crc", http.StatusBadRequest)
		return
	}
	aad, err := base64.StdEncoding.DecodeString(req.AdditionalAuthenticatedData)
	if err != nil || len(aad) == 0 || req.AdditionalAuthenticatedDataCrc32c != formatCRC32C(aad) {
		http.Error(w, "bad aad or crc", http.StatusBadRequest)
		return
	}

	m.mu.RLock()
	ver := m.primary
	kek := append([]byte(nil), m.versions[ver]...)
	m.mu.RUnlock()

	block, _ := aes.NewCipher(kek)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = io.ReadFull(rand.Reader, nonce)
	sealed := gcm.Seal(nonce, nonce, pt, aad)

	// Prefix ciphertext with big-endian 4-byte CryptoKeyVersion ID.
	wire := make([]byte, 4+len(sealed))
	binary.BigEndian.PutUint32(wire[:4], ver)
	copy(wire[4:], sealed)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"name":                                    fmt.Sprintf("%s/cryptoKeyVersions/%d", m.keyName, ver),
		"ciphertext":                              base64.StdEncoding.EncodeToString(wire),
		"ciphertextCrc32c":                        formatCRC32C(wire),
		"verifiedPlaintextCrc32c":                 true,
		"verifiedAdditionalAuthenticatedDataCrc32c": true,
		"protectionLevel":                         "HSM",
	})
}

func (m *rotE2EVersionedGCPHSM) handleDecrypt(w http.ResponseWriter, r *http.Request) {
	var req gcpDecryptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	wire, err := base64.StdEncoding.DecodeString(req.Ciphertext)
	if err != nil || len(wire) < 4 || req.CiphertextCrc32c != formatCRC32C(wire) {
		http.Error(w, "bad ciphertext or crc", http.StatusBadRequest)
		return
	}
	aad, err := base64.StdEncoding.DecodeString(req.AdditionalAuthenticatedData)
	if err != nil || len(aad) == 0 || req.AdditionalAuthenticatedDataCrc32c != formatCRC32C(aad) {
		http.Error(w, "bad aad or crc", http.StatusBadRequest)
		return
	}

	ver := binary.BigEndian.Uint32(wire[:4])
	sealed := wire[4:]

	m.mu.RLock()
	kek, exists := m.versions[ver]
	isRevoked := m.revoked[ver]
	usedPrimary := ver == m.primary
	m.mu.RUnlock()

	if !exists || isRevoked {
		http.Error(w, `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"CryptoKeyVersion disabled or destroyed"}}`, http.StatusBadRequest)
		return
	}

	block, _ := aes.NewCipher(kek)
	gcm, _ := cipher.NewGCM(block)
	if len(sealed) < gcm.NonceSize() {
		http.Error(w, "short ciphertext", http.StatusBadRequest)
		return
	}
	pt, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], aad)
	if err != nil {
		http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"decryption failed (tampered AAD or ciphertext)"}}`, http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"plaintext":                base64.StdEncoding.EncodeToString(pt),
		"plaintextCrc32c":          formatCRC32C(pt),
		"verifiedCiphertextCrc32c": true,
		"usedPrimary":              usedPrimary,
		"protectionLevel":          "HSM",
	})
}

// ---------------------------------------------------------------------------
// Test 7: KMS Plaintext MasterKeyB64 -> GCP Cloud HSM Auto-Unseal -> KEK v1->v2 Rotation
// ---------------------------------------------------------------------------

func TestE2E_KMS_PlaintextToGCPHSMUnsealAndKeyRotation(t *testing.T) {
	ctx := context.Background()
	log := luxlog.NewNoOpLogger()
	dataDir := t.TempDir()

	const (
		hsmKeyName = "projects/hanzo-prod/locations/us-central1/keyRings/cloud-hsm/cryptoKeys/kms-master-kek"
		hsmToken   = "kms-rot-e2e-token"
		hsmAAD     = "hanzo:prod:hanzo-kms:cloud:master-kek"
		secretRef1 = "/orgs/hanzo/billing/STRIPE_SECRET_KEY@prod"
		secretRef2 = "/orgs/hanzo/ai/OPENAI_API_KEY@prod"
	)
	secretVal1 := []byte("sk_live_hanzo_e2e_rotation_secret_001")
	secretVal2 := []byte("sk-proj-hanzo_e2e_hsm_v1_secret_002")

	// ── Step 1: Legacy plaintext MasterKeyB64 -> store & seal org secret ────
	masterKey := random32(t)
	masterKeyB64 := base64.StdEncoding.EncodeToString(masterKey)

	legacyClient, err := New(Config{
		DataDir:      dataDir,
		MasterKeyB64: masterKeyB64,
	}, log)
	if err != nil {
		t.Fatalf("Step 1 New(legacy MasterKeyB64): %v", err)
	}
	if err := legacyClient.PutSecret(ctx, secretRef1, secretVal1); err != nil {
		t.Fatalf("Step 1 PutSecret: %v", err)
	}
	got1, err := legacyClient.GetSecret(ctx, secretRef1)
	if err != nil || !bytes.Equal(got1, secretVal1) {
		t.Fatalf("Step 1 GetSecret: got=%q err=%v", string(got1), err)
	}
	if err := legacyClient.Close(); err != nil {
		t.Fatalf("Step 1 Close: %v", err)
	}

	// ── Step 2: Seal exact 32-byte masterKey into mock Google Cloud HSM KEK v1
	//            and reopen kms.Client using ONLY Config.GCPHSM (empty MasterKeyB64) ──
	mockHSM := newRotE2EVersionedGCPHSM(t, hsmKeyName, hsmToken)
	baseHSMCfg := GCPHSMConfig{
		KeyName:            hsmKeyName,
		AAD:                hsmAAD,
		Endpoint:           mockHSM.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc: func(context.Context) (string, error) {
			return hsmToken, nil
		},
	}

	ctV1, err := SealMasterKey(ctx, baseHSMCfg, masterKey)
	if err != nil {
		t.Fatalf("Step 2 SealMasterKey (KEK v1): %v", err)
	}
	hsmCfgV1 := baseHSMCfg
	hsmCfgV1.CiphertextB64 = ctV1

	hsmClientV1, err := New(Config{
		DataDir:      dataDir,
		MasterKeyB64: "", // strictly empty — HSM auto-unseal ONLY!
		GCPHSM:       hsmCfgV1,
	}, log)
	if err != nil {
		t.Fatalf("Step 2 New(GCPHSM KEK v1, empty MasterKeyB64): %v", err)
	}
	if !hsmClientV1.Ready() {
		t.Fatal("Step 2 expected HSM-unsealed kms.Client to be Ready()")
	}

	// Existing org secret sealed under legacy MasterKeyB64 decrypts byte-for-byte!
	gotFromHSMV1, err := hsmClientV1.GetSecret(ctx, secretRef1)
	if err != nil || !bytes.Equal(gotFromHSMV1, secretVal1) {
		t.Fatalf("Step 2 GetSecret(existing org secret): got=%q err=%v", string(gotFromHSMV1), err)
	}

	// Write a second org secret while running under HSM KEK v1.
	if err := hsmClientV1.PutSecret(ctx, secretRef2, secretVal2); err != nil {
		t.Fatalf("Step 2 PutSecret(secret2): %v", err)
	}
	if err := hsmClientV1.Close(); err != nil {
		t.Fatalf("Step 2 Close: %v", err)
	}

	// ── Step 3: Rotate HSM KEK v1 -> KEK v2 (re-wrap same 32-byte masterKey) ──
	if ver := mockHSM.rotatePrimary(t); ver != 2 {
		t.Fatalf("expected primary KEK version 2, got %d", ver)
	}

	// Unseal under v1, re-wrap under primary KEK v2, then revoke KEK v1!
	unwrappedForRot, err := UnsealMasterKey(ctx, hsmCfgV1)
	if err != nil {
		t.Fatalf("Step 3 UnsealMasterKey(KEK v1): %v", err)
	}
	if !bytes.Equal(unwrappedForRot, masterKey) {
		t.Fatal("Step 3 unwrapped master key mismatch before KEK v2 re-wrap")
	}
	ctV2, err := SealMasterKey(ctx, baseHSMCfg, unwrappedForRot)
	zeroBytes(unwrappedForRot)
	if err != nil {
		t.Fatalf("Step 3 SealMasterKey(KEK v2): %v", err)
	}
	if ctV2 == ctV1 {
		t.Fatal("Step 3 expected distinct KEK v2 ciphertext")
	}

	// Revoke KEK v1 on Cloud HSM!
	mockHSM.revokeVersion(1)

	hsmCfgV2 := baseHSMCfg
	hsmCfgV2.CiphertextB64 = ctV2

	hsmClientV2, err := New(Config{
		DataDir:      dataDir,
		MasterKeyB64: "",
		GCPHSM:       hsmCfgV2,
	}, log)
	if err != nil {
		t.Fatalf("Step 3 New(GCPHSM KEK v2): %v", err)
	}
	defer hsmClientV2.Close()

	// Both org secrets (from legacy phase and KEK v1 phase) decrypt byte-for-byte!
	got1V2, err := hsmClientV2.GetSecret(ctx, secretRef1)
	if err != nil || !bytes.Equal(got1V2, secretVal1) {
		t.Fatalf("Step 3 GetSecret(secret1 under KEK v2): got=%q err=%v", string(got1V2), err)
	}
	got2V2, err := hsmClientV2.GetSecret(ctx, secretRef2)
	if err != nil || !bytes.Equal(got2V2, secretVal2) {
		t.Fatalf("Step 3 GetSecret(secret2 under KEK v2): got=%q err=%v", string(got2V2), err)
	}

	// ── Step 4: Fail-closed checks (tampered AAD & revoked KEK v1) ──────────
	tamperedAADCfg := hsmCfgV2
	tamperedAADCfg.AAD = "hanzo:staging:hanzo-kms:cloud:master-kek"
	if c, err := New(Config{DataDir: dataDir, GCPHSM: tamperedAADCfg}, log); err == nil || c != nil {
		if c != nil {
			_ = c.Close()
		}
		t.Fatal("Step 4 FAIL-OPEN: tampered AAD succeeded in opening kms.Client")
	} else if !errors.Is(err, ErrGCPHSMUnsealFailed) {
		t.Fatalf("Step 4 tampered AAD: want ErrGCPHSMUnsealFailed, got %v", err)
	}

	// Old ciphertext wrapped under revoked KEK v1 MUST FAIL CLOSED!
	if c, err := New(Config{DataDir: dataDir, GCPHSM: hsmCfgV1}, log); err == nil || c != nil {
		if c != nil {
			_ = c.Close()
		}
		t.Fatal("Step 4 FAIL-OPEN: revoked KEK v1 ciphertext succeeded in opening kms.Client")
	} else if !errors.Is(err, ErrGCPHSMUnsealFailed) {
		t.Fatalf("Step 4 revoked KEK v1: want ErrGCPHSMUnsealFailed, got %v", err)
	}
}
