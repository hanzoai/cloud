package deploy

// engine.go — the leader's pass over the apps (store.go).
//
// Every replica runs this loop and one of them, holding the lease, does the work. A
// release wakes the leader over the bus, whichever replica took it. Between releases a
// pass writes back each app's current release, so a change made around CD is undone, and
// records what it found for every replica to answer from.
//
// Nothing is kept between passes. A leader that stops during a roll (it may be rolling
// itself) leaves the release marked rolling, and the next one repeats it.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/hanzoai/cd/gitops-engine/pkg/health"
)

const (
	engineLease = "deploy:gitops-reconcile"
	// wakeSubject carries no payload: what to do is in the store.
	wakeSubject = "deploy.reconcile.trigger"
	// passInterval is how long a change made around CD can stand.
	passInterval = 5 * time.Minute

	synced    = "Synced"
	outOfSync = "OutOfSync"
	unknown   = "Unknown"
)

func init() { coord.Fence(engineLease) }

type engine struct {
	wake          chan struct{}
	cluster       func() (live, error)
	tenantCluster func() (live, error)
	check         func(context.Context, []string) error
}

func newEngine() *engine {
	return &engine{
		wake: make(chan struct{}, 1),
		cluster: sync.OnceValues(func() (live, error) {
			cfg, err := engineRestConfig()
			if err != nil {
				return nil, err
			}
			return newCluster(cfg)
		}),
		tenantCluster: sync.OnceValues(func() (live, error) {
			cfg, err := tenantEngineRestConfig()
			if err != nil {
				return nil, err
			}
			return newCluster(cfg)
		}),
		check: answers,
	}
}

func isTenantNamespace(ns string) bool {
	return strings.HasPrefix(ns, "tenant-")
}

// clusterFor selects the isolated deploy client for ns. Tenant namespaces
// strictly use hanzo-tenant-cd (never platform hanzocd-application-controller);
// platform namespaces strictly use hanzocd-application-controller.
func (e *engine) clusterFor(ns string) (live, error) {
	if isTenantNamespace(ns) {
		if e.tenantCluster == nil {
			return nil, errors.New("tenant deploy cluster client is not configured")
		}
		return e.tenantCluster()
	}
	return e.cluster()
}

// nudge has the leader look now, whichever replica it is.
func (e *engine) nudge(c *coord.Coord) {
	coord.Wake(e.wake)
	if c != nil && c.Shared() {
		_ = c.Publish(wakeSubject, []byte("{}")) // a lost one costs passInterval
	}
}

// startEngine runs the loop until the app shuts down.
func startEngine(app cloud.Router, s *cloud.Service[state]) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	unsubscribe := func() {}
	if s.Coord != nil && s.Coord.Shared() {
		unsubscribe = s.Coord.Subscribe(wakeSubject, func(string, []byte) { coord.Wake(s.State.engine.wake) }, nil)
	}
	go func() {
		defer close(done)
		coord.RunAsLeader(ctx, s.Coord, engineLease, s.State.engine.wake, passInterval, func(ctx context.Context) { pass(ctx, s) })
	}()
	app.OnShutdown(func(limit context.Context) error {
		unsubscribe()
		cancel()
		select {
		case <-done:
			return s.State.store.Close()
		case <-limit.Done():
			return limit.Err()
		}
	})
}

// pass takes each app in turn. A failed release ends it: the apps after it wait for the
// next pass rather than change while something is wrong.
func pass(ctx context.Context, s *cloud.Service[state]) {
	apps, err := s.State.store.apps(ctx)
	if err != nil {
		s.Log.Error("cd: the apps cannot be read", "err", err)
		return
	}
	if len(apps) == 0 {
		return
	}
	for _, a := range apps {
		if ctx.Err() != nil {
			return
		}
		c, err := s.State.engine.clusterFor(a.Namespace)
		if err != nil {
			s.Log.Error("cd: no cluster", "app", a.Name, "namespace", a.Namespace, "err", err)
			continue
		}
		ok, err := turn(ctx, s, c, a)
		if err != nil {
			s.Log.Warn("cd: app not reconciled", "app", a.Name, "err", err)
		}
		if !ok {
			return
		}
	}
}

// turn brings one app to the release it should run. False is a release that failed.
func turn(ctx context.Context, s *cloud.Service[state], c live, a App) (bool, error) {
	st := s.State.store
	var now []*unstructured.Unstructured
	var err error
	if a.Current > 0 {
		now, err = st.objects(ctx, a.Name, a.Current)
		if err != nil {
			return true, err
		}
	}
	why, err := held(ctx, c, now)
	if err != nil {
		return true, errors.Join(err, st.observe(ctx, a.Name, unknown, a.Health, err.Error()))
	}
	if why != "" {
		status, _ := worst(ctx, c, now)
		return true, st.observe(ctx, a.Name, unknown, status, why)
	}
	next, waiting, err := st.next(ctx, a.Name)
	if err != nil {
		return true, err
	}
	if waiting {
		done, err := release(ctx, s, c, a, now, next)
		if !done || err != nil {
			return done, err
		}
		if now, err = st.objects(ctx, a.Name, next.Number); err != nil {
			return true, err
		}
	}
	if len(now) == 0 {
		return true, nil
	}
	for _, o := range now {
		if err := c.put(ctx, o, false); err != nil {
			status, _ := worst(ctx, c, now)
			return true, errors.Join(err, st.observe(ctx, a.Name, outOfSync, status, id(o)+": "+err.Error()))
		}
	}
	status, message := worst(ctx, c, now)
	return true, st.observe(ctx, a.Name, synced, status, message)
}

