package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
	"hanzo.ai/namespace"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilexec "k8s.io/client-go/util/exec"
)

const (
	defaultSandboxS3Bucket = "hanzo-sandboxes"
	s3WorkspaceTimeout     = 5 * time.Minute
	s3VolumeExt            = ".tar"
)

// zstdMagic is the 4-byte RFC 8878 frame magic header for zstd streams.
var zstdMagic = [4]byte{0x28, 0xb5, 0x2f, 0xfd}

// useS3 reports whether this runtime stores persistent sandbox workspaces
// natively in S3 (with ephemeral emptyDir mounts on pods and zero PVCs).
func (r *runtime) useS3() bool { return r != nil && r.s3Native }

func (r *runtime) s3Store() object.Store {
	if r != nil && r.s3 != nil {
		return r.s3
	}
	return object.Default()
}

func (r *runtime) s3BucketName() string {
	if r != nil && strings.TrimSpace(r.s3Bucket) != "" {
		return strings.TrimSpace(r.s3Bucket)
	}
	return env.Or("SANDBOX_S3_BUCKET", defaultSandboxS3Bucket)
}

func s3OrgPrefix(org string) string {
	if k := orgKey(org); k != "" {
		return k
	}
	if s := slug(org); s != "" {
		return s
	}
	return "default"
}

func (r *runtime) s3Key(m Sandbox) string {
	return "volumes/" + s3OrgPrefix(m.Org) + "/" + m.Volume + s3VolumeExt
}

// s3Prefetch holds an in-flight S3 workspace open started concurrently with
// pod scheduling/boot so fresh workspaces add 0ms and warm resumes start
// streaming into the container the instant it reaches Running.
type s3Prefetch struct {
	done chan struct{}
	body *object.Body
	err  error
}

func (r *runtime) prefetchS3Volume(ctx context.Context, m Sandbox) *s3Prefetch {
	if !r.useS3() || m.Volume == "" || r.str == nil {
		return nil
	}
	p := &s3Prefetch{done: make(chan struct{})}
	go func() {
		defer close(p.done)
		openCtx, cancel := context.WithTimeout(ctx, s3WorkspaceTimeout)
		defer cancel()
		p.body, p.err = r.s3Store().Open(openCtx, r.s3BucketName(), r.s3Key(m), object.Get{})
	}()
	return p
}

func (p *s3Prefetch) close() {
	if p == nil {
		return
	}
	go func() {
		<-p.done
		if p.body != nil {
			_ = p.body.Close()
		}
	}()
}

// restoreS3Volume hydrates a sandbox's emptyDir workdir from its S3 archive
// right after the pod enters Running. A missing bucket or object is a brand-new
// workspace and returns nil immediately. Supports both zstd (fast default) and
// gzip archives transparently via magic-byte detection.
func (r *runtime) restoreS3Volume(ctx context.Context, m Sandbox, pref *s3Prefetch) error {
	if !r.useS3() || m.Volume == "" || r.str == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, s3WorkspaceTimeout)
	defer cancel()

	var (
		body *object.Body
		err  error
	)
	if pref != nil {
		select {
		case <-pref.done:
			body, err = pref.body, pref.err
		case <-ctx.Done():
			pref.close()
			return ctx.Err()
		}
	} else {
		body, err = r.s3Store().Open(ctx, r.s3BucketName(), r.s3Key(m), object.Get{})
	}
	if object.Absent(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open workspace archive from s3: %w", err)
	}
	defer body.Close()

	br := bufio.NewReaderSize(body, 64*1024)
	hdr, perr := br.Peek(4)
	if perr != nil && !errors.Is(perr, io.EOF) && !errors.Is(perr, bufio.ErrBufferFull) {
		return fmt.Errorf("peek workspace archive header: %w", perr)
	}
	if len(hdr) == 0 {
		return nil
	}

	q := shellQuote(workdirFor(m.Class))
	var cmd []string
	if len(hdr) >= 4 && hdr[0] == zstdMagic[0] && hdr[1] == zstdMagic[1] && hdr[2] == zstdMagic[2] && hdr[3] == zstdMagic[3] {
		cmd = []string{"sh", "-c", "mkdir -p -- " + q + " && zstd -dc | tar -xf - -C " + q}
	} else {
		cmd = []string{"sh", "-c", "mkdir -p -- " + q + " && tar -xzf - -C " + q}
	}

	var stderr capped
	if err := r.str.stream(ctx, r.ns, m.Pod, cmd, br, io.Discard, &stderr); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("restore workspace archive: %w: %s", err, msg)
		}
		return fmt.Errorf("restore workspace archive: %w", err)
	}
	return nil
}

// countingWriter wraps an io.Writer and counts total bytes written.
type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

