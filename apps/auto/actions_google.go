package auto

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/provider"
)

// Google connector (Drive + Sheets). Its Name is the clients/integrations provider
// id "google", so provider.RunContext.Token resolves the SAME per-org KMS-custodied access
// token the OAuth plane sealed. ONE Google connection powers every Drive/Sheets
// action here (and the company import bridge). Before the google provider landed in
// integrations this failed closed ("google not connected"); now Token("access_token")
// resolves against the sealed credential.

const googleTokenSecret = "access_token"

var (
	googleSheetsAPIBase      = "https://sheets.googleapis.com/v4"
	googleDriveAPIBase       = "https://www.googleapis.com/drive/v3"
	googleDriveUploadAPIBase = "https://www.googleapis.com/upload/drive/v3"
)

var googleClient = &http.Client{Timeout: 30 * time.Second}

func init() {
	provider.RegisterActions("google", "Google", map[string]*provider.Action{
		"append_row": {
			Name:        "append_row",
			DisplayName: "Append Row",
			Description: "Append a row of values to a spreadsheet range.",
			Props: []provider.PropSpec{
				{Name: "spreadsheetId", Type: "string", Required: true, Description: "Target spreadsheet id."},
				{Name: "range", Type: "string", Required: true, Description: "A1 range, e.g. Sheet1!A:C."},
				{Name: "values", Type: "array", Required: true, Description: "Row cell values."},
			},
			Run: runSheetsAppendRow,
		},
		"list_files": {
			Name:        "list_files",
			DisplayName: "List Drive Files",
			Description: "List files matching an optional query across My Drive and Shared Drives.",
			Props: []provider.PropSpec{
				{Name: "query", Type: "string", Description: "Drive query, e.g. name contains 'report'."},
			},
			Run: runDriveListFiles,
		},
		"create_folder": {
			Name:        "create_folder",
			DisplayName: "Create Drive Folder",
			Description: "Create a folder in Google Drive, optionally inside a parent folder.",
			Props: []provider.PropSpec{
				{Name: "name", Type: "string", Required: true, Description: "Folder name."},
				{Name: "parentId", Type: "string", Description: "Optional parent folder id."},
			},
			Run: runDriveCreateFolder,
		},
		"upload_file": {
			Name:        "upload_file",
			DisplayName: "Upload Drive File",
			Description: "Upload a file (base64 binary or UTF-8 text) into Google Drive.",
			Props: []provider.PropSpec{
				{Name: "name", Type: "string", Required: true, Description: "File name, e.g. One_Pager.pdf."},
				{Name: "mimeType", Type: "string", Description: "MIME type, e.g. application/pdf (default application/octet-stream)."},
				{Name: "contentBase64", Type: "string", Description: "Base64-encoded file bytes (for PDFs, DOCX, XLSX, images)."},
				{Name: "content", Type: "string", Description: "Plain UTF-8 file content (used when contentBase64 is omitted)."},
				{Name: "parentId", Type: "string", Description: "Optional destination folder id."},
			},
			Run: runDriveUploadFile,
		},
		"share_file": {
			Name:        "share_file",
			DisplayName: "Share Drive File or Folder",
			Description: "Grant access to a Drive file or folder by email, or enable anyone-with-link sharing.",
			Props: []provider.PropSpec{
				{Name: "fileId", Type: "string", Required: true, Description: "Drive file or folder id."},
				{Name: "email", Type: "string", Description: "Recipient email address; omit to share with anyone holding the link."},
				{Name: "role", Type: "string", Description: "Permission role: reader (default), commenter, or writer."},
			},
			Run: runDriveShareFile,
		},
	}, nil)
}

func runSheetsAppendRow(ctx context.Context, rc provider.RunContext) (any, error) {
	tok, err := rc.Token(googleTokenSecret)
	if err != nil {
		return nil, fmt.Errorf("google not connected: %w", err)
	}
	sheet := strInput(rc.Input, "spreadsheetId")
	rng := strInput(rc.Input, "range")
	if sheet == "" || rng == "" {
		return nil, fmt.Errorf("sheets append_row: spreadsheetId and range are required")
	}
	values, ok := rc.Input["values"].([]any)
	if !ok {
		return nil, fmt.Errorf("sheets append_row: values must be an array")
	}
	payload, err := jsonBytes(map[string]any{"values": [][]any{values}})
	if err != nil {
		return nil, fmt.Errorf("sheets append_row: encode: %w", err)
	}
	u := fmt.Sprintf("%s/spreadsheets/%s/values/%s:append?valueInputOption=USER_ENTERED",
		googleSheetsAPIBase, url.PathEscape(sheet), url.PathEscape(rng))
	return googleDo(ctx, http.MethodPost, u, string(tok), payload)
}

func runDriveListFiles(ctx context.Context, rc provider.RunContext) (any, error) {
	tok, err := rc.Token(googleTokenSecret)
	if err != nil {
		return nil, fmt.Errorf("google not connected: %w", err)
	}
	params := url.Values{
		"fields":                    {"files(id,name,mimeType,webViewLink,modifiedTime)"},
		"supportsAllDrives":         {"true"},
		"includeItemsFromAllDrives": {"true"},
	}
	if q := strInput(rc.Input, "query"); q != "" {
		params.Set("q", q)
	}
	return googleDo(ctx, http.MethodGet, googleDriveAPIBase+"/files?"+params.Encode(), string(tok), nil)
}

