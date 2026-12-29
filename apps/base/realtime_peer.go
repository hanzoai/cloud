// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"hanzo.ai/base/apis"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	baseRealtimeGrantSubject  = "base:realtime:grant"
	baseRealtimeClientSubject = "base:realtime:client"
	realtimeForwardedHeader   = "X-Hanzo-Base-Realtime-Forwarded"
	realtimePeerCallTimeout   = 2 * time.Second
	realtimePostTimeout       = 15 * time.Second
	realtimeStreamBufBytes    = 4096

	realtimeGrantPrefix     = "rtg1."
	realtimeGrantTTL        = 30 * time.Second
	realtimeGrantSkew       = 5 * time.Second
	realtimeGrantOnceBucket = "base:rt:grant"
)

type realtimeGrantClaims struct {
	V   int    `json:"v"`
	JTI string `json:"jti"`
	Org string `json:"org"`
	Sub string `json:"sub"`
	Exp int64  `json:"exp"`
}

// realtimeGrantAuthority signs and verifies cluster-safe HMAC-SHA256 realtime
// stream grants so any replica can authenticate EventSource GET /v1/base/realtime
// minted on another pod, with strict TTL, org, subject, and single-use binding.
type realtimeGrantAuthority struct {
	key   []byte
	coord *coord.Coord
	now   func() time.Time

	mu    sync.Mutex
	spent map[string]int64
}

func resolveRealtimeGrantKey(deps cloud.Deps, co *coord.Coord) []byte {
	derive := func(secret []byte) []byte {
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte("hanzo base realtime grant v1"))
		return mac.Sum(nil)
	}
	if len(deps.MasterKey) > 0 {
		return derive(deps.MasterKey)
	}
	if raw := strings.TrimSpace(os.Getenv("CLOUD_KMS_MASTER_KEY_REF")); raw != "" {
		if k, err := base64.StdEncoding.DecodeString(raw); err == nil && len(k) > 0 {
			return derive(k)
		}
	}
	if co != nil && co.Shared() {
		return co.DeriveKey("hanzo base realtime grant v1")
	}
	ephemeral := make([]byte, 32)
	_, _ = rand.Read(ephemeral)
	return ephemeral
}

func newRealtimeGrantAuthority(deps cloud.Deps, co *coord.Coord) *realtimeGrantAuthority {
	return &realtimeGrantAuthority{
		key:   resolveRealtimeGrantKey(deps, co),
		coord: co,
		now:   time.Now,
		spent: make(map[string]int64),
	}
}

func (a *realtimeGrantAuthority) mac(signingInput string) []byte {
	m := hmac.New(sha256.New, a.key)
	m.Write([]byte(signingInput))
	return m.Sum(nil)
}

func (a *realtimeGrantAuthority) issue(jti, org, sub string) (string, error) {
	jti = strings.TrimSpace(jti)
	org = strings.TrimSpace(org)
	sub = strings.TrimSpace(sub)
	if jti == "" || org == "" || principal.OrgHasUnsafeRune(org) || sub == "" {
		return "", zip.ErrBadRequest("base: invalid realtime grant claims")
	}
	exp := a.now().Add(realtimeGrantTTL).UnixMilli()
	payload, err := json.Marshal(realtimeGrantClaims{
		V:   1,
		JTI: jti,
		Org: org,
		Sub: sub,
		Exp: exp,
	})
	if err != nil {
		return "", err
	}
	signingInput := realtimeGrantPrefix + base64.RawURLEncoding.EncodeToString(payload)
	sig := base64.RawURLEncoding.EncodeToString(a.mac(signingInput))
	return signingInput + "." + sig, nil
}

