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
	for _, a := range Apps {
		if a.Wire != 0 && len(a.Prefixes) == 0 && !Gone("/v1/"+a.Name) {
			t.Errorf("%s is port-only and /v1/%s is not gone", a.Name, a.Name)
		}
	}
	if Gone("/v1/responses") {
		t.Error("a live address is gone")
	}
}

func TestHealth(t *testing.T) {
	for _, name := range []string{"engine", "ml", "prompt", "base"} {
		if got := OwnerOf(Health(name)); got != name {
			t.Errorf("OwnerOf(%s) = %q, want %q", Health(name), got, name)
		}
	}
}
