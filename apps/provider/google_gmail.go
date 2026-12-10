package provider

// google_gmail.go exposes per-user Gmail operations (list/search, read, create
// draft, send) backed by the signed-in caller's KMS-sealed Google OAuth token
// (google_user.go) and reusing RFC 5322 composition and send helpers from
// google_send.go.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"zap-proto.io/zip"
)

// Package var (not const) so tests can point Gmail API calls at an httptest server.
var googleUserGmailAPIBase = "https://gmail.googleapis.com/gmail/v1/users/me"

const (
	googleGmailDefaultMaxResults = 20
	googleGmailMaxResults        = 50
	googleGmailMetaWorkers       = 6
	googleGmailMaxReadBytes      = 256 << 10 // 256 KiB cap for decoded message body
)

// ── wire types ───────────────────────────────────────────────────────────────

// googleGmailListMessagesIn searches or lists messages in the caller's Gmail mailbox.
type googleGmailListMessagesIn struct {
	// Q is an optional Gmail search query, e.g. "from:alice@example.com is:unread".
	Q string `json:"q"`
	// MaxResults caps how many messages are returned per page (1-50, default 20).
	MaxResults int `json:"maxResults"`
	// PageToken continues listing from the previous response's nextPageToken.
	PageToken string `json:"pageToken"`
}

// googleGmailMessageSummary is the header summary of one Gmail message.
type googleGmailMessageSummary struct {
	// ID is Gmail's message identifier.
	ID string `json:"id"`
	// ThreadID is Gmail's conversation thread identifier.
	ThreadID string `json:"threadId"`
	// Subject is the decoded Subject header.
	Subject string `json:"subject"`
	// From is the sender address header.
	From string `json:"from"`
	// To is the recipient address header.
	To string `json:"to"`
	// Date is the Date header recorded on the message.
	Date string `json:"date"`
	// Snippet is Gmail's short plain-text preview snippet.
	Snippet string `json:"snippet"`
	// LabelIDs are the Gmail label IDs attached to the message (e.g. INBOX, UNREAD).
	LabelIDs []string `json:"labelIds,omitempty"`
}

// googleGmailListMessagesOut is one page of Gmail message summaries.
type googleGmailListMessagesOut struct {
	// Messages are the matching message summaries in Gmail's returned order. Never null.
	Messages []googleGmailMessageSummary `json:"messages"`
	// NextPageToken continues this search; empty when there are no more pages.
	NextPageToken string `json:"nextPageToken,omitempty"`
}

// googleGmailGetMessageIn addresses one Gmail message by ID.
type googleGmailGetMessageIn struct {
	// ID is the Gmail message ID from the :id path parameter.
	ID string `json:"id"`
}

// googleGmailMessageOut is one full Gmail message with decoded headers and text body.
type googleGmailMessageOut struct {
	// ID is Gmail's message identifier.
	ID string `json:"id"`
	// ThreadID is Gmail's conversation thread identifier.
	ThreadID string `json:"threadId"`
	// Subject is the message Subject header.
	Subject string `json:"subject"`
	// From is the sender address header.
	From string `json:"from"`
	// To is the primary recipient header.
	To string `json:"to"`
	// Cc is the carbon-copy recipient header when present.
	Cc string `json:"cc,omitempty"`
	// Date is the message Date header.
	Date string `json:"date"`
	// MessageID is the RFC 5322 Message-ID header when present.
	MessageID string `json:"messageId,omitempty"`
	// Snippet is Gmail's short preview snippet.
	Snippet string `json:"snippet"`
	// LabelIDs are the Gmail label IDs attached to the message.
	LabelIDs []string `json:"labelIds,omitempty"`
	// Body is the decoded UTF-8 message body (preferring text/plain, falling back to text/html; capped at 256 KiB).
	Body string `json:"body"`
	// BodyMimeType is the MIME type of the returned body part (e.g. text/plain or text/html).
	BodyMimeType string `json:"bodyMimeType,omitempty"`
	// Truncated is true when the decoded body exceeded 256 KiB and was capped.
	Truncated bool `json:"truncated,omitempty"`
}

