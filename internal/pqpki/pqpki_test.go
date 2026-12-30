// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package pqpki

import (
	"bytes"
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testRootKeyVersion = "projects/hanzo-prod/locations/global/keyRings/pqpki-root/cryptoKeys/root-mldsa65/cryptoKeyVersions/1"

type mockPQRootKMS struct {
	server *httptest.Server
	priv   *mldsa.PrivateKey // simulates Cloud KMS hardware-held key (never exported)

	algorithmOverride       atomic.Value // string
	protectionLevelOverride atomic.Value // string
	nameOverride            atomic.Value // string
	usePEMFallbackMode      atomic.Bool  // returns 400 on ?publicKeyFormat=NIST_PQC, serves PEM on bare /publicKey
	useSPKIPublicKeyData    atomic.Bool  // serves SPKI DER in publicKey.data instead of raw FIPS 204 bytes
	sawNISTPQCQuery         atomic.Bool
	corruptPubKeyCRC        atomic.Bool
	corruptSigCRC           atomic.Bool
	corruptSigBytes         atomic.Bool
	unverifiedDataCRC       atomic.Bool
	signCalls               atomic.Int32
	pubKeyCalls             atomic.Int32
}

func newMockPQRootKMS(t *testing.T) *mockPQRootKMS {
	t.Helper()
	priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey: %v", err)
	}
	m := &mockPQRootKMS{priv: priv}
	m.algorithmOverride.Store(gcpAlgPQSignMLDSA65)
	m.protectionLevelOverride.Store("HSM")
	m.nameOverride.Store(testRootKeyVersion)
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockPQRootKMS) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-pqpki-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/" + testRootKeyVersion + "/publicKey":
		m.handleGetPublicKey(w, r)
	case "/v1/" + testRootKeyVersion + ":asymmetricSign":
		m.handleAsymmetricSign(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (m *mockPQRootKMS) handleGetPublicKey(w http.ResponseWriter, r *http.Request) {
	m.pubKeyCalls.Add(1)
	format := r.URL.Query().Get("publicKeyFormat")
	if format == "NIST_PQC" {
		m.sawNISTPQCQuery.Store(true)
	}

	alg := m.algorithmOverride.Load().(string)
	protLevel := m.protectionLevelOverride.Load().(string)
	respName := m.nameOverride.Load().(string)

	// Simulate legacy PEM-only proxy: returns 400 on ?publicKeyFormat=NIST_PQC,
	// then serves PEM SPKI on bare /publicKey fallback.
	if m.usePEMFallbackMode.Load() {
		if format == "NIST_PQC" {
			http.Error(w, `{"error":{"code":400,"message":"unsupported publicKeyFormat"}}`, http.StatusBadRequest)
			return
		}
		spkiDER, err := x509.MarshalPKIXPublicKey(m.priv.PublicKey())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spkiDER}))
		crcStr := formatCRC32C([]byte(pemStr))
		if m.corruptPubKeyCRC.Load() {
			crcStr = "777"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":            respName,
			"pem":             pemStr,
			"pemCrc32c":       crcStr,
			"algorithm":       alg,
			"protectionLevel": protLevel,
		})
		return
	}

	// Real Google Cloud KMS PQ_SIGN_ML_DSA_65 behavior: requires ?publicKeyFormat=NIST_PQC
	// and returns ChecksummedData {data, crc32cChecksum}.
	if format != "NIST_PQC" {
		http.Error(w, `{"error":{"code":400,"message":"publicKeyFormat=NIST_PQC required for PQC keys"}}`, http.StatusBadRequest)
		return
	}
	pubBytes := m.priv.PublicKey().Bytes()
	if m.useSPKIPublicKeyData.Load() {
		var err error
		pubBytes, err = x509.MarshalPKIXPublicKey(m.priv.PublicKey())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	crcStr := formatCRC32C(pubBytes)
	if m.corruptPubKeyCRC.Load() {
		crcStr = "777"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"name":            respName,
		"algorithm":       alg,
		"protectionLevel": protLevel,
		"publicKey": map[string]any{
			"data":           base64.StdEncoding.EncodeToString(pubBytes),
			"crc32cChecksum": crcStr,
		},
	})
}

func (m *mockPQRootKMS) handleAsymmetricSign(w http.ResponseWriter, r *http.Request) {
	m.signCalls.Add(1)
	var req gcpAsymmetricSignRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	data, err := base64.StdEncoding.DecodeString(req.Data)
	if err != nil {
		http.Error(w, "bad data b64", http.StatusBadRequest)
		return
	}
	if req.DataCrc32c != formatCRC32C(data) {
		http.Error(w, "data crc32c mismatch", http.StatusBadRequest)
		return
	}
	sig, err := m.priv.Sign(rand.Reader, data, crypto.Hash(0))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if m.corruptSigBytes.Load() {
		sig[0] ^= 0xff
	}
	crcStr := formatCRC32C(sig)
	if m.corruptSigCRC.Load() {
		crcStr = "424242"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"name":               m.nameOverride.Load().(string),
		"signature":          base64.StdEncoding.EncodeToString(sig),
		"signatureCrc32c":    crcStr,
		"verifiedDataCrc32c": !m.unverifiedDataCRC.Load(),
		"protectionLevel":    m.protectionLevelOverride.Load().(string),
	})
}

