// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	kvc "github.com/hanzokv/go/v9"
	kvdriver "hanzo.ai/cloud/internal/driver/kv/zapclient"
	"hanzo.ai/cloud/internal/driver/pq"
	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

type kvBackupParams struct {
	KVURL        string `json:"kvURL,omitempty"`
	Bucket       string `json:"bucket,omitempty"`
	StatusBucket string `json:"statusBucket,omitempty"`
	ScanBatch    int64  `json:"scanBatch,omitempty"`
	Keep         int    `json:"keep,omitempty"`
}

func (p *kvBackupParams) withDefaults() {
	if p.KVURL == "" {
		p.KVURL = env.Or("KV_URL", "")
	}
	if p.Bucket == "" {
		p.Bucket = "hanzo-kv-backups"
	}
	if p.StatusBucket == "" {
		p.StatusBucket = defaultBackupStatusBucket
	}
	if p.ScanBatch <= 0 {
		p.ScanBatch = 500
	}
	if p.Keep <= 0 {
		p.Keep = defaultBackupRetention
	}
}

type kvDumpHeader struct {
	Format  string `json:"format"`
	Stamp   string `json:"stamp"`
	At      string `json:"at"`
	DBSize  int64  `json:"dbsize"`
	Version int    `json:"version"`
}

type kvDumpRecord struct {
	Key    string `json:"k"`
	PTTLMS int64  `json:"pttl"`
	Dump   string `json:"dump"` // base64(DUMP value) — restorable via RESTORE k pttl dump REPLACE
}

// kvDumpFn writes a gzipped NDJSON KV snapshot to dstPath and returns key count.
// Swappable in unit tests.
var kvDumpFn = dumpKVToFile

// runKVBackup scans all keys from Hanzo KV via non-blocking SCAN + pipelined
// DUMP/PTTL, streams a gzipped restorable snapshot to sts/s3 (s3-ha) with full
// SHA-256 readback verification, prunes old snapshots, and writes status.
func runKVBackup(ctx context.Context, raw json.RawMessage) (string, error) {
	var cfg kvBackupParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return "", fmt.Errorf("kv-backup params: %w", err)
		}
	}
	cfg.withDefaults()

	store, err := openBackupStore()
	if err != nil {
		return "", err
	}
	stamp := backupStamp()

	tmp, err := os.CreateTemp("", "hanzo-kv-backup-*.jsonl.gz")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	keyCount, err := kvDumpFn(ctx, cfg, stamp, tmpPath)
	if err != nil {
		return "", err
	}

	key := fmt.Sprintf("snapshots/kv-%s.jsonl.gz", stamp)
	shaHex, written, err := putFileVerified(ctx, store, cfg.Bucket, key, tmpPath, "application/gzip")
	if err != nil {
		return "", err
	}
	pruneSnapshots(ctx, store, cfg.Bucket, "snapshots/kv-", cfg.Keep)

	note := fmt.Sprintf("in-process snapshot, %d keys, %dB, read back sha256 %s", keyCount, written, shortSHA(shaHex))
	if err := writeBackupStatus(ctx, store, cfg.StatusBucket, "kv-backup", written, shaHex, note); err != nil {
		return "", err
	}
	return fmt.Sprintf("kv-backup ok: %s (%d keys, %dB, sha256=%s)", key, keyCount, written, shortSHA(shaHex)), nil
}

