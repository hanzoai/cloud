package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"iter"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/account"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/object"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
)

// podFS simulates per-pod ephemeral emptyDir storage with real tar.gz archive
// and extract support so S3-native snapshot/restore is exercised end-to-end.
type podFS struct {
	mu       sync.Mutex
	pods     map[string]map[string][]byte // pod -> relpath -> bytes
	failTar  bool
	tarCalls int
}

func (p *podFS) stream(_ context.Context, _, pod string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	line := argv[len(argv)-1]
	p.mu.Lock()
	if p.pods == nil {
		p.pods = map[string]map[string][]byte{}
	}
	if p.pods[pod] == nil {
		p.pods[pod] = map[string][]byte{}
	}

	switch {
	case strings.Contains(line, "tar -cf -"):
		p.tarCalls++
		if p.failTar {
			p.mu.Unlock()
			_, _ = io.WriteString(stdout, "partial archive")
			_, _ = io.WriteString(stderr, "simulated tar failure\n")
			return utilexec.CodeExitError{Err: errors.New("snapshot failed"), Code: 1}
		}
		snapshot := make(map[string][]byte, len(p.pods[pod]))
		for k, v := range p.pods[pod] {
			snapshot[k] = append([]byte(nil), v...)
		}
		p.mu.Unlock()

		gw := gzip.NewWriter(stdout)
		tw := tar.NewWriter(gw)
		for name, data := range snapshot {
			hdr := &tar.Header{
				Name: name,
				Mode: 0o644,
				Size: int64(len(data)),
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if _, err := tw.Write(data); err != nil {
				return err
			}
		}
		if err := tw.Close(); err != nil {
			return err
		}
		return gw.Close()

	case strings.Contains(line, "-xzf -"):
		p.mu.Unlock()
		gr, err := gzip.NewReader(stdin)
		if err != nil {
			return err
		}
		defer gr.Close()
		tr := tar.NewReader(gr)
		extracted := map[string][]byte{}
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			data, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			extracted[strings.TrimPrefix(hdr.Name, "./")] = data
		}
		p.mu.Lock()
		for k, v := range extracted {
			p.pods[pod][k] = v
		}
		p.mu.Unlock()
		return nil

	case strings.Contains(line, "cat > "):
		_, rawPath, _ := strings.Cut(line, "cat > ")
		path := normalizeRel(rawPath)
		p.mu.Unlock()
		b, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		p.mu.Lock()
		p.pods[pod][path] = b
		p.mu.Unlock()
		return nil

	case strings.Contains(line, "cat -- "):
		_, rawPath, _ := strings.Cut(line, "cat -- ")
		path := normalizeRel(rawPath)
		body, ok := p.pods[pod][path]
		p.mu.Unlock()
		if !ok {
			return utilexec.CodeExitError{Err: errors.New("no such file"), Code: 1}
		}
		_, err := stdout.Write(body)
		return err
	}

	p.mu.Unlock()
	return nil
}

func normalizeRel(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "'\"")
	s = strings.TrimPrefix(s, workdir+"/")
	s = strings.TrimPrefix(s, execdir+"/")
	return strings.TrimPrefix(s, "/")
}

func (p *podFS) tty(context.Context, string, string, []string, io.Reader, io.Writer, remotecommand.TerminalSizeQueue) error {
	return nil
}

// agedStore wraps an object.Store and overrides Modified timestamps on List so
// cold S3 workspace reclaim tests do not depend on internal file layouts.
type agedStore struct {
	object.Store
	mu   sync.Mutex
	ages map[string]time.Time
}

func (a *agedStore) setModified(key string, ts time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ages == nil {
		a.ages = map[string]time.Time{}
	}
	a.ages[key] = ts
}

func (a *agedStore) List(ctx context.Context, bucket string, o object.List) iter.Seq2[object.Info, error] {
	return func(yield func(object.Info, error) bool) {
		for info, err := range a.Store.List(ctx, bucket, o) {
			if err == nil {
				a.mu.Lock()
				if ts, ok := a.ages[info.Key]; ok {
					info.Modified = ts
				}
				a.mu.Unlock()
			}
			if !yield(info, err) {
				return
			}
		}
	}
}

