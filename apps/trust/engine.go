package trust

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	htrust "github.com/hanzoai/trust"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/dialect"
)

//go:embed controls.json
var controlsJSON []byte

//go:embed frameworks.json
var frameworksJSON []byte

//go:embed subprocessors.json
var subprocessorsJSON []byte

var dateBoundRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2}))?$`)

type inventoryData struct {
	controls      []map[string]any
	controlByID   map[string]map[string]any
	frameworks    map[string]frameworkDef
	frameworkIDs  []string
	clauseIndex   map[string]bool
	subprocessors []map[string]any
	partyByID     map[string]bool
}

type frameworkDef struct {
	Name      string      `json:"name"`
	Publisher string      `json:"publisher"`
	Edition   string      `json:"edition"`
	Unit      string      `json:"unit"`
	Units     string      `json:"units"`
	Note      string      `json:"note,omitempty"`
	Clauses   []clauseDef `json:"clauses"`
}

type clauseDef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Group string `json:"group,omitempty"`
}

var baseInventory = mustLoadInventory()

func mustLoadInventory() *inventoryData {
	inv, err := loadInventory(controlsJSON, frameworksJSON, subprocessorsJSON)
	if err != nil {
		panic("trust: invalid embedded inventory: " + err.Error())
	}
	return inv
}

func loadInventory(ctrlRaw, fwRaw, spRaw []byte) (*inventoryData, error) {
	var rawCtrls any
	if err := json.Unmarshal(ctrlRaw, &rawCtrls); err != nil {
		return nil, fmt.Errorf("controls.json: %w", err)
	}
	var ctrlList []any
	switch v := rawCtrls.(type) {
	case []any:
		ctrlList = v
	case map[string]any:
		if arr, ok := v["controls"].([]any); ok {
			ctrlList = arr
		} else {
			return nil, errors.New("controls.json: missing controls array")
		}
	default:
		return nil, errors.New("controls.json: unexpected root type")
	}

	controls := make([]map[string]any, 0, len(ctrlList))
	controlByID := make(map[string]map[string]any, len(ctrlList))
	for _, item := range ctrlList {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("controls.json: entry is not an object")
		}
		norm := normalizeControl(m)
		id, _ := norm["id"].(string)
		controls = append(controls, norm)
		controlByID[id] = norm
	}

	var rawFW map[string]json.RawMessage
	if err := json.Unmarshal(fwRaw, &rawFW); err != nil {
		return nil, fmt.Errorf("frameworks.json: %w", err)
	}
	frameworks := make(map[string]frameworkDef, len(rawFW))
	clauseIndex := make(map[string]bool)
	var ids []string
	for id, raw := range rawFW {
		if strings.HasPrefix(id, "$") {
			continue
		}
		var fd frameworkDef
		if err := json.Unmarshal(raw, &fd); err != nil {
			return nil, fmt.Errorf("frameworks.json[%s]: %w", id, err)
		}
		if !frameworkIDRe.MatchString(id) {
			return nil, fmt.Errorf("frameworks.json[%s]: invalid id", id)
		}
		frameworks[id] = fd
		ids = append(ids, id)
		for _, cl := range fd.Clauses {
			clauseIndex[id+":"+cl.ID] = true
		}
	}
	sort.Strings(ids)

	var rawSP any
	if err := json.Unmarshal(spRaw, &rawSP); err != nil {
		return nil, fmt.Errorf("subprocessors.json: %w", err)
	}
	var spList []any
	switch v := rawSP.(type) {
	case []any:
		spList = v
	case map[string]any:
		if arr, ok := v["subprocessors"].([]any); ok {
			spList = arr
		} else {
			return nil, errors.New("subprocessors.json: missing subprocessors array")
		}
	default:
		return nil, errors.New("subprocessors.json: unexpected root type")
	}

	parties := make([]map[string]any, 0, len(spList))
	partyByID := make(map[string]bool, len(spList))
	for _, item := range spList {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("subprocessors.json: entry is not an object")
		}
		parties = append(parties, m)
		if id, ok := m["id"].(string); ok {
			partyByID[id] = true
		}
	}

	return &inventoryData{
		controls:      controls,
		controlByID:   controlByID,
		frameworks:    frameworks,
		frameworkIDs:  ids,
		clauseIndex:   clauseIndex,
		subprocessors: parties,
		partyByID:     partyByID,
	}, nil
}

// normalizeControl mirrors build.mjs normalize() so legacy and current shapes share one representation.
func normalizeControl(c map[string]any) map[string]any {
	enforced, ok := c["enforced"].([]any)
	if !ok {
		if src, ok := c["source"].([]any); ok {
			enforced = src
		} else {
			enforced = []any{}
		}
	}

	var verified []any
	if v, ok := c["verified"].([]any); ok {
		verified = v
	} else {
		verified = []any{}
		if checkStr, ok := c["check"].(string); ok && checkStr != "" {
			verified = append(verified, map[string]any{"method": "read", "at": enforced, "detail": checkStr})
		}
		if ev, ok := c["evidence"].([]any); ok && len(ev) > 0 {
			verified = append(verified, map[string]any{"method": "audit", "actions": ev})
		}
	}

	var mapList []any
	switch m := c["maps"].(type) {
	case []any:
		mapList = m
	case map[string]any:
		status, _ := c["status"].(string)
		strength := "partial"
		if status == "automated" {
			strength = "full"
		}
		mapList = []any{}
		for _, fw := range slices.Sorted(maps.Keys(m)) {
			if clList, ok := m[fw].([]any); ok {
				for _, cid := range clList {
					if cs, ok := cid.(string); ok {
						mapList = append(mapList, map[string]any{"clause": fw + ":" + cs, "strength": strength})
					}
				}
			}
		}
	default:
		mapList = []any{}
	}

	out := map[string]any{
		"id":        c["id"],
		"claim":     c["claim"],
		"mechanism": c["mechanism"],
		"status":    c["status"],
		"enforced":  enforced,
		"verified":  verified,
		"maps":      mapList,
	}
	if v, ok := c["category"].(string); ok && v != "" {
		out["category"] = v
	}
	if v, ok := c["title"].(string); ok && v != "" {
		out["title"] = v
	}
	if v, ok := c["note"].(string); ok && v != "" {
		out["note"] = v
	}
	return out
}

// ── engine ──────────────────────────────────────────────────────────────────

type engine struct {
	store *tenantStore
	home  string
	audit *audit.Recorder
}

type errRollback struct {
	status int
	body   []byte
}

func (e *errRollback) Error() string { return "trust: rollback non-success response" }

type engineResp struct {
	Status int
	Body   []byte
}

func (e *engine) Close() error {
	if e == nil || e.store == nil {
		return nil
	}
	return e.store.Close()
}

func (e *engine) Dispatch(ctx context.Context, org, route, method string, params map[string]string, body any) (*engineResp, error) {
	if err := dialect.Text(org); err != nil {
		return jsonReply(http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()})
	}
	var resp *engineResp
	txErr := e.store.Tx(ctx, org, func(tx *sql.Tx) error {
		r, err := e.handle(ctx, tx, org, route, method, params, body)
		if err != nil {
			return err
		}
		if r.Status >= http.StatusBadRequest {
			return &errRollback{status: r.Status, body: r.Body}
		}
		resp = r
		return nil
	})
	if txErr != nil {
		var rb *errRollback
		if errors.As(txErr, &rb) {
			return &engineResp{Status: rb.status, Body: rb.body}, nil
		}
		return nil, txErr
	}
	return resp, nil
}

func jsonReply(status int, payload any) (*engineResp, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &engineResp{Status: status, Body: b}, nil
}

func errReply(status int, msg string, extra map[string]any) (*engineResp, error) {
	m := map[string]any{"success": false, "message": msg}
	maps.Copy(m, extra)
	return jsonReply(status, m)
}

func (e *engine) handle(ctx context.Context, tx *sql.Tx, org, route, method string, params map[string]string, body any) (*engineResp, error) {
	if method == "" {
		method = http.MethodGet
	} else {
		method = strings.ToUpper(method)
	}
	if route == "" {
		return errReply(http.StatusNotFound, "no trust route ", nil)
	}
	if params == nil {
		params = map[string]string{}
	}
	own := org == e.home

	switch route {
	case "health":
		if method != http.MethodGet && method != http.MethodHead {
			return errReply(http.StatusMethodNotAllowed, readOnlyMsg, map[string]any{"allow": "GET"})
		}
		return jsonReply(http.StatusOK, map[string]any{"service": "trust", "status": "ok", "version": htrust.Version})

	case "center":
		if method != http.MethodGet && method != http.MethodHead {
			return errReply(http.StatusMethodNotAllowed, readOnlyMsg, map[string]any{"allow": "GET"})
		}
		c, err := e.buildCenter(ctx, tx, org, own, true)
		if err != nil {
			return nil, err
		}
		return jsonReply(http.StatusOK, c)

	case "published":
		if method != http.MethodGet && method != http.MethodHead {
			return errReply(http.StatusMethodNotAllowed, readOnlyMsg, map[string]any{"allow": "GET"})
		}
		p, err := getSingle(ctx, tx, "profile")
		if err != nil {
			return nil, err
		}
		if pub, _ := p["published"].(bool); p == nil || !pub {
			return errReply(http.StatusNotFound, "no published trust centre for "+org, nil)
		}
		c, err := e.buildCenter(ctx, tx, org, own, false)
		if err != nil {
			return nil, err
		}
		return jsonReply(http.StatusOK, c)

	case "profile.get":
		p, err := getSingle(ctx, tx, "profile")
		if err != nil {
			return nil, err
		}
		if p == nil {
			p = map[string]any{}
		}
		return jsonReply(http.StatusOK, p)

	case "controls.list":
		cs, err := loadControls(ctx, tx, own)
		if err != nil {
			return nil, err
		}
		inv := summarizeInventory(cs)
		return jsonReply(http.StatusOK, map[string]any{
			"version":    htrust.Version,
			"total":      inv.Total,
			"automated":  inv.Automated,
			"partial":    inv.Partial,
			"absent":     inv.Absent,
			"unverified": inv.Unverified,
			"statement":  inv.Statement,
			"controls":   cs,
		})

	case "controls.get":
		id := params["id"]
		cs, err := loadControls(ctx, tx, own)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if cid, _ := c["id"].(string); cid == id {
				return jsonReply(http.StatusOK, c)
			}
		}
		if c, ok := baseInventory.controlByID[id]; ok {
			return jsonReply(http.StatusOK, c)
		}
		return errReply(http.StatusNotFound, "no control "+id+" in this trust centre", nil)

	case "frameworks.list":
		return jsonReply(http.StatusOK, map[string]any{"frameworks": listFrameworks()})

	case "coverage.list":
		cs, err := loadControls(ctx, tx, own)
		if err != nil {
			return nil, err
		}
		inv, fws := summarizeAll(cs)
		return jsonReply(http.StatusOK, map[string]any{
			"version":    htrust.Version,
			"generated":  time.Now().UnixMilli(),
			"controls":   inv,
			"frameworks": fws,
		})

	case "coverage.get":
		fwID := params["framework"]
		cs, err := loadControls(ctx, tx, own)
		if err != nil {
			return nil, err
		}
		d, ok := summarizeFramework(fwID, cs)
		if !ok {
			return errReply(http.StatusNotFound, "no framework "+fwID+" is mapped", map[string]any{"frameworks": baseInventory.frameworkIDs})
		}
		out := map[string]any{
			"version":   htrust.Version,
			"generated": time.Now().UnixMilli(),
			"framework": d.Framework,
			"name":      d.Name,
			"publisher": d.Publisher,
			"edition":   d.Edition,
			"unit":      d.Unit,
			"units":     d.Units,
			"total":     d.Total,
			"automated": d.Automated,
			"partial":   d.Partial,
			"none":      d.None,
			"statement": d.Statement,
			"clauses":   d.Clauses,
		}
		if d.Note != "" {
			out["note"] = d.Note
		}
		return jsonReply(http.StatusOK, out)

	case "documents.list":
		docs, err := loadDocuments(ctx, tx, true)
		if err != nil {
			return nil, err
		}
		return jsonReply(http.StatusOK, map[string]any{"documents": docs})

	case "subprocessors.list":
		sp, err := loadParties(ctx, tx, own)
		if err != nil {
			return nil, err
		}
		return jsonReply(http.StatusOK, map[string]any{"subprocessors": sp})

	case "policies.list":
		rows, err := listShaped(ctx, tx, "policy")
		if err != nil {
			return nil, err
		}
		return jsonReply(http.StatusOK, map[string]any{"policies": rows})

	case "faq.list":
		rows, err := listShaped(ctx, tx, "faq")
		if err != nil {
			return nil, err
		}
		return jsonReply(http.StatusOK, map[string]any{"faq": rows})

	case "updates.list":
		rows, err := listShaped(ctx, tx, "update")
		if err != nil {
			return nil, err
		}
		return jsonReply(http.StatusOK, map[string]any{"updates": rows})

	case "risk.get":
		r, err := getSingle(ctx, tx, "risk")
		if err != nil {
			return nil, err
		}
		if r == nil {
			r = map[string]any{"items": []any{}}
		}
		return jsonReply(http.StatusOK, r)

	case "evidence.get":
		return e.handleEvidence(ctx, org, params)

	case "section.put":
		if method != http.MethodPut {
			return errReply(http.StatusMethodNotAllowed, readOnlyMsg, map[string]any{"allow": "GET"})
		}
		return e.handlePut(ctx, tx, own, params["kind"], params["id"], body)

	case "section.delete":
		if method != http.MethodDelete {
			return errReply(http.StatusMethodNotAllowed, readOnlyMsg, map[string]any{"allow": "GET"})
		}
		return e.handleDelete(ctx, tx, own, params["kind"], params["id"])

	default:
		return errReply(http.StatusNotFound, "no trust route "+route, nil)
	}
}

const readOnlyMsg = "the trust inventory is read here: this deployment's own controls are build-time data governed in git, and the audit trail is written by the platform."

func (e *engine) buildCenter(ctx context.Context, tx *sql.Tx, org string, own, grant bool) (map[string]any, error) {
	cs, err := loadControls(ctx, tx, own)
	if err != nil {
		return nil, err
	}
	inv, fws := summarizeAll(cs)
	profile, err := getSingle(ctx, tx, "profile")
	if err != nil {
		return nil, err
	}
	if profile == nil {
		profile = map[string]any{}
	}
	docs, err := loadDocuments(ctx, tx, grant)
	if err != nil {
		return nil, err
	}
	parties, err := loadParties(ctx, tx, own)
	if err != nil {
		return nil, err
	}
	policies, err := listShaped(ctx, tx, "policy")
	if err != nil {
		return nil, err
	}
	faq, err := listShaped(ctx, tx, "faq")
	if err != nil {
		return nil, err
	}
	updates, err := listShaped(ctx, tx, "update")
	if err != nil {
		return nil, err
	}
	risk, err := getSingle(ctx, tx, "risk")
	if err != nil {
		return nil, err
	}
	if risk == nil {
		risk = map[string]any{"items": []any{}}
	}
	return map[string]any{
		"version":       htrust.Version,
		"generated":     time.Now().UnixMilli(),
		"org":           org,
		"profile":       profile,
		"controls":      cs,
		"coverage":      fws,
		"inventory":     inv,
		"frameworks":    listFrameworks(),
		"documents":     docs,
		"subprocessors": parties,
		"policies":      policies,
		"faq":           faq,
		"updates":       updates,
		"risk":          risk,
	}, nil
}

func (e *engine) handlePut(ctx context.Context, tx *sql.Tx, own bool, kind, id string, body any) (*engineResp, error) {
	if !recordKinds[kind] {
		return errReply(http.StatusNotFound, "no trust section "+kind, nil)
	}
	env, _ := body.(map[string]any)
	var ord int64
	if env != nil {
		switch n := env["ord"].(type) {
		case float64:
			ord = int64(n)
		case int64:
			ord = n
		case int:
			ord = int64(n)
		}
	}
	var rawData any
	if env != nil {
		rawData = env["data"]
	}
	dataMap, ok := rawData.(map[string]any)
	if !ok || dataMap == nil {
		return errReply(http.StatusBadRequest, "body must be an object", nil)
	}
	data := make(map[string]any, len(dataMap))
	maps.Copy(data, dataMap)

	key := ""
	if !singleKinds[kind] {
		key = strings.TrimSpace(id)
		if key == "" {
			var err error
			key, err = newID()
			if err != nil {
				return nil, err
			}
		}
	}
	delete(data, "id")

	if isGoverned(own, kind, key) {
		return errReply(http.StatusConflict,
			kind+" "+key+" is part of this deployment's own inventory, which is governed in git and cannot be authored through the API",
			nil)
	}

	if errs := validateRecord(kind, key, data, baseInventory.clauseIndex); len(errs) > 0 {
		return errReply(http.StatusBadRequest, "the "+kind+" is malformed", map[string]any{"errors": errs})
	}

	if kind == "document" && !hasStr(data["tier"]) {
		data["tier"] = "gated"
	}

	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	if err := checkText(kind, key, string(encoded)); err != nil {
		return errReply(http.StatusBadRequest, err.Error(), nil)
	}
	at := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO record (kind, id, ord, data, updated) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT(kind, id) DO UPDATE SET ord = excluded.ord, data = excluded.data, updated = excluded.updated`,
		kind, key, ord, string(encoded), at); err != nil {
		return nil, err
	}
	return jsonReply(http.StatusOK, map[string]any{"kind": kind, "id": key, "updated": at})
}

