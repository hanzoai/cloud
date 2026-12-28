package wallet

import (
	"context"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
	"lux.network/crypto/evm"
	"lux.network/zap"
)

// TestSafeCustody exercises the KindSafe backend end-to-end against a stub that
// emulates BOTH ring planes: the :9800 internal threshold API (bearer-gated
// keygen/sign) and the :8081 product API (ring-JWT-gated Safe deploy/propose).
// It asserts (a) Provision keygens an owner EOA then deploys a Safe and records
// both handles, (b) the owner-sign path works, and (c) proposeSafeTx mints a
// VALID HS256 ring JWT (iss/aud/role/org) the server verifies, and returns the
// EIP-712 hash + signature.
func TestSafeCustody(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		const (
			internalKey = "shared-mpc-internal-api-key"
			jwtSecret   = "shared-mpc-jwt-secret"
			mpcEOA      = "0x00112233445566778899aabbccddeeff00112233"
			safeAddr    = "0xaabbccddeeff00112233445566778899aabbccdd"
			vaultID     = "vault_stub"
			dbWalletID  = "dbwal_stub" // db.Wallet primary key (the Safe deploy handle)
			ringWallet  = "wal_stub"   // internal threshold-key id (the sign handle)
			smartWallet = "sw_stub"
			safeTxHash  = "0x" + "11223344556677889900aabbccddeeff11223344556677889900aabbccddeeff"
			sigR        = "0x1111111111111111111111111111111111111111111111111111111111111111"
			sigS        = "0x2222222222222222222222222222222222222222222222222222222222222222"
		)
		// stubSig is a 65-byte recoverable-shaped signature (opaque to the client).
		stubSig := "0x11" + strings.Repeat("00", 64)

		// verifyRingJWT checks the Authorization bearer is a valid HS256 ring token.
		// Returns the org_id claim, or "" (with a written 401) on any failure.
		verifyRingJWT := func(w http.ResponseWriter, auth string) string {
			tok := strings.TrimPrefix(auth, "Bearer ")
			parts := strings.Split(tok, ".")
			if len(parts) != 3 {
				http.Error(w, "not a jwt", http.StatusUnauthorized)
				return ""
			}
			mac := hmac.New(sha256.New, []byte(jwtSecret))
			mac.Write([]byte(parts[0] + "." + parts[1]))
			want, _ := base64.RawURLEncoding.DecodeString(parts[2])
			if !hmac.Equal(mac.Sum(nil), want) {
				http.Error(w, "bad jwt signature", http.StatusUnauthorized)
				return ""
			}
			payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var c struct {
				Org  string   `json:"org_id"`
				Role string   `json:"role"`
				Iss  string   `json:"iss"`
				Aud  []string `json:"aud"`
			}
			_ = json.Unmarshal(payload, &c)
			if c.Iss != ringJWTIssuer || c.Role != ringJWTRole || len(c.Aud) == 0 || c.Aud[0] != ringJWTAudience {
				http.Error(w, "bad jwt claims", http.StatusUnauthorized)
				return ""
			}
			return c.Org
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			var body map[string]any
			if r.Body != nil {
				_ = json.NewDecoder(r.Body).Decode(&body)
			}
			switch {
			// ── :8081 product API: vault + wallet create (ring JWT) ──
			case r.URL.Path == "/v1/vaults":
				if verifyRingJWT(w, r.Header.Get("Authorization")) != "acme" {
					return
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": vaultID, "name": body["name"]})
			case r.URL.Path == "/v1/vaults/"+vaultID+"/wallets":
				if verifyRingJWT(w, r.Header.Get("Authorization")) != "acme" {
					return
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": dbWalletID, "walletId": ringWallet, "evmAddress": mpcEOA, "keyType": "secp256k1",
				})
			// ── :9800 internal threshold API (static bearer) — owner-sign ──
			case r.URL.Path == "/sign":
				if r.Header.Get("Authorization") != "Bearer "+internalKey {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				if body["wallet_id"] != ringWallet {
					http.Error(w, "bad wallet_id", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"signature": stubSig, "status": "success"})

			// ── :8081 product API: Safe deploy/propose (ring JWT) ──
			case r.URL.Path == "/v1/wallets/"+dbWalletID+"/smart-wallet":
				if verifyRingJWT(w, r.Header.Get("Authorization")) != "acme" {
					return
				}
				if body["wallet_type"] != "safe" {
					http.Error(w, "bad wallet_type", http.StatusBadRequest)
					return
				}
				owners, _ := body["owners"].([]any)
				if len(owners) == 0 || owners[0] != mpcEOA {
					http.Error(w, "mpc EOA must be an owner", http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": smartWallet, "walletId": ringWallet, "contractAddress": safeAddr,
					"chain": body["chain"], "walletType": "safe", "threshold": 1, "status": "pending",
				})
			case r.URL.Path == "/v1/smart-wallets/"+smartWallet+"/propose":
				if verifyRingJWT(w, r.Header.Get("Authorization")) != "acme" {
					return
				}
				if body["chain_id"] == nil || body["chain_id"].(float64) == 0 {
					http.Error(w, "chain_id required", http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"safe_tx_hash": safeTxHash, "signature_r": sigR, "signature_s": sigS,
				})
			default:
				http.Error(w, "unexpected route: "+r.URL.Path, http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		mpcCl := newMPCClient([]string{srv.URL}, []byte(internalKey))
		safeCl := newSafeClient(srv.URL, []byte(jwtSecret))
		if !safeCl.configured() {
			t.Fatal("safe client should be configured with base + secret")
		}
		s, app := newService(t, map[Kind]Custody{KindSafe: safeCustody{mpc: mpcCl, safe: safeCl}}, KindSafe)

		acct := mkAccount(t, app, "acme")
		w := mkWallet(t, app, "acme", acct, "safe", "warm", "eip155:36963")
		if w.Custody != KindSafe {
			t.Fatalf("custody = %q, want safe", w.Custody)
		}
		if w.Address != safeAddr {
			t.Fatalf("safe address = %q, want %q", w.Address, safeAddr)
		}
		// KeyRef encodes both ring handles.
		stored, found, err := s.State.store.getWallet(context.Background(), "acme", w.ID)
		if err != nil || !found {
			t.Fatalf("store getWallet: found=%v err=%v", found, err)
		}
		if stored.KeyRef != ringWallet+"|"+smartWallet {
			t.Fatalf("safe key ref = %q, want %q", stored.KeyRef, ringWallet+"|"+smartWallet)
		}

		// Owner-sign via the uniform /sign route reaches :9800 and returns the sig.
		digest := evm.Keccak256([]byte("safe owner sign"))
		sig := signOnce(t, app, "acme", w.ID, digest)
		if hex.EncodeToString(sig) != trim0x(stubSig) {
			t.Fatalf("owner sign = %s, want %s", hex.EncodeToString(sig), trim0x(stubSig))
		}

		// Safe-tx propose mints a valid ring JWT and returns the EIP-712 hash + sig.
		code, respBody := req(t, app, http.MethodPost, "/v1/wallet/"+w.ID+"/transactions", "acme",
			map[string]any{"to": mpcEOA, "value": "0", "chainId": 36963})
		if code != http.StatusOK {
			t.Fatalf("transactions status = %d, body=%s", code, respBody)
		}
		var out struct {
			SafeTxHash string `json:"safeTxHash"`
			R          string `json:"r"`
			S          string `json:"s"`
		}
		if err := json.Unmarshal(respBody, &out); err != nil {
			t.Fatalf("decode transactions resp: %v", err)
		}
		if out.SafeTxHash != safeTxHash || out.R != sigR || out.S != sigS {
			t.Fatalf("transactions result = %+v, want hash/r/s = %s/%s/%s", out, safeTxHash, sigR, sigS)
		}
	})
}

// TestSafeCustody_FailClosed proves an unconfigured safe backend (no base/secret)
// never fabricates a wallet — it fails closed like mpc/treasury.
func TestSafeCustody_FailClosed(t *testing.T) {
	sc := safeCustody{mpc: newMPCClient(nil, nil), safe: newSafeClient("", nil)}
	if _, err := sc.Provision(context.Background(), &Wallet{Org: "acme", Chain: "eip155:36963"}); err != ErrMPCNotConfigured {
		t.Fatalf("unconfigured safe Provision err = %v, want ErrMPCNotConfigured", err)
	}
}

func TestSafeClient_PromoteInternalAddrAndRequirePQ(t *testing.T) {
	cases := map[string]string{
		"http://mpc-api-svc.hanzo-mpc.svc.cluster.local:8081":   "zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801",
		"http://mpc-api.hanzo-mpc.svc:8081":                     "zap+pq://mpc-api.hanzo-mpc.svc:9801",
		"http://mpc-api.zt:8081":                                "zt://mpc-api",
		"zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801": "zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801",
		"http://127.0.0.1:8081":                                 "http://127.0.0.1:8081",
	}
	for in, want := range cases {
		if got := promoteInternalSafeAPIAddr(in); got != want {
			t.Errorf("promoteInternalSafeAPIAddr(%q) = %q, want %q", in, got, want)
		}
	}

	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "true")
	sc := newSafeClient("http://127.0.0.1:8081", []byte("secret"))
	if _, err := sc.createVault(context.Background(), "acme", "v1"); err == nil || !strings.Contains(err.Error(), "plaintext http://") {
		t.Fatalf("expected plaintext http:// refusal under HANZO_ZAP_REQUIRE_PQ=true, got %v", err)
	}
}

func TestSafeClient_PurePQBinaryZAP_RoundTrip(t *testing.T) {
	// Generate ephemeral FIPS 204 ML-DSA-65 CA + server + client certificates.
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CA cert: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	issue := func(cn string, serial int64) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("leaf key %s: %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("leaf cert %s: %v", cn, err)
		}
		leaf, _ := x509.ParseCertificate(der)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
	}
	srvCert := issue("mpc-api-server", 2)
	cliCert := issue("cloud-safe-client", 3)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	const (
		jwtSecret  = "pq-binary-zap-secret"
		mpcEOA     = "0x00112233445566778899aabbccddeeff00112233"
		safeAddr   = "0xaabbccddeeff00112233445566778899aabbccdd"
		safeTxHash = "0x11223344556677889900aabbccddeeff11223344556677889900aabbccddeeff"
		sigR       = "0x1111111111111111111111111111111111111111111111111111111111111111"
		sigS       = "0x2222222222222222222222222222222222222222222222222222222222222222"
	)

	node := zap.NewNode(zap.NodeConfig{
		NodeID:      "test-mpc-safe-pq",
		ServiceType: "_mpc._tcp",
		Port:        port,
		NoDiscovery: true,
		TLS: &tls.Config{
			Certificates:     []tls.Certificate{srvCert},
			ClientCAs:        caPool,
			ClientAuth:       tls.RequireAndVerifyClientCert,
			MinVersion:       tls.VersionTLS13,
			MaxVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		},
	})

	node.Handle(opMPCVaultCreate, func(_ context.Context, _ string, msg *zap.Message) (*zap.Message, error) {
		r := msg.Root()
		if r.Text(safeReqAuthToken) == "" || r.Text(safeReqOrgID) != "acme" {
			t.Errorf("vault create bad auth/org")
		}
		b := zap.NewBuilder(256)
		ob := b.StartObject(32)
		ob.SetUint8(safeRespStatus, safeZAPOK)
		ob.SetText(vaultCreateRespID, "vault_pq_1")
		ob.SetText(vaultCreateRespName, r.Text(vaultCreateReqName))
		ob.FinishAsRoot()
		return zap.Parse(b.Finish())
	})
	node.Handle(opMPCVaultWalletCreate, func(_ context.Context, _ string, msg *zap.Message) (*zap.Message, error) {
		b := zap.NewBuilder(256)
		ob := b.StartObject(56)
		ob.SetUint8(safeRespStatus, safeZAPOK)
		ob.SetText(walletCreateRespID, "dbwal_pq_1")
		ob.SetText(walletCreateRespWalletID, "wal_pq_1")
		ob.SetText(walletCreateRespEVMAddress, mpcEOA)
		ob.FinishAsRoot()
		return zap.Parse(b.Finish())
	})
	node.Handle(opMPCSafeDeploy, func(_ context.Context, _ string, msg *zap.Message) (*zap.Message, error) {
		r := msg.Root()
		owners := unpackSafeStrings(r.Bytes(safeDeployReqOwners))
		if len(owners) == 0 || owners[0] != mpcEOA {
			t.Errorf("deploy owners = %v, want %s", owners, mpcEOA)
		}
		b := zap.NewBuilder(512)
		ob := b.StartObject(72)
		ob.SetUint8(safeRespStatus, safeZAPOK)
		ob.SetUint32(safeWalletRespThreshold, r.Uint32(safeDeployReqThreshold))
		ob.SetText(safeWalletRespID, "sw_pq_1")
		ob.SetText(safeWalletRespWalletID, r.Text(safeDeployReqWalletID))
		ob.SetText(safeWalletRespContract, safeAddr)
		ob.SetText(safeWalletRespChain, r.Text(safeDeployReqChain))
		ob.SetText(safeWalletRespType, "safe")
		ob.SetText(safeWalletRespState, "pending")
		ob.SetBytes(safeWalletRespOwners, packSafeStrings(owners))
		ob.FinishAsRoot()
		return zap.Parse(b.Finish())
	})
	node.Handle(opMPCSafePropose, func(_ context.Context, _ string, msg *zap.Message) (*zap.Message, error) {
		r := msg.Root()
		if r.Int64(safeProposeReqChainID) != 36963 {
			t.Errorf("propose chain_id = %d, want 36963", r.Int64(safeProposeReqChainID))
		}
		b := zap.NewBuilder(256)
		ob := b.StartObject(48)
		ob.SetUint8(safeRespStatus, safeZAPOK)
		ob.SetText(safeProposeRespHash, safeTxHash)
		ob.SetText(safeProposeRespR, sigR)
		ob.SetText(safeProposeRespS, sigS)
		ob.FinishAsRoot()
		return zap.Parse(b.Finish())
	})

	if err := node.Start(); err != nil {
		t.Fatalf("zap node start: %v", err)
	}
	defer node.Stop()
	time.Sleep(50 * time.Millisecond)

	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "true")
	sc := newSafeClient("zap+pq://"+net.JoinHostPort("127.0.0.1", strings.Split(ln.Addr().String(), ":")[1]), []byte(jwtSecret))
	sc.pqTLS = &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      caPool,
		ServerName:   "localhost",
	}

	ctx := context.Background()
	vid, err := sc.createVault(ctx, "acme", "pq-vault")
	if err != nil || vid != "vault_pq_1" {
		t.Fatalf("createVault = %q, %v", vid, err)
	}
	wl, err := sc.createWallet(ctx, "acme", vid, "pq-owner")
	if err != nil || wl.ID != "dbwal_pq_1" || wl.EVMAddress != mpcEOA {
		t.Fatalf("createWallet = %+v, %v", wl, err)
	}
	sw, err := sc.deploySafe(ctx, "acme", wl.ID, "eip155:36963", []string{mpcEOA}, 1)
	if err != nil || sw.ID != "sw_pq_1" || sw.ContractAddress != safeAddr {
		t.Fatalf("deploySafe = %+v, %v", sw, err)
	}
	res, err := sc.proposeSafeTx(ctx, "acme", sw.ID, SafeTx{To: mpcEOA, Value: "0", ChainID: 36963, Nonce: 0})
	if err != nil || res.SafeTxHash != safeTxHash || res.R != sigR || res.S != sigS {
		t.Fatalf("proposeSafeTx = %+v, %v", res, err)
	}
}