// release rolls one release out. It answers true with no error only when it is live.
func release(ctx context.Context, s *cloud.Service[state], c live, a App, was []*unstructured.Unstructured, r Cut) (bool, error) {
	st, e := s.State.store, s.State.engine
	want, err := st.objects(ctx, a.Name, r.Number)
	if err != nil {
		return true, err
	}
	if r.State == statePending {
		if err := admit(ctx, c, a.Name, was, want); err != nil {
			if passing(err) || ctx.Err() != nil {
				return true, err // the cluster did not judge it, so it still waits
			}
			return failed(ctx, s, r, err)
		}
		baseline := len(a.Probe) > 0 && e.check(ctx, a.Probe) == nil
		ok, err := st.start(ctx, &r, baseline)
		if err != nil || !ok {
			return true, errors.Join(err, errors.New("the release was superseded"))
		}
		s.Log.Info("cd: rolling", "app", a.Name, "release", r.Number, "author", r.Author, "probed", baseline)
	}
	var check func(context.Context) error
	if r.Baseline {
		check = func(ctx context.Context) error { return e.check(ctx, a.Probe) }
	}
	if err := roll(ctx, c, was, want, r.StartedAt.Add(rollTimeout), check); err != nil {
		if errors.Is(err, errStopped) {
			return true, err
		}
		return failed(ctx, s, r, err)
	}
	if err := st.finish(ctx, r, stateLive, ""); err != nil {
		return true, err
	}
	s.Log.Info("cd: live", "app", a.Name, "release", r.Number)
	return true, nil
}

func failed(ctx context.Context, s *cloud.Service[state], r Cut, err error) (bool, error) {
	s.Log.Error("cd: release failed", "app", r.App, "release", r.Number, "err", err)
	return false, s.State.store.finish(ctx, r, stateFailed, err.Error())
}

// passing reports an error that says nothing about the release: the API server was not
// reached, or asked to be tried again.
func passing(err error) bool {
	var refused *refusedError
	if errors.As(err, &refused) {
		return false
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return true
	}
	code := status.Status().Code
	return code >= http.StatusInternalServerError || code == http.StatusConflict || code == http.StatusTooManyRequests
}

// worst is the least healthy workload's state, and what it says.
func worst(ctx context.Context, c live, objs []*unstructured.Unstructured) (string, string) {
	out, message := health.HealthStatusHealthy, ""
	for _, o := range objs {
		if !isWorkload(o) {
			continue
		}
		h, m, err := healthOf(ctx, c, o)
		if err != nil {
			h, m = health.HealthStatusUnknown, err.Error()
		}
		if health.IsWorse(out, h) {
			out, message = h, id(o)+": "+m
		}
	}
	return string(out), message
}

// engineAccount is the Kubernetes account every engine read and write is made as. The
// rights to deploy belong to it (universe: infra/k8s/rbac/cd-application-controller.yaml,
// with the admission policy that admits only CD's workloads), never to the account this
// internet-facing process runs under. That one holds a single right here: to impersonate
// this account.
const (
	engineAccount       = "system:serviceaccount:hanzo-cd:hanzocd-application-controller"
	tenantEngineAccount = "system:serviceaccount:hanzo-cd:hanzo-tenant-cd"
)

// asEngineAccount returns cfg acting as engineAccount. A cluster that does not grant the
// impersonation refuses every call, so nothing falls back to this process's own rights.
func asEngineAccount(cfg *rest.Config) *rest.Config {
	out := rest.CopyConfig(cfg)
	out.Impersonate = rest.ImpersonationConfig{UserName: engineAccount}
	return out
}

// asTenantEngineAccount returns cfg acting as tenantEngineAccount, which is confined
// exclusively to tenant-* namespaces by ValidatingAdmissionPolicy/hanzo-tenant-cd-confinement.
func asTenantEngineAccount(cfg *rest.Config) *rest.Config {
	out := rest.CopyConfig(cfg)
	out.Impersonate = rest.ImpersonationConfig{UserName: tenantEngineAccount}
	return out
}

func engineRestConfigFor(impersonate func(*rest.Config) *rest.Config) (*rest.Config, error) {
	cfg, err := rest.InClusterConfig()
	if err == nil {
		cfg = impersonate(cfg)
	} else {
		cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
		if cfg, err = cc.ClientConfig(); err != nil {
			return nil, err
		}
	}
	cfg.UserAgent = userAgent
	return cfg, nil
}

// engineRestConfig is the in-cluster service account acting as engineAccount, or
// KUBECONFIG as itself on a developer's machine: the cluster newClients (deploy.go)
// talks to.
func engineRestConfig() (*rest.Config, error) {
	return engineRestConfigFor(asEngineAccount)
}

func tenantEngineRestConfig() (*rest.Config, error) {
	return engineRestConfigFor(asTenantEngineAccount)
}
