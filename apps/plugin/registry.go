package plugin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/mcp"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/secret"
	"hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

// Canonical Hanzo OS plugin kinds (HIP-1505). Every plugin belongs to one of
// these five orthogonal kinds.
const (
	// KindNative is a built-in Hanzo subsystem or compiled connector plugin.
	KindNative = "native"
	// KindOAuth is an OAuth 2.0 / OIDC third-party integration plugin.
	KindOAuth = "oauth"
	// KindKey is an API-key / static credential integration plugin.
	KindKey = "key"
	// KindChannel is a messaging / webhook channel plugin.
	KindChannel = "channel"
	// KindMCP is a remote Model Context Protocol server registered by an org whose
	// tools project into the host's agent MCP surface with KMS-backed auth custody.
	KindMCP = "mcp"
)

const (
	maxMCPResponseBytes = 4 << 20
	mcpDiscoverTimeout  = 15 * time.Second
	mcpCallTimeout      = 30 * time.Second
)

var (
	pluginSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	pluginOrgRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$`)
)

// ValidKind reports whether kind is one of the five canonical plugin kinds.
func ValidKind(kind string) bool {
	switch kind {
	case KindNative, KindOAuth, KindKey, KindChannel, KindMCP:
		return true
	}
	return false
}

// parseKind normalizes and validates a plugin kind against the five canonical
// kinds (native, oauth, key, channel, mcp).
func parseKind(raw string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if k == "" {
		return "", zip.ErrBadRequest("kind is required (must be native|oauth|key|channel|mcp)")
	}
	if !ValidKind(k) {
		return "", zip.ErrBadRequest(fmt.Sprintf("unsupported plugin kind %q (must be native|oauth|key|channel|mcp)", k))
	}
	return k, nil
}

// ── Wire types (/v1/plugins) ──────────────────────────────────────────────────

// MCPToolMeta describes one tool discovered from a remote kind="mcp" plugin.
type MCPToolMeta struct {
	// Name is the remote tool name reported by the MCP server's tools/list response.
	Name string `json:"name"`
	// QualifiedName is the collision-free name projected onto the host's agent MCP
	// surface: "<pluginId>_<name>".
	QualifiedName string `json:"qualifiedName,omitempty"`
	// Description explains what the remote MCP tool does.
	Description string `json:"description,omitempty"`
	// InputSchema is the JSON Schema object describing the tool's arguments.
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// PluginRecord is one org-scoped plugin registered on /v1/plugins.
type PluginRecord struct {
	// ID is the stable plugin identifier within the org; for kind="mcp" plugins it
	// also prefixes every projected tool name ("<id>_<toolName>").
	ID string `json:"id"`
	// Org is the owning tenant org derived from the validated gateway principal.
	Org string `json:"org"`
	// Name is the human-readable display name for this plugin.
	Name string `json:"name"`
	// Kind is the canonical plugin kind: native, oauth, key, channel, or mcp.
	Kind string `json:"kind"`
	// Description summarizes the capability or external service this plugin provides.
	Description string `json:"description,omitempty"`
	// Endpoint is the remote JSON-RPC endpoint URL for kind="mcp" plugins.
	Endpoint string `json:"endpoint,omitempty"`
	// AuthHeader is the HTTP header name that receives the KMS-resolved secret when
	// dialing a remote kind="mcp" endpoint (for example, "Authorization").
	AuthHeader string `json:"authHeader,omitempty"`
	// AuthRef is the tenant-scoped KMS secret reference storing the plugin's
	// credential; raw secret material is never stored in SQLite or returned on wire.
	AuthRef string `json:"authRef,omitempty"`
	// HasSecret reports whether a KMS credential is configured for this plugin.
	HasSecret bool `json:"hasSecret,omitempty"`
	// Tools holds the discovered MCP tool metadata for kind="mcp" plugins.
	Tools []MCPToolMeta `json:"tools,omitempty"`
	// Enabled controls whether this plugin is active and whether its MCP tools are
	// projected onto the host's agent MCP surface.
	Enabled bool `json:"enabled"`
	// CreatedAt is when the plugin was first registered, RFC 3339 in UTC.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is when the plugin or its discovered tool metadata last changed, RFC 3339 in UTC.
	UpdatedAt string `json:"updatedAt"`
}

// RegisterPluginIn registers or updates an org-scoped plugin on POST /v1/plugins.
type RegisterPluginIn struct {
	// ID optionally chooses a stable slug ([a-z0-9][a-z0-9_-]{0,63}); when omitted,
	// a unique plugin id is minted automatically.
	ID string `json:"id,omitempty"`
	// Name is the display name for this plugin (required).
	Name string `json:"name"`
	// Kind is the canonical plugin kind: native, oauth, key, channel, or mcp (required).
	Kind string `json:"kind"`
	// Description optionally describes what this plugin provides.
	Description string `json:"description,omitempty"`
	// Endpoint is the remote MCP HTTP(S) endpoint URL (required when kind="mcp").
	Endpoint string `json:"endpoint,omitempty"`
	// AuthHeader names the HTTP header injected with the KMS secret on outbound MCP
	// requests; defaults to "Authorization" when a credential is configured.
	AuthHeader string `json:"authHeader,omitempty"`
	// AuthRef optionally references an existing KMS secret under orgs/<org>/... to
	// avoid transmitting secret bytes during registration.
	AuthRef string `json:"authRef,omitempty"`
	// AuthSecret optionally supplies a secret value to seal immediately into the
	// org's KMS namespace; it is write-only and never returned.
	AuthSecret string `json:"authSecret,omitempty"`
	// Tools optionally seeds tool discovery metadata when registering a kind="mcp"
	// plugin without performing an immediate live discovery call.
	Tools []MCPToolMeta `json:"tools,omitempty"`
	// Discover triggers an immediate, singleflight-coalesced MCP tools/list probe
	// against endpoint during registration for kind="mcp" plugins.
	Discover bool `json:"discover,omitempty"`
	// Enabled sets whether the plugin starts active; defaults to true when omitted.
	Enabled *bool `json:"enabled,omitempty"`
}

// ListPluginsIn filters GET /v1/plugins.
type ListPluginsIn struct {
	// Kind optionally filters the list to one canonical kind (native|oauth|key|channel|mcp).
	Kind string `json:"kind,omitempty" query:"kind"`
	// Refresh triggers on-demand, singleflight-coalesced MCP tools/list discovery for
	// enabled kind="mcp" plugins without any background polling loop.
	Refresh bool `json:"refresh,omitempty" query:"refresh"`
}

// ListPluginsOut is the response envelope for GET /v1/plugins.
type ListPluginsOut struct {
	// Data holds the org's registered plugins, ordered by id.
	Data []PluginRecord `json:"data"`
	// Total is the number of plugins returned in Data.
	Total int `json:"total"`
}

// PluginRefIn addresses one org-scoped plugin by path id.
type PluginRefIn struct {
	// ID is the plugin identifier from the URL path.
	ID string `json:"id"`
	// Refresh optionally triggers an on-demand, singleflight-coalesced MCP tools/list
	// discovery for a kind="mcp" plugin before returning it.
	Refresh bool `json:"refresh,omitempty" query:"refresh"`
}

// PluginDeleteIn addresses one org-scoped plugin to delete.
type PluginDeleteIn struct {
	// ID is the plugin identifier from the URL path.
	ID string `json:"id"`
}

// ListPluginToolsIn queries projected MCP tools from registered kind="mcp" plugins.
type ListPluginToolsIn struct {
	// Refresh optionally re-discovers tools from each enabled kind="mcp" endpoint via
	// singleflight coalescing before projecting the tool list.
	Refresh bool `json:"refresh,omitempty" query:"refresh"`
}

// ProjectedTool is one remote MCP plugin tool projected for agent MCP consumption.
type ProjectedTool struct {
	// Name is the qualified tool name ("<pluginId>_<toolName>") projected onto the
	// host's agent MCP surface.
	Name string `json:"name"`
	// PluginID is the owning kind="mcp" plugin identifier.
	PluginID string `json:"pluginId"`
	// ToolName is the remote server's unqualified tool name.
	ToolName string `json:"toolName"`
	// Endpoint is the remote MCP endpoint backing this tool.
	Endpoint string `json:"endpoint"`
	// Description describes what this tool does.
	Description string `json:"description,omitempty"`
	// InputSchema is the JSON Schema for this tool's arguments.
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// ListPluginToolsOut lists all projected MCP plugin tools for the caller's org.
type ListPluginToolsOut struct {
	// Tools holds every projected tool from enabled kind="mcp" plugins in the org.
	Tools []ProjectedTool `json:"tools"`
	// Total is the number of projected tools returned.
	Total int `json:"total"`
}

// CallPluginToolIn invokes one tool on a registered remote kind="mcp" plugin.
type CallPluginToolIn struct {
	// ID is the kind="mcp" plugin identifier from the URL path.
	ID string `json:"id"`
	// Tool is the remote MCP tool name (either unqualified or "<id>_<toolName>").
	Tool string `json:"tool"`
	// Arguments is the JSON object passed to the remote MCP server's tools/call.
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// CallPluginToolOut is the decoded JSON-RPC result from invoking a remote MCP tool.
type CallPluginToolOut struct {
	// PluginID is the kind="mcp" plugin that handled the tool call.
	PluginID string `json:"pluginId"`
	// Tool is the remote tool name invoked.
	Tool string `json:"tool"`
	// Result is the remote MCP server's JSON-RPC result payload.
	Result any `json:"result,omitempty"`
}

// ── Storage (per-org SQLite/Postgres via cloud.OrgStore + test mem fallback) ──

type storedPlugin struct {
	ID          string
	Org         string
	Name        string
	Kind        string
	Description string
	Endpoint    string
	AuthHeader  string
	AuthRef     string
	HasSecret   bool
	Tools       []MCPToolMeta
	Enabled     bool
	CreatedAt   int64
	UpdatedAt   int64
}

func (p storedPlugin) view() PluginRecord {
	tools := make([]MCPToolMeta, len(p.Tools))
	for i, t := range p.Tools {
		t.QualifiedName = p.ID + "_" + t.Name
		tools[i] = t
	}
	return PluginRecord{
		ID:          p.ID,
		Org:         p.Org,
		Name:        p.Name,
		Kind:        p.Kind,
		Description: p.Description,
		Endpoint:    p.Endpoint,
		AuthHeader:  p.AuthHeader,
		AuthRef:     p.AuthRef,
		HasSecret:   p.HasSecret,
		Tools:       tools,
		Enabled:     p.Enabled,
		CreatedAt:   text.Unix(p.CreatedAt),
		UpdatedAt:   text.Unix(p.UpdatedAt),
	}
}

type orgPluginDB struct{ db *sql.DB }

const pluginDDL = `
CREATE TABLE IF NOT EXISTS plugins (
  org         TEXT NOT NULL,
  id          TEXT NOT NULL,
  name        TEXT NOT NULL,
  kind        TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  endpoint    TEXT NOT NULL DEFAULT '',
  auth_header TEXT NOT NULL DEFAULT '',
  auth_ref    TEXT NOT NULL DEFAULT '',
  has_secret  INTEGER NOT NULL DEFAULT 0,
  tools_json  TEXT NOT NULL DEFAULT '[]',
  enabled     INTEGER NOT NULL DEFAULT 1,
  created_at  BIGINT NOT NULL,
  updated_at  BIGINT NOT NULL,
  PRIMARY KEY (org, id)
);
CREATE INDEX IF NOT EXISTS ix_plugins_org_kind ON plugins(org, kind);
`

func openOrgPluginDB(db *sql.DB) (*orgPluginDB, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d := dialect.Of(db)
	if err := d.Migrate(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, pluginDDL)
		return err
	}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("plugin: migrate: %w", err)
	}
	return &orgPluginDB{db: db}, nil
}

func (s *orgPluginDB) Close() error { return s.db.Close() }

func (s *orgPluginDB) upsert(ctx context.Context, p storedPlugin) error {
	rawTools, err := json.Marshal(p.Tools)
	if err != nil {
		return err
	}
	if err := dialect.Text(p.Org, p.ID, p.Name, p.Kind, p.Description, p.Endpoint, p.AuthHeader, p.AuthRef, string(rawTools)); err != nil {
		return err
	}
	hasSec := 0
	if p.HasSecret {
		hasSec = 1
	}
	en := 0
	if p.Enabled {
		en = 1
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO plugins (org,id,name,kind,description,endpoint,auth_header,auth_ref,has_secret,tools_json,enabled,created_at,updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		ON CONFLICT(org,id) DO UPDATE SET
		  name=excluded.name,
		  kind=excluded.kind,
		  description=excluded.description,
		  endpoint=excluded.endpoint,
		  auth_header=excluded.auth_header,
		  auth_ref=excluded.auth_ref,
		  has_secret=excluded.has_secret,
		  tools_json=excluded.tools_json,
		  enabled=excluded.enabled,
		  updated_at=excluded.updated_at`,
		p.Org, p.ID, p.Name, p.Kind, p.Description, p.Endpoint, p.AuthHeader, p.AuthRef,
		hasSec, string(rawTools), en, p.CreatedAt, p.UpdatedAt)
	return err
}

