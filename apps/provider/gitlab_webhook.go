package provider

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"zap-proto.io/zip"
)

// gitlab_webhook.go is GitLab's delivery address: /v1/provider/gitlab/webhook.
// PUBLIC at the JWT layer (GitLab has no Hanzo session) — auth is the secret
// token GitLab sends in `X-Gitlab-Token`, verified fail-closed in constant time
// against the organization's KMS secret (with deployment-level
// GITLAB_WEBHOOK_SECRET fallback for group/system hooks).
//
// Verified Merge Request, Issue, Note, Push, Tag Push, Pipeline, and Job hooks
// are handed to the sync engine (`cloud.Sync` for `git`, `collab`, and `ci`
// syncs) and to the automations engine as verified `gitlab` triggers (with
// bot-actor + provenance + content-hash loop guards) so 3-way
// Factory ⇆ GitHub ⇆ GitLab sync runs 100% event-driven with zero polling.

const (
	gitlabWebhookLeaf      = "/gitlab/webhook"
	gitlabWebhookPath      = "/v1/provider" + gitlabWebhookLeaf
	gitlabWebhookSecret    = "webhook_secret"
	gitlabWebhookSecretEnv = "GITLAB_WEBHOOK_SECRET"
	gitlabMaxWebhookBody   = 8 << 20
)

type gitlabWebhookEvent struct {
	ObjectKind   string `json:"object_kind"`
	EventType    string `json:"event_type"`
	EventName    string `json:"event_name"`
	Ref          string `json:"ref"`
	Before       string `json:"before"`
	After        string `json:"after"`
	SHA          string `json:"sha"`
	BuildID      int64  `json:"build_id"`
	BuildName    string `json:"build_name"`
	BuildStatus  string `json:"build_status"`
	UserUsername string `json:"user_username"`
	UserName     string `json:"user_name"`
	User         *struct {
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"user"`
	Commit *struct {
		ID  string `json:"id"`
		SHA string `json:"sha"`
	} `json:"commit"`
	Project struct {
		ID                int64  `json:"id"`
		Name              string `json:"name"`
		Namespace         string `json:"namespace"`
		PathWithNamespace string `json:"path_with_namespace"`
		WebURL            string `json:"web_url"`
		GitHTTPURL        string `json:"git_http_url"`
		HTTPURL           string `json:"http_url"`
	} `json:"project"`
	ObjectAttributes struct {
		ID           int64  `json:"id"`
		IID          int64  `json:"iid"`
		Action       string `json:"action"`
		Title        string `json:"title"`
		State        string `json:"state"`
		Status       string `json:"status"`
		Ref          string `json:"ref"`
		SHA          string `json:"sha"`
		Note         string `json:"note"`
		NoteableType string `json:"noteable_type"`
		URL          string `json:"url"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		LastCommit   *struct {
			ID string `json:"id"`
		} `json:"last_commit"`
	} `json:"object_attributes"`
	MergeRequest *struct {
		IID   int64  `json:"iid"`
		Title string `json:"title"`
		State string `json:"state"`
		URL   string `json:"url"`
	} `json:"merge_request"`
	Issue *struct {
		IID   int64  `json:"iid"`
		Title string `json:"title"`
		State string `json:"state"`
		URL   string `json:"url"`
	} `json:"issue"`
}

func (ev gitlabWebhookEvent) actor() string {
	if ev.User != nil {
		if u := strings.TrimSpace(cmp.Or(ev.User.Username, ev.User.Name)); u != "" {
			return u
		}
	}
	return strings.TrimSpace(cmp.Or(ev.UserUsername, ev.UserName))
}

func isGitLabBotActor(login string) bool {
	if isBotActor(login) {
		return true
	}
	l := strings.ToLower(strings.TrimSpace(login))
	return (strings.HasPrefix(l, "project_") || strings.HasPrefix(l, "group_")) && strings.Contains(l, "_bot_")
}

