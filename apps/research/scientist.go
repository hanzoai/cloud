package research

// scientist.go implements canonical scientist attribution normalization (shared
// between write paths and GET /v1/research/correlate) and the TTL-backed Live
// Fleet Scientists Registry (POST /v1/research/scientists/heartbeat and
// GET /v1/research/scientists/live).

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/workflow"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/orm"
	ormdb "hanzo.ai/orm/db"
	"zap-proto.io/zip"
)

const (
	kindScientistHeartbeat = "research-scientist-heartbeat"

	// defaultScientistTTLSeconds is the default 5-minute liveness window for
	// scientist agent heartbeats.
	defaultScientistTTLSeconds = 300
	minScientistTTLSeconds     = 10
	maxScientistTTLSeconds     = 3600

	defaultRecentRunsLimit = 10
	maxRecentRunsLimit     = 50
	maxHarnessLen          = 48
	maxModelLen            = 96

	liveFleetTimeout    = 3 * time.Second
	liveWorkerWindow    = 90 * time.Second
	liveFleetMaxPages   = 10
	liveFleetPageSize   = 100
	liveFleetNS         = "fleet"
	liveGPUCanonicalNS  = "gpu"
	liveGPULegacyNS     = "gpu-jobs"
	bucketedCLIHarness  = "cli"
)

func init() {
	orm.Register[scientistHeartbeatRecord](kindScientistHeartbeat)
}

var (
	scientistClock = time.Now

	// liveFleetFetcher loads live BYO fleet workers and active gpu-jobs from
	// the workflow peer plane. Swappable in tests so combined views are verified
	// deterministically without a live workflow process.
	liveFleetFetcher = fetchLiveFleetFromWorkflow

	claudeDotVersionRE = regexp.MustCompile(`(?i)^claude-(opus|sonnet|haiku)-(\d+)\.(\d+)(.*)$`)
)

// Scientist is the structured attribution block identifying the agent harness,
// canonical model, model revision, and host that authored or executed a run or
// experiment.
type Scientist struct {
	// Harness is the canonical lowercase agent harness identifier (e.g.
	// "antigravity", "claude-code", "codex", "hanzo-dev", "gemini-cli", "cli").
	Harness string `json:"harness,omitempty"`
	// Model is the canonical AI model identifier (e.g. "gemini-neon-high",
	// "gpt-6", "claude-opus-5-5", "zen7").
	Model string `json:"model,omitempty"`
	// ModelRevision is the specific dated or pinned model revision when distinct
	// from Model (e.g. "gemini-neon-high-202612").
	ModelRevision string `json:"model_revision,omitempty"`
	// Host is the machine hostname where the scientist agent ran (e.g. "dgx",
	// "ra", "isis", "evo").
	Host string `json:"host,omitempty"`
}

func (s *Scientist) empty() bool {
	return s == nil || (s.Harness == "" && s.Model == "" && s.ModelRevision == "" && s.Host == "")
}

// canonicalModelAliases collapses known short, versioned, and display aliases to
// one canonical model ID so leaderboard correlation does not fragment.
var canonicalModelAliases = map[string]string{
	"neon-high":             "gemini-neon-high",
	"gemini-neon-high":      "gemini-neon-high",
	"gemini-4-neon-high":    "gemini-neon-high",
	"neon-xhigh":            "gemini-neon-xhigh",
	"gemini-neon-xhigh":     "gemini-neon-xhigh",
	"gemini-4-neon-xhigh":   "gemini-neon-xhigh",
	"neon-medium":           "gemini-neon-medium",
	"gemini-neon-medium":    "gemini-neon-medium",
	"gemini-4-neon-medium":  "gemini-neon-medium",
	"neon-low":              "gemini-neon-low",
	"gemini-neon-low":       "gemini-neon-low",
	"gemini-4-neon-low":     "gemini-neon-low",
	"carbon-high":           "gemini-carbon-high",
	"gemini-carbon-high":    "gemini-carbon-high",
	"gemini-4-carbon-high":  "gemini-carbon-high",
	"carbon-medium":         "gemini-carbon-medium",
	"gemini-carbon-medium":  "gemini-carbon-medium",
	"gemini-4-carbon-medium": "gemini-carbon-medium",
	"carbon-low":            "gemini-carbon-low",
	"gemini-carbon-low":     "gemini-carbon-low",
	"gemini-4-carbon-low":   "gemini-carbon-low",
	"helium-high":           "gemini-helium-high",
	"gemini-helium-high":    "gemini-helium-high",
	"gemini-4-helium-high":  "gemini-helium-high",
	"helium-xhigh":          "gemini-helium-xhigh",
	"gemini-helium-xhigh":   "gemini-helium-xhigh",
	"gemini-4-helium-xhigh": "gemini-helium-xhigh",
	"helium-medium":         "gemini-helium-medium",
	"gemini-helium-medium":  "gemini-helium-medium",
	"gemini-4-helium-medium": "gemini-helium-medium",
	"helium-low":            "gemini-helium-low",
	"gemini-helium-low":     "gemini-helium-low",
	"gemini-4-helium-low":   "gemini-helium-low",
	"hydrogen-high":         "gemini-hydrogen-high",
	"gemini-hydrogen-high":  "gemini-hydrogen-high",
	"gemini-4-hydrogen-high": "gemini-hydrogen-high",
	"hydrogen-xhigh":        "gemini-hydrogen-xhigh",
	"gemini-hydrogen-xhigh": "gemini-hydrogen-xhigh",
	"gemini-4-hydrogen-xhigh": "gemini-hydrogen-xhigh",
	"hydrogen-medium":       "gemini-hydrogen-medium",
	"gemini-hydrogen-medium": "gemini-hydrogen-medium",
	"gemini-4-hydrogen-medium": "gemini-hydrogen-medium",
	"hydrogen-low":          "gemini-hydrogen-low",
	"gemini-hydrogen-low":   "gemini-hydrogen-low",
	"gemini-4-hydrogen-low": "gemini-hydrogen-low",
}

// canonicalHarnessAliases maps known agent harness names and aliases to their
// canonical lowercase identifier.
var canonicalHarnessAliases = map[string]string{
	"antigravity":        "antigravity",
	"google-antigravity": "antigravity",
	"google_antigravity": "antigravity",
	"antigravity-cli":    "antigravity",
	"agy":                "antigravity",
	"codex":              "codex",
	"codex-cli":          "codex",
	"codex_cli":          "codex",
	"openai-codex":       "codex",
	"claude-code":        "claude-code",
	"claude_code":        "claude-code",
	"claudecode":         "claude-code",
	"claude-cli":         "claude-code",
	"hanzo-dev":          "hanzo-dev",
	"hanzo_dev":          "hanzo-dev",
	"hanzo-code":         "hanzo-dev",
	"hanzo_code":         "hanzo-dev",
	"hanzodev":           "hanzo-dev",
	"gemini-cli":         "gemini-cli",
	"gemini_cli":         "gemini-cli",
	"cursor":             "cursor",
	"aider":              "aider",
	"opencode":           "opencode",
	"windsurf":           "windsurf",
	"gen":                "gen",
	"eval":               "eval",
	"hanzod":             "hanzod",
	"cli":                "cli",
}

