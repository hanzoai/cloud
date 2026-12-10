package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/sdk/audit"
	"zap-proto.io/zip"
)

// fakeWorkspaceAPI simulates Google Drive v3, Gmail v1, and Calendar v3 against
// the same live access token registry held by fakeGoogle, so every Workspace op
// is tested end-to-end with real OAuth custody, rotation, and HTTP framing.
type fakeWorkspaceAPI struct {
	mu sync.Mutex
	g  *fakeGoogle

	driveListQuery   string
	driveSharedFlag  string
	driveFiles       map[string]driveFilePayload
	driveContent     map[string]string
	driveLastUpload  string
	driveLastMethod  string
	driveLastShare   map[string]any
	gmailMessages    map[string]gmailMessagePayload
	gmailDrafts      []map[string]any
	calendarEvents   map[string]calendarEventPayload
	calendarDeleted  []string
	calendarLastPath string
}

func withGoogleWorkspace(t *testing.T) (*fakeGoogle, *fakeWorkspaceAPI, *zip.App) {
	t.Helper()
	g, app := withGoogle(t)
	ws := &fakeWorkspaceAPI{
		g: g,
		driveFiles: map[string]driveFilePayload{
			"doc1": {
				ID: "doc1", Name: "Q4 Plan", MimeType: googleDocMimeType,
				ModifiedTime: "2026-12-01T12:00:00Z", WebViewLink: "https://docs.google.com/document/d/doc1/edit",
				Parents: []string{"folder1"},
			},
			"sheet1": {
				ID: "sheet1", Name: "Metrics", MimeType: googleSheetMimeType,
				ModifiedTime: "2026-12-02T12:00:00Z",
			},
			"slides1": {
				ID: "slides1", Name: "Deck", MimeType: googlePresentationMimeType,
			},
			"txt1": {
				ID: "txt1", Name: "readme.md", MimeType: "text/markdown", Size: "18",
			},
			"big1": {
				ID: "big1", Name: "huge.txt", MimeType: "text/plain", Size: "400000",
			},
		},
		driveContent: map[string]string{
			"doc1":    "Q4 objectives and key results",
			"sheet1":  "metric,value\narr,1000",
			"slides1": "Slide 1: Vision",
			"txt1":    "# Hello Workspace\n",
			"big1":    strings.Repeat("A", googleDriveMaxReadBytes+512),
		},
		gmailMessages: map[string]gmailMessagePayload{
			"m1": {
				ID: "m1", ThreadID: "t1", Snippet: "Welcome aboard", LabelIDs: []string{"INBOX", "UNREAD"},
				Payload: gmailPart{
					MimeType: "multipart/alternative",
					Headers: []gmailHeader{
						{Name: "Subject", Value: "Welcome"},
						{Name: "From", Value: "ceo@example.com"},
						{Name: "To", Value: "alice@example.com"},
						{Name: "Date", Value: "Mon, 07 Dec 2026 12:00:00 +0000"},
						{Name: "Message-ID", Value: "<m1@example.com>"},
					},
					Parts: []gmailPart{
						{
							MimeType: "text/plain",
							Body: struct {
								Data string `json:"data"`
								Size int    `json:"size"`
							}{Data: base64.RawURLEncoding.EncodeToString([]byte("Hello Alice, welcome aboard!"))},
						},
						{
							MimeType: "text/html",
							Body: struct {
								Data string `json:"data"`
								Size int    `json:"size"`
							}{Data: base64.RawURLEncoding.EncodeToString([]byte("<p>Hello Alice</p>"))},
						},
					},
				},
			},
			"m2": {
				ID: "m2", ThreadID: "t2", Snippet: "HTML only",
				Payload: gmailPart{
					MimeType: "text/html",
					Headers: []gmailHeader{
						{Name: "Subject", Value: "Newsletter"},
						{Name: "From", Value: "news@example.com"},
						{Name: "To", Value: "alice@example.com"},
						{Name: "Date", Value: "Mon, 07 Dec 2026 13:00:00 +0000"},
					},
					Body: struct {
						Data string `json:"data"`
						Size int    `json:"size"`
					}{Data: base64.RawURLEncoding.EncodeToString([]byte("<b>Big news</b>"))},
				},
			},
		},
		calendarEvents: map[string]calendarEventPayload{
			"ev1": {
				ID: "ev1", Status: "confirmed", Summary: "Design Review",
				Description: "Review Workspace API", Location: "Meet",
				Start: calendarDateTime{DateTime: "2026-12-08T17:00:00Z", TimeZone: "UTC"},
				End:   calendarDateTime{DateTime: "2026-12-08T18:00:00Z", TimeZone: "UTC"},
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(ws.serve))
	t.Cleanup(srv.Close)
	for _, v := range []struct {
		p    *string
		path string
	}{
		{&googleUserDriveAPIBase, "/drive/v3"},
		{&googleUserDriveUploadAPIBase, "/upload/drive/v3"},
		{&googleUserGmailAPIBase, "/gmail/v1/users/me"},
		{&googleUserCalendarAPIBase, "/calendar/v3"},
	} {
		old := *v.p
		*v.p = srv.URL + v.path
		t.Cleanup(func() { *v.p = old })
	}
	return g, ws, app
}

func (ws *fakeWorkspaceAPI) authed(r *http.Request) bool {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	ws.g.mu.Lock()
	defer ws.g.mu.Unlock()
	_, ok := ws.g.access[tok]
	return ok
}

func (ws *fakeWorkspaceAPI) serve(w http.ResponseWriter, r *http.Request) {
	if !ws.authed(r) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 401, "status": "UNAUTHENTICATED", "message": "invalid credentials"}})
		return
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()

	p := r.URL.Path
	switch {
	// ── Drive v3 ──────────────────────────────────────────────────────────────
	case p == "/drive/v3/files" && r.Method == http.MethodGet:
		ws.driveListQuery = r.URL.Query().Get("q")
		ws.driveSharedFlag = r.URL.Query().Get("includeItemsFromAllDrives")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files":         []driveFilePayload{ws.driveFiles["doc1"], ws.driveFiles["txt1"]},
			"nextPageToken": "next-drive-1",
		})
	case p == "/drive/v3/files" && r.Method == http.MethodPost:
		var body struct {
			Name     string   `json:"name"`
			MimeType string   `json:"mimeType"`
			Parents  []string `json:"parents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f := driveFilePayload{
			ID: "folder-new", Name: body.Name, MimeType: body.MimeType, Parents: body.Parents,
			WebViewLink: "https://drive.google.com/drive/folders/folder-new",
		}
		ws.driveFiles[f.ID] = f
		_ = json.NewEncoder(w).Encode(f)
	case strings.HasPrefix(p, "/upload/drive/v3/files") && (r.Method == http.MethodPost || r.Method == http.MethodPatch):
		ws.driveLastMethod = r.Method
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		partMeta, err := mr.NextPart()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var meta struct {
			Name     string   `json:"name"`
			MimeType string   `json:"mimeType"`
			Parents  []string `json:"parents"`
		}
		_ = json.NewDecoder(partMeta).Decode(&meta)
		partFile, err := mr.NextPart()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		content, _ := io.ReadAll(partFile)
		ws.driveLastUpload = string(content)
		id := "file-new"
		if rest, ok := strings.CutPrefix(p, "/upload/drive/v3/files/"); ok && rest != "" {
			id = rest
		}
		f := driveFilePayload{
			ID: id, Name: meta.Name, MimeType: meta.MimeType, Parents: meta.Parents,
			Size: fmt.Sprintf("%d", len(content)), WebViewLink: "https://drive.google.com/file/d/" + id + "/view",
		}
		ws.driveFiles[id] = f
		ws.driveContent[id] = string(content)
		_ = json.NewEncoder(w).Encode(f)
	case strings.HasPrefix(p, "/drive/v3/files/") && strings.HasSuffix(p, "/export") && r.Method == http.MethodGet:
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/drive/v3/files/"), "/export")
		c, ok := ws.driveContent[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(c))
	case strings.HasPrefix(p, "/drive/v3/files/") && strings.HasSuffix(p, "/permissions") && r.Method == http.MethodPost:
		var perm map[string]any
		_ = json.NewDecoder(r.Body).Decode(&perm)
		ws.driveLastShare = perm
		perm["id"] = "perm-1"
		_ = json.NewEncoder(w).Encode(perm)
	case strings.HasPrefix(p, "/drive/v3/files/") && r.Method == http.MethodGet:
		id := strings.TrimPrefix(p, "/drive/v3/files/")
		if r.URL.Query().Get("alt") == "media" {
			c, ok := ws.driveContent[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(c))
			return
		}
		f, ok := ws.driveFiles[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "File not found"}})
			return
		}
		_ = json.NewEncoder(w).Encode(f)

	// ── Gmail v1 ──────────────────────────────────────────────────────────────
	case p == "/gmail/v1/users/me/messages" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"messages": []map[string]string{
				{"id": "m1", "threadId": "t1"},
				{"id": "m2", "threadId": "t2"},
			},
			"nextPageToken": "next-gmail-1",
		})
	case strings.HasPrefix(p, "/gmail/v1/users/me/messages/") && r.Method == http.MethodGet:
		id := strings.TrimPrefix(p, "/gmail/v1/users/me/messages/")
		msg, ok := ws.gmailMessages[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "Requested entity was not found."}})
			return
		}
		_ = json.NewEncoder(w).Encode(msg)
	case p == "/gmail/v1/users/me/drafts" && r.Method == http.MethodPost:
		var body struct {
			Message struct {
				Raw      string `json:"raw"`
				ThreadID string `json:"threadId"`
			} `json:"message"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		decoded, _ := base64.RawURLEncoding.DecodeString(body.Message.Raw)
		ws.gmailDrafts = append(ws.gmailDrafts, map[string]any{
			"raw":      string(decoded),
			"threadId": body.Message.ThreadID,
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "d1",
			"message": map[string]string{
				"id":       "dm1",
				"threadId": body.Message.ThreadID,
			},
		})

	// ── Calendar v3 ───────────────────────────────────────────────────────────
	case strings.HasPrefix(p, "/calendar/v3/calendars/") && strings.HasSuffix(p, "/events") && r.Method == http.MethodGet:
		ws.calendarLastPath = p
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items":         []calendarEventPayload{ws.calendarEvents["ev1"]},
			"nextPageToken": "next-cal-1",
		})
	case strings.HasPrefix(p, "/calendar/v3/calendars/") && strings.HasSuffix(p, "/events") && r.Method == http.MethodPost:
		ws.calendarLastPath = p
		var ev calendarEventPayload
		_ = json.NewDecoder(r.Body).Decode(&ev)
		ev.ID = "ev-new"
		ev.Status = "confirmed"
		ev.HTMLLink = "https://calendar.google.com/event?eid=ev-new"
		ws.calendarEvents[ev.ID] = ev
		_ = json.NewEncoder(w).Encode(ev)
	case strings.HasPrefix(p, "/calendar/v3/calendars/") && strings.Contains(p, "/events/") && r.Method == http.MethodPatch:
		ws.calendarLastPath = p
		id := p[strings.LastIndex(p, "/")+1:]
		ev, ok := ws.calendarEvents[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var patch calendarEventPayload
		_ = json.NewDecoder(r.Body).Decode(&patch)
		if patch.Summary != "" {
			ev.Summary = patch.Summary
		}
		if patch.Location != "" {
			ev.Location = patch.Location
		}
		if patch.Start.DateTime != "" || patch.Start.Date != "" {
			ev.Start = patch.Start
		}
		if patch.End.DateTime != "" || patch.End.Date != "" {
			ev.End = patch.End
		}
		ws.calendarEvents[id] = ev
		_ = json.NewEncoder(w).Encode(ev)
	case strings.HasPrefix(p, "/calendar/v3/calendars/") && strings.Contains(p, "/events/") && r.Method == http.MethodDelete:
		ws.calendarLastPath = p
		id := p[strings.LastIndex(p, "/")+1:]
		ws.calendarDeleted = append(ws.calendarDeleted, id)
		delete(ws.calendarEvents, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestGoogleUserUnifiedOAuthServicesAndCapabilities(t *testing.T) {
	_, _, app := withGoogleWorkspace(t)

	// Custom services + mode: drive readonly only.
	r := asPerson(t, app, http.MethodPost, "/v1/provider/google/user/connect", "acme", "alice", false, map[string]any{
		"services": []string{"drive"},
		"mode":     "readonly",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("connect drive readonly want 200, got %d (%s)", r.Code, r.Body)
	}
	var out googleUserConnectOut
	_ = json.Unmarshal(r.Body, &out)
	u, _ := url.Parse(out.AuthorizeURL)
	q := u.Query()
	if q.Get("scope") != "openid email "+googleDriveReadonlyScope || q.Get("include_granted_scopes") != "true" {
		t.Fatalf("unexpected authorize url for drive readonly: %s", out.AuthorizeURL)
	}

	// Custom services + mode: drive.file + gmail.send.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/user/connect", "acme", "alice", false, map[string]any{
		"services": []string{"drive", "gmail.send"},
		"mode":     "file",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("connect drive file + gmail.send want 200, got %d (%s)", r.Code, r.Body)
	}
	_ = json.Unmarshal(r.Body, &out)
	u, _ = url.Parse(out.AuthorizeURL)
	if got := u.Query().Get("scope"); got != "openid email "+googleDriveFileScope+" "+gmailSendScope {
		t.Fatalf("unexpected scope: %q", got)
	}

	// Invalid service or mode -> 400.
	for _, body := range []map[string]any{
		{"services": []string{"photos"}},
		{"mode": "admin"},
	} {
		r = asPerson(t, app, http.MethodPost, "/v1/provider/google/user/connect", "acme", "alice", false, body)
		if r.Code != http.StatusBadRequest {
			t.Fatalf("invalid connect %v want 400, got %d (%s)", body, r.Code, r.Body)
		}
	}

	// Partial grant (Drive-only) succeeds completion and sets exact capability flags.
	r = connectGoogle(t, app, "acme", "alice", "code-alice@example.com-driveonly")
	if r.Code != http.StatusOK {
		t.Fatalf("driveonly complete want 200, got %d (%s)", r.Code, r.Body)
	}
	st := googleOut(t, r)
	if !st.Connected || !st.Drive || st.GmailRead || st.GmailSend || st.Send || st.Calendar || len(st.Scopes) == 0 {
		t.Fatalf("driveonly capabilities wrong: %+v", st)
	}

	// Full unified grant sets all capability flags true.
	r = connectGoogle(t, app, "acme", "alice", "code-alice@example.com")
	if r.Code != http.StatusOK {
		t.Fatalf("full complete want 200, got %d (%s)", r.Code, r.Body)
	}
	st = googleOut(t, r)
	if !st.Connected || !st.Drive || !st.GmailRead || !st.GmailSend || !st.Send || !st.Calendar {
		t.Fatalf("full capabilities wrong: %+v", st)
	}
}

func TestGoogleDriveOpsEndToEnd(t *testing.T) {
	_, ws, app := withGoogleWorkspace(t)
	rec, err := audit.Open(t.TempDir(), "provider", nil)
	if err != nil {
		t.Fatal(err)
	}
	mounted.State.audit = rec
	connectGoogle(t, app, "acme", "alice", "code-alice@example.com")

	// List files with q + folderId + includeSharedDrives.
	r := asPerson(t, app, http.MethodGet, "/v1/provider/google/drive/files?q=name+contains+%27Q4%27&folderId=folder1&pageSize=10&includeSharedDrives=true", "acme", "alice", false, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("list files want 200, got %d (%s)", r.Code, r.Body)
	}
	var listOut googleDriveListFilesOut
	_ = json.Unmarshal(r.Body, &listOut)
	if len(listOut.Files) != 2 || listOut.NextPageToken != "next-drive-1" {
		t.Fatalf("list files unexpected: %+v", listOut)
	}
	ws.mu.Lock()
	if !strings.Contains(ws.driveListQuery, "'folder1' in parents") || !strings.Contains(ws.driveListQuery, "trashed = false") || ws.driveSharedFlag != "true" {
		ws.mu.Unlock()
		t.Fatalf("drive query mismatch: q=%q shared=%q", ws.driveListQuery, ws.driveSharedFlag)
	}
	ws.mu.Unlock()

	// Get Google Doc with includeContent=true -> exports text/plain.
	r = asPerson(t, app, http.MethodGet, "/v1/provider/google/drive/files/doc1?includeContent=true", "acme", "alice", false, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("get doc1 want 200, got %d (%s)", r.Code, r.Body)
	}
	var det googleDriveFileDetailOut
	_ = json.Unmarshal(r.Body, &det)
	if det.File.ID != "doc1" || det.Content != "Q4 objectives and key results" || det.ContentMimeType != "text/plain" || det.Truncated {
		t.Fatalf("get doc1 unexpected: %+v", det)
	}

	// Get Google Sheet -> exports text/csv.
	r = asPerson(t, app, http.MethodGet, "/v1/provider/google/drive/files/sheet1?includeContent=true", "acme", "alice", false, nil)
	_ = json.Unmarshal(r.Body, &det)
	if det.ContentMimeType != "text/csv" || !strings.Contains(det.Content, "arr,1000") {
		t.Fatalf("get sheet1 unexpected: %+v", det)
	}

	// Get oversized text file -> capped at 256 KiB with truncated=true.
	r = asPerson(t, app, http.MethodGet, "/v1/provider/google/drive/files/big1?includeContent=true", "acme", "alice", false, nil)
	_ = json.Unmarshal(r.Body, &det)
	if !det.Truncated || len(det.Content) != googleDriveMaxReadBytes {
		t.Fatalf("big1 truncation failed: len=%d truncated=%v", len(det.Content), det.Truncated)
	}

	// Create folder.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/drive/folders", "acme", "alice", false, map[string]any{
		"name": "Board Pack", "parentId": "folder1",
	})
	if r.Code != http.StatusCreated {
		t.Fatalf("create folder want 201, got %d (%s)", r.Code, r.Body)
	}
	var folder googleDriveFile
	_ = json.Unmarshal(r.Body, &folder)
	if folder.ID != "folder-new" || folder.MimeType != googleFolderMimeType {
		t.Fatalf("create folder unexpected: %+v", folder)
	}

	// Upload new file (base64) and then update it in place (UTF-8).
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/drive/files", "acme", "alice", false, map[string]any{
		"name":          "hello.txt",
		"mimeType":      "text/plain",
		"parentId":      "folder-new",
		"contentBase64": base64.StdEncoding.EncodeToString([]byte("binary-hello")),
	})
	if r.Code != http.StatusOK {
		t.Fatalf("upload new want 200, got %d (%s)", r.Code, r.Body)
	}
	ws.mu.Lock()
	if ws.driveLastMethod != http.MethodPost || ws.driveLastUpload != "binary-hello" {
		ws.mu.Unlock()
		t.Fatalf("upload new mismatch: method=%s body=%q", ws.driveLastMethod, ws.driveLastUpload)
	}
	ws.mu.Unlock()

	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/drive/files", "acme", "alice", false, map[string]any{
		"fileId":  "file-new",
		"name":    "hello.txt",
		"content": "updated-utf8",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("upload update want 200, got %d (%s)", r.Code, r.Body)
	}
	ws.mu.Lock()
	if ws.driveLastMethod != http.MethodPatch || ws.driveLastUpload != "updated-utf8" {
		ws.mu.Unlock()
		t.Fatalf("upload update mismatch: method=%s body=%q", ws.driveLastMethod, ws.driveLastUpload)
	}
	ws.mu.Unlock()

	// Share file with user email.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/drive/files/file-new/share", "acme", "alice", false, map[string]any{
		"email": "bob@example.com", "role": "commenter", "type": "user",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("share file want 200, got %d (%s)", r.Code, r.Body)
	}
	var shareOut googleDriveShareOut
	_ = json.Unmarshal(r.Body, &shareOut)
	if shareOut.PermissionID != "perm-1" || shareOut.Email != "bob@example.com" || shareOut.Role != "commenter" {
		t.Fatalf("share unexpected: %+v", shareOut)
	}

	// Verify audit trail captured Drive mutations.
	for _, act := range []string{"provider.google_drive.create_folder", "provider.google_drive.upload", "provider.google_drive.share"} {
		rows, _, err := rec.Query(context.Background(), audit.Filter{Action: act, Limit: 5})
		if err != nil || len(rows) == 0 || rows[0].Actor.Sub != "alice" {
			t.Fatalf("audit %s missing: %d %v", act, len(rows), err)
		}
	}
}

