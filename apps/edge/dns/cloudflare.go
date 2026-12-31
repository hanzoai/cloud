package dns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/provider"
	"hanzo.ai/cloud/sdk/principal"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const (
	cfProviderSlug    = "cloudflare"
	cfTokenSecretName = "api_token"

	// actingOrgHeader is stamped on every served Cloudflare DNS response with the
	// validated org whose KMS-sealed token was actually used.
	actingOrgHeader = "X-Hanzo-Org"

	cfDefaultAPIBase = "https://api.cloudflare.com/client/v4"
	cfCallTimeout    = 30 * time.Second
	cfMaxRespBody    = 4 << 20 // 4 MiB
	cfMaxSyncPages   = 20
	cfSyncPageSize   = 100
)

// cfTokenFor is the ONE entry point to per-org Cloudflare token custody.
// Production always uses provider.TokenFor (KMS-sealed at
// /orgs/{org}/integrations/cloudflare/api_token, fail-closed, org-scoped).
// Package var solely for deterministic unit testing without live KMS.
var cfTokenFor = provider.TokenFor

// cfHTTPClient is the shared client for Cloudflare API v4 calls. Redirects are
// never followed so the Authorization Bearer header can never be leaked to
// another host.
var cfHTTPClient = &http.Client{
	Timeout: cfCallTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

var (
	// cfHexIDRE matches Cloudflare's 32-hex zone, record, and account IDs.
	cfHexIDRE = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	// cfZoneNameRE matches a valid DNS zone name (no path separators, percent,
	// or dot-segment traversal).
	cfZoneNameRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$`)
	// cfRecordTypeRE matches standard DNS RR type tokens (A, AAAA, CNAME, MX, TXT, CAA, SRV, etc.).
	cfRecordTypeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,15}$`)
)

func cfAPIBase() string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("CLOUDFLARE_API_BASE")), "/"); v != "" {
		return v
	}
	return cfDefaultAPIBase
}

