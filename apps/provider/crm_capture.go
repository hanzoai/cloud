package provider

// crm_capture.go — best-effort CRM and Event plane ingestion for provider
// social messaging (Facebook Messenger, Instagram Direct) and GitHub PR
// maintainer interactions.
//
// Provider lives inside apps/provider and cannot import sibling app packages,
// so CRM records flow through client/framework (crm.Contact, crm.Conversation,
// crm.Interaction) and telemetry flows through client/event (EventCapture).
// Every call is bounded, detached, panic-guarded, and fails gracefully when
// peer services are unmounted in standalone unit tests.

import (
	"cmp"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	eventpeer "hanzo.ai/cloud/client/event"
	frameworkpeer "hanzo.ai/cloud/client/framework"
	"hanzo.ai/cloud/sdk"
)

const (
	crmCaptureBudget  = 3 * time.Second
	maxCRMSnippetLen  = 280
	crmProductName    = "provider"
	crmDoctypeContact = "crm.Contact"
	crmDoctypeConv    = "crm.Conversation"
	crmDoctypeInter   = "crm.Interaction"
)

var (
	crmCaptureSem = make(chan struct{}, 32)
	crmCaptureMu  sync.Mutex

	// Package-level peer call variables so standalone unit tests can inspect
	// outbound CRM & Event plane captures without standing up child sockets.
	crmEventCaptureFn = eventpeer.EventCapture
	crmFwInstalledFn  = frameworkpeer.FrameworkInstalled
	crmFwFindFn       = frameworkpeer.FrameworkFind
	crmFwIngestFn     = frameworkpeer.FrameworkIngest
)

type crmCapturePayload struct {
	org         string
	eventName   string
	eventID     string
	subject     string
	attrs       []client.Signal
	contactKey  string
	contactName string
	contactTags string
	threadID    string
	threadTitle string
	externalID  string
	channel     string
	provider    string
	kind        string
	direction   string
	interTitle  string
	body        string
	occurredAt  string
	metadata    map[string]any
}

// emitMetaDMInteraction forwards an inbound or outbound Facebook Page /
// Instagram Direct message to the org's event plane and CRM (Contact,
// Conversation, Interaction), best-effort and asynchronously.
func emitMetaDMInteraction(s *cloud.Service[state], org, direction, surface, accountID, contactExternalID, messageID, text string, occurredAt time.Time) {
	org = strings.TrimSpace(org)
	surface = strings.ToLower(strings.TrimSpace(surface))
	contactExternalID = strings.TrimSpace(contactExternalID)
	if org == "" || surface == "" || contactExternalID == "" {
		return
	}
	if direction != "in" && direction != "out" {
		direction = "in"
	}
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	eventName := "meta_dm_received"
	titleVerb := "from"
	if direction == "out" {
		eventName = "meta_dm_sent"
		titleVerb = "to"
	}
	label := "Facebook"
	if surface == "instagram" {
		label = "Instagram"
	}
	threadID := surface + ":" + cmp.Or(strings.TrimSpace(accountID), "default") + ":" + contactExternalID
	extID := strings.TrimSpace(messageID)
	if extID == "" {
		extID = threadID + ":" + direction + ":" + strconv.FormatInt(occurredAt.UnixNano(), 10)
	}
	snippet := truncateSnippet(text, maxCRMSnippetLen)
	contactKey := surface + ":" + contactExternalID

	dispatchCRMCapture(s, crmCapturePayload{
		org:         org,
		eventName:   eventName,
		eventID:     eventName + ":" + surface + ":" + extID,
		subject:     "meta:" + surface + ":" + contactExternalID,
		contactKey:  contactKey,
		contactName: label + " " + contactExternalID,
		contactTags: surface + ",dm",
		threadID:    threadID,
		threadTitle: label + " DM with " + contactExternalID,
		externalID:  "meta_dm:" + surface + ":" + extID,
		channel:     surface,
		provider:    surface,
		kind:        "dm",
		direction:   direction,
		interTitle:  label + " DM " + titleVerb + " " + contactExternalID,
		body:        snippet,
		occurredAt:  occurredAt.UTC().Format(time.RFC3339),
		attrs: []client.Signal{
			{Name: "provider", Value: surface},
			{Name: "channel", Value: surface},
			{Name: "direction", Value: direction},
			{Name: "account_id", Value: accountID},
			{Name: "external_user_id", Value: contactExternalID},
			{Name: "message_id", Value: messageID},
			{Name: "thread_id", Value: threadID},
		},
		metadata: map[string]any{
			"kind":             "meta_dm",
			"surface":          surface,
			"direction":        direction,
			"account_id":       accountID,
			"external_user_id": contactExternalID,
			"message_id":       messageID,
			"thread_id":        threadID,
			"body_snippet":     snippet,
		},
	})
}