func (e *engine) handleDelete(ctx context.Context, tx *sql.Tx, own bool, kind, id string) (*engineResp, error) {
	if !recordKinds[kind] {
		return errReply(http.StatusNotFound, "no trust section "+kind, nil)
	}
	if isGoverned(own, kind, id) {
		return errReply(http.StatusConflict,
			kind+" "+id+" is part of this deployment's own inventory and is removed by a commit, not by a request",
			nil)
	}
	key := id
	if singleKinds[kind] {
		key = ""
	}
	if err := checkText(kind, key); err != nil {
		return errReply(http.StatusBadRequest, err.Error(), nil)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM record WHERE kind = $1 AND id = $2`, kind, key)
	if err != nil {
		return nil, err
	}
	changes, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changes == 0 {
		return errReply(http.StatusNotFound, "no "+kind+" "+id, nil)
	}
	return jsonReply(http.StatusOK, map[string]any{"kind": kind, "id": id, "deleted": true})
}

func (e *engine) handleEvidence(ctx context.Context, org string, params map[string]string) (*engineResp, error) {
	id := params["control"]
	if id == "" {
		return errReply(http.StatusBadRequest, "control is required", nil)
	}
	c, ok := baseInventory.controlByID[id]
	if !ok {
		return errReply(http.StatusNotFound, "no control "+id+" in the inventory", nil)
	}
	var errs []string
	from := params["from"]
	if from != "" && !dateBoundRe.MatchString(from) {
		errs = append(errs, "from must be an RFC 3339 date")
	}
	to := params["to"]
	if to != "" && !dateBoundRe.MatchString(to) {
		errs = append(errs, "to must be an RFC 3339 date")
	}
	limit := 100
	if raw, ok := params["limit"]; ok && raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			errs = append(errs, "limit must be a positive whole number")
		} else if n > 1000 {
			limit = 1000
		} else {
			limit = n
		}
	}
	if from != "" && to != "" && from >= to {
		errs = append(errs, "from must be before to")
	}
	if len(errs) > 0 {
		return errReply(http.StatusBadRequest, strings.Join(errs, "; "), nil)
	}

	actions := evidenceActions(c)
	ver := isVerified(c)
	if len(actions) == 0 {
		return jsonReply(http.StatusOK, map[string]any{
			"control":  c["id"],
			"claim":    c["claim"],
			"status":   c["status"],
			"verified": ver,
			"actions":  actions,
			"queried":  false,
			"total":    0,
			"note":     "no audit action evidences this control; it is verified by reading the source at the files the inventory names, not from the trail",
			"enforced": c["enforced"],
		})
	}
	if e.audit == nil {
		return errReply(http.StatusNotImplemented, "this deployment mounted trust without __audit, so the trail cannot be read", nil)
	}

	f := audit.Filter{Org: org, Actions: actions, Limit: limit}
	if t, ok := parseStamp(from); ok {
		f.Since = t
	}
	if t, ok := parseStamp(to); ok {
		f.Until = t
	}
	rows, total, err := e.audit.Query(ctx, f)
	if err != nil {
		return errReply(http.StatusInternalServerError, "trust: audit query failed: "+err.Error(), nil)
	}
	out := make([]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ToWire())
	}
	return jsonReply(http.StatusOK, map[string]any{
		"control":   c["id"],
		"claim":     c["claim"],
		"status":    c["status"],
		"verified":  ver,
		"actions":   actions,
		"from":      from,
		"to":        to,
		"limit":     limit,
		"queried":   true,
		"total":     total,
		"count":     len(out),
		"truncated": int64(total) > int64(len(out)),
		"rows":      out,
	})
}

func checkText(vals ...string) error {
	for _, s := range vals {
		if err := dialect.Text(s); err != nil {
			return err
		}
	}
	return nil
}

// ── SQL helpers ─────────────────────────────────────────────────────────────

type dbRecord struct {
	id      string
	ord     int64
	updated int64
	data    map[string]any
}

func parseRecordData(raw string) map[string]any {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err == nil {
		if m, ok := v.(map[string]any); ok && m != nil {
			return m
		}
	}
	return map[string]any{}
}

func listRecords(ctx context.Context, tx *sql.Tx, kind string) ([]dbRecord, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT kind, id, ord, data, updated FROM record WHERE kind = $1 ORDER BY ord ASC, id ASC`, kind)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []dbRecord{}
	for rows.Next() {
		var k, id, dataRaw string
		var ord, updated int64
		if err := rows.Scan(&k, &id, &ord, &dataRaw, &updated); err != nil {
			return nil, err
		}
		out = append(out, dbRecord{
			id:      id,
			ord:     ord,
			updated: updated,
			data:    parseRecordData(dataRaw),
		})
	}
	return out, rows.Err()
}

