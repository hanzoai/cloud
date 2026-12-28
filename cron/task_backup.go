// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	s3driver "hanzo.ai/cloud/internal/driver/s3"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
)

const (
	defaultBackupStatusBucket = "hanzo-backup"
	defaultBackupRetention    = 48
)

type backupStoreCacheKey struct {
	admin s3driver.Admin
	tls   string
}

var (
	backupStoreMu     sync.Mutex
	backupStoreKey    backupStoreCacheKey
	backupStoreCached object.Store
)

// openBackupStore resolves and caches the primary S3 object store (sts/s3 via
// Pure-PQ mTLS 1.3 ZAP, or external BYO-S3 adapter). Caching prevents opening
// fresh Pure-PQ TLS lanes on every backup status read or task tick. Swappable
// in unit tests.
var openBackupStore = func() (object.Store, error) {
	a := s3driver.New()
	if !a.Configured() {
		return nil, fmt.Errorf("backup store: S3_ADMIN_ACCESS_KEY/SECRET_KEY not configured")
	}
	key := backupStoreCacheKey{
		admin: a,
		tls: env.First("S3_ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT") + "|" +
			env.First("S3_ZAP_TLS_CA", "HANZO_ZAP_TLS_CA") + "|" +
			env.First("HANZO_PQ_TLS_DIR"),
	}
	backupStoreMu.Lock()
	defer backupStoreMu.Unlock()
	if backupStoreCached != nil && backupStoreKey == key {
		return backupStoreCached, nil
	}
	st, err := s3driver.Open(a)
	if err != nil {
		return nil, err
	}
	if backupStoreCached != nil {
		closeStore(backupStoreCached)
	}
	backupStoreKey = key
	backupStoreCached = st
	return st, nil
}

// openArchiveStore opens an object.Store for an explicit archive S3 endpoint
// (e.g. s3-archive.hanzo.svc:9005, zt://s3-archive, zap+pq://s3-archive:18911,
// or an external BYO-S3 URL). Internal Hanzo S3 archive endpoints speak native
// binary Pure-PQ ZAP (:18911) directly with zero HTTP/XML/SigV4 overhead;
// external BYO-S3 URLs keep the HTTP S3 adapter. Returns nil, nil when endpoint
// is empty. Swappable in unit tests.
var openArchiveStore = func(endpoint string) (object.Store, error) {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		return nil, nil
	}
	a := s3driver.NewForEndpoint(ep)
	if !a.Configured() {
		return nil, fmt.Errorf("archive s3: S3_ADMIN_ACCESS_KEY/SECRET_KEY not configured")
	}
	return s3driver.Open(a)
}

func closeStore(s object.Store) {
	if cl, ok := s.(io.Closer); ok && cl != nil {
		_ = cl.Close()
	}
}

func backupStamp() string {
	return time.Now().UTC().Format("20060102-150405")
}

// putBytesVerified writes data to bucket/key on store, reads the entire object
// back through SHA-256, and verifies exact byte length and digest match. On
// mismatch the corrupt object is removed and an error is returned.
func putBytesVerified(ctx context.Context, store object.Store, bucket, key string, data []byte, contentType string) (string, int64, error) {
	if err := store.Ensure(ctx, bucket); err != nil {
		return "", 0, fmt.Errorf("ensure bucket %s: %w", bucket, err)
	}
	sum := sha256.Sum256(data)
	wantHex := hex.EncodeToString(sum[:])
	wantSize := int64(len(data))

	var putErr error
	for attempt := 0; attempt < 3; attempt++ {
		if _, putErr = store.Put(ctx, bucket, key, bytes.NewReader(data), wantSize, object.Put{
			ContentType: contentType,
			Meta:        map[string]string{"sha256": wantHex},
		}); putErr == nil {
			break
		}
		if ctx.Err() != nil || attempt == 2 {
			break
		}
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	if putErr != nil {
		return "", 0, fmt.Errorf("put %s/%s: %w", bucket, key, putErr)
	}
	if err := verifyStoredObject(ctx, store, bucket, key, wantHex, wantSize); err != nil {
		_ = store.Remove(ctx, bucket, key)
		return "", 0, err
	}
	// Write companion .sha256 sidecar for offline / CLI restore verification.
	sidecar := fmt.Sprintf("%s  %s\n", wantHex, key)
	_, _ = store.Put(ctx, bucket, key+".sha256", strings.NewReader(sidecar), int64(len(sidecar)), object.Put{
		ContentType: "text/plain; charset=utf-8",
	})
	return wantHex, wantSize, nil
}

// putFileVerified streams a local temp file to bucket/key on store, reads the
// entire stored object back, and verifies exact size and SHA-256 match.
func putFileVerified(ctx context.Context, store object.Store, bucket, key, path, contentType string) (string, int64, error) {
	if err := store.Ensure(ctx, bucket); err != nil {
		return "", 0, fmt.Errorf("ensure bucket %s: %w", bucket, err)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, fmt.Errorf("open %s: %w", path, err)
	}
	h := sha256.New()
	wantSize, err := io.Copy(h, f)
	if err != nil {
		_ = f.Close()
		return "", 0, fmt.Errorf("hash %s: %w", path, err)
	}
	wantHex := hex.EncodeToString(h.Sum(nil))
	var putErr error
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			_ = f.Close()
			return "", 0, fmt.Errorf("rewind %s: %w", path, err)
		}
		if _, putErr = store.Put(ctx, bucket, key, f, wantSize, object.Put{
			ContentType: contentType,
			Meta:        map[string]string{"sha256": wantHex},
		}); putErr == nil {
			break
		}
		if ctx.Err() != nil || attempt == 2 {
			break
		}
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	_ = f.Close()
	if putErr != nil {
		return "", 0, fmt.Errorf("put %s/%s: %w", bucket, key, putErr)
	}
	if err := verifyStoredObject(ctx, store, bucket, key, wantHex, wantSize); err != nil {
		_ = store.Remove(ctx, bucket, key)
		return "", 0, err
	}
	sidecar := fmt.Sprintf("%s  %s\n", wantHex, key)
	_, _ = store.Put(ctx, bucket, key+".sha256", strings.NewReader(sidecar), int64(len(sidecar)), object.Put{
		ContentType: "text/plain; charset=utf-8",
	})
	return wantHex, wantSize, nil
}

