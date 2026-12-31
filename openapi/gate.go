package openapi

// The naming gate. An operation is <svc>.<verb> under /v1/<svc>, both names one
// lowercase word, declared typed so it has a kind. gate.txt lists the operations
// that break this, and only loses lines.

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"hanzo.ai/cloud/sdk/spec"
)

var word = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

// Gate returns every offence in d, one line each, sorted:
//
//	svc <svc>                      the capability's name is not one word
//	name <METHOD> <path> <id>      the id is not <svc>.<verb> with a one-word verb
//	kind <METHOD> <path>           untyped, so no kind ([spec.Kind])
//	prefix <METHOD> <path> <svc>   served outside /v1/<svc>
//	dup <svc> <verb>               two operations answer to one verb
func Gate(d *spec.Document) []string {
	found := map[string]bool{}
	verbs := map[string]bool{}
	for path, item := range d.Paths {
		for method, op := range item {
			svc, at := op.App, strings.ToUpper(method)+" "+path
			if !word.MatchString(svc) {
				found["svc "+svc] = true
			}
			if verb, ok := strings.CutPrefix(op.OperationID, svc+"."); !ok || !word.MatchString(verb) {
				found["name "+at+" "+op.OperationID] = true
			}
			if spec.Kind(op) == "" {
				found["kind "+at] = true
			}
			if root(path) != "/v1/"+svc && !protocol(path, svc) {
				found["prefix "+at+" "+svc] = true
			}
			key := svc + " " + Verb(svc, op.OperationID)
			if verbs[key] {
				found["dup "+key] = true
			}
			verbs[key] = true
		}
	}
	return slices.Sorted(maps.Keys(found))
}

// ReadGate reads the committed offences.
func ReadGate(path string) ([]string, error) { return lines(path) }