// pureHarnessPlaceholders are harness names that should never stand alone as a
// model name (demoted to harness-only when sent as agent_model).
var pureHarnessPlaceholders = map[string]bool{
	"antigravity": true,
	"claude-code": true,
	"codex":       true,
	"hanzo-dev":   true,
	"gemini-cli":  true,
	"cursor":      true,
	"aider":       true,
	"opencode":    true,
	"windsurf":    true,
	"hanzod":      true,
	"cli":         true,
}

func isAttributionSentinel(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "unknown", "unattributed", "none", "n/a", "null", "default", "-":
		return true
	}
	return false
}

// isRawCLIHarness reports whether a harness value looks like a raw shell
// command line or excessively long free-form string rather than a clean harness
// identifier.
func isRawCLIHarness(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if len(s) > maxHarnessLen {
		return true
	}
	if strings.HasPrefix(s, "-") {
		return true
	}
	if strings.ContainsAny(s, " \t\r\n;|&$=/\\<>\"'`{}[]()") {
		return true
	}
	return false
}

func isRawCLIModel(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if len(s) > maxModelLen {
		return true
	}
	if strings.HasPrefix(s, "-") {
		return true
	}
	if strings.ContainsAny(s, "\t\r\n;|&$<>\"'`") {
		return true
	}
	if strings.Contains(s, " --") || strings.Contains(s, " -") {
		return true
	}
	return false
}

// aliasLookupKey reduces spaces, underscores, and parentheses into hyphens so
// display strings like "Gemini Neon (High)" resolve through canonicalModelAliases.
func aliasLookupKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' {
			b.WriteByte(c)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// normalizeAgentModel canonicalizes known model aliases, strips "family:"
// prefixes, and demotes raw CLI command strings.
func normalizeAgentModel(raw string) (canonical string, demotedRaw string) {
	s := strings.TrimSpace(raw)
	if isAttributionSentinel(s) {
		return "", ""
	}
	if isRawCLIModel(s) {
		return "", s
	}
	// Strip "family:" prefix (case-insensitive), e.g. "family:gpt-6" -> "gpt-6".
	if len(s) > 7 && strings.EqualFold(s[:7], "family:") {
		s = strings.TrimSpace(s[7:])
		if isAttributionSentinel(s) {
			return "", ""
		}
	}
	if c, ok := canonicalModelAliases[aliasLookupKey(s)]; ok {
		return c, ""
	}
	if m := claudeDotVersionRE.FindStringSubmatch(s); len(m) == 5 {
		return "claude-" + strings.ToLower(m[1]) + "-" + m[2] + "-" + m[3] + strings.ToLower(m[4]), ""
	}
	return s, ""
}

// normalizeAgentHarness canonicalizes known harness aliases and buckets long or
// shell-command strings cleanly into "cli" while returning rawCLI so callers
// can preserve the original string in notes/metadata.
func normalizeAgentHarness(raw string) (canonical string, rawCLI string) {
	s := strings.TrimSpace(raw)
	if isAttributionSentinel(s) {
		return "", ""
	}
	if isRawCLIHarness(s) {
		return bucketedCLIHarness, s
	}
	base := s
	if left, _, ok := strings.Cut(s, "@"); ok && left != "" {
		base = left
	}
	if c, ok := canonicalHarnessAliases[strings.ToLower(base)]; ok {
		return c, ""
	}
	if left, _, ok := strings.Cut(s, "@"); ok && left != "" {
		return strings.ToLower(left), ""
	}
	return strings.ToLower(s), ""
}

func normalizeHost(raw string) string {
	s := strings.TrimSpace(raw)
	if isAttributionSentinel(s) {
		return ""
	}
	if len(s) > 128 || strings.ContainsAny(s, " \t\r\n/\\") {
		return ""
	}
	return strings.ToLower(s)
}

type scientistInput struct {
	AgentModel     string
	AgentHarness   string
	Scientist      *Scientist
	By             string
	HeaderModel    string
	HeaderModelRev string
	HeaderHarness  string
	HeaderHost     string
}

type normalizedScientist struct {
	Model         string
	ModelRevision string
	Harness       string
	Host          string
	RawHarness    string
	RawModel      string
}

func (n normalizedScientist) block() *Scientist {
	if n.Harness == "" && n.Model == "" && n.ModelRevision == "" && n.Host == "" {
		return nil
	}
	return &Scientist{
		Harness:       n.Harness,
		Model:         n.Model,
		ModelRevision: n.ModelRevision,
		Host:          n.Host,
	}
}

// parseByScientistEnvelope parses structured scientist/v1 JSON or recognized
// plain-string harness values from Run.By.
func parseByScientistEnvelope(by string) (model, modelRev, harness, host string) {
	raw := strings.TrimSpace(by)
	if raw == "" {
		return "", "", "", ""
	}
	if strings.HasPrefix(raw, "{") {
		var doc byScientist
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return "", "", "", ""
		}
		m := firstAttribution(doc.Model, doc.AgentModel)
		rev := cleanAttribution(doc.ModelRevision)
		if m == "" && rev != "" {
			m = rev
		}
		h := firstAttribution(doc.Harness, doc.AgentHarness, doc.AgentID)
		return m, rev, h, normalizeHost(doc.Host)
	}
	if strings.ContainsAny(raw, " \t\r\n[]{}\"'") {
		return "", "", "", ""
	}
	if canonical, ok := canonicalHarnessAliases[strings.ToLower(raw)]; ok {
		return "", "", canonical, ""
	}
	if left, _, ok := strings.Cut(raw, "@"); ok {
		if canonical, ok := canonicalHarnessAliases[strings.ToLower(left)]; ok {
			return "", "", canonical, ""
		}
		return "", "", "", ""
	}
	if left, right, ok := strings.Cut(raw, "/"); ok && !strings.Contains(right, "/") {
		if canonical, ok := canonicalHarnessAliases[strings.ToLower(left)]; ok {
			return cleanAttribution(right), "", canonical, ""
		}
		if canonical, ok := canonicalHarnessAliases[strings.ToLower(right)]; ok {
			return cleanAttribution(left), "", canonical, ""
		}
	}
	return "", "", "", ""
}