func TestGoogleGmailOpsEndToEnd(t *testing.T) {
	g, ws, app := withGoogleWorkspace(t)
	rec, err := audit.Open(t.TempDir(), "provider", nil)
	if err != nil {
		t.Fatal(err)
	}
	mounted.State.audit = rec
	connectGoogle(t, app, "acme", "alice", "code-alice@example.com")

	// List messages -> returns summaries in order.
	r := asPerson(t, app, http.MethodGet, "/v1/provider/google/gmail/messages?q=is:unread&maxResults=10", "acme", "alice", false, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("list messages want 200, got %d (%s)", r.Code, r.Body)
	}
	var listOut googleGmailListMessagesOut
	_ = json.Unmarshal(r.Body, &listOut)
	if len(listOut.Messages) != 2 || listOut.Messages[0].Subject != "Welcome" || listOut.Messages[1].Subject != "Newsletter" {
		t.Fatalf("list messages unexpected: %+v", listOut)
	}

	// Read full multipart message -> prefers text/plain.
	r = asPerson(t, app, http.MethodGet, "/v1/provider/google/gmail/messages/m1", "acme", "alice", false, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("get m1 want 200, got %d (%s)", r.Code, r.Body)
	}
	var msgOut googleGmailMessageOut
	_ = json.Unmarshal(r.Body, &msgOut)
	if msgOut.Body != "Hello Alice, welcome aboard!" || msgOut.BodyMimeType != "text/plain" || msgOut.From != "ceo@example.com" {
		t.Fatalf("get m1 unexpected: %+v", msgOut)
	}

	// Read HTML-only message -> falls back to text/html.
	r = asPerson(t, app, http.MethodGet, "/v1/provider/google/gmail/messages/m2", "acme", "alice", false, nil)
	_ = json.Unmarshal(r.Body, &msgOut)
	if msgOut.Body != "<b>Big news</b>" || msgOut.BodyMimeType != "text/html" {
		t.Fatalf("get m2 unexpected: %+v", msgOut)
	}

	// Create draft with Cc and threadId.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/gmail/drafts", "acme", "alice", false, map[string]any{
		"to":       "bob@example.com",
		"cc":       "carol@example.com",
		"subject":  "Re: Welcome",
		"body":     "Thanks everyone!",
		"threadId": "t1",
	})
	if r.Code != http.StatusCreated {
		t.Fatalf("create draft want 201, got %d (%s)", r.Code, r.Body)
	}
	var draftOut googleGmailDraftOut
	_ = json.Unmarshal(r.Body, &draftOut)
	if draftOut.ID != "d1" || draftOut.From != "alice@example.com" || draftOut.ThreadID != "t1" {
		t.Fatalf("draft unexpected: %+v", draftOut)
	}
	ws.mu.Lock()
	if len(ws.gmailDrafts) != 1 || !strings.Contains(ws.gmailDrafts[0]["raw"].(string), "Cc: <carol@example.com>") {
		ws.mu.Unlock()
		t.Fatalf("draft raw mismatch: %+v", ws.gmailDrafts)
	}
	ws.mu.Unlock()

	// Send email via REST endpoint -> From is forced to alice@example.com and audited.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/gmail/send", "acme", "alice", false, map[string]any{
		"to":       "bob@example.com",
		"cc":       "carol@example.com",
		"subject":  "Hello from Workspace",
		"body":     "Plain body",
		"threadId": "t1",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("send want 200, got %d (%s)", r.Code, r.Body)
	}
	var sendOut googleGmailSendOut
	_ = json.Unmarshal(r.Body, &sendOut)
	if sendOut.ID == "" || sendOut.From != "alice@example.com" {
		t.Fatalf("send unexpected: %+v", sendOut)
	}
	g.mu.Lock()
	rawSent := g.sent[0]
	g.mu.Unlock()
	parsed, err := mail.ReadMessage(strings.NewReader(rawSent))
	if err != nil || parsed.Header.Get("From") != "<alice@example.com>" || parsed.Header.Get("Cc") != "<carol@example.com>" {
		t.Fatalf("sent RFC5322 headers wrong: %v %v", err, parsed.Header)
	}

	// Header injection rejected 400.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/gmail/send", "acme", "alice", false, map[string]any{
		"to":      "bob@example.com\r\nBcc: evil@example.com",
		"subject": "Bad",
		"body":    "Nope",
	})
	if r.Code != http.StatusBadRequest {
		t.Fatalf("header injection want 400, got %d", r.Code)
	}

	// Audit records written.
	for _, act := range []string{"provider.google_gmail.create_draft", "provider.google_gmail.send"} {
		rows, _, err := rec.Query(context.Background(), audit.Filter{Action: act, Limit: 5})
		if err != nil || len(rows) == 0 || rows[0].Actor.Sub != "alice" {
			t.Fatalf("audit %s missing: %d %v", act, len(rows), err)
		}
	}
}

