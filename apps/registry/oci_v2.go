package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	hs3 "github.com/hanzos3/go"
	"github.com/hanzos3/go/pkg/credentials"
	"hanzo.ai/cloud/sdk/env"
)

const (
	ociAPIVersionHeader     = "Docker-Distribution-Api-Version"
	ociAPIVersionValue      = "registry/2.0"
	ociContentDigestHeader  = "Docker-Content-Digest"
	ociUploadUUIDHeader     = "Docker-Upload-UUID"
	ociDefaultService       = "container_registry"
	ociDefaultIssuer        = "hanzo-oci"
	ociDefaultTokenTTL      = 15 * time.Minute
	ociDefaultManifestType  = "application/vnd.oci.image.manifest.v1+json"
	ociMaxManifestBytes     = 10 << 20 // 10 MiB
	ociMultipartPartSize    = 64 << 20 // 64 MiB
	ociDefaultS3Bucket      = "hanzo-oci"
	ociDefaultS3Endpoint    = "s3-http.zt:9005"
	ociDefaultS3Region      = "us-east-1"
	ociDefaultRealmFallback = "oci.hanzo.ai"
)

// Strict OCI Distribution Spec identifier grammars (enforcing tenant isolation
// and preventing path traversal or scope smuggling).
var (
	ociTagRE    = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	ociDigestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	ociUUIDRE   = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
)

// Sentinel errors returned by OCIStore implementations and mapped to OCI
// Distribution Spec HTTP status codes and error codes.
var (
	ErrOCINotFound       = errors.New("oci: not found")
	ErrOCIRangeInvalid   = errors.New("oci: range invalid")
	ErrOCIDigestMismatch = errors.New("oci: digest mismatch")
)

// validOCIOrg checks a single tenant/org path segment against the OCI grammar.
func validOCIOrg(org string) bool {
	return org != "" && len(org) <= 128 && segRE.MatchString(org)
}

// validOCIRepo checks a repository path inside an org (one or more slash-separated
// OCI segments, bounded total length, zero traversal).
func validOCIRepo(repo string) bool {
	return repoOK(repo)
}

// splitOCIRepo splits "<org>/<repo>" into validated org and repo components.
// A bare repository name without an org prefix is refused so tenant scoping is
// mandatory on every route.
func splitOCIRepo(name string) (org, repo string, ok bool) {
	if name == "" || len(name) > 255 {
		return "", "", false
	}
	org, repo, found := strings.Cut(name, "/")
	if !found || !validOCIOrg(org) || !validOCIRepo(repo) {
		return "", "", false
	}
	return org, repo, true
}

func validOCITag(tag string) bool       { return ociTagRE.MatchString(tag) }
func validOCIDigest(digest string) bool { return ociDigestRE.MatchString(digest) }
func validOCIUUID(id string) bool       { return ociUUIDRE.MatchString(id) }

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ── Storage Contract ────────────────────────────────────────────────────────

// OCIManifest is a stored manifest blob and its media type.
type OCIManifest struct {
	Digest      string
	ContentType string
	Data        []byte
}

// OCIManifestInfo is manifest metadata returned for HEAD requests.
type OCIManifestInfo struct {
	Digest      string
	ContentType string
	Size        int64
}

// OCIBlobInfo is blob metadata returned for HEAD/GET requests.
type OCIBlobInfo struct {
	Digest string
	Size   int64
}

// OCIStore is the persistence interface backing OCIServer. S3OCIStore is the
// production implementation over github.com/hanzos3/go (which transparently
// rides Hanzo S3 Pure-PQ ZAP when linked with internal/driver/s3); MemoryOCIStore
// is an in-memory implementation for unit tests.
type OCIStore interface {
	PutManifest(ctx context.Context, org, repo, digest, contentType string, data []byte) error
	GetManifest(ctx context.Context, org, repo, digest string) (*OCIManifest, error)
	StatManifest(ctx context.Context, org, repo, digest string) (*OCIManifestInfo, error)
	DeleteManifest(ctx context.Context, org, repo, digest string) error

	PutTag(ctx context.Context, org, repo, tag, digest string) error
	GetTag(ctx context.Context, org, repo, tag string) (string, error)
	DeleteTag(ctx context.Context, org, repo, tag string) error
	ListTags(ctx context.Context, org, repo string) ([]string, error)

	StatBlob(ctx context.Context, org, repo, digest string) (*OCIBlobInfo, error)
	OpenBlob(ctx context.Context, org, repo, digest string) (io.ReadCloser, *OCIBlobInfo, error)
	PutBlob(ctx context.Context, org, repo, digest string, r io.Reader, size int64) error
	DeleteBlob(ctx context.Context, org, repo, digest string) error

	StartUpload(ctx context.Context, org, repo string) (string, error)
	UploadOffset(ctx context.Context, org, repo, uploadID string) (int64, error)
	AppendUpload(ctx context.Context, org, repo, uploadID string, offset int64, r io.Reader) (int64, error)
	CommitUpload(ctx context.Context, org, repo, uploadID, expectedDigest string, finalChunk io.Reader) (string, error)
	CancelUpload(ctx context.Context, org, repo, uploadID string) error

	IsPublic(ctx context.Context, org, repo string) (bool, error)
	SetPublic(ctx context.Context, org, repo string, public bool) error
	ListRepos(ctx context.Context, org string) ([]string, error)
}

// S3 object key builders — every object is strictly scoped under org/repo.
func ociManifestKey(org, repo, digest string) string {
	return "oci/manifests/" + org + "/" + repo + "/" + digest
}

func ociTagKey(org, repo, tag string) string {
	return "oci/tags/" + org + "/" + repo + "/" + tag
}

func ociTagPrefix(org, repo string) string {
	return "oci/tags/" + org + "/" + repo + "/"
}

func ociBlobKey(org, repo, digest string) string {
	return "oci/blobs/" + org + "/" + repo + "/" + digest
}

func ociMetaKey(org, repo string) string {
	return "oci/meta/" + org + "/" + repo + "/repo.json"
}

// ── Production S3 Store (github.com/hanzos3/go) ─────────────────────────────

// S3OCIOption configures S3OCIStore.
type S3OCIOption func(*S3OCIStore)

// WithOCITempDir overrides the staging directory used for streaming chunked
// blob uploads before digest verification and atomic S3 commit.
func WithOCITempDir(dir string) S3OCIOption {
	return func(s *S3OCIStore) { s.tempDir = dir }
}

// WithOCIRegion sets the region used when auto-creating the backing S3 bucket.
func WithOCIRegion(region string) S3OCIOption {
	return func(s *S3OCIStore) { s.region = region }
}

type s3UploadSession struct {
	mu   sync.Mutex
	org  string
	repo string
	file *os.File
	path string
	hash hash.Hash
	size int64
}

type ociRepoMeta struct {
	Public bool `json:"public"`
}

// S3OCIStore stores OCI manifests, tag pointers, blobs, and repository
// visibility metadata in Hanzo S3 via github.com/hanzos3/go. When the host
// links internal/driver/s3, github.com/hanzos3/go's DefaultTransport routes
// internal Hanzo S3 endpoints directly onto Pure-PQ ZAP with zero HTTP hops.
type S3OCIStore struct {
	client  *hs3.Client
	bucket  string
	region  string
	tempDir string

	bucketMu    sync.Mutex
	bucketReady bool

	uploadsMu sync.Mutex
	uploads   map[string]*s3UploadSession
}