func runDriveCreateFolder(ctx context.Context, rc provider.RunContext) (any, error) {
	tok, err := rc.Token(googleTokenSecret)
	if err != nil {
		return nil, fmt.Errorf("google not connected: %w", err)
	}
	name := strings.TrimSpace(strInput(rc.Input, "name"))
	if name == "" {
		return nil, fmt.Errorf("drive create_folder: name is required")
	}
	meta := map[string]any{
		"name":     name,
		"mimeType": "application/vnd.google-apps.folder",
	}
	if parent := strings.TrimSpace(strInput(rc.Input, "parentId")); parent != "" {
		meta["parents"] = []string{parent}
	}
	payload, err := jsonBytes(meta)
	if err != nil {
		return nil, fmt.Errorf("drive create_folder: encode: %w", err)
	}
	u := googleDriveAPIBase + "/files?fields=id,name,mimeType,webViewLink&supportsAllDrives=true"
	return googleDo(ctx, http.MethodPost, u, string(tok), payload)
}

func runDriveUploadFile(ctx context.Context, rc provider.RunContext) (any, error) {
	tok, err := rc.Token(googleTokenSecret)
	if err != nil {
		return nil, fmt.Errorf("google not connected: %w", err)
	}
	name := strings.TrimSpace(strInput(rc.Input, "name"))
	if name == "" {
		return nil, fmt.Errorf("drive upload_file: name is required")
	}
	mimeType := strings.TrimSpace(strInput(rc.Input, "mimeType"))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	var data []byte
	if b64 := strInput(rc.Input, "contentBase64"); b64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("drive upload_file: invalid contentBase64: %w", err)
		}
		data = decoded
	} else if text, ok := rc.Input["content"].(string); ok {
		data = []byte(text)
	} else {
		return nil, fmt.Errorf("drive upload_file: contentBase64 or content is required")
	}

	meta := map[string]any{"name": name, "mimeType": mimeType}
	if parent := strings.TrimSpace(strInput(rc.Input, "parentId")); parent != "" {
		meta["parents"] = []string{parent}
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("drive upload_file: encode metadata: %w", err)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	metaHeader := make(textproto.MIMEHeader)
	metaHeader.Set("Content-Type", "application/json; charset=UTF-8")
	mp, err := mw.CreatePart(metaHeader)
	if err != nil {
		return nil, fmt.Errorf("drive upload_file: multipart meta: %w", err)
	}
	if _, err := mp.Write(metaBytes); err != nil {
		return nil, err
	}
	fileHeader := make(textproto.MIMEHeader)
	fileHeader.Set("Content-Type", mimeType)
	fp, err := mw.CreatePart(fileHeader)
	if err != nil {
		return nil, fmt.Errorf("drive upload_file: multipart body: %w", err)
	}
	if _, err := fp.Write(data); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	u := googleDriveUploadAPIBase + "/files?uploadType=multipart&fields=id,name,mimeType,webViewLink&supportsAllDrives=true"
	return googleDoContentType(ctx, http.MethodPost, u, string(tok), "multipart/related; boundary="+mw.Boundary(), &buf)
}

func runDriveShareFile(ctx context.Context, rc provider.RunContext) (any, error) {
	tok, err := rc.Token(googleTokenSecret)
	if err != nil {
		return nil, fmt.Errorf("google not connected: %w", err)
	}
	fileID := strings.TrimSpace(strInput(rc.Input, "fileId"))
	if fileID == "" {
		return nil, fmt.Errorf("drive share_file: fileId is required")
	}
	role := strings.TrimSpace(strInput(rc.Input, "role"))
	if role == "" {
		role = "reader"
	}
	switch role {
	case "reader", "commenter", "writer":
	default:
		return nil, fmt.Errorf("drive share_file: invalid role %q (want reader, commenter, or writer)", role)
	}
	perm := map[string]any{"role": role}
	if email := strings.TrimSpace(strInput(rc.Input, "email")); email != "" {
		perm["type"] = "user"
		perm["emailAddress"] = email
	} else {
		perm["type"] = "anyone"
	}
	payload, err := jsonBytes(perm)
	if err != nil {
		return nil, fmt.Errorf("drive share_file: encode: %w", err)
	}
	u := fmt.Sprintf("%s/files/%s/permissions?supportsAllDrives=true", googleDriveAPIBase, url.PathEscape(fileID))
	return googleDo(ctx, http.MethodPost, u, string(tok), payload)
}

func googleDo(ctx context.Context, method, u, token string, body io.Reader) (any, error) {
	ct := ""
	if body != nil {
		ct = "application/json"
	}
	return googleDoContentType(ctx, method, u, token, ct, body)
}

func googleDoContentType(ctx context.Context, method, u, token, contentType string, body io.Reader) (any, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, fmt.Errorf("google: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := googleClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("google: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	if err != nil {
		return nil, fmt.Errorf("google: read: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		detail := strings.TrimSpace(string(raw))
		if len(detail) > 256 {
			detail = detail[:256]
		}
		if detail != "" {
			return nil, fmt.Errorf("google http %d: %s", resp.StatusCode, detail)
		}
		return nil, fmt.Errorf("google http %d", resp.StatusCode)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("google: decode: %w", err)
	}
	return out, nil
}
