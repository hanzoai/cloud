package search

import (
	"context"
	"encoding/json"
	"testing"

	"hanzo.ai/cloud/client/search/rank"
	"hanzo.ai/cloud/sdk/infer"
)

// TestOverallSeparatesUnprovisionedFromBroken pins the four-status contract. The
// distinction is the whole point: "never wired up" and "wired up and failing" are
// different operational facts and an operator must be able to tell them apart.
func TestOverallSeparatesUnprovisionedFromBroken(t *testing.T) {
	cases := []struct {
		name string
		in   []BackendStatus
		want string
	}{
		{"all ok", []BackendStatus{{Status: StatusOK}, {Status: StatusOK}}, StatusOK},
		{"unprovisioned is not a failure", []BackendStatus{{Status: StatusDisabled}, {Status: StatusSkipped}}, StatusOK},
		{"one leg down is partial", []BackendStatus{{Status: StatusOK}, {Status: StatusDegraded}}, "partial"},
		{"every consulted leg down", []BackendStatus{{Status: StatusDegraded}, {Status: StatusDegraded}}, "unavailable"},
		{"lone leg down, other unwired", []BackendStatus{{Status: StatusDegraded}, {Status: StatusDisabled}}, "unavailable"},
	}
	for _, tc := range cases {
		if got := overall(tc.in); got != tc.want {
			t.Errorf("%s: overall = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestLexicalListIdentity proves the adapter derives a stable cross-leg identity,
// which is what lets the same document found by both legs fuse into one
// reinforced row instead of appearing twice.
func TestLexicalListIdentity(t *testing.T) {
	payload := map[string]Hit{}
	rows := []json.RawMessage{
		json.RawMessage(`{"doctype":"kb.page","name":"runbook","title":"Runbook"}`),
		json.RawMessage(`{"id":"orphan"}`),
		json.RawMessage(`not json`),
	}
	l := lexicalList(rows, payload)
	if len(l.Keys) != 2 {
		t.Fatalf("want 2 usable rows (bad JSON skipped), got %v", l.Keys)
	}
	if l.Keys[0] != "kb.page/runbook" {
		t.Fatalf("key = %q, want kb.page/runbook", l.Keys[0])
	}
	if payload["kb.page/runbook"].Title != "Runbook" {
		t.Fatalf("payload not captured: %+v", payload)
	}
}

// scoredAI answers a rerank with fixed relevance per document text, so a test can
// say which document should win.
type scoredAI struct {
	by  map[string]float64
	got *infer.RerankRequest
}

func (s *scoredAI) ChatCompletion(context.Context, *infer.ChatRequest) (*infer.ChatResponse, error) {
	return nil, nil
}
func (s *scoredAI) Embed(context.Context, *infer.EmbedRequest) ([][]float32, error) { return nil, nil }
func (s *scoredAI) Rerank(_ context.Context, req *infer.RerankRequest) ([]float64, error) {
	s.got = req
	out := make([]float64, len(req.Documents))
	for i, d := range req.Documents {
		out[i] = s.by[d]
	}
	return out, nil
}

// TestRerankOrdersByRelevance: the fused order is by agreement between legs;
// the rerank reorders by what the cross-encoder scored, scores the text a leg
// carried (title when it carried none), and records itself as one more origin
// without losing the legs that found each row.
func TestRerankOrdersByRelevance(t *testing.T) {
	fake := &scoredAI{by: map[string]float64{"body of two": 0.9, "One": 0.2, "snippet": 0.5}}

	payload := map[string]Hit{
		"kb.page/one": {ID: "one", Title: "One"},
		"kb.page/two": {ID: "two", Title: "Two", text: "body of two"},
		"code:r:f:1":  {ID: "r:f:1", Title: "f", text: "snippet"},
	}
	fused := []rank.Fused[string]{
		{Key: "kb.page/one", Score: 3, Origins: []rank.Origin{{Source: BackendIndex, Rank: 1}}},
		{Key: "code:r:f:1", Score: 2, Origins: []rank.Origin{{Source: BackendCode, Rank: 1}}},
		{Key: "kb.page/two", Score: 1, Origins: []rank.Origin{{Source: BackendVector, Rank: 1}}},
	}
	out, err := rerank(context.Background(), fake, "acme", "p", "q", fused, payload)
	if err != nil {
		t.Fatalf("rerank: %v", err)
	}
	want := []string{"kb.page/two", "code:r:f:1", "kb.page/one"}
	for i, k := range want {
		if out[i].Key != k {
			t.Fatalf("order: got %v want %v", keys(out), want)
		}
	}
	if fake.got.Org != "acme" || fake.got.Project != "p" || fake.got.Query != "q" || fake.got.Model != "zen-rerank" {
		t.Fatalf("request scope: %+v", fake.got)
	}
	top := out[0]
	if top.Score != 0.9 || len(top.Origins) != 2 || top.Origins[0].Source != BackendVector || top.Origins[1] != (rank.Origin{Source: BackendRerank, Rank: 1, Score: 0.9}) {
		t.Fatalf("origins kept and rerank appended: %+v", top)
	}
	if len(fused[0].Origins) != 1 {
		t.Fatal("the fused input must not be written through")
	}
}

func keys(fs []rank.Fused[string]) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Key
	}
	return out
}
