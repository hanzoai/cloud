package settings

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
	app, _ := mountSettings(t, nil)
	code, body := send(t, app, authReq(http.MethodPut, "/v1/settings/personal-rail", "acme", map[string]any{
		"config": map[string]any{
			"app_rail": []string{"chat", "docs", "bot"},
			"theme":    "dark",
		},
	}))
	if code != http.StatusOK {
		t.Fatalf("PUT = %d: %s", code, body)
	}
	var v struct {
		Config struct {
			Rail  []string `json:"app_rail"`
			Theme string   `json:"theme"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	if strings.Join(v.Config.Rail, ",") != "chat,docs,bot" || v.Config.Theme != "dark" {
		t.Fatalf("saved %+v", v.Config)
	}
}

func TestAppRailRefusesInvalidRails(t *testing.T) {
	app, _ := mountSettings(t, nil)
	ids, err := catalog.DirectoryAppIDs()
	if err != nil {
		t.Fatal(err)
	}
	tooLong := append(append([]string{}, ids...), ids[0])
	cases := map[string]any{
		"unknown id":  []string{"chat", "not-an-app"},
		"retired app": []string{"sign"},
		"duplicate":   []string{"chat", "chat"},
		"not array":   map[string]any{"order": []string{"chat"}},
		"not strings": []any{1},
		"too long":    tooLong,
	}
	for name, rail := range cases {
		code, out := send(t, app, authReq(http.MethodPut, "/v1/settings/personal-rail", "acme2", map[string]any{
			"config": map[string]any{"app_rail": rail},
		}))
		if code != http.StatusBadRequest {
			t.Errorf("%s: PUT = %d, want 400: %s", name, code, out)
		}
	}
	// Nothing refused was saved.
	_, out := send(t, app, authReq(http.MethodGet, "/v1/settings/personal-rail", "acme2", nil))
	if strings.Contains(string(out), "app_rail") {
		t.Fatalf("a refused rail was saved: %s", out)
	}
}

func TestAppRailNullClearsAndEmptyIsAllowed(t *testing.T) {
	app, _ := mountSettings(t, nil)
	if code, out := send(t, app, authReq(http.MethodPut, "/v1/settings/personal-rail", "acme3", map[string]any{
		"config": map[string]any{"app_rail": []string{"chat"}},
	})); code != http.StatusOK {
		t.Fatalf("set = %d: %s", code, out)
	}
	if code, out := send(t, app, authReq(http.MethodPut, "/v1/settings/personal-rail", "acme3", map[string]any{
		"config": map[string]any{"app_rail": []string{}},
	})); code != http.StatusOK {
		t.Fatalf("empty = %d: %s", code, out)
	}
	if code, out := send(t, app, authReq(http.MethodPut, "/v1/settings/personal-rail", "acme3", map[string]any{
		"config": map[string]any{"app_rail": nil},
	})); code != http.StatusOK {
		t.Fatalf("null = %d: %s", code, out)
	}
}
