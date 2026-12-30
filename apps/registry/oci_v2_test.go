package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk"
)

// ── In-memory OCIStore for deterministic unit tests ─────────────────────────

type memUpload struct {
	org  string
	repo string
	buf  bytes.Buffer
	hash hash.Hash
	size int64
}

// MemoryOCIStore is a concurrency-safe, S3-key-compatible in-memory OCIStore
// implementation for unit tests.
type MemoryOCIStore struct {
	mu        sync.RWMutex
	manifests map[string]*OCIManifest // oci/manifests/<org>/<repo>/<digest>
	tags      map[string]string       // oci/tags/<org>/<repo>/<tag> -> digest
	blobs     map[string][]byte       // oci/blobs/<org>/<repo>/<digest>
	public    map[string]bool         // <org>/<repo> -> public
	uploads   map[string]*memUpload   // uuid -> upload
}

func NewMemoryOCIStore() *MemoryOCIStore {
	return &MemoryOCIStore{
		manifests: make(map[string]*OCIManifest),
		tags:      make(map[string]string),
		blobs:     make(map[string][]byte),
		public:    make(map[string]bool),
		uploads:   make(map[string]*memUpload),
	}
}

func (m *MemoryOCIStore) PutManifest(_ context.Context, org, repo, digest, contentType string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]byte(nil), data...)
	m.manifests[ociManifestKey(org, repo, digest)] = &OCIManifest{
		Digest:      digest,
		ContentType: contentType,
		Data:        cp,
	}
	return nil
}

func (m *MemoryOCIStore) GetManifest(_ context.Context, org, repo, digest string) (*OCIManifest, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.manifests[ociManifestKey(org, repo, digest)]
	if !ok {
		return nil, ErrOCINotFound
	}
	return &OCIManifest{
		Digest:      v.Digest,
		ContentType: v.ContentType,
		Data:        append([]byte(nil), v.Data...),
	}, nil
}

func (m *MemoryOCIStore) StatManifest(_ context.Context, org, repo, digest string) (*OCIManifestInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.manifests[ociManifestKey(org, repo, digest)]
	if !ok {
		return nil, ErrOCINotFound
	}
	return &OCIManifestInfo{
		Digest:      v.Digest,
		ContentType: v.ContentType,
		Size:        int64(len(v.Data)),
	}, nil
}

func (m *MemoryOCIStore) DeleteManifest(_ context.Context, org, repo, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := ociManifestKey(org, repo, digest)
	if _, ok := m.manifests[key]; !ok {
		return ErrOCINotFound
	}
	delete(m.manifests, key)
	return nil
}

func (m *MemoryOCIStore) PutTag(_ context.Context, org, repo, tag, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tags[ociTagKey(org, repo, tag)] = digest
	return nil
}

func (m *MemoryOCIStore) GetTag(_ context.Context, org, repo, tag string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.tags[ociTagKey(org, repo, tag)]
	if !ok {
		return "", ErrOCINotFound
	}
	return d, nil
}

func (m *MemoryOCIStore) DeleteTag(_ context.Context, org, repo, tag string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := ociTagKey(org, repo, tag)
	if _, ok := m.tags[key]; !ok {
		return ErrOCINotFound
	}
	delete(m.tags, key)
	return nil
}

func (m *MemoryOCIStore) ListTags(_ context.Context, org, repo string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	prefix := ociTagPrefix(org, repo)
	var out []string
	for k := range m.tags {
		if strings.HasPrefix(k, prefix) {
			out = append(out, strings.TrimPrefix(k, prefix))
		}
	}
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func (m *MemoryOCIStore) StatBlob(_ context.Context, org, repo, digest string) (*OCIBlobInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.blobs[ociBlobKey(org, repo, digest)]
	if !ok {
		return nil, ErrOCINotFound
	}
	return &OCIBlobInfo{Digest: digest, Size: int64(len(b))}, nil
}

func (m *MemoryOCIStore) OpenBlob(_ context.Context, org, repo, digest string) (io.ReadCloser, *OCIBlobInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.blobs[ociBlobKey(org, repo, digest)]
	if !ok {
		return nil, nil, ErrOCINotFound
	}
	cp := append([]byte(nil), b...)
	return io.NopCloser(bytes.NewReader(cp)), &OCIBlobInfo{Digest: digest, Size: int64(len(cp))}, nil
}

func (m *MemoryOCIStore) PutBlob(_ context.Context, org, repo, digest string, r io.Reader, _ int64) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blobs[ociBlobKey(org, repo, digest)] = raw
	return nil
}

