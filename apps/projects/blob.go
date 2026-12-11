package projects

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/apps/sites"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
)

// Deploy artifact guards. A builder one-click deploy ships a small tar(.gz) of
// the built site through the API (bounded by the app/gateway BodyLimit); large
// sites use the git/CI path that syncs to S3 directly and never streams bytes
// through this handler.
const (
	maxFiles      = 5000      // total entries in one deploy artifact
	maxFileBytes  = 64 << 20  // per-file cap (64 MiB)
	maxTotalBytes = 512 << 20 // total uncompressed cap (512 MiB)
	// uploadWorkers bounds the maximum parallel S3 object writes inside
	// uploadSite (overridable via CLOUD_PROJECTS_UPLOAD_WORKERS, clamped to
	// [1, uploadWorkers]). The adaptive limiter halves active concurrency on
	// S3 5xx/timeouts/high latency and recovers gradually on consecutive
	// fast successes.
	uploadWorkers       = 16
	uploadSlowThreshold = 2 * time.Second
	uploadMaxRetries    = 3
	uploadRetryBase     = 50 * time.Millisecond
)

// configuredUploadWorkers reads CLOUD_PROJECTS_UPLOAD_WORKERS and clamps it to
// [1, uploadWorkers], falling back to uploadWorkers when unset or malformed.
func configuredUploadWorkers() int {
	raw := strings.TrimSpace(env.Or("CLOUD_PROJECTS_UPLOAD_WORKERS", ""))
	if raw == "" {
		return uploadWorkers
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return uploadWorkers
	}
	if n > uploadWorkers {
		return uploadWorkers
	}
	return n
}

// blobStore writes a project's built static files into the object store under a
// deterministic prefix and serves them publicly. The store itself is the ONE
// process-wide path (sdk/object, the SAME store the /v1/s3 file-manager and the
// whole cloud binary use); blobStore adds only the projects-specific bucket on top.
type blobStore struct {
	store          object.Store
	bucket         string
	made           object.Made
	uploadWorkers  int                        // configurable upper bound [1..uploadWorkers]; 0 => configuredUploadWorkers()
	slowThreshold  time.Duration              // latency above which adaptive concurrency halves; 0 => uploadSlowThreshold
	retryBase      time.Duration              // base backoff for transient S3 retries; 0 => uploadRetryBase
	edgeConfigured func(context.Context) bool // reports whether edge cache purge is configured; nil => false (fail-safe)
}

func (b *blobStore) isEdgeConfigured(ctx context.Context) bool {
	if b.edgeConfigured == nil {
		return false
	}
	return b.edgeConfigured(ctx)
}

// objects is the object store the blob store keeps sites in: the process's own
// (sdk/object). A var so a test stands a double in.
var objects = object.Default

func openBlobStore() *blobStore {
	return &blobStore{
		store:         objects(),
		bucket:        env.Or("CLOUD_PROJECTS_BUCKET", "hanzo-sites"),
		uploadWorkers: configuredUploadWorkers(),
	}
}

func (b *blobStore) maxUploadWorkers() int {
	if b.uploadWorkers <= 0 {
		return configuredUploadWorkers()
	}
	if b.uploadWorkers > uploadWorkers {
		return uploadWorkers
	}
	return b.uploadWorkers
}

func (b *blobStore) uploadSlowLimit() time.Duration {
	if b.slowThreshold > 0 {
		return b.slowThreshold
	}
	return uploadSlowThreshold
}

func (b *blobStore) uploadRetryDelay() time.Duration {
	if b.retryBase > 0 {
		return b.retryBase
	}
	return uploadRetryBase
}

// configured reports whether the object store can be opened here; a production
// process with none configured answers false and its deploys refuse.
func (b *blobStore) configured() bool { return object.Usable(b.store) == nil }

