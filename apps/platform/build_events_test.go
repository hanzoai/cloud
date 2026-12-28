package platform

import (
	"context"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	luxlog "lux.network/log"
)

func TestBuildChanges(t *testing.T) {
	job := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"suspend": true}}}
	job.SetLabels(map[string]string{"hanzo.ai/build": "true"})
	running := job.DeepCopy()
	running.Object["spec"] = map[string]any{"suspend": false}
	completed := running.DeepCopy()
	completed.Object["status"] = map[string]any{"succeeded": int64(1)}
	if !buildChanged(jobsGVR, nil, job) || !buildChanged(jobsGVR, job, running) ||
		!buildChanged(jobsGVR, running, completed) || !buildChanged(jobsGVR, completed, nil) {
		t.Fatal("missed a build admission, start, finish or removal")
	}
	heartbeat := running.DeepCopy()
	heartbeat.SetResourceVersion("42")
	if buildChanged(jobsGVR, running, heartbeat) {
		t.Fatal("metadata update woke build reconciliation")
	}
	app := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
		"phase": "Running", "replicas": int64(1), "readyReplicas": int64(0),
	}}}
	app.SetNamespace("tenant-acme")
	ready := app.DeepCopy()
	ready.Object["status"].(map[string]any)["readyReplicas"] = int64(1)
	if buildChanged(k8s.Apps, nil, app) || !buildChanged(k8s.Apps, app, ready) || buildChanged(k8s.Apps, ready, ready) {
		t.Fatal("only the ready transition should wake live deployment promotion")
	}
}

func TestSandboxCompletionWakesBuilds(t *testing.T) {
	s := &cloud.Service[state]{State: state{reconcileWake: make(chan struct{}, 1)}}
	rec := new(sandboxBuildRecord)
	sb := &sandboxBuilder{wake: func(rec *sandboxBuildRecord) {
		if !rec.done || rec.succeeded {
			t.Fatal("failure was not recorded before notification")
		}
		wakeBuilds(s)
	}}
	sb.finish(rec, false, "failed", "")
	wakeBuilds(s)
	if len(s.State.reconcileWake) != 1 {
		t.Fatal("build events must coalesce")
	}
}

func TestSandboxOutcomeSurvivesHandover(t *testing.T) {
	kv := newValuedMem()
	replica := func(id string) *cloud.Service[state] {
		c := coord.OnBackend(kv, coord.Config{Deployment: "builds", Self: coord.Member{ID: id}, Instance: id, Secret: coordtest.Secret})
		t.Cleanup(func() { c.Close(context.Background()) })
		return &cloud.Service[state]{Coord: c, Log: luxlog.New("test")}
	}
	a, b := replica("a"), replica("b")
	build := Build{Org: "hanzo", ID: "test-build", JobName: sandboxIDForBuild("test-build")}
	sandboxFinished(a, &sandboxBuildRecord{org: build.Org, buildID: build.ID, sandboxID: build.JobName,
		succeeded: true, digest: "sha256:" + strings.Repeat("a", 64)})
	out, ok, err := sandboxResult(b, t.Context(), build)
	if err != nil || !ok || !out.Succeeded || out.Digest != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("missing completion after handover: %+v %v %v", out, ok, err)
	}
	build.Org = "other"
	if _, ok, err := sandboxResult(b, t.Context(), build); err != nil || ok {
		t.Fatal("completion crossed tenants")
	}
}

func TestBuildDeadlines(t *testing.T) {
	deadlines := make(buildDeadlines)
	ctx := context.WithValue(t.Context(), buildClock{}, deadlines)
	k := fakeK8s()
	job := k.buildJobSpec(estate, "pf-wait", "bld_wait", "hanzo", "runner", "push-hanzoai", "", []any{"x"}, defaultArch, nil)
	if _, err := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	s := &cloud.Service[state]{State: state{k8s: k}}
	b := Build{ID: "bld_wait", Org: "hanzo", CreatedAt: time.Now().Unix()}
	if _, queued := buildOverdue(s, ctx, b, buildDeadline); !queued || len(deadlines) != 0 {
		t.Fatal("a suspended build cannot consume its deadline")
	}
	if _, due := deadlines.next(); due != nil {
		t.Fatal("an idle reconciler must have no timer")
	}
	if err := k.dispatchBuilds(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	buildOverdue(s, ctx, b, buildDeadline)
	target, due := deadlines.next()
	if due == nil || target.build != b.ID || !deadlines[target].Equal(time.Unix(b.CreatedAt, 0).Add(buildDeadline)) {
		t.Fatal("unsuspending a build must arm its actual deadline")
	}
	target.set(ctx, time.Time{})
	now := metav1.Now()
	if !lately(ctx, "builder-api", &metav1.ObjectMeta{CreationTimestamp: now}) ||
		!deadlines[buildTarget{builder: "builder-api"}].Equal(now.Add(builderIdle)) {
		t.Fatal("the builder must expire relative to its last use")
	}
}

func TestBuildExpiryIsTargeted(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := t.Context()
		s := &cloud.Service[state]{Log: luxlog.New("test"), State: state{store: newTestStore(t), k8s: fakeK8s()}}
		for _, id := range []string{"one", "two"} {
			b := Build{ID: id, Org: "acme", Status: "building", JobName: "missing-" + id, CreatedAt: time.Now().Add(-2 * buildDeadline).Unix()}
			if err := s.State.store.InsertBuild(ctx, b); err != nil {
				t.Fatal(err)
			}
		}
		buildTarget{org: "acme", build: "one"}.expire(s, ctx)
		for id, want := range map[string]string{"one": "failed", "two": "building"} {
			if b, err := s.State.store.GetBuild(ctx, "acme", id); err != nil || b.Status != want {
				t.Fatalf("%s: want %s, got %s, err %v", id, want, b.Status, err)
			}
		}
	})
}