func (m *MemoryOCIStore) DeleteBlob(_ context.Context, org, repo, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := ociBlobKey(org, repo, digest)
	if _, ok := m.blobs[key]; !ok {
		return ErrOCINotFound
	}
	delete(m.blobs, key)
	return nil
}

func (m *MemoryOCIStore) StartUpload(_ context.Context, org, repo string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := uuid.NewString()
	m.uploads[id] = &memUpload{org: org, repo: repo, hash: sha256.New()}
	return id, nil
}

func (m *MemoryOCIStore) UploadOffset(_ context.Context, org, repo, uploadID string) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.uploads[uploadID]
	if !ok || u.org != org || u.repo != repo {
		return 0, ErrOCINotFound
	}
	return u.size, nil
}

func (m *MemoryOCIStore) AppendUpload(_ context.Context, org, repo, uploadID string, offset int64, r io.Reader) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[uploadID]
	if !ok || u.org != org || u.repo != repo {
		return 0, ErrOCINotFound
	}
	if offset >= 0 && offset != u.size {
		return u.size, ErrOCIRangeInvalid
	}
	if r != nil {
		n, err := io.Copy(io.MultiWriter(&u.buf, u.hash), r)
		u.size += n
		if err != nil {
			return u.size, err
		}
	}
	return u.size, nil
}

func (m *MemoryOCIStore) CommitUpload(_ context.Context, org, repo, uploadID, expectedDigest string, finalChunk io.Reader) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[uploadID]
	if !ok || u.org != org || u.repo != repo {
		return "", ErrOCINotFound
	}
	delete(m.uploads, uploadID)
	if finalChunk != nil {
		n, err := io.Copy(io.MultiWriter(&u.buf, u.hash), finalChunk)
		u.size += n
		if err != nil {
			return "", err
		}
	}
	actual := "sha256:" + hex.EncodeToString(u.hash.Sum(nil))
	if actual != expectedDigest {
		return "", ErrOCIDigestMismatch
	}
	m.blobs[ociBlobKey(org, repo, actual)] = append([]byte(nil), u.buf.Bytes()...)
	return actual, nil
}

func (m *MemoryOCIStore) CancelUpload(_ context.Context, org, repo, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[uploadID]
	if !ok || u.org != org || u.repo != repo {
		return ErrOCINotFound
	}
	delete(m.uploads, uploadID)
	return nil
}

func (m *MemoryOCIStore) IsPublic(_ context.Context, org, repo string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.public[org+"/"+repo], nil
}

func (m *MemoryOCIStore) SetPublic(_ context.Context, org, repo string, public bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.public[org+"/"+repo] = public
	return nil
}

