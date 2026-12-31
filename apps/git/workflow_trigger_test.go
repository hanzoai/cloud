package git

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/git/objects"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
	sdksecret "hanzo.ai/cloud/sdk/secret"
	"zap-proto.io/zip"
)

func TestWorkflowTriggerParsingAndMatching(t *testing.T) {
	t.Run("scalar and sequence forms", func(t *testing.T) {
		tr, err := parseWorkflowTriggers([]byte("on: push\njobs: {}\n"))
		if err != nil {
			t.Fatal(err)
		}
		if !tr.matches("push", "refs/heads/main") || !tr.matches("push", "refs/tags/v1.0.0") {
			t.Fatalf("scalar push should match branches and tags: %+v", tr)
		}
		if tr.matches("create", "refs/tags/v1.0.0") || tr.matches("workflow_dispatch", "refs/heads/main") {
			t.Fatalf("scalar push must not match create or dispatch: %+v", tr)
		}

		tr, err = parseWorkflowTriggers([]byte("on: [push, create, workflow_dispatch]\njobs: {}\n"))
		if err != nil {
			t.Fatal(err)
		}
		if !tr.matches("push", "refs/heads/dev") || !tr.matches("create", "refs/tags/v1") || !tr.matches("workflow_dispatch", "refs/heads/main") {
			t.Fatalf("sequence triggers missed expected events: %+v", tr)
		}
		if tr.matches("schedule", "refs/heads/main") {
			t.Fatalf("sequence without schedule matched schedule: %+v", tr)
		}
	})

	t.Run("branch and tag filters with negation and globs", func(t *testing.T) {
		doc := []byte(`
on:
  push:
    branches:
      - main
      - 'release/**'
      - '!release/wip'
      - 'feature/*'
    branches-ignore:
      - 'release/ignored/**'
  workflow_dispatch:
  schedule:
    - cron: '0 3 * * *'
    - cron: '*/15 * * * 1-5'
jobs: {}
`)
		tr, err := parseWorkflowTriggers(doc)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(tr.Schedule, []string{"0 3 * * *", "*/15 * * * 1-5"}) {
			t.Fatalf("schedule = %v", tr.Schedule)
		}
		cases := []struct {
			event string
			ref   string
			want  bool
		}{
			{"push", "refs/heads/main", true},
			{"push", "refs/heads/dev", false},
			{"push", "refs/heads/release/v1", true},
			{"push", "refs/heads/release/v1/rc1", true},
			{"push", "refs/heads/release/wip", false},
			{"push", "refs/heads/release/ignored/x", false},
			{"push", "refs/heads/feature/a", true},
			{"push", "refs/heads/feature/a/b", false},
			{"push", "refs/tags/v1.0.0", false}, // branch-only filter excludes tags
			{"create", "refs/tags/v1.0.0", false},
			{"workflow_dispatch", "refs/heads/any", true},
			{"schedule", "refs/heads/main", true},
		}
		for _, tc := range cases {
			if got := tr.matches(tc.event, tc.ref); got != tc.want {
				t.Errorf("matches(%q, %q) = %v, want %v", tc.event, tc.ref, got, tc.want)
			}
		}
	})

	t.Run("tag-only push and create", func(t *testing.T) {
		doc := []byte(`
on:
  push:
    tags:
      - 'v*'
    tags-ignore:
      - 'v*-rc*'
  create:
jobs: {}
`)
		tr, err := parseWorkflowTriggers(doc)
		if err != nil {
			t.Fatal(err)
		}
		if tr.matches("push", "refs/heads/main") {
			t.Fatal("tag-only push workflow must not match branch pushes")
		}
		if !tr.matches("push", "refs/tags/v1.2.3") {
			t.Fatal("tag push v1.2.3 should match")
		}
		if tr.matches("push", "refs/tags/v1.2.3-rc1") {
			t.Fatal("ignored rc tag should not match")
		}
		if !tr.matches("create", "refs/tags/v1.2.3") {
			t.Fatal("create event should match on.create")
		}
	})

	t.Run("double-star glob segment boundary", func(t *testing.T) {
		for _, tc := range []struct {
			pat, name string
			want      bool
		}{
			{"a/**/b", "a/b", true},
			{"a/**/b", "a/x/b", true},
			{"a/**/b", "a/x/y/b", true},
			{"a/**/b", "a/xb", false},
			{"**/b", "b", true},
			{"**/b", "x/y/b", true},
			{"**/b", "xb", false},
			{"v?.0", "v1.0", true},
			{"v?.0", "v/.0", false},
		} {
			if got := matchRefGlob(tc.pat, tc.name); got != tc.want {
				t.Errorf("matchRefGlob(%q, %q) = %v, want %v", tc.pat, tc.name, got, tc.want)
			}
		}
	})
}

