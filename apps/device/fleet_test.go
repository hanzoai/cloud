// Copyright © 2026 Hanzo AI. MIT License.

package device

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

// grid is the org's application identity as the boundary marks it: IAM signs a
// client_credentials token `sub: <owner>/<name>` and the boundary prefixes `app:`.
const grid = "app:acme/hanzo-grid"

// node is a headless hanzod's link body.
func (d device) node(name string) map[string]any {
	return map[string]any{"kind": "node", "name": name, "os": "linux", "arch": "amd64", "version": "0.6.5", "key": d.pub}
}

func (r *rig) linkNode(user string, d device, name string) string {
	r.t.Helper()
	code, body := r.as(http.MethodPost, "/v1/devices", user, "acme", d.node(name))
	if code != http.StatusCreated {
		r.t.Fatalf("link node %s: %d %s", name, code, body)
	}
	var out DeviceLinked
	_ = json.Unmarshal([]byte(body), &out)
	return out.ID
}

func (r *rig) list(user, query string) DeviceList {
	r.t.Helper()
	code, body := r.as(http.MethodGet, "/v1/devices"+query, user, "acme", nil)
	if code != http.StatusOK {
		r.t.Fatalf("list %s%s: %d %s", user, query, code, body)
	}
	var out DeviceList
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		r.t.Fatalf("decode list: %v", err)
	}
	return out
}

// The org's application identity links, beats, lists, reads and revokes its fleet:
// every node is its own device under the one subject, keyed by its own key.
func TestFleetNodeLifecycle(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		dgx, van := newDevice(t), newDevice(t)
		a := r.linkNode(grid, dgx, "dgx")
		b := r.linkNode(grid, van, "van")
		if a == b || !strings.HasPrefix(a, "dev_") {
			t.Fatalf("two nodes, ids %q and %q", a, b)
		}
		// Relinking the same key is the same node.
		if code, body := r.as(http.MethodPost, "/v1/devices", grid, "acme", dgx.node("dgx")); code != http.StatusOK || !strings.Contains(body, a) {
			t.Fatalf("relink: %d %s", code, body)
		}
		// Each node beats with its own key; another node's key is refused.
		if code, body := r.as(http.MethodPost, "/v1/devices/"+a+"/heartbeat", grid, "acme", dgx.beat(a, t0, nil)); code != http.StatusOK {
			t.Fatalf("dgx beat: %d %s", code, body)
		}
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+b+"/heartbeat", grid, "acme", dgx.beat(b, t0, nil)); code != http.StatusUnauthorized {
			t.Fatalf("dgx signing van's beat: want 401, got %d", code)
		}
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+b+"/heartbeat", grid, "acme", van.beat(b, t0, nil)); code != http.StatusOK {
			t.Fatalf("van beat: %d", code)
		}

		got := r.list(grid, "")
		if got.Total != 2 || got.Online != 2 {
			t.Fatalf("fleet list: %+v", got)
		}
		for _, d := range got.Devices {
			if d.Kind != "node" || !d.Fleet || !d.Owned || d.State != "online" {
				t.Fatalf("fleet device: %+v", d)
			}
		}
		if code, body := r.as(http.MethodGet, "/v1/devices/"+a, grid, "acme", nil); code != http.StatusOK || !strings.Contains(body, `"fleet":true`) {
			t.Fatalf("fleet get: %d %s", code, body)
		}

		if code, _ := r.as(http.MethodDelete, "/v1/devices/"+a, grid, "acme", nil); code != http.StatusOK {
			t.Fatalf("fleet revoke: %d", code)
		}
		r.now = t0.Add(time.Minute)
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+a+"/heartbeat", grid, "acme", dgx.beat(a, r.now, nil)); code != http.StatusGone {
			t.Fatalf("beat after revoke: want 410, got %d", code)
		}
		if got := r.list(grid, ""); got.Total != 1 || got.Devices[0].ID != b {
			t.Fatalf("after revoke: %+v", got)
		}
		joined := strings.Join(r.auditRows(), "|")
		for _, w := range []string{"device.link " + a + " " + grid, "device.revoke " + a + " " + grid} {
			if !strings.Contains(joined, w) {
				t.Errorf("audit lacks %q: %s", w, joined)
			}
		}
	})
}