// sitePrefix is the deterministic S3 key prefix for a project's current live site:
// "<namespace>/<slug>" (namespace.go). Both are validated slugs and a slug is
// unique across every org, so the join is unambiguous and globally unique. The canonical PUBLIC
// URL of a deployed site is siteURL (the pretty <slug>.<apex> host the sites edge
// serves), not a raw S3 URL — this only names the storage layout.
func sitePrefix(namespace, slug string) string { return namespace + "/" + slug }

// site is the in-memory representation of a deploy artifact: relative path →
// bytes. walkTarGz produces it; uploadSite consumes it. Splitting the tar walk
// from the S3 put makes the parsing/guards unit-testable without S3.
type site struct {
	files map[string][]byte
	bytes int64
}

// walkTarGz parses a tar, optionally gzip-compressed, into a normalized
// path→bytes map. It enforces the artifact guards and rejects path traversal
// ("..", absolute, or escaping entries). Directory and non-regular entries are
// skipped. A leading single top-level directory (e.g. "dist/") is NOT stripped
// here — callers that build the artifact decide the layout; the builder ships
// files at the root and CI ships dist/* at the root via `tar -C dist`.
func walkTarGz(r io.Reader) (*site, error) {
	br := bufioPeek(r)
	var tr *tar.Reader
	if isGzip(br.head) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("gzip: %w", err)
		}
		defer func() { _ = zr.Close() }()
		tr = tar.NewReader(zr)
	} else {
		tr = tar.NewReader(br)
	}

	out := &site{files: make(map[string][]byte)}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		clean, ok := safeRel(hdr.Name)
		if !ok {
			return nil, fmt.Errorf("unsafe path in artifact: %q", hdr.Name)
		}
		if clean == "" {
			continue
		}
		if hdr.Size > maxFileBytes {
			return nil, fmt.Errorf("file %q exceeds %d bytes", clean, maxFileBytes)
		}
		if len(out.files) >= maxFiles {
			return nil, fmt.Errorf("artifact exceeds %d files", maxFiles)
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxFileBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", clean, err)
		}
		if int64(len(data)) > maxFileBytes {
			return nil, fmt.Errorf("file %q exceeds %d bytes", clean, maxFileBytes)
		}
		out.bytes += int64(len(data))
		if out.bytes > maxTotalBytes {
			return nil, fmt.Errorf("artifact exceeds %d bytes total", maxTotalBytes)
		}
		out.files[clean] = data
	}
	return finalizeSite(out)
}

// walkArtifact parses a deploy artifact in EITHER zip or tar(.gz) form into the
// normalized site map. ZIP is what a browser file-upload naturally produces;
// tar.gz is what the CLI/builder ships. One deploy contract (index.html at the
// root, the same size/traversal guards, the same single-wrapper normalization),
// two container formats — the caller never has to know which it received.
func walkArtifact(raw []byte) (*site, error) {
	if isZip(raw) {
		return walkZip(raw)
	}
	return walkTarGz(bytes.NewReader(raw))
}

// isZip reports whether raw begins with a ZIP local-file/central-directory/EOCD
// signature ("PK\x03\x04", "PK\x05\x06", or "PK\x07\x08"). A POSIX tar has no
// leading magic (its "ustar" marker sits at offset 257) and gzip starts 0x1f 0x8b,
// so anything that is not a ZIP falls through to the tar(.gz) walker.
func isZip(raw []byte) bool {
	return len(raw) >= 4 && raw[0] == 'P' && raw[1] == 'K' &&
		(raw[2] == 0x03 || raw[2] == 0x05 || raw[2] == 0x07)
}

