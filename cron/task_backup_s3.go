// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
)

type s3BackupParams struct {
	StatusBucket    string   `json:"statusBucket,omitempty"`
	ArchiveEndpoint string   `json:"archiveEndpoint,omitempty"` // optional secondary S3 archive target
	ArchiveBucket   string   `json:"archiveBucket,omitempty"`   // bucket on archive target (default hanzo-s3-mirror)
	SkipBuckets     []string `json:"skipBuckets,omitempty"`
	MaxSyncObjects  int      `json:"maxSyncObjects,omitempty"` // cap incremental copies per tick (default 500)
	Keep            int      `json:"keep,omitempty"`
}

var defaultS3SkipBuckets = []string{
	"hanzo-sql-backups",
	"hanzo-datastore-backups",
	"hanzo-kv-backups",
	"hanzo-base-backups",
	"hanzo-git-backups",
	"hanzo-backup",
	"cloud-backup",
	"buildcache",
	"git",
}

func (p *s3BackupParams) withDefaults() {
	if p.StatusBucket == "" {
		p.StatusBucket = defaultBackupStatusBucket
	}
	if p.ArchiveEndpoint == "" {
		p.ArchiveEndpoint = env.Or("BACKUP_ARCHIVE_ENDPOINT", "")
	}
	if p.ArchiveBucket == "" {
		p.ArchiveBucket = "hanzo-s3-mirror"
	}
	if len(p.SkipBuckets) == 0 {
		p.SkipBuckets = append([]string(nil), defaultS3SkipBuckets...)
	}
	if p.MaxSyncObjects <= 0 {
		p.MaxSyncObjects = 500
	}
	if p.Keep <= 0 {
		p.Keep = defaultBackupRetention
	}
}

type s3BucketInventory struct {
	Name      string `json:"name"`
	Objects   int64  `json:"objects"`
	Bytes     int64  `json:"bytes"`
	Synced    int64  `json:"synced,omitempty"`
	CatalogH  string `json:"catalog_sha256"`
	NewestMod string `json:"newest_mod,omitempty"`
}

type s3BackupManifest struct {
	Kind         string              `json:"kind"`
	Stamp        string              `json:"stamp"`
	At           string              `json:"at"`
	Buckets      []s3BucketInventory `json:"buckets"`
	TotalObjects int64               `json:"total_objects"`
	TotalBytes   int64               `json:"total_bytes"`
	SyncedCount  int64               `json:"synced_count"`
	Archive      string              `json:"archive"`
	Unchecked    int64               `json:"unchecked,omitempty"`
}

// runS3Backup enumerates live sts/s3 (s3-ha) buckets (excluding backup and
// ephemeral cache buckets), computes deterministic per-bucket object catalog
// SHA-256 digests, optionally incrementally replicates changed objects to a
// secondary archive S3 endpoint, writes a SHA-256 verified inventory manifest
// to s3://hanzo-backup/s3-inventory/, and updates admin.hanzo.ai status.
func runS3Backup(ctx context.Context, raw json.RawMessage) (string, error) {
	var cfg s3BackupParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return "", fmt.Errorf("s3-backup params: %w", err)
		}
	}
	cfg.withDefaults()

	store, err := openBackupStore()
	if err != nil {
		return "", err
	}
	archiveStore, err := openArchiveStore(cfg.ArchiveEndpoint)
	if err != nil {
		return "", err
	}
	if archiveStore != nil {
		defer closeStore(archiveStore)
		if err := archiveStore.Ensure(ctx, cfg.ArchiveBucket); err != nil {
			return "", fmt.Errorf("ensure archive bucket %s: %w", cfg.ArchiveBucket, err)
		}
	}

	skip := map[string]bool{cfg.StatusBucket: true}
	if archiveStore != nil {
		skip[cfg.ArchiveBucket] = true
	}
	for _, b := range cfg.SkipBuckets {
		skip[strings.TrimSpace(b)] = true
	}

	buckets, err := store.Buckets(ctx)
	if err != nil {
		return "", fmt.Errorf("list s3 buckets: %w", err)
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Name < buckets[j].Name })

	stamp := backupStamp()
	manifest := s3BackupManifest{
		Kind:  "s3-inventory",
		Stamp: stamp,
		At:    time.Now().UTC().Format(time.RFC3339),
	}

	manifest.Archive = "inventory only"
	if archiveStore != nil {
		manifest.Archive = "mirror current"
	}
	syncRemaining := cfg.MaxSyncObjects
	for _, b := range buckets {
		if skip[b.Name] || strings.HasSuffix(b.Name, "-ci-cache") {
			continue
		}
		catHash := sha256.New()
		inv := s3BucketInventory{Name: b.Name}
		var newest time.Time
		for info, lerr := range store.List(ctx, b.Name, object.List{}) {
			if lerr != nil {
				return "", fmt.Errorf("list bucket %s: %w", b.Name, lerr)
			}
			if info.Dir || isEphemeralS3Key(info.Key) {
				continue
			}
			inv.Objects++
			inv.Bytes += info.Size
			if info.Modified.After(newest) {
				newest = info.Modified
			}
			fmt.Fprintf(catHash, "%s\t%d\t%s\n", info.Key, info.Size, info.ETag)

			if archiveStore == nil {
				continue
			}
			if syncRemaining == 0 {
				manifest.Unchecked++
				manifest.Archive = "mirror incomplete"
				continue
			}
			synced, err := syncArchiveObject(ctx, store, archiveStore, b.Name, cfg.ArchiveBucket, info)
			if err != nil {
				return "", err
			}
			if synced {
				inv.Synced++
				manifest.SyncedCount++
				syncRemaining--
			}
		}
		inv.CatalogH = hex.EncodeToString(catHash.Sum(nil))
		if !newest.IsZero() {
			inv.NewestMod = newest.UTC().Format(time.RFC3339)
		}
		manifest.Buckets = append(manifest.Buckets, inv)
		manifest.TotalObjects += inv.Objects
		manifest.TotalBytes += inv.Bytes
	}

	rawJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(rawJSON); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}

	key := fmt.Sprintf("s3-inventory/s3-%s.json.gz", stamp)
	shaHex, written, err := putBytesVerified(ctx, store, cfg.StatusBucket, key, gzBuf.Bytes(), "application/gzip")
	if err != nil {
		return "", err
	}
	pruneSnapshots(ctx, store, cfg.StatusBucket, "s3-inventory/s3-", cfg.Keep)

	note := fmt.Sprintf("%s, %d buckets, %d objects (%d synced, %d unchecked), %dB total, manifest sha256 %s",
		manifest.Archive, len(manifest.Buckets), manifest.TotalObjects, manifest.SyncedCount, manifest.Unchecked, manifest.TotalBytes, shortSHA(shaHex))
	if err := writeBackupStatus(ctx, store, cfg.StatusBucket, "s3-backup", manifest.TotalBytes, shaHex, note); err != nil {
		return "", err
	}
	return fmt.Sprintf("s3-backup %s (%dB manifest): %s", key, written, note), nil
}

