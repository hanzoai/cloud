package deploy

// live.go — GET /v1/cd/live: which image, and which commit, each app is running, and
// whether that is what its current release says.
//
// The release and CD's verdicts are the store's (store.go). The images are read off the
// pods themselves. The commit an image was built FROM only the registry knows
// (revision.go).

import (
	"context"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"

	"zap-proto.io/zip"
)

// Live is the reply: one row per app the caller may see.
type Live struct {
	// Services is every visible app the query keeps, ordered by namespace
	// then name. Empty, never null.
	Services []Running `json:"services"`
	// Live answers the commit query: whether any listed service runs an image
	// built from that commit. Absent when no commit was asked, and when it cannot
	// be told: an image whose build commit the registry did not answer, such as a
	// private one this deployment holds no credential for, could be the one.
	Live *bool `json:"live,omitempty"`
}

// liveQuery narrows GET /v1/cd/live.
type liveQuery struct {
	// Service lists one service, by the name it is listed under. Empty lists them all.
	Service string `query:"service" json:"service,omitempty"`
	// Commit asks whether the listed services run an image built from this source
	// commit: at least seven hex characters of its sha, matched as a prefix.
	Commit string `query:"commit" json:"commit,omitempty"`
}

// Running is what one service has live.
type Running struct {
	// Name is the app's name in CD.
	Name string `json:"name"`
	// Namespace is where the app's workloads run.
	Namespace string `json:"namespace"`
	// Images are the images the app's pods are running now. Two of one repository is a
	// rollout in progress.
	Images []Image `json:"images"`
	// Revision is the number of the release the app is held at.
	Revision string `json:"revision"`
	// Sync is whether the cluster is at that release: Synced, OutOfSync or Unknown.
	Sync string `json:"sync"`
	// Health is the least healthy workload's state: Healthy, Progressing, Degraded,
	// Suspended, Missing or Unknown.
	Health string `json:"health"`
	// SyncedAt is when that release became live, RFC 3339.
	SyncedAt string `json:"syncedAt,omitempty"`
	// Declared is the app's own image in that release: its first workload's first
	// container.
	Declared *Image `json:"declared,omitempty"`
	// Converged is whether nothing disagrees: Drift is empty.
	Converged bool `json:"converged"`
	// Drift names what disagrees, from: image, no pod runs an image the release
	// declares; sync, the verdict is not Synced; health, the verdict is not Healthy.
	// Empty, never null, when converged.
	Drift []string `json:"drift"`
	// Previous is the image that container ran in the newest earlier live release where
	// it differs: what a rollback returns to. Absent when there is none.
	Previous *Image `json:"previous,omitempty"`
}

// Image is one image reference a service runs.
type Image struct {
	// Ref is the reference exactly as the pods run it.
	Ref string `json:"ref"`
	// Repository is the reference without its tag or digest.
	Repository string `json:"repository"`
	// Tag is the release name, when the reference carries one.
	Tag string `json:"tag,omitempty"`
	// Digest is the sha256 of the bytes, when the reference is pinned by one.
	Digest string `json:"digest,omitempty"`
	// Commit is the source commit the image was built from — its
	// org.opencontainers.image.revision label — where the registry answers it:
	// a digest-pinned image in one of our registries that this deployment can
	// read. Absent means unknown, never "built from nothing".
	Commit string `json:"commit,omitempty"`
	// Repo is the repository that commit is in — the image's
	// org.opencontainers.image.source label, as the build wrote it — where the
	// registry answers it. Absent as Commit is.
	Repo string `json:"repo,omitempty"`
}

// live answers, for each app the caller may see, what it is running and whether that is
// what its current release says: the images its pods run (tag, digest, and the source
// commit and repository each was built from where the registry answers it), the release
// it is held at, CD's sync and health verdicts, the image that release declares, what
// disagrees, and the image to go back to.
//
// `service` lists one app. `commit` — at least seven hex characters of a sha — adds a
// top-level `live`: whether any listed app runs an image built from that commit. A value
// the registry has not yet answered is left out of this answer and read again on the
// next. Read-only, and scoped as /v1/cd is.
func (o ops) live(ctx context.Context, in *liveQuery) (*Live, error) {
	sc, err := scopeOf(ctx)
	if err != nil {
		return nil, err
	}
	return o.liveWithScope(ctx, sc, in)
}

func (o ops) liveWithScope(ctx context.Context, sc scope, in *liveQuery) (*Live, error) {
	if in == nil {
		in = &liveQuery{}
	}
	commit := strings.ToLower(in.Commit)
	if commit != "" && (len(commit) < 7 || strings.Trim(commit, "0123456789abcdef") != "") {
		return nil, zip.ErrBadRequest("commit must be at least seven hex characters of a sha")
	}
	if err := ready(o.s); err != nil {
		return nil, err
	}
	apps, err := o.cdApps(ctx, sc)
	if err != nil {
		return nil, err
	}
	if in.Service != "" {
		apps = slices.DeleteFunc(apps, func(a App) bool { return a.Name != in.Service })
	}
	pods := map[string][]unstructured.Unstructured{}
	out := make([]Running, len(apps))
	for i, a := range apps {
		if _, read := pods[a.Namespace]; !read {
			l, err := o.s.State.dyn.Resource(podsGVR).Namespace(a.Namespace).List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, k8sErr(o.s, "list", err)
			}
			pods[a.Namespace] = l.Items
		}
		if out[i], err = o.running(ctx, a, pods[a.Namespace]); err != nil {
			return nil, storeError(err)
		}
	}

	unknown := origins(ctx, out)
	reply := &Live{Services: out}
	if commit != "" {
		hit := slices.ContainsFunc(out, func(r Running) bool {
			return slices.ContainsFunc(r.Images, func(im Image) bool {
				return im.Commit != "" && strings.HasPrefix(im.Commit, commit)
			})
		})
		if hit || !unknown {
			reply.Live = &hit
		}
	}
	return reply, nil
}

