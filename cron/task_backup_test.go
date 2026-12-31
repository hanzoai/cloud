// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"iter"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	kvdriver "hanzo.ai/cloud/internal/driver/kv/zapclient"
	"hanzo.ai/cloud/sdk/object"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	luxlog "lux.network/log"
	"zap-proto.io/go/transport"
)

// corruptingStore wraps a real object.Store and tampers with readback bytes
// to prove putBytesVerified detects corruption and deletes the bad object.
type corruptingStore struct {
	object.Store
}

func (c corruptingStore) Open(ctx context.Context, bucket, key string, o object.Get) (*object.Body, error) {
	b, err := c.Store.Open(ctx, bucket, key, o)
	if err != nil {
		return nil, err
	}
	raw, _ := io.ReadAll(b)
	_ = b.Close()
	if len(raw) > 0 {
		raw[0] ^= 0xff
	}
	return &object.Body{ReadCloser: io.NopCloser(bytes.NewReader(raw)), Info: b.Info}, nil
}

func TestPutBytesVerifiedDetectsCorruption(t *testing.T) {
	mem := &object.Local{Dir: t.TempDir()}
	cs := corruptingStore{Store: mem}
	_, _, err := putBytesVerified(context.Background(), cs, "bkt", "obj.bin", []byte("hello-backup"), "application/octet-stream")
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	// Corrupt object must have been removed.
	if _, statErr := mem.Stat(context.Background(), "bkt", "obj.bin"); statErr == nil {
		t.Fatal("corrupt object was not deleted after readback mismatch")
	}
}

func TestSQLBackupInProcess(t *testing.T) {
	store := &object.Local{Dir: t.TempDir()}
	oldStore, oldSnap := openBackupStore, sqlSnapshotFn
	openBackupStore = func() (object.Store, error) { return store, nil }
	sqlSnapshotFn = func(_ context.Context, _ sqlBackupParams, stamp string) (*sqlBackupManifest, error) {
		return &sqlBackupManifest{
			Kind:             "sql-checkpoint",
			Stamp:            stamp,
			At:               "2026-12-22T07:00:00Z",
			SystemIdentifier: "7720487318168700346",
			CurrentLSN:       "42/ABCD0000",
			SwitchedWAL:      "0000000100000042000000AB",
			WALPrefix:        "wal-pg19",
			TotalBytes:       96000000000,
			Databases:        []sqlDBInventory{{Name: "cloud", Bytes: 69000000000}, {Name: "hanzo", Bytes: 14000000000}},
		}, nil
	}
	t.Cleanup(func() { openBackupStore, sqlSnapshotFn = oldStore, oldSnap })

	summary, err := runSQLBackup(context.Background(), nil)
	if err != nil {
		t.Fatalf("runSQLBackup: %v", err)
	}
	if !strings.Contains(summary, "sql-backup ok:") {
		t.Fatalf("summary = %q", summary)
	}
	st := readStoredStatusFromS3(context.Background(), "sql-backup")
	if st == nil || st.SHA256 == "" || st.Bytes <= 0 {
		t.Fatalf("stored status = %+v", st)
	}
	if parseArchivePrefix("/bin/wal-archive --bucket s3 --prefix wal-pg19/ --status s") != "wal-pg19" {
		t.Fatal("parseArchivePrefix failed")
	}
	if !isValidWALSegment("0000000100000042000000AB") || isValidWALSegment("short") {
		t.Fatal("isValidWALSegment failed")
	}
}

