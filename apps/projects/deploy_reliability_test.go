package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/object"
	"zap-proto.io/zip"
)

// instrumentedS3 wraps fakeS3 to observe parallel Put concurrency and inject
// deterministic mid-upload cancellations or dropped keys for verification tests.
type instrumentedS3 struct {
	*fakeS3

	putDelay time.Duration

	inFlight    atomic.Int32
	maxInFlight atomic.Int32

	// dropKeySuffix, if non-empty, silently skips writing objects whose key ends
	// with this suffix (Put returns nil, List will not hold it).
	dropKeySuffix atomic.Value // string

	// cancelAt cancels cancelFn once putsSeen reaches cancelAt (>0).
	cancelAt atomic.Int32
	putsSeen atomic.Int32
	cancelMu sync.Mutex
	cancelFn context.CancelFunc
}

func startInstrumentedS3(t *testing.T) *instrumentedS3 {
	t.Helper()
	f := startFakeS3(t)
	ins := &instrumentedS3{fakeS3: f}
	was := objects
	objects = func() object.Store { return ins }
	t.Cleanup(func() { objects = was })
	return ins
}

func (s *instrumentedS3) putCount() int {
	s.fakeS3.mu.Lock()
	defer s.fakeS3.mu.Unlock()
	return s.fakeS3.puts
}

func (s *instrumentedS3) setCancelAfter(n int32, fn context.CancelFunc) {
	s.cancelMu.Lock()
	s.cancelFn = fn
	s.cancelMu.Unlock()
	s.putsSeen.Store(0)
	s.cancelAt.Store(n)
}