// normalizeScientistAttribution merges explicit body fields, structured
// scientist blocks, request headers, and Run.By envelopes into one canonical
// attribution result:
//   - aliases collapse to canonical model and harness IDs
//   - raw CLI command strings in agent_harness bucket to "cli" (preserving raw)
//   - bogus agent_model == agent_harness placeholders (e.g. antigravity/antigravity)
//     are demoted so model becomes empty ("unattributed" in correlate)
func normalizeScientistAttribution(in scientistInput) normalizedScientist {
	var bodyModel, bodyRev, bodyHarness, bodyHost string
	if in.Scientist != nil {
		bodyModel = in.Scientist.Model
		bodyRev = in.Scientist.ModelRevision
		bodyHarness = in.Scientist.Harness
		bodyHost = in.Scientist.Host
	}
	byModel, byRev, byHarness, byHost := parseByScientistEnvelope(in.By)

	rawHarness := firstAttribution(in.AgentHarness, bodyHarness, in.HeaderHarness, byHarness)
	rawModel := firstAttribution(in.AgentModel, bodyModel, in.HeaderModel, byModel)
	rawRev := firstAttribution(bodyRev, in.HeaderModelRev, byRev)
	host := normalizeHost(firstAttribution(bodyHost, in.HeaderHost, byHost))

	harness, cliRaw := normalizeAgentHarness(rawHarness)
	model, modelRaw := normalizeAgentModel(rawModel)
	modelRev := cleanAttribution(rawRev)
	if modelRev != "" && isRawCLIModel(modelRev) {
		modelRev = ""
	}
	if model == "" && modelRev != "" {
		if derived, _ := normalizeAgentModel(modelRev); derived != "" {
			model = derived
		}
	}

	// Demote bogus model == harness placeholders (e.g. antigravity/antigravity
	// or google-antigravity/antigravity) and pure-harness model values.
	if model != "" {
		modelAsHarness, isKnownHarness := canonicalHarnessAliases[strings.ToLower(model)]
		switch {
		case harness != "" && (strings.EqualFold(model, harness) || (isKnownHarness && modelAsHarness == harness)):
			modelRaw = rawModel
			model = ""
		case harness == "" && isKnownHarness && pureHarnessPlaceholders[modelAsHarness]:
			harness = modelAsHarness
			modelRaw = rawModel
			model = ""
		}
	}
	if modelRev != "" && harness != "" {
		if revAsHarness, ok := canonicalHarnessAliases[strings.ToLower(modelRev)]; ok && revAsHarness == harness {
			modelRev = ""
		} else if strings.EqualFold(modelRev, harness) {
			modelRev = ""
		}
	}

	return normalizedScientist{
		Model:         model,
		ModelRevision: modelRev,
		Harness:       harness,
		Host:          host,
		RawHarness:    cliRaw,
		RawModel:      modelRaw,
	}
}

func scientistHeadersFromContext(ctx context.Context) (model, modelRev, harness, host, mcpClient string) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return "", "", "", "", ""
	}
	harness = firstAttribution(c.Header("X-Agent-Harness"), c.Header("X-Scientist-Harness"))
	model = firstAttribution(c.Header("X-Agent-Model"), c.Header("X-Scientist-Model"))
	modelRev = firstAttribution(c.Header("X-Agent-Model-Revision"), c.Header("X-Scientist-Model-Revision"))
	host = firstAttribution(c.Header("X-Scientist-Host"), c.Header("X-Agent-Host"))
	mcpClient = strings.TrimSpace(c.Header("X-MCP-Client"))
	return model, modelRev, harness, host, mcpClient
}

func appendRawHarnessNote(notes, rawHarness string) string {
	rawHarness = strings.TrimSpace(rawHarness)
	if rawHarness == "" {
		return notes
	}
	tag := "raw_agent_harness: " + rawHarness
	if strings.Contains(notes, tag) {
		return notes
	}
	if strings.TrimSpace(notes) == "" {
		return tag
	}
	return notes + "\n" + tag
}

func attachRawHarnessMeta(meta json.RawMessage, rawHarness string) json.RawMessage {
	rawHarness = strings.TrimSpace(rawHarness)
	if rawHarness == "" {
		return meta
	}
	obj := map[string]any{}
	if len(meta) > 0 {
		if err := json.Unmarshal(meta, &obj); err != nil {
			obj = map[string]any{}
		}
	}
	if _, exists := obj["raw_agent_harness"]; !exists {
		obj["raw_agent_harness"] = rawHarness
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return meta
	}
	return b
}

// applyRunScientist normalizes scientist/agent attribution on a Run write,
// merging request headers, body fields, scientist block, and Run.By, keeping
// agent_model/agent_harness and scientist.{harness,model,model_revision,host}
// bidirectionally synchronized, and preserving any bucketed raw CLI harness
// command in Notes.
func applyRunScientist(ctx context.Context, r *Run) {
	hm, hrev, hh, hhost, hmcp := scientistHeadersFromContext(ctx)
	norm := normalizeScientistAttribution(scientistInput{
		AgentModel:     r.AgentModel,
		AgentHarness:   r.AgentHarness,
		Scientist:      r.Scientist,
		By:             r.By,
		HeaderModel:    hm,
		HeaderModelRev: hrev,
		HeaderHarness:  hh,
		HeaderHost:     hhost,
	})
	r.AgentModel = norm.Model
	r.AgentHarness = norm.Harness
	r.Scientist = norm.block()
	if strings.TrimSpace(r.MCPClient) == "" && hmcp != "" {
		r.MCPClient = hmcp
	}
	if norm.RawHarness != "" {
		r.Notes = appendRawHarnessNote(r.Notes, norm.RawHarness)
	}
}

// applyExperimentScientist normalizes scientist/agent attribution on an
// Experiment ingest, synchronizing agent_model/agent_harness and scientist
// bidirectionally and preserving any bucketed raw CLI harness string in Meta.
func applyExperimentScientist(ctx context.Context, e *Experiment) {
	hm, hrev, hh, hhost, hmcp := scientistHeadersFromContext(ctx)
	norm := normalizeScientistAttribution(scientistInput{
		AgentModel:     e.AgentModel,
		AgentHarness:   e.AgentHarness,
		Scientist:      e.Scientist,
		HeaderModel:    hm,
		HeaderModelRev: hrev,
		HeaderHarness:  hh,
		HeaderHost:     hhost,
	})
	e.AgentModel = norm.Model
	e.AgentHarness = norm.Harness
	e.Scientist = norm.block()
	if strings.TrimSpace(e.MCPClient) == "" && hmcp != "" {
		e.MCPClient = hmcp
	}
	if norm.RawHarness != "" {
		e.Meta = attachRawHarnessMeta(e.Meta, norm.RawHarness)
	}
}

func resolveRunScientist(r Run) normalizedScientist {
	return normalizeScientistAttribution(scientistInput{
		AgentModel:   r.AgentModel,
		AgentHarness: r.AgentHarness,
		Scientist:    r.Scientist,
		By:           r.By,
	})
}