func (m *MemoryOCIStore) ListRepos(_ context.Context, org string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	prefix := "oci/tags/"
	if org != "" {
		prefix = "oci/tags/" + org + "/"
	}
	seen := map[string]struct{}{}
	for k := range m.tags {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rel := strings.TrimPrefix(k, "oci/tags/")
		if idx := strings.LastIndex(rel, "/"); idx > 0 {
			seen[rel[:idx]] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for r := range seen {
		out = append(out, r)
	}
	sort.Strings(out)
	return out, nil
}

// Compile-time interface assertions.
var (
	_ OCIStore     = (*S3OCIStore)(nil)
	_ OCIStore     = (*MemoryOCIStore)(nil)
	_ http.Handler = (*OCIServer)(nil)
)

// ── Test Harness ────────────────────────────────────────────────────────────

type ociTestEnv struct {
	srv   *OCIServer
	store *MemoryOCIStore
	now   time.Time
}

func newOCITestEnv(t *testing.T) *ociTestEnv {
	t.Helper()
	store := NewMemoryOCIStore()
	env := &ociTestEnv{
		store: store,
		now:   time.Date(2026, 12, 30, 22, 0, 0, 0, time.UTC),
	}

	users := map[string]*OCIIdentity{
		"acme-user:acme-pass":     {Subject: "u-acme", Org: "acme"},
		"globex-user:globex-pass": {Subject: "u-globex", Org: "globex"},
		"ro-user:ro-pass":         {Subject: "u-ro", Org: "acme", ReadOnly: true},
		"admin-user:admin-pass":   {Subject: "u-admin", Org: "admin", IsSuperAdmin: true},
	}
	bearers := map[string]*OCIIdentity{
		"iam-workload-acme":   {Subject: "wl-acme", Org: "acme"},
		"iam-workload-globex": {Subject: "wl-globex", Org: "globex"},
	}

	auth := OCIAuthenticatorFunc(func(_ context.Context, r *http.Request) (*OCIIdentity, error) {
		if u, p, ok := r.BasicAuth(); ok {
			id, found := users[u+":"+p]
			if !found {
				return nil, errors.New("bad basic credentials")
			}
			return id, nil
		}
		h := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(h, "Bearer ") {
			raw := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
			id, found := bearers[raw]
			if !found {
				return nil, errors.New("bad bearer credential")
			}
			return id, nil
		}
		if h != "" {
			return nil, errors.New("unsupported auth scheme")
		}
		return nil, nil
	})

	srv, err := NewOCIServer(OCIConfig{
		Store:         store,
		Authenticator: auth,
		SigningKey:    []byte("test-signing-key-32-bytes-minimum!!"),
		Service:       "container_registry",
		Realm:         "https://oci.hanzo.ai/v2/token",
		TokenTTL:      15 * time.Minute,
		Now:           func() time.Time { return env.now },
	})
	if err != nil {
		t.Fatalf("NewOCIServer: %v", err)
	}
	env.srv = srv
	return env
}

func (e *ociTestEnv) mintTokenBasic(t *testing.T, user, pass, scope string) (int, string) {
	t.Helper()
	u := "/v2/token?service=container_registry"
	if scope != "" {
		u += "&scope=" + url.QueryEscape(scope)
	}
	req := httptest.NewRequest(http.MethodGet, u, nil)
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return rec.Code, rec.Body.String()
	}
	var body struct {
		Token     string `json:"token"`
		Access    string `json:"access_token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal token: %v", err)
	}
	if body.Token == "" || body.Token != body.Access || body.ExpiresIn != 900 {
		t.Fatalf("unexpected token response: %+v", body)
	}
	return rec.Code, body.Token
}

func (e *ociTestEnv) mintTokenBearer(t *testing.T, iamToken, scope string) (int, string) {
	t.Helper()
	u := "/v2/token?service=container_registry"
	if scope != "" {
		u += "&scope=" + url.QueryEscape(scope)
	}
	req := httptest.NewRequest(http.MethodGet, u, nil)
	if iamToken != "" {
		req.Header.Set("Authorization", "Bearer "+iamToken)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return rec.Code, rec.Body.String()
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal token: %v", err)
	}
	return rec.Code, body.Token
}

// ── Tests ───────────────────────────────────────────────────────────────────

func TestOCIBaseVersionAndChallenge(t *testing.T) {
	env := newOCITestEnv(t)

	// Unauthenticated GET /v2/ must answer 401 with Bearer challenge and API version header.
	req := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /v2/ unauthed = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("Docker-Distribution-Api-Version"); got != "registry/2.0" {
		t.Fatalf("API version header = %q, want registry/2.0", got)
	}
	realm, svc := parseChallenge(rec.Header().Get("WWW-Authenticate"))
	if realm != "https://oci.hanzo.ai/v2/token" || svc != "container_registry" {
		t.Fatalf("WWW-Authenticate = %q (parsed realm=%q svc=%q)", rec.Header().Get("WWW-Authenticate"), realm, svc)
	}

	// Exchange Basic credential for login token and verify GET /v2/ answers 200 OK.
	code, tok := env.mintTokenBasic(t, "acme-user", "acme-pass", "")
	if code != http.StatusOK {
		t.Fatalf("login token exchange = %d %s", code, tok)
	}
	req = httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/ authed = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Docker-Distribution-Api-Version"); got != "registry/2.0" {
		t.Fatalf("authed API version header = %q, want registry/2.0", got)
	}

	// Expired token must fail closed with 401.
	env.now = env.now.Add(20 * time.Minute)
	req = httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /v2/ expired token = %d, want 401", rec.Code)
	}
}

func TestOCIFullChunkedPushPullAndDelete(t *testing.T) {
	env := newOCITestEnv(t)

	// Mint push+pull token via workload bearer credential.
	code, tok := env.mintTokenBearer(t, "iam-workload-acme", "repository:acme/cloud:pull,push")
	if code != http.StatusOK {
		t.Fatalf("mint token = %d %s", code, tok)
	}

	// 1. Initiate chunked blob upload.
	req := httptest.NewRequest(http.MethodPost, "/v2/acme/cloud/blobs/uploads/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST upload start = %d %s", rec.Code, rec.Body.String())
	}
	uploadUUID := rec.Header().Get("Docker-Upload-UUID")
	location := rec.Header().Get("Location")
	if !validOCIUUID(uploadUUID) || location != "/v2/acme/cloud/blobs/uploads/"+uploadUUID {
		t.Fatalf("unexpected upload headers: uuid=%q location=%q", uploadUUID, location)
	}

	// 2. Stream two chunks via PATCH with Content-Range.
	chunk1 := []byte("hello-oci-layer-")
	chunk2 := []byte("chunk-two-")
	chunk3 := []byte("final-put-chunk")
	fullBlob := append(append(append([]byte(nil), chunk1...), chunk2...), chunk3...)
	blobDigest := sha256Digest(fullBlob)

	req = httptest.NewRequest(http.MethodPatch, location, bytes.NewReader(chunk1))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Range", "0-"+strconv.Itoa(len(chunk1)-1))
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || rec.Header().Get("Range") != "0-"+strconv.Itoa(len(chunk1)-1) {
		t.Fatalf("PATCH chunk1 = %d range=%q body=%s", rec.Code, rec.Header().Get("Range"), rec.Body.String())
	}

	// Out-of-order range must return 416.
	req = httptest.NewRequest(http.MethodPatch, location, bytes.NewReader(chunk2))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Range", "999-1005")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("PATCH bad range = %d, want 416", rec.Code)
	}

	// Second chunk in order.
	req = httptest.NewRequest(http.MethodPatch, location, bytes.NewReader(chunk2))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Range", strconv.Itoa(len(chunk1))+"-"+strconv.Itoa(len(chunk1)+len(chunk2)-1))
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || rec.Header().Get("Range") != "0-"+strconv.Itoa(len(chunk1)+len(chunk2)-1) {
		t.Fatalf("PATCH chunk2 = %d range=%q", rec.Code, rec.Header().Get("Range"))
	}

	// 3. Finalize upload with final chunk + expected digest.
	req = httptest.NewRequest(http.MethodPut, location+"?digest="+url.QueryEscape(blobDigest), bytes.NewReader(chunk3))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("PUT commit = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Docker-Content-Digest") != blobDigest {
		t.Fatalf("commit digest = %q, want %q", rec.Header().Get("Docker-Content-Digest"), blobDigest)
	}

	// 4. HEAD & GET blob back.
	req = httptest.NewRequest(http.MethodHead, "/v2/acme/cloud/blobs/"+blobDigest, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Length") != strconv.Itoa(len(fullBlob)) ||
		rec.Header().Get("Docker-Content-Digest") != blobDigest || rec.Body.Len() != 0 {
		t.Fatalf("HEAD blob = %d len=%q digest=%q body=%d",
			rec.Code, rec.Header().Get("Content-Length"), rec.Header().Get("Docker-Content-Digest"), rec.Body.Len())
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/acme/cloud/blobs/"+blobDigest, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), fullBlob) {
		t.Fatalf("GET blob = %d body=%q", rec.Code, rec.Body.String())
	}

	// 5. Monolithic single-POST upload (?digest=...) for config blob.
	cfgBytes := []byte(`{"architecture":"arm64","os":"linux"}`)
	cfgDigest := sha256Digest(cfgBytes)
	req = httptest.NewRequest(http.MethodPost, "/v2/acme/cloud/blobs/uploads/?digest="+url.QueryEscape(cfgDigest), bytes.NewReader(cfgBytes))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || rec.Header().Get("Docker-Content-Digest") != cfgDigest {
		t.Fatalf("monolithic POST = %d %s", rec.Code, rec.Body.String())
	}

	// 6. PUT manifest by tag, verify HEAD/GET by tag & digest, list tags, and DELETE.
	manifestBytes := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"` + cfgDigest + `"},"layers":[{"digest":"` + blobDigest + `"}]}`)
	manifestDigest := sha256Digest(manifestBytes)
	manifestType := "application/vnd.oci.image.manifest.v1+json"

	req = httptest.NewRequest(http.MethodPut, "/v2/acme/cloud/manifests/v1.0.0", bytes.NewReader(manifestBytes))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", manifestType)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || rec.Header().Get("Docker-Content-Digest") != manifestDigest {
		t.Fatalf("PUT manifest = %d digest=%q body=%s", rec.Code, rec.Header().Get("Docker-Content-Digest"), rec.Body.String())
	}

	for _, ref := range []string{"v1.0.0", manifestDigest} {
		req = httptest.NewRequest(http.MethodHead, "/v2/acme/cloud/manifests/"+ref, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec = httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != manifestType ||
			rec.Header().Get("Docker-Content-Digest") != manifestDigest || rec.Body.Len() != 0 {
			t.Fatalf("HEAD manifest %s = %d ct=%q digest=%q", ref, rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Docker-Content-Digest"))
		}

		req = httptest.NewRequest(http.MethodGet, "/v2/acme/cloud/manifests/"+ref, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec = httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), manifestBytes) {
			t.Fatalf("GET manifest %s = %d", ref, rec.Code)
		}
	}

	// Tags list.
	req = httptest.NewRequest(http.MethodGet, "/v2/acme/cloud/tags/list", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"v1.0.0"`) {
		t.Fatalf("tags/list = %d %s", rec.Code, rec.Body.String())
	}

	// DELETE tag then DELETE manifest by digest.
	req = httptest.NewRequest(http.MethodDelete, "/v2/acme/cloud/manifests/v1.0.0", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("DELETE tag = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/acme/cloud/manifests/v1.0.0", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET deleted tag = %d, want 404", rec.Code)
	}

	req = httptest.NewRequest(http.MethodDelete, "/v2/acme/cloud/manifests/"+manifestDigest, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("DELETE manifest digest = %d", rec.Code)
	}
}

func TestOCIDigestMismatchFailsClosed(t *testing.T) {
	env := newOCITestEnv(t)
	code, tok := env.mintTokenBasic(t, "acme-user", "acme-pass", "repository:acme/api:pull,push")
	if code != http.StatusOK {
		t.Fatalf("mint token = %d", code)
	}

	wrongDigest := sha256Digest([]byte("not-the-uploaded-content"))

	// 1. Monolithic upload with wrong digest -> 400 DIGEST_INVALID and blob NOT persisted.
	req := httptest.NewRequest(http.MethodPost, "/v2/acme/api/blobs/uploads/?digest="+url.QueryEscape(wrongDigest), strings.NewReader("actual-bytes"))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "DIGEST_INVALID") {
		t.Fatalf("monolithic mismatch = %d %s, want 400 DIGEST_INVALID", rec.Code, rec.Body.String())
	}
	if _, err := env.store.StatBlob(context.Background(), "acme", "api", wrongDigest); !errors.Is(err, ErrOCINotFound) {
		t.Fatalf("mismatched blob leaked into store: err=%v", err)
	}

	// 2. Chunked upload with wrong final digest -> 400 DIGEST_INVALID and blob NOT persisted.
	req = httptest.NewRequest(http.MethodPost, "/v2/acme/api/blobs/uploads/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	loc := rec.Header().Get("Location")

	req = httptest.NewRequest(http.MethodPatch, loc, strings.NewReader("some-chunk"))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)

	req = httptest.NewRequest(http.MethodPut, loc+"?digest="+url.QueryEscape(wrongDigest), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "DIGEST_INVALID") {
		t.Fatalf("chunked mismatch = %d %s, want 400 DIGEST_INVALID", rec.Code, rec.Body.String())
	}

	// 3. Manifest PUT by digest with mismatched content -> 400 DIGEST_INVALID.
	req = httptest.NewRequest(http.MethodPut, "/v2/acme/api/manifests/"+wrongDigest, strings.NewReader(`{"schemaVersion":2}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "DIGEST_INVALID") {
		t.Fatalf("manifest digest mismatch = %d %s, want 400 DIGEST_INVALID", rec.Code, rec.Body.String())
	}

	// 4. Upload cancel (DELETE) cleanly drops session so subsequent PUT answers 404.
	req = httptest.NewRequest(http.MethodPost, "/v2/acme/api/blobs/uploads/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	loc = rec.Header().Get("Location")

	req = httptest.NewRequest(http.MethodDelete, loc, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE upload = %d, want 204", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPut, loc+"?digest="+url.QueryEscape(wrongDigest), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("PUT cancelled upload = %d, want 404", rec.Code)
	}
}

func TestOCITenantIsolationAndPublicRepos(t *testing.T) {
	env := newOCITestEnv(t)

	// Seed a private repo and a public repo in acme.
	code, acmePrivTok := env.mintTokenBasic(t, "acme-user", "acme-pass", "repository:acme/secret:pull,push")
	if code != http.StatusOK {
		t.Fatalf("acme priv token = %d", code)
	}
	blob := []byte("top-secret-layer")
	blobDigest := sha256Digest(blob)
	manifest := []byte(`{"schemaVersion":2,"secret":true}`)
	manifestDigest := sha256Digest(manifest)

	req := httptest.NewRequest(http.MethodPost, "/v2/acme/secret/blobs/uploads/?digest="+url.QueryEscape(blobDigest), bytes.NewReader(blob))
	req.Header.Set("Authorization", "Bearer "+acmePrivTok)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed blob = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPut, "/v2/acme/secret/manifests/latest", bytes.NewReader(manifest))
	req.Header.Set("Authorization", "Bearer "+acmePrivTok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed manifest = %d", rec.Code)
	}

	// Cross-tenant token minting for acme's private repo MUST be denied (403).
	if code, _ := env.mintTokenBasic(t, "globex-user", "globex-pass", "repository:acme/secret:pull"); code != http.StatusForbidden {
		t.Fatalf("globex pull token on acme/secret = %d, want 403", code)
	}
	if code, _ := env.mintTokenBasic(t, "globex-user", "globex-pass", "repository:acme/secret:push"); code != http.StatusForbidden {
		t.Fatalf("globex push token on acme/secret = %d, want 403", code)
	}

	// Anonymous pull on private repo MUST fail closed (401).
	if code, _ := env.mintTokenBasic(t, "", "", "repository:acme/secret:pull"); code != http.StatusUnauthorized {
		t.Fatalf("anonymous pull token on acme/secret = %d, want 401", code)
	}
	req = httptest.NewRequest(http.MethodGet, "/v2/acme/secret/manifests/latest", nil)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET private manifest = %d, want 401", rec.Code)
	}

	// Globex using its own valid token cannot read or write acme/secret (403).
	code, globexTok := env.mintTokenBasic(t, "globex-user", "globex-pass", "repository:globex/app:pull,push")
	if code != http.StatusOK {
		t.Fatalf("globex own token = %d", code)
	}
	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, "/v2/acme/secret/manifests/latest"},
		{http.MethodGet, "/v2/acme/secret/manifests/" + manifestDigest},
		{http.MethodGet, "/v2/acme/secret/blobs/" + blobDigest},
		{http.MethodPut, "/v2/acme/secret/manifests/pwned"},
		{http.MethodPost, "/v2/acme/secret/blobs/uploads/"},
	} {
		req = httptest.NewRequest(probe.method, probe.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+globexTok)
		rec = httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-tenant %s %s = %d, want 403", probe.method, probe.path, rec.Code)
		}
	}

	// Cross-tenant upload session hijacking must fail closed (404 BLOB_UPLOAD_UNKNOWN).
	req = httptest.NewRequest(http.MethodPost, "/v2/acme/secret/blobs/uploads/", nil)
	req.Header.Set("Authorization", "Bearer "+acmePrivTok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("acme start upload = %d", rec.Code)
	}
	acmeUploadUUID := rec.Header().Get("Docker-Upload-UUID")
	for _, method := range []string{http.MethodGet, http.MethodPatch, http.MethodPut, http.MethodDelete} {
		target := "/v2/globex/app/blobs/uploads/" + acmeUploadUUID
		if method == http.MethodPut {
			target += "?digest=" + url.QueryEscape(blobDigest)
		}
		req = httptest.NewRequest(method, target, strings.NewReader("hijack"))
		req.Header.Set("Authorization", "Bearer "+globexTok)
		rec = httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("cross-tenant upload hijack %s = %d, want 404", method, rec.Code)
		}
	}

	// Read-only user in acme can mint pull, never push.
	if code, _ := env.mintTokenBasic(t, "ro-user", "ro-pass", "repository:acme/secret:push"); code != http.StatusForbidden {
		t.Fatalf("read-only push mint = %d, want 403", code)
	}
	code, roTok := env.mintTokenBasic(t, "ro-user", "ro-pass", "repository:acme/secret:pull")
	if code != http.StatusOK {
		t.Fatalf("read-only pull mint = %d", code)
	}
	req = httptest.NewRequest(http.MethodPut, "/v2/acme/secret/manifests/v2", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+roTok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("pull-only token PUT manifest = %d, want 403", rec.Code)
	}

	// Explicitly mark acme/public as public: anonymous + cross-org pull succeed, push stays denied.
	if err := env.store.SetPublic(context.Background(), "acme", "public", true); err != nil {
		t.Fatalf("SetPublic: %v", err)
	}
	code, acmePubPush := env.mintTokenBasic(t, "acme-user", "acme-pass", "repository:acme/public:pull,push")
	if code != http.StatusOK {
		t.Fatalf("acme public push token = %d", code)
	}
	pubManifest := []byte(`{"schemaVersion":2,"public":true}`)
	req = httptest.NewRequest(http.MethodPut, "/v2/acme/public/manifests/latest", bytes.NewReader(pubManifest))
	req.Header.Set("Authorization", "Bearer "+acmePubPush)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed public manifest = %d", rec.Code)
	}

	// Anonymous pull token on public repo succeeds; anonymous push is refused.
	code, anonPubTok := env.mintTokenBasic(t, "", "", "repository:acme/public:pull")
	if code != http.StatusOK {
		t.Fatalf("anonymous pull token on public repo = %d %s", code, anonPubTok)
	}
	if code, _ := env.mintTokenBasic(t, "", "", "repository:acme/public:push"); code != http.StatusUnauthorized {
		t.Fatalf("anonymous push token on public repo = %d, want 401", code)
	}
	if code, _ := env.mintTokenBasic(t, "globex-user", "globex-pass", "repository:acme/public:push"); code != http.StatusForbidden {
		t.Fatalf("globex push token on acme public repo = %d, want 403", code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/acme/public/manifests/latest", nil)
	req.Header.Set("Authorization", "Bearer "+anonPubTok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), pubManifest) {
		t.Fatalf("anonymous bearer pull on public repo = %d", rec.Code)
	}

	// Toggling back to private immediately revokes even an already-minted cross-org/anon pull JWT.
	if err := env.store.SetPublic(context.Background(), "acme", "public", false); err != nil {
		t.Fatalf("SetPublic(false): %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/v2/acme/public/manifests/latest", nil)
	req.Header.Set("Authorization", "Bearer "+anonPubTok)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("pull after repo made private = %d, want 403", rec.Code)
	}
}

