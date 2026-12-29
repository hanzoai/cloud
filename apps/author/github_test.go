package author

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/oauth2"
)

type stubTokenSource struct {
	tok *oauth2.Token
	err error
}

func (s stubTokenSource) Token() (*oauth2.Token, error) { return s.tok, s.err }

func TestHTTPForgeLinkedAccountUsesIAMTokenSource(t *testing.T) {
	t.Setenv("IAM_SERVICE_TOKEN", "legacy-static-must-be-ignored")

	var gotAuth, gotOrg, gotUser, gotProvider string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/iam/linked-accounts" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotOrg = r.Header.Get("X-Org-Id")
		gotUser = r.Header.Get("X-User-Id")
		gotProvider = r.URL.Query().Get("provider")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"login":       "octocat",
			"accessToken": "gho_live",
		})
	}))
	defer srv.Close()

	fg := newGitHubClient(srv.URL, oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "eyJ.mldsa65.machine",
	}))
	login, tok, ok, err := fg.linkedAccount(context.Background(), ProviderGitHub, "acme", "hanzo/alice")
	if err != nil {
		t.Fatalf("linkedAccount: %v", err)
	}
	if !ok || login != "octocat" || tok != "gho_live" {
		t.Fatalf("got (%q, %q, %v), want (octocat, gho_live, true)", login, tok, ok)
	}
	if gotAuth != "Bearer eyJ.mldsa65.machine" {
		t.Fatalf("Authorization = %q, want Bearer MLDSA65 machine token", gotAuth)
	}
	if gotOrg != "acme" || gotUser != "hanzo/alice" || gotProvider != ProviderGitHub {
		t.Fatalf("headers/query = (%q, %q, %q)", gotOrg, gotUser, gotProvider)
	}
}

func TestHTTPForgeLinkedAccountUnconfiguredFallsBack(t *testing.T) {
	t.Setenv("IAM_SERVICE_TOKEN", "legacy-static-must-be-ignored")

	fg := newGitHubClient("https://iam.invalid", nil)
	login, tok, ok, err := fg.linkedAccount(context.Background(), ProviderGitHub, "acme", "hanzo/alice")
	if err != nil || ok || login != "" || tok != "" {
		t.Fatalf("nil TokenSource: got (%q, %q, %v, %v), want empty fallback with nil err", login, tok, ok, err)
	}
}

func TestHTTPForgeLinkedAccountTokenSourceErrors(t *testing.T) {
	fgErr := newGitHubClient("https://iam.invalid", stubTokenSource{err: errors.New("iam down")})
	if _, _, _, err := fgErr.linkedAccount(context.Background(), ProviderGitHub, "acme", "hanzo/alice"); err == nil {
		t.Fatal("expected error when token source fails")
	}

	fgEmpty := newGitHubClient("https://iam.invalid", stubTokenSource{tok: &oauth2.Token{}})
	if _, _, _, err := fgEmpty.linkedAccount(context.Background(), ProviderGitHub, "acme", "hanzo/alice"); err == nil {
		t.Fatal("expected error when token source returns empty access token")
	}
}

func TestHTTPForgeLinkedAccountNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	fg := newGitHubClient(srv.URL, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "eyJ.mldsa65"}))
	login, tok, ok, err := fg.linkedAccount(context.Background(), ProviderGitLab, "acme", "hanzo/alice")
	if err != nil || ok || login != "" || tok != "" {
		t.Fatalf("404: got (%q, %q, %v, %v), want empty fallback with nil err", login, tok, ok, err)
	}
}