func TestKVBackupInProcess(t *testing.T) {
	store := &object.Local{Dir: t.TempDir()}
	oldStore, oldDump := openBackupStore, kvDumpFn
	openBackupStore = func() (object.Store, error) { return store, nil }
	kvDumpFn = func(_ context.Context, _ kvBackupParams, stamp, dstPath string) (int, error) {
		f, err := os.Create(dstPath)
		if err != nil {
			return 0, err
		}
		gz := gzip.NewWriter(f)
		enc := json.NewEncoder(gz)
		_ = enc.Encode(kvDumpHeader{Format: "hanzo-kv-dump-v1", Stamp: stamp, DBSize: 2, Version: 1})
		_ = enc.Encode(kvDumpRecord{Key: "session:1", PTTLMS: 60000, Dump: "AAAA"})
		_ = enc.Encode(kvDumpRecord{Key: "session:2", PTTLMS: 0, Dump: "BBBB"})
		_ = gz.Close()
		_ = f.Close()
		return 2, nil
	}
	t.Cleanup(func() { openBackupStore, kvDumpFn = oldStore, oldDump })

	summary, err := runKVBackup(context.Background(), nil)
	if err != nil {
		t.Fatalf("runKVBackup: %v", err)
	}
	if !strings.Contains(summary, "2 keys") {
		t.Fatalf("summary = %q", summary)
	}
	st := readStoredStatusFromS3(context.Background(), "kv-backup")
	if st == nil || st.SHA256 == "" || st.Bytes <= 0 {
		t.Fatalf("stored status = %+v", st)
	}
	for _, raw := range []string{"kv://user:pass@kv-ha:6381/0", "redis://user:pass@kv-ha:6381/0"} {
		opt, err := parseBackupKVURL(raw)
		if err != nil {
			t.Fatalf("parseBackupKVURL(%q): %v", raw, err)
		}
		if opt.Addr != "kv-ha:6381" {
			t.Fatalf("parseBackupKVURL(%q) Addr = %q, want kv-ha:6381", raw, opt.Addr)
		}
	}
	for _, tc := range []struct {
		raw      string
		wantAddr string
		wantZT   bool
	}{
		{"zap+pq://127.0.0.1:9182/0", "127.0.0.1:9182", false},
		{"zap+purepq://hanzod.zt:9182/0", "hanzod.zt:9182", true},
		{"zap://hanzod.zt:9182/0", "hanzod.zt:9182", true},
	} {
		norm, isZT := normalizeBackupKVURL(tc.raw)
		if norm != tc.raw || isZT != tc.wantZT {
			t.Fatalf("normalizeBackupKVURL(%q) = (%q, zt=%v), want (%q, zt=%v)", tc.raw, norm, isZT, tc.raw, tc.wantZT)
		}
		eff, ok := kvdriver.ResolveEndpoint(tc.raw)
		if !ok || eff != tc.raw {
			t.Fatalf("ResolveEndpoint(%q) = (%q, %v), want (%q, true)", tc.raw, eff, ok, tc.raw)
		}
		opts, err := kvdriver.ParseZAPURL(eff)
		if err != nil {
			t.Fatalf("ParseZAPURL(%q): %v", eff, err)
		}
		if opts.Addr != tc.wantAddr || opts.DB != 0 {
			t.Fatalf("ParseZAPURL(%q) = (addr=%q, db=%d), want (%q, 0)", eff, opts.Addr, opts.DB, tc.wantAddr)
		}
	}
}