func (s *instrumentedS3) Put(ctx context.Context, bucket, key string, r io.Reader, size int64, o object.Put) (object.Info, error) {
	cur := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		prev := s.maxInFlight.Load()
		if cur <= prev || s.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if s.putDelay > 0 {
		select {
		case <-time.After(s.putDelay):
		case <-ctx.Done():
			return object.Info{}, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return object.Info{}, err
	}
	if limit := s.cancelAt.Load(); limit > 0 {
		if seen := s.putsSeen.Add(1); seen >= limit {
			s.cancelMu.Lock()
			fn := s.cancelFn
			s.cancelMu.Unlock()
			if fn != nil {
				fn()
			}
			return object.Info{}, context.Canceled
		}
	}
	if suffix, _ := s.dropKeySuffix.Load().(string); suffix != "" && strings.HasSuffix(key, suffix) {
		_, _ = io.Copy(io.Discard, r)
		return object.Info{Key: key, Size: size}, nil
	}
	return s.fakeS3.Put(ctx, bucket, key, r, size, o)
}

func postZipDeploy(t *testing.T, app *zip.App, org, slug string, raw []byte) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/project/"+slug+"/deploy", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/zip")
	req.Header.Set("X-Org-Id", org)
	req.Header.Set("X-User-Id", "u-"+org)
	res, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("deploy request: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

// TestBoundedParallelArchiveUploadAndAtomicActivation verifies:
//  1. Archive uploads parallelize S3 writes inside uploadSite with a bounded
//     worker pool (1 < max concurrency <= uploadWorkers).
//  2. Activation flips currentDeploymentId only after post-upload verification
//     succeeds; a subsequent upload or verification failure marks the failed
//     deployment "error" and preserves the previous qualified live release.
func TestBoundedParallelArchiveUploadAndAtomicActivation(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ins := startInstrumentedS3(t)
		ins.putDelay = 3 * time.Millisecond
		app := mountApp(t)
		newSite(t, app, "acme", "parallel-site")

		// Build a 128-file ZIP archive (assets + HTML pages).
		filesV1 := make(map[string]string, 128)
		filesV1["index.html"] = "<!doctype html><title>v1</title>"
		for i := range 120 {
			filesV1[fmt.Sprintf("assets/chunk-%03d.js", i)] = fmt.Sprintf("export const n = %d;", i)
		}
		for i := range 7 {
			filesV1[fmt.Sprintf("page-%d.html", i)] = fmt.Sprintf("<h1>page %d v1</h1>", i)
		}

		code, body := postZipDeploy(t, app, "acme", "parallel-site", buildZip(t, filesV1))
		if code != http.StatusOK {
			t.Fatalf("v1 deploy want 200, got %d %s", code, body)
		}
		var d1 projectsDeployment
		if err := json.Unmarshal(body, &d1); err != nil {
			t.Fatalf("decode v1: %v", err)
		}
		if d1.Status != "live" || d1.Files != 128 {
			t.Fatalf("v1 = %+v, want live with 128 files", d1)
		}
		maxC := ins.maxInFlight.Load()
		if maxC <= 1 {
			t.Fatalf("expected parallel S3 writes, got maxInFlight=%d", maxC)
		}
		if int(maxC) > uploadWorkers {
			t.Fatalf("concurrency exceeded worker bound: maxInFlight=%d > uploadWorkers=%d", maxC, uploadWorkers)
		}

		p1, err := mounted.State.store.GetProject(t.Context(), "acme", "parallel-site")
		if err != nil {
			t.Fatal(err)
		}
		if p1.Status != "live" || p1.CurrentDeploy != d1.ID {
			t.Fatalf("after v1: project status=%q currentDeploy=%q want live/%s", p1.Status, p1.CurrentDeploy, d1.ID)
		}

		// Second deploy where the store drops a new file after Put so verification
		// fails: must NOT activate and must preserve d1 as the live release.
		ins.putDelay = 0
		ins.dropKeySuffix.Store("assets/missing-in-store.js")
		filesV2 := map[string]string{
			"index.html":                 "<!doctype html><title>v2-bad</title>",
			"assets/missing-in-store.js": "console.log('dropped')",
		}
		code, body = postZipDeploy(t, app, "acme", "parallel-site", buildZip(t, filesV2))
		if code != http.StatusBadGateway {
			t.Fatalf("verification failure want 502, got %d %s", code, body)
		}
		ins.dropKeySuffix.Store("")

		// Third deploy where Put returns an S3 error: must also preserve d1.
		ins.failPut.Store(true)
		code, body = postZipDeploy(t, app, "acme", "parallel-site", buildZip(t, map[string]string{
			"index.html": "<!doctype html><title>v3-err</title>",
		}))
		if code != http.StatusBadGateway {
			t.Fatalf("put failure want 502, got %d %s", code, body)
		}
		ins.failPut.Store(false)

		pAfter, err := mounted.State.store.GetProject(t.Context(), "acme", "parallel-site")
		if err != nil {
			t.Fatal(err)
		}
		if pAfter.Status != "live" || pAfter.CurrentDeploy != d1.ID {
			t.Fatalf("failed deploys altered live project: status=%q currentDeploy=%q want live/%s",
				pAfter.Status, pAfter.CurrentDeploy, d1.ID)
		}

		deps, err := mounted.State.store.ListDeployments(t.Context(), "acme", pAfter.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(deps) != 3 {
			t.Fatalf("want 3 deployments, got %d", len(deps))
		}
		for _, dep := range deps {
			if dep.Status == "uploading" {
				t.Fatalf("zombie uploading deployment left behind: %+v", dep)
			}
			if dep.ID != d1.ID && dep.Status != "error" {
				t.Fatalf("failed deployment %s status=%q, want error", dep.ID, dep.Status)
			}
		}
		if !strings.Contains(deps[1].Message, "verify upload") {
			t.Fatalf("verification failure message = %q, want mention of verify upload", deps[1].Message)
		}
	})
}

