package pref

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/apps/catalog"
)

// TestAppRailAcceptsDirectoryIDsInOrder: a rail of distinct directory ids is
// saved as given, order preserved, and other keys stay opaque.
func TestAppRailAcceptsDirectoryIDsInOrder(t *testing.T) {
	app := mountPrefs(t)
	code, body := as(t, app, http.MethodPatch, "/v1/pref", "u1", "acme", []byte(`{"app_rail":["chat","docs","bot"],"theme":"dark"}`))
	if code != http.StatusOK {
		t.Fatalf("PATCH = %d: %s", code, body)
	}
	var v struct {
		Prefs struct {
			Rail  []string `json:"app_rail"`
			Theme string   `json:"theme"`
		} `json:"prefs"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	if strings.Join(v.Prefs.Rail, ",") != "chat,docs,bot" || v.Prefs.Theme != "dark" {
		t.Fatalf("saved %+v", v.Prefs)
	}
}

func TestAppRailRefusesInvalidRails(t *testing.T) {
	app := mountPrefs(t)
	ids, err := catalog.DirectoryAppIDs()
	if err != nil {
		t.Fatal(err)
	}
	all, _ := json.Marshal(append(append([]string{}, ids...), ids[0]))
	cases := map[string]string{
		"unknown id":  `{"app_rail":["chat","not-an-app"]}`,
		"retired app": `{"app_rail":["sign"]}`,
		"duplicate":   `{"app_rail":["chat","chat"]}`,
		"not array":   `{"app_rail":{"order":["chat"]}}`,
		"not strings": `{"app_rail":[1]}`,
		"too long":    `{"app_rail":` + string(all) + `}`,
	}
	for name, body := range cases {
		code, out := as(t, app, http.MethodPatch, "/v1/pref", "u2", "acme", []byte(body))
		if code != http.StatusBadRequest {
			t.Errorf("%s: PATCH = %d, want 400: %s", name, code, out)
		}
	}
	// Nothing refused was saved.
	_, out := as(t, app, http.MethodGet, "/v1/pref", "u2", "acme", nil)
	if strings.Contains(string(out), "app_rail") {
		t.Fatalf("a refused rail was saved: %s", out)
	}
}

func TestAppRailNullClearsAndEmptyIsAllowed(t *testing.T) {
	app := mountPrefs(t)
	if code, out := as(t, app, http.MethodPatch, "/v1/pref", "u3", "acme", []byte(`{"app_rail":["chat"]}`)); code != http.StatusOK {
		t.Fatalf("set = %d: %s", code, out)
	}
	if code, out := as(t, app, http.MethodPatch, "/v1/pref", "u3", "acme", []byte(`{"app_rail":[]}`)); code != http.StatusOK {
		t.Fatalf("empty = %d: %s", code, out)
	}
	code, out := as(t, app, http.MethodPatch, "/v1/pref", "u3", "acme", []byte(`{"app_rail":null}`))
	if code != http.StatusOK || strings.Contains(string(out), "app_rail") {
		t.Fatalf("null = %d: %s", code, out)
	}
}
