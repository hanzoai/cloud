package cloud

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"hanzo.ai/authz"
)

// signAs signs an ordinary token naming issuer, under kid.
func signAs(t *testing.T, k *mldsa.PrivateKey, kid, issuer string) string {
	t.Helper()
	c := tokenClaims("hanzo-console", "acme", "", false, time.Now().Add(time.Hour))
	c.Issuer = issuer
	tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, c.Claims)
	tok.Header["kid"] = kid
	raw, err := tok.SignedString(k)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A token whose issuer keys cannot be fetched was not checked: 503, no strike.
// Once the keys answer, a token signed by another key is refused and counted.
func TestATokenWhoseKeysCannotBeFetchedIsUnavailable(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	other, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	var down atomic.Bool
	down.Store(true)
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(503)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{"kty": "AKP", "alg": authz.AlgMLDSA65, "kid": "k1", "use": "sig",
			"pub": base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())}}})
	}))
	t.Cleanup(keys.Close)
	sign := func(k *mldsa.PrivateKey, kid string) string { return signAs(t, k, kid, testIssuer) }

	get, strikes := uncheckedApp(t, newIdentityValidator(testIssuer, keys.URL, 0))
	refusedUnavailable(t, get, strikes, sign(key, "k1"))

	// A fresh boundary, as if the keys were asked for after the outage.
	down.Store(false)
	get, strikes = uncheckedApp(t, newIdentityValidator(testIssuer, keys.URL, 0))
	if status, _, body := get("/private", sign(key, "k1")); status != 200 {
		t.Errorf("keys back: %d %s", status, body)
	}
	for i, token := range []string{sign(other, "k1"), sign(other, "nobody")} {
		if status, _, body := get("/private", token); status != 401 || *strikes != i+1 {
			t.Errorf("forged %d: %d strikes=%d %s", i, status, *strikes, body)
		}
	}
}

// With no discovery document yet there are no keys to check against either.
func TestATokenWithNoDiscoveryDocumentIsUnavailable(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	p := newIdP(t)
	p.set(func(p *idp) { p.down = true })
	b, err := newBoundary([]string{p.url()}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	get, strikes := uncheckedApp(t, b)
	refusedUnavailable(t, get, strikes, signAs(t, key, "k1", p.srv.URL))
}

// publishes serves the key set the test last set and counts what it was asked.
func publishes(t *testing.T, delay time.Duration) (url string, set func(...map[string]any), asked *atomic.Int32) {
	t.Helper()
	var held atomic.Value
	held.Store([]map[string]any{})
	asked = new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		time.Sleep(delay)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": held.Load()})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func(keys ...map[string]any) { held.Store(keys) }, asked
}

func pqJWK(k *mldsa.PrivateKey, kid string) map[string]any {
	return map[string]any{"kty": "AKP", "alg": authz.AlgMLDSA65, "kid": kid, "use": "sig",
		"pub": base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())}
}

// A key published since the verifier last read the set is good at once.
func TestAKeyTheVerifierHasNotSeenIsAccepted(t *testing.T) {
	old, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	next, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	url, set, _ := publishes(t, 0)
	set(pqJWK(old, "k1"))
	get, strikes := uncheckedApp(t, newIdentityValidator(testIssuer, url, 0))
	if status, _, body := get("/private", signAs(t, old, "k1", testIssuer)); status != 200 {
		t.Fatalf("first key: %d %s", status, body)
	}
	set(pqJWK(old, "k1"), pqJWK(next, "k2"))
	for range 2 {
		if status, _, body := get("/private", signAs(t, next, "k2", testIssuer)); status != 200 || *strikes != 0 {
			t.Fatalf("new key: %d strikes=%d %s", status, *strikes, body)
		}
	}
}

// A key that is published and not accepted is refused for good, not asked to
// come back: a classical key, or an algorithm the verifier does not know.
func TestAPublishedKeyThatIsNotAcceptedIsRefused(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	classical, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaJWK := map[string]any{"kty": "RSA", "alg": "RS256", "kid": "r1", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(classical.N.Bytes()), "e": "AQAB"}
	signRSA := func() string {
		c := tokenClaims("hanzo-console", "acme", "", false, time.Now().Add(time.Hour))
		c.Issuer = testIssuer
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c.Claims)
		tok.Header["kid"] = "r1"
		raw, err := tok.SignedString(classical)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"XX999","kid":"k1"}`))
	_, rest, _ := strings.Cut(signAs(t, key, "k1", testIssuer), ".")

	// The classical key is in the set from the start, and only later.
	for _, late := range []bool{false, true} {
		url, set, _ := publishes(t, 0)
		if late {
			set(pqJWK(key, "k1"))
		} else {
			set(pqJWK(key, "k1"), rsaJWK)
		}
		get, strikes := uncheckedApp(t, newIdentityValidator(testIssuer, url, 0))
		if status, _, body := get("/private", signAs(t, key, "k1", testIssuer)); status != 200 {
			t.Fatalf("late=%v: %d %s", late, status, body)
		}
		set(pqJWK(key, "k1"), rsaJWK)
		for i, token := range []string{signRSA(), head + "." + rest} {
			if status, _, body := get("/private", token); status != 401 || *strikes != i+1 {
				t.Errorf("late=%v token %d: %d strikes=%d %s", late, i, status, *strikes, body)
			}
		}
	}
}

// Requests that need a set share one question, and a waiter leaves with its
// request.
func TestTheKeySetIsAskedOnce(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	url, set, asked := publishes(t, 500*time.Millisecond)
	set(pqJWK(key, "k1"))
	var p keyProbe
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if got := p.keys(gone, url); got != nil || time.Since(start) > 400*time.Millisecond {
		t.Errorf("a cancelled request waited %v and got %v", time.Since(start), got)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if got := p.keys(context.Background(), url); len(got["k1"]) != 1 {
				t.Errorf("shared answer: %v", got)
			}
		})
	}
	wg.Wait()
	if n := asked.Load(); n != 1 {
		t.Errorf("the set was asked %d times", n)
	}
}

// An issuer that accepts the connection and says nothing is waited for once, for
// keyWait in all.
func TestASilentIssuerIsNotWaitedForLong(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(silent.Close)
	t.Cleanup(func() { close(release) })
	v := newIdentityValidator(testIssuer, silent.URL, 0)
	start := time.Now()
	_, err = v.validate(signAs(t, key, "k1", testIssuer))
	if waited := time.Since(start); !errors.Is(err, errUnchecked) || waited > keyWait+time.Second {
		t.Errorf("after %v: %v", waited, err)
	}
}