func getSingle(ctx context.Context, tx *sql.Tx, kind string) (map[string]any, error) {
	var k, id, dataRaw string
	var ord, updated int64
	err := tx.QueryRowContext(ctx,
		`SELECT kind, id, ord, data, updated FROM record WHERE kind = $1 AND id = $2`, kind, "").
		Scan(&k, &id, &ord, &dataRaw, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := parseRecordData(dataRaw)
	out["updated"] = updated
	return out, nil
}

func listShaped(ctx context.Context, tx *sql.Tx, kind string) ([]map[string]any, error) {
	rows, err := listRecords(ctx, tx, kind)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		m := make(map[string]any, len(r.data)+2)
		maps.Copy(m, r.data)
		m["id"] = r.id
		m["updated"] = r.updated
		out = append(out, m)
	}
	return out, nil
}

func loadControls(ctx context.Context, tx *sql.Tx, own bool) ([]map[string]any, error) {
	seen := make(map[string]bool, len(baseInventory.controls))
	out := make([]map[string]any, 0, len(baseInventory.controls))
	if own {
		for _, c := range baseInventory.controls {
			if id, _ := c["id"].(string); id != "" {
				seen[id] = true
			}
			out = append(out, c)
		}
	}
	rows, err := listRecords(ctx, tx, "control")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if seen[r.id] {
			continue
		}
		m := make(map[string]any, len(r.data)+1)
		maps.Copy(m, r.data)
		m["id"] = r.id
		out = append(out, m)
	}
	return out, nil
}