// ── Live Fleet Scientists Registry ────────────────────────────────────────────

var validScientistStatuses = map[string]bool{
	"active":  true,
	"running": true,
	"idle":    true,
	"busy":    true,
	"blocked": true,
	"offline": true,
}

var scientistLocks struct {
	mu   sync.Mutex
	orgs map[string]*sync.Mutex
}

func lockScientistOrg(org string) func() {
	scientistLocks.mu.Lock()
	if scientistLocks.orgs == nil {
		scientistLocks.orgs = map[string]*sync.Mutex{}
	}
	l := scientistLocks.orgs[org]
	if l == nil {
		l = &sync.Mutex{}
		scientistLocks.orgs[org] = l
	}
	scientistLocks.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// scientistHeartbeatRecord is the per-org persisted presence record for one
// live scientist agent instance identified by (host, agent_id).
type scientistHeartbeatRecord struct {
	Key           string `json:"key"`
	Org           string `json:"org"`
	Project       string `json:"project,omitempty"`
	Host          string `json:"host"`
	AgentID       string `json:"agent_id"`
	Harness       string `json:"harness,omitempty"`
	Model         string `json:"model,omitempty"`
	ModelRevision string `json:"model_revision,omitempty"`
	CWD           string `json:"cwd,omitempty"`
	Repo          string `json:"repo,omitempty"`
	StudyID       string `json:"study_id,omitempty"`
	ActiveJobID   string `json:"active_job_id,omitempty"`
	TaskSummary   string `json:"task_summary,omitempty"`
	Status        string `json:"status"`
	TTLSeconds    int    `json:"ttl_seconds"`
	FirstSeen     string `json:"first_seen,omitempty"`
	LastSeen      string `json:"last_seen"`
	ExpiresAt     string `json:"expires_at"`
	FiledBy       string `json:"filed_by,omitempty"`
}

func scientistRecordKey(host, agentID string) string {
	return "sci:" + hashJoin(strings.ToLower(strings.TrimSpace(host)), strings.ToLower(strings.TrimSpace(agentID)))
}

func (r scientistHeartbeatRecord) wire() LiveScientist {
	return LiveScientist{
		Host:          r.Host,
		AgentID:       r.AgentID,
		Harness:       r.Harness,
		Model:         r.Model,
		ModelRevision: r.ModelRevision,
		CWD:           r.CWD,
		Repo:          r.Repo,
		StudyID:       r.StudyID,
		ActiveJobID:   r.ActiveJobID,
		TaskSummary:   r.TaskSummary,
		Status:        r.Status,
		LastSeen:      r.LastSeen,
		ExpiresAt:     r.ExpiresAt,
		TTLSeconds:    r.TTLSeconds,
		Project:       r.Project,
		FiledBy:       r.FiledBy,
	}
}

// ScientistHeartbeatIn registers or refreshes one live scientist agent's
// presence across machines via POST /v1/research/scientists/heartbeat.
type ScientistHeartbeatIn struct {
	// Host is the machine hostname running this scientist agent (e.g. "dgx",
	// "ra", "isis", "evo"). Falls back to X-Scientist-Host header when omitted;
	// required.
	Host string `json:"host"`
	// AgentID uniquely identifies this scientist agent instance on Host (e.g.
	// session id, PID, or worker label). Required.
	AgentID string `json:"agent_id"`
	// Harness is the agent harness driving execution (e.g. "antigravity",
	// "claude-code", "codex", "hanzo-dev"). Normalized canonically on write;
	// falls back to X-Agent-Harness header when omitted.
	Harness string `json:"harness,omitempty"`
	// Model is the AI model powering this scientist agent (e.g.
	// "gemini-neon-high", "gpt-6", "claude-opus-5-5"). Normalized canonically
	// on write; falls back to X-Agent-Model header when omitted.
	Model string `json:"model,omitempty"`
	// ModelRevision is the specific dated or pinned model revision when distinct
	// from Model. Falls back to X-Agent-Model-Revision header when omitted.
	ModelRevision string `json:"model_revision,omitempty"`
	// CWD is the agent's current working directory on Host.
	CWD string `json:"cwd,omitempty"`
	// Repo is the git repository slug or remote the scientist is working in.
	Repo string `json:"repo,omitempty"`
	// StudyID is the Hanzo Research study id this scientist is advancing.
	StudyID string `json:"study_id,omitempty"`
	// ActiveJobID is the active gpu-jobs or dispatch job id currently owned or
	// awaited by this scientist.
	ActiveJobID string `json:"active_job_id,omitempty"`
	// TaskSummary is a concise human-readable summary of what the scientist is
	// doing right now.
	TaskSummary string `json:"task_summary,omitempty"`
	// Status is the scientist's current activity state: active (default),
	// running, idle, busy, blocked, or offline.
	Status string `json:"status,omitempty"`
	// TTLSeconds optionally overrides the heartbeat liveness window in seconds
	// (10 to 3600; default 300).
	TTLSeconds int `json:"ttl_seconds,omitempty"`
}

// LiveScientist is one scientist agent presence row returned by
// POST /v1/research/scientists/heartbeat and GET /v1/research/scientists/live.
type LiveScientist struct {
	// Host is the sanitized machine hostname where this scientist agent runs.
	Host string `json:"host"`
	// AgentID uniquely identifies this scientist agent instance on Host.
	AgentID string `json:"agent_id"`
	// Harness is the canonical lowercase agent harness identifier.
	Harness string `json:"harness,omitempty"`
	// Model is the canonical AI model identifier.
	Model string `json:"model,omitempty"`
	// ModelRevision is the specific dated or pinned model revision, when stated.
	ModelRevision string `json:"model_revision,omitempty"`
	// CWD is the agent's current working directory on Host.
	CWD string `json:"cwd,omitempty"`
	// Repo is the git repository slug or remote the scientist is working in.
	Repo string `json:"repo,omitempty"`
	// StudyID is the Hanzo Research study id this scientist is advancing.
	StudyID string `json:"study_id,omitempty"`
	// ActiveJobID is the active gpu-jobs or dispatch job id linked to this scientist.
	ActiveJobID string `json:"active_job_id,omitempty"`
	// TaskSummary is a concise summary of what this scientist is doing right now.
	TaskSummary string `json:"task_summary,omitempty"`
	// Status is the scientist's activity state (active, running, idle, busy,
	// blocked, or offline).
	Status string `json:"status"`
	// LastSeen is the server-stamped UTC RFC3339 timestamp of the last heartbeat.
	LastSeen string `json:"last_seen"`
	// ExpiresAt is the UTC RFC3339 timestamp when this heartbeat expires if not refreshed.
	ExpiresAt string `json:"expires_at"`
	// TTLSeconds is the heartbeat liveness window in seconds.
	TTLSeconds int `json:"ttl_seconds"`
	// Project is the project sub-scope under which this heartbeat was recorded.
	Project string `json:"project,omitempty"`
	// FiledBy is the validated IAM caller that submitted this heartbeat.
	FiledBy string `json:"filed_by,omitempty"`
}

// liveScientistsIn filters GET /v1/research/scientists/live.
type liveScientistsIn struct {
	// Project narrows scientists and recent runs to one project inside the org.
	// Empty returns the whole org.
	Project string `json:"project"`
	// Host narrows live scientists to one hostname (case-insensitive).
	Host string `json:"host"`
	// Harness narrows live scientists to one canonical harness identifier.
	Harness string `json:"harness"`
	// Model narrows live scientists to one canonical model identifier.
	Model string `json:"model"`
	// StudyID narrows live scientists, active jobs, and recent runs to one study id.
	StudyID string `json:"study_id"`
	// Status narrows live scientists to one status (active, running, idle, busy,
	// blocked, or offline).
	Status string `json:"status"`
	// IncludeStale includes expired or offline scientist heartbeats when true.
	IncludeStale bool `json:"include_stale"`
	// TTLSeconds optionally overrides the liveness window in seconds when
	// evaluating heartbeat freshness (0 uses each heartbeat's recorded TTL,
	// defaulting to 300 seconds).
	TTLSeconds int `json:"ttl_seconds"`
	// RecentLimit bounds how many recent runs appear in recent_runs (1 to 50;
	// default 10).
	RecentLimit int `json:"recent_limit"`
}

// LiveFleetWorker summarizes one linked BYO compute fleet worker from the org's
// fleet presence namespace.
type LiveFleetWorker struct {
	// ID is the fleet worker identifier (sanitized hostname).
	ID string `json:"id"`
	// Hostname is the hostname reported by the worker.
	Hostname string `json:"hostname"`
	// Status is "online" when the worker heartbeated within 90s, else "offline".
	Status string `json:"status"`
	// Busy is true when the worker reports a local GPU lock or high utilization.
	Busy bool `json:"busy"`
	// BusyReason explains why Busy is true, when set.
	BusyReason string `json:"busy_reason,omitempty"`
	// GPUs lists accelerator model names reported by this worker.
	GPUs []string `json:"gpus,omitempty"`
	// LastHeartbeat is the UTC RFC3339 timestamp of the worker's last fleet heartbeat.
	LastHeartbeat string `json:"last_heartbeat,omitempty"`
}

// LiveQueueJob summarizes one active (queued or running) job from the org's
// gpu-jobs workflow queue or managed science dispatch queue.
type LiveQueueJob struct {
	// ID is the job identifier (workflow activity id or dispatch id).
	ID string `json:"id"`
	// Source identifies which queue produced this job: "gpu-jobs" or "dispatch".
	Source string `json:"source"`
	// Type is the job handler or dispatch kind (e.g. "research.bench", "train", "bench").
	Type string `json:"type,omitempty"`
	// Status is the active lifecycle state: "queued" or "running".
	Status string `json:"status"`
	// Worker is the hostname or worker id currently claiming this job, if assigned.
	Worker string `json:"worker,omitempty"`
	// StudyID is the linked Hanzo Research study id, when set.
	StudyID string `json:"study_id,omitempty"`
	// ExperimentID is the linked experiment id, when set.
	ExperimentID string `json:"experiment_id,omitempty"`
	// ZooFamily is the canonical Zoo model family associated with this job (e.g. "zen6", "zen7", "zen8").
	ZooFamily string `json:"zoo_family,omitempty"`
	// Species is the canonical Zoo top-level AI species associated with this job (e.g. "zen").
	Species string `json:"species,omitempty"`
	// LineageID is the Zoo model lineage or specimen ancestry id associated with this job.
	LineageID string `json:"lineage_id,omitempty"`
	// CandidateID is the EvolutionCandidate sha256:<hex> id associated with this job, when set.
	CandidateID string `json:"candidate_id,omitempty"`
	// Model is the target model slug or variant associated with this job, when set.
	Model string `json:"model,omitempty"`
	// Label is a short human-readable label for the job, when set.
	Label string `json:"label,omitempty"`
	// Phase is the worker's latest reported execution phase (e.g. "gate", "train", "qat", "eval").
	Phase string `json:"phase,omitempty"`
	// ProgressPct is the worker's latest reported completion percentage in [0, 100].
	ProgressPct *float64 `json:"progress_pct,omitempty"`
	// Message is a short status note from the worker's latest heartbeat.
	Message string `json:"message,omitempty"`
	// StartedAt is the UTC RFC3339 timestamp when the job was queued or started.
	StartedAt string `json:"started_at,omitempty"`
}

// RecentRunBrief is a compact summary of one recent canonical run with
// normalized scientist attribution for the live fleet scientists snapshot.
type RecentRunBrief struct {
	// ID is the canonical run identifier.
	ID string `json:"id"`
	// Project is the project sub-scope the run belongs to.
	Project string `json:"project"`
	// Benchmark is the benchmark task measured by this run.
	Benchmark string `json:"benchmark"`
	// Study is the study id this run belongs to, when set.
	Study string `json:"study,omitempty"`
	// System is the system under test, when stated.
	System string `json:"system,omitempty"`
	// Completion is the derived completion state: complete, partial, inconsistent, or unknown.
	Completion string `json:"completion"`
	// When is the RFC3339 timestamp when the run started.
	When string `json:"when,omitempty"`
	// Ended is the RFC3339 timestamp when the run stopped.
	Ended string `json:"ended,omitempty"`
	// AgentModel is the normalized canonical AI model identifier, when attributed.
	AgentModel string `json:"agent_model,omitempty"`
	// AgentHarness is the normalized canonical agent harness identifier, when attributed.
	AgentHarness string `json:"agent_harness,omitempty"`
	// Scientist is the normalized structured scientist attribution block, when attributed.
	Scientist *Scientist `json:"scientist,omitempty"`
}

// LiveScientistsOut is the unified live view returned by
// GET /v1/research/scientists/live combining TTL-checked scientist heartbeats,
// live fleet workers, active queue jobs, and recent runs.
type LiveScientistsOut struct {
	// AsOf is the server UTC RFC3339 timestamp when this snapshot was assembled.
	AsOf string `json:"as_of"`
	// DefaultTTLSeconds is the default scientist heartbeat TTL window in seconds (300).
	DefaultTTLSeconds int `json:"default_ttl_seconds"`
	// Scientists are the active (within TTL) scientist agents across machines,
	// ordered by last_seen descending.
	Scientists []LiveScientist `json:"scientists"`
	// TotalScientists is len(scientists).
	TotalScientists int `json:"total_scientists"`
	// FleetWorkers are the org's linked BYO compute fleet workers.
	FleetWorkers []LiveFleetWorker `json:"fleet_workers"`
	// OnlineWorkers is the count of FleetWorkers currently online.
	OnlineWorkers int `json:"online_workers"`
	// ActiveJobs are currently queued or running gpu-jobs and managed dispatch jobs.
	ActiveJobs []LiveQueueJob `json:"active_jobs"`
	// TotalActiveJobs is len(active_jobs).
	TotalActiveJobs int `json:"total_active_jobs"`
	// RecentRuns are the newest canonical runs in the scope with normalized
	// scientist attribution.
	RecentRuns []RecentRunBrief `json:"recent_runs"`
}

func scientistRoutes(app cloud.Router, o ops) {
	g := app.Group("/v1/research")
	g.Post("/scientists/heartbeat", o.postScientistHeartbeat)
	g.Get("/scientists/live", o.getLiveScientists)
}

// HeartbeatResearchScientist registers or refreshes a live scientist agent's
// TTL-backed presence record across machines (host, agent_id, canonical harness,
// canonical model, model_revision, cwd, repo, study_id, active_job_id,
// task_summary, status). Heartbeats default to a 5-minute TTL and are scoped to
// the caller's validated organization.
//
// Example: {"host": "dgx", "agent_id": "ag-dgx-1", "harness": "antigravity", "model": "gemini-neon-high", "study_id": "zen7-qual", "task_summary": "evaluating gpqa holdout", "status": "running"}
func (o ops) postScientistHeartbeat(ctx context.Context, in *ScientistHeartbeatIn) (*LiveScientist, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	hm, hrev, hh, hhost, _ := scientistHeadersFromContext(ctx)
	host := normalizeHost(firstAttribution(in.Host, hhost))
	if host == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "host is required")
	}
	agentID := strings.TrimSpace(in.AgentID)
	if agentID == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "agent_id is required")
	}
	if len(agentID) > 128 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "agent_id must be at most 128 characters")
	}
	status := strings.ToLower(strings.TrimSpace(in.Status))
	if status == "" {
		status = "active"
	}
	if !validScientistStatuses[status] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"status must be active, running, idle, busy, blocked, or offline")
	}
	ttl := in.TTLSeconds
	if ttl == 0 {
		ttl = defaultScientistTTLSeconds
	}
	if ttl < minScientistTTLSeconds || ttl > maxScientistTTLSeconds {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"ttl_seconds must be between %d and %d", minScientistTTLSeconds, maxScientistTTLSeconds)
	}

	norm := normalizeScientistAttribution(scientistInput{
		AgentModel:     in.Model,
		AgentHarness:   in.Harness,
		Scientist:      &Scientist{ModelRevision: in.ModelRevision, Host: host},
		HeaderModel:    hm,
		HeaderModelRev: hrev,
		HeaderHarness:  hh,
		HeaderHost:     hhost,
	})

	now := scientistClock().UTC()
	exp := now.Add(time.Duration(ttl) * time.Second)
	recKey := scientistRecordKey(host, agentID)

	unlock := lockScientistOrg(org)
	defer unlock()

	firstSeen := now.Format(time.RFC3339)
	if prev, ok, err := st.getScientistHeartbeat(ctx, recKey); err == nil && ok && prev.FirstSeen != "" {
		firstSeen = prev.FirstSeen
	}

	rec := scientistHeartbeatRecord{
		Key:           recKey,
		Org:           org,
		Project:       project(ctx),
		Host:          host,
		AgentID:       agentID,
		Harness:       norm.Harness,
		Model:         norm.Model,
		ModelRevision: norm.ModelRevision,
		CWD:           strings.TrimSpace(in.CWD),
		Repo:          strings.TrimSpace(in.Repo),
		StudyID:       strings.TrimSpace(in.StudyID),
		ActiveJobID:   strings.TrimSpace(in.ActiveJobID),
		TaskSummary:   strings.TrimSpace(in.TaskSummary),
		Status:        status,
		TTLSeconds:    ttl,
		FirstSeen:     firstSeen,
		LastSeen:      now.Format(time.RFC3339),
		ExpiresAt:     exp.Format(time.RFC3339),
		FiledBy:       by(ctx),
	}
	if err := holdable(rec); err != nil {
		return nil, err
	}
	if err := st.putScientistHeartbeat(ctx, rec); err != nil {
		o.s.Log.Error("research scientist heartbeat persist failed", "org", org, "host", host, "agent_id", agentID, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "scientist heartbeat persist failed")
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	out := rec.wire()
	return &out, nil
}