func (a *realtimeGrantAuthority) verify(token string) (realtimeGrantClaims, bool) {
	if a == nil || !strings.HasPrefix(token, realtimeGrantPrefix) {
		return realtimeGrantClaims{}, false
	}
	rest := strings.TrimPrefix(token, realtimeGrantPrefix)
	payloadB64, sigB64, ok := strings.Cut(rest, ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return realtimeGrantClaims{}, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || len(sig) != sha256.Size {
		return realtimeGrantClaims{}, false
	}
	expected := a.mac(realtimeGrantPrefix + payloadB64)
	if !hmac.Equal(sig, expected) {
		return realtimeGrantClaims{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return realtimeGrantClaims{}, false
	}
	var claims realtimeGrantClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return realtimeGrantClaims{}, false
	}
	if claims.V != 1 || claims.JTI == "" || claims.Org == "" || principal.OrgHasUnsafeRune(claims.Org) || claims.Sub == "" {
		return realtimeGrantClaims{}, false
	}
	nowMs := a.now().UnixMilli()
	maxExpMs := nowMs + int64((realtimeGrantTTL+realtimeGrantSkew)/time.Millisecond)
	if claims.Exp <= nowMs || claims.Exp > maxExpMs {
		return realtimeGrantClaims{}, false
	}
	return claims, true
}

func (a *realtimeGrantAuthority) spendOnce(jti string, expMs int64) bool {
	if a == nil || jti == "" {
		return false
	}
	nowMs := a.now().UnixMilli()
	if expMs <= nowMs {
		return false
	}
	if a.coord != nil && a.coord.Shared() {
		ttl := time.Duration(expMs-nowMs)*time.Millisecond + realtimeGrantSkew
		ctx, cancel := context.WithTimeout(context.Background(), realtimePeerCallTimeout)
		defer cancel()
		first, err := a.coord.Once(ctx, realtimeGrantOnceBucket, jti, ttl)
		if err == nil {
			return first
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, exp := range a.spent {
		if exp <= nowMs {
			delete(a.spent, k)
		}
	}
	if _, used := a.spent[jti]; used {
		return false
	}
	a.spent[jti] = expMs
	return true
}

func setQueryToken(c *zip.Ctx, tok string) {
	req := c.Fiber().Request()
	u := req.URI()
	qa := u.QueryArgs()
	if tok == "" {
		qa.Del("token")
	} else {
		qa.Set("token", tok)
	}
	qs := string(qa.QueryString())
	baseURI := string(req.Header.RequestURI())
	if i := strings.IndexByte(baseURI, '?'); i >= 0 {
		baseURI = baseURI[:i]
	}
	if baseURI == "" {
		baseURI = string(u.Path())
	}
	if qs != "" {
		req.SetRequestURI(baseURI + "?" + qs)
	} else {
		req.SetRequestURI(baseURI)
	}
}

type clientProbe struct {
	Org      string `json:"org"`
	ClientID string `json:"clientId"`
}

// realtimeRouter bridges Base SSE opens (`GET /v1/base/realtime?token=`) and
// subscription updates (`POST /v1/base/realtime`) across multi-replica pods
// when a grant or active SSE client lives on a peer pod.
type realtimeRouter struct {
	coord        *coord.Coord
	pool         *pool
	selfURL      string
	localGrantFn func(string) (string, bool)
	streamClient *http.Client
	postClient   *http.Client
	stopOnce     sync.Once
	unsub        []func()
}

func resolveRealtimeSelfURL() string {
	ip := strings.TrimSpace(os.Getenv("POD_IP"))
	if ip == "" {
		return ""
	}
	listen := strings.TrimSpace(env.Or("CLOUD_LISTEN", ":8080"))
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		port = "8080"
	}
	return "http://" + net.JoinHostPort(ip, port)
}

func newRealtimeRouter(co *coord.Coord, p *pool, selfURL string) *realtimeRouter {
	if co == nil || selfURL == "" {
		return nil
	}
	r := &realtimeRouter{
		coord:        co,
		pool:         p,
		selfURL:      strings.TrimRight(selfURL, "/"),
		localGrantFn: apis.StreamGrantOrg,
		streamClient: egress.ClientWithTransport(-1, nil),
		postClient:   egress.ClientWithTransport(realtimePostTimeout, nil),
	}
	unsubGrant := co.Serve(baseRealtimeGrantSubject, func(_ context.Context, _ string, body []byte) ([]byte, bool) {
		tok := strings.TrimSpace(string(body))
		if tok == "" {
			return nil, false
		}
		if _, ok := r.localGrant(tok); !ok {
			return nil, false
		}
		return []byte(r.selfURL), true
	})
	unsubClient := co.Serve(baseRealtimeClientSubject, func(_ context.Context, _ string, body []byte) ([]byte, bool) {
		var q clientProbe
		if err := json.Unmarshal(body, &q); err != nil || q.Org == "" || q.ClientID == "" {
			return nil, false
		}
		if !r.pool.hasRealtimeClient(q.Org, q.ClientID) {
			return nil, false
		}
		return []byte(r.selfURL), true
	})
	r.unsub = []func(){unsubGrant, unsubClient}
	return r
}

func (r *realtimeRouter) localGrant(token string) (string, bool) {
	if r != nil && r.localGrantFn != nil {
		return r.localGrantFn(token)
	}
	return apis.StreamGrantOrg(token)
}

func (r *realtimeRouter) stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() {
		for _, fn := range r.unsub {
			if fn != nil {
				fn()
			}
		}
	})
}

func (r *realtimeRouter) findGrantOwner(ctx context.Context, token string) (string, bool) {
	if r == nil || r.coord == nil || token == "" {
		return "", false
	}
	cctx, cancel := context.WithTimeout(ctx, realtimePeerCallTimeout)
	defer cancel()
	ans, ok, err := r.coord.Call(cctx, baseRealtimeGrantSubject, []byte(token))
	if err != nil || !ok {
		return "", false
	}
	peer := strings.TrimRight(strings.TrimSpace(string(ans.Body)), "/")
	if peer == "" || peer == r.selfURL {
		return "", false
	}
	return peer, true
}

