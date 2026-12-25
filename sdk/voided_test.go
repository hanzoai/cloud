package cloud

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"hanzo.ai/authz"

	"hanzo.ai/cloud/sdk/iam"
)

// iamFake answers the boundary's question about one subject.
type iamFake struct {
	mu    sync.Mutex
	out   iam.VoidedOut
	err   error
	hang  chan struct{} // closed to let a held question go
	asked atomic.Int32
}

func (f *iamFake) set(out iam.VoidedOut, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.out, f.err = out, err
}

func (f *iamFake) ask(context.Context, string) (*iam.VoidedOut, error) {
	f.asked.Add(1)
	if f.hang != nil {
		<-f.hang
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.out
	return &out, f.err
}

// aged makes subject's answer and failure that much older, and waits out any
// question under way.
func aged(v *voidedCache, subject string, by time.Duration) {
	settled(v, subject)
	v.mu.Lock()
	defer v.mu.Unlock()
	e := v.subjects[subject]
	if !e.answered.IsZero() {
		e.answered = e.answered.Add(-by)
	}
	if !e.failed.IsZero() {
		e.failed = e.failed.Add(-by)
	}
}

func settled(v *voidedCache, subject string) {
	v.mu.Lock()
	var wait chan struct{}
	if e := v.subjects[subject]; e != nil {
		wait = e.asking
	}
	v.mu.Unlock()
	if wait != nil {
		<-wait
	}
}

// voidedBoundary is a boundary asking f, a token of u-acme it verifies, and the
// signer of its issuer.
func voidedBoundary(t *testing.T, f *iamFake) (*Boundary, string, func(idClaims) string) {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{"kty": "AKP", "alg": authz.AlgMLDSA65, "kid": "k1", "use": "sig",
			"pub": base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())}}})
	}))
	t.Cleanup(keys.Close)
	sign := func(c idClaims) string {
		tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, c.Claims)
		tok.Header["kid"] = "k1"
		raw, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	v := newIdentityValidator(testIssuer, keys.URL, 0)
	v.voided.ask = f.ask
	return v, sign(tokenClaims("hanzo-app", "acme", "a@acme.example", false, time.Now().Add(time.Hour))), sign
}

// A token its account voids is refused once the answer held is voidedTTL old,
// and one in use is renewed before that; a remembered verification is no shelter.
func TestAVoidedTokenIsRefused(t *testing.T) {
	f := &iamFake{out: iam.VoidedOut{Found: true}}
	v, tok, _ := voidedBoundary(t, f)
	ctx := context.Background()
	admit := func() error { _, err := v.admitted(ctx, tok); return err }
	if err := admit(); err != nil {
		t.Fatal(err)
	}
	f.set(iam.VoidedOut{Found: true, Before: time.Now().Unix()}, nil)
	if err := admit(); err != nil {
		t.Fatalf("within the answer's life: %v", err)
	}
	aged(&v.voided, "u-acme", voidedTTL)
	if err := admit(); !errors.Is(err, jwt.ErrTokenExpired) || !errors.Is(err, errVoided) {
		t.Fatalf("after it: %v", err)
	}
	if n := f.asked.Load(); n != 2 {
		t.Errorf("asked %d times, want 2", n)
	}

	app, got := newIdentityApp(t, v)
	probe(t, app, bearer(tok))
	if got.org != "" || got.user != "" {
		t.Errorf("a voided token carried %+v", *got)
	}
	tv := &TokenValidator{v: v}
	if _, err := tv.Validate(tok); !errors.Is(err, errVoided) {
		t.Errorf("Validate: %v", err)
	}

	// Renewed in the background from half its life: nothing waits.
	f.set(iam.VoidedOut{Found: true}, nil)
	aged(&v.voided, "u-acme", voidedTTL/2)
	if err := admit(); !errors.Is(err, errVoided) {
		t.Errorf("the request that renews: %v", err)
	}
	settled(&v.voided, "u-acme")
	if err := admit(); err != nil {
		t.Errorf("renewed: %v", err)
	}

	f.set(iam.VoidedOut{Found: true, Before: math.MaxInt64}, nil)
	aged(&v.voided, "u-acme", voidedTTL)
	if err := admit(); !errors.Is(err, errVoided) {
		t.Errorf("a forbidden account: %v", err)
	}
}