func s3Parking(t *testing.T) (*Service, *podFS, *agedStore) {
	t.Helper()
	away(t)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	s, err := New(cloud.Deps{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.State.stores.CloseAll() })

	store := &agedStore{Store: &object.Local{Dir: t.TempDir()}}
	r := fakeRuntime()
	r.s3Native = true
	r.s3Bucket = defaultSandboxS3Bucket
	r.s3 = store
	r.startTimeout, r.execTimeout = 5*time.Second, 5*time.Second
	r.dyn.(*dynamicfake.FakeDynamicClient).PrependReactor("create", "pods",
		func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
			pod := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
			_ = unstructured.SetNestedField(pod.Object, "Running", "status", "phase")
			return false, nil, nil
		})
	fs := &podFS{}
	r.str = fs
	s.State.rt = r

	prior := balanceCents
	t.Cleanup(func() { balanceCents = prior })
	balanceCents = func(context.Context, string, string) (int64, error) { return 1 << 40, nil }
	return s, fs, store
}

func TestS3NativeDefaultAndZeroPVCs(t *testing.T) {
	t.Run("newRuntime defaults to S3 native", func(t *testing.T) {
		t.Setenv("SANDBOX_STORAGE_MODE", "")
		r := newRuntime()
		if !r.useS3() {
			t.Fatal("newRuntime must default to S3-native zero-PVC workspaces")
		}
		t.Setenv("SANDBOX_STORAGE_MODE", "pvc")
		rPVC := newRuntime()
		if rPVC.useS3() {
			t.Fatal("SANDBOX_STORAGE_MODE=pvc should opt out of S3-native workspaces")
		}
	})

	t.Run("podSpec mounts emptyDir with zero PVCs and fast teardown", func(t *testing.T) {
		r := fakeRuntime()
		r.s3Native = true
		r.s3 = &object.Local{Dir: t.TempDir()}

		for _, tc := range []struct {
			name     string
			m        Sandbox
			wantSize string
		}{
			{
				name:     "dev project workspace",
				m:        Sandbox{ID: "m_1", Org: "acme", Class: "dev", Project: "dev-abc", Volume: "m-acme-dev-abc", Runtime: shared, Pod: "m-1", Image: "img"},
				wantSize: "20Gi",
			},
			{
				name:     "scratch disk workspace",
				m:        Sandbox{ID: "m_2", Org: "acme", Class: "dev", Volume: "d-1234", Runtime: shared, Pod: "m-2", Image: "img"},
				wantSize: "2Gi",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pod := r.podSpec(tc.m, cred{})
				grace, ok, _ := unstructured.NestedInt64(pod.Object, "spec", "terminationGracePeriodSeconds")
				if !ok || grace != 1 {
					t.Fatalf("terminationGracePeriodSeconds = %d (ok=%v), want 1", grace, ok)
				}
				vols, _, err := unstructured.NestedSlice(pod.Object, "spec", "volumes")
				if err != nil || len(vols) != 1 {
					t.Fatalf("volumes = %v (err %v), want 1 emptyDir volume", vols, err)
				}
				v := vols[0].(map[string]any)
				if _, hasPVC := v["persistentVolumeClaim"]; hasPVC {
					t.Fatalf("S3-native pod must NEVER mount a persistentVolumeClaim: %v", v)
				}
				size, ok, _ := unstructured.NestedString(v, "emptyDir", "sizeLimit")
				if !ok || size != tc.wantSize {
					t.Fatalf("emptyDir.sizeLimit = %q (ok=%v), want %q", size, ok, tc.wantSize)
				}
			})
		}
	})
}

func TestS3NativeParkAndResumePreservesFilesWithoutPVCs(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s, _, store := s3Parking(t)
		ctx := context.Background()

		m, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Disk: true})
		if err != nil {
			t.Fatalf("lease: %v", err)
		}
		if got := disks(t, s.State.rt); len(got) != 0 {
			t.Fatalf("S3-native lease created %d PVC(s): %v", len(got), keys(got))
		}
		if _, _, err := Write(s, ctx, "acme", m.ID, "notes.md", []byte("s3-native-park-ok")); err != nil {
			t.Fatalf("write: %v", err)
		}

		parkedAs, err := Park(s, ctx, "acme", m.ID)
		if err != nil || parkedAs.Status != statusParked {
			t.Fatalf("park: %+v %v", parkedAs, err)
		}
		if _, err := store.Stat(ctx, defaultSandboxS3Bucket, s.State.rt.s3Key(m)); err != nil {
			t.Fatalf("expected S3 workspace snapshot after park: %v", err)
		}

		back, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{ID: m.ID, Class: "dev", Disk: true})
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if back.Pod == m.Pod {
			t.Fatalf("expected fresh pod on resume, got same %q", back.Pod)
		}
		if got := disks(t, s.State.rt); len(got) != 0 {
			t.Fatalf("resume created %d PVC(s): %v", len(got), keys(got))
		}
		e, err := Read(s, ctx, "acme", m.ID, "notes.md")
		if err != nil || string(e.Data) != "s3-native-park-ok" {
			t.Fatalf("restored file = %q (err=%v), want %q", e.Data, err, "s3-native-park-ok")
		}
	})
}

