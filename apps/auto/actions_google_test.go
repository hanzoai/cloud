package auto

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hanzo.ai/cloud/apps/provider"
)

func testGoogleRC(input map[string]any) provider.RunContext {
	return provider.RunContext{
		Input: input,
		Token: func(name string) ([]byte, error) {
			return []byte("ya29.test-token"), nil
		},
	}
}

func TestGoogleDriveWriteAndShareActions(t *testing.T) {
	var gotFolderMeta map[string]any
	var gotUploadCT, gotUploadBody string
	var gotSharePath string
	var gotSharePerm map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ya29.test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/files":
			_ = json.NewDecoder(r.Body).Decode(&gotFolderMeta)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "fld_123",
				"name":        gotFolderMeta["name"],
				"mimeType":    gotFolderMeta["mimeType"],
				"webViewLink": "https://drive.google.com/drive/folders/fld_123",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
			gotUploadCT = r.Header.Get("Content-Type")
			b, _ := io.ReadAll(r.Body)
			gotUploadBody = string(b)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "file_456",
				"name":        "One_Pager.pdf",
				"mimeType":    "application/pdf",
				"webViewLink": "https://drive.google.com/file/d/file_456/view",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/permissions"):
			gotSharePath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&gotSharePerm)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "perm_789", "role": gotSharePerm["role"]})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{{"id": "file_456", "name": "One_Pager.pdf"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oldBase, oldUp := googleDriveAPIBase, googleDriveUploadAPIBase
	googleDriveAPIBase = srv.URL + "/drive/v3"
	googleDriveUploadAPIBase = srv.URL + "/upload/drive/v3"
	defer func() {
		googleDriveAPIBase = oldBase
		googleDriveUploadAPIBase = oldUp
	}()

	ctx := context.Background()

	out, err := runDriveCreateFolder(ctx, testGoogleRC(map[string]any{
		"name":     "Chuck Wilts Dataroom",
		"parentId": "root_parent",
	}))
	if err != nil {
		t.Fatalf("create_folder: %v", err)
	}
	if out.(map[string]any)["id"] != "fld_123" || gotFolderMeta["mimeType"] != "application/vnd.google-apps.folder" {
		t.Fatalf("create_folder unexpected: out=%v meta=%v", out, gotFolderMeta)
	}

	pdfBytes := []byte("%PDF-1.7 test dataroom")
	out, err = runDriveUploadFile(ctx, testGoogleRC(map[string]any{
		"name":          "One_Pager.pdf",
		"mimeType":      "application/pdf",
		"contentBase64": base64.StdEncoding.EncodeToString(pdfBytes),
		"parentId":      "fld_123",
	}))
	if err != nil {
		t.Fatalf("upload_file: %v", err)
	}
	if out.(map[string]any)["id"] != "file_456" || !strings.HasPrefix(gotUploadCT, "multipart/related; boundary=") ||
		!strings.Contains(gotUploadBody, "%PDF-1.7 test dataroom") || !strings.Contains(gotUploadBody, "fld_123") {
		t.Fatalf("upload_file unexpected: out=%v ct=%q", out, gotUploadCT)
	}

	if _, err := runDriveShareFile(ctx, testGoogleRC(map[string]any{
		"fileId": "fld_123", "email": "chuck@example.com", "role": "reader",
	})); err != nil {
		t.Fatalf("share_file user: %v", err)
	}
	if gotSharePath != "/drive/v3/files/fld_123/permissions" || gotSharePerm["type"] != "user" || gotSharePerm["emailAddress"] != "chuck@example.com" {
		t.Fatalf("share_file user payload wrong: %s %+v", gotSharePath, gotSharePerm)
	}

	if _, err := runDriveShareFile(ctx, testGoogleRC(map[string]any{"fileId": "fld_123"})); err != nil {
		t.Fatalf("share_file anyone: %v", err)
	}
	if gotSharePerm["type"] != "anyone" || gotSharePerm["role"] != "reader" {
		t.Fatalf("share_file anyone payload wrong: %+v", gotSharePerm)
	}

	if _, err := runDriveListFiles(ctx, testGoogleRC(map[string]any{"query": "name contains 'One_Pager'"})); err != nil {
		t.Fatalf("list_files: %v", err)
	}
}