// An application links only nodes, and every op that acts for a person refuses it.
func TestFleetIsRefusedWhatActsForAPerson(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mounted = r.svc
		t.Cleanup(func() { mounted = nil })
		d := newDevice(t)
		for _, kind := range []string{"desktop", "mobile", "tablet", "browser", "cli"} {
			m := d.node("x")
			m["kind"] = kind
			if code, _ := r.as(http.MethodPost, "/v1/devices", grid, "acme", m); code != http.StatusBadRequest {
				t.Errorf("application links %s: want 400, got %d", kind, code)
			}
		}
		id := r.linkNode(grid, d, "dgx")
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", grid, "acme",
			d.beat(id, t0, []SourceProvider{{Provider: "claude", Instance: "claude-1", Kind: "login", State: "ready", Shared: true}})); code != http.StatusOK {
			t.Fatalf("beat: %d", code)
		}
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPatch, "/v1/devices/" + id + "/share", map[string]string{"share_scope": "org"}},
			{http.MethodPost, "/v1/devices/" + id + "/dispatch", map[string]string{"provider": "claude", "instance": "claude-1"}},
			{http.MethodDelete, "/v1/devices/" + id + "/dispatch/lse_0123456789abcdef0123456789abcdef", nil},
			{http.MethodGet, "/v1/devices/accounts", nil},
			{http.MethodPost, "/v1/devices/accounts", map[string]string{"provider": "anthropic", "label": "k", "key": "sk-ant-0123456789"}},
			{http.MethodGet, "/v1/devices/usage", nil},
		} {
			if code, body := r.as(c.method, c.path, grid, "acme", c.body); code != http.StatusForbidden {
				t.Errorf("%s %s: want 403, got %d %s", c.method, c.path, code, body)
			}
		}
		body := report(id, nil)
		if code, resp := r.send("/v1/devices/"+id+"/usage", grid, "acme", body, d.sign(id, body)); code != http.StatusForbidden {
			t.Errorf("usage report: want 403, got %d %s", code, resp)
		}
		// The session plane: a fleet subject owns no session and dispatches nothing.
		if err := Owns(context.Background(), "acme", grid, id); err == nil {
			t.Error("Owns answered a fleet subject")
		}
		ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: grid})
		if out, err := owns(ctx, &client.SourceOwnsIn{ID: id, Subject: grid}); err != nil || out.Owned {
			t.Errorf("owns op: %+v %v", out, err)
		}
		if _, err := dispatchRPC(ctx, &client.SourceDispatchIn{ID: id, Subject: grid, Provider: "claude", Instance: "claude-1"}); err == nil {
			t.Error("dispatchRPC served a fleet subject")
		}
	})
}

// Members of the org read its fleet and nothing more; another org reads none of it,
// and the application reads none of a person's devices.
func TestFleetIsReadOnlyToMembers(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		n := newDevice(t)
		id := r.linkNode(grid, n, "dgx")
		if code, _ := r.as(http.MethodPost, "/v1/devices/"+id+"/heartbeat", grid, "acme",
			n.beat(id, t0, []SourceProvider{{Provider: "ollama", Instance: "ollama-local", Kind: "local_ai", State: "ready", Shared: true}})); code != http.StatusOK {
			t.Fatalf("beat: %d", code)
		}
		mac := r.link("alice", "acme", newDevice(t))
		if code, _ := r.as(http.MethodPatch, "/v1/devices/"+mac+"/share", "alice", "acme", map[string]string{"share_scope": "org"}); code != http.StatusOK {
			t.Fatalf("share: %d", code)
		}

		if got := r.list("alice", ""); got.Total != 1 || got.Devices[0].ID != mac {
			t.Fatalf("alice mine: %+v", got)
		}
		team := r.list("alice", "?scope=team")
		var seen *Device
		for i := range team.Devices {
			if team.Devices[i].ID == id {
				seen = &team.Devices[i]
			}
		}
		if seen == nil || !seen.Fleet || seen.Owned || seen.OwnerLabel != grid || len(seen.Providers) != 0 {
			t.Fatalf("alice sees the fleet node as %+v in %+v", seen, team)
		}
		if code, body := r.as(http.MethodGet, "/v1/devices/"+id, "alice", "acme", nil); code != http.StatusOK || !strings.Contains(body, `"fleet":true`) {
			t.Fatalf("alice get: %d %s", code, body)
		}
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{http.MethodDelete, "/v1/devices/" + id, nil},
			{http.MethodPatch, "/v1/devices/" + id + "/share", map[string]string{"share_scope": "private"}},
			{http.MethodPost, "/v1/devices/" + id + "/dispatch", map[string]string{"provider": "ollama", "instance": "ollama-local"}},
			{http.MethodPost, "/v1/devices/" + id + "/heartbeat", n.beat(id, t0.Add(time.Minute), nil)},
		} {
			if code, body := r.as(c.method, c.path, "alice", "acme", c.body); code != http.StatusNotFound {
				t.Errorf("alice %s %s: want 404, got %d %s", c.method, c.path, code, body)
			}
		}
		if code, _ := r.as(http.MethodGet, "/v1/devices/"+id, "alice", "other", nil); code != http.StatusNotFound {
			t.Errorf("another org reads the fleet: %d", code)
		}
		if got := r.list(grid, "?scope=team"); got.Total != 1 || got.Devices[0].ID != id {
			t.Fatalf("the application lists past its fleet: %+v", got)
		}
		if code, _ := r.as(http.MethodGet, "/v1/devices/"+mac, grid, "acme", nil); code != http.StatusNotFound {
			t.Errorf("the application reads a person's shared device: %d", code)
		}
	})
}

// A fleet is one subject holding many nodes, so its bounds are the fleet's, while a
// person keeps theirs. A person may link a node of their own.
func TestFleetBounds(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		for i := 0; i <= maxActive; i++ {
			r.linkNode(grid, newDevice(t), fmt.Sprintf("n%d", i))
		}
		if got := r.list(grid, ""); got.Total != maxActive+1 {
			t.Fatalf("fleet holds %d, want %d", got.Total, maxActive+1)
		}
		id := r.linkNode("alice", newDevice(t), "alice-box")
		if code, body := r.as(http.MethodGet, "/v1/devices/"+id, "alice", "acme", nil); code != http.StatusOK || strings.Contains(body, `"fleet":true`) {
			t.Fatalf("personal node: %d %s", code, body)
		}
		if a, h := limits("alice"); a != maxActive || h != maxLinksPerHour {
			t.Fatalf("person limits %d/%d", a, h)
		}
		if a, h := limits(grid); a != maxFleet || h != maxFleetLinksPerHour {
			t.Fatalf("fleet limits %d/%d", a, h)
		}
	})
}