func TestS3NativeProjectEndReleaseAndPurge(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s, _, store := s3Parking(t)
		ctx := context.Background()

		first, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Project: "dev-session"})
		if err != nil {
			t.Fatalf("first lease: %v", err)
		}
		if got := disks(t, s.State.rt); len(got) != 0 {
			t.Fatalf("dev project lease created PVCs: %v", keys(got))
		}
		if _, _, err := Write(s, ctx, "acme", first.ID, "app/main.go", []byte("package main\n")); err != nil {
			t.Fatalf("write: %v", err)
		}

		// End without purge: snapshots /work to S3 and deletes the ephemeral pod.
		if err := End(s, ctx, "acme", first.ID, false); err != nil {
			t.Fatalf("end without purge: %v", err)
		}
		if _, err := store.Stat(ctx, defaultSandboxS3Bucket, s.State.rt.s3Key(first)); err != nil {
			t.Fatalf("expected S3 snapshot after non-purge end: %v", err)
		}

		// Second lease on a brand-new pod restores /work from S3 cleanly.
		second, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Project: "dev-session"})
		if err != nil {
			t.Fatalf("second lease: %v", err)
		}
		if second.Pod == first.Pod {
			t.Fatalf("expected new pod on second lease")
		}
		gotFile, err := Read(s, ctx, "acme", second.ID, "app/main.go")
		if err != nil || string(gotFile.Data) != "package main\n" {
			t.Fatalf("restored file on second session = %q (err=%v)", gotFile.Data, err)
		}

		// End WITH purge deletes the S3 object.
		if err := End(s, ctx, "acme", second.ID, true); err != nil {
			t.Fatalf("end with purge: %v", err)
		}
		if _, err := store.Stat(ctx, defaultSandboxS3Bucket, s.State.rt.s3Key(second)); !object.Absent(err) {
			t.Fatalf("expected S3 snapshot purged, got err=%v", err)
		}
	})
}

func TestS3NativeSnapshotFailureKeepsPreviousArchiveIntact(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s, fs, store := s3Parking(t)
		ctx := context.Background()

		m, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Disk: true})
		if err != nil {
			t.Fatalf("lease: %v", err)
		}
		if _, _, err := Write(s, ctx, "acme", m.ID, "state.txt", []byte("v1-good")); err != nil {
			t.Fatalf("write v1: %v", err)
		}
		if _, err := Park(s, ctx, "acme", m.ID); err != nil {
			t.Fatalf("first park: %v", err)
		}

		resumed, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{ID: m.ID, Class: "dev", Disk: true})
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if _, _, err := Write(s, ctx, "acme", resumed.ID, "state.txt", []byte("v2-in-flight")); err != nil {
			t.Fatalf("write v2: %v", err)
		}

		// Inject tar failure during park: park MUST fail and leave v1 untouched.
		fs.mu.Lock()
		fs.failTar = true
		fs.mu.Unlock()
		if _, err := Park(s, ctx, "acme", resumed.ID); err == nil {
			t.Fatal("expected park to fail when workspace archive fails")
		}

		body, err := store.Open(ctx, defaultSandboxS3Bucket, s.State.rt.s3Key(resumed), object.Get{})
		if err != nil {
			t.Fatalf("open preserved v1 archive: %v", err)
		}
		defer body.Close()
		gr, err := gzip.NewReader(body)
		if err != nil {
			t.Fatalf("gzip reader: %v", err)
		}
		tr := tar.NewReader(gr)
		hdr, err := tr.Next()
		if err != nil || hdr.Name != "state.txt" {
			t.Fatalf("unexpected tar header: %+v %v", hdr, err)
		}
		data, _ := io.ReadAll(tr)
		if !bytes.Equal(data, []byte("v1-good")) {
			t.Fatalf("previous snapshot corrupted: got %q, want %q", data, "v1-good")
		}
	})
}

