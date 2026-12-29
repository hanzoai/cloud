package deploy

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func equal(a, b *unstructured.Unstructured) bool { return reflect.DeepEqual(a.Object, b.Object) }

// shelf is a cluster of objects. A workload written to it rolls out at once, unless it
// runs an image named in broken, or in stuck, which never becomes ready.
type shelf struct {
	mu      sync.Mutex
	objs    map[string]*unstructured.Unstructured
	writes  []string
	refuses string // an id the API server will not take
	broken  string
	stuck   string
}

func on(objs ...*unstructured.Unstructured) *shelf {
	s := &shelf{objs: map[string]*unstructured.Unstructured{}}
	for _, o := range objs {
		_ = s.put(context.Background(), o, false)
	}
	s.writes = nil
	return s
}

func (s *shelf) get(_ context.Context, o *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if got := s.objs[o.GetNamespace()+"/"+id(o)]; got != nil {
		return got.DeepCopy(), nil
	}
	return nil, nil
}

func (s *shelf) put(ctx context.Context, o *unstructured.Unstructured, dry bool) error {
	if id(o) == s.refuses {
		return &refusedError{"no such field"}
	}
	cur, _ := s.get(ctx, o)
	next := o.DeepCopy()
	if cur != nil {
		if next = replace(cur, o); equal(cur, next) {
			return nil
		}
	}
	if dry {
		return nil
	}
	if isWorkload(next) {
		next.SetGeneration(next.GetGeneration() + 1)
		image := used([]*unstructured.Unstructured{next})[0].Image
		status := map[string]any{"observedGeneration": next.GetGeneration(), "replicas": int64(3), "updatedReplicas": int64(3), "readyReplicas": int64(3), "availableReplicas": int64(3)}
		switch image {
		case s.broken:
			status["updatedReplicas"] = int64(1)
			status["conditions"] = []any{map[string]any{"type": "Progressing", "status": "False", "reason": "ProgressDeadlineExceeded"}}
		case s.stuck:
			status["updatedReplicas"] = int64(1)
		}
		next.Object["status"] = status
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[next.GetNamespace()+"/"+id(next)] = next
	s.writes = append(s.writes, id(next))
	return nil
}

func (s *shelf) list(_ context.Context, ns string) ([]*unstructured.Unstructured, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*unstructured.Unstructured
	for _, o := range s.objs {
		if isWorkload(o) && o.GetNamespace() == ns {
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *shelf) watch(context.Context, *unstructured.Unstructured) <-chan struct{} { return nil }

func (s *shelf) drop(_ context.Context, o *unstructured.Unstructured) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objs, o.GetNamespace()+"/"+id(o))
	return nil
}

func (s *shelf) image(ns, kind, name string) string {
	got, _ := s.get(context.Background(), workload(kind, ns, name, ""))
	if got == nil {
		return ""
	}
	return used([]*unstructured.Unstructured{got})[0].Image
}

func TestReplaceKeepsOnlyWhatAReleaseDoesNotOwn(t *testing.T) {
	cur := workload("Deployment", "hanzo", "cloud", "cloud"+oneSum)
	cur.SetResourceVersion("7")
	cur.SetAnnotations(map[string]string{"deployment.kubernetes.io/revision": "4", "team": "old"})
	_ = unstructured.SetNestedField(cur.Object, int64(9), "spec", "replicas")
	_ = unstructured.SetNestedField(cur.Object, "added by hand", "spec", "template", "spec", "hostname")
	_ = unstructured.SetNestedField(cur.Object, "noon", "spec", "template", "metadata", "annotations", restartedAnnotation)
	cur.Object["status"] = map[string]any{"replicas": int64(9)}

	want := workload("Deployment", "hanzo", "cloud", "cloud"+twoSum)
	want.SetAnnotations(map[string]string{"team": "new"})
	unstructured.RemoveNestedField(want.Object, "spec", "replicas")

	got := replace(cur, want)
	str := func(path ...string) any { v, _, _ := unstructured.NestedFieldNoCopy(got.Object, path...); return v }
	if got.GetResourceVersion() != "7" || got.GetAnnotations()["deployment.kubernetes.io/revision"] != "4" || got.GetAnnotations()["team"] != "new" {
		t.Fatalf("metadata = %v", str("metadata"))
	}
	if str("spec", "replicas") != int64(9) {
		t.Fatalf("replicas = %v, want what the autoscaler set", str("spec", "replicas"))
	}
	if str("spec", "template", "spec", "hostname") != nil {
		t.Fatal("a field the release does not declare was kept")
	}
	if str("spec", "template", "metadata", "annotations", restartedAnnotation) != "noon" {
		t.Fatal("writing the release would restart the pods again")
	}
	if used([]*unstructured.Unstructured{got})[0].Image != "cloud"+twoSum || str("status", "replicas") != int64(9) {
		t.Fatalf("got %v", got.Object)
	}
}

func TestAdmit(t *testing.T) {
	was := []*unstructured.Unstructured{workload("Deployment", "hanzo", "cloud", "cloud"+oneSum)}
	stranger := config("hanzo", "routes", "a")
	twin := workload("StatefulSet", "hanzo", "cloud", "cloud"+twoSum)
	mine := config("hanzo", "routes", "a")
	mine.SetLabels(map[string]string{appLabel: "cloud"})
	for _, c := range []struct {
		name string
		live *shelf
		add  *unstructured.Unstructured
		want string
	}{
		{"a new object", on(was...), stranger, ""},
		{"an object that runs and nobody recorded", on(was[0], stranger), stranger, "adopt it first"},
		{"an object a stopped roll of this app made", on(was[0], mine), mine, ""},
		{"a second set of the same pods", on(was...), twin, "would select the pods of the live Deployment/cloud"},
	} {
		err := admit(t.Context(), c.live, "cloud", was, append(was, c.add))
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		if len(c.live.writes) != 0 {
			t.Errorf("%s: admission wrote %v", c.name, c.live.writes)
		}
	}
	bad := on(was...)
	bad.refuses = "Deployment/cloud"
	if err := admit(t.Context(), bad, "cloud", was, was); err == nil || !strings.Contains(err.Error(), "the cluster refuses Deployment/cloud") {
		t.Fatalf("a refused object: %v", err)
	}
}

func TestRoll(t *testing.T) {
	a, b := "a"+oneSum, "b"+oneSum
	was := []*unstructured.Unstructured{workload("Deployment", "hanzo", "a", a), workload("Deployment", "hanzo", "b", b), config("hanzo", "routes", "old")}
	want := func(ai, bi string) []*unstructured.Unstructured {
		return []*unstructured.Unstructured{workload("Deployment", "hanzo", "a", ai), workload("Deployment", "hanzo", "b", bi), config("hanzo", "routes", "new")}
	}
	routes := func(c *shelf) any {
		o, _ := c.get(context.Background(), config("hanzo", "routes", ""))
		v, _, _ := unstructured.NestedString(o.Object, "data", "value")
		return v
	}
	down := errors.New("status 502")

	t.Run("live", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, asked := on(was...), atomic.Int64{}
			err := roll(t.Context(), c, was, want("a"+twoSum, "b"+twoSum), time.Now().Add(rollTimeout), func(context.Context) error { asked.Add(1); return nil })
			if err != nil || strings.Join(c.writes, " ") != "ConfigMap/routes Deployment/a Deployment/b" {
				t.Fatalf("%v, writes %v", err, c.writes)
			}
			if n := asked.Load(); n < int64(soak/probeEvery)-1 {
				t.Fatalf("the addresses were asked %d times, want all through the soak", n)
			}
			// Another leader doing it all again changes nothing.
			c.writes = nil
			if err := roll(t.Context(), c, was, want("a"+twoSum, "b"+twoSum), time.Now().Add(rollTimeout), nil); err != nil || len(c.writes) != 0 {
				t.Fatalf("repeated: %v, writes %v", err, c.writes)
			}
		})
	})
	t.Run("a pod that does not come up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := on(was...)
			c.broken = "a" + twoSum
			err := roll(t.Context(), c, was, want("a"+twoSum, "b"+twoSum), time.Now().Add(rollTimeout), nil)
			if err == nil || !strings.Contains(err.Error(), "Deployment/a did not roll out") || !strings.Contains(err.Error(), "put back as it was") {
				t.Fatal(err)
			}
			if c.image("hanzo", "Deployment", "a") != a || c.image("hanzo", "Deployment", "b") != b || routes(c) != "old" {
				t.Fatalf("not put back: %v", c.objs)
			}
			for _, w := range c.writes {
				if w == "Deployment/b" {
					t.Fatal("the second workload was written after the first failed")
				}
			}
		})
	})
	t.Run("pods that are ready while nothing answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := on(was...)
			began := time.Now()
			err := roll(t.Context(), c, was, want("a"+twoSum, b), began.Add(rollTimeout), func(context.Context) error {
				if c.image("hanzo", "Deployment", "a") == a {
					return nil
				}
				return down
			})
			if !errors.Is(err, down) || c.image("hanzo", "Deployment", "a") != a {
				t.Fatalf("%v, runs %s", err, c.image("hanzo", "Deployment", "a"))
			}
			if took := time.Since(began); took > 25*time.Second {
				t.Fatalf("put back after %s, longer than a critical pod waits before the next", took)
			}
		})
	})
	t.Run("a roll that never ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := on(was...)
			c.stuck = "a" + twoSum
			began := time.Now()
			err := roll(t.Context(), c, was, want("a"+twoSum, b), began.Add(rollTimeout), nil)
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(began) != rollTimeout || c.image("hanzo", "Deployment", "a") != a {
				t.Fatalf("%v after %s", err, time.Since(began))
			}
		})
	})
	t.Run("a leader that stops", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := on(was...)
			c.stuck = "a" + twoSum
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			if err := roll(ctx, c, was, want("a"+twoSum, b), time.Now().Add(rollTimeout), nil); !errors.Is(err, errStopped) {
				t.Fatal(err)
			}
			if c.image("hanzo", "Deployment", "a") != "a"+twoSum {
				t.Fatal("a leader that only stopped put the release back")
			}
		})
	})
}

func TestWatchProbesNeedsMissesInARow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		n, bad := 0, errors.New("bad")
		go watchProbes(ctx, cancel, probeEvery, func(context.Context) error {
			if n++; n == probeMisses { // one answer after the first misses
				return nil
			}
			return bad
		})
		<-ctx.Done()
		if n != 2*probeMisses || !errors.Is(context.Cause(ctx), bad) {
			t.Fatalf("cancelled after %d checks by %v, want %d", n, context.Cause(ctx), 2*probeMisses)
		}
	})
}
