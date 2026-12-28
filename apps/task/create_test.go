package task

// create_test.go pins what filing an issue answers (cloud#433): 201 with the card
// it made — its number, its id and where it is read — or an error that says what
// went wrong. Never an empty 2xx, which a caller reads as "filed" for an issue
// that may not exist anywhere.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/harness/sqltest"
	"zap-proto.io/zip"
)

func TestCreateIssue_AnswersCreatedWithTheCard(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := newForge(t)
		f.visible["alice"] = []string{"hanzoai"}
		f.repo("hanzoai", "api")
		app := mountForge(t, f)

		code, raw := asUser(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice",
			map[string]any{"title": "the ask", "description": "what it needs"})
		if code != http.StatusCreated {
			t.Fatalf("create = %d %s, want 201", code, raw)
		}
		var card issueView
		if err := json.Unmarshal(raw, &card); err != nil {
			t.Fatalf("the answer is not a card: %v (%s)", err, raw)
		}
		if card.Number != 7 || card.ID != "99" || card.URL != "https://git.hanzo.ai/hanzoai/api/issues/7" {
			t.Fatalf("the card does not say what was made and where: %+v", card)
		}
	})
}

// Hanzo Factory answering 201 with nothing is not an issue made. It was a card
// numbered 0 with no address; it is a 502 that says to look before filing again.
func TestCreateIssue_AnAnswerWithoutTheIssueIsAnError(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := newForge(t)
		f.visible["alice"] = []string{"hanzoai"}
		f.repo("hanzoai", "api")
		f.hollow = true
		app := mountForge(t, f)

		code, raw := asUser(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice",
			map[string]any{"title": "the ask"})
		if code != http.StatusBadGateway {
			t.Fatalf("a hollow create = %d %s, want 502", code, raw)
		}
		if !strings.Contains(string(raw), "without the issue it opened") {
			t.Fatalf("the refusal does not say what went wrong: %s", raw)
		}
	})
}

// A request that cannot make a card is refused before Hanzo Factory hears of it,
// with a message naming what is missing.
func TestCreateIssue_ATitleIsRequired(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := newForge(t)
		f.visible["alice"] = []string{"hanzoai"}
		f.repo("hanzoai", "api")
		app := mountForge(t, f)

		// Refused by the handler, not by a validate tag on the field (see
		// forgeCreateIssue): missing, empty and whitespace-only all answer 400.
		for _, body := range []map[string]any{{}, {"title": ""}, {"title": "   "}, {"title": "\t\n"}} {
			code, raw := asUser(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", body)
			if code != http.StatusBadRequest || !strings.Contains(string(raw), "title") {
				t.Errorf("create %v = %d %s, want 400 naming the title", body, code, raw)
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.writes) != 0 {
			t.Fatalf("an untitled create reached Hanzo Factory: %+v", f.writes)
		}
	})
}

func doWireWithIdem(t *testing.T, app *zip.App, method, path, org, user, idemKey string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	rq := httptest.NewRequest(method, path, r)
	if body != nil {
		rq.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		rq.Header.Set("X-Org-Id", org)
	}
	if user != "" {
		rq.Header.Set("X-User-Id", "u_"+user)
		rq.Header.Set(authz.HeaderUserName, user)
	}
	if idemKey != "" {
		rq.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: wireTimeout, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestCreateIssue_IdempotencyKeyReplayConflictAndConcurrent(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := newForge(t)
		f.visible["alice"] = []string{"hanzoai"}
		f.repo("hanzoai", "api")
		app := mountForge(t, f)

		// 1. Invalid key (>128 chars) refused 400 before hitting Hanzo Factory.
		if code, _ := doWireWithIdem(t, app, http.MethodPost, "/v1/task/projects/api/issues",
			"hanzo", "alice", strings.Repeat("k", 129), map[string]any{"title": "too long"}); code != http.StatusBadRequest {
			t.Fatalf("overlong Idempotency-Key want 400, got %d", code)
		}

		// 2. First keyed create succeeds and writes once to forge.
		body := map[string]any{"title": "Solar install permit", "description": "Submit AHJ packet", "status": "todo", "priority": "high"}
		code1, raw1 := doWireWithIdem(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "idem-solar-1", body)
		if code1 != http.StatusCreated {
			t.Fatalf("first keyed create = %d (%s)", code1, raw1)
		}
		var card1 issueView
		if err := json.Unmarshal(raw1, &card1); err != nil {
			t.Fatalf("decode card1: %v", err)
		}

		// 3. Replay with identical key and payload returns identical card with zero extra forge writes.
		code2, raw2 := doWireWithIdem(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "idem-solar-1", body)
		if code2 != http.StatusCreated {
			t.Fatalf("replay create = %d (%s)", code2, raw2)
		}
		var card2 issueView
		_ = json.Unmarshal(raw2, &card2)
		if card2.Number != card1.Number || card2.ID != card1.ID || card2.URL != card1.URL {
			t.Fatalf("replay card mismatch: %+v vs %+v", card2, card1)
		}

		// 4. Same key with different payload -> 409 Conflict, zero extra forge writes.
		code3, raw3 := doWireWithIdem(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "idem-solar-1",
			map[string]any{"title": "Different title", "status": "todo"})
		if code3 != http.StatusConflict {
			t.Fatalf("conflict payload want 409, got %d (%s)", code3, raw3)
		}

		f.mu.Lock()
		writesAfterSeq := len(f.writes)
		f.mu.Unlock()
		if writesAfterSeq != 1 {
			t.Fatalf("forge writes after sequential replay+conflict = %d, want 1", writesAfterSeq)
		}

		// 5. Concurrent 10-goroutine race with same Idempotency-Key -> exact 1 forge write.
		const workers = 10
		raceBody := map[string]any{"title": "Carbon audit checkpoint", "description": "Verify meter"}
		var wg sync.WaitGroup
		codes := make([]int, workers)
		nums := make([]int, workers)
		start := make(chan struct{})
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				c, b := doWireWithIdem(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "idem-carbon-race", raceBody)
				codes[idx] = c
				var v issueView
				if json.Unmarshal(b, &v) == nil {
					nums[idx] = v.Number
				}
			}(i)
		}
		close(start)
		wg.Wait()
		for i := 0; i < workers; i++ {
			if codes[i] != http.StatusCreated || nums[i] != nums[0] || nums[i] <= 0 {
				t.Fatalf("worker %d: code=%d num=%d (want 201 and num=%d)", i, codes[i], nums[i], nums[0])
			}
		}
		f.mu.Lock()
		totalWrites := len(f.writes)
		f.mu.Unlock()
		if totalWrites != 2 {
			t.Fatalf("total forge writes after 10-goroutine race = %d, want 2", totalWrites)
		}

		// 6. Failed create releases the claim so a subsequent retry with the same key succeeds.
		f.hollow = true
		failCode, _ := doWireWithIdem(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "idem-retry-after-fail",
			map[string]any{"title": "Retryable task"})
		if failCode != http.StatusBadGateway {
			t.Fatalf("hollow forge want 502, got %d", failCode)
		}
		f.hollow = false
		retryCode, retryRaw := doWireWithIdem(t, app, http.MethodPost, "/v1/task/projects/api/issues", "hanzo", "alice", "idem-retry-after-fail",
			map[string]any{"title": "Retryable task"})
		if retryCode != http.StatusCreated {
			t.Fatalf("retry after failed create want 201, got %d (%s)", retryCode, retryRaw)
		}
	})
}
