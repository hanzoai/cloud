package cloud

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// refusedEvery is how long refusals of one reason are counted into one line.
var refusedEvery = time.Minute

var (
	refusedMu sync.Mutex
	refusals  = map[string]int{}
)

// errUnknownIssuer is a token from an issuer this service does not trust. The
// verifier says so only in words, which verifierNamed reads.
var errUnknownIssuer = errors.New("identity: unknown issuer")

// verifierNamed is err as a named error where the verifier refused a token's issuer or
// its audience in words only, and err otherwise.
func verifierNamed(err error) error {
	for e := err; e != nil; e = errors.Unwrap(e) {
		m := e.Error()
		if strings.HasPrefix(m, "authz: issuer ") && strings.HasSuffix(m, " is not trusted") {
			return fmt.Errorf("%w: %w", errUnknownIssuer, err)
		}
		if strings.HasPrefix(m, "edge: audience ") {
			return fmt.Errorf("%w: %w", jwt.ErrTokenInvalidAudience, err)
		}
	}
	return err
}

// refusalReason names why a token was refused, from a closed set.
func refusalReason(err error) string {
	err = verifierNamed(err)
	for _, r := range []struct {
		is   error
		name string
	}{
		{errVoided, "voided by its account"},
		{errUnknownIssuer, "unknown issuer"},
		{jwt.ErrTokenInvalidAudience, "wrong audience"},
		{jwt.ErrTokenInvalidIssuer, "wrong issuer"},
		{jwt.ErrTokenExpired, "expired"},
		{jwt.ErrTokenNotValidYet, "not valid yet"},
		{jwt.ErrTokenUsedBeforeIssued, "used before issued"},
		{jwt.ErrTokenSignatureInvalid, "bad signature"},
		{jwt.ErrTokenUnverifiable, "no key verifies it"},
		{jwt.ErrTokenMalformed, "malformed"},
		{errRunnerToken, "runner token"},
		{errScope, "outside its scope"},
	} {
		if errors.Is(err, r.is) {
			return r.name
		}
	}
	return "other"
}

// logRefused records that a token was refused. A reason is logged at most once
// every refusedEvery, with how many it covers, and the line names no token and
// nobody.
func logRefused(err error) {
	reason := refusalReason(err)
	refusedMu.Lock()
	defer refusedMu.Unlock()
	if refusals[reason]++; refusals[reason] > 1 {
		return
	}
	time.AfterFunc(refusedEvery, func() {
		refusedMu.Lock()
		n := refusals[reason]
		delete(refusals, reason)
		refusedMu.Unlock()
		slog.Warn("identity: tokens refused", "reason", reason, "count", n)
	})
}