// running is one app's row, without what the registry knows.
func (o ops) running(ctx context.Context, a App, pods []unstructured.Unstructured) (Running, error) {
	var objs []*unstructured.Unstructured
	var err error
	if a.Current > 0 {
		objs, err = o.s.State.store.objects(ctx, a.Name, a.Current)
		if err != nil {
			return Running{}, err
		}
	}
	cuts, err := o.s.State.store.cuts(ctx, a.Name, historyMax)
	if err != nil {
		return Running{}, err
	}
	r := Running{Name: a.Name, Namespace: a.Namespace, Images: podImages(objs, pods),
		Revision: strconv.FormatInt(a.Current, 10), Sync: a.Sync, Health: a.Health, Drift: []string{}}
	var own Used
	for _, c := range cuts {
		switch {
		case len(c.Images) == 0 || c.State != stateLive || c.Number > a.Current:
		case c.Number == a.Current:
			own, r.SyncedAt = c.Images[0], rfc3339(c.FinishedAt)
			im := imageOf(own.Image)
			r.Declared = &im
			if !slices.ContainsFunc(r.Images, func(got Image) bool { return same(got, im) }) {
				r.Drift = append(r.Drift, "image")
			}
		case r.Previous == nil:
			for _, u := range c.Images {
				if u.Workload == own.Workload && u.Container == own.Container && u.Image != own.Image {
					im := imageOf(u.Image)
					r.Previous = &im
				}
			}
		}
	}
	if a.Sync != synced {
		r.Drift = append(r.Drift, "sync")
	}
	if a.Health != "Healthy" {
		r.Drift = append(r.Drift, "health")
	}
	r.Converged = len(r.Drift) == 0
	return r, nil
}

// podImages are the images of the running pods the app's workloads select, sorted.
func podImages(objs []*unstructured.Unstructured, pods []unstructured.Unstructured) []Image {
	refs := map[string]bool{}
	for _, o := range objs {
		want, _, _ := unstructured.NestedStringMap(o.Object, "spec", "selector", "matchLabels")
		if !isWorkload(o) || len(want) == 0 {
			continue
		}
		sel := k8slabels.SelectorFromSet(want)
		for i := range pods {
			phase, _, _ := unstructured.NestedString(pods[i].Object, "status", "phase")
			if phase == "Succeeded" || phase == "Failed" || !sel.Matches(k8slabels.Set(pods[i].GetLabels())) {
				continue
			}
			cs, _, _ := unstructured.NestedSlice(pods[i].Object, "spec", "containers")
			for _, c := range cs {
				if m, ok := c.(map[string]any); ok {
					if ref, _ := m["image"].(string); ref != "" {
						refs[ref] = true
					}
				}
			}
		}
	}
	out := make([]Image, 0, len(refs))
	for _, ref := range slices.Sorted(maps.Keys(refs)) {
		out = append(out, imageOf(ref))
	}
	return out
}

// same reports whether a running image is the declared one: the same image name and
// digest, or tag when nothing pins the bytes. The registry host and organisation are left
// out because the nodes serve oci.hanzo.ai from ghcr.io, so one image can run under
// either; the digest says the bytes are the same either way.
func same(got, want Image) bool {
	return path.Base(got.Repository) == path.Base(want.Repository) && got.Digest == want.Digest &&
		(want.Digest != "" || got.Tag == want.Tag)
}

// origins fills in, inside one budget, the commit and repository each image was built from.
// It reports whether any image's labels went unanswered.
func origins(ctx context.Context, rows []Running) (unknown bool) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var g errgroup.Group
	g.SetLimit(reads)
	var mu sync.Mutex
	got := map[string]label{}
	asked := map[string]bool{}
	for _, r := range rows {
		for _, img := range r.Images {
			ref, ok := pinned(img)
			if !ok || asked[ref] {
				continue
			}
			asked[ref] = true
			g.Go(func() error {
				l, ok := labels.get(ctx, ref, func(ctx context.Context) (label, error) { return configLabels(ctx, ref) })
				if ok {
					mu.Lock()
					got[ref] = l
					mu.Unlock()
				}
				return nil
			})
		}
	}
	_ = g.Wait()
	for i := range rows {
		for j, img := range rows[i].Images {
			ref, ok := pinned(img)
			if !ok {
				continue
			}
			l, answered := got[ref]
			if !answered {
				unknown = true
			}
			rows[i].Images[j].Commit, rows[i].Images[j].Repo = l.Commit, l.Repo
		}
	}
	return unknown
}