// wantsCloudflare reports whether the request targets the Cloudflare DNS
// provider via ?provider=cloudflare or a top-level JSON `"provider":"cloudflare"`
// body field. An explicit non-cloudflare ?provider= query parameter always wins
// over the body.
func wantsCloudflare(c *zip.Ctx) bool {
	if q := strings.TrimSpace(c.Query("provider")); q != "" {
		return strings.EqualFold(q, cfProviderSlug)
	}
	switch c.Method() {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		raw := bytes.TrimSpace(c.Body())
		if len(raw) == 0 || raw[0] != '{' {
			return false
		}
		var probe struct {
			Provider string `json:"provider"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return false
		}
		return strings.EqualFold(strings.TrimSpace(probe.Provider), cfProviderSlug)
	default:
		return false
	}
}

func isWriteMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func validateCFHexID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if !cfHexIDRE.MatchString(s) {
		return "", false
	}
	return s, true
}

func validateCFZoneName(raw string) (string, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(raw), ".")
	if len(s) == 0 || len(s) > 253 || strings.Contains(s, "..") {
		return "", false
	}
	if !cfZoneNameRE.MatchString(s) {
		return "", false
	}
	return strings.ToLower(s), true
}

// validateCFZoneRef validates a :zone segment as either a 32-hex Cloudflare
// zone ID or a DNS zone domain name. Rejects traversal, percents, slashes, and
// arbitrary characters before any upstream call.
func validateCFZoneRef(raw string) (val string, isID bool, ok bool) {
	if id, valid := validateCFHexID(raw); valid {
		return id, true, true
	}
	if name, valid := validateCFZoneName(raw); valid {
		return name, false, true
	}
	return "", false, false
}

// handleCloudflare serves /v1/edge/dns/* requests routed to the org's KMS-backed
// Cloudflare integration. Security invariants match apps/cloudflare &
// apps/provider:
//  1. Authenticated org principal required (401/403).
//  2. Org admin required for POST/PUT/PATCH/DELETE/sync writes (403, before KMS).
//  3. Strict zone/record ID validation (400, rejects path traversal).
//  4. KMS-sealed token resolved ONLY via cfTokenFor(ctx, org, "cloudflare", "api_token");
//     fails closed with 503 if unconnected or KMS unavailable.
//  5. Stamps X-Hanzo-Org with the validated org served.
//  6. Token is sent ONLY in the outbound Authorization header; never logged or returned.
func handleCloudflare(c *zip.Ctx, p string) error {
	org, ok := principal.Org(c)
	if !ok {
		var he *zip.HTTPError
		errors.As(principal.Refused(c), &he)
		return c.JSON(he.Status, fail(strings.ToLower(http.StatusText(he.Status)), he.Msg))
	}

	if isWriteMethod(c.Method()) && !principal.IsOrgAdmin(c) {
		return c.JSON(http.StatusForbidden, fail("forbidden", "this action requires org admin"))
	}

	rel := strings.Trim(strings.TrimPrefix(p, prefix), "/")
	parts := strings.Split(rel, "/")

	// Validate path parameters before touching KMS so malformed/traversal IDs
	// always fail fast with 400.
	var zoneParam, recordParam string
	switch {
	case len(parts) == 1 && (parts[0] == "zones" || parts[0] == "sync"):
	case len(parts) == 2 && parts[0] == "zones":
		if _, _, valid := validateCFZoneRef(parts[1]); !valid {
			return c.JSON(http.StatusBadRequest, fail("bad_request", "invalid zone identifier"))
		}
		zoneParam = parts[1]
	case len(parts) == 3 && parts[0] == "zones" && parts[2] == "records":
		if _, _, valid := validateCFZoneRef(parts[1]); !valid {
			return c.JSON(http.StatusBadRequest, fail("bad_request", "invalid zone identifier"))
		}
		zoneParam = parts[1]
	case len(parts) == 4 && parts[0] == "zones" && parts[2] == "records":
		if _, _, valid := validateCFZoneRef(parts[1]); !valid {
			return c.JSON(http.StatusBadRequest, fail("bad_request", "invalid zone identifier"))
		}
		recID, valid := validateCFHexID(parts[3])
		if !valid {
			return c.JSON(http.StatusBadRequest, fail("bad_request", "invalid record identifier"))
		}
		zoneParam = parts[1]
		recordParam = recID
	default:
		return c.JSON(http.StatusNotFound, fail("not_found", "unknown dns route"))
	}

	tok, err := cfTokenFor(c.Context(), org, cfProviderSlug, cfTokenSecretName)
	if err != nil || len(bytes.TrimSpace(tok)) == 0 {
		if luxlog.Default() != nil {
			luxlog.Default().Warn("cloudflare dns token unavailable", "org", org, "err", err)
		}
		return c.JSON(http.StatusServiceUnavailable, fail("service_unavailable", "cloudflare is not connected for this org"))
	}

	c.SetHeader(actingOrgHeader, org)
	cl := &cfClient{
		token: string(bytes.TrimSpace(tok)),
		base:  cfAPIBase(),
	}

	switch {
	case len(parts) == 1 && parts[0] == "zones":
		switch c.Method() {
		case http.MethodGet:
			return cl.handleListZones(c)
		case http.MethodPost:
			return cl.handleCreateZone(c)
		}
	case len(parts) == 2 && parts[0] == "zones":
		switch c.Method() {
		case http.MethodGet:
			return cl.handleGetZone(c, zoneParam)
		case http.MethodDelete:
			return cl.handleDeleteZone(c, zoneParam)
		}
	case len(parts) == 3 && parts[0] == "zones" && parts[2] == "records":
		switch c.Method() {
		case http.MethodGet:
			return cl.handleListRecords(c, zoneParam)
		case http.MethodPost:
			return cl.handleCreateRecord(c, zoneParam)
		}
	case len(parts) == 4 && parts[0] == "zones" && parts[2] == "records":
		switch c.Method() {
		case http.MethodGet:
			return cl.handleGetRecord(c, zoneParam, recordParam)
		case http.MethodPut, http.MethodPatch:
			return cl.handleUpdateRecord(c, zoneParam, recordParam)
		case http.MethodDelete:
			return cl.handleDeleteRecord(c, zoneParam, recordParam)
		}
	case len(parts) == 1 && parts[0] == "sync" && c.Method() == http.MethodPost:
		return cl.handleSync(c)
	}

	return c.JSON(http.StatusMethodNotAllowed, fail("method_not_allowed", "method not allowed"))
}

// ── Cloudflare HTTP client ───────────────────────────────────────────────────

type cfClient struct {
	token string
	base  string
}

type cfEnvelope struct {
	Success    bool            `json:"success"`
	Result     json.RawMessage `json:"result"`
	ResultInfo json.RawMessage `json:"result_info"`
	Errors     []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

type cfAPIError struct {
	status int
	code   string
	msg    string
}

func (e *cfAPIError) Error() string { return e.msg }

func cfWriteErr(c *zip.Ctx, err error) error {
	var apiErr *cfAPIError
	if errors.As(err, &apiErr) {
		return c.JSON(apiErr.status, fail(apiErr.code, apiErr.msg))
	}
	return c.JSON(http.StatusBadGateway, fail("bad_gateway", "cloudflare request failed"))
}

func (cl *cfClient) do(ctx context.Context, method, path string, body any) (*cfEnvelope, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, &cfAPIError{status: http.StatusBadRequest, code: "bad_request", msg: "invalid request body"}
		}
		rdr = bytes.NewReader(b)
	}

	reqCtx, cancel := context.WithTimeout(ctx, cfCallTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, cl.base+path, rdr)
	if err != nil {
		return nil, &cfAPIError{status: http.StatusBadGateway, code: "bad_gateway", msg: "cloudflare request failed"}
	}
	// Token rides ONLY in the Authorization header — never in query, log, or error.
	req.Header.Set("Authorization", "Bearer "+cl.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := cfHTTPClient.Do(req)
	if err != nil {
		return nil, &cfAPIError{status: http.StatusBadGateway, code: "bad_gateway", msg: "cloudflare request failed"}
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, cfMaxRespBody+1))
	if err != nil || len(raw) > cfMaxRespBody {
		return nil, &cfAPIError{status: http.StatusBadGateway, code: "bad_gateway", msg: "cloudflare response unreadable"}
	}
	if resp.StatusCode == http.StatusNoContent {
		return &cfEnvelope{Success: true}, nil
	}

	var env cfEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		status := mapCFStatus(resp.StatusCode)
		return nil, &cfAPIError{status: status, code: statusCodeName(status), msg: fmt.Sprintf("cloudflare API error (status %d)", resp.StatusCode)}
	}
	if resp.StatusCode >= 400 || !env.Success {
		status := mapCFStatus(resp.StatusCode)
		if resp.StatusCode < 400 {
			status = http.StatusBadGateway
		}
		msg := fmt.Sprintf("cloudflare API error (status %d)", resp.StatusCode)
		if len(env.Errors) > 0 && strings.TrimSpace(env.Errors[0].Message) != "" {
			msg = strings.TrimSpace(env.Errors[0].Message)
		}
		return nil, &cfAPIError{status: status, code: statusCodeName(status), msg: msg}
	}
	return &env, nil
}

func mapCFStatus(upstream int) int {
	switch upstream {
	case http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusConflict,
		http.StatusUnprocessableEntity,
		http.StatusTooManyRequests:
		return upstream
	default:
		if upstream >= 400 && upstream < 500 {
			return upstream
		}
		return http.StatusBadGateway
	}
}

func statusCodeName(status int) string {
	s := strings.ToLower(strings.ReplaceAll(http.StatusText(status), " ", "_"))
	if s == "" {
		return "error"
	}
	return s
}

func cfAllowQuery(c *zip.Ctx, keys ...string) string {
	q := url.Values{}
	for _, k := range keys {
		if v := strings.TrimSpace(c.Query(k)); v != "" && len(v) <= 256 {
			q.Set(k, v)
		}
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

type cfZoneSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// resolveZone resolves a validated :zone parameter (either 32-hex ID or DNS
// domain name) to its verified 32-hex Cloudflare zone ID and canonical name.
func (cl *cfClient) resolveZone(ctx context.Context, raw string) (zoneID, zoneName string, rawZone json.RawMessage, err error) {
	val, isID, ok := validateCFZoneRef(raw)
	if !ok {
		return "", "", nil, &cfAPIError{status: http.StatusBadRequest, code: "bad_request", msg: "invalid zone identifier"}
	}
	if isID {
		return val, "", nil, nil
	}
	q := url.Values{"name": {val}, "per_page": {"1"}}
	env, err := cl.do(ctx, http.MethodGet, "/zones?"+q.Encode(), nil)
	if err != nil {
		return "", "", nil, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(env.Result, &items); err != nil {
		return "", "", nil, &cfAPIError{status: http.StatusBadGateway, code: "bad_gateway", msg: "cloudflare returned malformed zones response"}
	}
	if len(items) == 0 {
		return "", "", nil, &cfAPIError{status: http.StatusNotFound, code: "not_found", msg: "cloudflare zone not found"}
	}
	var summary cfZoneSummary
	if err := json.Unmarshal(items[0], &summary); err != nil {
		return "", "", nil, &cfAPIError{status: http.StatusBadGateway, code: "bad_gateway", msg: "cloudflare returned malformed zone entry"}
	}
	id, valid := validateCFHexID(summary.ID)
	if !valid {
		return "", "", nil, &cfAPIError{status: http.StatusBadGateway, code: "bad_gateway", msg: "cloudflare returned invalid zone id"}
	}
	name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(summary.Name), "."))
	if name == "" {
		name = val
	}
	return id, name, items[0], nil
}

// ── Zones handlers ───────────────────────────────────────────────────────────

func (cl *cfClient) handleListZones(c *zip.Ctx) error {
	q := cfAllowQuery(c, "name", "status", "page", "per_page", "order", "direction", "match", "account.id", "account.name")
	env, err := cl.do(c.Context(), http.MethodGet, "/zones"+q, nil)
	if err != nil {
		return cfWriteErr(c, err)
	}
	zones := env.Result
	if len(zones) == 0 {
		zones = json.RawMessage(`[]`)
	}
	out := map[string]any{
		"provider": cfProviderSlug,
		"zones":    zones,
	}
	if len(env.ResultInfo) > 0 && string(env.ResultInfo) != "null" {
		out["result_info"] = env.ResultInfo
	}
	return c.JSON(http.StatusOK, out)
}

func (cl *cfClient) handleCreateZone(c *zip.Ctx) error {
	var in struct {
		Name      string `json:"name"`
		Zone      string `json:"zone"`
		Type      string `json:"type"`
		JumpStart *bool  `json:"jump_start"`
		AccountID string `json:"account_id"`
		Account   *struct {
			ID string `json:"id"`
		} `json:"account"`
	}
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return c.JSON(http.StatusBadRequest, fail("bad_request", "invalid json body"))
	}
	rawName := strings.TrimSpace(in.Name)
	if rawName == "" {
		rawName = strings.TrimSpace(in.Zone)
	}
	zoneName, ok := validateCFZoneName(rawName)
	if !ok {
		return c.JSON(http.StatusBadRequest, fail("bad_request", "valid zone name is required"))
	}
	payload := map[string]any{"name": zoneName}
	if t := strings.TrimSpace(in.Type); t != "" {
		payload["type"] = t
	}
	if in.JumpStart != nil {
		payload["jump_start"] = *in.JumpStart
	}
	acctID := strings.TrimSpace(in.AccountID)
	if in.Account != nil && strings.TrimSpace(in.Account.ID) != "" {
		acctID = strings.TrimSpace(in.Account.ID)
	}
	if acctID != "" {
		validAcct, ok := validateCFHexID(acctID)
		if !ok {
			return c.JSON(http.StatusBadRequest, fail("bad_request", "invalid account_id"))
		}
		payload["account"] = map[string]string{"id": validAcct}
	}

	env, err := cl.do(c.Context(), http.MethodPost, "/zones", payload)
	if err != nil {
		return cfWriteErr(c, err)
	}
	return c.JSON(http.StatusCreated, map[string]any{
		"provider": cfProviderSlug,
		"zone":     env.Result,
	})
}

func (cl *cfClient) handleGetZone(c *zip.Ctx, zoneParam string) error {
	zoneID, _, existing, err := cl.resolveZone(c.Context(), zoneParam)
	if err != nil {
		return cfWriteErr(c, err)
	}
	if len(existing) > 0 {
		return c.JSON(http.StatusOK, map[string]any{
			"provider": cfProviderSlug,
			"zone":     existing,
		})
	}
	env, err := cl.do(c.Context(), http.MethodGet, "/zones/"+zoneID, nil)
	if err != nil {
		return cfWriteErr(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"provider": cfProviderSlug,
		"zone":     env.Result,
	})
}

func (cl *cfClient) handleDeleteZone(c *zip.Ctx, zoneParam string) error {
	zoneID, _, _, err := cl.resolveZone(c.Context(), zoneParam)
	if err != nil {
		return cfWriteErr(c, err)
	}
	if _, err := cl.do(c.Context(), http.MethodDelete, "/zones/"+zoneID, nil); err != nil {
		return cfWriteErr(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"provider": cfProviderSlug,
		"deleted":  true,
		"id":       zoneID,
	})
}

// ── Records handlers ─────────────────────────────────────────────────────────

func (cl *cfClient) handleListRecords(c *zip.Ctx, zoneParam string) error {
	zoneID, _, _, err := cl.resolveZone(c.Context(), zoneParam)
	if err != nil {
		return cfWriteErr(c, err)
	}
	q := cfAllowQuery(c, "type", "name", "content", "proxied", "page", "per_page", "order", "direction", "match", "search", "comment", "tag")
	env, err := cl.do(c.Context(), http.MethodGet, "/zones/"+zoneID+"/dns_records"+q, nil)
	if err != nil {
		return cfWriteErr(c, err)
	}
	records := env.Result
	if len(records) == 0 {
		records = json.RawMessage(`[]`)
	}
	out := map[string]any{
		"provider": cfProviderSlug,
		"zone_id":  zoneID,
		"records":  records,
	}
	if len(env.ResultInfo) > 0 && string(env.ResultInfo) != "null" {
		out["result_info"] = env.ResultInfo
	}
	return c.JSON(http.StatusOK, out)
}

func (cl *cfClient) handleCreateRecord(c *zip.Ctx, zoneParam string) error {
	payload, err := parseCFRecordPayload(c.Body(), true)
	if err != nil {
		return c.JSON(http.StatusBadRequest, fail("bad_request", err.Error()))
	}
	zoneID, _, _, err := cl.resolveZone(c.Context(), zoneParam)
	if err != nil {
		return cfWriteErr(c, err)
	}
	env, err := cl.do(c.Context(), http.MethodPost, "/zones/"+zoneID+"/dns_records", payload)
	if err != nil {
		return cfWriteErr(c, err)
	}
	return c.JSON(http.StatusCreated, map[string]any{
		"provider": cfProviderSlug,
		"zone_id":  zoneID,
		"record":   env.Result,
	})
}

func (cl *cfClient) handleGetRecord(c *zip.Ctx, zoneParam, recordID string) error {
	zoneID, _, _, err := cl.resolveZone(c.Context(), zoneParam)
	if err != nil {
		return cfWriteErr(c, err)
	}
	env, err := cl.do(c.Context(), http.MethodGet, "/zones/"+zoneID+"/dns_records/"+recordID, nil)
	if err != nil {
		return cfWriteErr(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"provider": cfProviderSlug,
		"zone_id":  zoneID,
		"record":   env.Result,
	})
}

func (cl *cfClient) handleUpdateRecord(c *zip.Ctx, zoneParam, recordID string) error {
	payload, err := parseCFRecordPayload(c.Body(), false)
	if err != nil {
		return c.JSON(http.StatusBadRequest, fail("bad_request", err.Error()))
	}
	zoneID, _, _, err := cl.resolveZone(c.Context(), zoneParam)
	if err != nil {
		return cfWriteErr(c, err)
	}
	env, err := cl.do(c.Context(), c.Method(), "/zones/"+zoneID+"/dns_records/"+recordID, payload)
	if err != nil {
		return cfWriteErr(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"provider": cfProviderSlug,
		"zone_id":  zoneID,
		"record":   env.Result,
	})
}

func (cl *cfClient) handleDeleteRecord(c *zip.Ctx, zoneParam, recordID string) error {
	zoneID, _, _, err := cl.resolveZone(c.Context(), zoneParam)
	if err != nil {
		return cfWriteErr(c, err)
	}
	if _, err := cl.do(c.Context(), http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+recordID, nil); err != nil {
		return cfWriteErr(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"provider": cfProviderSlug,
		"zone_id":  zoneID,
		"deleted":  true,
		"id":       recordID,
	})
}

func parseCFRecordPayload(raw []byte, requireFields bool) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("request body is required")
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return nil, errors.New("invalid json body")
	}
	delete(payload, "provider")

	if v, ok := payload["type"]; ok {
		s, isStr := v.(string)
		s = strings.ToUpper(strings.TrimSpace(s))
		if !isStr || !cfRecordTypeRE.MatchString(s) {
			return nil, errors.New("invalid record type")
		}
		payload["type"] = s
	} else if requireFields {
		return nil, errors.New("record type is required")
	}

	if v, ok := payload["name"]; ok {
		s, isStr := v.(string)
		s = strings.TrimSpace(s)
		if !isStr || s == "" || len(s) > 255 || strings.ContainsAny(s, " \t\r\n") {
			return nil, errors.New("invalid record name")
		}
		payload["name"] = s
	} else if requireFields {
		return nil, errors.New("record name is required")
	}

	if requireFields {
		_, hasData := payload["data"]
		if v, ok := payload["content"]; ok {
			s, isStr := v.(string)
			if !isStr || strings.TrimSpace(s) == "" {
				return nil, errors.New("record content is required")
			}
			payload["content"] = strings.TrimSpace(s)
		} else if !hasData {
			return nil, errors.New("record content is required")
		}
	}
	return payload, nil
}