func TestCronMatches(t *testing.T) {
	wed := time.Date(2026, 7, 15, 3, 30, 0, 0, time.UTC) // Wednesday
	sun := time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)  // Sunday

	for _, tc := range []struct {
		expr string
		at   time.Time
		want bool
	}{
		{"30 3 * * *", wed, true},
		{"*/15 3 * * 1-5", wed, true},
		{"*/15 4 * * 1-5", wed, false},
		{"0 0 * * 0", sun, true},
		{"0 0 * * 7", sun, true},
		{"0 0 * * 5-7", sun, true},
		{"@daily", sun, true},
		{"@hourly", wed, false},
	} {
		got, err := cronMatches(tc.expr, tc.at)
		if err != nil {
			t.Fatalf("cronMatches(%q): %v", tc.expr, err)
		}
		if got != tc.want {
			t.Errorf("cronMatches(%q, %s) = %v, want %v", tc.expr, tc.at.Format(time.RFC3339), got, tc.want)
		}
	}
	if _, err := cronMatches("0 0 *", wed); err == nil {
		t.Fatal("malformed 3-field cron was accepted")
	}
	if _, err := cronMatches("60 * * * *", wed); err == nil {
		t.Fatal("out-of-range minute 60 was accepted")
	}
}

func TestAssignNeedsAndDAGValidation(t *testing.T) {
	pools := []Pool{{Org: "acme", Name: "evo", Labels: []string{"linux/amd64"}}}

	valid := []byte(`
on: push
jobs:
  lint:
    runs-on: linux/amd64
  build:
    runs-on: [linux/amd64]
    needs: lint
  deploy:
    runs-on: [linux/amd64]
    needs: [lint, build]
`)
	jobs, err := assign(valid, pools)
	if err != nil {
		t.Fatalf("assign valid DAG: %v", err)
	}
	byName := map[string]Job{}
	for _, j := range jobs {
		byName[j.Name] = j
	}
	if !slices.Equal(byName["build"].Needs, []string{"lint"}) {
		t.Fatalf("build needs = %v, want [lint]", byName["build"].Needs)
	}
	if !slices.Equal(byName["deploy"].Needs, []string{"lint", "build"}) {
		t.Fatalf("deploy needs = %v, want [lint build]", byName["deploy"].Needs)
	}

	unknown := []byte(`
jobs:
  deploy:
    runs-on: linux/amd64
    needs: nonexistent
`)
	if _, err := assign(unknown, pools); err == nil || !strings.Contains(err.Error(), "unknown job") {
		t.Fatalf("unknown needs err = %v, want unknown job error", err)
	}

	cycle := []byte(`
jobs:
  a:
    runs-on: linux/amd64
    needs: b
  b:
    runs-on: linux/amd64
    needs: a
`)
	if _, err := assign(cycle, pools); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("cycle needs err = %v, want cyclic error", err)
	}
}

