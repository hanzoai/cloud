// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package pqpki

import (
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rotE2EMultiRootKMS simulates Google Cloud KMS hosting multiple PQ_SIGN_ML_DSA_65
// Root CA CryptoKeyVersions (v1 and v2) for zero-downtime Dual-CA Root rotation.
type rotE2EMultiRootKMS struct {
	server *httptest.Server
	keys   map[string]*mldsa.PrivateKey
	token  string
}

func newRotE2EMultiRootKMS(t *testing.T, token string, keyVersions ...string) *rotE2EMultiRootKMS {
	t.Helper()
	m := &rotE2EMultiRootKMS{
		keys:  make(map[string]*mldsa.PrivateKey, len(keyVersions)),
		token: token,
	}
	for _, kv := range keyVersions {
		priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", kv, err)
		}
		m.keys[kv] = priv
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *rotE2EMultiRootKMS) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+m.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/v1/")

	if strings.HasSuffix(path, "/publicKey") {
		kv := strings.TrimSuffix(path, "/publicKey")
		priv, ok := m.keys[kv]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("publicKeyFormat") != "NIST_PQC" {
			http.Error(w, `{"error":{"code":400,"message":"publicKeyFormat=NIST_PQC required"}}`, http.StatusBadRequest)
			return
		}
		pubBytes := priv.PublicKey().Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":            kv,
			"algorithm":       gcpAlgPQSignMLDSA65,
			"protectionLevel": "HSM",
			"publicKey": map[string]any{
				"data":           base64.StdEncoding.EncodeToString(pubBytes),
				"crc32cChecksum": formatCRC32C(pubBytes),
			},
		})
		return
	}

	if strings.HasSuffix(path, ":asymmetricSign") {
		kv := strings.TrimSuffix(path, ":asymmetricSign")
		priv, ok := m.keys[kv]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var req gcpAsymmetricSignRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		data, err := base64.StdEncoding.DecodeString(req.Data)
		if err != nil || req.DataCrc32c != formatCRC32C(data) {
			http.Error(w, "bad data or crc32c", http.StatusBadRequest)
			return
		}
		sig, err := priv.Sign(rand.Reader, data, crypto.Hash(0))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":               kv,
			"signature":          base64.StdEncoding.EncodeToString(sig),
			"signatureCrc32c":    formatCRC32C(sig),
			"verifiedDataCrc32c": true,
			"protectionLevel":    "HSM",
		})
		return
	}

	http.NotFound(w, r)
}

func (m *rotE2EMultiRootKMS) signer(t *testing.T, keyVersion string) *GCPRootSigner {
	t.Helper()
	s, err := NewGCPRootSigner(context.Background(), GCPRootSignerConfig{
		CryptoKeyVersion:   keyVersion,
		Endpoint:           m.server.URL + "/v1",
		RequireHSM:         true,
		allowTestEndpoints: true,
		TokenFunc: func(context.Context) (string, error) {
			return m.token, nil
		},
	})
	if err != nil {
		t.Fatalf("NewGCPRootSigner(%s): %v", keyVersion, err)
	}
	return s
}

func makeCertPool(certs ...*x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	for _, c := range certs {
		if c != nil {
			pool.AddCert(c)
		}
	}
	return pool
}

// ---------------------------------------------------------------------------
// Test 6: Three-Tier Pure-PQ PKI Zero-Downtime Full-Chain Rotation
//   Pure-PQ TLS 1.3 mTLS (ML-KEM-1024 + ML-DSA-65) across:
//   Step 1: Root v1 -> Intermediate v1 -> Leaf v1 (cloud & mpc-node)
//   Step 2: Intermediate v1 -> Intermediate v2 -> Leaf v2 (zero restarts)
//   Step 3: Dual-CA Root (v1 + v2) -> Intermediate v3 -> Leaf v3 (Root v2)
//   Step 4: Retire Root v1 -> Leaf v3 PASSES, Leaf v1 REJECTED FAIL-CLOSED
// ---------------------------------------------------------------------------