// verifyStoredObject streams bucket/key back from store and asserts that both
// byte length and SHA-256 digest match the uploaded artifact.
func verifyStoredObject(ctx context.Context, store object.Store, bucket, key, wantHex string, wantSize int64) error {
	body, err := store.Open(ctx, bucket, key, object.Get{})
	if err != nil {
		return fmt.Errorf("readback open %s/%s: %w", bucket, key, err)
	}
	defer body.Close()
	h := sha256.New()
	gotSize, err := io.Copy(h, body)
	if err != nil {
		return fmt.Errorf("readback stream %s/%s: %w", bucket, key, err)
	}
	gotHex := hex.EncodeToString(h.Sum(nil))
	if gotSize != wantSize {
		return fmt.Errorf("readback size mismatch for %s/%s: got %d, want %d", bucket, key, gotSize, wantSize)
	}
	if gotHex != wantHex {
		return fmt.Errorf("readback sha256 mismatch for %s/%s: got %s, want %s", bucket, key, gotHex, wantHex)
	}
	return nil
}

// pruneSnapshots keeps the newest keep snapshot objects under prefix (excluding
// .sha256 sidecars, which are deleted alongside their parent object).
func pruneSnapshots(ctx context.Context, store object.Store, bucket, prefix string, keep int) int {
	if keep <= 0 {
		return 0
	}
	var keys []string
	for info, err := range store.List(ctx, bucket, object.List{Prefix: prefix}) {
		if err != nil {
			return 0
		}
		if info.Dir || strings.HasSuffix(info.Key, ".sha256") {
			continue
		}
		keys = append(keys, info.Key)
	}
	if len(keys) <= keep {
		return 0
	}
	sort.Strings(keys)
	toDelete := keys[:len(keys)-keep]
	removed := 0
	for _, k := range toDelete {
		if err := store.Remove(ctx, bucket, k); err == nil {
			removed++
		}
		_ = store.Remove(ctx, bucket, k+".sha256")
	}
	return removed
}

type backupStatusDoc struct {
	Name   string `json:"name"`
	At     string `json:"at"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256,omitempty"`
	Note   string `json:"note,omitempty"`
}

// writeBackupStatus records the operator-visible status/<name>.json report on
// the S3 backup status bucket so admin.hanzo.ai/operations/backups displays
// fresh size, SHA-256 digest, timestamp, and summary.
func writeBackupStatus(ctx context.Context, store object.Store, statusBucket, name string, size int64, sha256Hex, note string) error {
	if statusBucket == "" {
		statusBucket = defaultBackupStatusBucket
	}
	if err := store.Ensure(ctx, statusBucket); err != nil {
		return fmt.Errorf("ensure status bucket %s: %w", statusBucket, err)
	}
	doc := backupStatusDoc{
		Name:   name,
		At:     time.Now().UTC().Format(time.RFC3339),
		Bytes:  size,
		SHA256: sha256Hex,
		Note:   note,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	_, err = store.Put(ctx, statusBucket, "status/"+name+".json", bytes.NewReader(raw), int64(len(raw)), object.Put{
		ContentType: "application/json",
	})
	return err
}

// readStoredStatusFromS3 reads status/<name>.json directly from the primary S3
// backup store over native Pure-PQ ZAP when BACKUP_STATUS_URL is not configured
// (or addresses an internal Hanzo S3 host).
func readStoredStatusFromS3(ctx context.Context, name string) *Stored {
	return readStoredStatusFromBucket(ctx, defaultBackupStatusBucket, "status/"+name+".json")
}

func readStoredStatusFromBucket(ctx context.Context, bucket, key string) *Stored {
	store, err := openBackupStore()
	if err != nil || store == nil {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	body, err := store.Open(rctx, bucket, key, object.Get{})
	if err != nil {
		if !errors.Is(err, object.ErrNoKey) && !errors.Is(err, object.ErrNoBucket) {
			activityLog().Debug("cron: read backup status from s3", "bucket", bucket, "key", key, "err", err)
		}
		return nil
	}
	defer body.Close()
	var s Stored
	if json.NewDecoder(io.LimitReader(body, 1<<16)).Decode(&s) != nil || s.At == "" {
		return nil
	}
	return &s
}

func shortSHA(hexStr string) string {
	if len(hexStr) > 12 {
		return hexStr[:12]
	}
	return hexStr
}