// ListLiveResearchScientists returns the live fleet-wide scientist snapshot for
// the caller's organization: TTL-fresh scientist agent heartbeats across
// machines combined with live BYO fleet workers, active gpu-jobs and managed
// dispatch jobs, and the newest canonical runs with normalized scientist
// attribution.
func (o ops) getLiveScientists(ctx context.Context, in *liveScientistsIn) (*LiveScientistsOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if in.TTLSeconds < 0 || in.TTLSeconds > maxScientistTTLSeconds {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"ttl_seconds must be 0 or between 1 and %d", maxScientistTTLSeconds)
	}
	recentLimit := in.RecentLimit
	if recentLimit < 0 || recentLimit > maxRecentRunsLimit {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"recent_limit must be 1 to %d", maxRecentRunsLimit)
	}
	if recentLimit == 0 {
		recentLimit = defaultRecentRunsLimit
	}
	wantStatus := strings.ToLower(strings.TrimSpace(in.Status))
	if wantStatus != "" && !validScientistStatuses[wantStatus] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"status must be active, running, idle, busy, blocked, or offline")
	}
	wantHost := normalizeHost(in.Host)
	wantHarness, _ := normalizeAgentHarness(in.Harness)
	wantModel, _ := normalizeAgentModel(in.Model)
	wantStudy := strings.TrimSpace(in.StudyID)
	wantProject := strings.TrimSpace(in.Project)

	now := scientistClock().UTC()
	recs, err := loadAll[scientistHeartbeatRecord](ctx, st, kindScientistHeartbeat)
	if err != nil {
		o.s.Log.Error("research live scientists read failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "live scientists read failed")
	}

	scientists := make([]LiveScientist, 0, len(recs))
	for _, r := range recs {
		if wantProject != "" && r.Project != wantProject {
			continue
		}
		if wantHost != "" && !strings.EqualFold(r.Host, wantHost) {
			continue
		}
		if wantHarness != "" && !strings.EqualFold(r.Harness, wantHarness) {
			continue
		}
		if wantModel != "" && !strings.EqualFold(r.Model, wantModel) {
			continue
		}
		if wantStudy != "" && r.StudyID != wantStudy {
			continue
		}
		if wantStatus != "" && !strings.EqualFold(r.Status, wantStatus) {
			continue
		}
		if !in.IncludeStale && !scientistIsLive(r, now, in.TTLSeconds) {
			continue
		}
		scientists = append(scientists, r.wire())
	}
	sort.Slice(scientists, func(i, j int) bool {
		ti, _ := time.Parse(time.RFC3339Nano, scientists[i].LastSeen)
		tj, _ := time.Parse(time.RFC3339Nano, scientists[j].LastSeen)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		if scientists[i].Host != scientists[j].Host {
			return scientists[i].Host < scientists[j].Host
		}
		return scientists[i].AgentID < scientists[j].AgentID
	})

	workers, wfJobs := liveFleetFetcher(ctx, org, now)
	if workers == nil {
		workers = []LiveFleetWorker{}
	}
	onlineWorkers := 0
	for _, w := range workers {
		if w.Status == "online" {
			onlineWorkers++
		}
	}

	activeJobs := make([]LiveQueueJob, 0, len(wfJobs))
	for _, j := range wfJobs {
		if wantStudy != "" && j.StudyID != wantStudy {
			continue
		}
		activeJobs = append(activeJobs, j)
	}
	if dispatches, err := loadAll[dispatchRecord](ctx, st, kindDispatch); err == nil {
		for _, d := range dispatches {
			if d.Status != "queued" && d.Status != "running" {
				continue
			}
			if wantProject != "" && d.Project != wantProject {
				continue
			}
			if wantStudy != "" && d.StudyID != wantStudy {
				continue
			}
			started := ""
			if d.CreatedAt > 0 {
				started = time.Unix(d.CreatedAt, 0).UTC().Format(time.RFC3339)
			}
			activeJobs = append(activeJobs, LiveQueueJob{
				ID:           d.ID,
				Source:       "dispatch",
				Type:         d.Kind,
				Status:       d.Status,
				Worker:       d.WorkerID,
				StudyID:      d.StudyID,
				ExperimentID: d.ExperimentID,
				ZooFamily:    d.ZooFamily,
				Species:      d.Species,
				LineageID:    d.LineageID,
				StartedAt:    started,
			})
		}
	}
	sort.Slice(activeJobs, func(i, j int) bool {
		if activeJobs[i].Status != activeJobs[j].Status {
			return activeJobs[i].Status == "running"
		}
		if activeJobs[i].StartedAt != activeJobs[j].StartedAt {
			return activeJobs[i].StartedAt > activeJobs[j].StartedAt
		}
		return activeJobs[i].ID < activeJobs[j].ID
	})

	rs, err := st.runs(ctx, runFilter{Project: wantProject, Study: wantStudy})
	if err != nil {
		o.s.Log.Error("research live scientists recent runs failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "live scientists recent runs failed")
	}
	if len(rs) > recentLimit {
		rs = rs[:recentLimit]
	}
	recent := make([]RecentRunBrief, 0, len(rs))
	for _, r := range rs {
		norm := resolveRunScientist(r)
		recent = append(recent, RecentRunBrief{
			ID:           r.ID,
			Project:      r.Project,
			Benchmark:    r.Benchmark,
			Study:        r.Study,
			System:       r.System,
			Completion:   r.Completion,
			When:         r.When,
			Ended:        r.Ended,
			AgentModel:   norm.Model,
			AgentHarness: norm.Harness,
			Scientist:    norm.block(),
		})
	}

	return &LiveScientistsOut{
		AsOf:              now.Format(time.RFC3339),
		DefaultTTLSeconds: defaultScientistTTLSeconds,
		Scientists:        scientists,
		TotalScientists:   len(scientists),
		FleetWorkers:      workers,
		OnlineWorkers:     onlineWorkers,
		ActiveJobs:        activeJobs,
		TotalActiveJobs:   len(activeJobs),
		RecentRuns:        recent,
	}, nil
}

func scientistIsLive(r scientistHeartbeatRecord, now time.Time, ttlOverride int) bool {
	if strings.EqualFold(r.Status, "offline") {
		return false
	}
	lastSeen, err := time.Parse(time.RFC3339Nano, r.LastSeen)
	if err != nil {
		return false
	}
	if ttlOverride > 0 {
		return now.Sub(lastSeen.UTC()) < time.Duration(ttlOverride)*time.Second
	}
	if r.ExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339Nano, r.ExpiresAt); err == nil {
			return now.Before(exp.UTC())
		}
	}
	ttl := r.TTLSeconds
	if ttl <= 0 {
		ttl = defaultScientistTTLSeconds
	}
	return now.Sub(lastSeen.UTC()) < time.Duration(ttl)*time.Second
}

