// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package kms

import (
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	luxlog "lux.network/log"
)

const testGCPHSMKeyName = "projects/hanzo-prod/locations/us-central1/keyRings/cloud-hsm/cryptoKeys/master-kek"

type mockGCPHSMServer struct {
	server *httptest.Server
	hsmKey []byte

	expectedToken           string
	protectionLevelOverride atomic.Value // string ("HSM" default)
	corruptDecryptCRC       atomic.Bool
	omitDecryptCRC          atomic.Bool
	unverifiedDecryptReqCRC atomic.Bool
	corruptEncryptCRC       atomic.Bool
	unverifiedEncryptReqCRC atomic.Bool
	returnShortPlaintext    atomic.Bool
	failWith500             atomic.Bool
	decryptCalls            atomic.Int32
	encryptCalls            atomic.Int32
}

func newMockGCPHSMServer(t *testing.T, expectedToken string) *mockGCPHSMServer {
	t.Helper()
	hsmKey := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, hsmKey); err != nil {
		t.Fatal(err)
	}
	m := &mockGCPHSMServer{
		hsmKey:        hsmKey,
		expectedToken: expectedToken,
	}
	m.protectionLevelOverride.Store("HSM")
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockGCPHSMServer) handle(w http.ResponseWriter, r *http.Request) {
	if m.expectedToken != "" {
		if got := r.Header.Get("Authorization"); got != "Bearer "+m.expectedToken {
			http.Error(w, `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"bad bearer"}}`, http.StatusUnauthorized)
			return
		}
	}
	if m.failWith500.Load() {
		http.Error(w, `{"error":{"code":500,"status":"INTERNAL","message":"hsm unavailable"}}`, http.StatusInternalServerError)
		return
	}

	switch r.URL.Path {
	case "/v1/" + testGCPHSMKeyName + ":encrypt":
		m.handleEncrypt(w, r)
	case "/v1/" + testGCPHSMKeyName + ":decrypt":
		m.handleDecrypt(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (m *mockGCPHSMServer) handleEncrypt(w http.ResponseWriter, r *http.Request) {
	m.encryptCalls.Add(1)
	var req gcpEncryptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	pt, err := base64.StdEncoding.DecodeString(req.Plaintext)
	if err != nil {
		http.Error(w, "bad plaintext b64", http.StatusBadRequest)
		return
	}
	if req.PlaintextCrc32c != formatCRC32C(pt) {
		http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"plaintext crc mismatch"}}`, http.StatusBadRequest)
		return
	}
	var aad []byte
	verifiedAAD := false
	if req.AdditionalAuthenticatedData != "" {
		aad, err = base64.StdEncoding.DecodeString(req.AdditionalAuthenticatedData)
		if err != nil || req.AdditionalAuthenticatedDataCrc32c != formatCRC32C(aad) {
			http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"aad crc mismatch"}}`, http.StatusBadRequest)
			return
		}
		verifiedAAD = true
	}

	block, _ := aes.NewCipher(m.hsmKey)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = io.ReadFull(rand.Reader, nonce)
	sealed := gcm.Seal(nonce, nonce, pt, aad)

	crcStr := formatCRC32C(sealed)
	if m.corruptEncryptCRC.Load() {
		crcStr = "12345"
	}

	resp := map[string]any{
		"name":                                    testGCPHSMKeyName + "/cryptoKeyVersions/1",
		"ciphertext":                              base64.StdEncoding.EncodeToString(sealed),
		"ciphertextCrc32c":                        crcStr,
		"verifiedPlaintextCrc32c":                 !m.unverifiedEncryptReqCRC.Load(),
		"verifiedAdditionalAuthenticatedDataCrc32c": verifiedAAD,
		"protectionLevel":                         m.protectionLevelOverride.Load().(string),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *mockGCPHSMServer) handleDecrypt(w http.ResponseWriter, r *http.Request) {
	m.decryptCalls.Add(1)
	var req gcpDecryptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	ct, err := base64.StdEncoding.DecodeString(req.Ciphertext)
	if err != nil {
		http.Error(w, "bad ciphertext b64", http.StatusBadRequest)
		return
	}
	if req.CiphertextCrc32c != formatCRC32C(ct) {
		http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"ciphertext crc mismatch"}}`, http.StatusBadRequest)
		return
	}
	var aad []byte
	if req.AdditionalAuthenticatedData != "" {
		aad, err = base64.StdEncoding.DecodeString(req.AdditionalAuthenticatedData)
		if err != nil || req.AdditionalAuthenticatedDataCrc32c != formatCRC32C(aad) {
			http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"aad crc mismatch"}}`, http.StatusBadRequest)
			return
		}
	}

	block, _ := aes.NewCipher(m.hsmKey)
	gcm, _ := cipher.NewGCM(block)
	if len(ct) < gcm.NonceSize() {
		http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"short ciphertext"}}`, http.StatusBadRequest)
		return
	}
	pt, err := gcm.Open(nil, ct[:gcm.NonceSize()], ct[gcm.NonceSize():], aad)
	if err != nil {
		http.Error(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"decryption failed"}}`, http.StatusBadRequest)
		return
	}
	if m.returnShortPlaintext.Load() {
		pt = pt[:16]
	}

	resp := map[string]any{
		"plaintext":                base64.StdEncoding.EncodeToString(pt),
		"verifiedCiphertextCrc32c": !m.unverifiedDecryptReqCRC.Load(),
		"usedPrimary":              true,
		"protectionLevel":          m.protectionLevelOverride.Load().(string),
	}
	if !m.omitDecryptCRC.Load() {
		crcStr := formatCRC32C(pt)
		if m.corruptDecryptCRC.Load() {
			crcStr = "99999"
		}
		resp["plaintextCrc32c"] = crcStr
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func random32(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestGCPHSMSealAndUnsealRoundtrip(t *testing.T) {
	mock := newMockGCPHSMServer(t, "tok-roundtrip")
	origKEK := random32(t)

	cfg := GCPHSMConfig{
		KeyName:            testGCPHSMKeyName,
		AAD:                "hanzo-cluster-prod-us1",
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc: func(context.Context) (string, error) {
			return "tok-roundtrip", nil
		},
	}

	ctB64, err := SealMasterKey(context.Background(), cfg, origKEK)
	if err != nil {
		t.Fatalf("SealMasterKey: %v", err)
	}
	cfg.CiphertextB64 = ctB64

	unsealed, err := UnsealMasterKey(context.Background(), cfg)
	if err != nil {
		t.Fatalf("UnsealMasterKey: %v", err)
	}
	if string(unsealed) != string(origKEK) {
		t.Fatalf("unsealed KEK mismatch")
	}

	// Wrong AAD must fail closed.
	badAADCfg := cfg
	badAADCfg.AAD = "hanzo-cluster-staging"
	if _, err := UnsealMasterKey(context.Background(), badAADCfg); err == nil {
		t.Fatal("expected AAD mismatch to fail closed")
	}

	// Non-32-byte plaintext rejected by SealMasterKey.
	if _, err := SealMasterKey(context.Background(), cfg, []byte("too-short")); !errors.Is(err, ErrGCPHSMSealFailed) {
		t.Fatalf("expected ErrGCPHSMSealFailed for short plaintext, got %v", err)
	}
}

func TestGCPHSMCRC32CTamperFailClosed(t *testing.T) {
	mock := newMockGCPHSMServer(t, "tok-crc")
	origKEK := random32(t)
	cfg := GCPHSMConfig{
		KeyName:            testGCPHSMKeyName,
		AAD:                "cluster-crc-test",
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc: func(context.Context) (string, error) {
			return "tok-crc", nil
		},
	}

	// 1. Corrupt ciphertextCrc32c on seal response -> fail closed.
	mock.corruptEncryptCRC.Store(true)
	if _, err := SealMasterKey(context.Background(), cfg, origKEK); !errors.Is(err, ErrGCPHSMCRC32CMismatch) {
		t.Fatalf("expected ErrGCPHSMCRC32CMismatch on tampered encrypt CRC, got %v", err)
	}
	mock.corruptEncryptCRC.Store(false)

	// 2. Server reports verifiedPlaintextCrc32c=false -> fail closed.
	mock.unverifiedEncryptReqCRC.Store(true)
	if _, err := SealMasterKey(context.Background(), cfg, origKEK); !errors.Is(err, ErrGCPHSMCRC32CMismatch) {
		t.Fatalf("expected ErrGCPHSMCRC32CMismatch when server did not verify request CRC, got %v", err)
	}
	mock.unverifiedEncryptReqCRC.Store(false)

	// Seal cleanly for decrypt tamper cases.
	ctB64, err := SealMasterKey(context.Background(), cfg, origKEK)
	if err != nil {
		t.Fatalf("SealMasterKey: %v", err)
	}
	cfg.CiphertextB64 = ctB64

	// 3. Tampered plaintextCrc32c on decrypt response -> fail closed.
	mock.corruptDecryptCRC.Store(true)
	if _, err := UnsealMasterKey(context.Background(), cfg); !errors.Is(err, ErrGCPHSMCRC32CMismatch) {
		t.Fatalf("expected ErrGCPHSMCRC32CMismatch on tampered decrypt CRC, got %v", err)
	}
	mock.corruptDecryptCRC.Store(false)

	// 4. Missing plaintextCrc32c on decrypt response -> fail closed.
	mock.omitDecryptCRC.Store(true)
	if _, err := UnsealMasterKey(context.Background(), cfg); !errors.Is(err, ErrGCPHSMCRC32CMismatch) {
		t.Fatalf("expected ErrGCPHSMCRC32CMismatch on missing decrypt CRC, got %v", err)
	}
	mock.omitDecryptCRC.Store(false)

	// 5. Wrong KEK length returned (16 bytes) -> fail closed.
	mock.returnShortPlaintext.Store(true)
	if _, err := UnsealMasterKey(context.Background(), cfg); !errors.Is(err, ErrGCPHSMUnsealFailed) {
		t.Fatalf("expected ErrGCPHSMUnsealFailed on 16-byte KEK, got %v", err)
	}
	mock.returnShortPlaintext.Store(false)

	// 6. Server reports verifiedCiphertextCrc32c=false -> fail closed.
	mock.unverifiedDecryptReqCRC.Store(true)
	if _, err := UnsealMasterKey(context.Background(), cfg); !errors.Is(err, ErrGCPHSMCRC32CMismatch) {
		t.Fatalf("expected ErrGCPHSMCRC32CMismatch on verifiedCiphertextCrc32c=false, got %v", err)
	}
	mock.unverifiedDecryptReqCRC.Store(false)

	// 7. Non-HSM protectionLevel (SOFTWARE) rejected on BOTH Seal and Unseal -> fail closed.
	mock.protectionLevelOverride.Store("SOFTWARE")
	if _, err := SealMasterKey(context.Background(), cfg, origKEK); !errors.Is(err, ErrGCPHSMProtectionLevel) {
		t.Fatalf("expected ErrGCPHSMProtectionLevel on SOFTWARE seal, got %v", err)
	}
	if _, err := UnsealMasterKey(context.Background(), cfg); !errors.Is(err, ErrGCPHSMProtectionLevel) {
		t.Fatalf("expected ErrGCPHSMProtectionLevel on SOFTWARE unseal, got %v", err)
	}
	mock.protectionLevelOverride.Store("HSM")

	// 8. Missing mandatory AAD rejected on BOTH Seal and Unseal -> fail closed.
	noAAD := cfg
	noAAD.AAD = ""
	if _, err := SealMasterKey(context.Background(), noAAD, origKEK); !errors.Is(err, ErrGCPHSMAADRequired) {
		t.Fatalf("expected ErrGCPHSMAADRequired on seal without AAD, got %v", err)
	}
	if _, err := UnsealMasterKey(context.Background(), noAAD); !errors.Is(err, ErrGCPHSMAADRequired) {
		t.Fatalf("expected ErrGCPHSMAADRequired on unseal without AAD, got %v", err)
	}

	// 9. Default HTTP client timeout is 10s.
	if got := (GCPHSMConfig{}).httpClient().Timeout; got != defaultGCPHTTPTimeout {
		t.Fatalf("default HTTP timeout=%s want %s", got, defaultGCPHTTPTimeout)
	}
}

func TestGCPHSMInvalidKeyNameRejected(t *testing.T) {
	badNames := []string{
		"",
		"projects/p/locations/l/keyRings/kr",
		"projects/../locations/l/keyRings/kr/cryptoKeys/ck",
		"projects/p/locations/l/keyRings/kr/cryptoKeys/foo..bar",
		"projects/p/locations/l/keyRings/kr/cryptoKeys/ck:encrypt",
		"projects/p:evil/locations/l/keyRings/kr/cryptoKeys/ck",
		"projects/p/locations/l/keyRings/kr/cryptoKeys/ck?foo=bar",
		"projects/p/locations/l/keyRings/kr/cryptoKeys/ck/cryptoKeyVersions/1",
	}
	for _, name := range badNames {
		_, err := UnsealMasterKey(context.Background(), GCPHSMConfig{
			KeyName:       name,
			AAD:           "aad",
			CiphertextB64: base64.StdEncoding.EncodeToString([]byte("cipher")),
		})
		if !errors.Is(err, ErrGCPHSMInvalidKeyName) {
			t.Errorf("keyName=%q: want ErrGCPHSMInvalidKeyName, got %v", name, err)
		}
	}
}

func TestKMSNewGCPHSMPrecedenceAndFailClosed(t *testing.T) {
	mock := newMockGCPHSMServer(t, "tok-kms-new")
	hsmKEK := random32(t)
	fallbackKEK := random32(t)
	fallbackB64 := base64.StdEncoding.EncodeToString(fallbackKEK)

	hsmCfg := GCPHSMConfig{
		KeyName:            testGCPHSMKeyName,
		AAD:                "hanzo-cloud-prod",
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc: func(context.Context) (string, error) {
			return "tok-kms-new", nil
		},
	}
	ctB64, err := SealMasterKey(context.Background(), hsmCfg, hsmKEK)
	if err != nil {
		t.Fatalf("SealMasterKey: %v", err)
	}
	hsmCfg.CiphertextB64 = ctB64

	log := luxlog.NewNoOpLogger()

	// 1. Fail-closed when HSM is configured and unreachable: MUST NOT fall back to MasterKeyB64!
	mock.failWith500.Store(true)
	c, err := New(Config{
		DataDir:      t.TempDir(),
		MasterKeyB64: fallbackB64,
		GCPHSM:       hsmCfg,
	}, log)
	if err == nil || c != nil {
		t.Fatalf("expected New to fail closed when HSM fails even with MasterKeyB64 set; got client=%v err=%v", c, err)
	}
	if !errors.Is(err, ErrGCPHSMUnsealFailed) {
		t.Fatalf("expected ErrGCPHSMUnsealFailed, got %v", err)
	}
	mock.failWith500.Store(false)

	// 2. When HSM succeeds, HSM KEK takes precedence over MasterKeyB64.
	dataDir := t.TempDir()
	cHSM, err := New(Config{
		DataDir:      dataDir,
		MasterKeyB64: fallbackB64, // must be ignored in favor of HSM KEK
		GCPHSM:       hsmCfg,
	}, log)
	if err != nil {
		t.Fatalf("New with GCPHSM: %v", err)
	}
	if !cHSM.Ready() {
		t.Fatal("expected HSM-unsealed KMS client to be Ready()")
	}
	if err := cHSM.Put("/orgs/hanzo/app", "DB_PASS", "prod", []byte("s3cr3t-hsm")); err != nil {
		t.Fatalf("Put under HSM KEK: %v", err)
	}
	got, err := cHSM.Get("/orgs/hanzo/app", "DB_PASS", "prod")
	if err != nil || string(got) != "s3cr3t-hsm" {
		t.Fatalf("Get under HSM KEK: got=%q err=%v", string(got), err)
	}
	keyBufRef := cHSM.masterKey
	_ = cHSM.Close()
	for i, b := range keyBufRef {
		if b != 0 {
			t.Fatalf("masterKey[%d] not zeroized on Close(): got 0x%x", i, b)
		}
	}
	if cHSM.Ready() {
		t.Fatal("expected Ready() == false after Close()")
	}

	// Reopen the SAME store with fallbackB64 (no HSM) — must NOT decrypt (proving HSM KEK was used).
	cWrong, err := New(Config{
		DataDir:      dataDir,
		MasterKeyB64: fallbackB64,
	}, log)
	if err != nil {
		t.Fatalf("New with fallback key: %v", err)
	}
	if _, err := cWrong.Get("/orgs/hanzo/app", "DB_PASS", "prod"); err == nil {
		t.Fatal("expected wrong fallback key to fail decrypting HSM-sealed secret")
	}
	_ = cWrong.Close()

	// Reopen the SAME store with the exact HSM KEK in MasterKeyB64 (zero-downtime equivalence).
	cPlain, err := New(Config{
		DataDir:      dataDir,
		MasterKeyB64: base64.StdEncoding.EncodeToString(hsmKEK),
	}, log)
	if err != nil {
		t.Fatalf("New with plaintext KEK: %v", err)
	}
	got2, err := cPlain.Get("/orgs/hanzo/app", "DB_PASS", "prod")
	if err != nil || string(got2) != "s3cr3t-hsm" {
		t.Fatalf("Get with matching plaintext KEK: got=%q err=%v", string(got2), err)
	}
	_ = cPlain.Close()
}

func TestGCPHSMAuthFlows(t *testing.T) {
	t.Run("WIF_external_account_with_impersonation", func(t *testing.T) {
		mockKMS := newMockGCPHSMServer(t, "impersonated-kms-token")
		var stsSeen, impSeen atomic.Bool

		authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/token":
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				if body["subject_token"] != "oidc-k8s-jwt-token" || body["audience"] != "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/k3s/providers/hanzo" {
					http.Error(w, "bad sts req", http.StatusBadRequest)
					return
				}
				stsSeen.Store(true)
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "sts-federated-token", "expires_in": 3600})
			case "/v1/projects/-/serviceAccounts/kms@hanzo.iam.gserviceaccount.com:generateAccessToken":
				if r.Header.Get("Authorization") != "Bearer sts-federated-token" {
					http.Error(w, "bad sts bearer", http.StatusUnauthorized)
					return
				}
				impSeen.Store(true)
				_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "impersonated-kms-token", "expireTime": "2099-01-01T00:00:00Z"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer authSrv.Close()

		tokenFile := filepath.Join(t.TempDir(), "oidc.json")
		if err := os.WriteFile(tokenFile, []byte(`{"id_token":"oidc-k8s-jwt-token"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		wifJSON, _ := json.Marshal(map[string]any{
			"type":                             "external_account",
			"audience":                         "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/k3s/providers/hanzo",
			"subject_token_type":               "urn:ietf:params:oauth:token-type:jwt",
			"token_url":                        authSrv.URL + "/v1/token",
			"service_account_impersonation_url": authSrv.URL + "/v1/projects/-/serviceAccounts/kms@hanzo.iam.gserviceaccount.com:generateAccessToken",
			"credential_source": map[string]any{
				"file": tokenFile,
				"format": map[string]any{
					"type":                     "json",
					"subject_token_field_name": "id_token",
				},
			},
		})

		cfg := GCPHSMConfig{
			KeyName:            testGCPHSMKeyName,
			AAD:                "hanzo-cluster-wif",
			CredentialsJSON:    wifJSON,
			Endpoint:           mockKMS.server.URL + "/v1",
			allowTestEndpoints: true,
		}
		kek := random32(t)
		ct, err := SealMasterKey(context.Background(), cfg, kek)
		if err != nil {
			t.Fatalf("WIF SealMasterKey: %v", err)
		}
		cfg.CiphertextB64 = ct
		got, err := UnsealMasterKey(context.Background(), cfg)
		if err != nil || string(got) != string(kek) {
			t.Fatalf("WIF UnsealMasterKey failed: err=%v", err)
		}
		if !stsSeen.Load() || !impSeen.Load() {
			t.Fatalf("expected both STS and impersonation calls; sts=%v imp=%v", stsSeen.Load(), impSeen.Load())
		}
	})

	t.Run("ServiceAccount_RS256_JWT", func(t *testing.T) {
		mockKMS := newMockGCPHSMServer(t, "sa-jwt-access-token")
		rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(rsaKey)
		if err != nil {
			t.Fatal(err)
		}
		privPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})

		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			assertion := r.FormValue("assertion")
			parts := strings.Split(assertion, ".")
			if len(parts) != 3 {
				http.Error(w, "bad jwt", http.StatusBadRequest)
				return
			}
			sig, err := base64.RawURLEncoding.DecodeString(parts[2])
			if err != nil {
				http.Error(w, "bad sig b64", http.StatusBadRequest)
				return
			}
			digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			if err := rsa.VerifyPKCS1v15(&rsaKey.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
				http.Error(w, "invalid RS256 signature", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "sa-jwt-access-token", "expires_in": 3600})
		}))
		defer oauthSrv.Close()

		saJSON, _ := json.Marshal(map[string]any{
			"type":         "service_account",
			"client_email": "kms-unseal@hanzo-prod.iam.gserviceaccount.com",
			"private_key":  string(privPEM),
			"token_uri":    oauthSrv.URL,
		})

		cfg := GCPHSMConfig{
			KeyName:            testGCPHSMKeyName,
			AAD:                "hanzo-cluster-sa",
			CredentialsJSON:    saJSON,
			Endpoint:           mockKMS.server.URL + "/v1",
			allowTestEndpoints: true,
		}
		kek := random32(t)
		ct, err := SealMasterKey(context.Background(), cfg, kek)
		if err != nil {
			t.Fatalf("SA SealMasterKey: %v", err)
		}
		cfg.CiphertextB64 = ct
		got, err := UnsealMasterKey(context.Background(), cfg)
		if err != nil || string(got) != string(kek) {
			t.Fatalf("SA UnsealMasterKey failed: err=%v", err)
		}
	})

	t.Run("GCE_metadata_fallback", func(t *testing.T) {
		mockKMS := newMockGCPHSMServer(t, "gce-meta-token")
		metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Metadata-Flavor") != "Google" {
				http.Error(w, "missing Metadata-Flavor", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "gce-meta-token", "expires_in": 1800})
		}))
		defer metaSrv.Close()

		cfg := GCPHSMConfig{
			KeyName:            testGCPHSMKeyName,
			AAD:                "hanzo-cluster-gce",
			Endpoint:           mockKMS.server.URL + "/v1",
			MetadataURL:        metaSrv.URL,
			allowTestEndpoints: true,
		}
		kek := random32(t)
		ct, err := SealMasterKey(context.Background(), cfg, kek)
		if err != nil {
			t.Fatalf("GCE metadata SealMasterKey: %v", err)
		}
		cfg.CiphertextB64 = ct
		got, err := UnsealMasterKey(context.Background(), cfg)
		if err != nil || string(got) != string(kek) {
			t.Fatalf("GCE metadata UnsealMasterKey failed: err=%v", err)
		}
	})
}

func TestGCPHSMSSRFAndRedirectDefense(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "oidc.jwt")
	if err := os.WriteFile(tokenFile, []byte("jwt-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Strict Google HTTPS host allowlist blocks arbitrary hosts, HTTP downgrade,
	// userinfo smuggling, suffix spoofing, and non-443 ports.
	blockedURLs := []struct {
		name  string
		raw   string
		match func(string) bool
	}{
		{"http downgrade", "http://sts.googleapis.com/v1/token", isGCPSTSHost},
		{"userinfo smuggling", "https://sts.googleapis.com@evil.com/v1/token", isGCPSTSHost},
		{"evil host", "https://evil.example.com/v1/token", isGCPSTSHost},
		{"suffix spoof", "https://evil-sts.googleapis.com/v1/token", isGCPSTSHost},
		{"non-443 port", "https://sts.googleapis.com:8443/v1/token", isGCPSTSHost},
		{"trailing dot", "https://sts.googleapis.com./v1/token", isGCPSTSHost},
		{"bad imp host", "https://evil.iamcredentials.googleapis.com/v1/x", isGCPIAMCredentialsHost},
		{"bad oauth host", "https://evil.oauth2.googleapis.com/token", isGCPOAuth2Host},
		{"bad kms host", "https://127.0.0.1:8080/v1", isGCPKMSHost},
	}
	for _, tc := range blockedURLs {
		if _, err := validateGoogleHTTPSURL(tc.raw, false, tc.match); !errors.Is(err, ErrGCPHSMBlockedURL) {
			t.Errorf("%s (%q): expected ErrGCPHSMBlockedURL, got %v", tc.name, tc.raw, err)
		}
	}

	// Legitimate Google hosts pass allowlist.
	allowedURLs := []struct {
		raw   string
		match func(string) bool
	}{
		{"https://sts.googleapis.com/v1/token", isGCPSTSHost},
		{"https://us-central1.sts.googleapis.com/v1/token", isGCPSTSHost},
		{"https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/a@b:generateAccessToken", isGCPIAMCredentialsHost},
		{"https://oauth2.googleapis.com/token", isGCPOAuth2Host},
		{"https://cloudkms.googleapis.com/v1", isGCPKMSHost},
		{"https://us-central1.cloudkms.googleapis.com/v1", isGCPKMSHost},
	}
	for _, tc := range allowedURLs {
		if _, err := validateGoogleHTTPSURL(tc.raw, false, tc.match); err != nil {
			t.Errorf("valid URL %q rejected: %v", tc.raw, err)
		}
	}

	// 2. credential_source.url in WIF is strictly forbidden (even with allowTestEndpoints=true).
	wifWithURL, _ := json.Marshal(map[string]any{
		"type":     "external_account",
		"audience": "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/k",
		"credential_source": map[string]any{
			"url": "http://169.254.169.254/latest/meta-data/",
		},
	})
	if _, err := UnsealMasterKey(context.Background(), GCPHSMConfig{
		KeyName:            testGCPHSMKeyName,
		AAD:                "cluster-ssrf",
		CiphertextB64:      base64.StdEncoding.EncodeToString([]byte("ct")),
		CredentialsJSON:    wifWithURL,
		allowTestEndpoints: true,
	}); !errors.Is(err, ErrGCPHSMBlockedURL) {
		t.Fatalf("expected ErrGCPHSMBlockedURL for credential_source.url, got %v", err)
	}

	// 3. Production default (allowTestEndpoints=false) blocks non-Google token_url in WIF JSON.
	wifEvilSTS, _ := json.Marshal(map[string]any{
		"type":      "external_account",
		"audience":  "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/k",
		"token_url": "https://attacker.example/v1/token",
		"credential_source": map[string]any{
			"file": tokenFile,
		},
	})
	if _, err := UnsealMasterKey(context.Background(), GCPHSMConfig{
		KeyName:         testGCPHSMKeyName,
		AAD:             "cluster-ssrf",
		CiphertextB64:   base64.StdEncoding.EncodeToString([]byte("ct")),
		CredentialsJSON: wifEvilSTS,
	}); !errors.Is(err, ErrGCPHSMBlockedURL) {
		t.Fatalf("expected ErrGCPHSMBlockedURL for non-Google token_url, got %v", err)
	}

	// 4. HTTP redirects are NEVER followed on KMS or auth calls.
	var redirectTargetHit atomic.Bool
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirSrv.Close()

	_, err := UnsealMasterKey(context.Background(), GCPHSMConfig{
		KeyName:            testGCPHSMKeyName,
		AAD:                "cluster-redir",
		CiphertextB64:      base64.StdEncoding.EncodeToString([]byte("ct")),
		Endpoint:           redirSrv.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc:          func(context.Context) (string, error) { return "secret-bearer", nil },
	})
	if err == nil {
		t.Fatal("expected HTTP 302 redirect to fail closed")
	}
	if redirectTargetHit.Load() {
		t.Fatal("HTTP redirect was followed — bearer token leaked to redirect target!")
	}
}