// walkZip parses a ZIP archive into the normalized path→bytes map, enforcing the
// SAME guards as walkTarGz (path traversal, per-file + total budgets, file count)
// and finalizing with the same contract (single-wrapper strip + index.html at
// root). The declared uncompressed size is advisory (a crafted header can lie),
// so the real cap is enforced on the bytes actually read via LimitReader.
func walkZip(raw []byte) (*site, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("zip: %w", err)
	}
	out := &site{files: make(map[string][]byte)}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		clean, ok := safeRel(f.Name)
		if !ok {
			return nil, fmt.Errorf("unsafe path in artifact: %q", f.Name)
		}
		if clean == "" {
			continue
		}
		if f.UncompressedSize64 > maxFileBytes {
			return nil, fmt.Errorf("file %q exceeds %d bytes", clean, maxFileBytes)
		}
		if len(out.files) >= maxFiles {
			return nil, fmt.Errorf("artifact exceeds %d files", maxFiles)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("open %q: %w", clean, err)
		}
		data, err := io.ReadAll(io.LimitReader(rc, maxFileBytes+1))
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", clean, err)
		}
		if int64(len(data)) > maxFileBytes {
			return nil, fmt.Errorf("file %q exceeds %d bytes", clean, maxFileBytes)
		}
		out.bytes += int64(len(data))
		if out.bytes > maxTotalBytes {
			return nil, fmt.Errorf("artifact exceeds %d bytes total", maxTotalBytes)
		}
		out.files[clean] = data
	}
	return finalizeSite(out)
}

// finalizeSite normalizes a freshly-walked artifact and enforces the deploy
// contract, shared by every container format so the contract is identical: it
// strips a single wrapping top-level directory when present (a zip/tar made from
// a project FOLDER), then requires a non-empty artifact with index.html at the
// root. One finalize step; the format walkers only produce the raw file map.
func finalizeSite(out *site) (*site, error) {
	if len(out.files) == 0 {
		return nil, errors.New("artifact contains no files")
	}
	stripSingleRoot(out)
	if _, ok := out.files["index.html"]; !ok {
		return nil, errors.New("artifact missing index.html at root")
	}
	return out, nil
}

// stripSingleRoot removes a single common top-level directory prefix IFF every
// file lives under it AND that directory holds index.html — the natural shape of
// a zip made by compressing a project folder (e.g. "dist/index.html" →
// "index.html"). If files already sit at the root, if there are multiple
// top-level entries, or if the wrapper has no index.html, nothing is stripped and
// the artifact is used verbatim (an honest "missing index.html" follows when it
// truly has none).
func stripSingleRoot(out *site) {
	if _, ok := out.files["index.html"]; ok {
		return // already rooted — never strip
	}
	root := ""
	for name := range out.files {
		before, _, ok := strings.Cut(name, "/")
		if !ok {
			return // a root-level file that isn't index.html — not a single wrapper
		}
		top := before
		if root == "" {
			root = top
		} else if top != root {
			return // more than one top-level directory — nothing to strip
		}
	}
	if root == "" {
		return
	}
	prefix := root + "/"
	if _, ok := out.files[prefix+"index.html"]; !ok {
		return // the single wrapper has no index.html — don't strip
	}
	stripped := make(map[string][]byte, len(out.files))
	for name, data := range out.files {
		stripped[strings.TrimPrefix(name, prefix)] = data
	}
	out.files = stripped
}

// isPlainMD5ETag reports whether etag is a verified single-part 32-hex
// lowercase MD5 digest. Multipart ETags (containing "-") and SSE-KMS/encrypted
// or non-32-hex ETags are never plain MD5 content hashes and are rejected so
// incremental skip never trusts them.
func isPlainMD5ETag(etag string) (string, bool) {
	s := strings.Trim(strings.TrimSpace(etag), `"`)
	if len(s) != 32 || strings.ContainsRune(s, '-') {
		return "", false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", false
		}
	}
	return s, true
}

// matchesStoredObject reports whether a stored object listing entry proves the
// store already holds data byte-for-byte. Only a verified single-part 32-hex
// lowercase MD5 matching the local file's MD5 AND exact byte size qualifies.
func matchesStoredObject(o projectsObject, data []byte) bool {
	if o.Size != int64(len(data)) {
		return false
	}
	etag, ok := isPlainMD5ETag(o.ETag)
	if !ok {
		return false
	}
	sum := md5.Sum(data)
	return etag == hex.EncodeToString(sum[:])
}

