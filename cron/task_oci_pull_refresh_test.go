// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"bufio"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cloudzt "hanzo.ai/cloud/sdk/zt"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	luxlog "lux.network/log"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

func seedPullRefreshCluster(t *testing.T, tokenToReturn string) *fake.Clientset {
	t.Helper()
	ghcrDoc := `{"auths":{"ghcr.io":{"username":"bot","password":"ghp_old","auth":"Ym90OmdocF9vbGQ="},"oci.hanzo.ai":{"username":"hanzo","password":"expired","auth":"aGFuem86ZXhwaXJlZA=="}}}`
	objs := make([]runtime.Object, 0, len(defaultOCIPullTargets))
	for _, tgt := range defaultOCIPullTargets {
		ns, name, _ := strings.Cut(tgt, ":")
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{".dockerconfigjson": []byte(ghcrDoc)},
		})
	}
	cs := fake.NewClientset(objs...)
	cs.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		return true, &authenticationv1.TokenRequest{
			Status: authenticationv1.TokenRequestStatus{Token: tokenToReturn},
		}, nil
	})
	return cs
}

func TestOCIPullRefreshPatchesAllSecretsAndPreservesGHCR(t *testing.T) {
	const saJWT = "eyJhbGciOiJNTC1EU0EtNjUifQ.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6aGFuem8tYnVpbGQ6aGFuem8tcHVzaGVyIn0.sig1"
	const iamJWT = "eyJhbGciOiJNTC1EU0EtNjUifQ.eyJzdWIiOiJoYW56by1wdXNoZXIiLCJzY29wZSI6InJlYWQ6cGFja2FnZSJ9.sig2"

	var gotGrant, gotScope, gotResource, gotAssertion string
	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotGrant = r.FormValue("grant_type")
		gotScope = r.FormValue("scope")
		gotResource = r.FormValue("resource")
		gotAssertion = r.FormValue("assertion")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"` + iamJWT + `","token_type":"Bearer","expires_in":3600}`))
	}))
	defer iamSrv.Close()

	var forgeUser, forgePass string
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forgeUser, forgePass, _ = r.BasicAuth()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"registry-tok"}`))
	}))
	defer forgeSrv.Close()

	cs := seedPullRefreshCluster(t, saJWT)
	setWiring(&fakeKube{cs: cs}, luxlog.NewNoOpLogger(), quick)

	params, _ := json.Marshal(ociPullRefreshParams{
		IAMURL:          iamSrv.URL,
		FactoryTokenURL: forgeSrv.URL,
	})
	summary, err := runOCIPullRefresh(context.Background(), params)
	if err != nil {
		t.Fatalf("runOCIPullRefresh: %v", err)
	}
	if !strings.Contains(summary, "refreshed 5 secrets") || !strings.Contains(summary, "preserved ghcr.io on 5/5") {
		t.Fatalf("unexpected summary: %q", summary)
	}
	if gotGrant != "urn:ietf:params:oauth:grant-type:jwt-bearer" || gotScope != "read:package" || gotResource != "https://factory.hanzo.ai" || gotAssertion != saJWT {
		t.Fatalf("IAM form mismatch: grant=%q scope=%q resource=%q", gotGrant, gotScope, gotResource)
	}
	if forgeUser != "hanzo" || forgePass != iamJWT {
		t.Fatalf("Hanzo Factory BasicAuth mismatch: user=%q", forgeUser)
	}

	// Verify every target Secret has the new oci.hanzo.ai JWT AND preserved ghcr.io.
	for _, tgt := range defaultOCIPullTargets {
		ns, name, _ := strings.Cut(tgt, ":")
		sec, err := cs.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get %s/%s: %v", ns, name, err)
		}
		var doc struct {
			Auths map[string]dockerAuthEntry `json:"auths"`
		}
		if err := json.Unmarshal(sec.Data[".dockerconfigjson"], &doc); err != nil {
			t.Fatalf("decode %s/%s .dockerconfigjson: %v", ns, name, err)
		}
		if doc.Auths["oci.hanzo.ai"].Password != iamJWT {
			t.Errorf("%s/%s: oci.hanzo.ai password not updated", ns, name)
		}
		if doc.Auths["ghcr.io"].Password != "ghp_old" {
			t.Errorf("%s/%s: ghcr.io credential was not preserved", ns, name)
		}
	}
}

