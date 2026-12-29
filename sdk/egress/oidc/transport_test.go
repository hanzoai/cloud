package oidc

import (
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"hanzo.ai/cloud/sdk/session"
)

type rejectBase struct{ err error }

func (b rejectBase) RoundTrip(*http.Request) (*http.Response, error) { return nil, b.err }

func TestDiscoveryCannotFallBackToDirectTransport(t *testing.T) {
	conn := session.Dial(filepath.Join(t.TempDir(), "missing.sock"))
	defer conn.Close()
	direct := errors.New("used base transport")
	tr := Transport{Conn: conn, Base: rejectBase{direct}}
	for _, tc := range []struct {
		method, path string
		relay        bool
	}{
		{"GET", "/.well-known/openid-configuration", true},
		{"GET", "/oauth/jwks.json", true},
		{"POST", "/oauth/jwks.json", false},
		{"GET", "/private", false},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, "https://identity.invalid"+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.RoundTrip(req); err == nil || errors.Is(err, direct) == tc.relay {
			t.Errorf("%s %s got %v, want relay=%t", tc.method, tc.path, err, tc.relay)
		}
	}
}
