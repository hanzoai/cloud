// Package oidc is the child-side session transport for read-only OIDC discovery
// and public JWKS. The host independently checks the URL against its trust policy.
package oidc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"hanzo.ai/cloud/sdk/session"
)

// Service is the session.sock service name for read-only OIDC discovery & JWKS.
const Service = "oidc"

// Response is the host's reply to a discovery or public key request.
type Response struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type,omitempty"`
	Body        []byte `json:"body,omitempty"`
	Error       string `json:"error,omitempty"`
}

// IsOIDCPath reports whether path is a read-only OIDC discovery or public JWKS path.
func IsOIDCPath(p string) bool {
	return strings.HasSuffix(p, "/.well-known/openid-configuration") ||
		strings.HasSuffix(p, "/.well-known/jwks") ||
		strings.HasSuffix(p, "/.well-known/jwks.json") ||
		strings.HasSuffix(p, "/oauth/jwks") ||
		strings.HasSuffix(p, "/oauth/jwks.json") ||
		strings.HasSuffix(p, "/jwks") ||
		strings.HasSuffix(p, "/jwks.json")
}

// Transport wraps base and routes read-only OIDC discovery and public JWKS GET
// requests over the child's session.sock to the host's oidc service.
type Transport struct {
	Conn *session.Conn
	Base http.RoundTripper
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.URL != nil && IsOIDCPath(req.URL.Path) && t.Conn != nil {
		st, err := t.Conn.Open(req.Context(), Service, []byte(req.URL.String()))
		if err != nil {
			return nil, fmt.Errorf("oidc session: %w", err)
		}
		defer st.Close()
		msg, err := st.Recv(req.Context())
		if err != nil {
			return nil, fmt.Errorf("oidc session recv: %w", err)
		}
		var r Response
		if err := json.Unmarshal(msg, &r); err != nil {
			return nil, fmt.Errorf("oidc session decode: %w", err)
		}
		if r.Error != "" {
			return nil, errors.New(r.Error)
		}
		hdr := make(http.Header)
		if r.ContentType != "" {
			hdr.Set("Content-Type", r.ContentType)
		}
		return &http.Response{
			StatusCode:    r.Status,
			Status:        fmt.Sprintf("%d %s", r.Status, http.StatusText(r.Status)),
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        hdr,
			Body:          io.NopCloser(bytes.NewReader(r.Body)),
			ContentLength: int64(len(r.Body)),
			Request:       req,
		}, nil
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	if base == t {
		return nil, errors.New("oidc: no underlying transport")
	}
	return base.RoundTrip(req)
}