func (s *orgPluginDB) get(ctx context.Context, org, id string) (storedPlugin, bool, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT org,id,name,kind,description,endpoint,auth_header,auth_ref,has_secret,tools_json,enabled,created_at,updated_at
		FROM plugins WHERE org=$1 AND id=$2`, org, id)
	p, err := scanPlugin(row)
	if errors.Is(err, sql.ErrNoRows) {
		return storedPlugin{}, false, nil
	}
	if err != nil {
		return storedPlugin{}, false, err
	}
	return p, true, nil
}

func (s *orgPluginDB) list(ctx context.Context, org, kind string) ([]storedPlugin, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if kind != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT org,id,name,kind,description,endpoint,auth_header,auth_ref,has_secret,tools_json,enabled,created_at,updated_at
			FROM plugins WHERE org=$1 AND kind=$2 ORDER BY id ASC`, org, kind)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT org,id,name,kind,description,endpoint,auth_header,auth_ref,has_secret,tools_json,enabled,created_at,updated_at
			FROM plugins WHERE org=$1 ORDER BY id ASC`, org)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []storedPlugin
	for rows.Next() {
		p, err := scanPlugin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *orgPluginDB) del(ctx context.Context, org, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM plugins WHERE org=$1 AND id=$2`, org, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func scanPlugin(sc interface{ Scan(...any) error }) (storedPlugin, error) {
	var (
		p        storedPlugin
		hasSec   int
		enabled  int
		toolsRaw string
	)
	if err := sc.Scan(&p.Org, &p.ID, &p.Name, &p.Kind, &p.Description, &p.Endpoint,
		&p.AuthHeader, &p.AuthRef, &hasSec, &toolsRaw, &enabled, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return storedPlugin{}, err
	}
	p.HasSecret = hasSec != 0
	p.Enabled = enabled != 0
	if strings.TrimSpace(toolsRaw) != "" {
		_ = json.Unmarshal([]byte(toolsRaw), &p.Tools)
	}
	return p, nil
}

