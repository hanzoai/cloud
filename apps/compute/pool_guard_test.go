package compute

import (
	"context"
	"net/http"
	"testing"
)

// poolSpy counts the node pool writes that reach the provider driver.
type poolSpy struct {
	stubCloudDriver
	writes int
}

func (s *poolSpy) CreateNodePool(ctx context.Context, org, cluster string, in *poolCreate) (visorNodePool, error) {
	s.writes++
	return s.stubCloudDriver.CreateNodePool(ctx, org, cluster, in)
}

func (s *poolSpy) ScaleNodePool(ctx context.Context, org, cluster, id string, count int) (visorNodePool, error) {
	s.writes++
	return s.stubCloudDriver.ScaleNodePool(ctx, org, cluster, id, count)
}

func (s *poolSpy) DeleteNodePool(ctx context.Context, org, cluster, id string) error {
	s.writes++
	return s.stubCloudDriver.DeleteNodePool(ctx, org, cluster, id)
}

// Node pools are paid infrastructure: create, scale and delete take an
// organization admin, and a member who is not one reaches no provider.
func TestNodePoolWritesRequireOrgAdmin(t *testing.T) {
	spy := &poolSpy{}
	app := mountNative(t, spy)

	const pools = "/v1/compute/clusters/c1/pools"
	steps := []struct {
		method, path string
		body         any
		want         int
	}{
		{http.MethodPost, pools, map[string]any{"provider": "digitalocean", "name": "workers", "size": "s-2vcpu-4gb", "count": 1}, http.StatusCreated},
		{http.MethodPost, pools + "/dp-workers/scale", map[string]any{"provider": "digitalocean", "count": 3}, http.StatusOK},
		{http.MethodDelete, pools + "/dp-workers", nil, http.StatusNoContent},
	}
	for i, step := range steps {
		code, raw := nativeReq(t, app, step.method, step.path, "acme", false, step.body)
		if code != http.StatusForbidden || spy.writes != i {
			t.Errorf("member %s %s = %d, provider writes %d; want 403 and %d: %s", step.method, step.path, code, spy.writes, i, raw)
		}
		spy.writes = i
		code, raw = nativeReq(t, app, step.method, step.path, "acme", true, step.body)
		if code != step.want || spy.writes != i+1 {
			t.Fatalf("admin %s %s = %d, provider writes %d; want %d and %d: %s", step.method, step.path, code, spy.writes, step.want, i+1, raw)
		}
	}
}
