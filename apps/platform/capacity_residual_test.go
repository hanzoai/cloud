package platform

import (
	"errors"
	"testing"
)

func TestStandardResidualBudget(t *testing.T) {
	pl := placement{need: need{arch: "amd64"}, standard: true, bounds: open, policy: policy{reserve: 20, headroom: 25},
		overhead: amount{mem: 256 * mi}, broker: shape{lim: amount{mem: 128 * mi}},
		runs: map[string][]run{"amd64": {{mem: 3262 * mi}, {mem: 2 * gi}, {mem: gi}}}}
	// This node already hosts a heavy guest. The measured peak needs
	// 4078 MiB with full headroom, 3670 MiB with the existing minimum.
	n := machine("evo", "amd64", "", 16, 16)
	n.limits = 8*gi + 384*mi
	n.other = pl.room(n).mem - n.limits - 4069*mi
	c, err := pl.place([]node{n})
	if err != nil || c.shape.lim.mem != 3685*mi || pl.cost(c.shape).lim.mem != 4069*mi || c.clamped == "" {
		t.Fatalf("budget including VM and broker: %+v %v", c, err)
	}
	if req := c.shape.scheduled(pl.bounds).req; req.mem != DefaultRunnerMemRequestBytes || req.cpu != MinRunnerCPURequestMilli {
		t.Fatalf("expected Burstable QoS compute requests (250m / 256Mi), got %+v", req)
	}
	full := n
	full.name = "van"
	full.limits = 0
	if c, err = pl.place([]node{n, full}); err != nil || c.node != "van" || c.shape.lim.mem != 4078*mi {
		t.Fatalf("prefer full headroom: %+v %v", c, err)
	}
	for _, why := range []string{"peak", "floor", "cold", "live pressure", "heavy", "broker"} {
		p, m := pl, n
		switch why {
		case "peak":
			m.limits += 16 * mi // 3669 MiB, just below the safe peak.
		case "floor":
			p.policy.baseMem = 4 * gi
			p.policy.floorMem = 4 * gi
		case "cold":
			p.runs = map[string][]run{"amd64": {{mem: 3262 * mi}}}
		case "live pressure":
			m.used.mem = m.alloc.mem - 1
		case "heavy":
			p.standard = false
		case "broker":
			p.broker.lim.mem += 32 * mi
		}
		if c, err = p.place([]node{m}); !errors.Is(err, errLane) {
			t.Errorf("%s: want transient wait, got %+v %v", why, c, err)
		}
	}
}