func dumpKVToFile(ctx context.Context, cfg kvBackupParams, stamp, dstPath string) (int, error) {
	if cfg.KVURL == "" {
		return 0, fmt.Errorf("kv-backup: KV_URL not configured")
	}
	if zapURL, ok := kvdriver.ResolveEndpoint(cfg.KVURL); ok {
		cfg.KVURL = zapURL
		return dumpKVToFileZAP(ctx, cfg, stamp, dstPath)
	}
	opt, err := parseBackupKVURL(cfg.KVURL)
	if err != nil {
		return 0, fmt.Errorf("parse KV_URL: %w", err)
	}
	cli := kvc.NewClient(opt)
	defer cli.Close()

	dbSize, err := cli.DBSize(ctx).Result()
	if err != nil {
		return 0, fmt.Errorf("KV DBSIZE: %w", err)
	}

	out, err := os.Create(dstPath)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	gz := gzip.NewWriter(out)
	enc := json.NewEncoder(gz)
	if err := enc.Encode(kvDumpHeader{
		Format:  "hanzo-kv-dump-v1",
		Stamp:   stamp,
		At:      time.Now().UTC().Format(time.RFC3339),
		DBSize:  dbSize,
		Version: 1,
	}); err != nil {
		_ = gz.Close()
		return 0, err
	}

	var cursor uint64
	seen := make(map[string]struct{})
	count := 0
	for {
		keys, next, err := cli.Scan(ctx, cursor, "*", cfg.ScanBatch).Result()
		if err != nil {
			_ = gz.Close()
			return 0, fmt.Errorf("KV SCAN: %w", err)
		}
		if len(keys) > 0 {
			pipe := cli.Pipeline()
			type item struct {
				key  string
				dump *kvc.StringCmd
				pttl *kvc.DurationCmd
			}
			batch := make([]item, 0, len(keys))
			for _, k := range keys {
				if _, dup := seen[k]; dup {
					continue
				}
				seen[k] = struct{}{}
				batch = append(batch, item{
					key:  k,
					dump: pipe.Dump(ctx, k),
					pttl: pipe.PTTL(ctx, k),
				})
			}
			if len(batch) > 0 {
				if _, perr := pipe.Exec(ctx); perr != nil && perr != kvc.Nil {
					_ = gz.Close()
					return 0, fmt.Errorf("KV DUMP pipeline: %w", perr)
				}
				for _, it := range batch {
					val, derr := it.dump.Result()
					if derr == kvc.Nil {
						continue // key expired between SCAN and DUMP
					}
					if derr != nil {
						_ = gz.Close()
						return 0, fmt.Errorf("KV DUMP %q: %w", it.key, derr)
					}
					pttlDur, _ := it.pttl.Result()
					pttlMS := int64(0)
					if pttlDur > 0 {
						pttlMS = pttlDur.Milliseconds()
					}
					if err := enc.Encode(kvDumpRecord{
						Key:    it.key,
						PTTLMS: pttlMS,
						Dump:   base64.StdEncoding.EncodeToString([]byte(val)),
					}); err != nil {
						_ = gz.Close()
						return 0, err
					}
					count++
				}
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	if err := gz.Close(); err != nil {
		return 0, err
	}
	return count, out.Sync()
}

func dumpKVToFileZAP(ctx context.Context, cfg kvBackupParams, stamp, dstPath string) (int, error) {
	opts, err := kvdriver.ParseZAPURL(cfg.KVURL)
	if err != nil {
		return 0, fmt.Errorf("parse KV_URL (zap): %w", err)
	}
	opts.Timeout = 30 * time.Second
	zc, err := kvdriver.NewZAPClient(opts)
	if err != nil {
		return 0, fmt.Errorf("open KV zap client: %w", err)
	}
	defer zc.Close()

	dbSizeRep, err := zc.Do(ctx, "DBSIZE")
	if err != nil {
		return 0, fmt.Errorf("KV ZAP DBSIZE: %w", err)
	}
	dbSize, _ := dbSizeRep.Int64()

	out, err := os.Create(dstPath)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	gz := gzip.NewWriter(out)
	enc := json.NewEncoder(gz)
	if err := enc.Encode(kvDumpHeader{
		Format:  "hanzo-kv-dump-v1",
		Stamp:   stamp,
		At:      time.Now().UTC().Format(time.RFC3339),
		DBSize:  dbSize,
		Version: 1,
	}); err != nil {
		_ = gz.Close()
		return 0, err
	}

	var cursor uint64
	seen := make(map[string]struct{})
	count := 0
	scanCount := strconv.FormatInt(cfg.ScanBatch, 10)
	for {
		rep, err := zc.Do(ctx, "SCAN", strconv.FormatUint(cursor, 10), "MATCH", "*", "COUNT", scanCount)
		if err != nil {
			_ = gz.Close()
			return 0, fmt.Errorf("KV ZAP SCAN: %w", err)
		}
		next, keys, err := decodeZAPScanReply(rep)
		if err != nil {
			_ = gz.Close()
			return 0, fmt.Errorf("KV ZAP SCAN decode: %w", err)
		}
		for _, k := range keys {
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			dumpRep, derr := zc.Do(ctx, "DUMP", k)
			if derr != nil {
				_ = gz.Close()
				return 0, fmt.Errorf("KV ZAP DUMP %q: %w", k, derr)
			}
			if dumpRep.IsNull() {
				continue // key expired between SCAN and DUMP
			}
			val, serr := dumpRep.String()
			if serr != nil {
				_ = gz.Close()
				return 0, fmt.Errorf("KV ZAP DUMP %q decode: %w", k, serr)
			}
			var pttlMS int64
			if pttlRep, perr := zc.Do(ctx, "PTTL", k); perr == nil {
				if n, nerr := pttlRep.Int64(); nerr == nil && n > 0 {
					pttlMS = n
				}
			}
			if err := enc.Encode(kvDumpRecord{
				Key:    k,
				PTTLMS: pttlMS,
				Dump:   base64.StdEncoding.EncodeToString([]byte(val)),
			}); err != nil {
				_ = gz.Close()
				return 0, err
			}
			count++
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	if err := gz.Close(); err != nil {
		return 0, err
	}
	return count, out.Sync()
}

func decodeZAPScanReply(rep kvdriver.ZAPCmdReply) (uint64, []string, error) {
	if rep.Value.Kind != kvdriver.ZAPValArray || len(rep.Value.Array) != 2 {
		return 0, nil, fmt.Errorf("unexpected SCAN reply kind=0x%02x len=%d", rep.Value.Kind, len(rep.Value.Array))
	}
	var cursor uint64
	curVal := rep.Value.Array[0]
	switch curVal.Kind {
	case kvdriver.ZAPValInt64:
		if curVal.Int < 0 {
			return 0, nil, fmt.Errorf("negative SCAN cursor %d", curVal.Int)
		}
		cursor = uint64(curVal.Int)
	case kvdriver.ZAPValString:
		v, err := strconv.ParseUint(string(curVal.Bytes), 10, 64)
		if err != nil {
			return 0, nil, fmt.Errorf("invalid SCAN cursor %q: %w", string(curVal.Bytes), err)
		}
		cursor = v
	default:
		return 0, nil, fmt.Errorf("invalid SCAN cursor kind=0x%02x", curVal.Kind)
	}
	keysVal := rep.Value.Array[1]
	if keysVal.Kind == kvdriver.ZAPValNull {
		return cursor, nil, nil
	}
	if keysVal.Kind != kvdriver.ZAPValArray {
		return 0, nil, fmt.Errorf("invalid SCAN keys kind=0x%02x", keysVal.Kind)
	}
	keys := make([]string, 0, len(keysVal.Array))
	for _, kv := range keysVal.Array {
		if kv.Kind == kvdriver.ZAPValString {
			keys = append(keys, string(kv.Bytes))
		}
	}
	return cursor, keys, nil
}

func normalizeBackupKVURL(raw string) (normURL string, isZT bool) {
	norm := strings.TrimSpace(raw)
	defaultScheme := "kv"
	defaultPort := "6381"
	switch {
	case kvdriver.IsZAPURL(norm):
		// Preserve zap+pq://, zap+purepq://, zap:// verbatim for ZAP/hanzokv v9.23+.
		defaultScheme = "zap+pq"
		defaultPort = "9653"
		if s, ok := cloudzt.ServiceName(norm); ok && strings.EqualFold(s, "hanzod") {
			defaultPort = "9182"
		}
	case strings.HasPrefix(norm, "redis://"):
		norm = "kv://" + strings.TrimPrefix(norm, "redis://")
	case strings.HasPrefix(norm, "rediss://"):
		norm = "kvs://" + strings.TrimPrefix(norm, "rediss://")
	}
	normURL, _, isZT = cloudzt.NormalizeURL(norm, defaultScheme, defaultPort)
	return normURL, isZT
}

func parseBackupKVURL(raw string) (*kvc.Options, error) {
	normURL, isZT := normalizeBackupKVURL(raw)
	opt, err := kvc.ParseURL(normURL)
	if err != nil {
		return nil, err
	}
	if isZT {
		opt.Dialer = cloudzt.DialAddr
	}
	if opt.TLSConfig != nil {
		tlsCfg, err := pq.EnforceTLS(opt.TLSConfig)
		if err != nil {
			return nil, err
		}
		opt.TLSConfig = tlsCfg
	}
	opt.DialTimeout = 5 * time.Second
	opt.ReadTimeout = 30 * time.Second
	opt.WriteTimeout = 30 * time.Second
	return opt, nil
}