// ── Registry (org-scoped store + KMS + singleflight MCP discovery + /v1/mcp) ─

// Registry owns org-scoped plugins on /v1/plugins and implements
// mcp.DynamicProvider so registered kind="mcp" plugins project their tools into
// the host's /v1/mcp endpoint with zero polling.
type Registry struct {
	stores *cloud.OrgStore[*orgPluginDB]
	kms    secret.Store
	http   *http.Client

	discoverGroup singleflight.Group

	// mem backs bare tests constructed without DataDir.
	memMu sync.RWMutex
	mem   map[string]map[string]storedPlugin
}

func newRegistry(deps cloud.Deps) *Registry {
	r := &Registry{
		kms:  deps.KMS,
		http: egress.Client(mcpCallTimeout),
		mem:  map[string]map[string]storedPlugin{},
	}
	if cloud.DataDir() != "" {
		b := cloud.NewBase(deps, "plugins")
		r.stores = cloud.NewOrgStore(b, "plugins", openOrgPluginDB)
	}
	return r
}

func (r *Registry) close() error {
	if r == nil || r.stores == nil {
		return nil
	}
	return r.stores.CloseAll()
}

func (r *Registry) dbFor(org string) (*orgPluginDB, error) {
	if r.stores == nil {
		return nil, nil
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	return r.stores.For(ns)
}

func (r *Registry) upsert(ctx context.Context, p storedPlugin) error {
	db, err := r.dbFor(p.Org)
	if err != nil {
		return err
	}
	if db != nil {
		return db.upsert(ctx, p)
	}
	r.memMu.Lock()
	defer r.memMu.Unlock()
	if r.mem == nil {
		r.mem = map[string]map[string]storedPlugin{}
	}
	if r.mem[p.Org] == nil {
		r.mem[p.Org] = map[string]storedPlugin{}
	}
	if prev, ok := r.mem[p.Org][p.ID]; ok && prev.CreatedAt != 0 {
		p.CreatedAt = prev.CreatedAt
	}
	r.mem[p.Org][p.ID] = p
	return nil
}

func (r *Registry) get(ctx context.Context, org, id string) (storedPlugin, bool, error) {
	db, err := r.dbFor(org)
	if err != nil {
		return storedPlugin{}, false, err
	}
	if db != nil {
		return db.get(ctx, org, id)
	}
	r.memMu.RLock()
	defer r.memMu.RUnlock()
	p, ok := r.mem[org][id]
	return p, ok, nil
}

func (r *Registry) list(ctx context.Context, org, kind string) ([]storedPlugin, error) {
	db, err := r.dbFor(org)
	if err != nil {
		return nil, err
	}
	if db != nil {
		return db.list(ctx, org, kind)
	}
	r.memMu.RLock()
	defer r.memMu.RUnlock()
	byID := r.mem[org]
	out := make([]storedPlugin, 0, len(byID))
	for _, p := range byID {
		if kind != "" && p.Kind != kind {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *Registry) del(ctx context.Context, org, id string) (bool, error) {
	db, err := r.dbFor(org)
	if err != nil {
		return false, err
	}
	if db != nil {
		return db.del(ctx, org, id)
	}
	r.memMu.Lock()
	defer r.memMu.Unlock()
	if _, ok := r.mem[org][id]; !ok {
		return false, nil
	}
	delete(r.mem[org], id)
	return true, nil
}

func pluginAuthRef(org, id string) string {
	return "orgs/" + org + "/plugins/" + id + "/auth"
}

func validateEndpoint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", zip.ErrBadRequest("endpoint is required for kind=\"mcp\" plugins")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", zip.ErrBadRequest("endpoint must be a valid http(s) URL")
	}
	if u.User != nil {
		return "", zip.ErrBadRequest("endpoint must not embed credentials; use authSecret or authRef")
	}
	return u.String(), nil
}