// IAM not answering locks nobody out: the last answer counts whatever its age,
// and with none the token is accepted and IAM asked again after voidedRetry.
func TestIAMSilenceLocksNobodyOut(t *testing.T) {
	var out bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(prior) })

	t.Run("no answer known", func(t *testing.T) {
		f := &iamFake{err: errors.New("the store said nothing")}
		v := &voidedCache{ask: f.ask}
		for range 3 {
			if err := v.check("s", 1); err != nil {
				t.Fatal(err)
			}
		}
		if n := f.asked.Load(); n != 1 {
			t.Fatalf("asked %d times within voidedRetry", n)
		}
		f.set(iam.VoidedOut{Found: true, Before: 10}, nil)
		aged(v, "s", voidedRetry)
		if err := v.check("s", 1); err != nil {
			t.Fatalf("the request that asks again: %v", err)
		}
		settled(v, "s")
		if err := v.check("s", 1); !errors.Is(err, errVoided) {
			t.Fatalf("once answered: %v", err)
		}
	})
	t.Run("an answer known", func(t *testing.T) {
		f := &iamFake{out: iam.VoidedOut{Found: true, Before: 10}}
		v := &voidedCache{ask: f.ask}
		if err := v.check("s", 20); err != nil {
			t.Fatal(err)
		}
		f.set(iam.VoidedOut{}, errors.New("silent"))
		aged(v, "s", 24*time.Hour)
		if err := v.check("s", 20); err != nil {
			t.Errorf("a token the last answer allows: %v", err)
		}
		if err := v.check("s", 5); !errors.Is(err, errVoided) {
			t.Errorf("a token the last answer voids: %v", err)
		}
	})
	if n := strings.Count(out.String(), "does not answer"); n != 2 {
		t.Errorf("logged %d times, want once per outage:\n%s", n, out.String())
	}

	t.Run("a call that never returns", func(t *testing.T) {
		f := &iamFake{hang: make(chan struct{})}
		defer close(f.hang)
		v := &voidedCache{ask: f.ask}
		began := time.Now()
		if err := v.check("s", 1); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(began); waited < voidedWait || waited > voidedWait+time.Second {
			t.Errorf("waited %v", waited)
		}
		began = time.Now()
		if err := v.check("s", 1); err != nil || time.Since(began) > 100*time.Millisecond {
			t.Errorf("the next request waited %v: %v", time.Since(began), err)
		}
	})
}

// A delegated token is not asked about, and a subject naming no account is
// accepted and logged once.
func TestWhoIsNotAskedAbout(t *testing.T) {
	var out bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(prior) })

	f := &iamFake{}
	v := &Boundary{}
	v.voided.ask = f.ask
	run := &idClaims{confined: true}
	run.Subject = "u-run"
	if err := v.unvoided(run); err != nil || f.asked.Load() != 0 {
		t.Fatalf("a delegated token: %v, asked %d", err, f.asked.Load())
	}
	app := &idClaims{}
	app.Subject = "admin/app"
	for range 3 {
		if err := v.unvoided(app); err != nil {
			t.Fatal(err)
		}
		aged(&v.voided, "admin/app", voidedTTL)
	}
	if n := strings.Count(out.String(), "names no account"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, out.String())
	}
}

func TestOneQuestionPerSubject(t *testing.T) {
	f := &iamFake{out: iam.VoidedOut{Found: true, Before: 10}, hang: make(chan struct{})}
	v := &voidedCache{ask: f.ask}
	var wg sync.WaitGroup
	var refused atomic.Int32
	for range 1000 {
		wg.Go(func() {
			if errors.Is(v.check("s", 5), errVoided) {
				refused.Add(1)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	close(f.hang)
	wg.Wait()
	if f.asked.Load() != 1 || refused.Load() != 1000 {
		t.Errorf("asked %d times, refused %d of 1000", f.asked.Load(), refused.Load())
	}
}

// A token minted by a clock ahead of this one, which states no nbf, verifies.
func TestAFreshTokenVerifiesOnASlowerClock(t *testing.T) {
	v, _, sign := voidedBoundary(t, &iamFake{})
	c := tokenClaims("hanzo-app", "acme", "a@acme.example", false, time.Now().Add(time.Hour))
	c.IssuedAt = jwt.NewNumericDate(time.Now().Add(2 * time.Second))
	if _, err := v.admitted(context.Background(), sign(c)); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkUnvoided is what a request pays where the answer is held.
func BenchmarkUnvoided(b *testing.B) {
	f := &iamFake{out: iam.VoidedOut{Found: true}}
	v := &voidedCache{ask: f.ask}
	_ = v.check("s", 1)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = v.check("s", 1)
		}
	})
}
