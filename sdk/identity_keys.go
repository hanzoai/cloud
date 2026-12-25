package cloud

import (
	"context"
	"crypto"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"hanzo.ai/authz/edge"
)

// keyProbe tells a token no key verifies from a token whose keys could not be
// had. The verifier's key cache answers both with no key, so when it does, the
// issuer's key set is asked for once more here: one question at a time per JWKS
// URL, shared by every request that wants it, with no lock held while it runs.
// The URLs are those the configured providers' documents name, so the map holds
// no more than those.
type keyProbe struct {
	mu    sync.Mutex
	asked map[string]*setAsk // by JWKS URL
}

// setAsk is one question to one JWKS URL. at and kids are written before done is
// closed; nil kids is no usable answer.
type setAsk struct {
	done chan struct{}
	at   time.Time
	kids map[string][]crypto.PublicKey
}

// probeEvery is the least time between two questions to one JWKS URL.
const probeEvery = 10 * time.Second

var probeClient = &http.Client{Timeout: 3 * time.Second}

// keys is the set url publishes now, or nil when it cannot be had or ctx ends
// first.
func (p *keyProbe) keys(ctx context.Context, url string) map[string][]crypto.PublicKey {
	p.mu.Lock()
	a := p.asked[url]
	if a == nil || a.stale() {
		a = &setAsk{done: make(chan struct{})}
		if p.asked == nil {
			p.asked = map[string]*setAsk{}
		}
		p.asked[url] = a
		go func() {
			a.kids, a.at = fetchKeys(url), time.Now()
			close(a.done)
		}()
	}
	p.mu.Unlock()
	select {
	case <-a.done:
		return a.kids
	case <-ctx.Done():
		return nil
	}
}

// stale reports an answer old enough to ask again.
func (a *setAsk) stale() bool {
	select {
	case <-a.done:
		return time.Since(a.at) >= probeEvery
	default:
		return false
	}
}

// fetchKeys is the usable keys url publishes, or nil.
func fetchKeys(url string) map[string][]crypto.PublicKey {
	resp, err := probeClient.Get(url)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil
	}
	kids, err := edge.ParseJWKS(body)
	if err != nil {
		return nil
	}
	return kids
}

// claimedKid is the `kid` a token's header names, unverified.
func claimedKid(raw string) string {
	head, _, ok := strings.Cut(raw, ".")
	if !ok {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return ""
	}
	var h struct {
		Kid string `json:"kid"`
	}
	if json.Unmarshal(b, &h) != nil {
		return ""
	}
	return h.Kid
}