func TestOCIPathTraversalAndValidationRejected(t *testing.T) {
	env := newOCITestEnv(t)
	_, tok := env.mintTokenBasic(t, "acme-user", "acme-pass", "repository:acme/api:pull,push")

	badPaths := []string{
		"/v2/acme/../globex/blobs/sha256:" + strings.Repeat("a", 64),
		"/v2/acme/api/blobs/../../etc/passwd",
		"/v2/acme/api/blobs/sha256:NOTHEX",
		"/v2/acme/api/blobs/md5:" + strings.Repeat("a", 32),
		"/v2/acme/api/blobs/sha256:" + strings.Repeat("a", 63),
		"/v2/ACME/api/manifests/latest",
		"/v2/barename/manifests/latest",
		"/v2/acme/api/manifests/.hidden",
		"/v2/acme/api/blobs/uploads/not-a-uuid",
		"/v2/acme/api/blobs/uploads/..%2f..%2fsecret",
	}
	for _, p := range badPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d (%s), want 400", p, rec.Code, rec.Body.String())
		}
	}

	// Forged JWT signed with a different key MUST fail closed (401).
	forged := jwt.NewWithClaims(jwt.SigningMethodHS256, OCIClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "hanzo-oci",
			Subject:   "attacker",
			Audience:  jwt.ClaimStrings{"container_registry"},
			ExpiresAt: jwt.NewNumericDate(env.now.Add(time.Hour)),
		},
		Org:        "acme",
		SuperAdmin: true,
		Access:     []OCIAccess{{Type: "repository", Name: "acme/api", Actions: []string{"pull", "push"}}},
	})
	badSigned, _ := forged.SignedString([]byte("wrong-attacker-signing-key-12345"))
	req := httptest.NewRequest(http.MethodGet, "/v2/acme/api/manifests/latest", nil)
	req.Header.Set("Authorization", "Bearer "+badSigned)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged JWT = %d, want 401", rec.Code)
	}
}

