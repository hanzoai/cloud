package cloud

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"hanzo.ai/authz"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Refusals of one reason are one line with their count, and carry nothing of the
// error.
func TestARefusedTokenIsOneLinePerReason(t *testing.T) {
	var out lockedBuffer
	prior, every := slog.Default(), refusedEvery
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	refusedEvery = 50 * time.Millisecond
	t.Cleanup(func() { slog.SetDefault(prior); refusedEvery = every })
	// Other tests' refusals are still being counted; this one counts its own.
	refusedMu.Lock()
	clear(refusals)
	refusedMu.Unlock()

	for range 3 {
		logRefused(fmt.Errorf("token of alice@example.com: %w", jwt.ErrTokenExpired))
	}
	logRefused(errVoided)
	time.Sleep(200 * time.Millisecond)

	got := out.String()
	for _, want := range []string{"level=WARN", `reason=expired count=3`, `reason="voided by its account" count=1`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "alice") {
		t.Errorf("the line names somebody:\n%s", got)
	}
}

// A token's issuer and audience are reasons of their own. The issuer's refusal
// is the verifier's own, so this reads it from the verifier.
func TestARefusalNamesTheIssuerAndTheAudience(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	signed := jwt.NewWithClaims(authz.SigningMethodMLDSA65, jwt.MapClaims{"iss": "https://elsewhere.example", "exp": time.Now().Add(time.Hour).Unix()})
	signed.Header["kid"] = "k"
	token, err := signed.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	_, refused := authz.Verify(token, func(string) []crypto.PublicKey { return []crypto.PublicKey{key.Public()} }, []string{"https://id.example"})
	for want, err := range map[string]error{
		"unknown issuer": fmt.Errorf("identity: %w", refused),
		"wrong audience": fmt.Errorf("authz: %w", jwt.ErrTokenInvalidAudience),
		"wrong issuer":   fmt.Errorf("authz: %w", jwt.ErrTokenInvalidIssuer),
	} {
		if got := refusalReason(err); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}
