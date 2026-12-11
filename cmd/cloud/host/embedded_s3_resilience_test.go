// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/apps/kms"
	inthost "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/sdk/secret"
)

// toggleS3Server is a real local TCP server that toggles between resetting
// connections (SO_LINGER=0 -> "read: connection reset by peer") and serving
// minimal S3 bucket HEAD/PUT responses over HTTP without changing its address.
type toggleS3Server struct {
	ln      net.Listener
	down    atomic.Bool
	mu      sync.Mutex
	buckets map[string]bool
	resets  atomic.Int32
	srv     *http.Server
	handoff *chanListener
}

type chanListener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c, ok := <-l.conns:
		if !ok {
			return nil, net.ErrClosed
		}
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

func newToggleS3Server(t *testing.T, initiallyDown bool) *toggleS3Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake S3: %v", err)
	}
	s := &toggleS3Server{
		ln:      ln,
		buckets: make(map[string]bool),
		handoff: &chanListener{
			addr:   ln.Addr(),
			conns:  make(chan net.Conn, 64),
			closed: make(chan struct{}),
		},
	}
	s.down.Store(initiallyDown)
	s.srv = &http.Server{Handler: http.HandlerFunc(s.handleHTTP)}

	go func() { _ = s.srv.Serve(s.handoff) }()
	go s.acceptLoop()

	t.Cleanup(func() {
		_ = ln.Close()
		_ = s.handoff.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(ctx)
	})
	return s
}

func (s *toggleS3Server) Addr() string { return s.ln.Addr().String() }

func (s *toggleS3Server) SetDown(down bool) { s.down.Store(down) }

func (s *toggleS3Server) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		if s.down.Load() {
			s.resets.Add(1)
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = c.Close()
			continue
		}
		select {
		case s.handoff.conns <- c:
		case <-s.handoff.closed:
			_ = c.Close()
			return
		}
	}
}

