package git

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
)

func decodeIssue(t *testing.T, b []byte) issueView {
	t.Helper()
	var v issueView
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("issue json: %v (%s)", err, b)
	}
	return v
}

func decodeIssues(t *testing.T, b []byte) []issueView {
	t.Helper()
	var v issueList
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("issue list json: %v (%s)", err, b)
	}
	return v.Data
}

func TestIssuesLifecycleAndFiltering(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "code"}); code != http.StatusCreated {
			t.Fatalf("create repo: %d %s", code, b)
		}

		// Open #1 with labels (including duplicate and whitespace to test normalization).
		code, body := do(t, app, http.MethodPost, "/v1/git/repos/code/issues", "acme", map[string]any{
			"title": "cache miss", "body": "details", "labels": []string{"bug", " bug ", "p1", ""},
		})
		if code != http.StatusCreated {
			t.Fatalf("open issue 1: %d %s", code, body)
		}
		iss1 := decodeIssue(t, body)
		if iss1.Number != 1 || iss1.State != issueOpen || iss1.Author != "u_acme" || len(iss1.Labels) != 2 {
			t.Fatalf("issue 1: %+v", iss1)
		}

		// Open #2 without labels.
		code, body = do(t, app, http.MethodPost, "/v1/git/repos/code/issues", "acme", map[string]any{
			"title": "docs typo",
		})
		if code != http.StatusCreated {
			t.Fatalf("open issue 2: %d %s", code, body)
		}
		iss2 := decodeIssue(t, body)
		if iss2.Number != 2 || len(iss2.Labels) != 0 {
			t.Fatalf("issue 2: %+v", iss2)
		}

		// Get #1.
		code, body = do(t, app, http.MethodGet, "/v1/git/repos/code/issues/1", "acme", nil)
		if code != http.StatusOK || decodeIssue(t, body).Title != "cache miss" {
			t.Fatalf("get issue 1: %d %s", code, body)
		}

		// Close #1 -> 200; close again -> 409.
		code, body = do(t, app, http.MethodPost, "/v1/git/repos/code/issues/1/close", "acme", nil)
		if code != http.StatusOK || decodeIssue(t, body).State != issueClosed {
			t.Fatalf("close issue 1: %d %s", code, body)
		}
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos/code/issues/1/close", "acme", nil); code != http.StatusConflict {
			t.Fatalf("close twice: %d %s, want 409", code, b)
		}

		// Filter by state & label.
		code, body = do(t, app, http.MethodGet, "/v1/git/repos/code/issues?state=open", "acme", nil)
		if code != http.StatusOK || len(decodeIssues(t, body)) != 1 || decodeIssues(t, body)[0].Number != 2 {
			t.Fatalf("list open: %d %s", code, body)
		}
		code, body = do(t, app, http.MethodGet, "/v1/git/repos/code/issues?state=closed", "acme", nil)
		if code != http.StatusOK || len(decodeIssues(t, body)) != 1 || decodeIssues(t, body)[0].Number != 1 {
			t.Fatalf("list closed: %d %s", code, body)
		}
		code, body = do(t, app, http.MethodGet, "/v1/git/repos/code/issues?state=all&label=bug", "acme", nil)
		if code != http.StatusOK || len(decodeIssues(t, body)) != 1 || decodeIssues(t, body)[0].Number != 1 {
			t.Fatalf("list label=bug: %d %s", code, body)
		}
		if code, b := do(t, app, http.MethodGet, "/v1/git/repos/code/issues?state=bogus", "acme", nil); code != http.StatusBadRequest {
			t.Fatalf("bad state filter: %d %s, want 400", code, b)
		}

		// Reopen #1 -> 200; reopen again -> 409.
		code, body = do(t, app, http.MethodPost, "/v1/git/repos/code/issues/1/reopen", "acme", nil)
		if code != http.StatusOK || decodeIssue(t, body).State != issueOpen {
			t.Fatalf("reopen issue 1: %d %s", code, body)
		}
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos/code/issues/1/reopen", "acme", nil); code != http.StatusConflict {
			t.Fatalf("reopen twice: %d %s, want 409", code, b)
		}

		// PATCH title, body, state, labels (including clearing labels).
		code, body = do(t, app, http.MethodPatch, "/v1/git/repos/code/issues/1", "acme", map[string]any{
			"title": "fixed cache", "body": "done", "state": "closed", "labels": []string{},
		})
		if code != http.StatusOK {
			t.Fatalf("patch issue 1: %d %s", code, body)
		}
		patched := decodeIssue(t, body)
		if patched.Title != "fixed cache" || patched.Body != "done" || patched.State != issueClosed || len(patched.Labels) != 0 {
			t.Fatalf("patched issue: %+v", patched)
		}

		// Refusals: empty title, long title, empty patch, bad patch state.
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos/code/issues", "acme", map[string]any{"title": "  "}); code != http.StatusBadRequest {
			t.Fatalf("empty title: %d %s, want 400", code, b)
		}
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos/code/issues", "acme", map[string]any{"title": strings.Repeat("a", maxIssueTitle+1)}); code != http.StatusBadRequest {
			t.Fatalf("long title: %d %s, want 400", code, b)
		}
		if code, b := do(t, app, http.MethodPatch, "/v1/git/repos/code/issues/1", "acme", map[string]any{}); code != http.StatusBadRequest {
			t.Fatalf("empty patch: %d %s, want 400", code, b)
		}
		if code, b := do(t, app, http.MethodPatch, "/v1/git/repos/code/issues/1", "acme", map[string]any{"state": "merged"}); code != http.StatusBadRequest {
			t.Fatalf("bad patch state: %d %s, want 400", code, b)
		}
	})
}