func validateAuthRef(org, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	prefix := "orgs/" + org + "/"
	if !strings.HasPrefix(ref, prefix) || strings.Contains(ref, "..") {
		return "", zip.ErrBadRequest("authRef must be scoped under " + prefix)
	}
	return ref, nil
}

func (r *Registry) resolveAuthHeader(ctx context.Context, p storedPlugin) (header, val string, err error) {
	if !p.HasSecret || p.AuthRef == "" {
		return "", "", nil
	}
	if r.kms == nil {
		return "", "", zip.Errorf(http.StatusServiceUnavailable, "kms not configured for plugin %s", p.ID)
	}
	b, err := r.kms.GetSecret(ctx, p.AuthRef)
	if err != nil {
		return "", "", fmt.Errorf("plugin %s kms secret: %w", p.ID, err)
	}
	h := strings.TrimSpace(p.AuthHeader)
	if h == "" {
		h = "Authorization"
	}
	return h, string(b), nil
}

func (r *Registry) httpClient() *http.Client {
	if r.http != nil {
		return r.http
	}
	return egress.Client(mcpCallTimeout)
}

// discoverRemote performs a singleflight-coalesced MCP JSON-RPC tools/list call
// against p.Endpoint, persists the discovered tool metadata, and returns it.
func (r *Registry) discoverRemote(ctx context.Context, p storedPlugin) (storedPlugin, error) {
	if p.Kind != KindMCP {
		return storedPlugin{}, zip.ErrBadRequest("tool discovery is only supported for kind=\"mcp\" plugins")
	}
	key := p.Org + "\x00" + p.ID + "\x00" + p.Endpoint
	val, err, _ := r.discoverGroup.Do(key, func() (any, error) {
		dctx, cancel := context.WithTimeout(ctx, mcpDiscoverTimeout)
		defer cancel()
		var res struct {
			Tools []MCPToolMeta `json:"tools"`
		}
		if err := r.rpc(dctx, p, "tools/list", map[string]any{}, &res); err != nil {
			return nil, err
		}
		tools := make([]MCPToolMeta, 0, len(res.Tools))
		for _, t := range res.Tools {
			name := strings.TrimSpace(t.Name)
			if name == "" {
				continue
			}
			t.Name = name
			t.QualifiedName = p.ID + "_" + name
			if len(t.InputSchema) == 0 {
				t.InputSchema = json.RawMessage(`{"type":"object"}`)
			}
			tools = append(tools, t)
		}
		sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
		p.Tools = tools
		p.UpdatedAt = time.Now().Unix()
		if err := r.upsert(dctx, p); err != nil {
			return nil, err
		}
		return p, nil
	})
	if err != nil {
		return storedPlugin{}, err
	}
	return val.(storedPlugin), nil
}

