package openapi

// GET /v1/<svc>?verb=<verb>: one operation's input and output as JSON Schema.

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"hanzo.ai/cloud/sdk/spec"
)

// Detail is one verb of a capability. In and Out are self-contained schemas:
// what they reference is under their own $defs.
type Detail struct {
	Verb   string          `json:"verb"`
	Kind   string          `json:"kind,omitempty"`
	Does   string          `json:"does,omitempty"`
	Method string          `json:"method"`
	Href   string          `json:"href"`
	In     json.RawMessage `json:"in"`
	Out    json.RawMessage `json:"out,omitempty"`
}

// Verb is the name an operation is called by within svc: the id past "<svc>.",
// or the whole id where it is not yet spelled that way (openapi/gate.txt).
func Verb(svc, id string) string {
	if verb, ok := strings.CutPrefix(id, svc+"."); ok {
		return verb
	}
	return id
}

// row is one operation of svc as an index lists it.
func row(svc, method, path string, op *spec.Operation) Op {
	return Op{
		OperationID: op.OperationID,
		Verb:        Verb(svc, op.OperationID),
		Kind:        spec.Kind(op),
		Does:        op.Summary,
		Method:      strings.ToUpper(method),
		Href:        path,
	}
}

// details keys every listed operation by its capability's address and verb,
// whether or not the index owns that address, and returns the component schemas
// they reference. Both are kept compact and joined per request, so no schema is
// held twice.
func details(d *spec.Document, per map[string]*Index) (map[string]map[string]Detail, map[string]json.RawMessage, error) {
	defs := map[string]json.RawMessage{}
	if d.Components != nil {
		for name, s := range d.Components.Schemas {
			raw, err := json.Marshal(s)
			if err != nil {
				return nil, nil, err
			}
			defs[name] = raw
		}
	}
	lists := published(d)
	for name, ix := range per {
		if lists[name] == nil {
			lists[name] = ix.Operations // an address subtree, not a capability
		}
	}
	out := make(map[string]map[string]Detail, len(lists))
	for name, list := range lists {
		verbs := make(map[string]Detail, len(list))
		for _, o := range list {
			op := d.Paths[o.Href][strings.ToLower(o.Method)]
			in, err := input(op, defs)
			if err != nil {
				return nil, nil, err
			}
			verbs[o.Verb] = Detail{
				Verb: o.Verb, Kind: o.Kind, Does: o.Does, Method: o.Method, Href: o.Href,
				In: in, Out: output(op),
			}
		}
		out[spec.RootPath+"/"+name] = verbs
	}
	return out, defs, nil
}

// input is the operation's parameters as one object, joined with its request
// body where it has both. A body that is not an object is the `body` property.
func input(op *spec.Operation, defs map[string]json.RawMessage) (json.RawMessage, error) {
	props := map[string]any{}
	required := []string{}
	for _, p := range op.Parameters {
		props[p.Name] = map[string]any{}
		if p.Schema != nil {
			props[p.Name] = p.Schema
		}
		if p.Required {
			required = append(required, p.Name)
		}
	}
	params := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		params["required"] = required
	}
	var body spec.Content
	if raw, err := json.Marshal(op.RequestBody); err == nil {
		_ = json.Unmarshal(raw, &body)
	}
	schema := media(body, "application/json")
	switch {
	case schema == nil:
		return json.Marshal(params)
	case len(props) == 0:
		return schema, nil
	case !object(schema, defs):
		props["body"] = schema
		params["required"] = append(required, "body")
		return json.Marshal(params)
	}
	return json.Marshal(map[string]any{"allOf": []any{params, schema}})
}

// object reports whether schema, or the component it names, is a JSON object.
func object(schema json.RawMessage, defs map[string]json.RawMessage) bool {
	var ref struct {
		Ref string `json:"$ref"`
	}
	if json.Unmarshal(schema, &ref) == nil && ref.Ref != "" {
		schema = defs[strings.TrimPrefix(ref.Ref, "#/components/schemas/")]
	}
	var s struct {
		Type any `json:"type"`
	}
	return json.Unmarshal(schema, &s) == nil && s.Type == "object"
}

// output is the schema of the [spec.Success] answer, nil when it states none.
func output(op *spec.Operation) json.RawMessage {
	replies := spec.Replies(op)
	return media(replies[spec.Success(replies)], "application/json")
}

// media is the schema under the preferred media type, else under the first.
func media(c spec.Content, prefer string) json.RawMessage {
	if m, ok := c.Content[prefer]; ok {
		return m.Schema
	}
	for _, k := range slices.Sorted(maps.Keys(c.Content)) {
		return c.Content[k].Schema
	}
	return nil
}

// closed makes a schema stand alone: component references are rewritten to
// $defs and everything they reach is carried under it.
func closed(schema json.RawMessage, defs map[string]json.RawMessage) (json.RawMessage, error) {
	if !schemaRef.Match(schema) {
		return schema, nil
	}
	const from, to = "#/components/schemas/", "#/$defs/"
	local := func(raw json.RawMessage) json.RawMessage {
		return json.RawMessage(strings.ReplaceAll(string(raw), from, to))
	}
	carried := map[string]json.RawMessage{}
	queue := []json.RawMessage{schema}
	for len(queue) > 0 {
		for _, m := range schemaRef.FindAllSubmatch(queue[0], -1) {
			name := string(m[1])
			if def, ok := defs[name]; ok && carried[name] == nil {
				carried[name] = local(def)
				queue = append(queue, def)
			}
		}
		queue = queue[1:]
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(local(schema), &top); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(carried)
	if err != nil {
		return nil, err
	}
	top["$defs"] = raw
	return json.Marshal(top)
}

// detail is the body of GET <href>?verb=<verb>, or false when href has no such
// verb.
func (r *rendered) detail(href, verb string) ([]byte, bool) {
	d, ok := r.verbs[href][verb]
	if !ok {
		return nil, false
	}
	var err error
	if d.In, err = closed(d.In, r.defs); err != nil {
		return nil, false
	}
	if d.Out != nil {
		if d.Out, err = closed(d.Out, r.defs); err != nil {
			return nil, false
		}
	}
	body, err := json.Marshal(d)
	return body, err == nil
}
