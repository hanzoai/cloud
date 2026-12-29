package openapi_test

import (
	"encoding/json"
	"testing"

	"hanzo.ai/cloud/sdk/spec"
)

// Product totals can hide a lost operation behind an unrelated addition.
// Keep the record API clients can migrate to, across all three projections.
func TestAIRecordStorageSurvivesChainRetirement(t *testing.T) {
	var ai spec.Document
	if err := json.Unmarshal(fromTree("ai"), &ai); err != nil {
		t.Fatal(err)
	}
	const records = "/v1/ai/records"
	for name, doc := range map[string]*spec.Document{
		"ai": &ai, "internal": committed(t, privatePath), "public": committed(t, publicPath),
	} {
		for _, action := range []string{"commit", "commit-second", "query", "query-second"} {
			if _, ok := doc.Paths[records+"/"+action]; ok {
				t.Errorf("%s still advertises retired records/%s", name, action)
			}
		}
		for suffix, methods := range map[string][]string{
			"":                {"get", "post"},
			"/batch":          {"post"},
			"/{owner}/{name}": {"get", "patch", "put", "delete"},
		} {
			for _, method := range methods {
				if doc.Paths[records+suffix][method] == nil {
					t.Errorf("%s lost %s %s", name, method, records+suffix)
				}
			}
		}
	}
}