func (r *Registry) callRemote(ctx context.Context, p storedPlugin, toolName string, args json.RawMessage) (any, error) {
	if p.Kind != KindMCP {
		return nil, zip.ErrBadRequest("tool invocation is only supported for kind=\"mcp\" plugins")
	}
	if !p.Enabled {
		return nil, zip.ErrForbidden("plugin is disabled")
	}
	var parsedArgs any = map[string]any{}
	if len(bytes.TrimSpace(args)) > 0 {
		if err := json.Unmarshal(args, &parsedArgs); err != nil {
			return nil, zip.ErrBadRequest("arguments must be valid JSON")
		}
	}
	cctx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	var result any
	if err := r.rpc(cctx, p, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": parsedArgs,
	}, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (r *Registry) rpc(ctx context.Context, p storedPlugin, method string, params any, out any) error {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if h, v, err := r.resolveAuthHeader(ctx, p); err != nil {
		return err
	} else if h != "" && v != "" {
		req.Header.Set(h, v)
	}
	resp, err := r.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("mcp plugin %s %s: %w", p.ID, method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPResponseBytes+1))
	if err != nil {
		return fmt.Errorf("mcp plugin %s read: %w", p.ID, err)
	}
	if len(raw) > maxMCPResponseBytes {
		return fmt.Errorf("mcp plugin %s response exceeded %d bytes", p.ID, maxMCPResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mcp plugin %s HTTP %d", p.ID, resp.StatusCode)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("mcp plugin %s decode: %w", p.ID, err)
	}
	if env.Error != nil {
		return fmt.Errorf("mcp plugin %s rpc %d: %s", p.ID, env.Error.Code, env.Error.Message)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("mcp plugin %s result: %w", p.ID, err)
		}
	}
	return nil
}

