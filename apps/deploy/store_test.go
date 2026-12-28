package deploy

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/namespace"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	oneSum = "@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	twoSum = "@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// workload is a declared Deployment, StatefulSet or DaemonSet of one container named
// after it.
func workload(kind, ns, name, image string) *unstructured.Unstructured {
	labels := map[string]any{"app": name}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"replicas": int64(3),
			"selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec":     map[string]any{"containers": []any{map[string]any{"name": name, "image": image}}},
			},
		},
	}}
}

func config(ns, name, value string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"data":     map[string]any{"value": value},
	}}
}

// memoryStore is a store of its own for a test that is not about SQL.
func memoryStore() *Store {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		panic(err)
	}
	db.SetMaxOpenConns(1)
	s, err := newStore(db)
	if err != nil {
		panic(err)
	}
	return s
}

// release queues a change of one container's image.
func (s *Store) setImage(t *testing.T, app, container, image string) Cut {
	t.Helper()
	c, err := s.add(t.Context(), Cut{App: app, Author: "z"}, func(was []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
		return was, setImages(was, map[string]string{container: image})
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestStore(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		s, err := newStore(open(namespace.System(), subsystem))
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		if _, err := s.add(ctx, Cut{App: "edge"}, nil); !errors.Is(err, errNoApp) {
			t.Fatalf("a release of an app nobody adopted: %v, want errNoApp", err)
		}

		edge := App{Name: "edge", Namespace: "hanzo", Probe: []string{"https://hanzo.ai"}}
		objs := []*unstructured.Unstructured{workload("DaemonSet", "hanzo", "edge", "edge"+oneSum), config("hanzo", "routes", "a")}
		first, err := s.record(ctx, edge, Cut{Author: "z"}, objs)
		if err != nil {
			t.Fatal(err)
		}
		if first.Number != 1 || first.State != stateLive || len(first.Images) != 1 || first.Images[0].Image != "edge"+oneSum {
			t.Fatalf("adopted as %+v", first)
		}
		back, err := s.objects(ctx, "edge", 1)
		if err != nil {
			t.Fatal(err)
		}
		for i := range objs {
			if !equal(back[i], objs[i]) {
				t.Fatalf("object %d came back as %v, want %v", i, back[i].Object, objs[i].Object)
			}
		}

		// Another app may not declare what this one does.
		var owned *ownedError
		if _, err := s.record(ctx, App{Name: "other", Namespace: "hanzo"}, Cut{}, objs[1:]); !errors.As(err, &owned) || owned.app != "edge" {
			t.Fatalf("a second owner of routes: %v, want it refused", err)
		}
		if _, err := s.app(ctx, "other"); !errors.Is(err, errNoApp) {
			t.Fatalf("a refused adoption left the app behind: %v", err)
		}

		// A newer release overtakes a waiting one and keeps what it changed.
		s.setImage(t, "edge", "edge", "edge"+twoSum)
		three, err := s.add(ctx, Cut{App: "edge"}, func(was []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
			return merge("edge", was, []*unstructured.Unstructured{config("hanzo", "routes", "b")})
		})
		if err != nil {
			t.Fatal(err)
		}
		if three.Images[0].Image != "edge"+twoSum {
			t.Fatalf("release 3 runs %v, want release 2's image kept", three.Images)
		}
		next, ok, err := s.next(ctx, "edge")
		if err != nil || !ok || next.Number != 3 {
			t.Fatalf("next = %+v %v %v, want 3", next, ok, err)
		}
		if _, err := s.record(ctx, edge, Cut{}, objs); !errors.Is(err, errBusy) {
			t.Fatalf("adopting during a release: %v, want errBusy", err)
		}

		// A rolling release is found again, as it was, by whoever leads next.
		if ok, err := s.start(ctx, &next, true); !ok || err != nil {
			t.Fatal(ok, err)
		}
		again, ok, err := s.next(ctx, "edge")
		if err != nil || !ok || again.State != stateRolling || !again.Baseline || !again.StartedAt.Equal(next.StartedAt) {
			t.Fatalf("resumed = %+v %v %v, want %+v", again, ok, err, next)
		}
		four := s.setImage(t, "edge", "edge", "edge"+oneSum)
		if got, _, _ := s.next(ctx, "edge"); got.Number != 3 {
			t.Fatalf("next = %d, want the one rolling before the one waiting", got.Number)
		}
		if err := s.finish(ctx, again, stateFailed, "it broke"); err != nil {
			t.Fatal(err)
		}
		if err := s.finish(ctx, again, stateLive, ""); err == nil {
			t.Fatal("a finished release was finished again")
		}
		if a, _ := s.app(ctx, "edge"); a.Current != 1 {
			t.Fatalf("current = %d after a failure, want 1", a.Current)
		}
		if ok, err := s.start(ctx, &four, false); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if err := s.finish(ctx, four, stateLive, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.observe(ctx, "edge", synced, "Healthy", ""); err != nil {
			t.Fatal(err)
		}
		a, err := s.app(ctx, "edge")
		if err != nil || a.Current != 4 || a.Sync != synced || a.CheckedAt.IsZero() || !slices.Equal(a.Probe, edge.Probe) {
			t.Fatalf("app = %+v %v", a, err)
		}
		recent, err := s.recent(ctx, 3)
		if err != nil {
			t.Fatal(err)
		}
		var states []string
		for _, c := range recent["edge"] {
			states = append(states, c.State)
		}
		if !slices.Equal(states, []string{stateLive, stateFailed, stateSuperseded}) {
			t.Fatalf("recent = %v", states)
		}
	})
}

// Releases made at once each get a number of their own and each keep the others' change.
func TestReleasesAtOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		s, err := newStore(open(namespace.System(), subsystem))
		if err != nil {
			t.Fatal(err)
		}
		names := []string{"a", "b", "c", "d", "e", "f"}
		var objs []*unstructured.Unstructured
		for _, n := range names {
			objs = append(objs, workload("Deployment", "hanzo", n, n+oneSum))
		}
		if _, err := s.record(t.Context(), App{Name: "app", Namespace: "hanzo"}, Cut{}, objs); err != nil {
			t.Fatal(err)
		}
		errs := make(chan error)
		for _, n := range names {
			go func() {
				_, err := s.add(context.Background(), Cut{App: "app"}, func(was []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
					return was, setImages(was, map[string]string{n: n + twoSum})
				})
				errs <- err
			}()
		}
		for range names {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		next, _, err := s.next(t.Context(), "app")
		if err != nil || next.Number != int64(len(names)+1) {
			t.Fatalf("next = %+v %v", next, err)
		}
		for _, u := range next.Images {
			if u.Image != u.Container+twoSum {
				t.Fatalf("the last release lost a change: %+v", next.Images)
			}
		}
	})
}