// NewS3OCIStore constructs an S3-backed OCIStore from an existing hanzos3 client.
func NewS3OCIStore(client *hs3.Client, bucket string, opts ...S3OCIOption) (*S3OCIStore, error) {
	if client == nil {
		return nil, errors.New("oci: nil S3 client")
	}
	if strings.TrimSpace(bucket) == "" {
		bucket = ociDefaultS3Bucket
	}
	s := &S3OCIStore{
		client:  client,
		bucket:  bucket,
		region:  ociDefaultS3Region,
		uploads: make(map[string]*s3UploadSession),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// NewS3OCIStoreFromEnv builds a production S3OCIStore from the standard Hanzo
// S3 environment variables (S3_ADMIN_ENDPOINT / S3_ENDPOINT, S3_ADMIN_ACCESS_KEY,
// S3_ADMIN_SECRET_KEY, S3_REGION, S3_SECURE, OCI_S3_BUCKET).
func NewS3OCIStoreFromEnv() (*S3OCIStore, error) {
	ak := env.Or("S3_ADMIN_ACCESS_KEY", "")
	sk := env.Or("S3_ADMIN_SECRET_KEY", "")
	if ak == "" || sk == "" {
		return nil, errors.New("oci: S3_ADMIN_ACCESS_KEY and S3_ADMIN_SECRET_KEY are required")
	}
	ep := strings.TrimSpace(env.First("OCI_S3_ENDPOINT", "S3_ADMIN_ENDPOINT", "S3_ENDPOINT"))
	if ep == "" {
		ep = ociDefaultS3Endpoint
	}
	secure := env.Bool("S3_SECURE", false)
	if strings.HasPrefix(strings.ToLower(ep), "https://") {
		secure = true
	} else if strings.HasPrefix(strings.ToLower(ep), "http://") {
		secure = false
	}
	ep = strings.TrimRight(strings.TrimPrefix(strings.TrimPrefix(ep, "https://"), "http://"), "/")
	region := env.Or("S3_REGION", ociDefaultS3Region)
	bucket := env.Or("OCI_S3_BUCKET", ociDefaultS3Bucket)

	cli, err := hs3.New(ep, &hs3.Options{
		Creds:        credentials.NewStaticV4(ak, sk, ""),
		Secure:       secure,
		Region:       region,
		BucketLookup: hs3.BucketLookupPath,
	})
	if err != nil {
		return nil, fmt.Errorf("oci: init s3 client: %w", err)
	}
	return NewS3OCIStore(cli, bucket, WithOCIRegion(region))
}

// Close cleans up any abandoned staging temp files.
func (s *S3OCIStore) Close() error {
	s.uploadsMu.Lock()
	defer s.uploadsMu.Unlock()
	for id, sess := range s.uploads {
		sess.mu.Lock()
		if sess.file != nil {
			_ = sess.file.Close()
		}
		if sess.path != "" {
			_ = os.Remove(sess.path)
		}
		sess.mu.Unlock()
		delete(s.uploads, id)
	}
	return nil
}

func (s *S3OCIStore) ensureBucket(ctx context.Context) error {
	s.bucketMu.Lock()
	if s.bucketReady {
		s.bucketMu.Unlock()
		return nil
	}
	s.bucketMu.Unlock()

	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("oci: check bucket %s: %w", s.bucket, err)
	}
	if !exists {
		if err := s.client.MakeBucket(ctx, s.bucket, hs3.MakeBucketOptions{Region: s.region}); err != nil {
			if ctx.Err() == nil {
				if ok, e2 := s.client.BucketExists(ctx, s.bucket); e2 == nil && ok {
					exists = true
				}
			}
			if !exists {
				return fmt.Errorf("oci: make bucket %s: %w", s.bucket, err)
			}
		}
	}
	s.bucketMu.Lock()
	s.bucketReady = true
	s.bucketMu.Unlock()
	return nil
}

func isS3NotFound(err error) bool {
	if err == nil {
		return false
	}
	resp := hs3.ToErrorResponse(err)
	return resp.StatusCode == http.StatusNotFound ||
		resp.Code == "NoSuchKey" ||
		resp.Code == "NoSuchBucket" ||
		resp.Code == "NotFound"
}

func (s *S3OCIStore) PutManifest(ctx context.Context, org, repo, digest, contentType string, data []byte) error {
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	if contentType == "" {
		contentType = ociDefaultManifestType
	}
	_, err := s.client.PutObject(ctx, s.bucket, ociManifestKey(org, repo, digest),
		bytes.NewReader(data), int64(len(data)), hs3.PutObjectOptions{ContentType: contentType})
	return err
}

func (s *S3OCIStore) GetManifest(ctx context.Context, org, repo, digest string) (*OCIManifest, error) {
	if err := s.ensureBucket(ctx); err != nil {
		return nil, err
	}
	rc, info, _, err := (hs3.Core{Client: s.client}).GetObject(ctx, s.bucket, ociManifestKey(org, repo, digest), hs3.GetObjectOptions{})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrOCINotFound
		}
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, ociMaxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > ociMaxManifestBytes {
		return nil, errors.New("oci: stored manifest exceeds size limit")
	}
	ct := info.ContentType
	if ct == "" {
		ct = ociDefaultManifestType
	}
	return &OCIManifest{Digest: digest, ContentType: ct, Data: data}, nil
}

func (s *S3OCIStore) StatManifest(ctx context.Context, org, repo, digest string) (*OCIManifestInfo, error) {
	if err := s.ensureBucket(ctx); err != nil {
		return nil, err
	}
	info, err := s.client.StatObject(ctx, s.bucket, ociManifestKey(org, repo, digest), hs3.StatObjectOptions{})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrOCINotFound
		}
		return nil, err
	}
	ct := info.ContentType
	if ct == "" {
		ct = ociDefaultManifestType
	}
	return &OCIManifestInfo{Digest: digest, ContentType: ct, Size: info.Size}, nil
}

func (s *S3OCIStore) DeleteManifest(ctx context.Context, org, repo, digest string) error {
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	key := ociManifestKey(org, repo, digest)
	if _, err := s.client.StatObject(ctx, s.bucket, key, hs3.StatObjectOptions{}); err != nil {
		if isS3NotFound(err) {
			return ErrOCINotFound
		}
		return err
	}
	return s.client.RemoveObject(ctx, s.bucket, key, hs3.RemoveObjectOptions{})
}

func (s *S3OCIStore) PutTag(ctx context.Context, org, repo, tag, digest string) error {
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	raw := []byte(digest)
	_, err := s.client.PutObject(ctx, s.bucket, ociTagKey(org, repo, tag),
		bytes.NewReader(raw), int64(len(raw)), hs3.PutObjectOptions{ContentType: "text/plain; charset=utf-8"})
	return err
}

