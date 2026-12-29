package platform

// Platform runs on every replica. These tests stand a second replica beside the first:
// on hanzo-sql a second service with a store pool and a lock of its own over the same
// schema, which is what another pod is; on SQLite the same service, because a file
// belongs to one process.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
)

// holdCD wraps a cdReleaseClient and holds an Apply call where the test says to.
type holdCD struct {
	cdReleaseClient
	hold func(in *client.DeployApplyIn)
}

func (h holdCD) Apply(ctx context.Context, org string, in *client.DeployApplyIn) (*client.DeployApplyOut, error) {
	h.hold(in)
	return h.cdReleaseClient.Apply(ctx, org, in)
}

// An older deploy of an app, held in its /v1/cd release write on one replica, does not
// write after a newer deploy of the same app that another replica carries to live: the
// app's apply-and-finalize is one step across replicas, so /v1/cd ends at the version
// the app records as live.
func TestTwoReplicasApplyOneAppInOrder(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		k := fakeK8s()
		_, first := mountSvcK8s(t, k)
		second := first
		if dialect.Of(first.State.store.db).Postgres() {
			_, second = mountSvcK8s(t, k)
		}
		const org, project = "racer", "web"
		ctx := context.Background()
		app := Application{
			ID: "app_race", Org: org, ProjectID: project, Slug: "api", Name: "api", Environment: "production",
			Source: "image", ImageRepo: "ghcr.io/hanzoai/nginx", ImageTag: "v0", Port: 8080, Replicas: 1,
			EnvJSON: "[]", DomainsJSON: "[]", Status: "created", Namespace: tenantNamespace(org), CreatedAt: 1, UpdatedAt: 1,
		}
		if err := first.State.store.CreateApplication(ctx, app); err != nil {
			t.Fatal(err)
		}
		if err := k.applyService(ctx, org, project, app, "ghcr.io/hanzoai/nginx:v0"); err != nil {
			t.Fatal(err)
		}

		// The older deploy's /v1/cd write is held until the newer one has gone live, or half a
		// second has passed (the lock held the newer one out).
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		baseCD := k.cd
		k.cd = holdCD{baseCD, func(in *client.DeployApplyIn) {
			if in != nil && in.Image != nil && strings.HasSuffix(in.Image.Image, ":v1") {
				once.Do(func() { close(entered) })
				<-release
			}
		}}

		var wg sync.WaitGroup
		deploy := func(s *cloud.Service[state], dep string, version int, tag string) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, _, err := deployTagCore(s, ctx, org, project, app, dep, version, time.Now().Unix(), "ghcr.io/hanzoai/nginx:"+tag, tag, "image", "", nil); err != nil {
					t.Errorf("deploy %s: %v", tag, err)
				}
			}()
		}
		deploy(first, "dep_old", 1, "v1")
		<-entered
		deploy(second, "dep_new", 2, "v2")
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if a, err := first.State.store.GetApplicationByID(ctx, org, app.ID); err == nil && a.CurrentDeploy == "dep_new" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
		wg.Wait()

		// Restore baseCD so crImage reads the fakeCDClient cleanly.
		k.cd = baseCD
		a, err := first.State.store.GetApplicationByID(ctx, org, app.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := crImage(t, k, tenantNamespace(org), "api"); got != "ghcr.io/hanzoai/nginx:v2" || a.CurrentDeploy != "dep_new" {
			t.Fatalf("the /v1/cd release is %s while the app records %s live, want the newer deploy in both", got, a.CurrentDeploy)
		}
	})
}