func (r *realtimeRouter) findClientOwner(ctx context.Context, org, clientID string) (string, bool) {
	if r == nil || r.coord == nil || org == "" || clientID == "" {
		return "", false
	}
	body, err := json.Marshal(clientProbe{Org: org, ClientID: clientID})
	if err != nil {
		return "", false
	}
	cctx, cancel := context.WithTimeout(ctx, realtimePeerCallTimeout)
	defer cancel()
	ans, ok, err := r.coord.Call(cctx, baseRealtimeClientSubject, body)
	if err != nil || !ok {
		return "", false
	}
	peer := strings.TrimRight(strings.TrimSpace(string(ans.Body)), "/")
	if peer == "" || peer == r.selfURL {
		return "", false
	}
	return peer, true
}

func (r *realtimeRouter) proxyStream(c *zip.Ctx, peerURL string) (handled bool, err error) {
	reqCtx, reqCancel := context.WithCancel(context.Background())
	target := peerURL + c.Path()
	if rawQuery := string(c.Fiber().Request().URI().QueryString()); rawQuery != "" {
		target += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		reqCancel()
		return false, nil
	}
	copyForwardHeaders(c, req)
	resp, err := r.streamClient.Do(req)
	if err != nil {
		reqCancel()
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		_ = resp.Body.Close()
		reqCancel()
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			c.SetHeader("Content-Type", ct)
		}
		return true, c.Bytes(resp.StatusCode, body)
	}
	for _, k := range []string{"Content-Type", "Cache-Control", "X-Accel-Buffering"} {
		if v := resp.Header.Get(k); v != "" {
			c.SetHeader(k, v)
		}
	}
	if resp.Header.Get("Content-Type") == "" {
		c.SetHeader("Content-Type", "text/event-stream")
	}
	c.SetHeader("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	return true, c.SendStreamWriter(func(w *bufio.Writer) {
		defer reqCancel()
		defer resp.Body.Close()
		buf := make([]byte, realtimeStreamBufBytes)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
				if ferr := w.Flush(); ferr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	})
}

func (r *realtimeRouter) proxySubscribe(c *zip.Ctx, peerURL string, rawBody []byte) error {
	target := peerURL + c.Path()
	if rawQuery := string(c.Fiber().Request().URI().QueryString()); rawQuery != "" {
		target += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(c.Context(), http.MethodPost, target, bytes.NewReader(rawBody))
	if err != nil {
		return zip.Errorf(http.StatusBadGateway, "base realtime forward: %v", err)
	}
	copyForwardHeaders(c, req)
	resp, err := r.postClient.Do(req)
	if err != nil {
		return zip.Errorf(http.StatusBadGateway, "base realtime forward: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		c.SetHeader("Content-Type", ct)
	}
	return c.Bytes(resp.StatusCode, body)
}

func copyForwardHeaders(c *zip.Ctx, req *http.Request) {
	if host := string(c.Fiber().Request().Host()); host != "" {
		req.Host = host
	}
	for kBytes, vBytes := range c.Fiber().Request().Header.All() {
		k := string(kBytes)
		switch strings.ToLower(k) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
			"te", "trailers", "transfer-encoding", "upgrade", "content-length", "host":
			continue
		}
		req.Header.Add(k, string(vBytes))
	}
	req.Header.Set(realtimeForwardedHeader, "1")
}

func extractRealtimeClientID(body []byte) string {
	var in struct {
		ClientID string `json:"clientId"`
	}
	if len(body) == 0 || json.Unmarshal(body, &in) != nil {
		return ""
	}
	return strings.TrimSpace(in.ClientID)
}

// maybeProxyRealtime routes cross-pod EventSource opens (`GET /v1/base/realtime?token=`)
// and subscription requests (`POST /v1/base/realtime`) to the replica holding the grant or client.
func (s *subsystem) maybeProxyRealtime(c *zip.Ctx) (handled bool, err error) {
	if s == nil || s.realtime == nil || c.Header(realtimeForwardedHeader) != "" {
		return false, nil
	}
	if strings.TrimRight(c.Path(), "/") != apiPrefix+"/realtime" {
		return false, nil
	}
	switch c.Method() {
	case http.MethodGet:
		if _, ok := principal.Org(c); ok {
			return false, nil
		}
		tok := strings.TrimSpace(c.Query("token"))
		if tok == "" {
			return false, nil
		}
		lookupTok := tok
		if strings.HasPrefix(tok, realtimeGrantPrefix) {
			if s.grants == nil {
				return true, principal.Refused(c)
			}
			claims, ok := s.grants.verify(tok)
			if !ok {
				return true, principal.Refused(c)
			}
			lookupTok = claims.JTI
		}
		if _, ok := s.realtime.localGrant(lookupTok); ok {
			return false, nil
		}
		if peerURL, ok := s.realtime.findGrantOwner(c.Context(), lookupTok); ok {
			return s.realtime.proxyStream(c, peerURL)
		}
	case http.MethodPost:
		org, ok := principal.Org(c)
		if !ok {
			return false, nil
		}
		rawBody := c.Fiber().Body()
		clientID := extractRealtimeClientID(rawBody)
		if clientID == "" || s.pool.hasRealtimeClient(org, clientID) {
			return false, nil
		}
		if peerURL, ok := s.realtime.findClientOwner(c.Context(), org, clientID); ok {
			return true, s.realtime.proxySubscribe(c, peerURL, rawBody)
		}
	}
	return false, nil
}