// ── mcp.DynamicProvider projection onto /v1/mcp ──────────────────────────────

// ListDynamic projects every enabled kind="mcp" plugin's discovered tools for
// org onto the host's ONE /v1/mcp surface as "<pluginId>_<toolName>".
func (r *Registry) ListDynamic(ctx context.Context, org string) ([]mcp.DynamicTool, error) {
	if r == nil || org == "" {
		return nil, nil
	}
	plugins, err := r.list(ctx, org, KindMCP)
	if err != nil {
		return nil, err
	}
	var out []mcp.DynamicTool
	for _, p := range plugins {
		if !p.Enabled {
			continue
		}
		for _, t := range p.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object"}`)
			}
			out = append(out, mcp.DynamicTool{
				Name:        p.ID + "_" + t.Name,
				Description: t.Description,
				InputSchema: schema,
			})
		}
	}
	return out, nil
}

// CallDynamic resolves "<pluginId>_<toolName>" within org and dispatches the
// remote MCP tools/call with the plugin's KMS-backed auth header.
func (r *Registry) CallDynamic(ctx context.Context, org, qualifiedName string, args json.RawMessage) (any, error) {
	if r == nil || org == "" {
		return nil, mcp.ErrDynamicToolNotFound
	}
	plugins, err := r.list(ctx, org, KindMCP)
	if err != nil {
		return nil, err
	}
	// Longest prefix match handles plugin IDs that contain underscores cleanly.
	var (
		matched  *storedPlugin
		toolName string
	)
	for i := range plugins {
		p := &plugins[i]
		if !p.Enabled {
			continue
		}
		prefix := p.ID + "_"
		if !strings.HasPrefix(qualifiedName, prefix) {
			continue
		}
		if matched == nil || len(p.ID) > len(matched.ID) {
			matched = p
			toolName = strings.TrimPrefix(qualifiedName, prefix)
		}
	}
	if matched == nil || toolName == "" {
		return nil, mcp.ErrDynamicToolNotFound
	}
	return r.callRemote(ctx, *matched, toolName, args)
}

// ── HTTP ops (/v1/plugins) ────────────────────────────────────────────────────

func (o *ops) ensureRegistry() *Registry {
	o.regMu.Lock()
	defer o.regMu.Unlock()
	if o.registry == nil {
		o.registry = &Registry{
			http: egress.Client(mcpCallTimeout),
			mem:  map[string]map[string]storedPlugin{},
		}
	}
	return o.registry
}

func pluginOrgOf(ctx context.Context) (string, error) {
	org, err := principal.Acting(ctx)
	if err != nil || !pluginOrgRE.MatchString(org) {
		return "", zip.ErrUnauthorized("a validated principal is required")
	}
	return org, nil
}

// listPlugins lists the caller org's registered plugins, optionally filtered by
// canonical kind (native|oauth|key|channel|mcp). Passing refresh=true triggers
// singleflight-coalesced on-demand MCP tool discovery for enabled kind="mcp"
// plugins with zero background polling.
func (o *ops) listPlugins(ctx context.Context, in *ListPluginsIn) (*ListPluginsOut, error) {
	org, err := pluginOrgOf(ctx)
	if err != nil {
		return nil, err
	}
	var kind string
	if in != nil && strings.TrimSpace(in.Kind) != "" {
		kind, err = parseKind(in.Kind)
		if err != nil {
			return nil, err
		}
	}
	reg := o.ensureRegistry()
	rows, err := reg.list(ctx, org, kind)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list plugins: %v", err)
	}
	out := make([]PluginRecord, 0, len(rows))
	for _, p := range rows {
		if in != nil && in.Refresh && p.Kind == KindMCP && p.Enabled {
			if updated, derr := reg.discoverRemote(ctx, p); derr == nil {
				p = updated
			}
		}
		out = append(out, p.view())
	}
	return &ListPluginsOut{Data: out, Total: len(out)}, nil
}