func (s *S3OCIStore) GetTag(ctx context.Context, org, repo, tag string) (string, error) {
	if err := s.ensureBucket(ctx); err != nil {
		return "", err
	}
	rc, _, _, err := (hs3.Core{Client: s.client}).GetObject(ctx, s.bucket, ociTagKey(org, repo, tag), hs3.GetObjectOptions{})
	if err != nil {
		if isS3NotFound(err) {
			return "", ErrOCINotFound
		}
		return "", err
	}
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(io.LimitReader(rc, 256))
	if err != nil {
		return "", err
	}
	digest := strings.TrimSpace(string(raw))
	if !validOCIDigest(digest) {
		return "", ErrOCINotFound
	}
	return digest, nil
}

func (s *S3OCIStore) DeleteTag(ctx context.Context, org, repo, tag string) error {
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	key := ociTagKey(org, repo, tag)
	if _, err := s.client.StatObject(ctx, s.bucket, key, hs3.StatObjectOptions{}); err != nil {
		if isS3NotFound(err) {
			return ErrOCINotFound
		}
		return err
	}
	return s.client.RemoveObject(ctx, s.bucket, key, hs3.RemoveObjectOptions{})
}

func (s *S3OCIStore) ListTags(ctx context.Context, org, repo string) ([]string, error) {
	if err := s.ensureBucket(ctx); err != nil {
		return nil, err
	}
	prefix := ociTagPrefix(org, repo)
	var tags []string
	for obj := range s.client.ListObjectsIter(ctx, s.bucket, hs3.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			if isS3NotFound(obj.Err) {
				return []string{}, nil
			}
			return nil, obj.Err
		}
		t := strings.TrimPrefix(obj.Key, prefix)
		if t != "" && !strings.Contains(t, "/") {
			tags = append(tags, t)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sort.Strings(tags)
	if tags == nil {
		tags = []string{}
	}
	return tags, nil
}

func (s *S3OCIStore) StatBlob(ctx context.Context, org, repo, digest string) (*OCIBlobInfo, error) {
	if err := s.ensureBucket(ctx); err != nil {
		return nil, err
	}
	info, err := s.client.StatObject(ctx, s.bucket, ociBlobKey(org, repo, digest), hs3.StatObjectOptions{})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrOCINotFound
		}
		return nil, err
	}
	return &OCIBlobInfo{Digest: digest, Size: info.Size}, nil
}

func (s *S3OCIStore) OpenBlob(ctx context.Context, org, repo, digest string) (io.ReadCloser, *OCIBlobInfo, error) {
	if err := s.ensureBucket(ctx); err != nil {
		return nil, nil, err
	}
	rc, info, _, err := (hs3.Core{Client: s.client}).GetObject(ctx, s.bucket, ociBlobKey(org, repo, digest), hs3.GetObjectOptions{})
	if err != nil {
		if isS3NotFound(err) {
			return nil, nil, ErrOCINotFound
		}
		return nil, nil, err
	}
	return rc, &OCIBlobInfo{Digest: digest, Size: info.Size}, nil
}

func (s *S3OCIStore) PutBlob(ctx context.Context, org, repo, digest string, r io.Reader, size int64) error {
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	_, err := s.client.PutObject(ctx, s.bucket, ociBlobKey(org, repo, digest), r, size, hs3.PutObjectOptions{
		ContentType: "application/octet-stream",
		PartSize:    ociMultipartPartSize,
	})
	return err
}

func (s *S3OCIStore) DeleteBlob(ctx context.Context, org, repo, digest string) error {
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	key := ociBlobKey(org, repo, digest)
	if _, err := s.client.StatObject(ctx, s.bucket, key, hs3.StatObjectOptions{}); err != nil {
		if isS3NotFound(err) {
			return ErrOCINotFound
		}
		return err
	}
	return s.client.RemoveObject(ctx, s.bucket, key, hs3.RemoveObjectOptions{})
}

func (s *S3OCIStore) StartUpload(_ context.Context, org, repo string) (string, error) {
	f, err := os.CreateTemp(s.tempDir, "oci-upload-*")
	if err != nil {
		return "", fmt.Errorf("oci: create upload staging file: %w", err)
	}
	id := uuid.NewString()
	sess := &s3UploadSession{
		org:  org,
		repo: repo,
		file: f,
		path: f.Name(),
		hash: sha256.New(),
	}
	s.uploadsMu.Lock()
	s.uploads[id] = sess
	s.uploadsMu.Unlock()
	return id, nil
}

func (s *S3OCIStore) lookupUpload(org, repo, uploadID string) (*s3UploadSession, error) {
	s.uploadsMu.Lock()
	sess, ok := s.uploads[uploadID]
	s.uploadsMu.Unlock()
	if !ok || sess.org != org || sess.repo != repo {
		return nil, ErrOCINotFound
	}
	return sess, nil
}

func (s *S3OCIStore) takeUpload(org, repo, uploadID string) (*s3UploadSession, error) {
	s.uploadsMu.Lock()
	defer s.uploadsMu.Unlock()
	sess, ok := s.uploads[uploadID]
	if !ok || sess.org != org || sess.repo != repo {
		return nil, ErrOCINotFound
	}
	delete(s.uploads, uploadID)
	return sess, nil
}

