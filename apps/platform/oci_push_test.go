package platform

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeOCIRegistry struct {
	mu          sync.Mutex
	blobs       map[string][]byte
	manifests   map[string][]byte
	contentType map[string]string
	uploadSeq   atomic.Int64
	uploadPosts atomic.Int64
	tokenHits   atomic.Int64
	wantToken   string
}

func newFakeOCIRegistry(wantToken string) *fakeOCIRegistry {
	return &fakeOCIRegistry{
		blobs:       map[string][]byte{},
		manifests:   map[string][]byte{},
		contentType: map[string]string{},
		wantToken:   wantToken,
	}
}

func (f *fakeOCIRegistry) handler(baseURL func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			f.tokenHits.Add(1)
			auth := r.Header.Get("Authorization")
			if auth != "Bearer iam-secret" && !strings.HasPrefix(auth, "Basic ") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"token": f.wantToken})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+f.wantToken {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="oci.hanzo.ai",scope="repository:hanzoai/cloud:pull,push"`, baseURL()))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		p := strings.TrimPrefix(r.URL.Path, "/v2/")
		switch {
		case strings.Contains(p, "/blobs/uploads/"):
			if r.Method == http.MethodPost && strings.HasSuffix(p, "/blobs/uploads/") {
				f.uploadPosts.Add(1)
				repo := strings.TrimSuffix(p, "/blobs/uploads/")
				id := fmt.Sprintf("u-%d", f.uploadSeq.Add(1))
				w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/%s", repo, id))
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if r.Method == http.MethodPut {
				digest := r.URL.Query().Get("digest")
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				sum := sha256.Sum256(raw)
				got := "sha256:" + hex.EncodeToString(sum[:])
				if got != digest {
					http.Error(w, "digest mismatch", http.StatusBadRequest)
					return
				}
				f.mu.Lock()
				f.blobs[digest] = raw
				f.mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				return
			}
		case strings.Contains(p, "/blobs/"):
			idx := strings.LastIndex(p, "/blobs/")
			digest := p[idx+len("/blobs/"):]
			f.mu.Lock()
			data, ok := f.blobs[digest]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
		case strings.Contains(p, "/manifests/"):
			idx := strings.LastIndex(p, "/manifests/")
			repo := p[:idx]
			ref := p[idx+len("/manifests/"):]
			key := repo + "@" + ref
			if r.Method == http.MethodPut {
				raw, _ := io.ReadAll(r.Body)
				sum := sha256.Sum256(raw)
				digest := "sha256:" + hex.EncodeToString(sum[:])
				ct := r.Header.Get("Content-Type")
				f.mu.Lock()
				f.manifests[key] = raw
				f.manifests[repo+"@"+digest] = raw
				f.contentType[key] = ct
				f.contentType[repo+"@"+digest] = ct
				f.mu.Unlock()
				w.Header().Set("Docker-Content-Digest", digest)
				w.WriteHeader(http.StatusCreated)
				return
			}
			if r.Method == http.MethodGet {
				f.mu.Lock()
				raw, ok := f.manifests[key]
				ct := f.contentType[key]
				f.mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", ct)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(raw)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
}

func startPQTestTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost", "oci.zt"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		Certificates:     []tls.Certificate{cert},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, caPath
}

func TestPushOCIImage_EndToEndPurePQTLSAndLayerDedup(t *testing.T) {
	reg := newFakeOCIRegistry("exchanged-oci-jwt")
	var srv *httptest.Server
	srv, caPath := startPQTestTLSServer(t, reg.handler(func() string { return srv.URL }))

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "cloud")
	if err := os.WriteFile(bin, []byte("hanzo-cloud-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	www := filepath.Join(tmp, "www")
	if err := os.MkdirAll(www, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(www, "index.html"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := OCIPushOptions{
		Image:        u.Host + "/hanzoai/cloud:1.0.0",
		ExtraTags:    []string{"latest"},
		Files:        []OCIFileMapping{{Src: bin, Dst: "/usr/local/bin/cloud"}},
		Dirs:         []OCIFileMapping{{Src: www, Dst: "/srv/www"}},
		Entrypoint:   []string{"/usr/local/bin/cloud"},
		Env:          []string{"PORT=8080"},
		WorkingDir:   "/srv/www",
		User:         "1000:1000",
		Architecture: "amd64",
		Labels:       map[string]string{"org.opencontainers.image.version": "1.0.0"},
		BearerToken:  "iam-secret",
		CAPath:       caPath,
		PQTLSPath:    filepath.Join(tmp, "no-bundle"),
	}
	res1, err := PushOCIImage(context.Background(), opts)
	if err != nil {
		t.Fatalf("first PushOCIImage failed: %v", err)
	}
	if !strings.HasPrefix(res1.Digest, "sha256:") {
		t.Fatalf("digest = %q, want sha256:...", res1.Digest)
	}
	if got := reg.uploadPosts.Load(); got != 2 {
		t.Fatalf("first push uploadPosts = %d, want 2 (layer + config)", got)
	}
	if reg.tokenHits.Load() < 1 {
		t.Fatal("expected WWW-Authenticate Bearer token exchange")
	}

	// Second push of identical bytes deduplicates via HEAD (0 new blob uploads) and yields identical digest.
	opts.Image = u.Host + "/hanzoai/cloud:1.0.0-arm64"
	opts.ExtraTags = nil
	res2, err := PushOCIImage(context.Background(), opts)
	if err != nil {
		t.Fatalf("second PushOCIImage failed: %v", err)
	}
	if res2.Digest != res1.Digest {
		t.Fatalf("reproducible digest mismatch: %s vs %s", res1.Digest, res2.Digest)
	}
	if got := reg.uploadPosts.Load(); got != 2 {
		t.Fatalf("second push did not deduplicate blobs via HEAD: uploadPosts = %d, want 2", got)
	}

	// Multi-arch OCI Index push.
	idxRes, err := PushOCIIndex(context.Background(), OCIPushOptions{
		Image:       u.Host + "/hanzoai/cloud:multi",
		Index:       true,
		IndexFrom:   []string{"1.0.0", "1.0.0-arm64"},
		BearerToken: "iam-secret",
		CAPath:      caPath,
		PQTLSPath:   filepath.Join(tmp, "no-bundle"),
	})
	if err != nil || !strings.HasPrefix(idxRes.Digest, "sha256:") {
		t.Fatalf("PushOCIIndex = (%+v, %v), want valid sha256 digest", idxRes, err)
	}
}

func TestOCIPush_RewritesOCIHanzoAIToOCIZTAndPrefersMLKEM1024(t *testing.T) {
	base, host, err := resolveOCIRegistryBase(context.Background(), "oci.hanzo.ai", "", func(_ context.Context, h string) ([]string, error) {
		if h == "oci.zt" {
			return []string{"10.43.10.20"}, nil
		}
		return nil, errors.New("nxdomain")
	})
	if err != nil || base != "https://oci.zt" || host != "oci.zt" {
		t.Fatalf("resolveOCIRegistryBase = (%q, %q, %v), want (https://oci.zt, oci.zt, nil)", base, host, err)
	}
	if _, _, err := resolveOCIRegistryBase(context.Background(), "oci.hanzo.ai", "http", nil); err == nil {
		t.Fatal("expected plaintext non-loopback http:// rejection")
	}

	tlsCfg, err := newPurePQTLSConfig("oci.zt", "/nonexistent/ca.crt", "/nonexistent/dir")
	if err != nil {
		t.Fatal(err)
	}
	if tlsCfg.MinVersion != tls.VersionTLS13 || len(tlsCfg.CurvePreferences) == 0 || tlsCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("unexpected TLS config: min=%x curves=%v", tlsCfg.MinVersion, tlsCfg.CurvePreferences)
	}
}