func resolveGitLabOrg(ev gitlabWebhookEvent) string {
	full := strings.Trim(strings.TrimSpace(ev.Project.PathWithNamespace), "/")
	topNS := ""
	if full != "" {
		topNS, _, _ = strings.Cut(full, "/")
	}
	ns := strings.TrimSpace(ev.Project.Namespace)
	for _, cand := range []string{full, topNS, ns} {
		if cand == "" {
			continue
		}
		if org, ok := OrgForExternalID("gitlab", cand); ok {
			return org
		}
		if org, ok := OrgForExternalID("gitlab", strings.ToLower(cand)); ok {
			return org
		}
	}
	if ev.Project.ID > 0 {
		if org, ok := OrgForExternalID("gitlab", strconv.FormatInt(ev.Project.ID, 10)); ok {
			return org
		}
	}
	for _, cand := range []string{topNS, ns} {
		if cand == "" {
			continue
		}
		if org, err := factory.AccountOrg(cand); err == nil {
			return org
		}
	}
	return ""
}

func verifyGitLabToken(s *cloud.Service[state], org, token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	if org != "" && s != nil && s.State.kms != nil {
		if sec, err := kmsGet(s, kmsPath(org, "gitlab"), gitlabWebhookSecret); err == nil {
			secStr := strings.TrimSpace(string(sec))
			if secStr != "" && subtle.ConstantTimeCompare([]byte(token), []byte(secStr)) == 1 {
				return true
			}
		}
	}
	if envSec := strings.TrimSpace(env.Or(gitlabWebhookSecretEnv, "")); envSec != "" {
		return subtle.ConstantTimeCompare([]byte(token), []byte(envSec)) == 1
	}
	return false
}

func gitlabNoteableKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mergerequest", "merge_request":
		return "merge_request"
	case "issue":
		return "issue"
	case "commit":
		return "commit"
	case "snippet":
		return "snippet"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func gitlabProjectWebURL(ev gitlabWebhookEvent, fullName string) string {
	for _, raw := range []string{ev.Project.WebURL, ev.Project.GitHTTPURL, ev.Project.HTTPURL} {
		u := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(raw), "/"), ".git")
		if u != "" {
			return u
		}
	}
	if fullName != "" {
		return strings.TrimRight(gitlabBase, "/") + "/" + fullName
	}
	return ""
}

// notifyGitLabSync attaches the org's KMS-custodied GitLab OAuth access token
// when connected and dispatches verified GitLab webhook events to cloud.Sync
// off the delivery goroutine so GitLab's webhook timeout is never blocked.
func notifyGitLabSync(s *cloud.Service[state], org, what string, events ...cloud.SyncEvent) {
	if strings.TrimSpace(org) == "" || len(events) == 0 {
		return
	}
	syncRunOrg(s, org, what, func(ctx context.Context) error {
		var tok string
		if s != nil && kmsReady(s) {
			if b, err := tokenFor(s, ctx, org, "gitlab", accessSecret); err == nil {
				tok = strings.TrimSpace(string(b))
			}
		}
		for _, ev := range events {
			if ev.Org == "" {
				ev.Org = org
			}
			if ev.Token == "" && tok != "" {
				ev.Token = tok
			}
			_, err := cloud.Sync(ctx, ev)
			if err != nil && !errors.Is(err, cloud.ErrSyncUnavailable) && !errors.Is(err, cloud.ErrNoPeer) {
				return err
			}
		}
		return nil
	})
}

