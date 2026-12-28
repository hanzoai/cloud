// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package link

import (
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
)

func TestLinkTeamSharingAndIsolation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountLink(t)

		// 1. Alice registers two links: default share_scope must be "private" (fail-closed).
		code, body := req(t, app, http.MethodPost, "/v1/link", "acme", "alice", map[string]any{
			"machine": "m-alice", "host": "alice-studio", "os": "darwin",
			"provider": "claude", "account": "alice-max@acme.ai", "plan": "Claude Max", "kind": "subscription",
		})
		if code != http.StatusCreated {
			t.Fatalf("alice register 1 want 201, got %d (%s)", code, body)
		}
		var sharedLink linkView
		_ = json.Unmarshal(body, &sharedLink)
		if sharedLink.ShareScope != SharePrivate || !sharedLink.Owned {
			t.Fatalf("new link must default to share_scope=private, owned=true; got %+v", sharedLink)
		}

		code, body = req(t, app, http.MethodPost, "/v1/link", "acme", "alice", map[string]any{
			"machine": "m-alice", "host": "alice-studio", "os": "darwin",
			"provider": "codex", "account": "alice-personal@gmail.com", "plan": "Pro", "kind": "subscription",
		})
		if code != http.StatusCreated {
			t.Fatalf("alice register 2 want 201, got %d (%s)", code, body)
		}
		var privateLink linkView
		_ = json.Unmarshal(body, &privateLink)

		// Bob registers his own link in acme.
		code, body = req(t, app, http.MethodPost, "/v1/link", "acme", "bob", map[string]any{
			"machine": "m-bob", "host": "bob-mac", "os": "darwin",
			"provider": "hanzo", "account": "bob@acme.ai", "kind": "apikey",
		})
		if code != http.StatusCreated {
			t.Fatalf("bob register want 201, got %d (%s)", code, body)
		}

		// 2. While private, Bob sees only his own link even with ?scope=team, and cannot PATCH Alice's share_scope.
		code, body = req(t, app, http.MethodGet, "/v1/link?scope=team", "acme", "bob", nil)
		if code != http.StatusOK {
			t.Fatalf("bob GET ?scope=team want 200, got %d (%s)", code, body)
		}
		var bobList linkList
		_ = json.Unmarshal(body, &bobList)
		if len(bobList.Links) != 1 || bobList.Links[0].User != "bob" || !bobList.Links[0].Owned {
			t.Fatalf("bob must not see Alice's private links, got %+v", bobList.Links)
		}
		if code, _ := req(t, app, http.MethodPatch, "/v1/link/"+sharedLink.ID+"/share", "acme", "bob", map[string]any{"share_scope": "team"}); code != http.StatusNotFound {
			t.Fatalf("bob PATCH Alice's link share want 404, got %d", code)
		}
		if code, _ := req(t, app, http.MethodPatch, "/v1/link/"+sharedLink.ID+"/share", "acme", "alice", map[string]any{"share_scope": "public"}); code != http.StatusBadRequest {
			t.Fatalf("invalid share_scope want 400, got %d", code)
		}

		// 3. Alice shares her Claude Max link with "team".
		code, body = req(t, app, http.MethodPatch, "/v1/link/"+sharedLink.ID+"/share", "acme", "alice", map[string]any{"share_scope": "team"})
		if code != http.StatusOK {
			t.Fatalf("alice PATCH share=team want 200, got %d (%s)", code, body)
		}
		var updated linkView
		_ = json.Unmarshal(body, &updated)
		if updated.ShareScope != ShareTeam || !updated.Owned {
			t.Fatalf("expected share_scope=team owned=true, got %+v", updated)
		}

		// A subsequent collector heartbeat omitting share_scope MUST preserve share_scope="team".
		code, body = req(t, app, http.MethodPost, "/v1/link", "acme", "alice", map[string]any{
			"machine": "m-alice", "host": "alice-studio", "os": "darwin",
			"provider": "claude", "account": "alice-max@acme.ai", "plan": "Claude Max", "kind": "subscription",
			"usage": map[string]any{"sessionPct": 25},
		})
		if code != http.StatusCreated {
			t.Fatalf("heartbeat upsert want 201, got %d (%s)", code, body)
		}
		var afterBeat linkView
		_ = json.Unmarshal(body, &afterBeat)
		if afterBeat.ShareScope != ShareTeam {
			t.Fatalf("heartbeat without share_scope must preserve team scope, got %q", afterBeat.ShareScope)
		}

		// 4. Bob's default GET /v1/link returns only his own link; GET /v1/link?scope=team returns his link + Alice's shared link (NEVER Alice's private link).
		code, body = req(t, app, http.MethodGet, "/v1/link", "acme", "bob", nil)
		_ = json.Unmarshal(body, &bobList)
		if code != http.StatusOK || len(bobList.Links) != 1 || !bobList.Links[0].Owned {
			t.Fatalf("bob default GET /v1/link must stay mine-only, got %+v", bobList.Links)
		}

		code, body = req(t, app, http.MethodGet, "/v1/link?scope=team", "acme", "bob", nil)
		_ = json.Unmarshal(body, &bobList)
		if code != http.StatusOK || len(bobList.Links) != 2 {
			t.Fatalf("bob GET /v1/link?scope=team want 2 links, got %d (%s)", len(bobList.Links), body)
		}
		byID := map[string]linkView{}
		for _, l := range bobList.Links {
			byID[l.ID] = l
		}
		if _, leaked := byID[privateLink.ID]; leaked {
			t.Fatal("Alice's private link leaked to Bob")
		}
		gotShared, ok := byID[sharedLink.ID]
		if !ok || gotShared.Owned || gotShared.ShareScope != ShareTeam || gotShared.User != "alice" {
			t.Fatalf("expected Alice's shared link with owned=false, got %+v", gotShared)
		}

		// 5. Alice upgrades share_scope to "org" — cross-org caller STILL sees zero links and gets 404 on PATCH!
		if code, _ := req(t, app, http.MethodPatch, "/v1/link/"+sharedLink.ID+"/share", "acme", "alice", map[string]any{"share_scope": "org"}); code != http.StatusOK {
			t.Fatalf("alice PATCH share=org want 200, got %d", code)
		}
		code, body = req(t, app, http.MethodGet, "/v1/link?scope=team", "evil", "mallory", nil)
		var evilList linkList
		_ = json.Unmarshal(body, &evilList)
		if code != http.StatusOK || len(evilList.Links) != 0 {
			t.Fatalf("cross-org ?scope=team must be empty even for org-shared link, got %+v", evilList.Links)
		}
		if code, _ := req(t, app, http.MethodPatch, "/v1/link/"+sharedLink.ID+"/share", "evil", "alice", map[string]any{"share_scope": "private"}); code != http.StatusNotFound {
			t.Fatalf("cross-org PATCH share want 404, got %d", code)
		}

		// 6. When Alice revokes her shared link, Bob immediately stops seeing it in ?scope=team.
		if code, _ := req(t, app, http.MethodDelete, "/v1/link/"+sharedLink.ID, "acme", "alice", nil); code != http.StatusOK {
			t.Fatalf("alice revoke want 200, got %d", code)
		}
		code, body = req(t, app, http.MethodGet, "/v1/link?scope=team", "acme", "bob", nil)
		_ = json.Unmarshal(body, &bobList)
		if code != http.StatusOK || len(bobList.Links) != 1 || bobList.Links[0].User != "bob" {
			t.Fatalf("revoked team link must disappear from teammate view, got %+v", bobList.Links)
		}
	})
}

func TestLinkStoreMigrationAddsShareScope(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dir := t.TempDir()
		s, err := openStore(dir)
		if err != nil {
			t.Fatalf("openStore: %v", err)
		}
		if _, err := s.db.Exec(`DROP INDEX IF EXISTS ix_links_team`); err != nil {
			t.Fatalf("drop index: %v", err)
		}
		if _, err := s.db.Exec(`ALTER TABLE links DROP COLUMN share_scope`); err != nil {
			t.Fatalf("drop share_scope: %v", err)
		}
		if err := s.migrate(); err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
		_ = s.Close()

		s2, err := openStore(dir)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer s2.Close()
	})
}
