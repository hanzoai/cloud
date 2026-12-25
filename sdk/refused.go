package cloud

import (
	"errors"
	"log/slog"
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

// refusalReason names why a token was refused, from a closed set.
func refusalReason(err error) string {
	for _, r := range []struct {
		is   error
		name string
	}{
		{errVoided, "voided by its account"},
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