// TestCancelledUploadTransitionsToErrorWithZeroZombies reproduces the exact
// 120s gateway timeout failure mode: ctx cancels mid-upload, and publishSite
// MUST use a detached cleanup context to transition the deployment row from
// "uploading" -> "error" (never leaving a permanent zombie "uploading" row)
// while leaving the previous live deployment intact.
func TestCancelledUploadTransitionsToErrorWithZeroZombies(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ins := startInstrumentedS3(t)
		app := mountApp(t)
		newSite(t, app, "acme", "cancel-site")

		// Seed a healthy v1 live deployment first.
		code, body := postZipDeploy(t, app, "acme", "cancel-site", buildZip(t, map[string]string{
			"index.html": "<!doctype html>v1",
			"app.js":     "console.log(1)",
		}))
		if code != http.StatusOK {
			t.Fatalf("v1 deploy: %d %s", code, body)
		}
		var d1 projectsDeployment
		if err := json.Unmarshal(body, &d1); err != nil {
			t.Fatal(err)
		}

		p, err := mounted.State.store.GetProject(t.Context(), "acme", "cancel-site")
		if err != nil {
			t.Fatal(err)
		}

		// Build a 64-file v2 site and cancel the request context mid-upload.
		st2 := &site{files: make(map[string][]byte, 64)}
		st2.files["index.html"] = []byte("<!doctype html>v2-cancelled")
		for i := range 63 {
			st2.files[fmt.Sprintf("assets/f-%02d.js", i)] = []byte(fmt.Sprintf("export const x = %d;", i))
		}
		upCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ins.putDelay = 2 * time.Millisecond
		ins.setCancelAfter(5, cancel)

		d2, upErr := publishSite(mounted, upCtx, "acme", p, st2, "upload")
		if upErr == nil {
			t.Fatal("expected upload error on cancelled context, got nil")
		}
		if d2.Status != "error" {
			t.Fatalf("returned deployment status = %q, want error", d2.Status)
		}

		// Read back from DB using a fresh context: ZERO uploading rows allowed.
		deps, err := mounted.State.store.ListDeployments(t.Context(), "acme", p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(deps) != 2 {
			t.Fatalf("want 2 deployments, got %d", len(deps))
		}
		for _, dep := range deps {
			if dep.Status == "uploading" {
				t.Fatalf("zombie uploading row persisted after cancellation: %+v", dep)
			}
		}
		gotD2, err := mounted.State.store.GetDeployment(t.Context(), "acme", p.ID, d2.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotD2.Status != "error" {
			t.Fatalf("DB status for cancelled deployment = %q, want error", gotD2.Status)
		}
		if !strings.Contains(gotD2.Message, "canceled") {
			t.Fatalf("DB diagnostic message = %q, want cancellation detail", gotD2.Message)
		}

		// Previous live release is untouched.
		pAfter, err := mounted.State.store.GetProject(t.Context(), "acme", "cancel-site")
		if err != nil {
			t.Fatal(err)
		}
		if pAfter.Status != "live" || pAfter.CurrentDeploy != d1.ID {
			t.Fatalf("cancelled upload touched live project: status=%q currentDeploy=%q want live/%s",
				pAfter.Status, pAfter.CurrentDeploy, d1.ID)
		}
	})
}