func TestE2E_ThreeTierPQPKI_ZeroDowntimeFullChainRotation(t *testing.T) {
	const (
		rootKV1 = "projects/hanzo-prod/locations/global/keyRings/pqpki-root/cryptoKeys/root-mldsa65/cryptoKeyVersions/1"
		rootKV2 = "projects/hanzo-prod/locations/global/keyRings/pqpki-root/cryptoKeys/root-mldsa65/cryptoKeyVersions/2"
	)

	kms := newRotE2EMultiRootKMS(t, "pqpki-rot-e2e-token", rootKV1, rootKV2)
	rootSigner1 := kms.signer(t, rootKV1)
	rootSigner2 := kms.signer(t, rootKV2)
	kek := randomKEK(t)

	// Helper: mint + seal + JSON roundtrip + reopen a RAM-only Tier 1 IntermediateCA.
	mintAndReopenIntermediate := func(rs *GCPRootSigner, rootCert *x509.Certificate, cn string) *IntermediateCA {
		t.Helper()
		live, sealed, err := GenerateAndSealIntermediate(rs, rootCert, kek, IntermediateCertConfig{
			CommonName: cn,
			Validity:   60 * 24 * time.Hour,
		})
		if err != nil {
			t.Fatalf("GenerateAndSealIntermediate(%s): %v", cn, err)
		}
		_ = live.Close()

		raw, err := json.Marshal(sealed)
		if err != nil {
			t.Fatalf("marshal sealed intermediate(%s): %v", cn, err)
		}
		var reloaded SealedIntermediate
		if err := json.Unmarshal(raw, &reloaded); err != nil {
			t.Fatalf("unmarshal sealed intermediate(%s): %v", cn, err)
		}
		ca, err := OpenIntermediateCA(kek, &reloaded, rootCert)
		if err != nil {
			t.Fatalf("OpenIntermediateCA(%s): %v", cn, err)
		}
		t.Cleanup(func() { _ = ca.Close() })
		return ca
	}

	// ── Step 1: Root CA v1 -> Intermediate CA v1 -> 24h Leaf certs (cloud & mpc-node) ──
	rootCert1, _, err := MintRootCertificate(rootSigner1, RootCertConfig{
		CommonName: "Hanzo Pure-PQ Root CA v1",
	})
	if err != nil {
		t.Fatalf("Step 1 MintRootCertificate v1: %v", err)
	}
	interCA1 := mintAndReopenIntermediate(rootSigner1, rootCert1, "Hanzo Pure-PQ Intermediate CA v1")
	issuer1, err := NewIssuer(interCA1)
	if err != nil {
		t.Fatalf("Step 1 NewIssuer: %v", err)
	}

	cloudLeaf1, err := issuer1.IssueLeaf(WorkloadRequest{Service: "cloud", Namespace: "hanzo", TTL: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Step 1 IssueLeaf(cloud): %v", err)
	}
	mpcLeaf1, err := issuer1.IssueLeaf(WorkloadRequest{Service: "mpc-node", Namespace: "hanzo", TTL: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Step 1 IssueLeaf(mpc-node): %v", err)
	}

	srvCert1, err := cloudLeaf1.TLSCertificate()
	if err != nil {
		t.Fatalf("cloudLeaf1.TLSCertificate: %v", err)
	}
	cliCert1, err := mpcLeaf1.TLSCertificate()
	if err != nil {
		t.Fatalf("mpcLeaf1.TLSCertificate: %v", err)
	}

	srvSrc, err := NewHotReloadSource(srvCert1)
	if err != nil {
		t.Fatalf("NewHotReloadSource(server): %v", err)
	}
	cliSrc, err := NewHotReloadSource(cliCert1)
	if err != nil {
		t.Fatalf("NewHotReloadSource(client): %v", err)
	}

	// Atomic trust pools updated live with ZERO listener restarts.
	var srvTrustPool atomic.Pointer[x509.CertPool]
	var cliTrustPool atomic.Pointer[x509.CertPool]
	srvTrustPool.Store(makeCertPool(rootCert1))
	cliTrustPool.Store(makeCertPool(rootCert1))

	// Pure-PQ TLS 1.3 mTLS server pinned unconditionally to ML-KEM-1024 + ML-DSA-65!
	baseSrvTLS := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		GetConfigForClient: func(_ *tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.MLKEM1024},
				ClientAuth:       tls.RequireAndVerifyClientCert,
				ClientCAs:        srvTrustPool.Load(),
				GetCertificate:   srvSrc.GetCertificate,
			}, nil
		},
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", baseSrvTLS)
	if err != nil {
		t.Fatalf("tls.Listen(Pure-PQ mTLS): %v", err)
	}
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
				tc := c.(*tls.Conn)
				if err := tc.Handshake(); err != nil {
					return
				}
				buf := make([]byte, 128)
				for {
					n, err := tc.Read(buf)
					if err != nil {
						return
					}
					if _, err := tc.Write(buf[:n]); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		srvWG.Wait()
	})

	dialPurePQ := func(clientCertSrc *HotReloadSource, roots *x509.CertPool) (*tls.Conn, error) {
		return tls.Dial("tcp", ln.Addr().String(), &tls.Config{
			MinVersion:           tls.VersionTLS13,
			CurvePreferences:     []tls.CurveID{tls.MLKEM1024},
			ServerName:           "cloud.zt",
			RootCAs:              roots,
			GetClientCertificate: clientCertSrc.GetClientCertificate,
		})
	}

	assertPurePQEcho := func(step string, conn *tls.Conn, wantServerLeaf *x509.Certificate, wantInter *x509.Certificate) {
		t.Helper()
		st := conn.ConnectionState()
		if st.Version != tls.VersionTLS13 {
			t.Fatalf("%s: TLS version = 0x%x, want TLS 1.3", step, st.Version)
		}
		if st.CurveID != tls.MLKEM1024 {
			t.Fatalf("%s: CurveID = %v, want Pure-PQ MLKEM1024", step, st.CurveID)
		}
		if len(st.PeerCertificates) < 2 {
			t.Fatalf("%s: expected Leaf+Intermediate PeerCertificates, got %d", step, len(st.PeerCertificates))
		}
		if st.PeerCertificates[0].SignatureAlgorithm != x509.MLDSA65 || st.PeerCertificates[1].SignatureAlgorithm != x509.MLDSA65 {
			t.Fatalf("%s: non-ML-DSA-65 cert in peer chain", step)
		}
		if st.PeerCertificates[0].SerialNumber.Cmp(wantServerLeaf.SerialNumber) != 0 {
			t.Fatalf("%s: peer leaf serial mismatch", step)
		}
		if st.PeerCertificates[1].SerialNumber.Cmp(wantInter.SerialNumber) != 0 {
			t.Fatalf("%s: peer intermediate serial mismatch", step)
		}
		msg := "pure-pq-echo-" + step
		if _, err := conn.Write([]byte(msg)); err != nil {
			t.Fatalf("%s: write failed: %v", step, err)
		}
		buf := make([]byte, 128)
		n, err := conn.Read(buf)
		if err != nil || string(buf[:n]) != msg {
			t.Fatalf("%s: echo mismatch: got=%q err=%v", step, string(buf[:n]), err)
		}
	}

	// Step 1 live Pure-PQ mTLS connection (kept open across ALL rotations!).
	longLivedConn, err := dialPurePQ(cliSrc, cliTrustPool.Load())
	if err != nil {
		t.Fatalf("Step 1 Pure-PQ mTLS dial failed: %v", err)
	}
	defer longLivedConn.Close()
	assertPurePQEcho("step1", longLivedConn, cloudLeaf1.Cert, interCA1.Certificate())

	// ── Step 2: Intermediate CA rotation (Inter v1 -> Inter v2 under Root v1) ──
	interCA2 := mintAndReopenIntermediate(rootSigner1, rootCert1, "Hanzo Pure-PQ Intermediate CA v2")
	issuer2, err := NewIssuer(interCA2)
	if err != nil {
		t.Fatalf("Step 2 NewIssuer: %v", err)
	}
	cloudLeaf2, err := issuer2.IssueLeaf(WorkloadRequest{Service: "cloud", Namespace: "hanzo", TTL: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Step 2 IssueLeaf(cloud): %v", err)
	}
	mpcLeaf2, err := issuer2.IssueLeaf(WorkloadRequest{Service: "mpc-node", Namespace: "hanzo", TTL: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Step 2 IssueLeaf(mpc-node): %v", err)
	}

	if err := srvSrc.SwapPEM(cloudLeaf2.ChainPEM, cloudLeaf2.KeyPEM); err != nil {
		t.Fatalf("Step 2 srvSrc.SwapPEM: %v", err)
	}
	if err := cliSrc.SwapLeaf(mpcLeaf2); err != nil {
		t.Fatalf("Step 2 cliSrc.SwapLeaf: %v", err)
	}

	// Existing connection stays alive with zero drops.
	if _, err := longLivedConn.Write([]byte("still-alive-step2")); err != nil {
		t.Fatalf("Step 2 longLivedConn write: %v", err)
	}
	tmpBuf := make([]byte, 64)
	if n, err := longLivedConn.Read(tmpBuf); err != nil || string(tmpBuf[:n]) != "still-alive-step2" {
		t.Fatalf("Step 2 longLivedConn echo failed: %q err=%v", string(tmpBuf[:n]), err)
	}

	// New mTLS handshake uses Inter v2 + Leaf v2 with ZERO restarts!
	conn2, err := dialPurePQ(cliSrc, cliTrustPool.Load())
	if err != nil {
		t.Fatalf("Step 2 Pure-PQ mTLS dial after Intermediate rotation failed: %v", err)
	}
	assertPurePQEcho("step2", conn2, cloudLeaf2.Cert, interCA2.Certificate())
	_ = conn2.Close()

	if _, err := VerifyChain(cloudLeaf2.Cert, []*x509.Certificate{interCA2.Certificate()}, rootCert1, "cloud.zt", time.Now()); err != nil {
		t.Fatalf("Step 2 VerifyChain([cloudLeaf2, interCA2, rootCert1]): %v", err)
	}

	// ── Step 3: Dual-CA Root CA v1 -> v2 rotation ────────────────────────────
	rootCert2, _, err := MintRootCertificate(rootSigner2, RootCertConfig{
		CommonName: "Hanzo Pure-PQ Root CA v2",
	})
	if err != nil {
		t.Fatalf("Step 3 MintRootCertificate v2: %v", err)
	}

	// Install Dual-CA trust pool (Root v1 + Root v2) on server & client with zero restart.
	dualPool := makeCertPool(rootCert1, rootCert2)
	srvTrustPool.Store(dualPool)
	cliTrustPool.Store(dualPool)

	// Mint Intermediate v3 + Leaf v3 under Root v2.
	interCA3 := mintAndReopenIntermediate(rootSigner2, rootCert2, "Hanzo Pure-PQ Intermediate CA v3")
	issuer3, err := NewIssuer(interCA3)
	if err != nil {
		t.Fatalf("Step 3 NewIssuer: %v", err)
	}
	cloudLeaf3, err := issuer3.IssueLeaf(WorkloadRequest{Service: "cloud", Namespace: "hanzo", TTL: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Step 3 IssueLeaf(cloud v3): %v", err)
	}
	mpcLeaf3, err := issuer3.IssueLeaf(WorkloadRequest{Service: "mpc-node", Namespace: "hanzo", TTL: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Step 3 IssueLeaf(mpc-node v3): %v", err)
	}

	// Phase 3a (mixed cross-root transition): Server rotates to Leaf v3 (Root v2) while
	// client still presents Leaf v2 (Root v1) -> MUST SUCCEED seamlessly under Dual-CA!
	if err := srvSrc.SwapLeaf(cloudLeaf3); err != nil {
		t.Fatalf("Step 3a srvSrc.SwapLeaf(v3): %v", err)
	}
	conn3a, err := dialPurePQ(cliSrc, cliTrustPool.Load())
	if err != nil {
		t.Fatalf("Step 3a mixed-root (server=RootV2, client=RootV1) mTLS failed: %v", err)
	}
	assertPurePQEcho("step3a-mixed-roots", conn3a, cloudLeaf3.Cert, interCA3.Certificate())
	_ = conn3a.Close()

	// Phase 3b (full cutover): Client also rotates to Leaf v3 (Root v2) -> MUST SUCCEED!
	if err := cliSrc.SwapLeaf(mpcLeaf3); err != nil {
		t.Fatalf("Step 3b cliSrc.SwapLeaf(v3): %v", err)
	}
	conn3b, err := dialPurePQ(cliSrc, cliTrustPool.Load())
	if err != nil {
		t.Fatalf("Step 3b dual-CA full-v3 mTLS failed: %v", err)
	}
	assertPurePQEcho("step3b-both-root-v2", conn3b, cloudLeaf3.Cert, interCA3.Certificate())
	_ = conn3b.Close()

	// Original Step 1 connection is STILL alive across 3 rotations!
	if _, err := longLivedConn.Write([]byte("still-alive-step3")); err != nil {
		t.Fatalf("Step 3 longLivedConn write: %v", err)
	}
	if n, err := longLivedConn.Read(tmpBuf); err != nil || string(tmpBuf[:n]) != "still-alive-step3" {
		t.Fatalf("Step 3 longLivedConn echo failed: %q err=%v", string(tmpBuf[:n]), err)
	}

	// ── Step 4: Retire Root CA v1 (only Root CA v2 trusted) ─────────────────
	v2OnlyPool := makeCertPool(rootCert2)
	srvTrustPool.Store(v2OnlyPool)
	cliTrustPool.Store(v2OnlyPool)

	// Leaf v3 (Root v2) MUST PASS!
	conn4, err := dialPurePQ(cliSrc, cliTrustPool.Load())
	if err != nil {
		t.Fatalf("Step 4 Root-v2-only mTLS with Leaf v3 failed: %v", err)
	}
	assertPurePQEcho("step4-v2-only", conn4, cloudLeaf3.Cert, interCA3.Certificate())
	_ = conn4.Close()

	// Old Leaf v1 (Root v1) client MUST BE REJECTED FAIL-CLOSED by the server!
	oldCliSrc, err := NewHotReloadSource(cliCert1)
	if err != nil {
		t.Fatalf("oldCliSrc: %v", err)
	}
	badConn, dialErr := dialPurePQ(oldCliSrc, cliTrustPool.Load())
	if dialErr == nil {
		// In TLS 1.3, server post-handshake alert for bad client cert is delivered on first Read.
		_, readErr := badConn.Write([]byte("should-fail"))
		if readErr == nil {
			buf := make([]byte, 32)
			_, readErr = badConn.Read(buf)
		}
		_ = badConn.Close()
		if readErr == nil {
			t.Fatal("Step 4 FAIL-OPEN: server accepted retired Root-v1 client Leaf v1 after Root v1 retirement!")
		}
	}

	// Old Leaf v1 (Root v1) chain MUST ALSO fail x509 VerifyChain against Root v2!
	if _, err := VerifyChain(cloudLeaf1.Cert, []*x509.Certificate{interCA1.Certificate()}, rootCert2, "cloud.zt", time.Now()); err == nil {
		t.Fatal("Step 4 VerifyChain accepted retired Root-v1 Leaf v1 under Root v2")
	}
	if _, err := VerifyChain(mpcLeaf1.Cert, []*x509.Certificate{interCA1.Certificate()}, rootCert2, "mpc-node.zt", time.Now()); err == nil {
		t.Fatal("Step 4 VerifyChain accepted retired Root-v1 mpc-node Leaf v1 under Root v2")
	}
	// Active Leaf v3 (Root v2) verifies cleanly against Root v2!
	if _, err := VerifyChain(cloudLeaf3.Cert, []*x509.Certificate{interCA3.Certificate()}, rootCert2, "cloud.zt", time.Now()); err != nil {
		t.Fatalf("Step 4 VerifyChain(cloudLeaf3, interCA3, rootCert2) failed: %v", err)
	}
}