func loadParties(ctx context.Context, tx *sql.Tx, own bool) ([]map[string]any, error) {
	seen := make(map[string]bool, len(baseInventory.subprocessors))
	out := make([]map[string]any, 0, len(baseInventory.subprocessors))
	if own {
		for _, sp := range baseInventory.subprocessors {
			if id, _ := sp["id"].(string); id != "" {
				seen[id] = true
			}
			out = append(out, sp)
		}
	}
	rows, err := listRecords(ctx, tx, "subprocessor")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if seen[r.id] {
			continue
		}
		m := make(map[string]any, len(r.data)+1)
		maps.Copy(m, r.data)
		m["id"] = r.id
		out = append(out, m)
	}
	return out, nil
}

func loadDocuments(ctx context.Context, tx *sql.Tx, grant bool) ([]map[string]any, error) {
	rows, err := listShaped(ctx, tx, "document")
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, d := range rows {
		k := trimStr(d["kind"])
		if k == "" {
			k = "other"
		}
		meta, ok := docKinds[k]
		if !ok {
			meta = docKinds["other"]
		}
		tier := trimStr(d["tier"])
		if tier == "" {
			tier = "gated"
		}
		open := tier == "public" || grant
		doc := map[string]any{
			"id":       d["id"],
			"title":    d["title"],
			"kind":     k,
			"label":    meta.label,
			"attested": meta.attested,
			"tier":     tier,
			"updated":  d["updated"],
			"released": open,
		}
		if hasStr(d["note"]) {
			doc["note"] = d["note"]
		}
		if open && hasStr(d["href"]) {
			doc["href"] = d["href"]
		}
		out = append(out, doc)
	}
	return out, nil
}

