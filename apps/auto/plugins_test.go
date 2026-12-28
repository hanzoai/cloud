package auto

import (
	"encoding/json"
	"testing"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/piece/catalog"
	"hanzo.ai/cloud/script"
)

// The test binary wires the plugin connector catalog exactly as plugin/auto does
// at its composition root, so the catalogue under test is the one production serves.
func init() {
	script.Install(catalog.Program, catalog.Programs())
	provider.UsePieces(provider.Pieces{Catalog: catalog.Pieces})
}

// TestCanonicalPluginStepWireAndLegacyCompatibility proves that canonical
// PLUGIN_TRIGGER / PLUGIN / pluginName / pluginVersion payloads decode and
// flatten identically to legacy PIECE_TRIGGER / PIECE / pieceName payloads
// without breaking existing callers.
func TestCanonicalPluginStepWireAndLegacyCompatibility(t *testing.T) {
	canonicalJSON := `{
		"name": "trigger",
		"type": "PLUGIN_TRIGGER",
		"displayName": "Webhook",
		"settings": {"pluginName": "github", "pluginVersion": "1.0.0", "triggerName": "push"},
		"nextAction": {
			"name": "notify",
			"type": "PLUGIN",
			"displayName": "Notify Slack",
			"settings": {"pluginName": "slack", "actionName": "send_message", "input": {"channel": "#ops"}}
		}
	}`
	legacyJSON := `{
		"name": "trigger",
		"type": "PIECE_TRIGGER",
		"displayName": "Webhook",
		"settings": {"pieceName": "github", "pieceVersion": "1.0.0", "triggerName": "push"},
		"nextAction": {
			"name": "notify",
			"type": "PIECE",
			"displayName": "Notify Slack",
			"settings": {"pieceName": "slack", "actionName": "send_message", "input": {"channel": "#ops"}}
		}
	}`

	var canonicalTrig, legacyTrig FlowTrigger
	if err := json.Unmarshal([]byte(canonicalJSON), &canonicalTrig); err != nil {
		t.Fatalf("unmarshal canonical: %v", err)
	}
	if err := json.Unmarshal([]byte(legacyJSON), &legacyTrig); err != nil {
		t.Fatalf("unmarshal legacy: %v", err)
	}
	if canonicalTrig.Settings.ProviderName != "github" || legacyTrig.Settings.ProviderName != "github" {
		t.Fatalf("trigger provider mismatch: canonical=%q legacy=%q",
			canonicalTrig.Settings.ProviderName, legacyTrig.Settings.ProviderName)
	}
	cSteps := flattenSteps(&FlowVersion{Trigger: &canonicalTrig})
	lSteps := flattenSteps(&FlowVersion{Trigger: &legacyTrig})
	if len(cSteps) != 1 || len(lSteps) != 1 {
		t.Fatalf("expected 1 step each, got canonical=%d legacy=%d", len(cSteps), len(lSteps))
	}
	if cSteps[0].ProviderName != "slack" || cSteps[0].ActionName != "send_message" ||
		lSteps[0].ProviderName != "slack" || lSteps[0].ActionName != "send_message" {
		t.Fatalf("flattened steps mismatch: canonical=%+v legacy=%+v", cSteps[0], lSteps[0])
	}
	if err := requireLinear(ActionTypePlugin); err != nil {
		t.Fatalf("requireLinear(PLUGIN): %v", err)
	}
}