// isTransientUploadErr reports whether err looks like a retryable S3 5xx,
// throttling, or network timeout error rather than a caller cancellation or
// permanent permission/request error.
func isTransientUploadErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, token := range []string{
		"500", "502", "503", "504", "429",
		"serviceunavailable", "service unavailable",
		"slowdown", "slow down", "throttl",
		"internalerror", "internal error",
		"requesttimeout", "too many requests",
		"bad gateway", "gateway timeout",
	} {
		if strings.Contains(msg, token) {
			return true
		}
	}
	return false
}

// adaptiveLimiter implements AIMD concurrency backpressure for object uploads:
// it starts at an upper bound <= maxLimit, halves the active limit on S3 5xx /
// timeout / high-latency signals, and recovers +1 after a full window of
// consecutive fast successes. Context cancellation wakes all waiters cleanly.
type adaptiveLimiter struct {
	mu          sync.Mutex
	cond        *sync.Cond
	maxLimit    int
	limit       int
	inFlight    int
	okStreak    int
	maxObserved int
	minLimit    int
}

func newAdaptiveLimiter(maxLimit int) *adaptiveLimiter {
	if maxLimit < 1 {
		maxLimit = 1
	}
	l := &adaptiveLimiter{
		maxLimit: maxLimit,
		limit:    maxLimit,
		minLimit: maxLimit,
	}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func (l *adaptiveLimiter) acquire(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	stop := context.AfterFunc(ctx, func() {
		l.mu.Lock()
		l.cond.Broadcast()
		l.mu.Unlock()
	})
	defer stop()

	l.mu.Lock()
	defer l.mu.Unlock()
	for l.inFlight >= l.limit && ctx.Err() == nil {
		l.cond.Wait()
	}
	if ctx.Err() != nil {
		return false
	}
	l.inFlight++
	if l.inFlight > l.maxObserved {
		l.maxObserved = l.inFlight
	}
	return true
}

func (l *adaptiveLimiter) release(throttled bool) {
	l.mu.Lock()
	l.inFlight--
	if throttled {
		l.okStreak = 0
		next := max(1, l.limit/2)
		if next < l.limit {
			l.limit = next
			if l.limit < l.minLimit {
				l.minLimit = l.limit
			}
		}
	} else {
		l.okStreak++
		if l.limit < l.maxLimit && l.okStreak >= l.limit {
			l.limit++
			l.okStreak = 0
		}
	}
	l.cond.Broadcast()
	l.mu.Unlock()
}

func (l *adaptiveLimiter) stats() (limit, minLimit, maxObserved int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit, l.minLimit, l.maxObserved
}

// uploadSite updates the project's live prefix with the artifact's files: it
// diffs against the prefix's current S3 listing (skipping only objects with a
// verified single-part 32-hex lowercase MD5 ETag and matching byte size),
// writes missing or changed files with a bounded adaptive worker pool
// (non-HTML assets before HTML pages) using the canonical MIME type
// (sites.ContentType) and Cache-Control policy (sites.CacheControlFor),
// verifies every manifest key is present in the store, and reconciles the
// prefix so removed pages stop serving immediately while dropped fingerprinted
// chunks remain retained for graceAge (36 h) for open tabs. htmlOverride is the
// project's optional per-project HTML/document TTL override (empty = honest
// default). Returns the file count and total bytes of the release.
func (b *blobStore) uploadSite(ctx context.Context, namespace, slug, htmlOverride string, st *site) (prefix string, files int, total int64, err error) {
	if err := b.ensureBucket(ctx); err != nil {
		return "", 0, 0, err
	}
	prefix = sitePrefix(namespace, slug)

	// Best-effort pre-list for content-addressed/ETag incremental skip. If the
	// listing fails (other than caller cancellation), fall through to uploading
	// every file so a transient list hiccup never blocks a deploy.
	existing := make(map[string]projectsObject)
	if held, listErr := listPrefix(ctx, b.store, b.bucket, prefix); listErr == nil {
		for _, o := range held {
			existing[o.Key] = o
		}
	} else if ctx.Err() != nil {
		return "", 0, 0, fmt.Errorf("list prefix: %w", ctx.Err())
	}

	keep := make(map[string]bool, len(st.files))
	manifest := make([]string, 0, len(st.files))
	var assets, pages []string
	for rel, data := range st.files {
		keep[rel] = true
		manifest = append(manifest, rel)
		files++
		total += int64(len(data))
		if o, ok := existing[rel]; ok && matchesStoredObject(o, data) {
			continue
		}
		lower := strings.ToLower(rel)
		if strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".htm") {
			pages = append(pages, rel)
		} else {
			assets = append(assets, rel)
		}
	}
	sort.Strings(assets)
	sort.Strings(pages)

	limiter := newAdaptiveLimiter(b.maxUploadWorkers())
	slowLimit := b.uploadSlowLimit()
	retryBase := b.uploadRetryDelay()

	edgePurge := b.isEdgeConfigured(ctx)
	putOne := func(pctx context.Context, rel string) error {
		if err := pctx.Err(); err != nil {
			return err
		}
		data := st.files[rel]
		key := prefix + "/" + rel
		ct := sites.ContentType(rel)
		if ct == "" {
			ct = "application/octet-stream"
		}
		_, err := b.store.Put(pctx, b.bucket, key, bytes.NewReader(data), int64(len(data)),
			object.Put{ContentType: ct, CacheControl: sites.CacheControlForEdge(rel, htmlOverride, edgePurge)})
		if err != nil {
			return fmt.Errorf("put %q: %w", key, err)
		}
		return nil
	}

	// Upload non-HTML assets before HTML documents so a mid-upload failure never
	// exposes a new page pointing at missing scripts or stylesheets. Share one
	// adaptive limiter across both phases so backpressure persists across them.
	if err := uploadBatchAdaptive(ctx, assets, limiter, slowLimit, retryBase, putOne); err != nil {
		return "", 0, 0, err
	}
	if err := uploadBatchAdaptive(ctx, pages, limiter, slowLimit, retryBase, putOne); err != nil {
		return "", 0, 0, err
	}

	// Verify the release is whole in object storage before reconciling or
	// letting publishSite flip the project live.
	heldAfter, err := listPrefix(ctx, b.store, b.bucket, prefix)
	if err != nil {
		return "", 0, 0, fmt.Errorf("verify prefix: %w", err)
	}
	if missing := absent(manifest, heldAfter); len(missing) > 0 {
		shown := strings.Join(missing[:min(len(missing), 10)], ", ")
		if len(missing) > 10 {
			shown += ", …"
		}
		return "", 0, 0, fmt.Errorf("verify upload: %d of %d keys missing from store: %s", len(missing), len(manifest), shown)
	}
	if _, err := tidy(ctx, b.store, b.bucket, prefix, heldAfter, keep); err != nil {
		return "", 0, 0, fmt.Errorf("reconcile prefix: %w", err)
	}
	return prefix, files, total, nil
}

