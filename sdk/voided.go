package cloud

// voided.go — a token its account has voided is refused here.
//
// A signature holds until the token's exp, and an account ends its sign-ins
// before that: a password changes, a role is taken away, the account is
// forbidden or removed. IAM refuses such a token at its own addresses; this asks
// IAM the same question for every other one.
//
// One answer is kept per subject for voidedTTL, which is how long a voided token
// can still work: 60 s. An answer in use is renewed in the background from half
// that age, so only a subject's first request, or its first after a pause,
// waits, voidedWait at most. One question per subject is asked at a time.
//
// IAM or its store not answering locks nobody out: the last answer counts
// whatever its age, and with none the token is accepted. It is asked again after
// voidedRetry.
//
// A delegated token (schema.Confined) is not asked about, as in IAM: it was
// minted for work already under way and ends at its own deadline. An API key is
// not either: it is looked up on every use.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/cloud/sdk/iam"
)

const (
	voidedTTL   = 60 * time.Second
	voidedWait  = 2 * time.Second
	voidedRetry = 5 * time.Second
	voidedMax   = 16384
)

// errVoided is refused as an expired token is.
var errVoided = fmt.Errorf("identity: the token was voided by its account: %w", jwt.ErrTokenExpired)

// voidedCache is the zero-ready memo of what IAM answered per subject.
type voidedCache struct {
	ask func(context.Context, string) (*iam.VoidedOut, error) // nil asks IAM

	mu       sync.Mutex
	subjects map[string]*voidedEntry
	down     bool // the outage is logged
}

type voidedEntry struct {
	before   int64
	answered time.Time     // zero until IAM has answered
	failed   time.Time     // zero once it has answered since
	asking   chan struct{} // closed when the question under way ends
	unfound  bool          // logged as naming no account
}

// check refuses a token of subject issued at iat (Unix seconds) that IAM holds
// void.
func (v *voidedCache) check(subject string, iat int64) error {
	v.mu.Lock()
	e := v.entry(subject)
	now := time.Now()
	age := now.Sub(e.answered)
	if e.asking == nil && (e.answered.IsZero() || age >= voidedTTL/2) &&
		(e.failed.IsZero() || now.Sub(e.failed) >= voidedRetry) {
		v.start(subject, e)
	}
	// Wait where there is no answer in date, unless IAM just failed to give one.
	wait := e.asking
	if age < voidedTTL || (!e.failed.IsZero() && now.Sub(e.failed) < voidedTTL) {
		wait = nil
	}
	v.mu.Unlock()
	if wait != nil {
		<-wait
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if e.before > 0 && iat <= e.before {
		return errVoided
	}
	return nil
}

// entry is subject's, made if need be. v.mu is held.
func (v *voidedCache) entry(subject string) *voidedEntry {
	if e := v.subjects[subject]; e != nil {
		return e
	}
	if v.subjects == nil {
		v.subjects = map[string]*voidedEntry{}
	}
	// Full: drop an eighth, whichever the map yields.
	if len(v.subjects) >= voidedMax {
		for k := range v.subjects {
			delete(v.subjects, k)
			if len(v.subjects) <= voidedMax*7/8 {
				break
			}
		}
	}
	e := &voidedEntry{}
	v.subjects[subject] = e
	return e
}

// start asks about subject, for voidedWait at most whether or not the call
// heeds its context. v.mu is held.
func (v *voidedCache) start(subject string, e *voidedEntry) {
	done := make(chan struct{})
	e.asking = done
	ask := v.ask
	if ask == nil {
		ask = iam.Voided
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), voidedWait)
		defer cancel()
		type answer struct {
			out *iam.VoidedOut
			err error
		}
		got := make(chan answer, 1)
		go func() {
			out, err := ask(ctx, subject)
			got <- answer{out, err}
		}()
		var a answer
		select {
		case a = <-got:
		case <-ctx.Done():
			a.err = ctx.Err()
		}
		if a.err == nil && a.out == nil {
			a.err = errors.New("no answer")
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		defer close(done)
		e.asking = nil
		if a.err != nil {
			e.failed = time.Now()
			if !v.down {
				v.down = true
				slog.Warn("identity: IAM does not answer whether tokens are void; the last answers stand", "err", a.err)
			}
			return
		}
		v.down = false
		e.failed, e.answered, e.before = time.Time{}, time.Now(), a.out.Before
		if !a.out.Found && !e.unfound {
			e.unfound = true
			slog.Info("identity: a token's subject names no account; accepted", "sub", subject)
		}
	}()
}

// unvoided refuses claims their account has voided.
func (v *Boundary) unvoided(claims *idClaims) error {
	if claims.confined || claims.Subject == "" {
		return nil
	}
	var iat int64
	if claims.IssuedAt != nil {
		iat = claims.IssuedAt.Unix()
	}
	return v.voided.check(claims.Subject, iat)
}
