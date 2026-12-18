package git

import (
	"context"
	"errors"
	"testing"
)

type maintenanceProbe struct {
	maintain, collect int
	err               error
}

func (p *maintenanceProbe) Maintain(context.Context) (int, int, error) {
	p.maintain++
	return 2, 3, p.err
}

func (p *maintenanceProbe) CollectDue(context.Context) (int, error) {
	p.collect++
	return 3, p.err
}

func TestRepackPause(t *testing.T) {
	for _, tc := range []struct {
		setting         string
		paused, invalid bool
	}{
		{"false", false, false}, {"0", false, false}, {" true ", true, false}, {"1", true, false}, {"typo", true, true},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			paused, err := repackPaused(tc.setting)
			if paused != tc.paused || (err != nil) != tc.invalid {
				t.Fatalf("pause = %v, err = %v", paused, err)
			}
			for _, failure := range []error{nil, errors.New("maintenance failed")} {
				st := &maintenanceProbe{err: failure}
				merged, collected, err := runObjectMaintenance(context.Background(), st, paused)
				if collected != 3 || err != failure {
					t.Fatalf("collected = %d, err = %v", collected, err)
				}
				if paused && (st.maintain != 0 || st.collect != 1 || merged != 0) {
					t.Fatalf("paused: calls = %+v, merged = %d", st, merged)
				}
				if !paused && (st.maintain != 1 || st.collect != 0 || merged != 2) {
					t.Fatalf("enabled: calls = %+v, merged = %d", st, merged)
				}
			}
		})
	}
}