// snapshotS3Volume streams the running pod's workdir compressed with zstd -1 -T0
// (falling back to gzip -1 when zstd is not installed in the image) directly
// into a single atomic S3 PutObject (zero extra Copy/Delete round trips).
//
// Atomicity: pw.Close() (clean EOF) is ONLY called when tar + compressor exit
// cleanly with non-zero bytes written. Any error calls pw.CloseWithError(err),
// causing the S3/local driver to abort the upload without overwriting the prior
// committed archive.
//
// If the pod is already gone or not Running (for example, an evicted pod being
// parked by the reaper), snapshotS3Volume returns nil without touching the
// previously committed archive.
func (r *runtime) snapshotS3Volume(ctx context.Context, m Sandbox) error {
	r, err := r.on(ctx, m)
	if err != nil {
		return err
	}
	if !r.useS3() || m.Volume == "" || r.str == nil {
		return nil
	}
	if m.Runtime == hanzoVMClass && r.vm != nil {
		return nil
	}
	obj, err := r.pods().Get(ctx, m.Pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get pod for workspace snapshot: %w", err)
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	if phase != "Running" {
		return nil
	}

	snapCtx, cancel := context.WithTimeout(ctx, s3WorkspaceTimeout)
	defer cancel()

	store := r.s3Store()
	bucket := r.s3BucketName()
	if err := r.s3Made.Ensure(snapCtx, store, bucket); err != nil {
		return fmt.Errorf("ensure sandbox s3 bucket %q: %w", bucket, err)
	}

	key := r.s3Key(m)
	meta := map[string]string{
		"org":     s3OrgPrefix(m.Org),
		"project": slug(m.Project),
		"volume":  m.Volume,
		"leased":  time.Now().UTC().Format(time.DateOnly),
	}

	pr, pw := io.Pipe()
	cw := &countingWriter{w: pw}
	var stderr capped
	streamDone := make(chan error, 1)
	go func() {
		q := shellQuote(workdirFor(m.Class))
		// Stream tar into multi-threaded zstd -1 when present (500+ MB/s) or
		// gzip -1 otherwise, propagating tar's real exit code cleanly in POSIX sh.
		script := "mkdir -p -- " + q +
			` && rcfile="/tmp/.s3tar.$$"` +
			` && (tar -cf - -C ` + q + ` .; echo $? >"$rcfile") | { if command -v zstd >/dev/null 2>&1; then zstd -1 -T0 -q; else gzip -1; fi; }` +
			` && rc=$(cat "$rcfile" 2>/dev/null || echo 1)` +
			` && rm -f "$rcfile"` +
			` && { [ "$rc" -eq 0 ] || [ "$rc" -eq 1 ]; }`
		serr := r.str.stream(snapCtx, r.ns, m.Pod, []string{"sh", "-c", script}, nil, cw, &stderr)
		var code utilexec.CodeExitError
		if serr != nil && asCodeExit(serr, &code) && code.Code == 1 && cw.n.Load() > 0 {
			serr = nil
		}
		if serr == nil && cw.n.Load() == 0 {
			serr = errors.New("empty archive stream")
		}
		if serr != nil {
			_ = pw.CloseWithError(serr)
		} else {
			_ = pw.Close()
		}
		streamDone <- serr
	}()

	_, putErr := store.Put(snapCtx, bucket, key, pr, -1, object.Put{
		ContentType: "application/octet-stream",
		Meta:        meta,
	})
	_ = pr.Close()
	streamErr := <-streamDone

	if streamErr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("archive workspace: %w: %s", streamErr, msg)
		}
		return fmt.Errorf("archive workspace: %w", streamErr)
	}
	if putErr != nil {
		return fmt.Errorf("upload workspace archive to s3: %w", putErr)
	}
	return nil
}

// purgeS3Volume deletes a sandbox workspace archive from S3. Missing bucket or
// object is treated as already purged.
func (r *runtime) purgeS3Volume(ctx context.Context, m Sandbox) error {
	if !r.useS3() || m.Volume == "" {
		return nil
	}
	err := r.s3Store().Remove(ctx, r.s3BucketName(), r.s3Key(m))
	if object.Absent(err) {
		return nil
	}
	return err
}

// reclaimS3 removes cold unattached S3 workspace archives for orgs this replica
// owns whose last modification and lease date are older than diskCold.
func reclaimS3(ctx context.Context, s *cloud.Service[state]) {
	rt := s.State.rt
	if !rt.useS3() || s.State.stores == nil {
		return
	}
	store := rt.s3Store()
	bucket := rt.s3BucketName()
	cutoff := time.Now().UTC().Add(-diskCold)

	_ = s.State.stores.EachOwned(func(ns namespace.Namespace, st *Store, openErr error) {
		if ctx.Err() != nil || openErr != nil || !s.State.stores.Owned(ns) {
			return
		}
		rows, err := st.Rows(ctx, ns.ID())
		if err != nil {
			s.Log.Warn("reap: list rows for s3 workspace reclaim", "namespace", ns, "err", err)
			return
		}
		active := make(map[string]bool, len(rows))
		for _, m := range rows {
			if m.Volume != "" {
				active[m.Volume] = true
			}
		}
		prefix := "volumes/" + ns.ID() + "/"
		for obj, lerr := range store.List(ctx, bucket, object.List{Prefix: prefix}) {
			if lerr != nil {
				if !object.Absent(lerr) {
					s.Log.Warn("reap: list s3 workspaces", "prefix", prefix, "err", lerr)
				}
				return
			}
			if obj.Dir {
				continue
			}
			name := strings.TrimPrefix(obj.Key, prefix)
			vol, ok := strings.CutSuffix(name, s3VolumeExt)
			if !ok {
				vol, ok = strings.CutSuffix(name, ".tar.gz")
			}
			if !ok || vol == "" || active[vol] {
				continue
			}
			if obj.Modified.IsZero() || obj.Modified.After(cutoff) {
				continue
			}
			if leased := obj.Meta["leased"]; leased != "" {
				if when, perr := time.Parse(time.DateOnly, leased); perr == nil && when.After(cutoff) {
					continue
				}
			}
			if !s.State.stores.Owned(ns) {
				return
			}
			if rerr := store.Remove(ctx, bucket, obj.Key); rerr != nil && !object.Absent(rerr) {
				s.Log.Warn("reap: reclaim s3 workspace", "key", obj.Key, "err", rerr)
				continue
			}
			s.Log.Info("reclaimed cold s3 sandbox workspace", "key", obj.Key, "modified", obj.Modified.Format(time.RFC3339))
		}
	})
}