func TestGoogleCalendarOpsEndToEnd(t *testing.T) {
	_, ws, app := withGoogleWorkspace(t)
	rec, err := audit.Open(t.TempDir(), "provider", nil)
	if err != nil {
		t.Fatal(err)
	}
	mounted.State.audit = rec
	connectGoogle(t, app, "acme", "alice", "code-alice@example.com")

	// List events (default primary).
	r := asPerson(t, app, http.MethodGet, "/v1/provider/google/calendar/events?timeMin=2026-12-07T00:00:00Z&q=Design", "acme", "alice", false, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("list events want 200, got %d (%s)", r.Code, r.Body)
	}
	var listOut googleCalendarListEventsOut
	_ = json.Unmarshal(r.Body, &listOut)
	if listOut.CalendarID != "primary" || len(listOut.Events) != 1 || listOut.Events[0].Summary != "Design Review" {
		t.Fatalf("list events unexpected: %+v", listOut)
	}

	// Create timed event.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/calendar/events", "acme", "alice", false, map[string]any{
		"summary":   "Sprint Planning",
		"start":     "2026-12-09T10:00:00Z",
		"end":       "2026-12-09T11:00:00Z",
		"timeZone":  "America/Los_Angeles",
		"attendees": []string{"bob@example.com"},
	})
	if r.Code != http.StatusCreated {
		t.Fatalf("create event want 201, got %d (%s)", r.Code, r.Body)
	}
	var ev googleCalendarEvent
	_ = json.Unmarshal(r.Body, &ev)
	if ev.ID != "ev-new" || ev.Summary != "Sprint Planning" || len(ev.Attendees) != 1 {
		t.Fatalf("create event unexpected: %+v", ev)
	}

	// Invalid time bounds -> 400.
	r = asPerson(t, app, http.MethodPost, "/v1/provider/google/calendar/events", "acme", "alice", false, map[string]any{
		"summary": "Backwards",
		"start":   "2026-12-09T12:00:00Z",
		"end":     "2026-12-09T11:00:00Z",
	})
	if r.Code != http.StatusBadRequest {
		t.Fatalf("backwards event want 400, got %d", r.Code)
	}

	// Update event (PATCH).
	r = asPerson(t, app, http.MethodPatch, "/v1/provider/google/calendar/events/ev-new", "acme", "alice", false, map[string]any{
		"summary":  "Sprint Planning (Updated)",
		"location": "Room A",
	})
	if r.Code != http.StatusOK {
		t.Fatalf("update event want 200, got %d (%s)", r.Code, r.Body)
	}
	_ = json.Unmarshal(r.Body, &ev)
	if ev.Summary != "Sprint Planning (Updated)" || ev.Location != "Room A" {
		t.Fatalf("update event unexpected: %+v", ev)
	}

	// Empty patch -> 400.
	r = asPerson(t, app, http.MethodPatch, "/v1/provider/google/calendar/events/ev-new", "acme", "alice", false, map[string]any{})
	if r.Code != http.StatusBadRequest {
		t.Fatalf("empty patch want 400, got %d", r.Code)
	}

	// Delete event.
	r = asPerson(t, app, http.MethodDelete, "/v1/provider/google/calendar/events/ev-new?calendarId=team@example.com", "acme", "alice", false, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("delete event want 200, got %d (%s)", r.Code, r.Body)
	}
	var delOut googleCalendarDeleteEventOut
	_ = json.Unmarshal(r.Body, &delOut)
	if !delOut.Deleted || delOut.ID != "ev-new" || delOut.CalendarID != "team@example.com" {
		t.Fatalf("delete event unexpected: %+v", delOut)
	}
	ws.mu.Lock()
	if len(ws.calendarDeleted) != 1 || ws.calendarDeleted[0] != "ev-new" {
		ws.mu.Unlock()
		t.Fatalf("calendar delete not sent upstream: %v", ws.calendarDeleted)
	}
	ws.mu.Unlock()

	for _, act := range []string{"provider.google_calendar.create_event", "provider.google_calendar.update_event", "provider.google_calendar.delete_event"} {
		rows, _, err := rec.Query(context.Background(), audit.Filter{Action: act, Limit: 5})
		if err != nil || len(rows) == 0 || rows[0].Actor.Sub != "alice" {
			t.Fatalf("audit %s missing: %d %v", act, len(rows), err)
		}
	}
}