type githubPRCaptureInput struct {
	Org        string
	Login      string
	Repo       string
	PRNumber   int
	PRURL      string
	Action     string
	Direction  string
	Snippet    string
	ExternalID string
}

// emitGitHubPRInteraction emits a github_pr interaction into the org's event
// plane and CRM maintainer tracking when a PR is opened, commented on, or merged.
func emitGitHubPRInteraction(s *cloud.Service[state], in githubPRCaptureInput) {
	org := strings.TrimSpace(in.Org)
	repo := strings.TrimSpace(in.Repo)
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if org == "" || repo == "" || in.PRNumber <= 0 || action == "" {
		return
	}
	login := strings.TrimSpace(in.Login)
	if login == "" {
		login = "github-contributor"
	}
	prURL := strings.TrimSpace(in.PRURL)
	if prURL == "" {
		prURL = "https://github.com/" + repo + "/pull/" + strconv.Itoa(in.PRNumber)
	}
	direction := cmp.Or(strings.TrimSpace(in.Direction), "in")
	snippet := truncateSnippet(in.Snippet, maxCRMSnippetLen)
	extID := strings.TrimSpace(in.ExternalID)
	if extID == "" {
		extID = repo + "#" + strconv.Itoa(in.PRNumber) + ":" + action
	}
	threadID := "github:" + repo + "#" + strconv.Itoa(in.PRNumber)
	numStr := strconv.Itoa(in.PRNumber)
	kind := "social"
	if action == "commented" {
		kind = "comment"
	}

	dispatchCRMCapture(s, crmCapturePayload{
		org:         org,
		eventName:   "github_pr",
		eventID:     "github_pr:" + extID,
		subject:     "github:" + login,
		contactKey:  "github:" + login,
		contactName: login,
		contactTags: "github,maintainer",
		threadID:    threadID,
		threadTitle: "PR #" + numStr + " on " + repo,
		externalID:  "github_pr:" + extID,
		channel:     "github",
		provider:    "github",
		kind:        kind,
		direction:   direction,
		interTitle:  "GitHub PR #" + numStr + " " + action + " (" + repo + ")",
		body:        snippet,
		occurredAt:  time.Now().UTC().Format(time.RFC3339),
		attrs: []client.Signal{
			{Name: "interaction_kind", Value: "github_pr"},
			{Name: "maintainer", Value: login},
			{Name: "repo", Value: repo},
			{Name: "pr_number", Value: numStr},
			{Name: "pr_url", Value: prURL},
			{Name: "action", Value: action},
			{Name: "body_snippet", Value: snippet},
		},
		metadata: map[string]any{
			"kind":         "github_pr",
			"maintainer":   login,
			"repo":         repo,
			"pr_number":    in.PRNumber,
			"pr_url":       prURL,
			"action":       action,
			"body_snippet": snippet,
		},
	})
}

