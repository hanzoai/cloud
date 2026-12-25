package cloud

import (
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