func TestDatastoreBackupVerifyAndFreshFull(t *testing.T) {
	store := &object.Local{Dir: t.TempDir()}
	oldStore, oldQuery, oldReady, oldAK, oldSK := openBackupStore, dsQueryFn, dsReadyFn, dsBackupS3AK, dsBackupS3SK
	openBackupStore = func() (object.Store, error) { return store, nil }
	dsReadyFn = func() bool { return true }
	dsBackupS3AK = func() string { return "ak" }
	dsBackupS3SK = func() string { return "sk" }

	// Build a real valid tar archive that the mocked BACKUP TO S3 writes into store.
	makeTar := func() []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		payload := []byte("clickhouse-metadata-table")
		_ = tw.WriteHeader(&tar.Header{Name: "metadata/hanzo/events.sql", Mode: 0o644, Size: int64(len(payload))})
		_, _ = tw.Write(payload)
		_ = tw.Close()
		return buf.Bytes()
	}

	var backupCalls int
	dsQueryFn = func(ctx context.Context, query string, _ ...any) ([]map[string]any, error) {
		if strings.Contains(query, "system.databases") {
			return []map[string]any{{"name": "hanzo"}, {"name": "event"}}, nil
		}
		if strings.HasPrefix(query, "BACKUP ") {
			backupCalls++
			// Extract full-<stamp>.tar name from S3 URL in SQL statement.
			idx := strings.Index(query, "chain/full-")
			end := strings.Index(query[idx:], ".tar'")
			key := query[idx : idx+end+4]
			tarData := makeTar()
			_, err := store.Put(ctx, "hanzo-datastore-backups", key, bytes.NewReader(tarData), int64(len(tarData)), object.Put{})
			if err != nil {
				return nil, err
			}
			return []map[string]any{{"status": "BACKUP_CREATED"}}, nil
		}
		return nil, nil
	}
	t.Cleanup(func() {
		openBackupStore, dsQueryFn, dsReadyFn, dsBackupS3AK, dsBackupS3SK = oldStore, oldQuery, oldReady, oldAK, oldSK
	})

	// First run: takes a fresh full + verifies tar end to end.
	summary1, err := runDatastoreBackup(context.Background(), nil)
	if err != nil {
		t.Fatalf("first runDatastoreBackup: %v", err)
	}
	if backupCalls != 1 || !strings.Contains(summary1, "1 members") {
		t.Fatalf("backupCalls=%d summary=%q", backupCalls, summary1)
	}

	// Second run inside 24h: verify-only (no duplicate BACKUP TO S3).
	summary2, err := runDatastoreBackup(context.Background(), nil)
	if err != nil {
		t.Fatalf("second runDatastoreBackup: %v", err)
	}
	if backupCalls != 1 || !strings.Contains(summary2, "1 members") {
		t.Fatalf("expected verify-only second run, backupCalls=%d summary=%q", backupCalls, summary2)
	}

	// A run cut short before its marker: the next one checks and marks that full.
	marks := func() (keys []string) {
		for info, err := range store.List(context.Background(), "hanzo-datastore-backups", object.List{Prefix: "chain/full-"}) {
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(info.Key, ".tar.ok") {
				keys = append(keys, info.Key)
			}
		}
		return keys
	}
	marked := marks()
	if len(marked) != 1 {
		t.Fatalf("markers = %v, want one", marked)
	}
	if err := store.Remove(context.Background(), "hanzo-datastore-backups", marked[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := runDatastoreBackup(context.Background(), nil); err != nil {
		t.Fatalf("run after a cut-short one: %v", err)
	}
	if again := marks(); backupCalls != 1 || len(again) != 1 || again[0] != marked[0] {
		t.Fatalf("backupCalls=%d markers=%v, want the same full marked and no second BACKUP", backupCalls, again)
	}

	// Corrupt tar test on verifyTarStream.
	if _, _, _, _, err := verifyTarStream(bytes.NewReader([]byte("not-a-tar")), 9); err == nil {
		t.Fatal("expected error for corrupt tar stream")
	}
}

func TestBaseBackupInProcess(t *testing.T) {
	store := &object.Local{Dir: t.TempDir()}
	oldStore, oldSchemas := openBackupStore, baseSchemasFn
	openBackupStore = func() (object.Store, error) { return store, nil }
	baseSchemasFn = func(_ context.Context, _ string) ([]baseSchemaSummary, error) {
		return []baseSchemaSummary{{Schema: "base_hanzo", Tables: []string{"_collections", "posts"}, Bytes: 8192}}, nil
	}
	t.Cleanup(func() { openBackupStore, baseSchemasFn = oldStore, oldSchemas })

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "app.json"), []byte(`{"ok":true}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "ignore.db-wal"), []byte("wal"), 0o644)

	params, _ := json.Marshal(baseBackupParams{DSN: "postgres://mock", DataDir: dir})
	summary, err := runBaseBackup(context.Background(), params)
	if err != nil {
		t.Fatalf("runBaseBackup: %v", err)
	}
	if !strings.Contains(summary, "1 schemas, 1 files") {
		t.Fatalf("summary = %q", summary)
	}
	st := readStoredStatusFromS3(context.Background(), "base-backup")
	if st == nil || st.SHA256 == "" || st.Bytes <= 0 {
		t.Fatalf("stored status = %+v", st)
	}
}

func TestS3BackupInProcess(t *testing.T) {
	store := &object.Local{Dir: t.TempDir()}
	oldStore, oldArchive := openBackupStore, openArchiveStore
	openBackupStore = func() (object.Store, error) { return store, nil }
	openArchiveStore = func(string) (object.Store, error) { return nil, nil }
	t.Cleanup(func() { openBackupStore, openArchiveStore = oldStore, oldArchive })

	ctx := context.Background()
	_ = store.Ensure(ctx, "uploads")
	_, _ = store.Put(ctx, "uploads", "blobs/abc", strings.NewReader("payload-123"), 11, object.Put{})
	_, _ = store.Put(ctx, "uploads", ".uploads/tmp", strings.NewReader("skip-me"), 7, object.Put{})
	_ = store.Ensure(ctx, "git")
	_, _ = store.Put(ctx, "git", "objects/pack", strings.NewReader("owned-by-git-backup"), 19, object.Put{})
	_ = store.Ensure(ctx, "buildcache")
	_, _ = store.Put(ctx, "buildcache", "layer", strings.NewReader("cache"), 5, object.Put{})

	summary, err := runS3Backup(ctx, nil)
	if err != nil {
		t.Fatalf("runS3Backup: %v", err)
	}
	if !strings.Contains(summary, "1 buckets, 1 objects") {
		t.Fatalf("summary = %q (should include git/blobs/abc, skip buildcache and .uploads)", summary)
	}
	st := readStoredStatusFromS3(ctx, "s3-backup")
	if st == nil || st.Bytes != 11 || st.SHA256 == "" || !strings.Contains(st.Note, "inventory only") {
		t.Fatalf("stored status = %+v", st)
	}
}

func TestGitStandbySyncGitBackupAndSyntheticQualify(t *testing.T) {
	store := &object.Local{Dir: t.TempDir()}
	oldStore := openBackupStore
	openBackupStore = func() (object.Store, error) { return store, nil }
	t.Cleanup(func() { openBackupStore = oldStore })

	ctx := context.Background()
	_ = store.Ensure(ctx, "git")
	_, _ = store.Put(ctx, "git", "packages/img", strings.NewReader("oci-layer"), 9, object.Put{})

	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/version" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"version":"1.28.8"}`))
	}))
	defer forgeSrv.Close()

	cs := fake.NewClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "cloud-0", Namespace: "hanzo", Labels: map[string]string{"app": "cloud"}},
			Spec:       corev1.PodSpec{NodeName: "node-a"},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "ssh-worker-abc", Namespace: "hanzo-ci", Labels: map[string]string{"app": "ssh-worker"}},
			Spec:       corev1.PodSpec{NodeName: "node-b"},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		},
	)
	setWiring(&fakeKube{cs: cs}, luxlog.NewNoOpLogger(), quick)

	params, _ := json.Marshal(gitStandbyParams{FactoryURL: forgeSrv.URL})
	syncSummary, err := runGitStandbySync(ctx, params)
	if err != nil {
		t.Fatalf("runGitStandbySync: %v", err)
	}
	if !strings.Contains(syncSummary, "writer=node-a standby=1") || !strings.Contains(syncSummary, "factory=1.28.8") {
		t.Fatalf("syncSummary = %q", syncSummary)
	}

	bkSummary, err := runGitBackup(ctx, params)
	if err != nil {
		t.Fatalf("runGitBackup: %v", err)
	}
	if !strings.Contains(bkSummary, "1 objects") {
		t.Fatalf("bkSummary = %q", bkSummary)
	}

	// Synthetic qualify against local httptest server.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer okSrv.Close()
	qParams, _ := json.Marshal(qualifyParams{
		Targets: []qualifyTarget{{Name: "api_health", URL: okSrv.URL, ExpectJSONStatus: "ok"}},
	})
	qSummary, err := runSyntheticQualify(ctx, qParams)
	if err != nil {
		t.Fatalf("runSyntheticQualify: %v", err)
	}
	if !strings.Contains(qSummary, "1/1 endpoints green") {
		t.Fatalf("qSummary = %q", qSummary)
	}
	// Verify SHA-256 sidecar written alongside qualify/latest.json.
	body, err := store.Open(ctx, defaultBackupStatusBucket, "qualify/latest.json", object.Get{})
	if err != nil {
		t.Fatalf("open qualify/latest.json: %v", err)
	}
	raw, _ := io.ReadAll(body)
	_ = body.Close()
	sum := sha256.Sum256(raw)
	scBody, err := store.Open(ctx, defaultBackupStatusBucket, "qualify/latest.json.sha256", object.Get{})
	if err != nil {
		t.Fatalf("open qualify/latest.json.sha256: %v", err)
	}
	scRaw, _ := io.ReadAll(scBody)
	_ = scBody.Close()
	if !strings.HasPrefix(string(scRaw), hex.EncodeToString(sum[:])) {
		t.Fatalf("sidecar sha mismatch: %q", string(scRaw))
	}
}