func newTestRootSigner(t *testing.T, mock *mockPQRootKMS) *GCPRootSigner {
	t.Helper()
	signer, err := NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   testRootKeyVersion,
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc: func(context.Context) (string, error) {
			return "test-pqpki-token", nil
		},
	})
	if err != nil {
		t.Fatalf("NewGCPRootSigner: %v", err)
	}
	return signer
}

func randomKEK(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestFullThreeTierPurePQCeremonyAndVerify(t *testing.T) {
	mock := newMockPQRootKMS(t)
	rootSigner := newTestRootSigner(t, mock)
	now := time.Now().UTC().Truncate(time.Second)

	// Tier 0: Root CA cert minted directly via Cloud KMS PQ_SIGN_ML_DSA_65 crypto.Signer.
	rootCert, rootPEM, err := MintRootCertificate(rootSigner, RootCertConfig{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("MintRootCertificate: %v", err)
	}
	if len(rootPEM) == 0 || !rootCert.IsCA || rootCert.MaxPathLen != 1 || rootCert.MaxPathLenZero {
		t.Fatalf("unexpected root constraints: isCA=%v maxPathLen=%d zero=%v", rootCert.IsCA, rootCert.MaxPathLen, rootCert.MaxPathLenZero)
	}
	if rootCert.Subject.CommonName != DefaultRootCN {
		t.Fatalf("root CN=%q want %q", rootCert.Subject.CommonName, DefaultRootCN)
	}
	if rootCert.SignatureAlgorithm != x509.MLDSA65 {
		t.Fatalf("root sig alg=%v want MLDSA65", rootCert.SignatureAlgorithm)
	}

	// Tier 1: Intermediate CA generated, signed by Tier 0, sealed under HSM KEK, persisted JSON, reopened into RAM.
	kek := randomKEK(t)
	liveCA, sealed, err := GenerateAndSealIntermediate(rootSigner, rootCert, kek, IntermediateCertConfig{
		Validity: 60 * 24 * time.Hour,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("GenerateAndSealIntermediate: %v", err)
	}
	_ = liveCA.Close()

	// Exactly 2 Cloud KMS AsymmetricSign calls: Root self-sign + Intermediate sign.
	if got := mock.signCalls.Load(); got != 2 {
		t.Fatalf("expected 2 Cloud KMS AsymmetricSign calls, got %d", got)
	}

	// Round-trip sealed envelope through JSON (simulating encrypted persistence/restart).
	rawSealed, err := json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded SealedIntermediate
	if err := json.Unmarshal(rawSealed, &reloaded); err != nil {
		t.Fatal(err)
	}

	interCA, err := OpenIntermediateCA(kek, &reloaded, rootCert)
	if err != nil {
		t.Fatalf("OpenIntermediateCA: %v", err)
	}
	defer interCA.Close()

	interCert := interCA.Certificate()
	if !interCert.IsCA || !interCert.MaxPathLenZero || interCert.MaxPathLen != 0 {
		t.Fatalf("unexpected intermediate constraints: isCA=%v maxPathLen=%d zero=%v", interCert.IsCA, interCert.MaxPathLen, interCert.MaxPathLenZero)
	}
	if interCert.Subject.CommonName != DefaultIntermediateCN {
		t.Fatalf("intermediate CN=%q want %q", interCert.Subject.CommonName, DefaultIntermediateCN)
	}

	// Tier 2: Issue short-lived 24h workload leaf for kms in namespace hanzo.
	issuer, err := NewIssuer(interCA, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewIssuer: %v", err)
	}
	leaf, err := issuer.IssueLeaf(WorkloadRequest{
		Service:       "kms",
		Namespace:     "hanzo",
		ExtraDNSNames: []string{"kms-0.kms.hanzo.svc.cluster.local"},
		TransitionSAN: TransitionSANHanzoPQZAP,
	})
	if err != nil {
		t.Fatalf("IssueLeaf: %v", err)
	}
	if leaf.Cert.IsCA {
		t.Fatal("leaf cert must have IsCA=false")
	}
	if leaf.SPIFFEID != "spiffe://hanzo.internal/ns/hanzo/sa/kms" {
		t.Fatalf("SPIFFEID=%q", leaf.SPIFFEID)
	}
	if len(leaf.Cert.URIs) != 1 || leaf.Cert.URIs[0].String() != "spiffe://hanzo.internal/ns/hanzo/sa/kms" {
		t.Fatalf("leaf URIs=%v", leaf.Cert.URIs)
	}
	for _, wantDNS := range []string{"kms.zt", "kms.hanzo.svc.cluster.local", "kms-0.kms.hanzo.svc.cluster.local", TransitionSANHanzoPQZAP} {
		if !slices.Contains(leaf.Cert.DNSNames, wantDNS) {
			t.Fatalf("missing DNS SAN %q in %v", wantDNS, leaf.Cert.DNSNames)
		}
	}
	if ttl := leaf.Cert.NotAfter.Sub(now); ttl != DefaultLeafTTL {
		t.Fatalf("leaf TTL=%s want %s", ttl, DefaultLeafTTL)
	}
	// Tier 2 leaf issuance must NOT touch Cloud KMS Root!
	if got := mock.signCalls.Load(); got != 2 {
		t.Fatalf("Tier 2 issuance must not call Tier 0 Cloud KMS; signCalls=%d", got)
	}

	// Real Go 1.27.5 x509.CertPool + leaf.Verify(...) full 3-tier verification!
	for _, dns := range []string{"kms.zt", "kms.hanzo.svc.cluster.local", "kms-0.kms.hanzo.svc.cluster.local", TransitionSANHanzoPQZAP} {
		chains, err := VerifyChain(leaf.Cert, []*x509.Certificate{interCert}, rootCert, dns, now.Add(time.Hour))
		if err != nil {
			t.Fatalf("VerifyChain(%q) failed: %v", dns, err)
		}
		if len(chains) == 0 || len(chains[0]) != 3 {
			t.Fatalf("expected 3-tier chain [Leaf, Intermediate, Root], got %d certs", len(chains[0]))
		}
		if !chains[0][0].Equal(leaf.Cert) || !chains[0][1].Equal(interCert) || !chains[0][2].Equal(rootCert) {
			t.Fatalf("verified chain order mismatch")
		}
	}

	// Wrong DNS name must fail x509 verification.
	if _, err := VerifyChain(leaf.Cert, []*x509.Certificate{interCert}, rootCert, "iam.zt", now.Add(time.Hour)); err == nil {
		t.Fatal("expected VerifyChain to reject mismatched DNS name iam.zt")
	}
}

func TestIntermediateSealAADTamperAndCloseZeroize(t *testing.T) {
	mock := newMockPQRootKMS(t)
	rootSigner := newTestRootSigner(t, mock)
	rootCert, _, err := MintRootCertificate(rootSigner, RootCertConfig{})
	if err != nil {
		t.Fatal(err)
	}
	kek := randomKEK(t)
	ca, sealed, err := GenerateAndSealIntermediate(rootSigner, rootCert, kek, IntermediateCertConfig{})
	if err != nil {
		t.Fatal(err)
	}

	// Wrong KEK fails closed.
	if _, err := OpenIntermediateCA(randomKEK(t), sealed, rootCert); !errors.Is(err, ErrIntermediateTampered) {
		t.Fatalf("expected ErrIntermediateTampered with wrong KEK, got %v", err)
	}

	// Tampered serial_hex fails closed.
	tamperedSerial := *sealed
	tamperedSerial.SerialHex = "deadbeef"
	if _, err := OpenIntermediateCA(kek, &tamperedSerial, rootCert); !errors.Is(err, ErrIntermediateTampered) {
		t.Fatalf("expected ErrIntermediateTampered on tampered serial, got %v", err)
	}

	// Tampered not_after fails closed.
	tamperedTime := *sealed
	tamperedTime.NotAfter = time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339Nano)
	if _, err := OpenIntermediateCA(kek, &tamperedTime, rootCert); !errors.Is(err, ErrIntermediateTampered) {
		t.Fatalf("expected ErrIntermediateTampered on tampered not_after, got %v", err)
	}

	// Tampered ciphertext bit fails AES-GCM auth tag.
	ctBytes, _ := base64.StdEncoding.DecodeString(sealed.CiphertextB64)
	ctBytes[0] ^= 0x01
	tamperedCT := *sealed
	tamperedCT.CiphertextB64 = base64.StdEncoding.EncodeToString(ctBytes)
	if _, err := OpenIntermediateCA(kek, &tamperedCT, rootCert); !errors.Is(err, ErrIntermediateTampered) {
		t.Fatalf("expected ErrIntermediateTampered on tampered ciphertext, got %v", err)
	}

	// Close zeroizes buffers and causes Issuer.IssueLeaf to fail closed.
	seedRef := ca.seedBuf
	if err := ca.Close(); err != nil {
		t.Fatal(err)
	}
	for i, b := range seedRef {
		if b != 0 {
			t.Fatalf("seedBuf[%d] not zeroized after Close(): got 0x%x", i, b)
		}
	}
	if !ca.Closed() {
		t.Fatal("expected ca.Closed() == true")
	}
	issuer, err := NewIssuer(ca)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.IssueLeaf(WorkloadRequest{Service: "kms", Namespace: "hanzo"}); !errors.Is(err, ErrIntermediateClosed) {
		t.Fatalf("expected ErrIntermediateClosed after Close(), got %v", err)
	}
}

func TestWildcardCrossServiceAndTTLGuards(t *testing.T) {
	mock := newMockPQRootKMS(t)
	rootSigner := newTestRootSigner(t, mock)
	rootCert, _, err := MintRootCertificate(rootSigner, RootCertConfig{})
	if err != nil {
		t.Fatal(err)
	}
	kek := randomKEK(t)

	// Intermediate CA TTL outside [30d, 90d] rejected.
	if _, _, err := GenerateAndSealIntermediate(rootSigner, rootCert, kek, IntermediateCertConfig{Validity: 29 * 24 * time.Hour}); !errors.Is(err, ErrInvalidValidity) {
		t.Fatalf("expected ErrInvalidValidity for 29d intermediate, got %v", err)
	}
	if _, _, err := GenerateAndSealIntermediate(rootSigner, rootCert, kek, IntermediateCertConfig{Validity: 91 * 24 * time.Hour}); !errors.Is(err, ErrInvalidValidity) {
		t.Fatalf("expected ErrInvalidValidity for 91d intermediate, got %v", err)
	}

	ca, _, err := GenerateAndSealIntermediate(rootSigner, rootCert, kek, IntermediateCertConfig{Validity: 45 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	issuer, err := NewIssuer(ca)
	if err != nil {
		t.Fatal(err)
	}

	// Wildcard SANs refused (including TransitionSAN).
	wildcardCases := []WorkloadRequest{
		{Service: "*", Namespace: "hanzo"},
		{Service: "kms", Namespace: "hanzo", ExtraDNSNames: []string{"*.zt"}},
		{Service: "kms", Namespace: "hanzo", ExtraDNSNames: []string{"*.kms.zt"}},
		{Service: "kms", Namespace: "hanzo", ExtraDNSNames: []string{"*.hanzo.svc.cluster.local"}},
		{Service: "kms", Namespace: "hanzo", TransitionSAN: "*.hanzo.internal"},
	}
	for _, req := range wildcardCases {
		if _, err := issuer.IssueLeaf(req); !errors.Is(err, ErrWildcardSANForbidden) {
			t.Errorf("req=%+v: want ErrWildcardSANForbidden, got %v", req, err)
		}
	}

	// Cross-service / cross-namespace / external SANs and unauthorized TransitionSAN refused.
	crossCases := []WorkloadRequest{
		{Service: "kms", Namespace: "hanzo", ExtraDNSNames: []string{"iam.zt"}},
		{Service: "kms", Namespace: "hanzo", ExtraDNSNames: []string{"cloud.hanzo.svc.cluster.local"}},
		{Service: "kms", Namespace: "hanzo", ExtraDNSNames: []string{"kms.other.svc.cluster.local"}},
		{Service: "kms", Namespace: "hanzo", ExtraDNSNames: []string{"evil.example.com"}},
		{Service: "kms", Namespace: "hanzo", ExtraDNSNames: []string{"a.b.kms.zt"}},
		{Service: "kms", Namespace: "hanzo", TransitionSAN: "other.internal"},
	}
	for _, req := range crossCases {
		if _, err := issuer.IssueLeaf(req); !errors.Is(err, ErrCrossServiceSANForbidden) {
			t.Errorf("req=%+v: want ErrCrossServiceSANForbidden, got %v", req, err)
		}
	}

	// Leaf TTL > 72h or negative refused.
	if _, err := issuer.IssueLeaf(WorkloadRequest{Service: "kms", Namespace: "hanzo", TTL: 73 * time.Hour}); !errors.Is(err, ErrLeafTTLOutOfBounds) {
		t.Fatalf("expected ErrLeafTTLOutOfBounds for 73h, got %v", err)
	}
	if _, err := issuer.IssueLeaf(WorkloadRequest{Service: "kms", Namespace: "hanzo", TTL: -1 * time.Hour}); !errors.Is(err, ErrLeafTTLOutOfBounds) {
		t.Fatalf("expected ErrLeafTTLOutOfBounds for -1h, got %v", err)
	}

	// Exact 72h max allowed.
	if _, err := issuer.IssueLeaf(WorkloadRequest{Service: "kms", Namespace: "hanzo", TTL: MaxLeafTTL}); err != nil {
		t.Fatalf("expected 72h leaf TTL to succeed, got %v", err)
	}
}

func TestMaxPathLenZeroEnforcement(t *testing.T) {
	mock := newMockPQRootKMS(t)
	rootSigner := newTestRootSigner(t, mock)
	now := time.Now().UTC()

	rootCert, _, err := MintRootCertificate(rootSigner, RootCertConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	kek := randomKEK(t)
	interCA, _, err := GenerateAndSealIntermediate(rootSigner, rootCert, kek, IntermediateCertConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer interCA.Close()

	// 1. Package API itself refuses signing a Sub-CA with a MaxPathLen=0 Intermediate CA.
	subCAKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := SignIntermediateCertificate(interCA.priv, interCA.Certificate(), subCAKey.PublicKey(), IntermediateCertConfig{}); err == nil {
		t.Fatal("expected SignIntermediateCertificate to refuse parent with MaxPathLen=0")
	}

	// 2. Even if an attacker forges a Sub-CA cert directly via x509.CreateCertificate,
	// Go 1.27.5 x509.Verify MUST reject the resulting 4-tier chain due to MaxPathLen=0!
	rogueSubTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(9001),
		Subject:               pkix.Name{CommonName: "Rogue Sub-CA"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		SignatureAlgorithm:    x509.MLDSA65,
	}
	rogueSubDER, err := x509.CreateCertificate(rand.Reader, rogueSubTmpl, interCA.Certificate(), subCAKey.PublicKey(), interCA.priv)
	if err != nil {
		t.Fatalf("create rogue sub-CA: %v", err)
	}
	rogueSubCert, err := x509.ParseCertificate(rogueSubDER)
	if err != nil {
		t.Fatal(err)
	}

	rogueLeafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	rogueLeafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(9002),
		Subject:               pkix.Name{CommonName: "rogue.zt"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              []string{"rogue.zt"},
		SignatureAlgorithm:    x509.MLDSA65,
	}
	rogueLeafDER, err := x509.CreateCertificate(rand.Reader, rogueLeafTmpl, rogueSubCert, rogueLeafKey.PublicKey(), subCAKey)
	if err != nil {
		t.Fatalf("create rogue leaf: %v", err)
	}
	rogueLeaf, err := x509.ParseCertificate(rogueLeafDER)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := VerifyChain(rogueLeaf, []*x509.Certificate{rogueSubCert, interCA.Certificate()}, rootCert, "rogue.zt", now); err == nil {
		t.Fatal("expected x509.Verify to reject 4-tier chain violating Intermediate MaxPathLen=0")
	}

	// 3. Leaf cert (IsCA: false) cannot sign another cert either.
	issuer, err := NewIssuer(interCA, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	legitLeaf, err := issuer.IssueLeaf(WorkloadRequest{Service: "kms", Namespace: "hanzo"})
	if err != nil {
		t.Fatal(err)
	}
	childFromLeafDER, err := x509.CreateCertificate(rand.Reader, rogueLeafTmpl, legitLeaf.Cert, rogueLeafKey.PublicKey(), legitLeaf.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	childFromLeaf, err := x509.ParseCertificate(childFromLeafDER)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChain(childFromLeaf, []*x509.Certificate{legitLeaf.Cert, interCA.Certificate()}, rootCert, "rogue.zt", now); err == nil {
		t.Fatal("expected x509.Verify to reject cert signed by non-CA leaf")
	}
}

func TestExpiredCertRejection(t *testing.T) {
	mock := newMockPQRootKMS(t)
	rootSigner := newTestRootSigner(t, mock)
	baseTime := time.Now().UTC().Truncate(time.Second)

	rootCert, _, err := MintRootCertificate(rootSigner, RootCertConfig{Now: func() time.Time { return baseTime }})
	if err != nil {
		t.Fatal(err)
	}
	kek := randomKEK(t)
	interCA, _, err := GenerateAndSealIntermediate(rootSigner, rootCert, kek, IntermediateCertConfig{
		Validity: 30 * 24 * time.Hour,
		Now:      func() time.Time { return baseTime },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer interCA.Close()

	clockNow := baseTime
	issuer, err := NewIssuer(interCA, WithClock(func() time.Time { return clockNow }))
	if err != nil {
		t.Fatal(err)
	}

	leaf, err := issuer.IssueLeaf(WorkloadRequest{
		Service:   "cloud",
		Namespace: "hanzo",
		TTL:       24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Valid at +12h.
	if _, err := VerifyChain(leaf.Cert, []*x509.Certificate{interCA.Certificate()}, rootCert, "cloud.zt", baseTime.Add(12*time.Hour)); err != nil {
		t.Fatalf("expected valid at +12h: %v", err)
	}

	// Rejected at +25h (expired leaf).
	if _, err := VerifyChain(leaf.Cert, []*x509.Certificate{interCA.Certificate()}, rootCert, "cloud.zt", baseTime.Add(25*time.Hour)); err == nil {
		t.Fatal("expected expired leaf at +25h to be rejected")
	}

	// Expired intermediate CA refuses to issue new leaves.
	clockNow = baseTime.Add(31 * 24 * time.Hour)
	if _, err := issuer.IssueLeaf(WorkloadRequest{Service: "cloud", Namespace: "hanzo"}); !errors.Is(err, ErrInvalidValidity) {
		t.Fatalf("expected ErrInvalidValidity when intermediate CA is expired, got %v", err)
	}
}

func TestGCPRootSignerCRC32CAndAlgorithmGuards(t *testing.T) {
	mock := newMockPQRootKMS(t)

	// 1. Wrong algorithm rejected.
	mock.algorithmOverride.Store("EC_SIGN_P256_SHA256")
	_, err := NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   testRootKeyVersion,
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc:          func(context.Context) (string, error) { return "test-pqpki-token", nil },
	})
	if !errors.Is(err, ErrUnsupportedAlgorithm) {
		t.Fatalf("expected ErrUnsupportedAlgorithm, got %v", err)
	}
	mock.algorithmOverride.Store(gcpAlgPQSignMLDSA65)

	// 2. Corrupted publicKey.crc32cChecksum rejected.
	mock.corruptPubKeyCRC.Store(true)
	_, err = NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   testRootKeyVersion,
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc:          func(context.Context) (string, error) { return "test-pqpki-token", nil },
	})
	if !errors.Is(err, ErrCRC32CMismatch) {
		t.Fatalf("expected ErrCRC32CMismatch on corrupt crc32cChecksum, got %v", err)
	}
	mock.corruptPubKeyCRC.Store(false)

	// 3. NIST_PQC query parameter + raw FIPS 204 bytes + crc32cChecksum succeeds.
	signer := newTestRootSigner(t, mock)
	if !mock.sawNISTPQCQuery.Load() {
		t.Fatal("expected GetPublicKey to send ?publicKeyFormat=NIST_PQC")
	}

	// 3b. SPKI DER inside publicKey.data also succeeds.
	mock.useSPKIPublicKeyData.Store(true)
	_ = newTestRootSigner(t, mock)
	mock.useSPKIPublicKeyData.Store(false)

	// 3c. Automatic PEM fallback when ?publicKeyFormat=NIST_PQC returns HTTP 400.
	mock.usePEMFallbackMode.Store(true)
	_ = newTestRootSigner(t, mock)
	mock.corruptPubKeyCRC.Store(true)
	_, err = NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   testRootKeyVersion,
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc:          func(context.Context) (string, error) { return "test-pqpki-token", nil },
	})
	if !errors.Is(err, ErrCRC32CMismatch) {
		t.Fatalf("expected ErrCRC32CMismatch on corrupt pemCrc32c fallback, got %v", err)
	}
	mock.corruptPubKeyCRC.Store(false)
	mock.usePEMFallbackMode.Store(false)

	// 4. Empty Name in GetPublicKey and AsymmetricSign is strictly rejected.
	mock.nameOverride.Store("")
	if _, err := NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   testRootKeyVersion,
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc:          func(context.Context) (string, error) { return "test-pqpki-token", nil },
	}); err == nil {
		t.Fatal("expected empty Name in GetPublicKey response to be rejected")
	}
	if _, err := signer.Sign(rand.Reader, []byte("tbs"), crypto.Hash(0)); err == nil {
		t.Fatal("expected empty Name in AsymmetricSign response to be rejected")
	}
	mock.nameOverride.Store(testRootKeyVersion)

	// 5. Pre-hashed opts rejected.
	if _, err := signer.Sign(rand.Reader, []byte("hello"), crypto.SHA256); err == nil {
		t.Fatal("expected prehashed Sign to be rejected")
	}

	// 6. Corrupted signatureCrc32c rejected.
	mock.corruptSigCRC.Store(true)
	if _, err := signer.Sign(rand.Reader, []byte("tbs"), crypto.Hash(0)); !errors.Is(err, ErrCRC32CMismatch) {
		t.Fatalf("expected ErrCRC32CMismatch on corrupt signatureCrc32c, got %v", err)
	}
	mock.corruptSigCRC.Store(false)

	// 7. verifiedDataCrc32c == false rejected.
	mock.unverifiedDataCRC.Store(true)
	if _, err := signer.Sign(rand.Reader, []byte("tbs"), crypto.Hash(0)); !errors.Is(err, ErrCRC32CMismatch) {
		t.Fatalf("expected ErrCRC32CMismatch on verifiedDataCrc32c=false, got %v", err)
	}
	mock.unverifiedDataCRC.Store(false)

	// 8. Corrupted signature bytes (even with matching CRC32C) caught by local mldsa.Verify!
	mock.corruptSigBytes.Store(true)
	if _, err := signer.Sign(rand.Reader, []byte("tbs"), crypto.Hash(0)); err == nil {
		t.Fatal("expected locally invalid ML-DSA-65 signature to be rejected")
	}
	mock.corruptSigBytes.Store(false)

	// 9. RequireHSM rejects SOFTWARE protectionLevel.
	mock.protectionLevelOverride.Store("SOFTWARE")
	_, err = NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   testRootKeyVersion,
		Endpoint:           mock.server.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc:          func(context.Context) (string, error) { return "test-pqpki-token", nil },
		RequireHSM:         true,
	})
	if !errors.Is(err, ErrProtectionLevelNotHSM) {
		t.Fatalf("expected ErrProtectionLevelNotHSM for SOFTWARE key, got %v", err)
	}
	mock.protectionLevelOverride.Store("HSM")

	// 10. Path injection (':' custom verb separator and '..') rejected.
	badVersions := []string{
		"projects/p/locations/l/keyRings/kr/cryptoKeys/ck/cryptoKeyVersions/1:asymmetricSign",
		"projects/p:evil/locations/l/keyRings/kr/cryptoKeys/ck/cryptoKeyVersions/1",
		"projects/p/locations/l/keyRings/kr/cryptoKeys/foo..bar/cryptoKeyVersions/1",
	}
	for _, bv := range badVersions {
		if _, err := NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
			CryptoKeyVersion:   bv,
			Endpoint:           mock.server.URL + "/v1",
			allowTestEndpoints: true,
			TokenFunc:          func(context.Context) (string, error) { return "test-pqpki-token", nil },
		}); !errors.Is(err, ErrInvalidCryptoKeyVersion) {
			t.Errorf("bad keyVersion %q: want ErrInvalidCryptoKeyVersion, got %v", bv, err)
		}
	}

	// 11. SSRF host allowlist & redirect defense on GCPRootSigner.
	if _, err := NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion: testRootKeyVersion,
		Endpoint:         "http://127.0.0.1:8080/v1", // allowTestEndpoints=false!
		TokenFunc:        func(context.Context) (string, error) { return "t", nil },
	}); !errors.Is(err, ErrBlockedURL) {
		t.Fatalf("expected ErrBlockedURL for non-Google endpoint, got %v", err)
	}
	wifWithURL, _ := json.Marshal(map[string]any{
		"type":     "external_account",
		"audience": "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/k",
		"credential_source": map[string]any{
			"url": "http://169.254.169.254/latest/meta-data/",
		},
	})
	if _, err := NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   testRootKeyVersion,
		Endpoint:           mock.server.URL + "/v1",
		CredentialsJSON:    wifWithURL,
		allowTestEndpoints: true,
	}); !errors.Is(err, ErrBlockedURL) {
		t.Fatalf("expected ErrBlockedURL for WIF credential_source.url, got %v", err)
	}

	var redirHit atomic.Bool
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirSrv.Close()
	if _, err := NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   testRootKeyVersion,
		Endpoint:           redirSrv.URL + "/v1",
		allowTestEndpoints: true,
		TokenFunc:          func(context.Context) (string, error) { return "secret-bearer", nil },
	}); err == nil {
		t.Fatal("expected HTTP 302 redirect to fail closed")
	}
	if redirHit.Load() {
		t.Fatal("HTTP redirect was followed!")
	}
}

