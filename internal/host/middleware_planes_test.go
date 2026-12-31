package host

import (
	"net/http"
	"testing"
)

// A plane under /v1/ai keeps the label and the standing rule of the app that
// serves it.
func TestPlanesUnderAI(t *testing.T) {
	for path, want := range map[string]string{
		"/v1/ai/models":          "compute",
		"/V1/AI/Models/m1":       "compute",
		"/v1/ai/engine/replicas": "engine",
		"/v1/ai/prompts":         "prompt",
		"/v1/ai/limits":          "ai",
	} {
		if got := canonicalService(path); got != want {
			t.Errorf("canonicalService(%q) = %q, want %q", path, got, want)
		}
	}
	if !Billable(http.MethodPost, "/v1/ai/models") {
		t.Error("deploying a model needs standing")
	}
	for _, p := range []string{"/v1/ai/prompts", "/v1/ai/engine/replicas"} {
		if Billable(http.MethodPost, p) {
			t.Errorf("%s is free", p)
		}
	}
}