func TestS3NativeReclaimDeletesOnlyColdOrphanedArchives(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s, _, store := s3Parking(t)
		ctx := context.Background()

		// Lease one active sandbox so its org store is owned and its volume is active.
		activeM, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Project: "active-proj"})
		if err != nil {
			t.Fatalf("lease active: %v", err)
		}
		if err := store.Ensure(ctx, defaultSandboxS3Bucket); err != nil {
			t.Fatalf("ensure bucket: %v", err)
		}
		putArchive := func(key string, age time.Duration) {
			t.Helper()
			ts := time.Now().UTC().Add(-age)
			if _, err := store.Put(ctx, defaultSandboxS3Bucket, key, bytes.NewReader([]byte("gz")), 2, object.Put{
				ContentType: "application/octet-stream",
				Meta:        map[string]string{"leased": ts.Format(time.DateOnly)},
			}); err != nil {
				t.Fatalf("put %s: %v", key, err)
			}
			store.setModified(key, ts)
		}

		activeKey := s.State.rt.s3Key(activeM)
		recentKey := "volumes/acme/m-acme-recent" + s3VolumeExt
		coldKey := "volumes/acme/m-acme-cold" + s3VolumeExt

		putArchive(activeKey, diskCold+48*time.Hour)
		putArchive(recentKey, 24*time.Hour)
		putArchive(coldKey, diskCold+48*time.Hour)

		reclaim(ctx, s)

		if _, err := store.Stat(ctx, defaultSandboxS3Bucket, activeKey); err != nil {
			t.Fatalf("active S3 workspace was deleted: %v", err)
		}
		if _, err := store.Stat(ctx, defaultSandboxS3Bucket, recentKey); err != nil {
			t.Fatalf("recent S3 workspace was deleted: %v", err)
		}
		if _, err := store.Stat(ctx, defaultSandboxS3Bucket, coldKey); !object.Absent(err) {
			t.Fatalf("cold unattached S3 workspace survived reclaim: err=%v", err)
		}
	})
}

func TestS3NativeAutoMigratesPreExistingLegacyPVCWithoutDataLoss(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s, fs, store := s3Parking(t)
		ctx := context.Background()

		// Seed a pre-existing legacy PVC in k8s with NO S3 archive yet (the exact
		// cutover state for existing sandbox projects).
		vol := volumeName("acme", "", "legacy-app")
		legacyPVC := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "PersistentVolumeClaim",
			"metadata": map[string]any{
				"name":      vol,
				"namespace": s.State.rt.ns,
			},
		}}
		if _, err := s.State.rt.dyn.Resource(k8s.Volumes).Namespace(s.State.rt.ns).Create(ctx, legacyPVC, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed legacy pvc: %v", err)
		}

		// First lease: MUST mount the existing legacy PVC (never an empty emptyDir!)
		first, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Project: "legacy-app"})
		if err != nil {
			t.Fatalf("first lease: %v", err)
		}
		pod1, err := s.State.rt.pods().Get(ctx, first.Pod, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get pod1: %v", err)
		}
		vols1, _, _ := unstructured.NestedSlice(pod1.Object, "spec", "volumes")
		claim1, ok1, _ := unstructured.NestedString(vols1[0].(map[string]any), "persistentVolumeClaim", "claimName")
		if !ok1 || claim1 != vol {
			t.Fatalf("unmigrated legacy PVC must be mounted intact on first lease, got volumes=%v", vols1)
		}

		// Simulate pre-existing user file on that mounted legacy PVC, then End (non-purge):
		// snapshotS3Volume migrates the workspace cleanly into S3.
		fs.mu.Lock()
		if fs.pods == nil {
			fs.pods = map[string]map[string][]byte{}
		}
		fs.pods[first.Pod] = map[string][]byte{"legacy.txt": []byte("pre-existing-work")}
		fs.mu.Unlock()

		if err := End(s, ctx, "acme", first.ID, false); err != nil {
			t.Fatalf("end first lease: %v", err)
		}
		if _, err := store.Stat(ctx, defaultSandboxS3Bucket, s.State.rt.s3Key(first)); err != nil {
			t.Fatalf("expected legacy workspace migrated to S3: %v", err)
		}

		// Second lease: now that S3 holds the archive, pod MUST mount emptyDir
		// (zero PVC!) and restore legacy.txt cleanly from S3.
		second, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Project: "legacy-app"})
		if err != nil {
			t.Fatalf("second lease: %v", err)
		}
		pod2, err := s.State.rt.pods().Get(ctx, second.Pod, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get pod2: %v", err)
		}
		vols2, _, _ := unstructured.NestedSlice(pod2.Object, "spec", "volumes")
		if _, hasPVC := vols2[0].(map[string]any)["persistentVolumeClaim"]; hasPVC {
			t.Fatalf("migrated workspace must switch to emptyDir (zero PVC), got %v", vols2)
		}
		got, err := Read(s, ctx, "acme", second.ID, "legacy.txt")
		if err != nil || string(got.Data) != "pre-existing-work" {
			t.Fatalf("migrated file = %q (err=%v), want %q", got.Data, err, "pre-existing-work")
		}
	})
}