// registerPlugin registers or updates an org-scoped plugin under one of the five
// canonical plugin kinds (native, oauth, key, channel, mcp). For kind="mcp", it
// validates the remote endpoint, seals any supplied authSecret into KMS under the
// org's namespace, and optionally discovers remote MCP tools on demand.
func (o *ops) registerPlugin(ctx context.Context, in *RegisterPluginIn) (*PluginRecord, error) {
	org, err := pluginOrgOf(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	kind, err := parseKind(in.Kind)
	if err != nil {
		return nil, err
	}
	id := strings.ToLower(strings.TrimSpace(in.ID))
	if id == "" {
		id = mint.ID("plg")
	} else if !pluginSlugRE.MatchString(id) {
		return nil, zip.ErrBadRequest("id must match ^[a-z0-9][a-z0-9_-]{0,63}$")
	}

	reg := o.ensureRegistry()
	existing, existed, err := reg.get(ctx, org, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "read plugin: %v", err)
	}

	var endpoint string
	if kind == KindMCP {
		endpoint, err = validateEndpoint(in.Endpoint)
		if err != nil {
			return nil, err
		}
	} else if strings.TrimSpace(in.Endpoint) != "" {
		endpoint, err = validateEndpoint(in.Endpoint)
		if err != nil {
			return nil, err
		}
	}

	authRef, err := validateAuthRef(org, in.AuthRef)
	if err != nil {
		return nil, err
	}
	authHeader := strings.TrimSpace(in.AuthHeader)
	hasSecret := authRef != ""

	if rawSecret := strings.TrimSpace(in.AuthSecret); rawSecret != "" {
		if reg.kms == nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "kms not configured to seal plugin authSecret")
		}
		if authRef == "" {
			authRef = pluginAuthRef(org, id)
		}
		if err := reg.kms.PutSecret(ctx, authRef, []byte(rawSecret)); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "seal plugin authSecret: %v", err)
		}
		hasSecret = true
	} else if !hasSecret && existed && existing.HasSecret {
		authRef = existing.AuthRef
		hasSecret = existing.HasSecret
	}
	if hasSecret && authHeader == "" {
		if existed && existing.AuthHeader != "" {
			authHeader = existing.AuthHeader
		} else {
			authHeader = "Authorization"
		}
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	var tools []MCPToolMeta
	if len(in.Tools) > 0 {
		tools = make([]MCPToolMeta, 0, len(in.Tools))
		for _, t := range in.Tools {
			tn := strings.TrimSpace(t.Name)
			if tn == "" {
				continue
			}
			if len(t.InputSchema) == 0 {
				t.InputSchema = json.RawMessage(`{"type":"object"}`)
			}
			tools = append(tools, MCPToolMeta{
				Name:          tn,
				QualifiedName: id + "_" + tn,
				Description:   t.Description,
				InputSchema:   t.InputSchema,
			})
		}
	} else if existed {
		tools = existing.Tools
	}

	now := time.Now().Unix()
	createdAt := now
	if existed && existing.CreatedAt != 0 {
		createdAt = existing.CreatedAt
	}

	rec := storedPlugin{
		ID:          id,
		Org:         org,
		Name:        name,
		Kind:        kind,
		Description: strings.TrimSpace(in.Description),
		Endpoint:    endpoint,
		AuthHeader:  authHeader,
		AuthRef:     authRef,
		HasSecret:   hasSecret,
		Tools:       tools,
		Enabled:     enabled,
		CreatedAt:   createdAt,
		UpdatedAt:   now,
	}
	if err := reg.upsert(ctx, rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save plugin: %v", err)
	}
	if kind == KindMCP && in.Discover {
		updated, derr := reg.discoverRemote(ctx, rec)
		if derr != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "discover mcp tools: %v", derr)
		}
		rec = updated
	}
	v := rec.view()
	return &v, nil
}

