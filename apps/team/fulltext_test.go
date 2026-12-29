package team

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/harness/planetest"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// TestParseFulltextParams pins the two request shapes the SPA actually sends —
// a bare string and the {query} object — plus the options limit. A parser that
// silently returned "" for the object form would reinstate the old bug (a search
// box that always reports no matches) while looking wired up.
func TestParseFulltextParams(t *testing.T) {
	raw := func(vals ...string) []json.RawMessage {
		out := make([]json.RawMessage, 0, len(vals))
		for _, v := range vals {
			out = append(out, json.RawMessage(v))
		}
		return out
	}
	cases := []struct {
		name      string
		params    []json.RawMessage
		wantQ     string
		wantLimit int
	}{
		{"bare string", raw(`"incident runbook"`), "incident runbook", 10},
		{"query object", raw(`{"query":"incident runbook"}`), "incident runbook", 10},
		{"with limit", raw(`"x"`, `{"limit":25}`), "x", 25},
		{"limit over cap ignored", raw(`"x"`, `{"limit":9999}`), "x", 10},
		{"negative limit ignored", raw(`"x"`, `{"limit":-3}`), "x", 10},
		{"whitespace trimmed", raw(`"  padded  "`), "padded", 10},
		{"no params", nil, "", 10},
		{"unusable param", raw(`12345`), "", 10},
	}
	for _, tc := range cases {
		q, limit := parseFulltextParams(tc.params)
		if q != tc.wantQ || limit != tc.wantLimit {
			t.Errorf("%s: got (%q, %d), want (%q, %d)", tc.name, q, limit, tc.wantQ, tc.wantLimit)
		}
	}
}

// TestSearchFulltextEmptyQueryShape proves an unusable query still produces the
// exact wire shape the client's reviver expects, rather than a null the SPA would
// throw on.
func TestSearchFulltextEmptyQueryShape(t *testing.T) {
	s := &session{org: "acme"}
	out := s.searchFulltext(7, nil)

	var env struct {
		Result struct {
			Docs  []any `json:"docs"`
			Total int   `json:"total"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("reply is not decodable JSON: %v (%s)", err, out)
	}
	if env.Result.Docs == nil {
		t.Fatalf("docs must serialize as [] not null: %s", out)
	}
	if env.Result.Total != 0 {
		t.Fatalf("total = %d, want 0", env.Result.Total)
	}
}

// The request body cannot choose the tenant. Even an org-scoped hit must
// resolve to a document the socket's member can open in this space.
func TestSearchFulltextUsesSocketTenantAndVisibility(t *testing.T) {
	c := newCast(t)
	var direct teamDirect
	c.must(t, http.StatusCreated, http.MethodPost, "/v1/team/dms", c.ada,
		map[string]any{"space": c.ws, "members": []string{c.bobID}}, &direct)
	msg := c.say(t, c.ada, direct.Channel.ID, "visible")
	kn := zip.New(zip.Config{AppName: "knowledge"})
	var calls atomic.Int32
	kn.Post("/knowledge/semantic", func(ctx context.Context, in *client.SemanticIn) (*client.SemanticHits, error) {
		calls.Add(1)
		if got := cloud.Who(ctx).Org; got != c.org {
			t.Errorf("peer tenant %q, want %q", got, c.org)
		}
		out := &client.SemanticHits{Ready: true}
		if in.Query != "" {
			out.Hits = []client.SemanticHit{
				{DocType: clChatMessage, Name: msg.ID, Title: "visible"},
				{DocType: clChatMessage, Name: "outside-space", Title: "must not appear"},
			}
		}
		return out, nil
	}, zip.WithOperationID(client.KnowledgeSemantic))
	planetest.Bind(t, "knowledge", kn)
	query := map[string]any{"query": "visible", "org": "globex"}
	rpc(t, socketFor(c, c.gusID, roleGuest), "searchFulltext", query)
	if calls.Load() != 0 {
		t.Fatal("a guest reached the search peer")
	}
	res, _ := rpc(t, socketFor(c, c.bobID, roleMember), "searchFulltext", query)["result"].(map[string]any)
	docs := anySlice(res["docs"])
	if calls.Load() == 0 || len(docs) != 1 || res["total"] != float64(1) {
		t.Fatalf("unexpected search result: %v", res)
	}
	if hit, _ := docs[0].(map[string]any); hit["id"] != msg.ID {
		t.Fatalf("wrong document: %v", hit)
	}
}