func TestS3NativeEndFailClosedWhenSnapshotFails(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s, fs, _ := s3Parking(t)
		ctx := context.Background()

		m, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Project: "failclosed-app"})
		if err != nil {
			t.Fatalf("lease: %v", err)
		}
		if _, _, err := Write(s, ctx, "acme", m.ID, "work.txt", []byte("important")); err != nil {
			t.Fatalf("write: %v", err)
		}

		fs.mu.Lock()
		fs.failTar = true
		fs.mu.Unlock()

		// Non-purge End MUST fail closed and leave the running pod intact.
		if err := End(s, ctx, "acme", m.ID, false); err == nil {
			t.Fatal("expected End(purge=false) to fail closed when S3 snapshot fails")
		}
		if _, err := s.State.rt.pods().Get(ctx, m.Pod, metav1.GetOptions{}); err != nil {
			t.Fatalf("running pod was deleted despite failed S3 snapshot: %v", err)
		}
	})
}

func TestS3NativePeriodicCheckpointSnapshotsDirtySandboxes(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s, _, store := s3Parking(t)
		ctx := context.Background()

		m, err := Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{Class: "dev", Project: "ckpt-app"})
		if err != nil {
			t.Fatalf("lease: %v", err)
		}
		if _, _, err := Write(s, ctx, "acme", m.ID, "draft.go", []byte("package draft\n")); err != nil {
			t.Fatalf("write: %v", err)
		}
		// Advance LastUsedAt past CreatedAt to simulate activity after creation.
		st, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Touch(ctx, "acme", m.ID, m.CreatedAt+10); err != nil {
			t.Fatalf("touch: %v", err)
		}

		if n := checkpointS3(ctx, s, 0); n != 1 {
			t.Fatalf("first checkpointS3 = %d, want 1", n)
		}
		if _, err := store.Stat(ctx, defaultSandboxS3Bucket, s.State.rt.s3Key(m)); err != nil {
			t.Fatalf("expected S3 checkpoint object: %v", err)
		}
		// Second pass with no new writes must skip (clean).
		if n := checkpointS3(ctx, s, 0); n != 0 {
			t.Fatalf("second clean checkpointS3 = %d, want 0", n)
		}
	})
}

func TestSnapshotCommandStatus(t *testing.T) {
	dir := t.TempDir() + "/project's files"
	for _, tc := range []struct {
		name, tar, compressor string
		ok                    bool
	}{
		{"success", "0", "0", true},
		{"changed file warning", "1", "0", true},
		{"fatal tar", "2", "0", false},
		{"partial compression", "0", "1", false},
		{"warning and failed compression", "1", "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := `tar() { printf archive; return ` + tc.tar + `; }
zstd() { cat; return ` + tc.compressor + `; }
` + snapshotCommand(dir)
			out, err := exec.Command("sh", "-c", sh).Output()
			if string(out) != "archive" || (err == nil) != tc.ok {
				t.Fatalf("archive %q, status %v", out, err)
			}
		})
	}
}

// arriving is a store whose bodies are read under the context they were opened with.
type arriving struct{ object.Store }

type underway struct{ ctx context.Context }

func (u underway) Read(p []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return copy(p, "archive"), io.EOF
}

func (underway) Close() error { return nil }

func (arriving) Open(ctx context.Context, _, _ string, _ object.Get) (*object.Body, error) {
	return &object.Body{ReadCloser: underway{ctx}}, nil
}

// An archive opened ahead of its sandbox is still readable when the sandbox is ready,
// and its context ends when it is closed.
func TestAnArchiveOpenedAheadCanStillBeRead(t *testing.T) {
	r := &runtime{s3Native: true, s3: arriving{}, str: &podFS{}}
	p := r.prefetchS3Volume(t.Context(), Sandbox{ID: "m_1", Org: "acme", Volume: "v"})
	<-p.done
	if p.err != nil {
		t.Fatal(p.err)
	}
	if got, err := io.ReadAll(p.body); err != nil || string(got) != "archive" {
		t.Fatalf("read %q, %v", got, err)
	}
	if err := p.body.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(p.body); !errors.Is(err, context.Canceled) {
		t.Fatalf("after Close: %v, want its context ended", err)
	}
}