// getPlugin returns one registered plugin by id for the caller's org. Passing
// refresh=true re-discovers remote tools for a kind="mcp" plugin on demand.
func (o *ops) getPlugin(ctx context.Context, in *PluginRefIn) (*PluginRecord, error) {
	org, err := pluginOrgOf(ctx)
	if err != nil {
		return nil, err
	}
	reg := o.ensureRegistry()
	p, ok, err := reg.get(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get plugin: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("plugin not found")
	}
	if in.Refresh && p.Kind == KindMCP && p.Enabled {
		updated, derr := reg.discoverRemote(ctx, p)
		if derr != nil {
			return nil, zip.Errorf(http.StatusBadGateway, "discover mcp tools: %v", derr)
		}
		p = updated
	}
	v := p.view()
	return &v, nil
}

// discoverPlugin triggers an explicit on-demand, singleflight-coalesced MCP
// tools/list probe for a registered kind="mcp" plugin and stores the discovered
// tool metadata.
func (o *ops) discoverPlugin(ctx context.Context, in *PluginRefIn) (*PluginRecord, error) {
	org, err := pluginOrgOf(ctx)
	if err != nil {
		return nil, err
	}
	reg := o.ensureRegistry()
	p, ok, err := reg.get(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get plugin: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("plugin not found")
	}
	updated, err := reg.discoverRemote(ctx, p)
	if err != nil {
		if bad, ok := errors.AsType[*zip.HTTPError](err); ok {
			return nil, bad
		}
		return nil, zip.Errorf(http.StatusBadGateway, "discover mcp tools: %v", err)
	}
	v := updated.view()
	return &v, nil
}

// listPluginMCPTools returns the projected MCP tools from every enabled
// kind="mcp" plugin registered by the caller's org.
func (o *ops) listPluginMCPTools(ctx context.Context, in *ListPluginToolsIn) (*ListPluginToolsOut, error) {
	org, err := pluginOrgOf(ctx)
	if err != nil {
		return nil, err
	}
	reg := o.ensureRegistry()
	rows, err := reg.list(ctx, org, KindMCP)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list mcp plugins: %v", err)
	}
	tools := make([]ProjectedTool, 0)
	for _, p := range rows {
		if !p.Enabled {
			continue
		}
		if in != nil && in.Refresh {
			if updated, derr := reg.discoverRemote(ctx, p); derr == nil {
				p = updated
			}
		}
		for _, t := range p.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object"}`)
			}
			tools = append(tools, ProjectedTool{
				Name:        p.ID + "_" + t.Name,
				PluginID:    p.ID,
				ToolName:    t.Name,
				Endpoint:    p.Endpoint,
				Description: t.Description,
				InputSchema: schema,
			})
		}
	}
	return &ListPluginToolsOut{Tools: tools, Total: len(tools)}, nil
}

// callPluginMCPTool invokes a tool on a registered remote kind="mcp" plugin using
// its KMS-resolved credential and returns the remote JSON-RPC result.
func (o *ops) callPluginMCPTool(ctx context.Context, in *CallPluginToolIn) (*CallPluginToolOut, error) {
	org, err := pluginOrgOf(ctx)
	if err != nil {
		return nil, err
	}
	reg := o.ensureRegistry()
	p, ok, err := reg.get(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get plugin: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("plugin not found")
	}
	tool := strings.TrimSpace(in.Tool)
	tool = strings.TrimPrefix(tool, p.ID+"_")
	if tool == "" {
		return nil, zip.ErrBadRequest("tool is required")
	}
	res, err := reg.callRemote(ctx, p, tool, in.Arguments)
	if err != nil {
		if he, ok := errors.AsType[*zip.HTTPError](err); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusBadGateway, "call mcp tool: %v", err)
	}
	return &CallPluginToolOut{PluginID: p.ID, Tool: tool, Result: res}, nil
}

// deletePlugin deletes one org-scoped plugin and purges any KMS secret owned by
// that registration so its tools immediately disappear from /v1/mcp.
func (o *ops) deletePlugin(ctx context.Context, in *PluginDeleteIn) (*cloud.Unit, error) {
	org, err := pluginOrgOf(ctx)
	if err != nil {
		return nil, err
	}
	reg := o.ensureRegistry()
	id := strings.TrimSpace(in.ID)
	p, ok, err := reg.get(ctx, org, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get plugin: %v", err)
	}
	if !ok {
		return nil, zip.ErrNotFound("plugin not found")
	}
	if _, err := reg.del(ctx, org, id); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "delete plugin: %v", err)
	}
	if p.HasSecret && p.AuthRef == pluginAuthRef(org, id) && reg.kms != nil {
		_ = reg.kms.DeleteSecret(ctx, p.AuthRef)
	}
	return nil, nil
}