func TestOCIPullRefreshFailsClosedOnForgeReject(t *testing.T) {
	const saJWT = "a.b.c"
	const iamJWT = "x.y.z"

	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"` + iamJWT + `"}`))
	}))
	defer iamSrv.Close()

	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer forgeSrv.Close()

	cs := seedPullRefreshCluster(t, saJWT)
	setWiring(&fakeKube{cs: cs}, luxlog.NewNoOpLogger(), quick)

	params, _ := json.Marshal(ociPullRefreshParams{
		IAMURL:          iamSrv.URL,
		FactoryTokenURL: forgeSrv.URL,
	})
	if _, err := runOCIPullRefresh(context.Background(), params); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 fail-closed error, got %v", err)
	}

	// Ensure zero secrets were mutated when Hanzo Factory rejected pre-flight.
	sec, err := cs.CoreV1().Secrets("hanzo").Get(context.Background(), "ghcr-secret", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get hanzo/ghcr-secret: %v", err)
	}
	if strings.Contains(string(sec.Data[".dockerconfigjson"]), iamJWT) {
		t.Fatal("secret was patched despite Hanzo Factory pre-flight rejection")
	}
}

// A target whose namespace is gone is reported, and every target after it still
// gets its token.
func TestOCIPullRefreshReachesTheTargetsAfterAMissingOne(t *testing.T) {
	const iamJWT = "x.y.z"
	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"` + iamJWT + `"}`))
	}))
	defer iamSrv.Close()
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer forgeSrv.Close()

	cs := seedPullRefreshCluster(t, "a.b.c")
	setWiring(&fakeKube{cs: cs}, luxlog.NewNoOpLogger(), quick)
	params, _ := json.Marshal(ociPullRefreshParams{
		IAMURL:          iamSrv.URL,
		FactoryTokenURL: forgeSrv.URL,
		Targets:         []string{"gone:ghcr-secret", "hanzo:ghcr-secret", "lux-mainnet:ghcr-secret"},
		GitTargets:      []string{"gone:repo"},
	})
	summary, err := runOCIPullRefresh(context.Background(), params)
	if err == nil || !strings.Contains(err.Error(), "get secret gone/ghcr-secret") || !strings.Contains(err.Error(), "patch git secret gone/repo") {
		t.Fatalf("both missing targets must be reported, got %v", err)
	}
	if !strings.Contains(summary, "refreshed 2 secrets") {
		t.Fatalf("summary: %q", summary)
	}
	for _, ns := range []string{"hanzo", "lux-mainnet"} {
		sec, err := cs.CoreV1().Secrets(ns).Get(context.Background(), "ghcr-secret", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(sec.Data[".dockerconfigjson"]), iamJWT) {
			t.Errorf("%s/ghcr-secret did not get the new token", ns)
		}
	}
}

