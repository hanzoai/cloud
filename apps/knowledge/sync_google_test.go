package knowledge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGoogleDriveListAndFetchText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-drive" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/drive/v3/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{
						"id":           "doc1",
						"name":         "Chuck Deal Notes",
						"mimeType":     "application/vnd.google-apps.document",
						"webViewLink":  "https://docs.google.com/document/d/doc1",
						"modifiedTime": "2026-12-04T15:00:00Z",
						"owners":       []map[string]any{{"displayName": "Zach"}},
					},
					{"id": "md1", "name": "README.md", "mimeType": "text/markdown"},
				},
			})
		case "/drive/v3/files/doc1/export":
			_, _ = w.Write([]byte("Co-own and co-create superintelligence."))
		case "/drive/v3/files/md1":
			_, _ = w.Write([]byte("# Chuck Wilts Dataroom"))
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"email": "z@hanzo.ai"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oldBase, oldUser := googleDriveSyncBase, googleUserinfoSyncURL
	googleDriveSyncBase = srv.URL + "/drive/v3"
	googleUserinfoSyncURL = srv.URL + "/userinfo"
	defer func() {
		googleDriveSyncBase = oldBase
		googleUserinfoSyncURL = oldUser
	}()

	ctx := context.Background()
	files, _, err := gdriveList(ctx, "tok-drive", "")
	if err != nil || len(files) != 2 {
		t.Fatalf("gdriveList got len=%d err=%v", len(files), err)
	}
	if txt, ok := gdriveFetchText(ctx, "tok-drive", files[0]); !ok || txt != "Co-own and co-create superintelligence." {
		t.Fatalf("doc export got ok=%v txt=%q", ok, txt)
	}
	if md, ok := gdriveFetchText(ctx, "tok-drive", files[1]); !ok || md != "# Chuck Wilts Dataroom" {
		t.Fatalf("md fetch got ok=%v md=%q", ok, md)
	}
	if em := googleEmail(ctx, "tok-drive"); em != "z@hanzo.ai" {
		t.Fatalf("googleEmail got %q", em)
	}
}
