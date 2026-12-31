package manifest

import "testing"

func TestGone(t *testing.T) {
	for _, p := range dead {
		if !Gone(p) || !Gone(p+"/x") {
			t.Errorf("%s is not gone", p)
		}
		for _, a := range Apps {
			for _, pre := range a.Prefixes {
				if Gone(pre) {
					t.Errorf("%s claims retired %s", a.Name, pre)
				}
			}
		}
	}
	if Gone("/v1/responses") {
		t.Error("a live address is gone")
	}
}