func isGoverned(own bool, kind, id string) bool {
	if !own || id == "" {
		return false
	}
	switch kind {
	case "control":
		_, ok := baseInventory.controlByID[id]
		return ok
	case "subprocessor":
		return baseInventory.partyByID[id]
	default:
		return false
	}
}

// ── coverage & inventory math ───────────────────────────────────────────────

type inventorySummary struct {
	Total      int    `json:"total"`
	Automated  int    `json:"automated"`
	Partial    int    `json:"partial"`
	Absent     int    `json:"absent"`
	Unverified int    `json:"unverified"`
	Statement  string `json:"statement"`
}

type coverageRow struct {
	Framework string `json:"framework"`
	Name      string `json:"name"`
	Publisher string `json:"publisher"`
	Edition   string `json:"edition"`
	Unit      string `json:"unit"`
	Units     string `json:"units"`
	Note      string `json:"note,omitempty"`
	Total     int    `json:"total"`
	Automated int    `json:"automated"`
	Partial   int    `json:"partial"`
	None      int    `json:"none"`
	Statement string `json:"statement"`
}

type clauseCover struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Group    string   `json:"group,omitempty"`
	Level    string   `json:"level"`
	Controls []string `json:"controls"`
}

type coverageDetail struct {
	coverageRow
	Clauses []clauseCover `json:"clauses"`
}