// googleGmailCreateDraftIn composes a draft email in the caller's Gmail account.
type googleGmailCreateDraftIn struct {
	// To is the recipient email address or comma-separated list (required).
	To string `json:"to" url:"-"`
	// Cc is an optional comma-separated list of CC recipient email addresses.
	Cc string `json:"cc,omitempty" url:"-"`
	// Subject is the single-line email subject (required, max 200 characters).
	Subject string `json:"subject" url:"-"`
	// Body is the plain-text email body (required, max 64 KiB).
	Body string `json:"body" url:"-"`
	// HTML is an optional HTML alternative body (max 256 KiB).
	HTML string `json:"html,omitempty" url:"-"`
	// ThreadID optionally attaches the draft to an existing Gmail thread.
	ThreadID string `json:"threadId,omitempty" url:"-"`
}

// googleGmailDraftOut confirms a draft created in the caller's Gmail account.
type googleGmailDraftOut struct {
	// ID is Gmail's draft identifier.
	ID string `json:"id"`
	// MessageID is the underlying Gmail message identifier of the draft.
	MessageID string `json:"messageId"`
	// ThreadID is the Gmail thread identifier when present.
	ThreadID string `json:"threadId,omitempty"`
	// From is the caller's connected Google email used as the From address.
	From string `json:"from"`
}

// googleGmailSendIn sends an email directly from the caller's connected Gmail account.
type googleGmailSendIn struct {
	// To is the recipient email address or comma-separated list (required).
	To string `json:"to" url:"-"`
	// Cc is an optional comma-separated list of CC recipient email addresses.
	Cc string `json:"cc,omitempty" url:"-"`
	// Subject is the single-line email subject (required, max 200 characters).
	Subject string `json:"subject" url:"-"`
	// Body is the plain-text email body (required, max 64 KiB).
	Body string `json:"body" url:"-"`
	// HTML is an optional HTML alternative body (max 256 KiB).
	HTML string `json:"html,omitempty" url:"-"`
	// ThreadID optionally sends the message as a reply within an existing Gmail thread.
	ThreadID string `json:"threadId,omitempty" url:"-"`
}

// googleGmailSendOut confirms a message sent from the caller's Gmail account.
type googleGmailSendOut struct {
	// ID is Gmail's sent message identifier.
	ID string `json:"id"`
	// ThreadID is Gmail's thread identifier for the sent message.
	ThreadID string `json:"threadId,omitempty"`
	// From is the caller's connected Google email used as the From address.
	From string `json:"from"`
}

// ── Gmail API decode shapes ──────────────────────────────────────────────────

type gmailHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type gmailPart struct {
	MimeType string        `json:"mimeType"`
	Headers  []gmailHeader `json:"headers"`
	Body     struct {
		Data string `json:"data"`
		Size int    `json:"size"`
	} `json:"body"`
	Parts []gmailPart `json:"parts"`
}

type gmailMessagePayload struct {
	ID       string    `json:"id"`
	ThreadID string    `json:"threadId"`
	Snippet  string    `json:"snippet"`
	LabelIDs []string  `json:"labelIds"`
	Payload  gmailPart `json:"payload"`
}