type archiveStatError struct{ object.Store }

func (archiveStatError) Stat(context.Context, string, string) (object.Info, error) {
	return object.Info{}, context.DeadlineExceeded
}

func TestS3BackupReplacement(t *testing.T) {
	ctx := t.Context()
	src, dst := &object.Local{Dir: t.TempDir()}, &object.Local{Dir: t.TempDir()}
	if err := src.Ensure(ctx, "uploads"); err != nil {
		t.Fatal(err)
	}
	if err := dst.Ensure(ctx, "archive"); err != nil {
		t.Fatal(err)
	}
	put := func(content string) object.Info {
		t.Helper()
		info, err := src.Put(ctx, "uploads", "doc", strings.NewReader(content), int64(len(content)), object.Put{
			ContentType: "text/plain", CacheControl: "no-cache", Meta: map[string]string{"type": "doc"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	check := func(want string) {
		t.Helper()
		body, err := dst.Open(ctx, "archive", "uploads/doc", object.Get{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil || string(got) != want || body.Info.Meta["type"] != "doc" || body.Info.ContentType != "text/plain" || body.Info.CacheControl != "no-cache" {
			t.Fatalf("mirror = %q, %+v, %v", got, body.Info, err)
		}
		for entry, err := range dst.List(ctx, "archive", object.List{Prefix: ".uploads/"}) {
			t.Fatalf("staged object left behind: %q, %v", entry.Key, err)
		}
	}
	mirror := func(store object.Store, info object.Info) (bool, error) {
		return syncArchiveObject(ctx, src, store, "uploads", "archive", info)
	}

	old := put("before")
	if copied, err := mirror(dst, old); err != nil || !copied {
		t.Fatalf("initial copy = %v, %v", copied, err)
	}
	check("before")
	if copied, err := mirror(dst, old); err != nil || copied {
		t.Fatalf("unchanged copy = %v, %v", copied, err)
	}
	next := put("second")
	if _, err := mirror(archiveStatError{dst}, next); err == nil || !strings.Contains(err.Error(), "archive stat") {
		t.Fatalf("transient stat failure: %v", err)
	}
	if _, err := mirror(corruptingStore{dst}, next); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("corrupt readback: %v", err)
	}
	check("before")
	if copied, err := mirror(dst, next); err != nil || !copied {
		t.Fatalf("same-size replacement = %v, %v", copied, err)
	}
	if _, err := mirror(dst, old); err == nil || !strings.Contains(err.Error(), "source changed") {
		t.Fatalf("stale listing: %v", err)
	}
	check("second")
}

func TestS3BackupBudget(t *testing.T) {
	ctx := t.Context()
	src, dst := &object.Local{Dir: t.TempDir()}, &object.Local{Dir: t.TempDir()}
	oldPrimary, oldArchive := openBackupStore, openArchiveStore
	openBackupStore = func() (object.Store, error) { return src, nil }
	openArchiveStore = func(string) (object.Store, error) { return dst, nil }
	t.Cleanup(func() { openBackupStore, openArchiveStore = oldPrimary, oldArchive })

	if err := src.Ensure(ctx, "uploads"); err != nil {
		t.Fatal(err)
	}
	// Cross the previous size limit without allocating the payload in memory.
	const size = 64<<20 + 1
	big, err := src.Put(ctx, "uploads", "a", io.LimitReader(rand.Reader, size), size, object.Put{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Put(ctx, "uploads", "b", strings.NewReader("b"), 1, object.Put{}); err != nil {
		t.Fatal(err)
	}
	params := json.RawMessage(`{"maxSyncObjects":1,"archiveEndpoint":"zt://s3-archive"}`)
	for _, want := range []string{"mirror incomplete", "mirror current", "0 synced, 0 unchecked"} {
		summary, err := runS3Backup(ctx, params)
		if err != nil || !strings.Contains(summary, want) {
			t.Fatalf("want %q, got %q, %v", want, summary, err)
		}
	}
	got, err := dst.Stat(ctx, "hanzo-s3-mirror", "uploads/a")
	if err != nil || got.Size != size || got.ETag != big.ETag {
		t.Fatalf("large mirror = %+v, %v", got, err)
	}
	if _, err := dst.Stat(ctx, "hanzo-s3-mirror", "uploads/b"); err != nil {
		t.Fatal(err)
	}
}

func TestS3BackupArchiveAndWALVerifyNativeStore(t *testing.T) {
	primary := &object.Local{Dir: t.TempDir()}
	archive := &object.Local{Dir: t.TempDir()}
	oldPrimary, oldArchive := openBackupStore, openArchiveStore
	openBackupStore = func() (object.Store, error) { return primary, nil }
	openArchiveStore = func(ep string) (object.Store, error) {
		if ep == "" {
			return nil, nil
		}
		return archive, nil
	}
	t.Cleanup(func() { openBackupStore, openArchiveStore = oldPrimary, oldArchive })

	ctx := context.Background()
	_ = primary.Ensure(ctx, "uploads")
	_, _ = primary.Put(ctx, "uploads", "doc.bin", strings.NewReader("hello-archive"), 13, object.Put{ContentType: "application/octet-stream"})

	rawParams, _ := json.Marshal(s3BackupParams{
		ArchiveEndpoint: "zt://s3-archive",
		ArchiveBucket:   "hanzo-s3-mirror",
	})
	summary1, err := runS3Backup(ctx, rawParams)
	if err != nil {
		t.Fatalf("runS3Backup (sync 1): %v", err)
	}
	if !strings.Contains(summary1, "1 buckets, 1 objects") {
		t.Fatalf("summary1 = %q", summary1)
	}
	// Verify object was replicated via object.Store (not hs3.Client).
	body, err := archive.Open(ctx, "hanzo-s3-mirror", "uploads/doc.bin", object.Get{})
	if err != nil {
		t.Fatalf("archive open: %v", err)
	}
	got, _ := io.ReadAll(body)
	_ = body.Close()
	if string(got) != "hello-archive" {
		t.Fatalf("archive payload = %q, want hello-archive", got)
	}

	// Verify WAL segment readback via object.Store.
	rawWAL := []byte("wal-segment-bytes-0123456789")
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write(rawWAL)
	_ = gz.Close()
	compBytes := gzBuf.Bytes()
	rawSum := sha256.Sum256(rawWAL)
	compSum := sha256.Sum256(compBytes)

	_ = archive.Ensure(ctx, "hanzo-sql-backups")
	walKey := "wal-pg19/0000000100000042000000AB.gz"
	_, _ = archive.Put(ctx, "hanzo-sql-backups", walKey, bytes.NewReader(compBytes), int64(len(compBytes)), object.Put{})
	sidecar := fmt.Sprintf("%s %s %d\n", hex.EncodeToString(compSum[:]), hex.EncodeToString(rawSum[:]), len(rawWAL))
	_, _ = archive.Put(ctx, "hanzo-sql-backups", walKey+".sha256", strings.NewReader(sidecar), int64(len(sidecar)), object.Put{})

	gotComp, err := verifyArchivedWAL(ctx, "zt://s3-archive", "hanzo-sql-backups", "wal-pg19", "0000000100000042000000AB")
	if err != nil {
		t.Fatalf("verifyArchivedWAL: %v", err)
	}
	if gotComp != hex.EncodeToString(compSum[:]) {
		t.Fatalf("verifyArchivedWAL sha = %q, want %q", gotComp, hex.EncodeToString(compSum[:]))
	}
}

func TestStoredStatusRoutesInternalS3OverNativeStore(t *testing.T) {
	store := &object.Local{Dir: t.TempDir()}
	oldStore := openBackupStore
	openBackupStore = func() (object.Store, error) { return store, nil }
	t.Cleanup(func() { openBackupStore = oldStore })

	ctx := context.Background()
	_ = store.Ensure(ctx, "hanzo-backup")
	doc := `{"name":"sql-backup","at":"2026-12-26T10:00:00Z","bytes":4096,"sha256":"abcdef012345","note":"zap"}`
	_, _ = store.Put(ctx, "hanzo-backup", "status/sql-backup.json", strings.NewReader(doc), int64(len(doc)), object.Put{})

	// Internal S3 URL must route through openBackupStore (native ZAP) rather than HTTP.
	t.Setenv("BACKUP_STATUS_URL", "http://s3.hanzo.svc:9000/hanzo-backup/status")
	got := stored(ctx, "sql-backup")
	if got == nil || got.Bytes != 4096 || got.Note != "zap" {
		t.Fatalf("stored(internal S3 URL) = %+v, want bytes=4096 note=zap", got)
	}
}

func TestKVBackupOverPurePQZAP(t *testing.T) {
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "cron-kv-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool := x509.NewCertPool()
	caPool.AddCert(caParsed)

	issue := func(serial int64, cn string, eku x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, key.Public(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed},
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}
	srvCert, _, _ := issue(2, "kv.hanzo.svc", x509.ExtKeyUsageServerAuth)
	_, cliCertPEM, cliKeyPEM := issue(3, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth)

	tlsDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(tlsDir, "ca.crt"), caPEM, 0o600)
	_ = os.WriteFile(filepath.Join(tlsDir, "tls.crt"), cliCertPEM, 0o600)
	_ = os.WriteFile(filepath.Join(tlsDir, "tls.key"), cliKeyPEM, 0o600)
	t.Setenv(kvdriver.EnvHanzoPQTLSDIR, tlsDir)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	defer pqLn.Close()

	buildResp := func(status uint32, body []byte) []byte {
		const hdrSz = 16
		total := (hdrSz + 20 + len(body) + 7) &^ 7
		buf := make([]byte, total)
		copy(buf[0:4], "ZAP\x00")
		binary.LittleEndian.PutUint16(buf[4:6], 1)
		binary.LittleEndian.PutUint16(buf[6:8], 302)
		binary.LittleEndian.PutUint32(buf[8:12], hdrSz)
		binary.LittleEndian.PutUint32(buf[12:16], uint32(total))
		binary.LittleEndian.PutUint32(buf[hdrSz:], status)
		binary.LittleEndian.PutUint32(buf[hdrSz+4:], uint32(int32(20-4)))
		binary.LittleEndian.PutUint32(buf[hdrSz+8:], uint32(len(body)))
		copy(buf[hdrSz+20:], body)
		return buf
	}

	go func() {
		for {
			c, err := pqLn.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				tc, ok := nc.(*tls.Conn)
				if !ok || tc.Handshake() != nil {
					return
				}
				for {
					frame, err := kvdriver.ReadZAPKVFrame(tc)
					if err != nil {
						return
					}
					root := binary.LittleEndian.Uint32(frame[8:12])
					readField := func(off uint32) []byte {
						pos := root + off
						rel := int32(binary.LittleEndian.Uint32(frame[pos : pos+4]))
						flen := binary.LittleEndian.Uint32(frame[pos+4 : pos+8])
						abs := int64(pos) + int64(rel)
						return frame[abs : abs+int64(flen)]
					}
					cmd := strings.ToUpper(string(readField(4)))
					rawArgs := readField(12)
					var args []string
					if len(rawArgs) >= 4 {
						argc := binary.LittleEndian.Uint32(rawArgs[:4])
						off := 4
						for i := uint32(0); i < argc && off+4 <= len(rawArgs); i++ {
							alen := int(binary.LittleEndian.Uint32(rawArgs[off : off+4]))
							off += 4
							if off+alen > len(rawArgs) {
								break
							}
							args = append(args, string(rawArgs[off:off+alen]))
							off += alen
						}
					}
					var resp []byte
					switch cmd {
					case "DBSIZE":
						resp = kvdriver.EncodeZAPKVValue(kvdriver.ZAPValue{Kind: kvdriver.ZAPValInt64, Int: 2})
					case "SCAN":
						resp = kvdriver.EncodeZAPKVValue(kvdriver.ZAPValue{
							Kind: kvdriver.ZAPValArray,
							Array: []kvdriver.ZAPValue{
								{Kind: kvdriver.ZAPValString, Bytes: []byte("0")},
								{Kind: kvdriver.ZAPValArray, Array: []kvdriver.ZAPValue{
									{Kind: kvdriver.ZAPValString, Bytes: []byte("k1")},
									{Kind: kvdriver.ZAPValString, Bytes: []byte("k2")},
								}},
							},
						})
					case "DUMP":
						resp = kvdriver.EncodeZAPKVValue(kvdriver.ZAPValue{Kind: kvdriver.ZAPValString, Bytes: []byte("dump-" + args[0])})
					case "PTTL":
						resp = kvdriver.EncodeZAPKVValue(kvdriver.ZAPValue{Kind: kvdriver.ZAPValInt64, Int: 30000})
					default:
						resp = kvdriver.EncodeZAPKVValue(kvdriver.ZAPValue{Kind: kvdriver.ZAPValError, Bytes: []byte("unexpected cmd " + cmd)})
					}
					if _, err := tc.Write(buildResp(200, resp)); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	dst := filepath.Join(t.TempDir(), "kv-zap.jsonl.gz")
	count, err := dumpKVToFile(context.Background(), kvBackupParams{
		KVURL:     "zap+pq://" + pqLn.Addr().String(),
		ScanBatch: 100,
	}, "20261226-120000", dst)
	if err != nil {
		t.Fatalf("dumpKVToFile(zap+pq): %v", err)
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(gzr)
	_ = gzr.Close()
	if !strings.Contains(string(raw), `"hanzo-kv-dump-v1"`) || !strings.Contains(string(raw), `"k1"`) || !strings.Contains(string(raw), `"k2"`) {
		t.Fatalf("unexpected zap kv dump contents: %s", string(raw))
	}
}

// timedStore wraps an object.Store and overrides Modified timestamps returned
// by List so retention tests can simulate exact object ages deterministically.
type timedStore struct {
	object.Store
	mtimes map[string]time.Time
}

func (s *timedStore) List(ctx context.Context, bucket string, o object.List) iter.Seq2[object.Info, error] {
	return func(yield func(object.Info, error) bool) {
		for info, err := range s.Store.List(ctx, bucket, o) {
			if err == nil {
				if mt, ok := s.mtimes[info.Key]; ok {
					info.Modified = mt
				}
			}
			if !yield(info, err) {
				return
			}
		}
	}
}

func TestRetireDatastoreFullsCleansUnmarkedLocksAndOrphans(t *testing.T) {
	ctx := context.Background()
	store := &timedStore{
		Store:  &object.Local{Dir: t.TempDir()},
		mtimes: map[string]time.Time{},
	}
	const bucket = "hanzo-datastore-backups"
	const prefix = "chain/"
	if err := store.Ensure(ctx, bucket); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	putObj := func(rel string, body string, mtime time.Time) {
		t.Helper()
		key := prefix + rel
		if _, err := store.Put(ctx, bucket, key, strings.NewReader(body), int64(len(body)), object.Put{}); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
		store.mtimes[key] = mtime
	}
	exists := func(rel string) bool {
		_, err := store.Stat(ctx, bucket, prefix+rel)
		return err == nil
	}

	// 1. Verified fulls: 1 expired (>7d) + 3 retained (minKeep=3, including current).
	putObj("full-20261210-030000.tar", "old-verified", now.Add(-21*24*time.Hour))
	putObj("full-20261210-030000.tar.ok", "sha256=1", now.Add(-21*24*time.Hour))
	putObj("full-20261210-030000.tar.list", "a", now.Add(-21*24*time.Hour))
	putObj("full-20261210-030000.tar.lock", "lock", now.Add(-21*24*time.Hour))

	putObj("full-20261226-030000.tar", "keep-1", now.Add(-5*24*time.Hour))
	putObj("full-20261226-030000.tar.ok", "sha256=2", now.Add(-5*24*time.Hour))
	putObj("full-20261226-030000.tar.list", "b", now.Add(-5*24*time.Hour))

	putObj("full-20261229-030000.tar", "keep-2", now.Add(-2*24*time.Hour))
	putObj("full-20261229-030000.tar.ok", "sha256=3", now.Add(-2*24*time.Hour))
	putObj("full-20261229-030000.tar.list", "c", now.Add(-2*24*time.Hour))

	current := "full-20261231-030000"
	putObj(current+".tar", "keep-cur", now.Add(-9*time.Hour))
	putObj(current+".tar.ok", "sha256=4", now.Add(-9*time.Hour))
	putObj(current+".tar.list", "d", now.Add(-9*time.Hour))

	// 2. Old unmarked .tar (>7d) and superseded unmarked .tar (>6h old, older than current): MUST be retired.
	putObj("full-20261215-030000.tar", "unmarked-expired", now.Add(-16*24*time.Hour))
	putObj("full-20261215-030000.tar.list", "e", now.Add(-16*24*time.Hour))
	putObj("full-20261230-030000.tar", "unmarked-superseded", now.Add(-33*time.Hour))
	putObj("full-20261230-030000.tar.lock", "stale-lock", now.Add(-33*time.Hour))

	// 3. Stale standalone .tar.lock (>6h old) MUST be retired; fresh .tar.lock (<6h old) MUST stay.
	putObj("full-20261230-180000.tar.lock", "stale-only-lock", now.Add(-18*time.Hour))
	putObj("full-20261231-100000.tar.lock", "fresh-lock", now.Add(-2*time.Hour))

	// 4. Orphan .tar.list and orphan .tar.ok with no .tar MUST be retired.
	putObj("full-20261227-030000.tar.list", "orphan-list", now.Add(-4*24*time.Hour))
	putObj("full-20261228-030000.tar.ok", "orphan-ok", now.Add(-3*24*time.Hour))

	retireDatastoreFullsAt(ctx, store, bucket, prefix,
		[]string{"full-20261210-030000", "full-20261226-030000", "full-20261229-030000"},
		current, 7, 3, now)

	// Expired verified full retired completely.
	for _, ext := range []string{".tar", ".tar.ok", ".tar.list", ".tar.lock"} {
		if exists("full-20261210-030000" + ext) {
			t.Fatalf("expired verified artifact still exists: full-20261210-030000%s", ext)
		}
	}
	// Retained 3 verified fulls kept intact.
	for _, name := range []string{"full-20261226-030000", "full-20261229-030000", current} {
		for _, ext := range []string{".tar", ".tar.ok", ".tar.list"} {
			if !exists(name + ext) {
				t.Fatalf("retained verified artifact missing: %s%s", name, ext)
			}
		}
	}
	// Both unmarked .tar files + sidecars retired.
	for _, rel := range []string{
		"full-20261215-030000.tar", "full-20261215-030000.tar.list",
		"full-20261230-030000.tar", "full-20261230-030000.tar.lock",
		"full-20261230-180000.tar.lock",
		"full-20261227-030000.tar.list",
		"full-20261228-030000.tar.ok",
	} {
		if exists(rel) {
			t.Fatalf("stale/unmarked/orphan artifact was not retired: %s", rel)
		}
	}
	// Fresh <6h lock preserved.
	if !exists("full-20261231-100000.tar.lock") {
		t.Fatal("fresh (<6h) .tar.lock should not have been removed")
	}
}
