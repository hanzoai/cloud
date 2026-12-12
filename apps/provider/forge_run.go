package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	cipeer "hanzo.ai/cloud/client/ci"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// ciBudget bounds how long a delivery waits for ci to record a run.
const ciBudget = 10 * time.Second

// forgeRun is the subset of the forge's workflow_run delivery the ledger keeps.
type forgeRun struct {
	Action      string `json:"action"`
	WorkflowRun struct {
		ID         int64  `json:"id"`
		Attempt    int    `json:"run_attempt"`
		Path       string `json:"path"`
		Name       string `json:"name"`
		Event      string `json:"event"`
		Branch     string `json:"head_branch"`
		SHA        string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		URL        string `json:"html_url"`
		Updated    string `json:"updated_at"`
		Completed  string `json:"completed_at"`
		Actor      struct {
			Login string `json:"login"`
		} `json:"actor"`
	} `json:"workflow_run"`
	Repository struct {
		Name  string `json:"name"`
		Owner struct {
			Login    string `json:"login"`
			Username string `json:"username"`
		} `json:"owner"`
	} `json:"repository"`
}

// forgeRunDone tells ci that a run completed, for the org the repository's
// namespace maps to.
//
// The signature was verified before this is reached, so the report carries the
// provenance "webhook". Only a COMPLETED run with a conclusion is a fact worth
// recording; every other action is acknowledged and ignored. A run ci could not
// record answers 503, so the forge's own delivery log shows the failure and a
// redelivery (or ci's reconciler) lands the same event under the same key.
func forgeRunDone(s *cloud.Service[state], c *zip.Ctx, body []byte) error {
	var ev forgeRun
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid workflow_run payload")
	}
	owner := cmp.Or(ev.Repository.Owner.Login, ev.Repository.Owner.Username)
	r := ev.WorkflowRun
	if owner == "" || ev.Repository.Name == "" || r.ID == 0 {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "not a workflow run"})
	}
	if ev.Action != "completed" || r.Status != "completed" || r.Conclusion == "" || r.SHA == "" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": ev.Action})
	}
	org, err := forge.Org(owner)
	if err != nil {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "forge namespace maps to no org"})
	}
	in := &client.CiRunIn{
		Repo: owner + "/" + ev.Repository.Name, Run: r.ID, Attempt: r.Attempt,
		Workflow: strings.TrimSuffix(strings.SplitN(r.Path, "@", 2)[0], "/"), Event: r.Event, Ref: r.Branch,
		Commit: r.SHA, Conclusion: r.Conclusion, Actor: r.Actor.Login, URL: r.URL,
		CompletedAt: stamp(cmp.Or(r.Completed, r.Updated)), Provenance: "webhook",
		Delivery: cmp.Or(c.Header("X-Forgejo-Delivery"), c.Header("X-Gitea-Delivery"), c.Header("X-GitHub-Delivery")),
	}
	out, err := recordRun(c.Context(), org, in)
	if err != nil {
		s.Log.Error("forge webhook: ci did not record a completed run", "org", org, "repo", in.Repo, "run", in.Run, "err", err)
		return zip.Errorf(http.StatusServiceUnavailable, "the run could not be recorded; redeliver")
	}
	return c.JSON(http.StatusOK, map[string]any{"recorded": out.Key, "fresh": out.Fresh, "replay": out.Replay})
}

// recordRun is the one call into ci, replaceable by a test.
var recordRun = func(ctx context.Context, org string, in *client.CiRunIn) (*client.CiRunRecorded, error) {
	ctx, cancel := context.WithTimeout(cloud.For(ctx, org), ciBudget)
	defer cancel()
	return cipeer.CiRunRecord(ctx, in)
}

// stamp is an RFC 3339 time as unix seconds, or 0 when it is absent or unread.
func stamp(s string) int64 {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || t.Unix() <= 0 {
		return 0
	}
	return t.Unix()
}

