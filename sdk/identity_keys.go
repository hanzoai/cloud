package cloud

import (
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
// issuer's key set is asked for once more here.
type keyProbe struct {
	mu    sync.Mutex
	asked map[string]keySet // by JWKS URL
}

// keySet is one answer from a JWKS URL; nil kids is no usable answer.
type keySet struct {
	at   time.Time
	kids map[string][]crypto.PublicKey
}

// probeEvery is the least time between two questions to one JWKS URL.
const probeEvery = 10 * time.Second

var probeClient = &http.Client{Timeout: 10 * time.Second}

// unchecked reports whether raw, which found no key, was never really checked:
// the key set at url cannot be had, or it holds the key raw names and the
// verifier does not. A set that answers without that key refuses the token.
func (p *keyProbe) unchecked(url, raw string) bool {
	kid := claimedKid(raw)
	if kid == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	set, ok := p.asked[url]
	if !ok || time.Since(set.at) >= probeEvery {
		set = keySet{kids: fetchKeys(url), at: time.Now()}
		if p.asked == nil {
			p.asked = map[string]keySet{}
		}
		p.asked[url] = set
	}
	if len(set.kids) == 0 {
		return true
	}
	_, held := set.kids[kid]
	return held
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
