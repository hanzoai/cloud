// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/base/core"
	"hanzo.ai/base/tools/security"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// iam stands in for Hanzo IAM: it signs pure-PQ MLDSA65 tokens and serves the
// keys a Base checks them against, at the address cloud derives from the issuer.
type iam struct {
	key    *mldsa65.PrivateKey
	issuer string
}

func newIAM(t *testing.T) *iam {
	t.Helper()
	pub, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := map[string]any{"keys": []map[string]any{{
		"kty": "MLDSA", "kid": "iam-test", "alg": security.AlgMLDSA65, "use": "sig",
		"x": base64.RawURLEncoding.EncodeToString(pub.Bytes()),
	}}}
	// an address of its own: a JWKS document is cached by address, and a closed
	// test server's port is soon another's
	path := "/" + rand.Text()
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == path+cloud.WellKnown {
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": ts.URL + path, "jwks_uri": ts.URL + path + "/jwks"})
			return
		}
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	t.Cleanup(ts.Close)
	return &iam{key: priv, issuer: ts.URL + path}
}

func (i *iam) token(t *testing.T, sub, org, role string) string {
	t.Helper()
	jt := jwt.NewWithClaims(security.SigningMethodMLDSA65, jwt.MapClaims{
		"sub": sub, "iss": i.issuer, "email": sub + "@test", "name": sub,
		"owner": org,
		"orgs":  []any{map[string]any{"org": org, "role": role}},
		"iat":   time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	jt.Header["kid"] = "iam-test"
	s, err := jt.SignedString(i.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// serveBases mounts the subsystem against i and serves it on a loopback port.
func serveBases(t *testing.T, i *iam) string {
	t.Helper()
	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("BASE_API_PREFIX", apiPrefix)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	app := zip.New(zip.Config{Logger: luxlog.New("test"), ReadBufferSize: 32 << 10})
	if err := Use(app, cloud.Deps{Discovery: i.issuer + cloud.WellKnown}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	mounted.pool.changes = nil
	return "http://" + listen(t, app)
}

// call is a request as the gateway forwards one: the validated principal in the
// identity headers, the caller's own bearer beside them.
func call(t *testing.T, method, url, org, token string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	rq, _ := http.NewRequest(method, url, r)
	if body != nil {
		rq.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		rq.Header.Set("X-Org-Id", org)
		rq.Header.Set("X-User-Id", "u_"+org)
	}
	if token != "" {
		rq.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// sse reads a stream's events by name.
type sse struct {
	events chan [2]string // name, data
}

func openStream(t *testing.T, url string) (*sse, int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rq, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, resp.StatusCode
	}
	s := &sse{events: make(chan [2]string, 16)}
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		var name, data string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event:"):
				name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			case line == "":
				if name != "" {
					s.events <- [2]string{name, data}
				}
				name, data = "", ""
			}
		}
	}()
	return s, http.StatusOK
}

func (s *sse) next(t *testing.T, name string) string {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev := <-s.events:
			if ev[0] == name {
				return ev[1]
			}
		case <-timeout:
			t.Fatalf("no %q event on the stream", name)
			return ""
		}
	}
}

// A browser opens an org's realtime stream with EventSource, which sends no
// header, so the gateway forwards no principal for it. The grant the org's Base
// minted names the org, and the stream is served by that Base: a record written
// there reaches the subscriber.
func TestARealtimeStreamReachesTheOrgsBase(t *testing.T) {
	i := newIAM(t)
	base := serveBases(t, i)
	token := i.token(t, "ann", "acme", "member")

	app, err := mounted.pool.appFor("acme")
	if err != nil {
		t.Fatal(err)
	}
	notes := core.NewBaseCollection("notes")
	member := `@request.auth.id != ""`
	notes.ListRule, notes.ViewRule = &member, &member
	notes.Fields.Add(&core.TextField{Name: "title"})
	if err := app.Save(notes); err != nil {
		t.Fatal(err)
	}

	code, body := call(t, http.MethodPost, base+"/v1/base/realtime/token", "acme", token, nil)
	if code != http.StatusOK {
		t.Fatalf("grant: %d %s", code, body)
	}
	var grant struct{ Token string }
	_ = json.Unmarshal(body, &grant)

	stream, code := openStream(t, base+"/v1/base/realtime?token="+grant.Token)
	if code != http.StatusOK {
		t.Fatalf("the stream did not open: %d", code)
	}
	var connect struct{ ClientId string }
	_ = json.Unmarshal([]byte(stream.next(t, "CONNECT")), &connect)

	code, body = call(t, http.MethodPost, base+"/v1/base/realtime", "acme", token,
		map[string]any{"clientId": connect.ClientId, "subscriptions": []string{"notes/*"}})
	if code != http.StatusNoContent {
		t.Fatalf("subscribe: %d %s", code, body)
	}

	r := core.NewRecord(notes)
	r.Set("title", "live")
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	ev := stream.next(t, "notes/*")
	if !strings.Contains(ev, `"action":"create"`) || !strings.Contains(ev, `"title":"live"`) {
		t.Fatalf("event: %s", ev)
	}

	// A grant opens one stream once.
	if _, code := openStream(t, base+"/v1/base/realtime?token="+grant.Token); code == http.StatusOK {
		t.Fatal("a spent grant opened a second stream")
	}
	// No grant and no principal is no stream at all.
	if _, code := openStream(t, base+"/v1/base/realtime"); code == http.StatusOK {
		t.Fatal("a stream opened with nothing to say whose Base it reads")
	}
}

// A token acting in another org is refused by the org's Base itself, whatever
// routed the request to it.
func TestAnOrgsBaseRefusesAnotherOrgsToken(t *testing.T) {
	i := newIAM(t)
	base := serveBases(t, i)
	zoo := i.token(t, "zed", "zoo", "owner")

	code, body := call(t, http.MethodGet, base+"/v1/base/collections/users/records", "acme", zoo, nil)
	if code != http.StatusForbidden {
		t.Fatalf("acme's Base answered zoo's token with %d %s", code, body)
	}
}

// TestMultiReplicaRealtimeGrantAndSubscribe verifies cross-pod SSE forwarding:
// Pod A mints the grant, Pod B serves the EventSource GET by streaming from Pod A,
// and Pod C forwards the POST subscription update to Pod A where the SSE client lives.
func TestMultiReplicaRealtimeGrantAndSubscribe(t *testing.T) {
	i := newIAM(t)
	mem := coord.NewMemory()
	leases := coord.NewLeases()
	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("BASE_API_PREFIX", apiPrefix)

	startPod := func(name string) (*subsystem, string) {
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		co := mem.Replica(name, 3, leases)
		t.Cleanup(func() { co.Close(context.Background()) })

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen(%s): %v", name, err)
		}
		baseURL := "http://" + ln.Addr().String()
		app := zip.New(zip.Config{Logger: luxlog.New("test"), ReadBufferSize: 32 << 10})
		s, err := use(app, cloud.Deps{Discovery: i.issuer + cloud.WellKnown}, co, baseURL)
		if err != nil {
			_ = ln.Close()
			t.Fatalf("use(%s): %v", name, err)
		}
		s.pool.changes = nil
		f := app.Fiber()
		go func() { _ = f.Listener(ln) }()
		t.Cleanup(func() {
			_ = f.ShutdownWithTimeout(2 * time.Second)
			_ = s.shutdown()
		})
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if c, derr := net.DialTimeout("tcp", ln.Addr().String(), 200*time.Millisecond); derr == nil {
				_ = c.Close()
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		return s, baseURL
	}

	podA, urlA := startPod("cloud-0")
	podB, urlB := startPod("cloud-1")
	podC, urlC := startPod("cloud-2")

	// Separate processes would not share base's in-process streamGrants singleton, so
	// force Pod B & Pod C to miss locally and resolve Pod A via coord.
	podB.realtime.localGrantFn = func(string) (string, bool) { return "", false }
	podC.realtime.localGrantFn = func(string) (string, bool) { return "", false }

	appA, err := podA.pool.appFor("acme")
	if err != nil {
		t.Fatal(err)
	}
	notes := core.NewBaseCollection("notes")
	member := `@request.auth.id != ""`
	notes.ListRule, notes.ViewRule = &member, &member
	notes.Fields.Add(&core.TextField{Name: "title"})
	if err := appA.Save(notes); err != nil {
		t.Fatal(err)
	}

	token := i.token(t, "ann", "acme", "member")
	code, body := call(t, http.MethodPost, urlA+"/v1/base/realtime/token", "acme", token, nil)
	if code != http.StatusOK {
		t.Fatalf("grant on podA: %d %s", code, body)
	}
	var grant struct{ Token string }
	_ = json.Unmarshal(body, &grant)

	// Open the SSE stream through Pod B (different replica than minter Pod A).
	stream, code := openStream(t, urlB+"/v1/base/realtime?token="+grant.Token)
	if code != http.StatusOK {
		t.Fatalf("stream via podB did not open: %d", code)
	}
	var connect struct{ ClientId string }
	_ = json.Unmarshal([]byte(stream.next(t, "CONNECT")), &connect)

	// Subscribe through Pod C (neither the minter nor the SSE holder).
	code, body = call(t, http.MethodPost, urlC+"/v1/base/realtime", "acme", token,
		map[string]any{"clientId": connect.ClientId, "subscriptions": []string{"notes/*"}})
	if code != http.StatusNoContent {
		t.Fatalf("subscribe via podC: %d %s", code, body)
	}

	r := core.NewRecord(notes)
	r.Set("title", "cross-pod-live")
	if err := appA.Save(r); err != nil {
		t.Fatal(err)
	}
	ev := stream.next(t, "notes/*")
	if !strings.Contains(ev, `"action":"create"`) || !strings.Contains(ev, `"title":"cross-pod-live"`) {
		t.Fatalf("cross-pod event: %s", ev)
	}
}

// TestStatelessRealtimeGrantAcrossPodsWithoutPeerProxy verifies that HMAC-SHA256
// cluster-signed stream grants minted on Pod A authenticate EventSource GET
// /v1/base/realtime on Pod B even when peer proxying (POD_IP / Coord) is absent,
// enforce single-use across pods, and reject tampered, wrong-key, or expired tokens.
func TestStatelessRealtimeGrantAcrossPodsWithoutPeerProxy(t *testing.T) {
	i := newIAM(t)
	master := bytes.Repeat([]byte{0x42}, 32)
	mem := coord.NewMemory()
	leases := coord.NewLeases()
	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("BASE_API_PREFIX", apiPrefix)
	t.Setenv("POD_IP", "")

	startStatelessPod := func(name string, co *coord.Coord, key []byte) (*subsystem, string) {
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen(%s): %v", name, err)
		}
		baseURL := "http://" + ln.Addr().String()
		app := zip.New(zip.Config{Logger: luxlog.New("test"), ReadBufferSize: 32 << 10})
		// selfURL == "" forces s.realtime == nil (no peer proxy at all).
		s, err := use(app, cloud.Deps{Discovery: i.issuer + cloud.WellKnown, MasterKey: key}, co, "")
		if err != nil {
			_ = ln.Close()
			t.Fatalf("use(%s): %v", name, err)
		}
		s.pool.changes = nil
		f := app.Fiber()
		go func() { _ = f.Listener(ln) }()
		t.Cleanup(func() {
			_ = f.ShutdownWithTimeout(2 * time.Second)
			_ = s.shutdown()
		})
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if c, derr := net.DialTimeout("tcp", ln.Addr().String(), 200*time.Millisecond); derr == nil {
				_ = c.Close()
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		return s, baseURL
	}

	coA := mem.Replica("cloud-0", 3, leases)
	coB := mem.Replica("cloud-1", 3, leases)
	t.Cleanup(func() {
		coA.Close(context.Background())
		coB.Close(context.Background())
	})

	podA, urlA := startStatelessPod("pod-a", coA, master)
	podB, urlB := startStatelessPod("pod-b", coB, master)
	if podA.realtime != nil || podB.realtime != nil {
		t.Fatalf("expected nil realtimeRouter when selfURL is empty")
	}

	setupNotes := func(s *subsystem) *core.Collection {
		app, err := s.pool.appFor("acme")
		if err != nil {
			t.Fatal(err)
		}
		notes := core.NewBaseCollection("notes")
		member := `@request.auth.id != ""`
		notes.ListRule, notes.ViewRule = &member, &member
		notes.Fields.Add(&core.TextField{Name: "title"})
		if err := app.Save(notes); err != nil {
			t.Fatal(err)
		}
		return notes
	}
	_ = setupNotes(podA)
	notesB := setupNotes(podB)
	appB, _ := podB.pool.appFor("acme")

	token := i.token(t, "ann", "acme", "member")
	code, body := call(t, http.MethodPost, urlA+"/v1/base/realtime/token", "acme", token, nil)
	if code != http.StatusOK {
		t.Fatalf("mint grant on podA: %d %s", code, body)
	}
	var grant struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(body, &grant)
	if !strings.HasPrefix(grant.Token, realtimeGrantPrefix) {
		t.Fatalf("expected %s token, got %q", realtimeGrantPrefix, grant.Token)
	}

	// Pod B never saw the mint request and has no peer proxy, yet validates and
	// opens the SSE stream directly without Base's spendGrant returning 401.
	stream, code := openStream(t, urlB+"/v1/base/realtime?token="+grant.Token)
	if code != http.StatusOK {
		t.Fatalf("stateless stream on podB did not open: %d", code)
	}
	var connect struct {
		ClientId string `json:"clientId"`
	}
	_ = json.Unmarshal([]byte(stream.next(t, "CONNECT")), &connect)
	if connect.ClientId == "" {
		t.Fatal("expected non-empty clientId in CONNECT event")
	}

	code, body = call(t, http.MethodPost, urlB+"/v1/base/realtime", "acme", token,
		map[string]any{"clientId": connect.ClientId, "subscriptions": []string{"notes/*"}})
	if code != http.StatusNoContent {
		t.Fatalf("subscribe on podB: %d %s", code, body)
	}

	r := core.NewRecord(notesB)
	r.Set("title", "stateless-live")
	if err := appB.Save(r); err != nil {
		t.Fatal(err)
	}
	ev := stream.next(t, "notes/*")
	if !strings.Contains(ev, `"action":"create"`) || !strings.Contains(ev, `"title":"stateless-live"`) {
		t.Fatalf("stateless event: %s", ev)
	}

	// Replay protection across pods (same token rejected on both Pod B and Pod A).
	if _, code := openStream(t, urlB+"/v1/base/realtime?token="+grant.Token); code != http.StatusUnauthorized {
		t.Fatalf("replayed grant on podB = %d, want 401", code)
	}
	if _, code := openStream(t, urlA+"/v1/base/realtime?token="+grant.Token); code != http.StatusUnauthorized {
		t.Fatalf("replayed grant on podA = %d, want 401", code)
	}

	// Tampered signature, wrong master key, and expired grant all fail closed (401).
	code, body = call(t, http.MethodPost, urlA+"/v1/base/realtime/token", "acme", token, nil)
	if code != http.StatusOK {
		t.Fatalf("second mint: %d %s", code, body)
	}
	var grant2 struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(body, &grant2)
	tampered := grant2.Token[:len(grant2.Token)-1]
	if grant2.Token[len(grant2.Token)-1] == 'a' {
		tampered += "b"
	} else {
		tampered += "a"
	}
	if _, code := openStream(t, urlB+"/v1/base/realtime?token="+tampered); code != http.StatusUnauthorized {
		t.Fatalf("tampered grant = %d, want 401", code)
	}

	// Expired token generated 31s in the past -> 401.
	now := time.Now().Add(-31 * time.Second)
	podA.grants.now = func() time.Time { return now }
	expiredTok, err := podA.grants.issue("expired-jti", "acme", "ann")
	podA.grants.now = time.Now
	if err != nil {
		t.Fatal(err)
	}
	if _, code := openStream(t, urlB+"/v1/base/realtime?token="+expiredTok); code != http.StatusUnauthorized {
		t.Fatalf("expired grant = %d, want 401", code)
	}

	// Isolated Pod C with a different MasterKey and coord.Alone() rejects Pod A's grant (401),
	// whereas Pod D with the same MasterKey and coord.Alone() (no shared KV) accepts a fresh grant!
	_, urlWrongKey := startStatelessPod("pod-wrong-key", coord.Alone(), bytes.Repeat([]byte{0x99}, 32))
	if _, code := openStream(t, urlWrongKey+"/v1/base/realtime?token="+grant2.Token); code != http.StatusUnauthorized {
		t.Fatalf("wrong-key grant = %d, want 401", code)
	}
	podIsolatedMatch, urlIsolatedMatch := startStatelessPod("pod-isolated-match", coord.Alone(), master)
	_ = setupNotes(podIsolatedMatch)
	if _, code := openStream(t, urlIsolatedMatch+"/v1/base/realtime?token="+grant2.Token); code != http.StatusOK {
		t.Fatalf("isolated pod with matching MasterKey = %d, want 200", code)
	}
	if _, code := openStream(t, urlIsolatedMatch+"/v1/base/realtime?token="+grant2.Token); code != http.StatusUnauthorized {
		t.Fatalf("replayed grant on isolated pod = %d, want 401", code)
	}
}

// listen serves app on a loopback port and returns its address once it accepts.
// zip runs on fasthttp, which httptest.Server cannot serve.
func listen(t *testing.T, app *zip.App) string {
	t.Helper()
	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(2 * time.Second) })

	addr := ln.Addr().String()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, derr := net.DialTimeout("tcp", addr, 200*time.Millisecond); derr == nil {
			_ = c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return addr
}