func levelRank(level string) int {
	switch level {
	case "automated":
		return 2
	case "partial":
		return 1
	default:
		return 0
	}
}

func isVerified(c map[string]any) bool {
	checks, _ := c["verified"].([]any)
	for _, item := range checks {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if meth, _ := m["method"].(string); meth == "test" || meth == "audit" {
			return true
		}
	}
	return false
}

func evidenceActions(c map[string]any) []string {
	checks, _ := c["verified"].([]any)
	for _, item := range checks {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if meth, _ := m["method"].(string); meth != "audit" {
			continue
		}
		raw, _ := m["actions"].([]any)
		if len(raw) == 0 {
			continue
		}
		out := make([]string, 0, len(raw))
		for _, a := range raw {
			if s, ok := a.(string); ok {
				out = append(out, s)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{}
}

func mappingWorth(c map[string]any, m map[string]any) string {
	status, _ := c["status"].(string)
	if status == "absent" {
		return "none"
	}
	if status == "partial" {
		return "partial"
	}
	if strength, _ := m["strength"].(string); strength != "full" {
		return "partial"
	}
	if isVerified(c) {
		return "automated"
	}
	return "partial"
}

func summarizeInventory(cs []map[string]any) inventorySummary {
	var auto, partial, absent, unverified int
	for _, c := range cs {
		switch s, _ := c["status"].(string); s {
		case "automated":
			auto++
		case "partial":
			partial++
		default:
			absent++
		}
		if !isVerified(c) {
			unverified++
		}
	}
	stmt := fmt.Sprintf("%d of %d controls automated, %d partial, %d absent", auto, len(cs), partial, absent)
	if unverified > 0 {
		stmt += fmt.Sprintf("; %d rest on a reading rather than a test", unverified)
	}
	return inventorySummary{
		Total:      len(cs),
		Automated:  auto,
		Partial:    partial,
		Absent:     absent,
		Unverified: unverified,
		Statement:  stmt,
	}
}

func summarizeFramework(id string, cs []map[string]any) (coverageDetail, bool) {
	f, ok := baseInventory.frameworks[id]
	if !ok {
		return coverageDetail{}, false
	}
	type hit struct {
		id   string
		rank int
	}
	var auto, partial, none int
	clauses := make([]clauseCover, 0, len(f.Clauses))
	for _, cl := range f.Clauses {
		ref := id + ":" + cl.ID
		best := "none"
		bestRank := 0
		var hits []hit
		for _, c := range cs {
			cid, _ := c["id"].(string)
			mapsList, _ := c["maps"].([]any)
			for _, item := range mapsList {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if mClause, _ := m["clause"].(string); mClause != ref {
					continue
				}
				got := mappingWorth(c, m)
				if got == "none" {
					continue
				}
				r := levelRank(got)
				if r > bestRank {
					bestRank = r
					best = got
				}
				hits = append(hits, hit{id: cid, rank: r})
			}
		}
		sort.Slice(hits, func(i, j int) bool {
			if hits[i].rank != hits[j].rank {
				return hits[i].rank > hits[j].rank
			}
			return hits[i].id < hits[j].id
		})
		ctrlIDs := make([]string, len(hits))
		for i, h := range hits {
			ctrlIDs[i] = h.id
		}
		switch best {
		case "automated":
			auto++
		case "partial":
			partial++
		default:
			none++
		}
		clauses = append(clauses, clauseCover{
			ID:       cl.ID,
			Title:    cl.Title,
			Group:    cl.Group,
			Level:    best,
			Controls: ctrlIDs,
		})
	}
	return coverageDetail{
		coverageRow: coverageRow{
			Framework: id,
			Name:      f.Name,
			Publisher: f.Publisher,
			Edition:   f.Edition,
			Unit:      f.Unit,
			Units:     f.Units,
			Note:      f.Note,
			Total:     len(f.Clauses),
			Automated: auto,
			Partial:   partial,
			None:      none,
			Statement: fmt.Sprintf("%d of %d %s have an automated control, %d partial, %d none", auto, len(f.Clauses), f.Units, partial, none),
		},
		Clauses: clauses,
	}, true
}

func summarizeAll(cs []map[string]any) (inventorySummary, []coverageRow) {
	out := make([]coverageRow, 0, len(baseInventory.frameworkIDs))
	for _, id := range baseInventory.frameworkIDs {
		d, _ := summarizeFramework(id, cs)
		out = append(out, d.coverageRow)
	}
	return summarizeInventory(cs), out
}

func listFrameworks() []map[string]any {
	out := make([]map[string]any, 0, len(baseInventory.frameworkIDs))
	for _, id := range baseInventory.frameworkIDs {
		f := baseInventory.frameworks[id]
		out = append(out, map[string]any{
			"framework": id,
			"name":      f.Name,
			"publisher": f.Publisher,
			"edition":   f.Edition,
			"unit":      f.Unit,
			"units":     f.Units,
			"total":     len(f.Clauses),
		})
	}
	return out
}