// TestAbandonedSessionsExpireWithoutTouchingLiveRelease verifies both the
// periodic sweeper (expireDeployments) and on-enqueue reaping automatically
// mark queued/uploading deployments older than deploySessionTTL (>35m) as
// "error" ("deployment session expired") while preserving currentDeploymentId.
func TestAbandonedSessionsExpireWithoutTouchingLiveRelease(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		_ = startFakeS3(t)
		app := mountApp(t)
		ctx := t.Context()
		newSite(t, app, "acme", "reap-site")

		// Establish a qualified live deployment first.
		code, body := postZipDeploy(t, app, "acme", "reap-site", buildZip(t, map[string]string{
			"index.html": "<!doctype html>live-v1",
		}))
		if code != http.StatusOK {
			t.Fatalf("initial deploy: %d %s", code, body)
		}
		var liveDep projectsDeployment
		if err := json.Unmarshal(body, &liveDep); err != nil {
			t.Fatal(err)
		}
		p, err := mounted.State.store.GetProject(ctx, "acme", "reap-site")
		if err != nil {
			t.Fatal(err)
		}

		now := time.Now()
		staleAt := now.Add(-deploySessionTTL - 2*time.Minute).Unix()
		freshAt := now.Add(-5 * time.Minute).Unix()

		insertRow := func(id string, ver int, status, source string, at int64) {
			t.Helper()
			if err := mounted.State.store.InsertDeployment(ctx, Deployment{
				ID: id, ProjectID: p.ID, Org: "acme", Version: ver, Status: status,
				Source: source, Bucket: "hanzo-sites", Prefix: "acme/reap-site",
				CreatedAt: at, UpdatedAt: at,
			}); err != nil {
				t.Fatalf("insert %s: %v", id, err)
			}
		}

		// 1. Periodic sweeper expires stale queued + uploading rows, keeps fresh queued.
		insertRow("dep_stale_queued", 2, "queued", "git", staleAt)
		insertRow("dep_stale_uploading", 3, "uploading", "upload", staleAt-60)
		insertRow("dep_fresh_queued", 4, "queued", "git", freshAt)

		ended, err := expireDeployments(mounted, ctx, now)
		if err != nil || ended != 2 {
			t.Fatalf("expireDeployments = (%d, %v), want (2, nil)", ended, err)
		}
		for _, id := range []string{"dep_stale_queued", "dep_stale_uploading"} {
			got, err := mounted.State.store.GetDeployment(ctx, "acme", p.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "error" || got.Message != expiredSessionMsg {
				t.Fatalf("%s = (%q, %q), want (error, %q)", id, got.Status, got.Message, expiredSessionMsg)
			}
		}
		if fresh, _ := mounted.State.store.GetDeployment(ctx, "acme", p.ID, "dep_fresh_queued"); fresh.Status != "queued" {
			t.Fatalf("fresh session should stay queued, got %q", fresh.Status)
		}
		// Late completion on an expired deployment must be refused with 409.
		if code, resp := complete(t, app, "acme", "reap-site", "dep_stale_queued", map[string]any{"status": "live"}); code != http.StatusConflict {
			t.Fatalf("completing expired deployment want 409, got %d %s", code, resp)
		}
		// Live release pointer is preserved.
		pAfter, _ := mounted.State.store.GetProject(ctx, "acme", "reap-site")
		if pAfter.Status != "live" || pAfter.CurrentDeploy != liveDep.ID {
			t.Fatalf("sweeper altered live project: status=%q currentDeploy=%q want live/%s",
				pAfter.Status, pAfter.CurrentDeploy, liveDep.ID)
		}

		// 2. On-enqueue reaper clears stale queued/uploading rows when a new
		//    deployment is opened, without touching the live release.
		insertRow("dep_enqueue_stale_q", 5, "queued", "git", staleAt)
		insertRow("dep_enqueue_stale_u", 6, "uploading", "upload", staleAt)

		enqCode, enqBody := do(t, app, http.MethodPost, "/v1/project/reap-site/deployments", "acme", map[string]any{"commit": "abc999"})
		if enqCode != http.StatusAccepted {
			t.Fatalf("enqueue want 202, got %d %s", enqCode, enqBody)
		}
		for _, id := range []string{"dep_enqueue_stale_q", "dep_enqueue_stale_u"} {
			got, err := mounted.State.store.GetDeployment(ctx, "acme", p.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "error" || got.Message != expiredSessionMsg {
				t.Fatalf("on-enqueue reap %s = (%q, %q), want (error, %q)", id, got.Status, got.Message, expiredSessionMsg)
			}
		}
		pFinal, _ := mounted.State.store.GetProject(ctx, "acme", "reap-site")
		if pFinal.Status != "live" || pFinal.CurrentDeploy != liveDep.ID {
			t.Fatalf("enqueue reaper altered live project: status=%q currentDeploy=%q want live/%s",
				pFinal.Status, pFinal.CurrentDeploy, liveDep.ID)
		}
	})
}

