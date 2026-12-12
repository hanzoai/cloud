package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"hanzo.ai/cloud/client"
)

const runSHA = "cccccccccccccccccccccccccccccccccccccccc"

func runBody(t *testing.T, action, status, conclusion, owner string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"action": action,
		"workflow_run": map[string]any{"id": 42, "run_attempt": 2, "path": "ci.yml@refs/heads/main", "event": "push",
			"head_branch": "main", "head_sha": runSHA, "status": status, "conclusion": conclusion,
			"completed_at": "2026-12-11T10:00:00Z", "actor": map[string]any{"login": "zeekay"}},
		"repository": map[string]any{"name": "cloud", "owner": map[string]any{"login": owner}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func recorder(t *testing.T, err error) *[]*client.CiRunIn {
	t.Helper()
	var got []*client.CiRunIn
	was := recordRun
	recordRun = func(_ context.Context, org string, in *client.CiRunIn) (*client.CiRunRecorded, error) {
		if org != "hanzo" {
			t.Errorf("recorded for org %q", org)
		}
		got = append(got, in)
		return &client.CiRunRecorded{Key: "k", Fresh: true}, err
	}
	t.Cleanup(func() { recordRun = was })
	return &got
}

// A signed workflow_run completion is recorded for the org that owns the
// namespace, with the webhook as its provenance and the forge's own delivery id.
func TestForgeWebhookRecordsACompletedRun(t *testing.T) {
	got := recorder(t, nil)
	resp := forgePostH(t, forgeApp(t, "s3cret"), "s3cret", runBody(t, "completed", "completed", "success", "hanzoai"),
		map[string]string{"X-Forgejo-Event": "workflow_run", "X-Forgejo-Delivery": "dlv-9"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(*got) != 1 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d, recorded %d: %s", resp.StatusCode, len(*got), b)
	}
	in := (*got)[0]
	if in.Repo != "hanzoai/cloud" || in.Run != 42 || in.Attempt != 2 || in.Commit != runSHA || in.Conclusion != "success" ||
		in.Provenance != "webhook" || in.Delivery != "dlv-9" || in.Workflow != "ci.yml" || in.CompletedAt == 0 {
		t.Fatalf("recorded %+v", in)
	}
}

// A bad signature records nothing: provenance is the HMAC, not the body.
func TestForgeWebhookRecordsNoRunWithoutAValidSignature(t *testing.T) {
	got := recorder(t, nil)
	for _, sig := range []string{"", "other"} {
		resp := forgePostH(t, forgeApp(t, "s3cret"), sig, runBody(t, "completed", "completed", "success", "hanzoai"),
			map[string]string{"X-Forgejo-Event": "workflow_run"})
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("signature %q: %d, want 401", sig, resp.StatusCode)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("recorded %d runs from unauthenticated deliveries", len(*got))
	}
}

// What is not a finished run, or belongs to no org, is acknowledged and ignored.
func TestForgeWebhookIgnoresWhatIsNotACompletedRunOfAnOrg(t *testing.T) {
	got := recorder(t, nil)
	h := map[string]string{"X-Forgejo-Event": "workflow_run"}
	for name, body := range map[string][]byte{
		"requested":    runBody(t, "requested", "queued", "", "hanzoai"),
		"in progress":  runBody(t, "in_progress", "in_progress", "", "hanzoai"),
		"no result":    runBody(t, "completed", "completed", "", "hanzoai"),
		"unmapped org": runBody(t, "completed", "completed", "success", "nobody-here"),
	} {
		resp := forgePostH(t, forgeApp(t, "s3cret"), "s3cret", body, h)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d, want 200", name, resp.StatusCode)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("recorded %d runs", len(*got))
	}
}

// A run ci could not record is a 503, so the forge shows the failed delivery and
// redelivers; answering 200 would lose the event.
func TestForgeWebhookFailsWhenTheRunCannotBeRecorded(t *testing.T) {
	recorder(t, errors.New("ci is down"))
	resp := forgePostH(t, forgeApp(t, "s3cret"), "s3cret", runBody(t, "completed", "completed", "failure", "hanzoai"),
		map[string]string{"X-Forgejo-Event": "workflow_run"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", resp.StatusCode)
	}
}