// uploadBatchAdaptive runs do over keys bounded by limiter's adaptive ceiling.
// Transient S3 5xx/throttle/timeout errors halve concurrency and retry up to
// uploadMaxRetries with bounded backoff; high-latency writes also halve
// concurrency; consecutive fast successes recover concurrency +1 up to max.
// Non-transient failures or parent ctx cancellation cancel siblings and return
// cleanly after waiting for all workers.
func uploadBatchAdaptive(
	ctx context.Context,
	keys []string,
	limiter *adaptiveLimiter,
	slowThreshold time.Duration,
	retryBase time.Duration,
	do func(context.Context, string) error,
) error {
	if len(keys) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	workers := limiter.maxLimit
	if workers > len(keys) {
		workers = len(keys)
	}
	bctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		next  atomic.Int64
		mu    sync.Mutex
		first error
		wg    sync.WaitGroup
	)
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if bctx.Err() != nil {
					return
				}
				i := int(next.Add(1) - 1)
				if i >= len(keys) {
					return
				}
				key := keys[i]
				var err error
				for attempt := range uploadMaxRetries {
					if !limiter.acquire(bctx) {
						return
					}
					start := time.Now()
					err = do(bctx, key)
					elapsed := time.Since(start)
					transient := err != nil && bctx.Err() == nil && isTransientUploadErr(err)
					throttled := transient || (err == nil && slowThreshold > 0 && elapsed > slowThreshold)
					limiter.release(throttled)
					if err == nil {
						break
					}
					if !transient || attempt == uploadMaxRetries-1 {
						break
					}
					backoff := retryBase << attempt
					timer := time.NewTimer(backoff)
					select {
					case <-bctx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
				}
				if err != nil {
					mu.Lock()
					if first == nil {
						first = err
						cancel()
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

// ensureBucket creates the projects bucket if absent. It installs no policy: the
// bucket is private. A site is served by the sites edge, which reads it with the
// platform's credential and applies the project's own visibility, so an
// anonymous read on the bucket would only expose private projects past that rule.
func (b *blobStore) ensureBucket(ctx context.Context) error {
	if err := b.made.Ensure(ctx, b.store, b.bucket); err != nil {
		return fmt.Errorf("make bucket: %w", err)
	}
	return nil
}

// purgePrefix removes every object under prefix so a redeploy never leaves stale
// files behind (a deploy is the full site, not a diff).
//
// A prefix must actually SCOPE the delete. Empty or "/" would list — and remove —
// the entire bucket, so the ONE primitive that deletes objects refuses it here
// rather than trusting every caller to have computed a real one. That matters now
// that retention passes a prefix READ FROM A ROW (pruneReleases) and not only
// values computed on the spot: one bad row must not become a bucket wipe.
func purgePrefix(ctx context.Context, store object.Store, bucket, prefix string) error {
	if strings.Trim(prefix, "/") == "" {
		return fmt.Errorf("purge: refusing an unscoped prefix %q", prefix)
	}
	var keys []string
	for obj, err := range store.List(ctx, bucket, object.List{Prefix: prefix + "/"}) {
		if err != nil {
			return fmt.Errorf("purge: list %s: %w", prefix, err)
		}
		keys = append(keys, obj.Key)
	}
	return store.RemoveMany(ctx, bucket, keys)
}

// safeRel normalizes a tar entry name to a clean relative path or rejects it.
// Rejects absolute paths and any path that escapes the root via "..".
func safeRel(name string) (string, bool) {
	n := strings.TrimPrefix(strings.ReplaceAll(name, `\`, "/"), "./")
	if n == "" || n == "." {
		return "", true
	}
	if strings.HasPrefix(n, "/") {
		return "", false
	}
	clean := path.Clean(n)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

// ---- tiny gzip sniff (avoid forcing callers to know the encoding) ----

type peekReader struct {
	head []byte
	r    io.Reader
	used bool
}

func bufioPeek(r io.Reader) *peekReader {
	head := make([]byte, 2)
	n, _ := io.ReadFull(r, head)
	return &peekReader{head: head[:n], r: r}
}

func (p *peekReader) Read(b []byte) (int, error) {
	if !p.used && len(p.head) > 0 {
		n := copy(b, p.head)
		p.head = p.head[n:]
		if len(p.head) == 0 {
			p.used = true
		}
		return n, nil
	}
	return p.r.Read(b)
}

func isGzip(head []byte) bool { return len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b }