func gmailHeaderValue(headers []gmailHeader, name string) string {
	for _, h := range headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

func decodeGmailBase64(data string) string {
	data = strings.TrimSpace(data)
	if data == "" {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
	if err != nil {
		b, err = base64.URLEncoding.DecodeString(data)
		if err != nil {
			return ""
		}
	}
	return string(b)
}

// extractGmailBody walks a Gmail MIME payload tree, preferring text/plain and
// falling back to text/html if no text/plain body exists.
func extractGmailBody(p gmailPart) (body, mimeType string) {
	if text := findGmailPart(p, "text/plain"); text != "" {
		return text, "text/plain"
	}
	if html := findGmailPart(p, "text/html"); html != "" {
		return html, "text/html"
	}
	if decoded := decodeGmailBase64(p.Body.Data); decoded != "" {
		mt := p.MimeType
		if mt == "" {
			mt = "text/plain"
		}
		return decoded, mt
	}
	return "", ""
}

func findGmailPart(p gmailPart, wantMime string) string {
	mt := strings.ToLower(strings.TrimSpace(strings.Split(p.MimeType, ";")[0]))
	if mt == wantMime && p.Body.Data != "" {
		return decodeGmailBase64(p.Body.Data)
	}
	for _, sub := range p.Parts {
		if got := findGmailPart(sub, wantMime); got != "" {
			return got
		}
	}
	return ""
}

// ── handlers ─────────────────────────────────────────────────────────────────

// googleGmailListMessages lists or searches messages in the signed-in caller's
// Gmail mailbox and returns header summaries (subject, from, to, date, snippet).
//
// Example: {"q":"is:unread","maxResults":10}
// Response: {"messages":[{"id":"m1","threadId":"t1","subject":"Welcome","from":"ada@example.com","to":"bob@example.com","date":"Mon, 07 Dec 2026 12:00:00 +0000","snippet":"Welcome aboard"}],"nextPageToken":""}
func (o ops) googleGmailListMessages(ctx context.Context, in *googleGmailListMessagesIn) (*googleGmailListMessagesOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	maxResults := in.MaxResults
	if maxResults <= 0 {
		maxResults = googleGmailDefaultMaxResults
	}
	if maxResults > googleGmailMaxResults {
		maxResults = googleGmailMaxResults
	}

	params := url.Values{
		"maxResults": {strconv.Itoa(maxResults)},
	}
	if q := strings.TrimSpace(in.Q); q != "" {
		params.Set("q", q)
	}
	if pt := strings.TrimSpace(in.PageToken); pt != "" {
		params.Set("pageToken", pt)
	}

	base := strings.TrimRight(googleUserGmailAPIBase, "/")
	listURL := base + "/messages?" + params.Encode()

	var out googleGmailListMessagesOut
	out.Messages = []googleGmailMessageSummary{}
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleGmailRead, "Gmail read", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodGet, listURL, tok, "", nil, 2<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapGoogleAPIError("gmail", "list messages", status, raw)
		}
		var listResp struct {
			Messages []struct {
				ID       string `json:"id"`
				ThreadID string `json:"threadId"`
			} `json:"messages"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(raw, &listResp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "gmail list messages: decode failed")
		}
		out.NextPageToken = listResp.NextPageToken
		if len(listResp.Messages) == 0 {
			out.Messages = []googleGmailMessageSummary{}
			return status, nil
		}

		summaries := make([]googleGmailMessageSummary, len(listResp.Messages))
		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			unauth    bool
			sem       = make(chan struct{}, googleGmailMetaWorkers)
			metaQuery = "?format=metadata&metadataHeaders=Subject&metadataHeaders=From&metadataHeaders=To&metadataHeaders=Date"
		)
		for i, ref := range listResp.Messages {
			summaries[i] = googleGmailMessageSummary{ID: ref.ID, ThreadID: ref.ThreadID}
			if !validGoogleID(ref.ID) {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, id string) {
				defer wg.Done()
				defer func() { <-sem }()
				mURL := fmt.Sprintf("%s/messages/%s%s", base, url.PathEscape(id), metaQuery)
				mStatus, mRaw, mErr := googleWorkspaceDo(ctx, http.MethodGet, mURL, tok, "", nil, 512<<10)
				if mStatus == http.StatusUnauthorized {
					mu.Lock()
					unauth = true
					mu.Unlock()
					return
				}
				if mErr != nil || mStatus != http.StatusOK {
					return
				}
				var msg gmailMessagePayload
				if json.Unmarshal(mRaw, &msg) != nil {
					return
				}
				summaries[idx] = googleGmailMessageSummary{
					ID:       msg.ID,
					ThreadID: msg.ThreadID,
					Subject:  gmailHeaderValue(msg.Payload.Headers, "Subject"),
					From:     gmailHeaderValue(msg.Payload.Headers, "From"),
					To:       gmailHeaderValue(msg.Payload.Headers, "To"),
					Date:     gmailHeaderValue(msg.Payload.Headers, "Date"),
					Snippet:  msg.Snippet,
					LabelIDs: msg.LabelIDs,
				}
			}(i, ref.ID)
		}
		wg.Wait()
		if unauth {
			return http.StatusUnauthorized, nil
		}
		out.Messages = summaries
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// googleGmailGetMessage reads one full Gmail message (headers and decoded UTF-8
// body, safely capped at 256 KiB) from the signed-in caller's mailbox.
//
// Example: {"id":"m1"}
// Response: {"id":"m1","threadId":"t1","subject":"Welcome","from":"ada@example.com","to":"bob@example.com","date":"Mon, 07 Dec 2026 12:00:00 +0000","snippet":"Welcome aboard","body":"Hello Bob,\nWelcome aboard!","bodyMimeType":"text/plain"}
func (o ops) googleGmailGetMessage(ctx context.Context, in *googleGmailGetMessageIn) (*googleGmailMessageOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	msgID := strings.TrimSpace(in.ID)
	if !validGoogleID(msgID) {
		return nil, zip.ErrBadRequest("gmail: valid message id is required")
	}

	endpoint := fmt.Sprintf("%s/messages/%s?format=full", strings.TrimRight(googleUserGmailAPIBase, "/"), url.PathEscape(msgID))
	var out googleGmailMessageOut
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleGmailRead, "Gmail read", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodGet, endpoint, tok, "", nil, 4<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapGoogleAPIError("gmail", "get message", status, raw)
		}
		var msg gmailMessagePayload
		if err := json.Unmarshal(raw, &msg); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "gmail get message: decode failed")
		}
		body, bodyMime := extractGmailBody(msg.Payload)
		truncated := false
		if len(body) > googleGmailMaxReadBytes {
			body = body[:googleGmailMaxReadBytes]
			truncated = true
		}
		out = googleGmailMessageOut{
			ID:           msg.ID,
			ThreadID:     msg.ThreadID,
			Subject:      gmailHeaderValue(msg.Payload.Headers, "Subject"),
			From:         gmailHeaderValue(msg.Payload.Headers, "From"),
			To:           gmailHeaderValue(msg.Payload.Headers, "To"),
			Cc:           gmailHeaderValue(msg.Payload.Headers, "Cc"),
			Date:         gmailHeaderValue(msg.Payload.Headers, "Date"),
			MessageID:    gmailHeaderValue(msg.Payload.Headers, "Message-ID"),
			Snippet:      msg.Snippet,
			LabelIDs:     msg.LabelIDs,
			Body:         body,
			BodyMimeType: bodyMime,
			Truncated:    truncated,
		}
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func validateGmailCompose(toRaw, ccRaw, subject, body, html, threadID string) (to, cc []*mail.Address, err error) {
	to, err = addressList(toRaw, "to")
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(ccRaw) != "" {
		cc, err = addressList(ccRaw, "cc")
		if err != nil {
			return nil, nil, err
		}
	}
	subj := strings.TrimSpace(subject)
	switch {
	case subj == "" || len([]rune(subj)) > maxSubject || strings.ContainsAny(subj, "\r\n"):
		return nil, nil, zip.ErrBadRequest(fmt.Sprintf("gmail: a single-line subject of at most %d characters is required", maxSubject))
	case strings.TrimSpace(body) == "" || len(body) > maxText:
		return nil, nil, zip.ErrBadRequest("gmail: a text body of at most 64 KiB is required")
	case len(html) > maxHTML:
		return nil, nil, zip.ErrBadRequest("gmail: HTML body exceeds 256 KiB limit")
	}
	if tid := strings.TrimSpace(threadID); tid != "" && !validGoogleID(tid) {
		return nil, nil, zip.ErrBadRequest("gmail: invalid threadId")
	}
	return to, cc, nil
}

// googleGmailCreateDraft creates a draft email in the signed-in caller's Gmail
// account. The From header is always the caller's connected Google address.
//
// Example: {"to":"bob@example.com","subject":"Follow up","body":"Hi Bob, following up on our call."}
// Response: {"id":"d1","messageId":"m2","threadId":"t2","from":"ada@example.com"}
func (o ops) googleGmailCreateDraft(ctx context.Context, in *googleGmailCreateDraftIn) (*googleGmailDraftOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	to, cc, err := validateGmailCompose(in.To, in.Cc, in.Subject, in.Body, in.HTML, in.ThreadID)
	if err != nil {
		return nil, err
	}
	threadID := strings.TrimSpace(in.ThreadID)
	endpoint := strings.TrimRight(googleUserGmailAPIBase, "/") + "/drafts"

	var out googleGmailDraftOut
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleGmailCompose, "Gmail compose", func(tok, email string) (int, error) {
		rawMsg, rErr := rfc5322Full(email, to, cc, in.Subject, in.Body, in.HTML, "")
		if rErr != nil {
			return 0, zip.Errorf(http.StatusInternalServerError, "gmail draft: encode message: %v", rErr)
		}
		msgObj := map[string]string{"raw": base64.RawURLEncoding.EncodeToString(rawMsg)}
		if threadID != "" {
			msgObj["threadId"] = threadID
		}
		payload, _ := json.Marshal(map[string]any{"message": msgObj})
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodPost, endpoint, tok, "application/json", bytes.NewReader(payload), 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapGoogleAPIError("gmail", "create draft", status, raw)
		}
		var resp struct {
			ID      string `json:"id"`
			Message struct {
				ID       string `json:"id"`
				ThreadID string `json:"threadId"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "gmail create draft: decode failed")
		}
		out = googleGmailDraftOut{
			ID:        sanitizeMeta(resp.ID),
			MessageID: sanitizeMeta(resp.Message.ID),
			ThreadID:  sanitizeMeta(resp.Message.ThreadID),
			From:      email,
		}
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	recordGoogleWorkspaceWrite(ctx, o.s, org, user, "provider.google_gmail.create_draft", "google_gmail_draft", out.ID, map[string]any{
		"from":     out.From,
		"to":       formatAddressList(to),
		"threadId": out.ThreadID,
	})
	return &out, nil
}

