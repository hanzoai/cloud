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