func (s *toggleS3Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.Trim(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(trimmed, "/")

	s.mu.Lock()
	defer s.mu.Unlock()

	if key == "" {
		switch r.Method {
		case http.MethodHead:
			if s.buckets[bucket] {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		case http.MethodPut:
			s.buckets[bucket] = true
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodGet:
			if s.buckets[bucket] {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>`+bucket+`</Name><Contents></Contents></ListBucketResult>`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

// TestEmbeddedHostStartsWithS3DownAndWaitlistRecoversWithoutRestart reproduces
// the production circular S3 bootstrap failure end-to-end through the real
// hanzo-s3 driver and MountEmbedded:
//   - S3 resets every TCP connection at boot ("connection reset by peer")
//   - Cloud boots cleanly with all embedded plugins + CLOUD_BASE_EMBED=1 + KMS
//   - /healthz and /readyz return 200 while surfacing "base/waitlist" in absent
//   - Independent APIs (base/health, skills, commerce, IAM, KMS) remain functional
//   - /v1/waitlist/status answers honest 503 with Retry-After while S3 is down
//   - Once S3 recovers WITHOUT restarting Cloud, waitlist recovers automatically,
//     clears readiness, and serves non-503 responses.
func TestEmbeddedHostStartsWithS3DownAndWaitlistRecoversWithoutRestart(t *testing.T) {
	clearEmbeddedOverrides(t)

	s3Srv := newToggleS3Server(t, true)
	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("S3_ADMIN_ENDPOINT", s3Srv.Addr())
	t.Setenv("S3_ADMIN_ACCESS_KEY", "test-access-key")
	t.Setenv("S3_ADMIN_SECRET_KEY", "test-secret-key")
	t.Setenv("S3_SECURE", "false")
	t.Setenv("S3_REGION", "us-east-1")
	t.Setenv("CLOUD_KMS_MASTER_KEY_REF", base64.StdEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210")))

	_, embeddedPlugins := activeEmbedded(manifest.Apps)
	embeddedPlugins = append(embeddedPlugins, cloud.Plugin{
		Name:       "kms",
		Price:      cloud.Free,
		Use:        kms.Use,
		OwnsHealth: true,
	})

	app := zip.New(endpointConfig())
	health(app)

	emb, err := inthost.MountEmbedded(embeddedPlugins, inthost.EmbeddedOptions{
		Logger: app.Logger(),
	})
	if err != nil {
		t.Fatalf("MountEmbedded must succeed when S3 resets connections at boot: %v", err)
	}
	app.Use(emb.Routes)
	app.OnShutdown(emb.Shutdown)
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		for _, p := range embeddedPlugins {
			readiness.Clear(p.Name)
		}
		readiness.Clear("base/waitlist")
	})

	if s3Srv.resets.Load() == 0 {
		t.Fatal("expected real S3 connection reset during boot probe")
	}

	// 1. /healthz and /readyz return 200 and surface base/waitlist degradation.
	for _, probe := range []string{"/healthz", "/readyz"} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, probe, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", probe, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200 (non-vital waitlist degradation must not fail host probes): %s", probe, resp.StatusCode, body)
		}
		var out probeOut
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode %s: %v (%s)", probe, err, body)
		}
		if out.Absent["base/waitlist"] == "" {
			t.Fatalf("GET %s absent = %+v, want base/waitlist recorded while S3 is down", probe, out.Absent)
		}
	}

	// 2. Independent APIs stay functional while S3 is completely down.
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/v1/base/health", http.StatusOK},
		{"/.well-known/agent-skills/index.json", http.StatusOK},
		{"/v1/commerce/health", http.StatusOK},
		{"/v1/kms/health", http.StatusOK},
	} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, tc.path, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("GET %s = %d, want %d: %s", tc.path, resp.StatusCode, tc.want, body)
		}
	}

	// IAM health endpoint is reachable (mounted cleanly, unaffected by S3).
	iamResp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/health", nil))
	if err != nil {
		t.Fatalf("GET /v1/iam/health: %v", err)
	}
	_ = iamResp.Body.Close()
	if iamResp.StatusCode != http.StatusOK && iamResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /v1/iam/health = %d, want 200 or 503 (cleanly mounted)", iamResp.StatusCode)
	}

	// Embedded KMS seals and reads secrets cleanly with zero dependency on S3.
	if emb.Deps.KMS == nil {
		t.Fatal("emb.Deps.KMS is nil; expected live embedded KMS client")
	}
	if err := emb.Deps.KMS.PutSecret(context.Background(), "/orgs/acme/BOOT_CHECK", []byte("ok")); err != nil {
		t.Fatalf("KMS.PutSecret while S3 down failed: %v", err)
	}
	gotSecret, err := emb.Deps.KMS.GetSecret(context.Background(), "/orgs/acme/BOOT_CHECK")
	if err != nil || string(gotSecret) != "ok" {
		t.Fatalf("KMS.GetSecret while S3 down = (%q, %v), want (\"ok\", nil)", string(gotSecret), err)
	}

	// 3. Degraded waitlist route returns honest 503 with Retry-After while S3 is down.
	wlDownResp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/waitlist/status", nil), zip.TestConfig{Timeout: 15 * time.Second})
	if err != nil {
		t.Fatalf("GET /v1/waitlist/status (S3 down): %v", err)
	}
	wlDownBody, _ := io.ReadAll(wlDownResp.Body)
	_ = wlDownResp.Body.Close()
	if wlDownResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /v1/waitlist/status while S3 down = %d, want 503: %s", wlDownResp.StatusCode, wlDownBody)
	}
	if wlDownResp.Header.Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on degraded 503 waitlist response")
	}

	// 4. Bring S3 back online WITHOUT restarting Cloud; waitlist recovers automatically.
	s3Srv.SetDown(false)

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if readiness.Degradations()["base/waitlist"] == "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if reason := readiness.Degradations()["base/waitlist"]; reason != "" {
		t.Fatalf("waitlist did not recover after S3 came online; readiness[\"base/waitlist\"] = %q", reason)
	}

	wlUpResp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/waitlist/status", nil), zip.TestConfig{Timeout: 15 * time.Second})
	if err != nil {
		t.Fatalf("GET /v1/waitlist/status (S3 up): %v", err)
	}
	wlUpBody, _ := io.ReadAll(wlUpResp.Body)
	_ = wlUpResp.Body.Close()
	if wlUpResp.StatusCode == http.StatusServiceUnavailable {
		t.Fatalf("GET /v1/waitlist/status after S3 recovery still returned 503: %s", wlUpBody)
	}

	// /healthz no longer lists base/waitlist in absent.
	hzResp, err := app.Test(httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if err != nil {
		t.Fatalf("GET /healthz post-recovery: %v", err)
	}
	hzBody, _ := io.ReadAll(hzResp.Body)
	_ = hzResp.Body.Close()
	var hz probeOut
	if err := json.Unmarshal(hzBody, &hz); err != nil {
		t.Fatalf("decode post-recovery /healthz: %v (%s)", err, hzBody)
	}
	if hz.Absent["base/waitlist"] != "" {
		t.Fatalf("post-recovery /healthz still reports base/waitlist absent: %+v", hz.Absent)
	}
}

// TestEmbeddedKMSUnavailableFailsClosedOnSecretOperations proves that when
// embedded KMS cannot open (e.g. reader role with no hydrated store) or lacks a
// master key, the Cloud host stays up for sibling surfaces while KMS health
// answers 503 and every secret operation fails closed.
func TestEmbeddedKMSUnavailableFailsClosedOnSecretOperations(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_SQL_DSN", "")
	// Reader role on an empty DataDir causes newEmbeddedClient to refuse open;
	// pickKMSClient must fail closed to secret.Disabled() while MountEmbedded
	// keeps sibling surfaces healthy.
	t.Setenv("CLOUD_ROLE", "reader")

	plugins := []cloud.Plugin{
		embeddedRegistry["skills"],
		{
			Name:       "kms",
			Price:      cloud.Free,
			Use:        kms.Use,
			OwnsHealth: true,
		},
	}

	app := zip.New(endpointConfig())
	health(app)

	emb, err := inthost.MountEmbedded(plugins, inthost.EmbeddedOptions{
		Logger: app.Logger(),
	})
	if err != nil {
		t.Fatalf("MountEmbedded(skills, unavailable kms): %v", err)
	}
	app.Use(emb.Routes)
	app.OnShutdown(emb.Shutdown)
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		for _, p := range plugins {
			readiness.Clear(p.Name)
		}
	})

	// Host and sibling routes remain healthy.
	for _, path := range []string{"/healthz", "/.well-known/agent-skills/index.json"} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
		}
	}

	// KMS health reports 503 when unavailable.
	kmsHealth, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/kms/health", nil))
	if err != nil {
		t.Fatalf("GET /v1/kms/health: %v", err)
	}
	_ = kmsHealth.Body.Close()
	if kmsHealth.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /v1/kms/health when KMS unavailable = %d, want 503", kmsHealth.StatusCode)
	}

	// Secret HTTP routes are not served when KMS is unavailable (fail closed).
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/kms/secrets"},
		{http.MethodPost, "/v1/kms/secrets"},
	} {
		resp, err := app.Test(httptest.NewRequest(tc.method, tc.path, nil))
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("%s %s answered 200 when KMS is unavailable; must fail closed", tc.method, tc.path)
		}
	}

	// Every in-process secret operation fails closed with secret.ErrDisabled.
	ctx := context.Background()
	if err := emb.Deps.KMS.PutSecret(ctx, "/orgs/acme/API_KEY", []byte("secret-val")); !errors.Is(err, secret.ErrDisabled) {
		t.Fatalf("KMS.PutSecret when unavailable = %v, want secret.ErrDisabled", err)
	}
	if val, err := emb.Deps.KMS.GetSecret(ctx, "/orgs/acme/API_KEY"); !errors.Is(err, secret.ErrDisabled) || len(val) != 0 {
		t.Fatalf("KMS.GetSecret when unavailable = (%q, %v), want empty + secret.ErrDisabled", string(val), err)
	}
	if err := emb.Deps.KMS.DeleteSecret(ctx, "/orgs/acme/API_KEY"); !errors.Is(err, secret.ErrDisabled) {
		t.Fatalf("KMS.DeleteSecret when unavailable = %v, want secret.ErrDisabled", err)
	}
	if sig, err := emb.Deps.KMS.Sign(ctx, "/orgs/acme/SIGN_KEY", []byte("payload")); !errors.Is(err, secret.ErrDisabled) || len(sig) != 0 {
		t.Fatalf("KMS.Sign when unavailable = (%x, %v), want empty + secret.ErrDisabled", sig, err)
	}

	// Unkeyed KMS client also fails closed on every secret operation (never plaintext downgrade).
	unkeyed, err := kms.New(kms.Config{DataDir: t.TempDir(), MasterKeyB64: ""}, app.Logger())
	if err != nil {
		t.Fatalf("kms.New unkeyed: %v", err)
	}
	t.Cleanup(func() { _ = unkeyed.Close() })
	if unkeyed.Ready() {
		t.Fatal("unkeyed KMS client reported Ready()=true")
	}
	if err := unkeyed.PutSecret(ctx, "/orgs/acme/API_KEY", []byte("secret-val")); !errors.Is(err, kms.ErrMasterKeyMissing) {
		t.Fatalf("unkeyed PutSecret = %v, want ErrMasterKeyMissing", err)
	}
	if val, err := unkeyed.GetSecret(ctx, "/orgs/acme/API_KEY"); !errors.Is(err, kms.ErrMasterKeyMissing) || len(val) != 0 {
		t.Fatalf("unkeyed GetSecret = (%q, %v), want empty + ErrMasterKeyMissing", string(val), err)
	}
}