func TestOCIPullRefreshOverPureNativePQZAP(t *testing.T) {
	const saJWT = "eyJhbGciOiJNTC1EU0EtNjUifQ.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6aGFuem8tYnVpbGQ6aGFuem8tcHVzaGVyIn0.sig1"
	const iamJWT = "eyJhbGciOiJNTC1EU0EtNjUifQ.eyJzdWIiOiJoYW56by1wdXNoZXIiLCJzY29wZSI6InJlYWQ6cGFja2FnZSJ9.sig2"

	dir := t.TempDir()
	now := time.Now()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "cron-pq-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.PublicKey(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	makePair := func(cn string, serial int64, ext []x509.ExtKeyUsage) (tls.Certificate, string, string) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{cn, "localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ext,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.PublicKey(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		kDER, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		cp := filepath.Join(dir, cn+".crt")
		kp := filepath.Join(dir, cn+".key")
		_ = os.WriteFile(cp, cPEM, 0o600)
		_ = os.WriteFile(kp, kPEM, 0o600)
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatal(err)
		}
		return pair, cp, kp
	}

	srvPair, _, _ := makePair(cloudzt.MeshInternalSNI, 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	_, cliCert, cliKey := makePair(cloudzt.MeshInternalSNI, 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, transport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{srvPair},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
	}))
	t.Cleanup(func() { _ = pqLn.Close() })

	var sawIAM, sawForge atomic.Bool
	go func() {
		for {
			c, err := pqLn.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				if tc, ok := nc.(*tls.Conn); ok {
					if err := tc.Handshake(); err != nil {
						return
					}
				}
				br := bufio.NewReader(nc)
				var rbuf, wbuf []byte
				for {
					var err error
					rbuf, err = cloudzt.ReadZapFrameInto(br, rbuf, cloudzt.DefaultMaxZAPFrameSize)
					if err != nil {
						return
					}
					msg, err := zaplib.Parse(rbuf)
					if err != nil {
						return
					}
					op, err := cloudzt.ReadOpRequest(msg)
					if err != nil {
						return
					}
					var resp cloudzt.OpResponse
					switch {
					case op.OpID == "POST /v1/iam/oauth/token":
						vals, _ := url.ParseQuery(string(op.Payload))
						if vals.Get("assertion") == saJWT {
							sawIAM.Store(true)
							resp = cloudzt.OpResponse{
								Status:  http.StatusOK,
								Headers: []cloudzt.HeaderPair{{Key: "Content-Type", Value: "application/json"}},
								Payload: []byte(`{"access_token":"` + iamJWT + `","token_type":"Bearer","expires_in":3600}`),
							}
						} else {
							resp = cloudzt.OpResponse{Status: http.StatusUnauthorized}
						}
					case strings.HasPrefix(op.OpID, "GET /v2/token"):
						wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("hanzo:"+iamJWT))
						matched := false
						for _, h := range op.Headers {
							if strings.EqualFold(h.Key, "Authorization") && h.Value == wantAuth {
								matched = true
							}
						}
						if matched {
							sawForge.Store(true)
							resp = cloudzt.OpResponse{
								Status:  http.StatusOK,
								Headers: []cloudzt.HeaderPair{{Key: "Content-Type", Value: "application/json"}},
								Payload: []byte(`{"token":"registry-pq-tok"}`),
							}
						} else {
							resp = cloudzt.OpResponse{Status: http.StatusUnauthorized}
						}
					default:
						resp = cloudzt.OpResponse{Status: http.StatusNotFound}
					}
					wbuf, err = cloudzt.WriteZapFrame(nc, wbuf, cloudzt.BuildOpResponseBytes(resp))
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()

	t.Setenv("HANZO_ZAP_TLS_CERT", cliCert)
	t.Setenv("HANZO_ZAP_TLS_KEY", cliKey)
	t.Setenv("HANZO_ZAP_TLS_CA", caPath)
	t.Setenv("ZAP_TLS_SERVER_NAME", cloudzt.MeshInternalSNI)
	t.Cleanup(func() { _ = cloudzt.PurePQZAPRoundTripper().Close() })

	cs := seedPullRefreshCluster(t, saJWT)
	setWiring(&fakeKube{cs: cs}, luxlog.NewNoOpLogger(), quick)

	addr := rawLn.Addr().String()
	params, _ := json.Marshal(ociPullRefreshParams{
		IAMURL:          "zap+native+pq://" + addr + "/v1/iam/oauth/token",
		FactoryTokenURL: "zap+native+pq://" + addr + "/v2/token?service=container_registry&scope=repository:hanzo-inc/cloud:pull",
	})
	summary, err := runOCIPullRefresh(context.Background(), params)
	if err != nil {
		t.Fatalf("runOCIPullRefresh over zap+native+pq://: %v", err)
	}
	if !sawIAM.Load() || !sawForge.Load() {
		t.Fatalf("expected both IAM and Forge calls over Pure Native PQ ZAP, sawIAM=%v sawForge=%v", sawIAM.Load(), sawForge.Load())
	}
	if !strings.Contains(summary, "refreshed 5 secrets") {
		t.Fatalf("unexpected summary: %q", summary)
	}
}