// gitlabWebhook verifies and processes an inbound GitLab webhook delivery.
// It fails closed (401) unless X-Gitlab-Token matches the org's KMS webhook
// secret (or GITLAB_WEBHOOK_SECRET), and answers a benign 200 for unknown
// organizations or unsupported event kinds so GitLab does not retry-storm.
func gitlabWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	body := c.Body()
	if len(body) > gitlabMaxWebhookBody {
		return zip.Errorf(http.StatusRequestEntityTooLarge, "payload too large")
	}
	var ev gitlabWebhookEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid payload")
	}
	org := resolveGitLabOrg(ev)
	if !verifyGitLabToken(s, org, c.Header("X-Gitlab-Token")) {
		return zip.Errorf(http.StatusUnauthorized, "invalid token")
	}
	if org == "" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "unknown organization"})
	}

	headerEvent := strings.TrimSpace(c.Header("X-Gitlab-Event"))
	kind := strings.ToLower(strings.TrimSpace(ev.ObjectKind))
	repo := strings.TrimSpace(ev.Project.Name)
	fullName := strings.Trim(strings.TrimSpace(ev.Project.PathWithNamespace), "/")
	if repo == "" && fullName != "" {
		if idx := strings.LastIndex(fullName, "/"); idx >= 0 {
			repo = fullName[idx+1:]
		} else {
			repo = fullName
		}
	}
	webURL := gitlabProjectWebURL(ev, fullName)
	actor := ev.actor()
	dedupeHdr := firstNonEmpty(c.Header("X-Gitlab-Event-UUID"), c.Header("X-Gitlab-Webhook-UUID"))

	var (
		name       string
		dedupe     string
		payload    map[string]any
		syncEvents []cloud.SyncEvent
	)
	switch {
	case headerEvent == "Merge Request Hook" || kind == "merge_request":
		name = triggerName("merge_request", ev.ObjectAttributes.Action)
		dedupe = firstNonEmpty(dedupeHdr, fmt.Sprintf("mr:%s!%d:%s", fullName, ev.ObjectAttributes.IID, ev.ObjectAttributes.Action))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "action": ev.ObjectAttributes.Action,
			"number": ev.ObjectAttributes.IID, "title": ev.ObjectAttributes.Title,
			"state": ev.ObjectAttributes.State, "html_url": ev.ObjectAttributes.URL,
			"head": ev.ObjectAttributes.SourceBranch, "base": ev.ObjectAttributes.TargetBranch,
			"sender": actor,
		}
		headSHA := ""
		if ev.ObjectAttributes.LastCommit != nil {
			headSHA = strings.TrimSpace(ev.ObjectAttributes.LastCommit.ID)
		}
		if webURL != "" {
			syncEvents = append(syncEvents, cloud.SyncEvent{
				Kind: "collab", Provider: "gitlab", Org: org,
				Locator: webURL, Repo: repo, After: headSHA, Actor: actor,
			})
		}
	case headerEvent == "Issue Hook" || kind == "issue":
		name = triggerName("issue", ev.ObjectAttributes.Action)
		dedupe = firstNonEmpty(dedupeHdr, fmt.Sprintf("issue:%s#%d:%s", fullName, ev.ObjectAttributes.IID, ev.ObjectAttributes.Action))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "action": ev.ObjectAttributes.Action,
			"number": ev.ObjectAttributes.IID, "title": ev.ObjectAttributes.Title,
			"state": ev.ObjectAttributes.State, "html_url": ev.ObjectAttributes.URL,
			"sender": actor,
		}
		if webURL != "" {
			syncEvents = append(syncEvents, cloud.SyncEvent{
				Kind: "collab", Provider: "gitlab", Org: org,
				Locator: webURL, Repo: repo, Actor: actor,
			})
		}
	case headerEvent == "Note Hook" || kind == "note":
		nKind := gitlabNoteableKind(ev.ObjectAttributes.NoteableType)
		name = triggerName("note", nKind)
		var num int64
		if ev.MergeRequest != nil && ev.MergeRequest.IID > 0 {
			num = ev.MergeRequest.IID
		} else if ev.Issue != nil && ev.Issue.IID > 0 {
			num = ev.Issue.IID
		}
		dedupe = firstNonEmpty(dedupeHdr, fmt.Sprintf("note:%s#%d:%d", fullName, num, ev.ObjectAttributes.ID))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "noteable_type": nKind,
			"is_pull": nKind == "merge_request", "number": num,
			"comment_id": ev.ObjectAttributes.ID, "comment_body": ev.ObjectAttributes.Note,
			"html_url": ev.ObjectAttributes.URL, "sender": actor,
		}
		if webURL != "" {
			syncEvents = append(syncEvents, cloud.SyncEvent{
				Kind: "collab", Provider: "gitlab", Org: org,
				Locator: webURL, Repo: repo, Actor: actor,
			})
		}
	case headerEvent == "Push Hook" || kind == "push" || headerEvent == "Tag Push Hook" || kind == "tag_push":
		name = "push"
		if headerEvent == "Tag Push Hook" || kind == "tag_push" {
			name = "tag_push"
		}
		dedupe = firstNonEmpty(dedupeHdr, ev.After, fmt.Sprintf("%s:%s:%s", name, fullName, ev.Ref))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "ref": ev.Ref, "branch": refShort(ev.Ref),
			"before": ev.Before, "after": ev.After, "pusher": actor,
		}
		// Never propagate branch/tag deletions (all-zero After) to canonical Factory.
		if webURL != "" && strings.HasPrefix(ev.Ref, "refs/") && strings.Trim(strings.TrimSpace(ev.After), "0") != "" {
			syncEvents = append(syncEvents, cloud.SyncEvent{
				Kind: "git", Provider: "gitlab", Org: org,
				Locator: webURL + ".git", Repo: repo, Ref: ev.Ref,
				Before: ev.Before, After: ev.After, Actor: actor,
			})
		}
	case headerEvent == "Pipeline Hook" || kind == "pipeline":
		status := strings.TrimSpace(ev.ObjectAttributes.Status)
		name = triggerName("pipeline", status)
		sha := strings.TrimSpace(ev.ObjectAttributes.SHA)
		if sha == "" && ev.Commit != nil {
			sha = strings.TrimSpace(cmp.Or(ev.Commit.ID, ev.Commit.SHA))
		}
		ref := strings.TrimSpace(cmp.Or(ev.ObjectAttributes.Ref, ev.Ref))
		dedupe = firstNonEmpty(dedupeHdr, fmt.Sprintf("pipeline:%s:%d:%s", fullName, ev.ObjectAttributes.ID, status))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "pipeline_id": ev.ObjectAttributes.ID,
			"status": status, "ref": ref, "sha": sha, "sender": actor,
		}
		if webURL != "" {
			syncEvents = append(syncEvents,
				cloud.SyncEvent{Kind: "ci", Provider: "gitlab", Org: org, Locator: webURL, Repo: repo, Ref: ref, After: sha, Actor: actor},
				cloud.SyncEvent{Kind: "collab", Provider: "gitlab", Org: org, Locator: webURL, Repo: repo, Ref: ref, After: sha, Actor: actor},
			)
		}
	case headerEvent == "Job Hook" || headerEvent == "Build Hook" || kind == "build":
		status := strings.TrimSpace(cmp.Or(ev.BuildStatus, ev.ObjectAttributes.Status))
		name = triggerName("build", status)
		sha := strings.TrimSpace(cmp.Or(ev.SHA, ev.ObjectAttributes.SHA))
		if sha == "" && ev.Commit != nil {
			sha = strings.TrimSpace(cmp.Or(ev.Commit.SHA, ev.Commit.ID))
		}
		ref := strings.TrimSpace(cmp.Or(ev.Ref, ev.ObjectAttributes.Ref))
		dedupe = firstNonEmpty(dedupeHdr, fmt.Sprintf("build:%s:%d:%s", fullName, ev.BuildID, status))
		payload = map[string]any{
			"repo": repo, "full_name": fullName, "build_id": ev.BuildID,
			"build_name": ev.BuildName, "status": status, "ref": ref, "sha": sha, "sender": actor,
		}
		if webURL != "" {
			syncEvents = append(syncEvents,
				cloud.SyncEvent{Kind: "ci", Provider: "gitlab", Org: org, Locator: webURL, Repo: repo, Ref: ref, After: sha, Actor: actor},
				cloud.SyncEvent{Kind: "collab", Provider: "gitlab", Org: org, Locator: webURL, Repo: repo, Ref: ref, After: sha, Actor: actor},
			)
		}
	default:
		return c.JSON(http.StatusOK, map[string]any{"ignored": "event"})
	}

	if len(syncEvents) > 0 {
		notifyGitLabSync(s, org, "gitlab "+name+" sync", syncEvents...)
	}
	triggered := false
	if !isGitLabBotActor(actor) {
		fireTrigger(c.Context(), org, "gitlab", name, dedupe, 0, payload)
		triggered = true
	}
	return c.JSON(http.StatusOK, map[string]any{"triggered": triggered, "synced": len(syncEvents) > 0, "event": name, "org": org})
}