func (s *store) getScientistHeartbeat(ctx context.Context, key string) (scientistHeartbeatRecord, bool, error) {
	var rec scientistHeartbeatRecord
	k := s.db.NewKey(kindScientistHeartbeat, key, 0, nil)
	if err := s.db.Get(ctx, k, &rec); err != nil {
		if errors.Is(err, ormdb.ErrNoSuchEntity) {
			return scientistHeartbeatRecord{}, false, nil
		}
		return scientistHeartbeatRecord{}, false, err
	}
	return rec, true, nil
}

func (s *store) putScientistHeartbeat(ctx context.Context, rec scientistHeartbeatRecord) error {
	k := s.db.NewKey(kindScientistHeartbeat, rec.Key, 0, nil)
	_, err := s.db.Put(ctx, k, &rec)
	return err
}

// ── Fail-soft workflow fleet + gpu-jobs reader ────────────────────────────────

type wfActivityRow struct {
	Execution struct {
		WorkflowID string `json:"workflowId"`
	} `json:"execution"`
	Type struct {
		Name string `json:"name"`
	} `json:"type"`
	Status               string          `json:"status"`
	Identity             string          `json:"identity"`
	StartTime            string          `json:"startTime"`
	LastHeartbeatTime    string          `json:"lastHeartbeatTime"`
	Input                json.RawMessage `json:"input"`
	LastHeartbeatDetails json.RawMessage `json:"lastHeartbeatDetails,omitempty"`
	HeartbeatDetails     json.RawMessage `json:"heartbeatDetails,omitempty"`
	Details              json.RawMessage `json:"details,omitempty"`
}

