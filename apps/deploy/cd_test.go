package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/sdk"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var (
	superHeaders = map[string]string{"X-User-Id": "u-z", "X-User-IsAdmin": "true"}
	superInHanzo = map[string]string{"X-User-Id": "u-z", "X-User-IsAdmin": "true", "X-Org-Id": "hanzo"}
	hanzoMember  = map[string]string{"X-User-Id": "u-z", "X-Org-Id": "hanzo"}
	acmeMember   = map[string]string{"X-User-Id": "u-a", "X-Org-Id": "acme"}
	readsOfAnApp = []string{"", "/resource-tree", "/syncwindows", "/revisions/HEAD/metadata"}
)

// stubLabels answers label reads from table, counting them. A digest not in the
// table is a private image this deployment holds no credential for.
func stubLabels(t *testing.T, table map[string]label) *atomic.Int64 {
	t.Helper()
	var reads atomic.Int64
	prev, prevMemo := configLabels, labels
	configLabels = func(_ context.Context, ref string) (label, error) {
		reads.Add(1)
		if l, ok := table[ref]; ok {
			return l, nil
		}
		return label{}, errors.New("UNAUTHORIZED")
	}
	labels = newMemo[label]()
	t.Cleanup(func() { configLabels, labels = prev, prevMemo })
	return &reads
}

