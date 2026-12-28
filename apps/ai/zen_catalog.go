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
		if err := json.Unmarshal(row, &hdr); err == nil && aimodel.IsRetiredOrPrivateZen(hdr.ID) {
			changed = true
			continue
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