func (s *S3OCIStore) UploadOffset(_ context.Context, org, repo, uploadID string) (int64, error) {
	sess, err := s.lookupUpload(org, repo, uploadID)
	if err != nil {
		return 0, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.size, nil
}

func (s *S3OCIStore) AppendUpload(_ context.Context, org, repo, uploadID string, offset int64, r io.Reader) (int64, error) {
	sess, err := s.lookupUpload(org, repo, uploadID)
	if err != nil {
		return 0, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if offset >= 0 && offset != sess.size {
		return sess.size, ErrOCIRangeInvalid
	}
	if r != nil {
		n, err := io.Copy(io.MultiWriter(sess.file, sess.hash), r)
		sess.size += n
		if err != nil {
			return sess.size, err
		}
	}
	return sess.size, nil
}

func (s *S3OCIStore) CommitUpload(ctx context.Context, org, repo, uploadID, expectedDigest string, finalChunk io.Reader) (string, error) {
	sess, err := s.takeUpload(org, repo, uploadID)
	if err != nil {
		return "", err
	}
	sess.mu.Lock()
	defer func() {
		if sess.file != nil {
			_ = sess.file.Close()
		}
		if sess.path != "" {
			_ = os.Remove(sess.path)
		}
		sess.mu.Unlock()
	}()

	if finalChunk != nil {
		n, err := io.Copy(io.MultiWriter(sess.file, sess.hash), finalChunk)
		sess.size += n
		if err != nil {
			return "", err
		}
	}
	actual := "sha256:" + hex.EncodeToString(sess.hash.Sum(nil))
	if actual != expectedDigest {
		return "", ErrOCIDigestMismatch
	}
	if _, err := sess.file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := s.PutBlob(ctx, org, repo, actual, sess.file, sess.size); err != nil {
		return "", err
	}
	return actual, nil
}

func (s *S3OCIStore) CancelUpload(_ context.Context, org, repo, uploadID string) error {
	sess, err := s.takeUpload(org, repo, uploadID)
	if err != nil {
		return err
	}
	sess.mu.Lock()
	if sess.file != nil {
		_ = sess.file.Close()
	}
	if sess.path != "" {
		_ = os.Remove(sess.path)
	}
	sess.mu.Unlock()
	return nil
}

func (s *S3OCIStore) IsPublic(ctx context.Context, org, repo string) (bool, error) {
	if err := s.ensureBucket(ctx); err != nil {
		return false, err
	}
	rc, _, _, err := (hs3.Core{Client: s.client}).GetObject(ctx, s.bucket, ociMetaKey(org, repo), hs3.GetObjectOptions{})
	if err != nil {
		if isS3NotFound(err) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = rc.Close() }()
	var meta ociRepoMeta
	if err := json.NewDecoder(io.LimitReader(rc, 4096)).Decode(&meta); err != nil {
		return false, nil
	}
	return meta.Public, nil
}

func (s *S3OCIStore) SetPublic(ctx context.Context, org, repo string, public bool) error {
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	raw, err := json.Marshal(ociRepoMeta{Public: public})
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, s.bucket, ociMetaKey(org, repo),
		bytes.NewReader(raw), int64(len(raw)), hs3.PutObjectOptions{ContentType: "application/json"})
	return err
}

func (s *S3OCIStore) ListRepos(ctx context.Context, org string) ([]string, error) {
	if err := s.ensureBucket(ctx); err != nil {
		return nil, err
	}
	prefix := "oci/tags/"
	if org != "" {
		prefix = "oci/tags/" + org + "/"
	}
	seen := map[string]struct{}{}
	for obj := range s.client.ListObjectsIter(ctx, s.bucket, hs3.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			if isS3NotFound(obj.Err) {
				return []string{}, nil
			}
			return nil, obj.Err
		}
		rel := strings.TrimPrefix(obj.Key, "oci/tags/")
		if idx := strings.LastIndex(rel, "/"); idx > 0 {
			seen[rel[:idx]] = struct{}{}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repos := make([]string, 0, len(seen))
	for r := range seen {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	return repos, nil
}

// ── Authentication & Scoped OCI JWTs ────────────────────────────────────────

// OCIIdentity represents a verified Hanzo IAM user, service account, or
// workload principal returned by OCIAuthenticator on /v2/token.
type OCIIdentity struct {
	Subject      string
	Org          string
	Orgs         []string
	IsSuperAdmin bool // true iff owner == "admin" (SuperAdmin predicate)
	ReadOnly     bool // when true, push and delete scopes are never minted
}

// HasOrg reports whether the identity belongs to org.
func (id *OCIIdentity) HasOrg(org string) bool {
	if id == nil || org == "" {
		return false
	}
	if id.Org == org {
		return true
	}
	return slices.Contains(id.Orgs, org)
}

// OCIAuthenticator verifies Hanzo IAM bearer/basic/workload credentials
// presented to GET /v2/token (in-process over UDS ZAP or token verifier — zero
// public IAM hairpin).
//
// Return semantics:
//   - (*OCIIdentity, nil): credentials verified.
//   - (nil, nil): no credentials were supplied (anonymous request).
//   - (nil, err): credentials were supplied but invalid/rejected (fail closed).
type OCIAuthenticator interface {
	Authenticate(ctx context.Context, r *http.Request) (*OCIIdentity, error)
}

// OCIAuthenticatorFunc adapts a function to OCIAuthenticator.
type OCIAuthenticatorFunc func(ctx context.Context, r *http.Request) (*OCIIdentity, error)

func (f OCIAuthenticatorFunc) Authenticate(ctx context.Context, r *http.Request) (*OCIIdentity, error) {
	return f(ctx, r)
}

// OCIAccess is one repository or registry grant embedded in a minted OCI JWT
// (matching the Docker/OCI Distribution Token Authentication specification).
type OCIAccess struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// OCIClaims are the JWT claims minted by GET /v2/token and enforced on /v2/*.
type OCIClaims struct {
	jwt.RegisteredClaims
	Org        string      `json:"org,omitempty"`
	Orgs       []string    `json:"orgs,omitempty"`
	SuperAdmin bool        `json:"super_admin,omitempty"`
	Access     []OCIAccess `json:"access,omitempty"`
}

func (c *OCIClaims) hasOrg(org string) bool {
	if c == nil || org == "" {
		return false
	}
	if c.Org == org {
		return true
	}
	return slices.Contains(c.Orgs, org)
}

func (c *OCIClaims) allowsRepo(org, repo, action string) bool {
	if c == nil {
		return false
	}
	target := org + "/" + repo
	for _, a := range c.Access {
		if a.Type == "repository" && a.Name == target {
			if slices.Contains(a.Actions, action) || slices.Contains(a.Actions, "*") {
				return true
			}
		}
	}
	return false
}

func (c *OCIClaims) allowsCatalog() bool {
	if c == nil {
		return false
	}
	for _, a := range c.Access {
		if a.Type == "registry" && a.Name == "catalog" {
			if slices.Contains(a.Actions, "*") || slices.Contains(a.Actions, "pull") {
				return true
			}
		}
	}
	return false
}

// ── OCIServer (Standalone OCI Distribution v2 http.Handler) ─────────────────

// OCIConfig configures an OCIServer.
type OCIConfig struct {
	// Store is the required OCI persistence backend (S3OCIStore in production).
	Store OCIStore
	// Authenticator verifies Hanzo IAM bearer/basic/workload credentials on
	// GET /v2/token. When nil, any presented credential is rejected fail-closed
	// and only explicitly public repository pulls are permitted.
	Authenticator OCIAuthenticator
	// SigningKey is the HMAC-SHA256 secret used to sign and verify short-lived
	// OCI bearer JWTs. When empty, OCI_TOKEN_SECRET is consulted, falling back
	// to a cryptographically random 32-byte process-ephemeral key.
	SigningKey []byte
	// Issuer sets the JWT "iss" claim (default "hanzo-oci").
	Issuer string
	// Service sets the WWW-Authenticate service and JWT "aud" claim
	// (default "container_registry").
	Service string
	// Realm sets the explicit WWW-Authenticate token realm URL. When empty,
	// derived per request as "<scheme>://<host>/v2/token".
	Realm string
	// TokenTTL sets the minted OCI JWT lifetime (default 15 minutes).
	TokenTTL time.Duration
	// PublicRepo optionally overrides repository public-visibility lookup
	// (for example, backed by a hanzoai/orm repository table). Falls back to
	// Store.IsPublic when nil.
	PublicRepo func(ctx context.Context, org, repo string) (bool, error)
	// Now overrides the clock for JWT issuance/expiry in tests.
	Now func() time.Time
}

// OCIServer is a standalone, S3-backed OCI Distribution Specification v2
// http.Handler mountable at /v2/ on oci.hanzo.ai / oci.zt. Keeping it outside
// the /v1/registry zip.Router preserves the 100%-typed control-plane contract.
type OCIServer struct {
	store      OCIStore
	auth       OCIAuthenticator
	signingKey []byte
	issuer     string
	service    string
	realm      string
	tokenTTL   time.Duration
	publicRepo func(ctx context.Context, org, repo string) (bool, error)
	now        func() time.Time
}

// NewOCIServer constructs a standalone OCI Distribution v2 http.Handler.
func NewOCIServer(cfg OCIConfig) (*OCIServer, error) {
	if cfg.Store == nil {
		return nil, errors.New("oci: Store is required")
	}
	key := slices.Clone(cfg.SigningKey)
	if len(key) == 0 {
		if secret := env.Or("OCI_TOKEN_SECRET", ""); secret != "" {
			key = []byte(secret)
		} else {
			key = make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				return nil, fmt.Errorf("oci: generate signing key: %w", err)
			}
		}
	}
	issuer := cfg.Issuer
	if issuer == "" {
		issuer = ociDefaultIssuer
	}
	service := cfg.Service
	if service == "" {
		service = ociDefaultService
	}
	ttl := cfg.TokenTTL
	if ttl <= 0 {
		ttl = ociDefaultTokenTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &OCIServer{
		store:      cfg.Store,
		auth:       cfg.Authenticator,
		signingKey: key,
		issuer:     issuer,
		service:    service,
		realm:      strings.TrimRight(cfg.Realm, "/"),
		tokenTTL:   ttl,
		publicRepo: cfg.PublicRepo,
		now:        nowFn,
	}, nil
}

// ServeHTTP dispatches OCI Distribution Spec v2 endpoints under /v2/*.
func (s *OCIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(ociAPIVersionHeader, ociAPIVersionValue)

	rawPath := r.URL.EscapedPath()
	lowerRaw := strings.ToLower(rawPath)
	if strings.Contains(rawPath, "..") ||
		strings.Contains(rawPath, `\`) ||
		strings.Contains(lowerRaw, "%2f") ||
		strings.Contains(lowerRaw, "%5c") ||
		strings.Contains(lowerRaw, "%00") {
		s.writeError(w, r, http.StatusBadRequest, "NAME_INVALID", "invalid repository path")
		return
	}

	path := r.URL.Path
	switch {
	case path == "/v2" || path == "/v2/":
		s.handleBase(w, r)
		return
	case path == "/v2/token":
		s.handleToken(w, r)
		return
	case path == "/v2/_catalog":
		s.handleCatalog(w, r)
		return
	}

	if !strings.HasPrefix(path, "/v2/") {
		s.writeError(w, r, http.StatusNotFound, "UNSUPPORTED", "not found")
		return
	}
	rest := strings.TrimPrefix(path, "/v2/")

	// 1. Tag listing: /v2/<org>/<repo>/tags/list
	if strings.HasSuffix(rest, "/tags/list") {
		name := strings.TrimSuffix(rest, "/tags/list")
		org, repo, ok := splitOCIRepo(name)
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, "NAME_INVALID", "invalid repository name")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.writeError(w, r, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
			return
		}
		s.handleTagsList(w, r, org, repo)
		return
	}

	// 2. Upload initiation (or single-POST monolithic upload): /v2/<org>/<repo>/blobs/uploads[/]
	if strings.HasSuffix(rest, "/blobs/uploads") || strings.HasSuffix(rest, "/blobs/uploads/") {
		name := strings.TrimSuffix(strings.TrimSuffix(rest, "/"), "/blobs/uploads")
		org, repo, ok := splitOCIRepo(name)
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, "NAME_INVALID", "invalid repository name")
			return
		}
		if r.Method != http.MethodPost {
			s.writeError(w, r, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
			return
		}
		s.handleUploadStart(w, r, org, repo)
		return
	}

	// 3. Manifest operations: /v2/<org>/<repo>/manifests/<ref>
	if idx := strings.LastIndex(rest, "/manifests/"); idx >= 0 {
		ref := rest[idx+len("/manifests/"):]
		if !strings.Contains(ref, "/") {
			name := rest[:idx]
			org, repo, ok := splitOCIRepo(name)
			if !ok {
				s.writeError(w, r, http.StatusBadRequest, "NAME_INVALID", "invalid repository name")
				return
			}
			switch r.Method {
			case http.MethodHead:
				s.handleManifestGet(w, r, org, repo, ref, true)
			case http.MethodGet:
				s.handleManifestGet(w, r, org, repo, ref, false)
			case http.MethodPut:
				s.handleManifestPut(w, r, org, repo, ref)
			case http.MethodDelete:
				s.handleManifestDelete(w, r, org, repo, ref)
			default:
				s.writeError(w, r, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
			}
			return
		}
	}

	// 4. Chunked upload session: /v2/<org>/<repo>/blobs/uploads/<uuid>
	if idx := strings.LastIndex(rest, "/blobs/uploads/"); idx >= 0 {
		name := rest[:idx]
		uploadID := rest[idx+len("/blobs/uploads/"):]
		org, repo, ok := splitOCIRepo(name)
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, "NAME_INVALID", "invalid repository name")
			return
		}
		if !validOCIUUID(uploadID) {
			s.writeError(w, r, http.StatusBadRequest, "BLOB_UPLOAD_INVALID", "invalid upload uuid")
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.handleUploadStatus(w, r, org, repo, uploadID)
		case http.MethodPatch:
			s.handleUploadPatch(w, r, org, repo, uploadID)
		case http.MethodPut:
			s.handleUploadPut(w, r, org, repo, uploadID)
		case http.MethodDelete:
			s.handleUploadDelete(w, r, org, repo, uploadID)
		default:
			s.writeError(w, r, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		}
		return
	}

	// 5. Blob operations: /v2/<org>/<repo>/blobs/<digest>
	if idx := strings.LastIndex(rest, "/blobs/"); idx >= 0 {
		name := rest[:idx]
		digest := rest[idx+len("/blobs/"):]
		org, repo, ok := splitOCIRepo(name)
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, "NAME_INVALID", "invalid repository name")
			return
		}
		if !validOCIDigest(digest) {
			s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "invalid blob digest")
			return
		}
		switch r.Method {
		case http.MethodHead:
			s.handleBlobGet(w, r, org, repo, digest, true)
		case http.MethodGet:
			s.handleBlobGet(w, r, org, repo, digest, false)
		case http.MethodDelete:
			s.handleBlobDelete(w, r, org, repo, digest)
		default:
			s.writeError(w, r, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		}
		return
	}

	s.writeError(w, r, http.StatusNotFound, "UNSUPPORTED", "not found")
}

// ── Base & Token Exchange ───────────────────────────────────────────────────

func (s *OCIServer) handleBase(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.writeError(w, r, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		return
	}
	if _, err := s.parseBearerClaims(r); err != nil {
		s.challenge(w, r, "")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte("{}"))
	}
}

func (s *OCIServer) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		s.writeError(w, r, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		return
	}
	q := r.URL.Query()
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err == nil {
			q = r.Form
		}
	}
	if svc := strings.TrimSpace(q.Get("service")); svc != "" && svc != s.service {
		s.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "unknown token service")
		return
	}

	id, err := s.authenticateCredential(r.Context(), r)
	if err != nil {
		s.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "invalid credentials")
		return
	}

	rawScopes := parseScopeParams(q["scope"])
	if len(rawScopes) == 0 {
		if id == nil {
			s.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
			return
		}
		s.mintAndWriteToken(w, id, nil)
		return
	}

	var granted []OCIAccess
	for _, sc := range rawScopes {
		typ, name, actions, ok := parseOCIScope(sc)
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, "UNSUPPORTED", "malformed scope")
			return
		}
		switch typ {
		case "repository":
			org, repo, ok := splitOCIRepo(name)
			if !ok {
				s.writeError(w, r, http.StatusBadRequest, "NAME_INVALID", "invalid repository in scope")
				return
			}
			var allowedActions []string
			for _, act := range actions {
				switch act {
				case "pull":
					if id != nil && (id.IsSuperAdmin || id.HasOrg(org)) {
						allowedActions = append(allowedActions, "pull")
						continue
					}
					pub, err := s.isPublic(r.Context(), org, repo)
					if err != nil {
						s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "visibility check failed")
						return
					}
					if pub {
						allowedActions = append(allowedActions, "pull")
						continue
					}
					if id == nil {
						s.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
						return
					}
					s.writeError(w, r, http.StatusForbidden, "DENIED", "requested access to the resource is denied")
					return
				case "push", "delete":
					if id == nil {
						s.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
						return
					}
					if id.ReadOnly || (!id.IsSuperAdmin && !id.HasOrg(org)) {
						s.writeError(w, r, http.StatusForbidden, "DENIED", "requested access to the resource is denied")
						return
					}
					allowedActions = append(allowedActions, act)
				default:
					s.writeError(w, r, http.StatusBadRequest, "UNSUPPORTED", "unsupported scope action")
					return
				}
			}
			granted = append(granted, OCIAccess{Type: "repository", Name: org + "/" + repo, Actions: allowedActions})
		case "registry":
			if name != "catalog" {
				s.writeError(w, r, http.StatusBadRequest, "UNSUPPORTED", "unsupported registry scope")
				return
			}
			if id == nil {
				s.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
				return
			}
			granted = append(granted, OCIAccess{Type: "registry", Name: "catalog", Actions: []string{"*"}})
		default:
			s.writeError(w, r, http.StatusBadRequest, "UNSUPPORTED", "unsupported scope type")
			return
		}
	}

	s.mintAndWriteToken(w, id, granted)
}

func (s *OCIServer) authenticateCredential(ctx context.Context, r *http.Request) (*OCIIdentity, error) {
	if s.auth != nil {
		return s.auth.Authenticate(ctx, r)
	}
	// Fail closed when no authenticator is configured: reject any presented
	// Authorization header, treat header-less requests as anonymous.
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return nil, errors.New("oci: no authenticator configured")
	}
	return nil, nil
}

func (s *OCIServer) mintAndWriteToken(w http.ResponseWriter, id *OCIIdentity, access []OCIAccess) {
	now := s.now().UTC()
	sub := "anonymous"
	var org string
	var orgs []string
	var super bool
	if id != nil {
		if id.Subject != "" {
			sub = id.Subject
		}
		org = id.Org
		orgs = slices.Clone(id.Orgs)
		super = id.IsSuperAdmin
	}
	claims := OCIClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.issuer,
			Subject:   sub,
			Audience:  jwt.ClaimStrings{s.service},
			ExpiresAt: jwt.NewNumericDate(now.Add(s.tokenTTL)),
			NotBefore: jwt.NewNumericDate(now.Add(-5 * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
			ID:        uuid.NewString(),
		},
		Org:        org,
		Orgs:       orgs,
		SuperAdmin: super,
		Access:     access,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString(s.signingKey)
	if err != nil {
		s.writeError(w, nil, http.StatusInternalServerError, "UNKNOWN", "token signing failed")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token":        signed,
		"access_token": signed,
		"expires_in":   int(s.tokenTTL.Seconds()),
		"issued_at":    now.Format(time.RFC3339),
	})
}

func parseScopeParams(vals []string) []string {
	var out []string
	for _, v := range vals {
		for _, part := range strings.Fields(v) {
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func parseOCIScope(scope string) (typ, name string, actions []string, ok bool) {
	parts := strings.Split(scope, ":")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", nil, false
	}
	var acts []string
	for _, a := range strings.Split(parts[2], ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			return "", "", nil, false
		}
		if !slices.Contains(acts, a) {
			acts = append(acts, a)
		}
	}
	return parts[0], parts[1], acts, len(acts) > 0
}

// ── Authorization Enforcement ───────────────────────────────────────────────

func (s *OCIServer) parseBearerClaims(r *http.Request) (*OCIClaims, error) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(auth, "Bearer ") {
		return nil, errors.New("oci: missing bearer token")
	}
	raw := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if raw == "" {
		return nil, errors.New("oci: empty bearer token")
	}
	claims := &OCIClaims{}
	tok, err := jwt.ParseWithClaims(
		raw,
		claims,
		func(_ *jwt.Token) (any, error) { return s.signingKey, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(s.issuer),
		jwt.WithAudience(s.service),
		jwt.WithTimeFunc(s.now),
	)
	if err != nil || !tok.Valid {
		return nil, errors.New("oci: invalid bearer token")
	}
	return claims, nil
}

// authorizeRepo verifies that the request is allowed to perform action
// ("pull", "push", or "delete") on <org>/<repo>. Returns true when authorized;
// writes 401/403 and returns false otherwise.
func (s *OCIServer) authorizeRepo(w http.ResponseWriter, r *http.Request, org, repo, action string) bool {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	scope := "repository:" + org + "/" + repo + ":" + action

	if authHeader == "" {
		if action == "pull" {
			pub, err := s.isPublic(r.Context(), org, repo)
			if err == nil && pub {
				return true
			}
		}
		s.challenge(w, r, scope)
		return false
	}

	claims, err := s.parseBearerClaims(r)
	if err != nil {
		s.challenge(w, r, scope)
		return false
	}

	if !claims.allowsRepo(org, repo, action) {
		s.writeError(w, r, http.StatusForbidden, "DENIED", "requested access to the resource is denied")
		return false
	}

	// Defense-in-depth tenant isolation: re-verify org membership (or live
	// public visibility for pull) against the verified token claims.
	if claims.SuperAdmin || claims.hasOrg(org) {
		return true
	}
	if action == "pull" {
		pub, err := s.isPublic(r.Context(), org, repo)
		if err == nil && pub {
			return true
		}
	}
	s.writeError(w, r, http.StatusForbidden, "DENIED", "requested access to the resource is denied")
	return false
}

func (s *OCIServer) isPublic(ctx context.Context, org, repo string) (bool, error) {
	if s.publicRepo != nil {
		return s.publicRepo(ctx, org, repo)
	}
	return s.store.IsPublic(ctx, org, repo)
}

func (s *OCIServer) realmURL(r *http.Request) string {
	if s.realm != "" {
		return s.realm
	}
	scheme := "http"
	host := ociDefaultRealmFallback
	if r != nil {
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		if r.Host != "" {
			host = r.Host
		}
	}
	return scheme + "://" + host + "/v2/token"
}

func (s *OCIServer) challenge(w http.ResponseWriter, r *http.Request, scope string) {
	var hdr string
	if scope != "" {
		hdr = fmt.Sprintf(`Bearer realm=%q,service=%q,scope=%q`, s.realmURL(r), s.service, scope)
	} else {
		hdr = fmt.Sprintf(`Bearer realm=%q,service=%q`, s.realmURL(r), s.service)
	}
	w.Header().Set("WWW-Authenticate", hdr)
	s.writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
}

// ── Manifests ───────────────────────────────────────────────────────────────

func (s *OCIServer) handleManifestGet(w http.ResponseWriter, r *http.Request, org, repo, ref string, headOnly bool) {
	if !s.authorizeRepo(w, r, org, repo, "pull") {
		return
	}
	digest, ok := s.resolveManifestRef(w, r, org, repo, ref)
	if !ok {
		return
	}
	if headOnly {
		info, err := s.store.StatManifest(r.Context(), org, repo, digest)
		if err != nil {
			if errors.Is(err, ErrOCINotFound) {
				s.writeError(w, r, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to stat manifest")
			return
		}
		w.Header().Set("Content-Type", info.ContentType)
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
		w.Header().Set(ociContentDigestHeader, info.Digest)
		w.Header().Set("ETag", `"`+info.Digest+`"`)
		w.WriteHeader(http.StatusOK)
		return
	}

	m, err := s.store.GetManifest(r.Context(), org, repo, digest)
	if err != nil {
		if errors.Is(err, ErrOCINotFound) {
			s.writeError(w, r, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to read manifest")
		return
	}
	w.Header().Set("Content-Type", m.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(m.Data)))
	w.Header().Set(ociContentDigestHeader, m.Digest)
	w.Header().Set("ETag", `"`+m.Digest+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(m.Data)
}

func (s *OCIServer) handleManifestPut(w http.ResponseWriter, r *http.Request, org, repo, ref string) {
	if !s.authorizeRepo(w, r, org, repo, "push") {
		return
	}
	isDigestRef := strings.Contains(ref, ":")
	if isDigestRef {
		if !validOCIDigest(ref) {
			s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "invalid manifest digest")
			return
		}
	} else if !validOCITag(ref) {
		s.writeError(w, r, http.StatusBadRequest, "MANIFEST_INVALID", "invalid manifest tag")
		return
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, ociMaxManifestBytes+1))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "MANIFEST_INVALID", "failed to read manifest body")
		return
	}
	if len(data) == 0 || len(data) > ociMaxManifestBytes {
		s.writeError(w, r, http.StatusBadRequest, "MANIFEST_INVALID", "manifest body empty or exceeds size limit")
		return
	}

	actual := sha256Digest(data)
	if isDigestRef && ref != actual {
		s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "provided digest did not match manifest content")
		return
	}
	if hdrDigest := strings.TrimSpace(r.Header.Get(ociContentDigestHeader)); hdrDigest != "" && hdrDigest != actual {
		s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "Docker-Content-Digest header mismatch")
		return
	}

	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		ct = ociDefaultManifestType
	}
	if err := s.store.PutManifest(r.Context(), org, repo, actual, ct, data); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to store manifest")
		return
	}
	if !isDigestRef {
		if err := s.store.PutTag(r.Context(), org, repo, ref, actual); err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to store tag")
			return
		}
	}

	w.Header().Set("Location", "/v2/"+org+"/"+repo+"/manifests/"+actual)
	w.Header().Set(ociContentDigestHeader, actual)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