// googleGmailSend sends an email directly from the signed-in caller's connected
// Gmail account. The From header is always derived from the caller's own Google
// connection and every send is recorded in the audit trail.
//
// Example: {"to":"bob@example.com","subject":"Hello","body":"Hi Bob, checking in."}
// Response: {"id":"m3","threadId":"t3","from":"ada@example.com"}
func (o ops) googleGmailSend(ctx context.Context, in *googleGmailSendIn) (*googleGmailSendOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	to, cc, err := validateGmailCompose(in.To, in.Cc, in.Subject, in.Body, in.HTML, in.ThreadID)
	if err != nil {
		return nil, err
	}
	threadID := strings.TrimSpace(in.ThreadID)

	var out googleGmailSendOut
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleGmailSend, "Gmail send", func(tok, email string) (int, error) {
		rawMsg, rErr := rfc5322Full(email, to, cc, in.Subject, in.Body, in.HTML, "")
		if rErr != nil {
			return 0, zip.Errorf(http.StatusInternalServerError, "gmail send: encode message: %v", rErr)
		}
		id, tid, status, reason := gmailSendWithThread(ctx, tok, rawMsg, threadID)
		switch {
		case status == http.StatusOK:
			out = googleGmailSendOut{
				ID:       id,
				ThreadID: tid,
				From:     email,
			}
			return status, nil
		case status == http.StatusUnauthorized:
			return status, nil
		case status == http.StatusTooManyRequests ||
			(status == http.StatusForbidden && strings.Contains(strings.ToLower(reason), "limit")):
			return status, zip.Errorf(http.StatusTooManyRequests, "gmail send: sending limit reached; try again later")
		case status == http.StatusForbidden:
			return status, zip.Errorf(http.StatusForbidden, "gmail send: Google refused send permission (%s); reconnect Google via POST /v1/provider/google/user/connect", reason)
		case status == http.StatusBadRequest:
			return status, zip.ErrBadRequest("gmail send: Gmail rejected the message or recipient")
		default:
			return status, zip.Errorf(http.StatusBadGateway, "gmail send: upstream unavailable; try again")
		}
	})
	if err != nil {
		return nil, err
	}
	recordGoogleWorkspaceWrite(ctx, o.s, org, user, "provider.google_gmail.send", "google_gmail_message", out.ID, map[string]any{
		"from":     out.From,
		"to":       formatAddressList(to),
		"threadId": out.ThreadID,
	})
	return &out, nil
}