func TestStoreNeedsDAGProgression(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		mountApp(t)
		st, err := storeFor(mounted.Load(), "acme")
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		runner := Runner{UUID: "acme/runner_dag", Org: "acme", Pool: "evo", Name: "r1"}

		// 1. Diamond DAG: lint + test -> build -> deploy.
		doc := []byte(`
on: push
jobs:
  lint:
    runs-on: linux/amd64
  test:
    runs-on: linux/amd64
  build:
    runs-on: linux/amd64
    needs: [lint, test]
  deploy:
    runs-on: linux/amd64
    needs: build
`)
		run, fresh, err := st.Open(ctx, Run{
			Org: "acme", Repo: "widgets", Ref: "refs/heads/main", Commit: shaA,
			Event: "push", Workflow: ".hanzo/workflows/ci.yml", Doc: doc, Actor: "u_acme",
		}, []Job{
			{Name: "build", Pool: "evo", Needs: []string{"lint", "test"}},
			{Name: "deploy", Pool: "evo", Needs: []string{"build"}},
			{Name: "lint", Pool: "evo"},
			{Name: "test", Pool: "evo"},
		})
		if err != nil || !fresh {
			t.Fatalf("Open: fresh=%v err=%v", fresh, err)
		}

		tasks, err := st.Tasks(ctx, run.ID)
		if err != nil || len(tasks) != 4 {
			t.Fatalf("tasks = %+v (%v)", tasks, err)
		}
		byJob := map[string]Task{}
		for _, k := range tasks {
			byJob[k.Job] = k
		}
		if byJob["lint"].Status != Waiting || byJob["test"].Status != Waiting ||
			byJob["build"].Status != Blocked || byJob["deploy"].Status != Blocked {
			t.Fatalf("initial statuses wrong: %+v", byJob)
		}

		// LeaseByID refuses Blocked jobs.
		if _, _, ok, err := st.LeaseByID(ctx, runner, byJob["build"].ID); err != nil || ok {
			t.Fatalf("LeaseByID leased a blocked job: ok=%v err=%v", ok, err)
		}

		// Lease returns only the two unblocked roots, then nothing.
		t1, _, ok, err := st.Lease(ctx, runner)
		if err != nil || !ok {
			t.Fatalf("lease 1: ok=%v err=%v", ok, err)
		}
		t2, _, ok, err := st.Lease(ctx, runner)
		if err != nil || !ok {
			t.Fatalf("lease 2: ok=%v err=%v", ok, err)
		}
		if _, _, ok, err := st.Lease(ctx, runner); err != nil || ok {
			t.Fatalf("lease 3 should find nothing while downstream is blocked: ok=%v err=%v", ok, err)
		}

		// Completing only one root keeps build Blocked and run Running.
		if _, err := st.Report(ctx, t1.ID, Success, 1, ""); err != nil {
			t.Fatal(err)
		}
		bTask, _ := st.Task(ctx, byJob["build"].ID)
		rNow, _ := st.Run(ctx, run.ID)
		if bTask.Status != Blocked || rNow.Status != Running {
			t.Fatalf("after 1 root: build=%s run=%s, want blocked/running", bTask.Status, rNow.Status)
		}

		// Completing the second root unblocks build (not deploy).
		if _, err := st.Report(ctx, t2.ID, Success, 2, ""); err != nil {
			t.Fatal(err)
		}
		bTask, _ = st.Task(ctx, byJob["build"].ID)
		dTask, _ := st.Task(ctx, byJob["deploy"].ID)
		if bTask.Status != Waiting || dTask.Status != Blocked {
			t.Fatalf("after both roots: build=%s deploy=%s, want waiting/blocked", bTask.Status, dTask.Status)
		}

		// Lease and complete build -> unblocks deploy.
		t3, _, ok, err := st.Lease(ctx, runner)
		if err != nil || !ok || t3.Job != "build" {
			t.Fatalf("lease 3 = %+v ok=%v err=%v, want build", t3, ok, err)
		}
		if _, err := st.Report(ctx, t3.ID, Success, 3, ""); err != nil {
			t.Fatal(err)
		}
		t4, _, ok, err := st.Lease(ctx, runner)
		if err != nil || !ok || t4.Job != "deploy" {
			t.Fatalf("lease 4 = %+v ok=%v err=%v, want deploy", t4, ok, err)
		}
		if _, err := st.Report(ctx, t4.ID, Success, 4, ""); err != nil {
			t.Fatal(err)
		}
		rFinal, _ := st.Run(ctx, run.ID)
		if rFinal.Status != Success {
			t.Fatalf("final run status = %s, want success", rFinal.Status)
		}

		// 2. Upstream failure cascades Skipped down a chain (a -> b -> c).
		chainDoc := []byte(`
on: push
jobs:
  a:
    runs-on: linux/amd64
  b:
    runs-on: linux/amd64
    needs: a
  c:
    runs-on: linux/amd64
    needs: b
`)
		failRun, _, err := st.Open(ctx, Run{
			Org: "acme", Repo: "widgets", Ref: "refs/heads/main", Commit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Event: "push", Workflow: ".hanzo/workflows/chain.yml", Doc: chainDoc, Actor: "u_acme",
		}, []Job{
			{Name: "a", Pool: "evo"},
			{Name: "b", Pool: "evo", Needs: []string{"a"}},
			{Name: "c", Pool: "evo", Needs: []string{"b"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		ta, _, ok, err := st.Lease(ctx, runner)
		if err != nil || !ok || ta.Job != "a" {
			t.Fatalf("lease a: %+v ok=%v err=%v", ta, ok, err)
		}
		if _, err := st.Report(ctx, ta.ID, Failure, 10, ""); err != nil {
			t.Fatal(err)
		}
		chainTasks, _ := st.Tasks(ctx, failRun.ID)
		for _, k := range chainTasks {
			if k.Job == "a" && k.Status != Failure {
				t.Fatalf("a status = %s, want failure", k.Status)
			}
			if (k.Job == "b" || k.Job == "c") && k.Status != Skipped {
				t.Fatalf("%s status = %s, want skipped after upstream failure", k.Job, k.Status)
			}
		}
		fr, _ := st.Run(ctx, failRun.ID)
		if fr.Status != Failure {
			t.Fatalf("failed chain run status = %s, want failure", fr.Status)
		}
		if _, _, ok, err := st.Lease(ctx, runner); err != nil || ok {
			t.Fatalf("no task should remain leasable after cascade: ok=%v err=%v", ok, err)
		}

		// 3. Upstream cancellation cascades Cancelled down the chain.
		cancelRun, _, err := st.Open(ctx, Run{
			Org: "acme", Repo: "widgets", Ref: "refs/heads/main", Commit: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Event: "push", Workflow: ".hanzo/workflows/cancel.yml", Doc: chainDoc, Actor: "u_acme",
		}, []Job{
			{Name: "a", Pool: "evo"},
			{Name: "b", Pool: "evo", Needs: []string{"a"}},
			{Name: "c", Pool: "evo", Needs: []string{"b"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		ta2, _, ok, err := st.Lease(ctx, runner)
		if err != nil || !ok || ta2.Job != "a" {
			t.Fatalf("lease a2: %+v ok=%v err=%v", ta2, ok, err)
		}
		if _, err := st.Report(ctx, ta2.ID, Cancelled, 11, ""); err != nil {
			t.Fatal(err)
		}
		cancelTasks, _ := st.Tasks(ctx, cancelRun.ID)
		for _, k := range cancelTasks {
			if k.Status != Cancelled {
				t.Fatalf("%s status = %s, want cancelled", k.Job, k.Status)
			}
		}
		cr, _ := st.Run(ctx, cancelRun.ID)
		if cr.Status != Cancelled {
			t.Fatalf("cancelled chain run status = %s, want cancelled", cr.Status)
		}
	})
}

type fakeKMS struct {
	vals    map[string][]byte
	err     error
	lastOrg string
}

func (f *fakeKMS) GetSecret(ctx context.Context, ref string) ([]byte, error) {
	f.lastOrg = zip.CallerOf(ctx).Org
	if f.err != nil {
		return nil, f.err
	}
	v, ok := f.vals[ref]
	if !ok {
		return nil, sdksecret.ErrNone
	}
	return v, nil
}

func (f *fakeKMS) PutSecret(_ context.Context, ref string, value []byte) error {
	if f.vals == nil {
		f.vals = map[string][]byte{}
	}
	f.vals[ref] = value
	return nil
}

func (f *fakeKMS) DeleteSecret(_ context.Context, ref string) error {
	delete(f.vals, ref)
	return nil
}

func (f *fakeKMS) Sign(_ context.Context, _ string, _ []byte) ([]byte, error) {
	return nil, errors.New("not implemented")
}

func TestLoadWorkflowSecretsFromKMS(t *testing.T) {
	ctx := t.Context()

	// Nil KMS returns empty map gracefully.
	got, err := loadWorkflowSecrets(ctx, nil, "acme", "widgets")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("nil kms = %v, %v; want empty non-nil map", got, err)
	}

	// Unconfigured / absent KMS returns empty map gracefully.
	for _, absentErr := range []error{sdksecret.ErrNone, sdksecret.ErrUnconfigured, cloud.ErrNoPeer} {
		got, err = loadWorkflowSecrets(ctx, &fakeKMS{err: absentErr}, "acme", "widgets")
		if err != nil || len(got) != 0 {
			t.Fatalf("absent kms (%v) = %v, %v; want empty map", absentErr, got, err)
		}
	}

	// Org + repo bundles merge with repo overriding org, plus doc-referenced keys.
	kms := &fakeKMS{vals: map[string][]byte{
		"/orgs/acme/actions/secrets":                  []byte(`{"SHARED":"org-val","OVERRIDE":"from-org"}`),
		"/orgs/acme/actions/repos/widgets/secrets":    []byte(`{"OVERRIDE":"from-repo","REPO_ONLY":"r1"}`),
		"/orgs/acme/actions/ORG_KEY":                  []byte("org-direct"),
		"/orgs/acme/actions/repos/widgets/DEPLOY_KEY": []byte("repo-direct"),
	}}
	doc := []byte(`
jobs:
  deploy:
    steps:
      - env:
          A: ${{ secrets.DEPLOY_KEY }}
          B: ${{ secrets.ORG_KEY }}
          C: ${{ secrets.GITHUB_TOKEN }}
`)
	got, err = loadWorkflowSecretsForDoc(ctx, kms, "acme", "widgets.git", doc)
	if err != nil {
		t.Fatalf("loadWorkflowSecretsForDoc: %v", err)
	}
	if kms.lastOrg != "acme" {
		t.Fatalf("plane org = %q, want acme", kms.lastOrg)
	}
	if got["SHARED"] != "org-val" || got["OVERRIDE"] != "from-repo" || got["REPO_ONLY"] != "r1" ||
		got["ORG_KEY"] != "org-direct" || got["DEPLOY_KEY"] != "repo-direct" {
		t.Fatalf("secrets = %+v", got)
	}
	if _, hasBuiltIn := got["GITHUB_TOKEN"]; hasBuiltIn {
		t.Fatalf("built-in GITHUB_TOKEN should not be queried from KMS: %+v", got)
	}

	// Real KMS error is surfaced.
	if _, err := loadWorkflowSecrets(ctx, &fakeKMS{err: errors.New("kms offline")}, "acme", "widgets"); err == nil {
		t.Fatal("expected non-absent KMS error to be returned")
	}
}

func TestArtifactStoreRoundTrip(t *testing.T) {
	ctx := t.Context()

	// Nil blobs fails cleanly with ErrNoBlobs.
	if _, err := NewArtifactStore(nil).Put(ctx, "acme", "run_1", "dist.tar", strings.NewReader("x"), 1); !errors.Is(err, objects.ErrNoBlobs) {
		t.Fatalf("nil blobs put = %v, want ErrNoBlobs", err)
	}

	mem := objects.NewMemory()
	as := NewArtifactStore(mem)

	// Put + Get + List + 0-byte artifact.
	payload := "artifact-binary-payload"
	art, err := as.Put(ctx, "acme", "run_1", "build/app.bin", strings.NewReader(payload), int64(len(payload)))
	if err != nil || art.Name != "build/app.bin" || art.Size != int64(len(payload)) {
		t.Fatalf("put: %+v, %v", art, err)
	}
	if _, err := as.Put(ctx, "acme", "run_1", "empty.txt", strings.NewReader(""), 0); err != nil {
		t.Fatalf("put empty: %v", err)
	}

	rc, meta, err := as.Get(ctx, "acme", "run_1", "build/app.bin")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(b) != payload || meta.Size != int64(len(payload)) {
		t.Fatalf("got %q (%+v), want %q", b, meta, payload)
	}

	rc0, meta0, err := as.Get(ctx, "acme", "run_1", "empty.txt")
	if err != nil {
		t.Fatalf("get empty: %v", err)
	}
	b0, _ := io.ReadAll(rc0)
	_ = rc0.Close()
	if len(b0) != 0 || meta0.Size != 0 {
		t.Fatalf("empty got %q (%+v)", b0, meta0)
	}

	list, err := as.List(ctx, "acme", "run_1")
	if err != nil || len(list) != 2 || list[0].Name != "build/app.bin" || list[1].Name != "empty.txt" {
		t.Fatalf("list = %+v, %v", list, err)
	}

	// Missing artifact returns ErrNoBlob.
	if _, _, err := as.Get(ctx, "acme", "run_1", "missing.bin"); !errors.Is(err, objects.ErrNoBlob) {
		t.Fatalf("missing get = %v, want ErrNoBlob", err)
	}

	// Path traversal and invalid coordinates are refused.
	for _, bad := range []struct{ org, run, name string }{
		{"../evil", "run_1", "a"},
		{"acme", "../run_1", "a"},
		{"acme", "run_1", "../secret"},
		{"acme", "run_1", "a/../b"},
		{"acme", "run_1", ""},
	} {
		if _, err := as.Put(ctx, bad.org, bad.run, bad.name, strings.NewReader("x"), 1); err == nil {
			t.Errorf("expected rejection for (%q, %q, %q)", bad.org, bad.run, bad.name)
		}
	}

	// Delete + DeleteRun.
	if err := as.Delete(ctx, "acme", "run_1", "empty.txt"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := as.DeleteRun(ctx, "acme", "run_1"); err != nil {
		t.Fatalf("delete run: %v", err)
	}
	list, err = as.List(ctx, "acme", "run_1")
	if err != nil || len(list) != 0 {
		t.Fatalf("after DeleteRun list = %+v, %v", list, err)
	}
}