// TestUploadSiteIncrementalETagSkip verifies that redeploying an archive skips
// S3 Puts for objects whose MD5 ETag and byte length already match what the
// store holds, uploading only missing or changed assets while still reporting
// the full release counts and pruning removed pages.
func TestUploadSiteIncrementalETagSkip(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ins := startInstrumentedS3(t)
		app := mountApp(t)
		newSite(t, app, "acme", "etag-site")

		filesV1 := map[string]string{
			"index.html":   "<!doctype html>v1",
			"removed.html": "<!doctype html>old-page",
		}
		for i := range 18 {
			filesV1[fmt.Sprintf("assets/static-%02d.js", i)] = fmt.Sprintf("export const v = %d;", i)
		}
		code, body := postZipDeploy(t, app, "acme", "etag-site", buildZip(t, filesV1))
		if code != http.StatusOK {
			t.Fatalf("v1 deploy: %d %s", code, body)
		}
		putsV1 := ins.putCount()
		if putsV1 != 20 {
			t.Fatalf("v1 puts = %d, want 20", putsV1)
		}

		// v2: 18 static assets unchanged, index.html modified, assets/new.js added,
		// removed.html dropped. Only 2 objects should be uploaded.
		filesV2 := map[string]string{
			"index.html":    "<!doctype html>v2-updated",
			"assets/new.js": "export const fresh = true;",
		}
		for i := range 18 {
			filesV2[fmt.Sprintf("assets/static-%02d.js", i)] = fmt.Sprintf("export const v = %d;", i)
		}
		var wantBytes int64
		for _, v := range filesV2 {
			wantBytes += int64(len(v))
		}
		code, body = postZipDeploy(t, app, "acme", "etag-site", buildZip(t, filesV2))
		if code != http.StatusOK {
			t.Fatalf("v2 deploy: %d %s", code, body)
		}
		var d2 projectsDeployment
		if err := json.Unmarshal(body, &d2); err != nil {
			t.Fatal(err)
		}
		putsDelta := ins.putCount() - putsV1
		if putsDelta != 2 {
			t.Fatalf("v2 incremental puts = %d, want 2 (only changed index.html + new assets/new.js)", putsDelta)
		}
		if d2.Files != 20 || d2.Bytes != wantBytes {
			t.Fatalf("v2 deployment counts = (%d files, %d bytes), want (20, %d)", d2.Files, d2.Bytes, wantBytes)
		}
		if _, ok := ins.body(d2.Bucket, d2.Prefix+"/removed.html"); ok {
			t.Fatal("removed.html was not pruned on v2 deploy")
		}
		if got, ok := ins.body(d2.Bucket, d2.Prefix+"/index.html"); !ok || got != "<!doctype html>v2-updated" {
			t.Fatalf("index.html = (%q, %v), want updated v2", got, ok)
		}
		if got, ok := ins.body(d2.Bucket, d2.Prefix+"/assets/new.js"); !ok || got != "export const fresh = true;" {
			t.Fatalf("assets/new.js = (%q, %v), want new asset", got, ok)
		}
		if got, ok := ins.body(d2.Bucket, d2.Prefix+"/assets/static-00.js"); !ok || got != "export const v = 0;" {
			t.Fatalf("unchanged asset corrupted: (%q, %v)", got, ok)
		}
	})
}

// TestConcurrentDeploymentCreationAssignsUniqueVersions proves concurrent
// deployment enqueues retry on version conflict and never return spurious 500s.
func TestConcurrentDeploymentCreationAssignsUniqueVersions(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		_ = startFakeS3(t)
		app := mountApp(t)
		newSite(t, app, "acme", "race-ver")

		const n = 8
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			vers = make(map[int]bool, n)
			errs []string
		)
		wg.Add(n)
		for i := range n {
			go func(idx int) {
				defer wg.Done()
				code, body := do(t, app, http.MethodPost, "/v1/project/race-ver/deployments", "acme",
					map[string]any{"commit": fmt.Sprintf("sha-%d", idx)})
				mu.Lock()
				defer mu.Unlock()
				if code != http.StatusAccepted {
					errs = append(errs, fmt.Sprintf("#%d: %d %s", idx, code, body))
					return
				}
				var d projectsDeployment
				if err := json.Unmarshal(body, &d); err != nil {
					errs = append(errs, fmt.Sprintf("#%d decode: %v", idx, err))
					return
				}
				vers[d.Version] = true
			}(i)
		}
		wg.Wait()
		if len(errs) > 0 {
			t.Fatalf("concurrent enqueues failed: %v", errs)
		}
		if len(vers) != n {
			t.Fatalf("want %d unique versions, got %v", n, vers)
		}
	})
}