// tellGitHubPRCRM inspects verified GitHub webhook deliveries and records CRM
// maintainer visibility for PR open, comment, review, and merge activity.
func tellGitHubPRCRM(s *cloud.Service[state], event, delivery string, body []byte) {
	switch event {
	case "pull_request", "issue_comment", "pull_request_review_comment", "pull_request_review":
	default:
		return
	}
	var base struct {
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if json.Unmarshal(body, &base) != nil || base.Installation.ID == 0 {
		return
	}
	org, ok := OrgForExternalID("github", strconv.FormatInt(base.Installation.ID, 10))
	if !ok {
		return
	}

	switch event {
	case "pull_request":
		var ev struct {
			Action string `json:"action"`
			Pull   struct {
				Number  int    `json:"number"`
				Title   string `json:"title"`
				Body    string `json:"body"`
				HTMLURL string `json:"html_url"`
				Merged  bool   `json:"merged"`
				User    *struct {
					Login string `json:"login"`
				} `json:"user"`
			} `json:"pull_request"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Sender githubActor `json:"sender"`
		}
		if json.Unmarshal(body, &ev) != nil || ev.Pull.Number <= 0 || ev.Repository.FullName == "" {
			return
		}
		action := ev.Action
		switch action {
		case "opened", "reopened":
		case "closed":
			if !ev.Pull.Merged {
				return
			}
			action = "merged"
		default:
			return
		}
		login := ev.Sender.Login
		if ev.Pull.User != nil && ev.Pull.User.Login != "" {
			login = ev.Pull.User.Login
		}
		if action == "merged" && ev.Sender.Login != "" {
			login = ev.Sender.Login
		}
		extID := ev.Repository.FullName + "#" + strconv.Itoa(ev.Pull.Number) + ":" + action + ":" + cmp.Or(strings.TrimSpace(delivery), "webhook")
		emitGitHubPRInteraction(s, githubPRCaptureInput{
			Org:        org,
			Login:      login,
			Repo:       ev.Repository.FullName,
			PRNumber:   ev.Pull.Number,
			PRURL:      ev.Pull.HTMLURL,
			Action:     action,
			Direction:  "in",
			Snippet:    cmp.Or(ev.Pull.Body, ev.Pull.Title),
			ExternalID: extID,
		})

	case "issue_comment":
		var ev struct {
			Action string `json:"action"`
			Issue  struct {
				Number      int             `json:"number"`
				Title       string          `json:"title"`
				HTMLURL     string          `json:"html_url"`
				PullRequest json.RawMessage `json:"pull_request"`
				User        struct {
					Login string `json:"login"`
				} `json:"user"`
			} `json:"issue"`
			Comment struct {
				ID      int64  `json:"id"`
				Body    string `json:"body"`
				HTMLURL string `json:"html_url"`
				User    struct {
					Login string `json:"login"`
				} `json:"user"`
			} `json:"comment"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Sender githubActor `json:"sender"`
		}
		if json.Unmarshal(body, &ev) != nil || ev.Action != "created" || ev.Issue.Number <= 0 || ev.Repository.FullName == "" {
			return
		}
		rawPR := strings.TrimSpace(string(ev.Issue.PullRequest))
		if rawPR == "" || rawPR == "null" {
			return
		}
		login := cmp.Or(ev.Comment.User.Login, ev.Sender.Login, ev.Issue.User.Login)
		extID := ev.Repository.FullName + "#" + strconv.Itoa(ev.Issue.Number) + ":comment:" + cmp.Or(strconv.FormatInt(ev.Comment.ID, 10), strings.TrimSpace(delivery), "webhook")
		emitGitHubPRInteraction(s, githubPRCaptureInput{
			Org:        org,
			Login:      login,
			Repo:       ev.Repository.FullName,
			PRNumber:   ev.Issue.Number,
			PRURL:      cmp.Or(ev.Issue.HTMLURL, ev.Comment.HTMLURL),
			Action:     "commented",
			Direction:  "in",
			Snippet:    cmp.Or(ev.Comment.Body, ev.Issue.Title),
			ExternalID: extID,
		})

	case "pull_request_review_comment":
		var ev struct {
			Action  string `json:"action"`
			Comment struct {
				ID      int64       `json:"id"`
				Body    string      `json:"body"`
				HTMLURL string      `json:"html_url"`
				User    githubActor `json:"user"`
			} `json:"comment"`
			PullRequest struct {
				Number  int    `json:"number"`
				Title   string `json:"title"`
				HTMLURL string `json:"html_url"`
				User    *struct {
					Login string `json:"login"`
				} `json:"user"`
			} `json:"pull_request"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Sender githubActor `json:"sender"`
		}
		if json.Unmarshal(body, &ev) != nil || ev.Action != "created" || ev.PullRequest.Number <= 0 || ev.Repository.FullName == "" {
			return
		}
		prAuthor := ""
		if ev.PullRequest.User != nil {
			prAuthor = ev.PullRequest.User.Login
		}
		login := cmp.Or(ev.Comment.User.Login, ev.Sender.Login, prAuthor)
		extID := ev.Repository.FullName + "#" + strconv.Itoa(ev.PullRequest.Number) + ":review_comment:" + cmp.Or(strconv.FormatInt(ev.Comment.ID, 10), strings.TrimSpace(delivery), "webhook")
		emitGitHubPRInteraction(s, githubPRCaptureInput{
			Org:        org,
			Login:      login,
			Repo:       ev.Repository.FullName,
			PRNumber:   ev.PullRequest.Number,
			PRURL:      cmp.Or(ev.PullRequest.HTMLURL, ev.Comment.HTMLURL),
			Action:     "commented",
			Direction:  "in",
			Snippet:    cmp.Or(ev.Comment.Body, ev.PullRequest.Title),
			ExternalID: extID,
		})

	case "pull_request_review":
		var ev struct {
			Action string `json:"action"`
			Review struct {
				ID      int64       `json:"id"`
				Body    string      `json:"body"`
				HTMLURL string      `json:"html_url"`
				User    githubActor `json:"user"`
			} `json:"review"`
			PullRequest struct {
				Number  int    `json:"number"`
				Title   string `json:"title"`
				HTMLURL string `json:"html_url"`
				User    *struct {
					Login string `json:"login"`
				} `json:"user"`
			} `json:"pull_request"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Sender githubActor `json:"sender"`
		}
		if json.Unmarshal(body, &ev) != nil || ev.Action != "submitted" || ev.PullRequest.Number <= 0 || ev.Repository.FullName == "" || strings.TrimSpace(ev.Review.Body) == "" {
			return
		}
		prAuthor := ""
		if ev.PullRequest.User != nil {
			prAuthor = ev.PullRequest.User.Login
		}
		login := cmp.Or(ev.Review.User.Login, ev.Sender.Login, prAuthor)
		extID := ev.Repository.FullName + "#" + strconv.Itoa(ev.PullRequest.Number) + ":review:" + cmp.Or(strconv.FormatInt(ev.Review.ID, 10), strings.TrimSpace(delivery), "webhook")
		emitGitHubPRInteraction(s, githubPRCaptureInput{
			Org:        org,
			Login:      login,
			Repo:       ev.Repository.FullName,
			PRNumber:   ev.PullRequest.Number,
			PRURL:      cmp.Or(ev.PullRequest.HTMLURL, ev.Review.HTMLURL),
			Action:     "commented",
			Direction:  "in",
			Snippet:    cmp.Or(ev.Review.Body, ev.PullRequest.Title),
			ExternalID: extID,
		})
	}
}

func dispatchCRMCapture(s *cloud.Service[state], p crmCapturePayload) {
	select {
	case crmCaptureSem <- struct{}{}:
	default:
		if s != nil {
			s.Log.Debug("crm capture dropped: queue at capacity", "event", p.eventName, "org", p.org)
		}
		return
	}
	if p.org != "" && p.provider != "" {
		detail := p.externalID
		if detail == "" {
			detail = p.eventID
		}
		if detail == "" {
			detail = p.eventName
		}
		cloud.EmitLifecycle(cloud.For(context.Background(), p.org), cloud.LifecycleEvent{
			Kind:   cloud.LifecycleKind("crm.interaction." + strings.ToLower(strings.TrimSpace(p.provider))),
			Org:    p.org,
			Detail: detail,
		})
	}
	// Snapshot peer call hooks on the caller goroutine to avoid data races with test cleanups.
	eventFn := crmEventCaptureFn
	baseMirrorFn := crmBaseMirrorFn
	fwInstalledFn := crmFwInstalledFn
	fwFindFn := crmFwFindFn
	fwIngestFn := crmFwIngestFn

	go func() {
		defer func() {
			<-crmCaptureSem
			if r := recover(); r != nil && s != nil {
				s.Log.Warn("crm capture panic recovered", "event", p.eventName, "panic", r)
			}
		}()

		ctx, cancel := context.WithTimeout(cloud.For(context.Background(), p.org), crmCaptureBudget)
		defer cancel()

		if baseMirrorFn != nil {
			baseMirrorFn(ctx, p)
		}

		if eventFn != nil {
			if _, err := eventFn(ctx, &client.EventIn{
				ID:         p.eventID,
				Name:       p.eventName,
				Product:    crmProductName,
				Subject:    p.subject,
				At:         p.occurredAt,
				Attributes: p.attrs,
			}); err != nil && s != nil {
				s.Log.Debug("crm capture: event plane unavailable", "event", p.eventName, "err", err)
			}
		}

		if fwInstalledFn == nil || fwFindFn == nil || fwIngestFn == nil {
			return
		}
		inst, err := fwInstalledFn(ctx, &client.FwRef{Doctype: crmDoctypeInter})
		if err != nil || inst == nil || !inst.Installed {
			return
		}

		crmCaptureMu.Lock()
		contactName, err := ensureCRMContact(ctx, fwFindFn, fwIngestFn, p)
		if err != nil || contactName == "" {
			crmCaptureMu.Unlock()
			if s != nil && err != nil {
				s.Log.Debug("crm capture: ensure contact skipped", "err", err)
			}
			return
		}

		if p.externalID != "" {
			existing, err := fwFindFn(ctx, &client.FwFindIn{
				Doctype: crmDoctypeInter,
				Field:   "external_id",
				Value:   p.externalID,
			})
			if err == nil && existing != nil && existing.Name != "" {
				crmCaptureMu.Unlock()
				return
			}
		}

		convName, _ := ensureCRMConversation(ctx, fwFindFn, fwIngestFn, contactName, p)
		crmCaptureMu.Unlock()
		payload := map[string]any{
			"subject":     p.interTitle,
			"contact":     contactName,
			"kind":        p.kind,
			"direction":   p.direction,
			"channel":     p.channel,
			"provider":    p.provider,
			"external_id": p.externalID,
			"thread_id":   p.threadID,
			"body":        p.body,
			"occurred_at": p.occurredAt,
			"metadata":    p.metadata,
		}
		if convName != "" {
			payload["conversation"] = convName
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		if _, err := fwIngestFn(ctx, &client.FwIngestIn{
			Doctype: crmDoctypeInter,
			Data:    raw,
		}); err != nil && s != nil {
			s.Log.Debug("crm capture: ingest interaction skipped", "event", p.eventName, "err", err)
		}
	}()
}

func ensureCRMContact(ctx context.Context, fwFind func(context.Context, *client.FwFindIn) (*client.FwFound, error), fwIngest func(context.Context, *client.FwIngestIn) (*client.FwIngested, error), p crmCapturePayload) (string, error) {
	if found, err := fwFind(ctx, &client.FwFindIn{
		Doctype: crmDoctypeContact,
		Field:   "source",
		Value:   p.contactKey,
	}); err == nil && found != nil && found.Name != "" {
		return found.Name, nil
	}
	raw, err := json.Marshal(map[string]any{
		"name":           p.contactName,
		"source":         p.contactKey,
		"lifecycle":      "lead",
		"tags":           p.contactTags,
		"last_contacted": p.occurredAt,
		"notes":          p.threadTitle,
	})
	if err != nil {
		return "", err
	}
	created, err := fwIngest(ctx, &client.FwIngestIn{
		Doctype: crmDoctypeContact,
		Data:    raw,
	})
	if err != nil || created == nil {
		return "", err
	}
	return created.Name, nil
}

func ensureCRMConversation(ctx context.Context, fwFind func(context.Context, *client.FwFindIn) (*client.FwFound, error), fwIngest func(context.Context, *client.FwIngestIn) (*client.FwIngested, error), contactName string, p crmCapturePayload) (string, error) {
	if p.threadID == "" {
		return "", nil
	}
	if found, err := fwFind(ctx, &client.FwFindIn{
		Doctype: crmDoctypeConv,
		Field:   "external_thread_id",
		Value:   p.threadID,
	}); err == nil && found != nil && found.Name != "" {
		return found.Name, nil
	}
	raw, err := json.Marshal(map[string]any{
		"subject":            p.threadTitle,
		"contact":            contactName,
		"channel":            p.channel,
		"provider":           p.provider,
		"external_thread_id": p.threadID,
		"status":             "open",
		"last_message_at":    p.occurredAt,
		"metadata":           p.metadata,
	})
	if err != nil {
		return "", err
	}
	created, err := fwIngest(ctx, &client.FwIngestIn{
		Doctype: crmDoctypeConv,
		Data:    raw,
	})
	if err != nil || created == nil {
		return "", err
	}
	return created.Name, nil
}

func truncateSnippet(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " "))
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return string(r[:maxLen])
	}
	return string(r[:maxLen-3]) + "..."
}
