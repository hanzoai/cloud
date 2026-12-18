package provider

import (
	"context"
	"strings"
	"testing"
)

// A head update can be the first event after a delayed branch mirror. Let
// it create the missing PR, then deliver a stale snapshot after a real edit.
func TestPullHeadDoesNotOverwriteFactoryEdits(t *testing.T) {
	w := newSyncWorld(t, "hanzoai", "cloud")
	s := newSyncService(t)
	ctx := context.Background()
	send := func(action, body string) {
		t.Helper()
		p := ghPullSync{
			Number: 88, Title: "Sync", Body: body, State: "open",
			Head: "feat/sync", HeadSHA: gateHead, HeadRepo: "hanzoai/cloud", Base: "main", Action: action,
		}
		if err := syncGitHubPullToFactory(ctx, s, "hanzoai", "cloud", p); err != nil {
			t.Fatal(err)
		}
	}

	send("synchronize", "original")
	if len(w.factoryPulls) != 1 {
		t.Fatalf("missing mirror after head landed, got %d pulls", len(w.factoryPulls))
	}
	send("edited", "reviewed")
	before := w.factoryWrites
	send("synchronize", "original")
	if w.factoryWrites != before {
		t.Fatal("head update wrote stale metadata to Factory")
	}
	for _, p := range w.factoryPulls {
		if !strings.Contains(p.Body, "reviewed") {
			t.Fatalf("lost Factory edit: %q", p.Body)
		}
	}
}

func TestPullHeadDoesNotOverwriteGitHubEdits(t *testing.T) {
	w := newSyncWorld(t, "hanzoai", "cloud")
	s := newSyncService(t)
	ctx := context.Background()
	send := func(action, body string) {
		t.Helper()
		ev := forgePullWebhook{Action: action, Number: 20}
		pr := &ev.PullRequest
		pr.Number = 20
		pr.Title = "Sync"
		pr.Body = body
		pr.State = "open"
		pr.Head.Ref = "feat/sync"
		pr.Head.SHA = gateHead
		pr.Base.Ref = "main"
		if err := syncFactoryPullToGitHub(ctx, s, "hanzoai", "cloud", ev); err != nil {
			t.Fatal(err)
		}
	}

	send("synchronized", "original")
	if len(w.ghPulls) != 1 {
		t.Fatalf("missing mirror after head landed, got %d pulls", len(w.ghPulls))
	}
	send("edited", "reviewed")
	before := w.ghWrites
	send("synchronized", "original")
	send("synchronize", "other stale text")
	if w.ghWrites != before {
		t.Fatal("head update wrote stale metadata to GitHub")
	}
	for _, p := range w.ghPulls {
		if !strings.Contains(p.Body, "reviewed") {
			t.Fatalf("lost GitHub edit: %q", p.Body)
		}
	}
}