func researchAsCaller(ctx context.Context, org string) context.Context {
	if c, ok := cloud.Request(ctx); ok {
		return cloud.As(c, org)
	}
	return cloud.For(ctx, org)
}

func listWorkflowNamespace(ctx context.Context, org, ns string) []wfActivityRow {
	var out []wfActivityRow
	cursor := ""
	seen := map[string]bool{}
	for range liveFleetMaxPages {
		page, err := workflow.WorkflowActivities(researchAsCaller(ctx, org),
			&client.ActivitiesIn{Namespace: ns, Cursor: cursor, Size: liveFleetPageSize})
		if err != nil || page == nil {
			return out
		}
		var rows []wfActivityRow
		if err := json.Unmarshal(page.Rows, &rows); err != nil {
			return out
		}
		out = append(out, rows...)
		if page.Next == "" || len(rows) == 0 || seen[page.Next] {
			break
		}
		seen[page.Next] = true
		cursor = page.Next
	}
	return out
}

func fetchLiveFleetFromWorkflow(ctx context.Context, org string, now time.Time) ([]LiveFleetWorker, []LiveQueueJob) {
	fctx, cancel := context.WithTimeout(ctx, liveFleetTimeout)
	defer cancel()

	// 1. Live BYO fleet workers from the "fleet" presence namespace.
	fleetRows := listWorkflowNamespace(fctx, org, liveFleetNS)
	workers := make([]LiveFleetWorker, 0, len(fleetRows))
	for _, a := range fleetRows {
		switch a.Status {
		case "ACTIVITY_TASK_STATE_COMPLETED", "ACTIVITY_TASK_STATE_FAILED", "ACTIVITY_TASK_STATE_CANCELED":
			continue
		}
		var reg struct {
			Hostname   string `json:"hostname"`
			Busy       bool   `json:"busy"`
			BusyReason string `json:"busyReason"`
			GPUs       []struct {
				Name string `json:"name"`
			} `json:"gpus"`
		}
		if len(a.Input) > 0 {
			_ = json.Unmarshal(a.Input, &reg)
		}
		busy := reg.Busy
		busyReason := strings.TrimSpace(reg.BusyReason)
		for _, raw := range []json.RawMessage{a.LastHeartbeatDetails, a.HeartbeatDetails, a.Details} {
			if len(raw) == 0 {
				continue
			}
			var hb struct {
				Busy       *bool  `json:"busy"`
				BusyReason string `json:"busyReason"`
			}
			if json.Unmarshal(raw, &hb) == nil && hb.Busy != nil {
				busy = *hb.Busy
				if busy {
					busyReason = cmp.Or(strings.TrimSpace(hb.BusyReason), busyReason)
				} else {
					busyReason = ""
				}
				break
			}
		}
		if !busy {
			busyReason = ""
		}
		gpus := make([]string, 0, len(reg.GPUs))
		for _, g := range reg.GPUs {
			if n := strings.TrimSpace(g.Name); n != "" {
				gpus = append(gpus, n)
			}
		}
		status := "offline"
		if a.LastHeartbeatTime != "" {
			if t, err := time.Parse(time.RFC3339, a.LastHeartbeatTime); err == nil && now.Sub(t.UTC()) <= liveWorkerWindow {
				status = "online"
			}
		}
		workers = append(workers, LiveFleetWorker{
			ID:            a.Execution.WorkflowID,
			Hostname:      cmp.Or(strings.TrimSpace(reg.Hostname), a.Execution.WorkflowID),
			Status:        status,
			Busy:          busy,
			BusyReason:    busyReason,
			GPUs:          gpus,
			LastHeartbeat: a.LastHeartbeatTime,
		})
	}
	sort.Slice(workers, func(i, j int) bool {
		if workers[i].Status != workers[j].Status {
			return workers[i].Status == "online"
		}
		return workers[i].ID < workers[j].ID
	})

	// 2. Active jobs from canonical "gpu" and rolling-upgrade "gpu-jobs" namespaces.
	seenJobs := map[string]bool{}
	var jobs []LiveQueueJob
	for _, ns := range []string{liveGPUCanonicalNS, liveGPULegacyNS} {
		for _, a := range listWorkflowNamespace(fctx, org, ns) {
			id := a.Execution.WorkflowID
			if id == "" || seenJobs[id] {
				continue
			}
			var st string
			switch a.Status {
			case "ACTIVITY_TASK_STATE_SCHEDULED", "SCHEDULED", "queued":
				st = "queued"
			case "ACTIVITY_TASK_STATE_STARTED", "STARTED", "running":
				st = "running"
			default:
				continue
			}
			seenJobs[id] = true
			var input struct {
				StudyID      string `json:"study_id"`
				ExperimentID string `json:"experiment_id"`
				ZooFamily    string `json:"zoo_family"`
				Family       string `json:"family"`
				Species      string `json:"species"`
				LineageID    string `json:"lineage_id"`
				CandidateID  string `json:"candidate_id"`
				Candidate    string `json:"candidate"`
				Model        string `json:"model"`
				ModelSlug    string `json:"model_slug"`
				Label        string `json:"label"`
				Name         string `json:"name"`
			}
			if len(a.Input) > 0 {
				_ = json.Unmarshal(a.Input, &input)
			}
			var phase, message string
			var progressPct *float64
			for _, raw := range []json.RawMessage{a.LastHeartbeatDetails, a.HeartbeatDetails, a.Details} {
				if len(raw) == 0 {
					continue
				}
				var hb struct {
					Phase      string   `json:"phase"`
					Message    string   `json:"message"`
					Pct        *float64 `json:"pct"`
					Step       int64    `json:"step"`
					TotalSteps int64    `json:"total_steps"`
				}
				if json.Unmarshal(raw, &hb) == nil {
					if phase == "" {
						phase = strings.TrimSpace(hb.Phase)
					}
					if message == "" {
						message = strings.TrimSpace(hb.Message)
					}
					if progressPct == nil {
						if hb.Pct != nil {
							v := *hb.Pct
							progressPct = &v
						} else if hb.TotalSteps > 0 {
							v := float64(hb.Step) * 100.0 / float64(hb.TotalSteps)
							progressPct = &v
						}
					}
				}
			}
			jobs = append(jobs, LiveQueueJob{
				ID:           id,
				Source:       "gpu-jobs",
				Type:         a.Type.Name,
				Status:       st,
				Worker:       strings.TrimSpace(a.Identity),
				StudyID:      strings.TrimSpace(input.StudyID),
				ExperimentID: strings.TrimSpace(input.ExperimentID),
				ZooFamily:    strings.ToLower(strings.TrimSpace(cmp.Or(input.ZooFamily, input.Family))),
				Species:      strings.ToLower(strings.TrimSpace(input.Species)),
				LineageID:    strings.TrimSpace(input.LineageID),
				CandidateID:  strings.TrimSpace(cmp.Or(input.CandidateID, input.Candidate)),
				Model:        strings.TrimSpace(cmp.Or(input.Model, input.ModelSlug)),
				Label:        strings.TrimSpace(cmp.Or(input.Label, input.Name)),
				Phase:        phase,
				ProgressPct:  progressPct,
				Message:      message,
				StartedAt:    a.StartTime,
			})
		}
	}
	return workers, jobs
}