func TestGoogleWorkspaceScopeEnforcementIsolationAndRotation(t *testing.T) {
	g, _, app := withGoogleWorkspace(t)

	// 1. Unauthenticated calls are refused 401 across Drive, Gmail, Calendar.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/provider/google/drive/files"},
		{http.MethodGet, "/v1/provider/google/drive/files/doc1"},
		{http.MethodPost, "/v1/provider/google/drive/files"},
		{http.MethodPost, "/v1/provider/google/drive/folders"},
		{http.MethodPost, "/v1/provider/google/drive/files/doc1/share"},
		{http.MethodGet, "/v1/provider/google/gmail/messages"},
		{http.MethodGet, "/v1/provider/google/gmail/messages/m1"},
		{http.MethodPost, "/v1/provider/google/gmail/drafts"},
		{http.MethodPost, "/v1/provider/google/gmail/send"},
		{http.MethodGet, "/v1/provider/google/calendar/events"},
		{http.MethodPost, "/v1/provider/google/calendar/events"},
		{http.MethodPatch, "/v1/provider/google/calendar/events/ev1"},
		{http.MethodDelete, "/v1/provider/google/calendar/events/ev1"},
	} {
		r := asPerson(t, app, tc.method, tc.path, "", "", false, nil)
		if r.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s want 401, got %d", tc.method, tc.path, r.Code)
		}
	}

	// 2. Drive read-only grant: Drive read works; Drive write, Gmail, Calendar -> 403 instructing reconnect.
	connectGoogle(t, app, "acme", "alice", "code-alice@example.com-driveread")
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/google/drive/files", "acme", "alice", false, nil); r.Code != http.StatusOK {
		t.Fatalf("driveread list want 200, got %d (%s)", r.Code, r.Body)
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/v1/provider/google/drive/folders", map[string]any{"name": "Nope"}},
		{http.MethodPost, "/v1/provider/google/drive/files", map[string]any{"name": "a.txt", "content": "x"}},
		{http.MethodPost, "/v1/provider/google/drive/files/doc1/share", map[string]any{"email": "b@example.com"}},
		{http.MethodGet, "/v1/provider/google/gmail/messages", nil},
		{http.MethodPost, "/v1/provider/google/gmail/send", map[string]any{"to": "b@example.com", "subject": "s", "body": "b"}},
		{http.MethodGet, "/v1/provider/google/calendar/events", nil},
	} {
		r := asPerson(t, app, tc.method, tc.path, "acme", "alice", false, tc.body)
		if r.Code != http.StatusForbidden || !strings.Contains(string(r.Body), "reconnect") {
			t.Fatalf("driveread %s %s want 403 reconnect, got %d (%s)", tc.method, tc.path, r.Code, r.Body)
		}
	}

	// 3. Calendar read-only grant: Calendar list works; Calendar write -> 403.
	connectGoogle(t, app, "acme", "alice", "code-alice@example.com-calread")
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/google/calendar/events", "acme", "alice", false, nil); r.Code != http.StatusOK {
		t.Fatalf("calread list want 200, got %d (%s)", r.Code, r.Body)
	}
	if r := asPerson(t, app, http.MethodDelete, "/v1/provider/google/calendar/events/ev1", "acme", "alice", false, nil); r.Code != http.StatusForbidden {
		t.Fatalf("calread delete want 403, got %d (%s)", r.Code, r.Body)
	}

	// 4. Cross-user & cross-org isolation: acme/bob and other/alice cannot use acme/alice's grant.
	connectGoogle(t, app, "acme", "alice", "code-alice@example.com")
	for _, who := range []struct{ org, user string }{{"acme", "bob"}, {"other", "alice"}} {
		for _, path := range []string{
			"/v1/provider/google/drive/files",
			"/v1/provider/google/gmail/messages",
			"/v1/provider/google/calendar/events",
		} {
			r := asPerson(t, app, http.MethodGet, path, who.org, who.user, false, nil)
			if r.Code != http.StatusForbidden {
				t.Fatalf("%s/%s on %s want 403 (not connected), got %d (%s)", who.org, who.user, path, r.Code, r.Body)
			}
		}
	}

	// 5. Automatic refresh-token rotation when Google rejects the access token with 401.
	g.mu.Lock()
	g.access = map[string]string{} // invalidate current access token while keeping refresh token
	g.mu.Unlock()
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/google/drive/files", "acme", "alice", false, nil); r.Code != http.StatusOK {
		t.Fatalf("expected 401 access token to auto-rotate and succeed, got %d (%s)", r.Code, r.Body)
	}

	// 6. Revoked refresh token drops the connection cleanly and answers 401.
	g.mu.Lock()
	g.access = map[string]string{}
	g.refresh = map[string]string{}
	g.mu.Unlock()
	if r := asPerson(t, app, http.MethodGet, "/v1/provider/google/calendar/events", "acme", "alice", false, nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("revoked grant want 401, got %d (%s)", r.Code, r.Body)
	}
	if st := googleStatus(t, app, "acme", "alice"); st.Connected {
		t.Fatalf("revoked grant must be forgotten: %+v", st)
	}
}
