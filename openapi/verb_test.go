package openapi

import (
	"encoding/json"
	"testing"

	"hanzo.ai/cloud/sdk/spec"
)

func TestAVerbAnswersSelfContainedSchemas(t *testing.T) {
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	content := func(media, name string) map[string]any {
		return map[string]any{"content": map[string]any{media: map[string]any{"schema": ref(name)}}}
	}
	d := &spec.Document{
		Paths: map[string]spec.PathItem{"/v1/kms/keys": {"post": &spec.Operation{
			App: "kms", Tags: []string{"kms"}, OperationID: "kms.create", Public: true, Tool: true,
			RequestBody: content("application/json", "Key"),
			Responses:   map[string]any{"202": content("application/json", "Run")},
		}}},
		Components: &spec.Components{Schemas: map[string]any{
			"Key": map[string]any{"type": "object", "properties": map[string]any{"next": ref("Key")}},
			"Run": map[string]any{"type": "object"},
		}},
	}
	_, per := Discover(d)
	verbs, defs, err := details(d, per)
	if err != nil {
		t.Fatal(err)
	}
	r := &rendered{verbs: verbs, defs: defs}
	body, ok := r.detail("/v1/kms", "create")
	if !ok {
		t.Fatal("kms lists no create")
	}
	var got Detail
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Kind != spec.Job {
		t.Errorf("kind = %q, want %q", got.Kind, spec.Job)
	}
	const in = `{"$defs":{"Key":{"properties":{"next":{"$ref":"#/$defs/Key"}},"type":"object"}},"$ref":"#/$defs/Key"}`
	if string(got.In) != in {
		t.Errorf("in = %s", got.In)
	}
	if _, ok := r.detail("/v1/kms", "rm"); ok {
		t.Error("an unlisted verb was answered")
	}
}

func TestKindIsReadOffTheDeclaration(t *testing.T) {
	sse := map[string]any{"200": map[string]any{"content": map[string]any{"text/event-stream": map[string]any{}}}}
	for want, op := range map[string]*spec.Operation{
		"":          {Responses: sse},
		spec.Unary:  {Tool: true},
		spec.Stream: {Tool: true, Responses: sse},
		spec.Job:    {Tool: true, Responses: map[string]any{"202": map[string]any{}}},
	} {
		if got := spec.Kind(op); got != want {
			t.Errorf("Kind = %q, want %q", got, want)
		}
	}
}

func TestAHoldIsNotTheAnswer(t *testing.T) {
	body := map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}}}
	for _, ok := range []string{"200", "204"} {
		op := &spec.Operation{Tool: true, Responses: map[string]any{ok: map[string]any{}, "202": body}}
		if got := spec.Kind(op); got != spec.Unary {
			t.Errorf("%s+202: Kind = %q, want %q", ok, got, spec.Unary)
		}
		if got := output(op); got != nil {
			t.Errorf("%s+202: out = %s, want none", ok, got)
		}
	}
}

func TestAnArrayBodyIsAProperty(t *testing.T) {
	op := &spec.Operation{
		Parameters: []spec.Parameter{{Name: "uid", In: "path", Required: true}},
		RequestBody: map[string]any{"content": map[string]any{"application/json": map[string]any{
			"schema": map[string]any{"type": "array"},
		}}},
	}
	got, err := input(op, nil)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"properties":{"body":{"type":"array"},"uid":{}},"required":["uid","body"],"type":"object"}`
	if string(got) != want {
		t.Errorf("in = %s", got)
	}
}

func TestAVerbAnswersWhereTheCapabilityReadsItsRoot(t *testing.T) {
	d := &spec.Document{Paths: map[string]spec.PathItem{"/v1/agent": {"get": &spec.Operation{
		App: "agent", Tags: []string{"agent"}, OperationID: "agent.list", Public: true, Tool: true,
	}}}}
	_, per := Discover(d)
	verbs, defs, err := details(d, per)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := (&rendered{verbs: verbs, defs: defs}).detail("/v1/agent", "list"); !ok {
		t.Error("agent's list was not answered")
	}
}