func (s *OCIServer) handleManifestDelete(w http.ResponseWriter, r *http.Request, org, repo, ref string) {
	if !s.authorizeRepo(w, r, org, repo, "push") {
		return
	}
	if strings.Contains(ref, ":") {
		if !validOCIDigest(ref) {
			s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "invalid manifest digest")
			return
		}
		if err := s.store.DeleteManifest(r.Context(), org, repo, ref); err != nil {
			if errors.Is(err, ErrOCINotFound) {
				s.writeError(w, r, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to delete manifest")
			return
		}
	} else {
		if !validOCITag(ref) {
			s.writeError(w, r, http.StatusBadRequest, "MANIFEST_INVALID", "invalid tag")
			return
		}
		if err := s.store.DeleteTag(r.Context(), org, repo, ref); err != nil {
			if errors.Is(err, ErrOCINotFound) {
				s.writeError(w, r, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to delete tag")
			return
		}
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *OCIServer) resolveManifestRef(w http.ResponseWriter, r *http.Request, org, repo, ref string) (string, bool) {
	if strings.Contains(ref, ":") {
		if !validOCIDigest(ref) {
			s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "invalid manifest digest")
			return "", false
		}
		return ref, true
	}
	if !validOCITag(ref) {
		s.writeError(w, r, http.StatusBadRequest, "MANIFEST_INVALID", "invalid tag")
		return "", false
	}
	digest, err := s.store.GetTag(r.Context(), org, repo, ref)
	if err != nil {
		if errors.Is(err, ErrOCINotFound) {
			s.writeError(w, r, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
			return "", false
		}
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to resolve tag")
		return "", false
	}
	return digest, true
}

// ── Blobs & Streaming Uploads ───────────────────────────────────────────────

func (s *OCIServer) handleBlobGet(w http.ResponseWriter, r *http.Request, org, repo, digest string, headOnly bool) {
	if !s.authorizeRepo(w, r, org, repo, "pull") {
		return
	}
	if headOnly {
		info, err := s.store.StatBlob(r.Context(), org, repo, digest)
		if err != nil {
			if errors.Is(err, ErrOCINotFound) {
				s.writeError(w, r, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to stat blob")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
		w.Header().Set(ociContentDigestHeader, info.Digest)
		w.Header().Set("ETag", `"`+info.Digest+`"`)
		w.WriteHeader(http.StatusOK)
		return
	}

	rc, info, err := s.store.OpenBlob(r.Context(), org, repo, digest)
	if err != nil {
		if errors.Is(err, ErrOCINotFound) {
			s.writeError(w, r, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to open blob")
		return
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.Header().Set(ociContentDigestHeader, info.Digest)
	w.Header().Set("ETag", `"`+info.Digest+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *OCIServer) handleBlobDelete(w http.ResponseWriter, r *http.Request, org, repo, digest string) {
	if !s.authorizeRepo(w, r, org, repo, "push") {
		return
	}
	if err := s.store.DeleteBlob(r.Context(), org, repo, digest); err != nil {
		if errors.Is(err, ErrOCINotFound) {
			s.writeError(w, r, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to delete blob")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *OCIServer) handleUploadStart(w http.ResponseWriter, r *http.Request, org, repo string) {
	if !s.authorizeRepo(w, r, org, repo, "push") {
		return
	}
	// Monolithic single-POST upload when ?digest=sha256:... is supplied.
	if digest := strings.TrimSpace(r.URL.Query().Get("digest")); digest != "" {
		if !validOCIDigest(digest) {
			s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "invalid blob digest")
			return
		}
		uploadID, err := s.store.StartUpload(r.Context(), org, repo)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to start upload")
			return
		}
		committed, err := s.store.CommitUpload(r.Context(), org, repo, uploadID, digest, r.Body)
		if err != nil {
			if errors.Is(err, ErrOCIDigestMismatch) {
				s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "provided digest did not match uploaded content")
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to commit blob")
			return
		}
		w.Header().Set("Location", "/v2/"+org+"/"+repo+"/blobs/"+committed)
		w.Header().Set(ociContentDigestHeader, committed)
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusCreated)
		return
	}

	uploadID, err := s.store.StartUpload(r.Context(), org, repo)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to start upload")
		return
	}
	w.Header().Set("Location", "/v2/"+org+"/"+repo+"/blobs/uploads/"+uploadID)
	w.Header().Set(ociUploadUUIDHeader, uploadID)
	w.Header().Set("Range", "0-0")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusAccepted)
}

func (s *OCIServer) handleUploadStatus(w http.ResponseWriter, r *http.Request, org, repo, uploadID string) {
	if !s.authorizeRepo(w, r, org, repo, "push") {
		return
	}
	size, err := s.store.UploadOffset(r.Context(), org, repo, uploadID)
	if err != nil {
		if errors.Is(err, ErrOCINotFound) {
			s.writeError(w, r, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown to registry")
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to check upload status")
		return
	}
	w.Header().Set("Location", "/v2/"+org+"/"+repo+"/blobs/uploads/"+uploadID)
	w.Header().Set(ociUploadUUIDHeader, uploadID)
	w.Header().Set("Range", formatUploadRange(size))
	w.WriteHeader(http.StatusNoContent)
}

func (s *OCIServer) handleUploadPatch(w http.ResponseWriter, r *http.Request, org, repo, uploadID string) {
	if !s.authorizeRepo(w, r, org, repo, "push") {
		return
	}
	offset := int64(-1)
	if cr := strings.TrimSpace(r.Header.Get("Content-Range")); cr != "" {
		start, end, ok := parseContentRange(cr)
		if !ok || end < start {
			s.writeError(w, r, http.StatusRequestedRangeNotSatisfiable, "RANGE_INVALID", "invalid Content-Range header")
			return
		}
		offset = start
	}
	newSize, err := s.store.AppendUpload(r.Context(), org, repo, uploadID, offset, r.Body)
	if err != nil {
		switch {
		case errors.Is(err, ErrOCINotFound):
			s.writeError(w, r, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown to registry")
		case errors.Is(err, ErrOCIRangeInvalid):
			s.writeError(w, r, http.StatusRequestedRangeNotSatisfiable, "RANGE_INVALID", "upload offset mismatch")
		default:
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to append upload chunk")
		}
		return
	}
	w.Header().Set("Location", "/v2/"+org+"/"+repo+"/blobs/uploads/"+uploadID)
	w.Header().Set(ociUploadUUIDHeader, uploadID)
	w.Header().Set("Range", formatUploadRange(newSize))
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusAccepted)
}

func (s *OCIServer) handleUploadPut(w http.ResponseWriter, r *http.Request, org, repo, uploadID string) {
	if !s.authorizeRepo(w, r, org, repo, "push") {
		return
	}
	digest := strings.TrimSpace(r.URL.Query().Get("digest"))
	if !validOCIDigest(digest) {
		s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "missing or invalid digest query parameter")
		return
	}
	committed, err := s.store.CommitUpload(r.Context(), org, repo, uploadID, digest, r.Body)
	if err != nil {
		switch {
		case errors.Is(err, ErrOCINotFound):
			s.writeError(w, r, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown to registry")
		case errors.Is(err, ErrOCIDigestMismatch):
			s.writeError(w, r, http.StatusBadRequest, "DIGEST_INVALID", "provided digest did not match uploaded content")
		default:
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to commit upload")
		}
		return
	}
	w.Header().Set("Location", "/v2/"+org+"/"+repo+"/blobs/"+committed)
	w.Header().Set(ociContentDigestHeader, committed)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

func (s *OCIServer) handleUploadDelete(w http.ResponseWriter, r *http.Request, org, repo, uploadID string) {
	if !s.authorizeRepo(w, r, org, repo, "push") {
		return
	}
	if err := s.store.CancelUpload(r.Context(), org, repo, uploadID); err != nil {
		if errors.Is(err, ErrOCINotFound) {
			s.writeError(w, r, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown to registry")
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to cancel upload")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Tags & Catalog ──────────────────────────────────────────────────────────

func (s *OCIServer) handleTagsList(w http.ResponseWriter, r *http.Request, org, repo string) {
	if !s.authorizeRepo(w, r, org, repo, "pull") {
		return
	}
	tags, err := s.store.ListTags(r.Context(), org, repo)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to list tags")
		return
	}
	if tags == nil {
		tags = []string{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name": org + "/" + repo,
			"tags": tags,
		})
	}
}

func (s *OCIServer) handleCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		return
	}
	claims, err := s.parseBearerClaims(r)
	if err != nil {
		s.challenge(w, r, "registry:catalog:*")
		return
	}
	if !claims.allowsCatalog() {
		s.writeError(w, r, http.StatusForbidden, "DENIED", "catalog access denied")
		return
	}

	var repos []string
	if claims.SuperAdmin {
		repos, err = s.store.ListRepos(r.Context(), "")
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to list catalog")
			return
		}
	} else {
		seen := map[string]struct{}{}
		orgs := append([]string{}, claims.Orgs...)
		if claims.Org != "" && !slices.Contains(orgs, claims.Org) {
			orgs = append(orgs, claims.Org)
		}
		for _, org := range orgs {
			list, listErr := s.store.ListRepos(r.Context(), org)
			if listErr != nil {
				s.writeError(w, r, http.StatusInternalServerError, "UNKNOWN", "failed to list catalog")
				return
			}
			for _, repo := range list {
				seen[repo] = struct{}{}
			}
		}
		repos = make([]string, 0, len(seen))
		for repo := range seen {
			repos = append(repos, repo)
		}
		sort.Strings(repos)
	}
	if repos == nil {
		repos = []string{}
	}

	// Optional OCI pagination: ?last=<repo>&n=<limit>
	if last := r.URL.Query().Get("last"); last != "" {
		idx := sort.SearchStrings(repos, last)
		if idx < len(repos) && repos[idx] == last {
			idx++
		}
		repos = repos[idx:]
	}
	if nStr := r.URL.Query().Get("n"); nStr != "" {
		if n, err := strconv.Atoi(nStr); err == nil && n > 0 && n < len(repos) {
			nextLast := repos[n-1]
			repos = repos[:n]
			link := fmt.Sprintf(`</v2/_catalog?last=%s&n=%d>; rel="next"`, url.QueryEscape(nextLast), n)
			w.Header().Set("Link", link)
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"repositories": repos})
}

// ── Helpers ─────────────────────────────────────────────────────────────────

func formatUploadRange(size int64) string {
	if size <= 0 {
		return "0-0"
	}
	return fmt.Sprintf("0-%d", size-1)
}

func parseContentRange(h string) (start, end int64, ok bool) {
	h = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(h), "bytes "))
	a, b, found := strings.Cut(h, "-")
	if !found {
		return 0, 0, false
	}
	s, err1 := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	e, err2 := strconv.ParseInt(strings.TrimSpace(b), 10, 64)
	if err1 != nil || err2 != nil || s < 0 || e < s {
		return 0, 0, false
	}
	return s, e, true
}

type ociErrorEntry struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (s *OCIServer) writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	w.Header().Set(ociAPIVersionHeader, ociAPIVersionValue)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if r != nil && r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"errors": []ociErrorEntry{{Code: code, Message: msg}},
	})
}
