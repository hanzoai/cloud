package agents

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"zap-proto.io/zip"
)

// linked stands in for the device registry: the devices each (org, person)
// linked. ownsDevice answers from it, and asked records each question.
type linked struct {
	devices map[[2]string][]string
	down    bool
	asked   [][3]string
}

func (l *linked) owns(_ context.Context, org, subject, id string) error {
	l.asked = append(l.asked, [3]string{org, subject, id})
	if l.down {
		return zip.Errorf(http.StatusServiceUnavailable, "device registry: %v", errors.New("unreachable"))
	}
	for _, d := range l.devices[[2]string{org, subject}] {
		if d == id {
			return nil
		}
	}
	return zip.ErrForbidden("deviceId names no device you linked")
}

// machineDevice reads the deviceId a machine lists with.
func machineDevice(t *testing.T, list []byte, id string) string {
	t.Helper()
	var out struct {
		Targets []map[string]any `json:"targets"`
	}
	if err := json.Unmarshal(list, &out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, m := range out.Targets {
		if m["id"] == id {
			s, _ := m["deviceId"].(string)
			return s
		}
	}
	t.Fatalf("%s is not listed: %s", id, list)
	return ""
}

func TestHeartbeatDeviceIDIsTheCallersOwnDevice(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		reg := &linked{devices: map[[2]string][]string{
			{"acme", "ada"}:   {"dev_ada"},
			{"acme", "grace"}: {"dev_grace"},
		}}
		prev := ownsDevice
		ownsDevice = reg.owns
		t.Cleanup(func() { ownsDevice = prev })

		app := mountApp(t, &fakeAI{content: "x"})
		register := func(user string, body map[string]any) (int, []byte) {
			return reqAs(t, app, http.MethodPost, "/v1/agent/targets", "acme", user, false, "", body)
		}
		patch := func(id string, body map[string]any) (int, []byte) {
			return reqAs(t, app, http.MethodPatch, "/v1/agent/targets/"+id, "acme", "ada", false, "", body)
		}
		deviceOn := func(id string) string {
			_, b := reqAs(t, app, http.MethodGet, "/v1/agent/targets", "acme", "ada", false, "", nil)
			return machineDevice(t, b, id)
		}
		beat := map[string]any{"load1": 0.5}

		// A heartbeat naming the caller's own device records it and returns it.
		code, b := register("ada", map[string]any{"label": "dbc", "host": "dbc", "metrics": beat, "deviceId": "dev_ada"})
		var made struct {
			ID       string `json:"id"`
			DeviceID string `json:"deviceId"`
		}
		if code != http.StatusCreated || json.Unmarshal(b, &made) != nil || made.ID == "" {
			t.Fatalf("register want 201, got %d (%s)", code, b)
		}
		if made.DeviceID != "dev_ada" {
			t.Fatalf("register answered deviceId %q, want dev_ada", made.DeviceID)
		}
		if got := deviceOn(made.ID); got != "dev_ada" {
			t.Fatalf("list shows deviceId %q, want dev_ada", got)
		}
		if want := [3]string{"acme", "ada", "dev_ada"}; len(reg.asked) != 1 || reg.asked[0] != want {
			t.Fatalf("registry asked %v, want [%v]", reg.asked, want)
		}

		// Another person's device, or one nobody linked, is refused, on register
		// and on a beat, and nothing is written.
		if code, b := register("ada", map[string]any{"label": "x", "host": "x", "metrics": beat, "deviceId": "dev_grace"}); code != http.StatusForbidden {
			t.Fatalf("register with another's device want 403, got %d (%s)", code, b)
		}
		_, b = reqAs(t, app, http.MethodGet, "/v1/agent/targets", "acme", "ada", false, "", nil)
		var all struct {
			Targets []map[string]any `json:"targets"`
		}
		if json.Unmarshal(b, &all) != nil || len(all.Targets) != 1 {
			t.Fatalf("a refused register created a row: %s", b)
		}
		for _, id := range []string{"dev_grace", "dev_nobody"} {
			if code, b := patch(made.ID, map[string]any{"metrics": beat, "deviceId": id}); code != http.StatusForbidden {
				t.Fatalf("beat with %s want 403, got %d (%s)", id, code, b)
			}
		}
		if got := deviceOn(made.ID); got != "dev_ada" {
			t.Fatalf("a refused beat changed deviceId to %q", got)
		}

		// A beat that names none leaves it; an over-long one is a 400; "" clears it.
		if code, _ := patch(made.ID, map[string]any{"metrics": beat}); code != http.StatusOK {
			t.Fatalf("beat want 200, got %d", code)
		}
		if got := deviceOn(made.ID); got != "dev_ada" {
			t.Fatalf("a beat with no deviceId wiped it: %q", got)
		}
		long := make([]byte, maxTargetID+1)
		for i := range long {
			long[i] = 'd'
		}
		if code, _ := patch(made.ID, map[string]any{"deviceId": string(long)}); code != http.StatusBadRequest {
			t.Fatalf("over-long deviceId want 400, got %d", code)
		}
		if code, _ := patch(made.ID, map[string]any{"deviceId": ""}); code != http.StatusOK {
			t.Fatalf("clear want 200, got %d", code)
		}
		if got := deviceOn(made.ID); got != "" {
			t.Fatalf(`deviceId "" did not clear: %q`, got)
		}

		// A beat re-names it, and a re-link carrying it keeps the one row.
		if code, b := patch(made.ID, map[string]any{"metrics": beat, "deviceId": "dev_ada"}); code != http.StatusOK {
			t.Fatalf("beat with own device want 200, got %d (%s)", code, b)
		}
		code, b = register("ada", map[string]any{"label": "dbc", "host": "dbc", "metrics": beat, "deviceId": "dev_ada"})
		var again struct {
			ID       string `json:"id"`
			DeviceID string `json:"deviceId"`
		}
		if code != http.StatusOK || json.Unmarshal(b, &again) != nil || again.ID != made.ID || again.DeviceID != "dev_ada" {
			t.Fatalf("re-link want 200 on %s with dev_ada, got %d (%s)", made.ID, code, b)
		}

		// When the registry cannot be asked, the beat fails rather than recording
		// an unchecked id.
		reg.down = true
		if code, _ := patch(made.ID, map[string]any{"metrics": beat, "deviceId": "dev_ada"}); code != http.StatusServiceUnavailable {
			t.Fatalf("registry down want 503, got %d", code)
		}
	})
}
