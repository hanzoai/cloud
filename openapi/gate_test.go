package openapi_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/openapi"
	"hanzo.ai/cloud/sdk/spec"
)

const (
	gatePath   = "gate.txt"
	gateHeader = "# Operations that break the naming gate (openapi/gate.go). Lines only leave.\n"
	// gateCeiling is the line count of gate.txt. Lower it as lines leave.
	gateCeiling = 4896
)

func TestGateRules(t *testing.T) {
	typed := func(app, id string) *spec.Operation {
		return &spec.Operation{App: app, OperationID: id, Tool: true}
	}
	for _, c := range []struct {
		path string
		op   *spec.Operation
		want string
	}{
		{"/v1/kms/secrets", typed("kms", "kms.list"), ""},
		{"/v1/kms", typed("kms", "list"), "name GET /v1/kms list"},
		{"/v1/kms", typed("kms", "iam.list"), "name GET /v1/kms iam.list"},
		{"/v1/kms", typed("kms", "kms.listKeys"), "name GET /v1/kms kms.listKeys"},
		{"/v1/kms", typed("kms", "kms.list_keys"), "name GET /v1/kms kms.list_keys"},
		{"/v1/kms", typed("kms", "kms.list-keys"), "name GET /v1/kms kms.list-keys"},
		{"/v1/kms", typed("kms", "kms.keys.list"), "name GET /v1/kms kms.keys.list"},
		{"/v1/kms", &spec.Operation{App: "kms", OperationID: "kms.list"}, "kind GET /v1/kms"},
		{"/v1/vault", typed("kms", "kms.list"), "prefix GET /v1/vault kms"},
		{"/v1/kmsx", typed("kms", "kms.list"), "prefix GET /v1/kmsx kms"},
		{"/v1/admin/kms", typed("kms", "kms.list"), "prefix GET /v1/admin/kms kms"},
		{"/healthz", typed("kms", "kms.health"), "prefix GET /healthz kms"},
		{"/v1/si-at-home", typed("si-at-home", "si-at-home.list"), "svc si-at-home"},
	} {
		got := openapi.Gate(&spec.Document{Paths: map[string]spec.PathItem{c.path: {"get": c.op}}})
		if want := strings.Fields(c.want); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("Gate(%s %s) = %q, want %q", c.path, c.op.OperationID, got, c.want)
		}
	}
	two := &spec.Document{Paths: map[string]spec.PathItem{
		"/v1/kms":      {"get": typed("kms", "kms.list")},
		"/v1/kms/keys": {"get": typed("kms", "list")},
	}}
	if !slices.Contains(openapi.Gate(two), "dup kms list") {
		t.Errorf("Gate passed one verb twice: %q", openapi.Gate(two))
	}
}

// TestGate holds the fleet to gate.txt. With -compose it drops the lines that no
// longer apply; it never adds one.
func TestGate(t *testing.T) {
	subsets, err := openapi.Subsets(manifest.Names(), fromTree, manifest.StageOf)
	if err != nil {
		t.Fatal(err)
	}
	composed, err := openapi.Fleet(subsets)
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	was, err := openapi.ReadGate(gatePath)
	if err != nil {
		t.Fatal(err)
	}
	// -compose drops lines, so it may run below the ceiling; a check may not.
	if len(was) > gateCeiling || *composeOut == "" && len(was) != gateCeiling {
		t.Fatalf("%s has %d lines, gateCeiling is %d", gatePath, len(was), gateCeiling)
	}
	now := openapi.Gate(composed)
	listed := map[string]bool{}
	for _, line := range was {
		listed[line] = true
	}
	var grew, kept []string
	for _, line := range now {
		if listed[line] {
			kept = append(kept, line)
		} else {
			grew = append(grew, line)
		}
	}
	if len(grew) > 0 {
		t.Fatalf("new offences; declare the operation typed as <svc>.<verb> under /v1/<svc>:\n  %s",
			strings.Join(grew, "\n  "))
	}
	if len(kept) == len(was) {
		return
	}
	if *composeOut == "" {
		t.Fatalf("%s lists %d lines that no longer apply; run `make openapi` and lower gateCeiling",
			gatePath, len(was)-len(kept))
	}
	if err := os.WriteFile(gatePath, []byte(gateHeader+strings.Join(kept, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