// place puts an app of one Deployment under CD, with one live release for each image and
// a pod running the last.
func place(t *testing.T, s *cloud.Service[state], ns, name string, images ...string) App {
	t.Helper()
	st := s.State.store
	for _, image := range images {
		if _, err := st.record(t.Context(), App{Name: name, Namespace: ns}, Cut{Author: "z"}, []*unstructured.Unstructured{workload("Deployment", ns, name, image)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.observe(t.Context(), name, synced, "Healthy", ""); err != nil {
		t.Fatal(err)
	}
	last := images[len(images)-1]
	c, _ := s.State.engine.cluster()
	if err := c.put(t.Context(), workload("Deployment", ns, name, last), false); err != nil {
		t.Fatal(err)
	}
	p := pod(ns, name+"-1", last, map[string]any{"app": name})
	if _, err := s.State.dyn.Resource(podsGVR).Namespace(ns).Create(t.Context(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	a, err := st.app(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func into[T any](t *testing.T, body string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return out
}

// From what runs, to under CD, to a new image, to a bad one, to back again.
func TestAnAppIsAdoptedReleasedAndPutBack(t *testing.T) {
	running := workload("Deployment", "hanzo", "cloud", "cloud:v1"+oneSum)
	running.SetUID("u1")
	running.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "autoscaler", Subresource: "scale"}})
	cluster := on(running, config("hanzo", "routes", "a"))
	s := fakeService()
	s.State.engine.cluster = func() (live, error) { return cluster, nil }
	s.State.engine.tenantCluster = s.State.engine.cluster
	post := func(path, body string, want int) string {
		t.Helper()
		code, got := call(t, s, http.MethodPost, "/v1/cd/applications/"+path, body, superHeaders, nil)
		if code != want {
			t.Fatalf("POST %s = %d %s, want %d", path, code, got, want)
		}
		return got
	}

	post("cloud/releases", `{"images":{"cloud":"cloud`+twoSum+`"}}`, http.StatusNotFound)
	first := into[AppRelease](t, post("cloud/adopt",
		`{"namespace":"hanzo","objects":[{"apiVersion":"apps/v1","kind":"Deployment","name":"cloud"},{"apiVersion":"v1","kind":"ConfigMap","name":"routes"}]}`, http.StatusOK))
	if first.Number != 1 || !first.Current || first.State != stateLive || len(cluster.writes) != 0 {
		t.Fatalf("adopted as %+v, writes %v", first, cluster.writes)
	}
	objs, err := s.State.store.objects(t.Context(), "cloud", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, set, _ := unstructured.NestedInt64(objs[0].Object, "spec", "replicas"); set || objs[0].GetUID() != "" || objs[0].Object["status"] != nil {
		t.Fatalf("recorded %v, want neither the server's fields nor the autoscaler's count", objs[0].Object)
	}

	post("cloud/releases", `{"images":{"cloud":"cloud:v2"}}`, http.StatusBadRequest)
	post("cloud/releases", `{"images":{"other":"cloud`+twoSum+`"}}`, http.StatusBadRequest)
	post("cloud/releases", `{}`, http.StatusBadRequest)
	post("cloud/releases", `{"objects":[{"apiVersion":"v1","kind":"Secret","metadata":{"name":"x"}}]}`, http.StatusBadRequest)
	post("cloud/releases", `{"objects":[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x","namespace":"kube-system"}}]}`, http.StatusBadRequest)

	two := into[AppRelease](t, post("cloud/releases", `{"images":{"cloud":"cloud:v2`+twoSum+`"},"commit":"44cefd58b9"}`, http.StatusOK))
	if two.State != statePending || cluster.image("hanzo", "Deployment", "cloud") != "cloud:v1"+oneSum {
		t.Fatalf("release = %+v; a request must not write the cluster itself", two)
	}
	pass(t.Context(), s)
	if got := cluster.image("hanzo", "Deployment", "cloud"); got != "cloud:v2"+twoSum {
		t.Fatalf("runs %s, want v2", got)
	}

	bad := "cloud:v3@sha256:" + strings.Repeat("3", 64)
	cluster.broken = bad
	post("cloud/releases", `{"images":{"cloud":"`+bad+`"}}`, http.StatusOK)
	pass(t.Context(), s)
	if got := cluster.image("hanzo", "Deployment", "cloud"); got != "cloud:v2"+twoSum {
		t.Fatalf("runs %s after a bad release, want v2", got)
	}
	_, body := call(t, s, http.MethodGet, "/v1/cd/applications/cloud/releases", "", superHeaders, nil)
	h := into[AppReleases](t, body).Releases
	if len(h) != 3 || h[0].State != stateFailed || !strings.Contains(h[0].Reason, "put back as it was") || !h[1].Current || h[1].Commit != "44cefd58b9" {
		t.Fatalf("history = %+v", h)
	}
	pass(t.Context(), s) // the failed one is not tried again
	if got := cluster.image("hanzo", "Deployment", "cloud"); got != "cloud:v2"+twoSum {
		t.Fatalf("runs %s, want v2 still", got)
	}

	// A rollback is a sync to an earlier release, and only to one that was live.
	post("cloud/sync", rollbackTo("3"), http.StatusConflict)
	post("cloud/sync", rollbackTo("2"), http.StatusConflict)
	post("cloud/sync", rollbackTo("9"), http.StatusConflict)
	post("cloud/sync", rollbackTo("1"), http.StatusOK)
	pass(t.Context(), s)
	if got := cluster.image("hanzo", "Deployment", "cloud"); got != "cloud:v1"+oneSum {
		t.Fatalf("runs %s after the rollback, want v1", got)
	}

	// A change made around CD is undone, unless the workload is on hold.
	byHand := workload("Deployment", "hanzo", "cloud", "cloud:hand")
	_ = cluster.put(t.Context(), byHand, false)
	pass(t.Context(), s)
	if got := cluster.image("hanzo", "Deployment", "cloud"); got != "cloud:v1"+oneSum {
		t.Fatalf("runs %s, want the hand's change undone", got)
	}
	byHand.SetAnnotations(map[string]string{holdAnnotation: "z is looking"})
	_ = cluster.put(t.Context(), byHand, false)
	pass(t.Context(), s)
	_, body = call(t, s, http.MethodGet, "/v1/cd", "", superHeaders, nil)
	plane := into[CDPlane](t, body).Applications
	if got := cluster.image("hanzo", "Deployment", "cloud"); got != "cloud:hand" || len(plane) != 1 || plane[0].Sync != unknown || !strings.Contains(plane[0].Reason, "z is looking") {
		t.Fatalf("runs %s and reads %+v, want it held", got, plane)
	}
}

func TestAdoptRefusals(t *testing.T) {
	owned := workload("Deployment", "hanzo", "owned", "x")
	yes := true
	owned.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "hanzo.ai/v1", Kind: "App", Name: "owned", UID: "1", Controller: &yes}})
	cluster := on(owned, config("hanzo", "routes", "a"))
	s := fakeService()
	s.State.engine.cluster = func() (live, error) { return cluster, nil }
	s.State.engine.tenantCluster = s.State.engine.cluster
	for _, c := range []struct {
		why, body string
		want      int
	}{
		{"what another controller writes", `{"namespace":"hanzo","objects":[{"apiVersion":"apps/v1","kind":"Deployment","name":"owned"}]}`, http.StatusConflict},
		{"what does not run", `{"namespace":"hanzo","objects":[{"apiVersion":"apps/v1","kind":"Deployment","name":"nope"}]}`, http.StatusNotFound},
		{"a secret", `{"namespace":"hanzo","objects":[{"apiVersion":"v1","kind":"Secret","name":"key"}]}`, http.StatusBadRequest},
		{"no workload", `{"namespace":"hanzo","objects":[{"apiVersion":"v1","kind":"ConfigMap","name":"routes"}]}`, http.StatusBadRequest},
		{"no namespace", `{"objects":[]}`, http.StatusBadRequest},
		{"a probe that is no address", `{"namespace":"hanzo","probe":["hanzo.ai"],"objects":[]}`, http.StatusBadRequest},
	} {
		if code, body := call(t, s, http.MethodPost, "/v1/cd/applications/x/adopt", c.body, superHeaders, nil); code != c.want {
			t.Errorf("%s: %d %s, want %d", c.why, code, body, c.want)
		}
	}
}

// CD's writes are a platform SuperAdmin's; an org reads the apps in its own namespaces
// and no others, whatever it is called.
func TestCDIsScoped(t *testing.T) {
	s := fakeService()
	place(t, s, "hanzo", "cloud", "cloud"+oneSum)
	place(t, s, "tenant-acme", "acme-web", "web"+oneSum)
	for _, c := range []struct {
		who     string
		headers map[string]string
		sees    string
	}{
		{"SuperAdmin", superHeaders, "cloud acme-web"},
		{"a member of acme", acmeMember, "acme-web"},
		{"a member of the org named like the platform namespace", hanzoMember, ""},
	} {
		for _, path := range []string{"/v1/cd", "/v1/cd/live", "/v1/cd/applications"} {
			code, body := call(t, s, http.MethodGet, path, "", c.headers, nil)
			if code != http.StatusOK {
				t.Fatalf("GET %s as %s = %d %s", path, c.who, code, body)
			}
			for _, app := range []string{"cloud", "acme-web"} {
				if got, want := strings.Contains(body, `"name":"`+app+`"`), strings.Contains(c.sees, app); got != want {
					t.Errorf("GET %s as %s shows %s: %v, want %v", path, c.who, app, got, want)
				}
			}
		}
	}
	for _, suffix := range append(readsOfAnApp, "/releases") {
		path := "/v1/cd/applications/cloud" + suffix
		if code, body := call(t, s, http.MethodGet, path, "", superHeaders, nil); code != http.StatusOK {
			t.Errorf("GET %s = %d %s", path, code, body)
		}
		if code, _ := call(t, s, http.MethodGet, path, "", hanzoMember, nil); code != http.StatusNotFound {
			t.Errorf("GET %s as an org = %d, want 404", path, code)
		}
	}
	for _, path := range []string{"adopt", "releases", "sync"} {
		if code, _ := call(t, s, http.MethodPost, "/v1/cd/applications/acme-web/"+path, `{}`, acmeMember, nil); code != http.StatusForbidden {
			t.Errorf("POST %s as an org member = %d, want 403", path, code)
		}
	}
}

func TestLive(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	stubLabels(t, map[string]label{"ghcr.io/hanzoai/cloud" + twoSum: {Commit: sha, Repo: "https://git.hanzo.ai/hanzoai/cloud"}})
	s := fakeService()
	place(t, s, "hanzo", "cloud", "ghcr.io/hanzoai/cloud:v1"+oneSum, "ghcr.io/hanzoai/cloud:v2"+twoSum, "ghcr.io/hanzoai/cloud:v2"+twoSum)
	_, body := call(t, s, http.MethodGet, "/v1/cd/live?service=cloud&commit="+sha[:8], "", superHeaders, nil)
	out := into[Live](t, body)
	r := out.Services[0]
	if out.Live == nil || !*out.Live || !r.Converged || r.Revision != "3" || r.Images[0].Commit != sha || r.Declared.Tag != "v2" || r.Previous == nil || r.Previous.Tag != "v1" {
		t.Fatalf("live = %s", body)
	}

	// Pods that do not run the release say so.
	if _, err := s.State.store.record(t.Context(), App{Name: "cloud", Namespace: "hanzo"}, Cut{}, []*unstructured.Unstructured{workload("Deployment", "hanzo", "cloud", "ghcr.io/hanzoai/cloud:v1"+oneSum)}); err != nil {
		t.Fatal(err)
	}
	_, body = call(t, s, http.MethodGet, "/v1/cd/live", "", superHeaders, nil)
	if r := into[Live](t, body).Services[0]; r.Converged || strings.Join(r.Drift, ",") != "image" {
		t.Fatalf("live = %s, want drift image", body)
	}
}

func TestImageOfKeepsARegistryPort(t *testing.T) {
	if got := imageOf("localhost:5000/a/b:v1" + oneSum); got.Repository != "localhost:5000/a/b" || got.Tag != "v1" || "@"+got.Digest != oneSum {
		t.Fatalf("%+v", got)
	}
}
