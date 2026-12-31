package factory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// unansweredForge answers a pull request create with 201 and a body that names
// no pull request: nothing at all, or an object with no html_url. When listed is
// set, the branch's pull request is open and readable afterwards.
func unansweredForge(t *testing.T, body string, listed bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/repos/acme/app":
			writeJSON(w, Repo{Name: "app", FullName: "acme/app", Branch: "trunk"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/repos/acme/app/pulls":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(body))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/repos/acme/app/pulls":
			out := []map[string]any{}
			if listed {
				out = append(out, map[string]any{"number": 12, "html_url": "https://git.example/acme/app/pulls/12",
					"head": map[string]any{"ref": "agent/1c39b73a3f10", "repo": map[string]string{"full_name": "acme/app"}}})
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestAProposalAnsweredWithoutItsAddressIsReadBackOrRefused pins cloud#126: a
// create Hanzo Factory answers 2xx without the pull request's address must not come
// back as a pull request with no address. The branch's open pull request is read
// back when it can be, and otherwise the proposal fails with ErrUnanswered.
func TestAProposalAnsweredWithoutItsAddressIsReadBackOrRefused(t *testing.T) {
	for _, body := range []string{"", "{}", `{"number":12}`} {
		t.Run("read back, body "+body, func(t *testing.T) {
			srv := unansweredForge(t, body, true)
			c, err := New(srv.URL, "machine")
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.As("alice").Propose(context.Background(), "acme", "app", "", "agent/1c39b73a3f10", "Add a test", "")
			if err != nil || got != "https://git.example/acme/app/pulls/12" {
				t.Fatalf("Propose = %q, %v; want the open pull request read back", got, err)
			}
		})
		t.Run("refused, body "+body, func(t *testing.T) {
			srv := unansweredForge(t, body, false)
			c, err := New(srv.URL, "machine")
			if err != nil {
				t.Fatal(err)
			}
			p, err := c.As("alice").OpenPull(context.Background(), "acme", "app", "", "agent/1c39b73a3f10", "Add a test", "")
			if !errors.Is(err, ErrUnanswered) || p.URL != "" {
				t.Fatalf("OpenPull = %+v, %v; want ErrUnanswered and no pull request", p, err)
			}
			if got, err := c.As("alice").Propose(context.Background(), "acme", "app", "", "agent/1c39b73a3f10", "Add a test", ""); err == nil || got != "" {
				t.Fatalf("Propose = %q, %v; want an error, not an empty address", got, err)
			}
		})
	}
}