func TestIssueCommentsAndIsolation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		for _, org := range []string{"orga", "orgb"} {
			if code, b := do(t, app, http.MethodPost, "/v1/git/repos", org, map[string]any{"name": "code"}); code != http.StatusCreated {
				t.Fatalf("create %s repo: %d %s", org, code, b)
			}
			if code, b := do(t, app, http.MethodPost, "/v1/git/repos/code/issues", org, map[string]any{"title": org + " issue"}); code != http.StatusCreated {
				t.Fatalf("open %s issue: %d %s", org, code, b)
			}
		}

		// Create + list + delete comment in orga.
		code, body := do(t, app, http.MethodPost, "/v1/git/repos/code/issues/1/comments", "orga", map[string]any{
			"body": "first comment",
		})
		if code != http.StatusCreated {
			t.Fatalf("create comment: %d %s", code, body)
		}
		var c1 issueCommentView
		if err := json.Unmarshal(body, &c1); err != nil || c1.ID == "" || c1.Author != "u_orga" {
			t.Fatalf("comment: %v %+v", err, c1)
		}

		// orgb sees 0 comments on its own issue #1, and cannot delete orga's comment.
		code, body = do(t, app, http.MethodGet, "/v1/git/repos/code/issues/1/comments", "orgb", nil)
		var cl issueCommentList
		if code != http.StatusOK || json.Unmarshal(body, &cl) != nil || len(cl.Data) != 0 {
			t.Fatalf("orgb comments: %d %s", code, body)
		}
		if code, b := do(t, app, http.MethodDelete, "/v1/git/repos/code/issues/1/comments/"+c1.ID, "orgb", nil); code != http.StatusNotFound {
			t.Fatalf("orgb delete orga comment: %d %s, want 404", code, b)
		}

		// orga deletes its own comment -> 204; second delete -> 404.
		if code, b := do(t, app, http.MethodDelete, "/v1/git/repos/code/issues/1/comments/"+c1.ID, "orga", nil); code != http.StatusNoContent {
			t.Fatalf("orga delete comment: %d %s, want 204", code, b)
		}
		if code, b := do(t, app, http.MethodDelete, "/v1/git/repos/code/issues/1/comments/"+c1.ID, "orga", nil); code != http.StatusNotFound {
			t.Fatalf("delete comment twice: %d %s, want 404", code, b)
		}

		// Anonymous requests get 401; third org gets 404.
		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/v1/git/repos/code/issues"},
			{http.MethodGet, "/v1/git/repos/code/issues"},
			{http.MethodGet, "/v1/git/repos/code/issues/1"},
			{http.MethodPatch, "/v1/git/repos/code/issues/1"},
			{http.MethodPost, "/v1/git/repos/code/issues/1/close"},
			{http.MethodPost, "/v1/git/repos/code/issues/1/reopen"},
			{http.MethodGet, "/v1/git/repos/code/issues/1/comments"},
			{http.MethodPost, "/v1/git/repos/code/issues/1/comments"},
			{http.MethodDelete, "/v1/git/repos/code/issues/1/comments/isc_x"},
		} {
			if code, b := do(t, app, tc.method, tc.path, "", nil); code != http.StatusUnauthorized {
				t.Fatalf("anon %s %s: %d %s, want 401", tc.method, tc.path, code, b)
			}
			if code, b := do(t, app, tc.method, tc.path, "orgc", nil); code != http.StatusNotFound {
				t.Fatalf("orgc %s %s: %d %s, want 404", tc.method, tc.path, code, b)
			}
		}

		// Deleting a repo cascades its issues and comments cleanly.
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos/code/issues/1/comments", "orga", map[string]any{"body": "temp"}); code != http.StatusCreated {
			t.Fatalf("comment before repo delete: %d %s", code, b)
		}
		if code, b := do(t, app, http.MethodDelete, "/v1/git/repos/code", "orga", nil); code != http.StatusNoContent {
			t.Fatalf("delete repo: %d %s", code, b)
		}
		if code, b := do(t, app, http.MethodPost, "/v1/git/repos", "orga", map[string]any{"name": "code"}); code != http.StatusCreated {
			t.Fatalf("recreate repo: %d %s", code, b)
		}
		code, body = do(t, app, http.MethodGet, "/v1/git/repos/code/issues", "orga", nil)
		if code != http.StatusOK || len(decodeIssues(t, body)) != 0 {
			t.Fatalf("recreated repo inherited issues: %d %s", code, body)
		}
	})
}
