package dns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"zap-proto.io/zip"
)

// ── Idempotent Zone Sync (/v1/edge/dns/sync?provider=cloudflare) ──────────────────

type cfSyncRequest struct {
	Provider string         `json:"provider,omitempty"`
	Zone     string         `json:"zone,omitempty"`
	ZoneID   string         `json:"zone_id,omitempty"`
	Records  []cfSyncRecord `json:"records"`
	DryRun   bool           `json:"dry_run"`
	Prune    bool           `json:"prune,omitempty"`
}

type cfSyncRecord struct {
	Type     string `json:"type"`
	Name     string `json:"name"`
	Content  string `json:"content"`
	Proxied  *bool  `json:"proxied,omitempty"`
	TTL      int    `json:"ttl,omitempty"`
	Priority *int   `json:"priority,omitempty"`
	Comment  string `json:"comment,omitempty"`
}

type cfLiveRecord struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Content  string `json:"content"`
	Proxied  bool   `json:"proxied"`
	TTL      int    `json:"ttl"`
	Priority *int   `json:"priority,omitempty"`
	Comment  string `json:"comment,omitempty"`
}

type cfSyncAction struct {
	Action   string `json:"action"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Content  string `json:"content"`
	Proxied  *bool  `json:"proxied,omitempty"`
	TTL      int    `json:"ttl,omitempty"`
	Priority *int   `json:"priority,omitempty"`
	Comment  string `json:"comment,omitempty"`
	Applied  bool   `json:"applied"`
}

type cfSyncResponse struct {
	Provider  string         `json:"provider"`
	DryRun    bool           `json:"dry_run"`
	Zone      string         `json:"zone"`
	ZoneID    string         `json:"zone_id"`
	Created   int            `json:"created"`
	Updated   int            `json:"updated"`
	Unchanged int            `json:"unchanged"`
	Deleted   int            `json:"deleted,omitempty"`
	Actions   []cfSyncAction `json:"actions"`
}

func (cl *cfClient) handleSync(c *zip.Ctx) error {
	var req cfSyncRequest
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return c.JSON(http.StatusBadRequest, fail("bad_request", "invalid json body"))
	}
	if strings.EqualFold(strings.TrimSpace(c.Query("dry_run")), "true") {
		req.DryRun = true
	}

	zoneID, zoneName, err := cl.resolveSyncZone(c.Context(), req.ZoneID, req.Zone)
	if err != nil {
		return cfWriteErr(c, err)
	}

	desired := make([]cfSyncRecord, 0, len(req.Records))
	for i, r := range req.Records {
		nr, verr := normalizeDesiredRecord(r, zoneName)
		if verr != nil {
			return c.JSON(http.StatusBadRequest, fail("bad_request", fmt.Sprintf("records[%d]: %s", i, verr.Error())))
		}
		desired = append(desired, nr)
	}

	live, err := cl.listAllRecords(c.Context(), zoneID)
	if err != nil {
		return cfWriteErr(c, err)
	}

	actions := planCFSync(desired, live, zoneName, req.Prune)
	resp := cfSyncResponse{
		Provider: cfProviderSlug,
		DryRun:   req.DryRun,
		Zone:     zoneName,
		ZoneID:   zoneID,
		Actions:  make([]cfSyncAction, 0, len(actions)),
	}

	for _, act := range actions {
		switch act.Action {
		case "create":
			if !req.DryRun {
				createdID, err := cl.applyCreateRecord(c.Context(), zoneID, act)
				if err != nil {
					return cfWriteErr(c, err)
				}
				act.ID = createdID
				act.Applied = true
			}
			resp.Created++
		case "update":
			if !req.DryRun {
				if err := cl.applyUpdateRecord(c.Context(), zoneID, act); err != nil {
					return cfWriteErr(c, err)
				}
				act.Applied = true
			}
			resp.Updated++
		case "delete":
			if !req.DryRun {
				if _, err := cl.do(c.Context(), http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+act.ID, nil); err != nil {
					return cfWriteErr(c, err)
				}
				act.Applied = true
			}
			resp.Deleted++
		case "unchanged":
			resp.Unchanged++
		}
		resp.Actions = append(resp.Actions, act)
	}

	return c.JSON(http.StatusOK, resp)
}

func (cl *cfClient) resolveSyncZone(ctx context.Context, rawZoneID, rawZone string) (zoneID, zoneName string, err error) {
	rawZoneID = strings.TrimSpace(rawZoneID)
	rawZone = strings.TrimSpace(rawZone)
	if rawZoneID == "" && rawZone == "" {
		return "", "", &cfAPIError{status: http.StatusBadRequest, code: "bad_request", msg: "zone or zone_id is required"}
	}
	if rawZoneID != "" {
		id, ok := validateCFHexID(rawZoneID)
		if !ok {
			return "", "", &cfAPIError{status: http.StatusBadRequest, code: "bad_request", msg: "invalid zone_id"}
		}
		zoneID = id
		if rawZone != "" {
			name, ok := validateCFZoneName(rawZone)
			if !ok {
				return "", "", &cfAPIError{status: http.StatusBadRequest, code: "bad_request", msg: "invalid zone name"}
			}
			zoneName = name
		} else {
			env, derr := cl.do(ctx, http.MethodGet, "/zones/"+zoneID, nil)
			if derr != nil {
				return "", "", derr
			}
			var s cfZoneSummary
			if json.Unmarshal(env.Result, &s) == nil {
				zoneName = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s.Name), "."))
			}
		}
		return zoneID, zoneName, nil
	}

	id, name, _, err := cl.resolveZone(ctx, rawZone)
	if err != nil {
		return "", "", err
	}
	if name == "" {
		env, derr := cl.do(ctx, http.MethodGet, "/zones/"+id, nil)
		if derr != nil {
			return "", "", derr
		}
		var s cfZoneSummary
		if json.Unmarshal(env.Result, &s) == nil {
			name = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s.Name), "."))
		}
	}
	return id, name, nil
}

func (cl *cfClient) listAllRecords(ctx context.Context, zoneID string) ([]cfLiveRecord, error) {
	var all []cfLiveRecord
	for page := 1; page <= cfMaxSyncPages; page++ {
		path := fmt.Sprintf("/zones/%s/dns_records?per_page=%d&page=%d", zoneID, cfSyncPageSize, page)
		env, err := cl.do(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		var batch []cfLiveRecord
		if len(env.Result) > 0 && string(env.Result) != "null" {
			if err := json.Unmarshal(env.Result, &batch); err != nil {
				return nil, &cfAPIError{status: http.StatusBadGateway, code: "bad_gateway", msg: "cloudflare returned malformed dns_records"}
			}
		}
		all = append(all, batch...)
		var info struct {
			TotalPages int `json:"total_pages"`
		}
		if len(env.ResultInfo) > 0 {
			_ = json.Unmarshal(env.ResultInfo, &info)
		}
		if len(batch) < cfSyncPageSize || (info.TotalPages > 0 && page >= info.TotalPages) {
			break
		}
	}
	return all, nil
}

func (cl *cfClient) applyCreateRecord(ctx context.Context, zoneID string, act cfSyncAction) (string, error) {
	env, err := cl.do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", syncActionPayload(act))
	if err != nil {
		return "", err
	}
	var res struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(env.Result, &res)
	return strings.TrimSpace(res.ID), nil
}

func (cl *cfClient) applyUpdateRecord(ctx context.Context, zoneID string, act cfSyncAction) error {
	recID, ok := validateCFHexID(act.ID)
	if !ok {
		return &cfAPIError{status: http.StatusBadGateway, code: "bad_gateway", msg: "cloudflare returned invalid record id"}
	}
	_, err := cl.do(ctx, http.MethodPut, "/zones/"+zoneID+"/dns_records/"+recID, syncActionPayload(act))
	return err
}

func syncActionPayload(act cfSyncAction) map[string]any {
	ttl := act.TTL
	if ttl <= 0 || (act.Proxied != nil && *act.Proxied) {
		ttl = 1
	}
	payload := map[string]any{
		"type":    act.Type,
		"name":    act.Name,
		"content": act.Content,
		"ttl":     ttl,
	}
	if act.Proxied != nil {
		payload["proxied"] = *act.Proxied
	}
	if act.Priority != nil {
		payload["priority"] = *act.Priority
	}
	if act.Comment != "" {
		payload["comment"] = act.Comment
	}
	return payload
}

func normalizeDesiredRecord(r cfSyncRecord, zoneName string) (cfSyncRecord, error) {
	t := strings.ToUpper(strings.TrimSpace(r.Type))
	if !cfRecordTypeRE.MatchString(t) {
		return cfSyncRecord{}, errors.New("invalid record type")
	}
	name := normalizeCFRecordName(r.Name, zoneName)
	if name == "" || len(name) > 255 || strings.ContainsAny(name, " \t\r\n") {
		return cfSyncRecord{}, errors.New("invalid record name")
	}
	content := strings.TrimSpace(r.Content)
	if content == "" {
		return cfSyncRecord{}, errors.New("record content is required")
	}
	if r.TTL < 0 {
		return cfSyncRecord{}, errors.New("record ttl cannot be negative")
	}
	return cfSyncRecord{
		Type:     t,
		Name:     name,
		Content:  content,
		Proxied:  r.Proxied,
		TTL:      r.TTL,
		Priority: r.Priority,
		Comment:  strings.TrimSpace(r.Comment),
	}, nil
}

func normalizeCFRecordName(raw, zoneName string) string {
	s := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if s == "" {
		return ""
	}
	if zoneName == "" {
		return s
	}
	if s == "@" {
		return zoneName
	}
	if s == zoneName || strings.HasSuffix(s, "."+zoneName) {
		return s
	}
	return s + "." + zoneName
}

func normalizeCFRecordContent(rrType, raw string) string {
	s := strings.TrimSpace(raw)
	switch strings.ToUpper(rrType) {
	case "CNAME", "MX", "NS", "PTR", "SRV", "ALIAS":
		return strings.ToLower(strings.TrimSuffix(s, "."))
	default:
		return s
	}
}

func cfRecordMatches(desired cfSyncRecord, live cfLiveRecord, zoneName string) bool {
	if strings.ToUpper(live.Type) != desired.Type {
		return false
	}
	if normalizeCFRecordName(live.Name, zoneName) != desired.Name {
		return false
	}
	if normalizeCFRecordContent(desired.Type, live.Content) != normalizeCFRecordContent(desired.Type, desired.Content) {
		return false
	}
	effectiveProxied := live.Proxied
	if desired.Proxied != nil {
		if *desired.Proxied != live.Proxied {
			return false
		}
		effectiveProxied = *desired.Proxied
	}
	if !effectiveProxied && desired.TTL > 0 && desired.TTL != live.TTL {
		return false
	}
	if desired.Priority != nil {
		if live.Priority == nil || *desired.Priority != *live.Priority {
			return false
		}
	}
	if desired.Comment != "" && desired.Comment != strings.TrimSpace(live.Comment) {
		return false
	}
	return true
}

type cfRecordKey struct {
	rrType string
	name   string
}

// planCFSync computes an idempotent, deterministic reconciliation plan comparing
// desired records against live Cloudflare records. Unmanaged live records are
// never deleted unless prune is explicitly true.
func planCFSync(desired []cfSyncRecord, live []cfLiveRecord, zoneName string, prune bool) []cfSyncAction {
	liveMatched := make([]bool, len(live))
	desiredHandled := make([]bool, len(desired))
	planned := make([]cfSyncAction, len(desired))

	totalDesiredByKey := make(map[cfRecordKey]int)
	for _, d := range desired {
		totalDesiredByKey[cfRecordKey{d.Type, d.Name}]++
	}
	totalLiveByKey := make(map[cfRecordKey]int)
	for _, l := range live {
		totalLiveByKey[cfRecordKey{strings.ToUpper(l.Type), normalizeCFRecordName(l.Name, zoneName)}]++
	}

	// Pass 1: exact matches -> unchanged.
	for i, d := range desired {
		for j, l := range live {
			if liveMatched[j] {
				continue
			}
			if cfRecordMatches(d, l, zoneName) {
				liveMatched[j] = true
				desiredHandled[i] = true
				planned[i] = actionFromDesired("unchanged", l.ID, d)
				break
			}
		}
	}

	// Pass 2a: same (type, name, content) with different attributes -> update.
	for i, d := range desired {
		if desiredHandled[i] {
			continue
		}
		wantContent := normalizeCFRecordContent(d.Type, d.Content)
		for j, l := range live {
			if liveMatched[j] {
				continue
			}
			if strings.ToUpper(l.Type) == d.Type &&
				normalizeCFRecordName(l.Name, zoneName) == d.Name &&
				normalizeCFRecordContent(d.Type, l.Content) == wantContent {
				liveMatched[j] = true
				desiredHandled[i] = true
				planned[i] = actionFromDesired("update", l.ID, d)
				break
			}
		}
	}

	// Pass 2b: unambiguous 1-to-1 (type, name) update (e.g., changing A IP or CNAME target).
	remDesiredByKey := make(map[cfRecordKey]int)
	for i, d := range desired {
		if !desiredHandled[i] {
			remDesiredByKey[cfRecordKey{d.Type, d.Name}]++
		}
	}
	remLiveByKey := make(map[cfRecordKey][]int)
	for j, l := range live {
		if !liveMatched[j] {
			k := cfRecordKey{strings.ToUpper(l.Type), normalizeCFRecordName(l.Name, zoneName)}
			remLiveByKey[k] = append(remLiveByKey[k], j)
		}
	}
	for i, d := range desired {
		if desiredHandled[i] {
			continue
		}
		k := cfRecordKey{d.Type, d.Name}
		cands := remLiveByKey[k]
		if remDesiredByKey[k] != 1 || len(cands) != 1 {
			continue
		}
		// Never clobber multi-value TXT records (e.g. SPF/DKIM/verifications)
		// unless there was only a single TXT record on that name.
		if d.Type == "TXT" && (totalLiveByKey[k] != 1 || totalDesiredByKey[k] != 1) {
			continue
		}
		j := cands[0]
		if liveMatched[j] {
			continue
		}
		liveMatched[j] = true
		desiredHandled[i] = true
		planned[i] = actionFromDesired("update", live[j].ID, d)
	}

	// Pass 3: remaining desired records -> create.
	for i, d := range desired {
		if desiredHandled[i] {
			continue
		}
		planned[i] = actionFromDesired("create", "", d)
	}

	// Pass 4: optional prune of unmanaged live records (only when prune == true).
	if prune {
		for j, l := range live {
			if liveMatched[j] {
				continue
			}
			if _, valid := validateCFHexID(l.ID); !valid {
				continue
			}
			proxied := l.Proxied
			planned = append(planned, cfSyncAction{
				Action:   "delete",
				ID:       l.ID,
				Type:     strings.ToUpper(l.Type),
				Name:     normalizeCFRecordName(l.Name, zoneName),
				Content:  l.Content,
				Proxied:  &proxied,
				TTL:      l.TTL,
				Priority: l.Priority,
			})
		}
	}

	return planned
}

func actionFromDesired(action, id string, d cfSyncRecord) cfSyncAction {
	return cfSyncAction{
		Action:   action,
		ID:       id,
		Type:     d.Type,
		Name:     d.Name,
		Content:  d.Content,
		Proxied:  d.Proxied,
		TTL:      d.TTL,
		Priority: d.Priority,
		Comment:  d.Comment,
	}
}