func isEphemeralS3Key(key string) bool {
	return strings.Contains(key, "/.uploads") ||
		strings.HasPrefix(key, ".uploads") ||
		strings.Contains(key, "/.probe/") ||
		strings.HasPrefix(key, ".probe/") ||
		strings.HasSuffix(key, ".tmp")
}

// A multipart upload can have a different ETag after re-chunking. Bind the
// source tag to the verified destination tag instead of treating size as identity.
const sourceTag = "hanzo-backup-etag"

func syncArchiveObject(ctx context.Context, src, dst object.Store, bucket, archive string, listed object.Info) (synced bool, err error) {
	key := bucket + "/" + listed.Key
	prev, err := dst.Stat(ctx, archive, key)
	if err != nil && !object.NoKey(err) {
		return false, fmt.Errorf("archive stat %s/%s: %w", archive, key, err)
	}
	if listed.ETag == "" {
		return false, fmt.Errorf("missing source ETag for %s", key)
	}
	if err == nil && prev.Size == listed.Size && prev.ETag != "" &&
		(prev.ETag == listed.ETag || prev.Meta[sourceTag] == listed.ETag+":"+prev.ETag) {
		return false, nil
	}

	body, err := src.Open(ctx, bucket, listed.Key, object.Get{})
	if err != nil {
		return false, fmt.Errorf("archive mirror open %s: %w", key, err)
	}
	defer body.Close()
	if body.Info.Size != listed.Size || body.Info.ETag != listed.ETag {
		return false, fmt.Errorf("source changed while archiving %s", key)
	}

	// Stream to an isolated key. A truncated upload or failed readback must
	// never replace the previous mirror. Copy pins the exact bytes we checked.
	stage := ".uploads/" + rand.Text()
	h := sha256.New()
	saved, err := dst.Put(ctx, archive, stage, io.TeeReader(body, h), listed.Size, object.Put{})
	if err != nil {
		return false, fmt.Errorf("stage archive %s: %w", key, err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if e := dst.Remove(cleanup, archive, stage); e != nil && err == nil {
			err = fmt.Errorf("remove staged archive %s: %w", stage, e)
		}
	}()
	if saved.ETag == "" || saved.Size != listed.Size {
		return false, fmt.Errorf("invalid staged archive for %s", key)
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if err := verifyStoredObject(ctx, dst, archive, stage, digest, listed.Size); err != nil {
		return false, fmt.Errorf("verify archive %s: %w", key, err)
	}

	meta := make(map[string]string, len(body.Info.Meta)+1)
	maps.Copy(meta, body.Info.Meta)
	meta[sourceTag] = listed.ETag + ":" + saved.ETag
	final, err := dst.Copy(ctx, object.Ref{Bucket: archive, Key: key}, object.Ref{Bucket: archive, Key: stage}, object.Copy{
		IfMatch: saved.ETag, Replace: true, ContentType: body.Info.ContentType, CacheControl: body.Info.CacheControl, Meta: meta,
	})
	if err != nil {
		return false, fmt.Errorf("publish archive %s: %w", key, err)
	}
	if final.Size != listed.Size || final.ETag != saved.ETag {
		if err := verifyStoredObject(ctx, dst, archive, key, digest, listed.Size); err != nil {
			return false, err
		}
	}
	return true, nil
}