func TestHotReloadSourceZeroDowntimeSwapAndMTLS(t *testing.T) {
	mock := newMockPQRootKMS(t)
	rootSigner := newTestRootSigner(t, mock)
	rootCert, _, err := MintRootCertificate(rootSigner, RootCertConfig{})
	if err != nil {
		t.Fatal(err)
	}
	kek := randomKEK(t)
	interCA, _, err := GenerateAndSealIntermediate(rootSigner, rootCert, kek, IntermediateCertConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer interCA.Close()

	issuer, err := NewIssuer(interCA)
	if err != nil {
		t.Fatal(err)
	}

	srvLeaf1, err := issuer.IssueLeaf(WorkloadRequest{Service: "kms", Namespace: "hanzo"})
	if err != nil {
		t.Fatal(err)
	}
	cliLeaf1, err := issuer.IssueLeaf(WorkloadRequest{Service: "cloud", Namespace: "hanzo"})
	if err != nil {
		t.Fatal(err)
	}

	srvCert1, err := srvLeaf1.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	cliCert1, err := cliLeaf1.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	srvSrc, err := NewHotReloadSource(srvCert1)
	if err != nil {
		t.Fatal(err)
	}
	cliSrc, err := NewHotReloadSource(cliCert1)
	if err != nil {
		t.Fatal(err)
	}

	rootPool := x509.NewCertPool()
	rootPool.AddCert(rootCert)

	srvTLS := &tls.Config{
		MinVersion:     tls.VersionTLS13,
		ClientAuth:     tls.RequireAndVerifyClientCert,
		ClientCAs:      rootPool,
		GetCertificate: srvSrc.GetCertificate,
	}
	cliTLS := &tls.Config{
		MinVersion:           tls.VersionTLS13,
		ServerName:           "kms.zt",
		RootCAs:              rootPool,
		GetClientCertificate: cliSrc.GetClientCertificate,
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	// Echo server keeping connections alive across cert rotation.
	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srvWG.Add(1)
			go func(c net.Conn) {
				defer srvWG.Done()
				defer c.Close()
				buf := make([]byte, 64)
				for {
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					if _, err := c.Write(buf[:n]); err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	// Connection 1 uses Leaf #1 (stays open across rotation!).
	conn1, err := tls.Dial("tcp", ln.Addr().String(), cliTLS)
	if err != nil {
		t.Fatalf("tls.Dial conn1: %v", err)
	}
	defer conn1.Close()

	if got := conn1.ConnectionState().PeerCertificates[0].SerialNumber; got.Cmp(srvLeaf1.Cert.SerialNumber) != 0 {
		t.Fatalf("conn1 peer serial=%s want leaf1=%s", got, srvLeaf1.Cert.SerialNumber)
	}
	if _, err := conn1.Write([]byte("before-swap")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := conn1.Read(buf)
	if err != nil || string(buf[:n]) != "before-swap" {
		t.Fatalf("conn1 pre-swap echo failed: %q err=%v", string(buf[:n]), err)
	}

	// Atomically rotate BOTH server and client certs to Leaf #2 (via PEM path for server and SwapLeaf for client).
	srvLeaf2, err := issuer.IssueLeaf(WorkloadRequest{Service: "kms", Namespace: "hanzo"})
	if err != nil {
		t.Fatal(err)
	}
	cliLeaf2, err := issuer.IssueLeaf(WorkloadRequest{Service: "cloud", Namespace: "hanzo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srvSrc.SwapPEM(srvLeaf2.ChainPEM, srvLeaf2.KeyPEM); err != nil {
		t.Fatalf("srvSrc.SwapPEM: %v", err)
	}
	if err := cliSrc.SwapLeaf(cliLeaf2); err != nil {
		t.Fatalf("cliSrc.SwapLeaf: %v", err)
	}

	// Existing conn1 MUST NOT drop and continues working cleanly!
	if _, err := conn1.Write([]byte("after-swap-still-alive")); err != nil {
		t.Fatalf("conn1 write after swap: %v", err)
	}
	n, err = conn1.Read(buf)
	if err != nil || string(buf[:n]) != "after-swap-still-alive" {
		t.Fatalf("conn1 post-swap echo failed: %q err=%v", string(buf[:n]), err)
	}

	// New conn2 MUST seamlessly handshake using rotated Leaf #2!
	conn2, err := tls.Dial("tcp", ln.Addr().String(), cliTLS)
	if err != nil {
		t.Fatalf("tls.Dial conn2 after rotation: %v", err)
	}
	defer conn2.Close()

	if got := conn2.ConnectionState().PeerCertificates[0].SerialNumber; got.Cmp(srvLeaf2.Cert.SerialNumber) != 0 {
		t.Fatalf("conn2 peer serial=%s want leaf2=%s", got, srvLeaf2.Cert.SerialNumber)
	}
	if got := conn2.ConnectionState().PeerCertificates[0].SerialNumber; got.Cmp(srvLeaf1.Cert.SerialNumber) == 0 {
		t.Fatal("conn2 unexpectedly received old leaf1 serial")
	}

	// Concurrent reads + swaps under -race.
	var raceWG sync.WaitGroup
	for g := 0; g < 8; g++ {
		raceWG.Add(1)
		go func(id int) {
			defer raceWG.Done()
			for i := 0; i < 20; i++ {
				if id == 0 && i%5 == 0 {
					_ = srvSrc.Swap(srvCert1)
					_ = srvSrc.SwapLeaf(srvLeaf2)
				}
				c, err := srvSrc.GetCertificate(nil)
				if err != nil || c == nil || c.Leaf == nil {
					t.Errorf("GetCertificate failed: c=%v err=%v", c, err)
					return
				}
				cc, err := cliSrc.GetClientCertificate(nil)
				if err != nil || cc == nil || cc.Leaf == nil {
					t.Errorf("GetClientCertificate failed: cc=%v err=%v", cc, err)
					return
				}
			}
		}(g)
	}
	raceWG.Wait()

	// Verify PEM roundtrip consistency.
	if !bytes.Contains(srvLeaf2.ChainPEM, srvLeaf2.IntermediatePEM) {
		t.Fatal("ChainPEM must include intermediate PEM")
	}

	_ = conn1.Close()
	_ = conn2.Close()
	_ = ln.Close()
	srvWG.Wait()
}