func TestOCICatalogIsOrgScoped(t *testing.T) {
	env := newOCITestEnv(t)

	_ = env.store.PutTag(context.Background(), "acme", "api", "v1", sha256Digest([]byte("1")))
	_ = env.store.PutTag(context.Background(), "globex", "secret", "v1", sha256Digest([]byte("2")))

	code, acmeCatTok := env.mintTokenBasic(t, "acme-user", "acme-pass", "registry:catalog:*")
	if code != http.StatusOK {
		t.Fatalf("acme catalog token = %d", code)
	}
	req := httptest.NewRequest(http.MethodGet, "/v2/_catalog", nil)
	req.Header.Set("Authorization", "Bearer "+acmeCatTok)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/_catalog = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"acme/api"`) || strings.Contains(rec.Body.String(), "globex") {
		t.Fatalf("catalog leaked or missed repos: %s", rec.Body.String())
	}
}

func TestRegistryUseMountsOCIWhenEnabled(t *testing.T) {
	// Default (OCI_V2_ENABLED unset): /v2/ is not mounted.
	t.Setenv("OCI_V2_ENABLED", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	appOff := zip.New(zip.Config{Logger: luxlog.New("ocitest"), DisableStartupMessage: true})
	compose(appOff)
	if err := Use(appOff, cloud.Deps{}); err != nil {
		t.Fatalf("Use(off): %v", err)
	}
	respOff, err := appOff.Test(httptest.NewRequest(http.MethodGet, "/v2/", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("appOff.Test(/v2/): %v", err)
	}
	_ = respOff.Body.Close()
	if respOff.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /v2/ with OCI_V2_ENABLED unset = %d, want 404", respOff.StatusCode)
	}

	// Enabled (OCI_V2_ENABLED=true): /v2/ serves OCI Distribution v2 challenge header.
	prevFactory := OCIFactory
	t.Cleanup(func() { OCIFactory = prevFactory })
	OCIFactory = func(cloud.Deps) (*OCIServer, error) {
		return NewOCIServer(OCIConfig{
			Store:      NewMemoryOCIStore(),
			SigningKey: []byte("test-oci-mount-key-32-bytes-long!!"),
		})
	}
	t.Setenv("OCI_V2_ENABLED", "true")
	appOn := zip.New(zip.Config{Logger: luxlog.New("ocitest"), DisableStartupMessage: true})
	compose(appOn)
	if err := Use(appOn, cloud.Deps{}); err != nil {
		t.Fatalf("Use(on): %v", err)
	}
	respOn, err := appOn.Test(httptest.NewRequest(http.MethodGet, "/v2/", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("appOn.Test(/v2/): %v", err)
	}
	_ = respOn.Body.Close()
	if respOn.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v2/ with OCI_V2_ENABLED=true = %d, want 401 challenge", respOn.StatusCode)
	}
	if got := respOn.Header.Get(ociAPIVersionHeader); got != ociAPIVersionValue {
		t.Fatalf("%s = %q, want %q", ociAPIVersionHeader, got, ociAPIVersionValue)
	}
}
