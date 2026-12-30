// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package ai

import (
	"encoding/json"
	"net/http"
	"strings"

	"hanzo.ai/cloud/internal/aimodel"
	"zap-proto.io/zip"
)

// filterModelsCatalog wraps GET /v1/models so retired Zen aliases (Flash, Max,
// Bolt, 125B, fractional generations, generation-prefixed specialists, and
// retired Zen 6 Coder) and private Zen 8 entries are never advertised in the
// public catalog while preserving backwards-compatible inference request
// routing on POST /v1/* endpoints.
func filterModelsCatalog() zip.Handler {
	return func(c *zip.Ctx) error {
		if c.Method() != http.MethodGet || strings.TrimRight(c.Path(), "/") != "/v1/models" {
			return c.Continue()
		}
		err := c.Continue()
		if err != nil {
			return err
		}
		resp := c.Fiber().Response()
		if resp.StatusCode() != http.StatusOK || len(resp.Header.Peek("Content-Encoding")) > 0 {
			return nil
		}
		raw := resp.Body()
		if filtered, changed := filterModelsEnvelope(raw); changed {
			resp.SetBody(filtered)
		}
		return nil
	}
}

// filterModelsEnvelope strips retired/private Zen entries from a GET /v1/models
// JSON envelope ({"object":"list","data":[...],"models":[]}), preserving all
// kept rows byte-for-byte and every other top-level field unchanged.
func filterModelsEnvelope(raw []byte) ([]byte, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(raw, &env); err != nil {
		return raw, false
	}
	dataRaw, ok := env["data"]
	if !ok || len(dataRaw) == 0 {
		return raw, false
	}
	filtered, changed := filterModelRows(dataRaw)
	if !changed {
		return raw, false
	}
	env["data"] = filtered
	out, err := json.Marshal(env)
	if err != nil {
		return raw, false
	}
	return out, true
}

// filterCatalogArray strips retired/private Zen entries from a JSON array of
// model objects (used by the internal /ai/catalog plane op).
func filterCatalogArray(raw []byte) []byte {
	filtered, changed := filterModelRows(raw)
	if !changed {
		return raw
	}
	return filtered
}

func resolveCanonicalMeta(id string) (aimodel.CanonicalModel, bool) {
	if cm, ok := aimodel.ResolveModel(id); ok && !cm.Deprecated {
		return cm, true
	}
	base := strings.ToLower(strings.TrimSpace(id))
	base = strings.TrimPrefix(base, "zenlm/")
	base = strings.TrimPrefix(base, "hanzo/")
	if cm, ok := aimodel.ResolveModel(base); ok && !cm.Deprecated {
		return cm, true
	}
	return aimodel.CanonicalModel{}, false
}

func enrichModelRow(row json.RawMessage, id string) (json.RawMessage, bool) {
	cm, ok := resolveCanonicalMeta(id)
	if !ok {
		return row, false
	}
	var obj map[string]any
	if err := json.Unmarshal(row, &obj); err != nil || obj == nil {
		return row, false
	}
	if _, exists := obj["family"]; !exists && cm.Family != "" {
		obj["family"] = strings.ToLower(cm.Family)
	}
	if cm.Generation > 0 {
		obj["generation"] = cm.Generation
	}
	if cm.HFRepo != "" {
		obj["hf_repo"] = cm.HFRepo
	}
	if cm.HFRevision != "" {
		obj["hf_revision"] = cm.HFRevision
	}
	if cm.Format != "" {
		obj["format"] = cm.Format
	}
	if cm.GatesTotal > 0 {
		obj["gates_passed"] = cm.GatesPassed
		obj["gates_total"] = cm.GatesTotal
		obj["certified"] = cm.Certified
	}
	if cm.GateStatus != "" {
		obj["gate_status"] = cm.GateStatus
	}
	if cm.Stage != "" {
		obj["stage"] = cm.Stage
	}
	if cm.Visibility != "" {
		obj["visibility"] = cm.Visibility
	}
	if cm.OptInFederated {
		obj["opt_in_federated"] = true
	}
	if cm.ZooURL != "" {
		obj["zoo_url"] = cm.ZooURL
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return row, false
	}
	return out, true
}

func filterModelRows(raw []byte) ([]byte, bool) {
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return raw, false
	}
	kept := make([]json.RawMessage, 0, len(rows))
	changed := false
	for _, row := range rows {
		var hdr struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(row, &hdr); err == nil {
			if aimodel.IsRetiredOrPrivateZen(hdr.ID) {
				changed = true
				continue
			}
			if enriched, ok := enrichModelRow(row, hdr.ID); ok {
				row = enriched
				changed = true
			}
		}
		kept = append(kept, row)
	}
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return raw, false
	}
	return out, true
}
