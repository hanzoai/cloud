package zoo

// fleet.go — Authenticated Autonomous Science Fleet & Agent Attribution Plane.
//
// Strictly Bearer-authenticated (NEVER spec.Open; 401 unauthenticated, 403 cross-org).
// Persists org-scoped heartbeats in zoo_agent_heartbeats via OrgStore, computes
// active/stale/expired status lazily, emits structured alerts, and broadcasts
// internal-only agent_heartbeat SSE events.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	defaultHeartbeatTTLSeconds = 300
	maxHeartbeatTTLSeconds     = 3600
)

var (
	validAgentHarnesses    = map[string]bool{"antigravity": true, "claude": true, "codex": true, "hanzo-agent": true, "custom": true}
	validGPUBackends       = map[string]bool{"metal": true, "cuda": true, "rocm": true, "vulkan": true, "cpu": true}
	validAgentPhases       = map[string]bool{"train": true, "distill": true, "quantize": true, "gate": true, "bench": true, "audit": true, "eval": true, "idle": true, "blocked": true}
	validHeartbeatStatuses = map[string]bool{"active": true, "stale": true, "expired": true, "completed": true, "failed": true}
)

// AgentHeartbeat records one autonomous agent session's live attribution,
// target model, hardware class, phase progress, and lease TTL health.
type AgentHeartbeat struct {
	AgentID         string `json:"agent_id"`
	SessionName     string `json:"session_name,omitempty"`
	AgentHarness    string `json:"agent_harness,omitempty"` // antigravity | claude | codex | hanzo-agent | custom
	AgentLLM        string `json:"agent_llm,omitempty"`
	MachineID       string `json:"machine_id,omitempty"`
	HardwareClass   string `json:"hardware_class,omitempty"`
	GPUBackend      string `json:"gpu_backend,omitempty"` // metal | cuda | rocm | vulkan | cpu
	TargetModel     string `json:"target_model,omitempty"`
	StudyID         string `json:"study_id,omitempty"`
	Phase           string `json:"phase,omitempty"` // train | distill | quantize | gate | bench | audit | eval | idle | blocked
	StepCurrent     int    `json:"step_current,omitempty"`
	StepTotal       int    `json:"step_total,omitempty"`
	LastMetric      string `json:"last_metric,omitempty"`
	JobID           string `json:"job_id,omitempty"`
	ETA             string `json:"eta,omitempty"`
	TTLSeconds      int    `json:"ttl_seconds"`
	Status          string `json:"status"` // active | stale | expired | completed | failed
	Actor           string `json:"actor,omitempty"`
	LastHeartbeatAt string `json:"last_heartbeat_at"`
	UpdatedAt       string `json:"updated_at"`
}

// AgentHeartbeatIn is the request payload for POST /v1/zoo/agents/heartbeat.
type AgentHeartbeatIn struct {
	Org string `json:"org,omitempty"`
	AgentHeartbeat
}

// AgentHeartbeatOut is returned by POST /v1/zoo/agents/heartbeat.
type AgentHeartbeatOut struct {
	Visibility string         `json:"visibility"`
	Agent      AgentHeartbeat `json:"agent"`
}

// AgentDeleteIn addresses one agent session for DELETE /v1/zoo/agents/:agent_id.
type AgentDeleteIn struct {
	AgentID string `json:"agent_id" path:"agent_id"`
	Org     string `json:"org,omitempty"`
}

// AgentDeleteOut is returned by DELETE /v1/zoo/agents/:agent_id.
type AgentDeleteOut struct {
	Deleted bool   `json:"deleted"`
	AgentID string `json:"agent_id"`
	Status  string `json:"status"`
}

// FleetIn filters GET /v1/zoo/fleet.
type FleetIn struct {
	Org         string `json:"org,omitempty"`
	Status      string `json:"status,omitempty"`
	TargetModel string `json:"target_model,omitempty"`
	MachineID   string `json:"machine_id,omitempty"`
	Phase       string `json:"phase,omitempty"`
}

// FleetSummary aggregates live autonomous fleet health counts.
type FleetSummary struct {
	ActiveAgents int `json:"active_agents"`
	StaleAgents  int `json:"stale_agents"`
	IdleMachines int `json:"idle_machines"`
	ActiveModels int `json:"active_models"`
	AlertsCount  int `json:"alerts_count"`
}

// FleetAlert reports a live coordination or liveness anomaly in the fleet.
type FleetAlert struct {
	Kind        string   `json:"kind"`     // stale_heartbeat | expired_lease | duplicate_model_claim
	Severity    string   `json:"severity"` // warning | critical
	AgentID     string   `json:"agent_id,omitempty"`
	AgentIDs    []string `json:"agent_ids,omitempty"`
	TargetModel string   `json:"target_model,omitempty"`
	MachineID   string   `json:"machine_id,omitempty"`
	Message     string   `json:"message"`
}

// FleetOut is returned by GET /v1/zoo/fleet.
type FleetOut struct {
	GeneratedAt string            `json:"generated_at"`
	Org         string            `json:"org"`
	Visibility  string            `json:"visibility"`
	Summary     FleetSummary      `json:"summary"`
	Agents      []AgentHeartbeat  `json:"agents"`
	Alerts      []FleetAlert      `json:"alerts"`
	Leases      []GenerationLease `json:"leases,omitempty"`
}

// requireFleetAuth enforces strict Bearer auth (401 unauthenticated, 403 cross-org).
func requireFleetAuth(ctx context.Context, requestedOrg string) (org, actor string, err error) {
	isSuper := principal.SuperFrom(ctx)
	if !principal.ValidatedFrom(ctx) && !isSuper {
		return "", "", zip.ErrUnauthorized("authentication required to access autonomous fleet")
	}
	callerOrg, hasOrg := principal.OrgFrom(ctx)
	callerOrg = strings.TrimSpace(callerOrg)
	if !isSuper && (!hasOrg || callerOrg == "") {
		return "", "", zip.ErrForbidden("validated organization membership or SuperAdmin required")
	}
	reqOrg := strings.TrimSpace(requestedOrg)
	if !isSuper && reqOrg != "" && !strings.EqualFold(reqOrg, callerOrg) {
		return "", "", zip.ErrForbidden("cannot access fleet data for another organization")
	}
	org = firstNonBlank(reqOrg, callerOrg, defaultPublicOrg())
	if subj, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(subj) != "" {
		actor = strings.TrimSpace(subj)
	} else if u := strings.TrimSpace(zip.CallerOf(ctx).User); u != "" {
		actor = u
	} else if isSuper {
		actor = "admin"
	} else {
		actor = org
	}
	return org, actor, nil
}

func clampHeartbeatTTL(sec int) int {
	if sec <= 0 {
		return defaultHeartbeatTTLSeconds
	}
	return min(sec, maxHeartbeatTTLSeconds)
}

func computeHeartbeatStatus(hb AgentHeartbeat, now time.Time) string {
	if s := strings.ToLower(strings.TrimSpace(hb.Status)); s == "completed" || s == "failed" {
		return s
	}
	ttl := time.Duration(clampHeartbeatTTL(hb.TTLSeconds)) * time.Second
	ts, err := time.Parse(time.RFC3339Nano, hb.LastHeartbeatAt)
	if err != nil {
		if ts, err = time.Parse(time.RFC3339, hb.LastHeartbeatAt); err != nil {
			return "expired"
		}
	}
	if age := now.Sub(ts); age <= ttl {
		return "active"
	} else if age <= 2*ttl {
		return "stale"
	}
	return "expired"
}

func leaseExpiredLazily(l GenerationLease) bool {
	if l.Active || l.Holder == "" || l.ExpiresAt == "" {
		return false
	}
	exp, err1 := time.Parse(time.RFC3339, l.ExpiresAt)
	ren, err2 := time.Parse(time.RFC3339Nano, l.RenewedAt)
	if err2 != nil {
		ren, err2 = time.Parse(time.RFC3339, l.RenewedAt)
	}
	return err1 != nil || err2 != nil || exp.Sub(ren) >= 5*time.Second
}

func inferModelFamily(targetModel string) string {
	low := strings.ToLower(strings.TrimSpace(targetModel))
	for _, p := range []string{"zen", "kai", "enso", "sekai", "jin", "satori", "zoo", "search", "guard"} {
		if strings.HasPrefix(low, p) {
			return p
		}
	}
	return ""
}

// ── HTTP Handlers ────────────────────────────────────────────────────────────

// postAgentHeartbeat upserts an autonomous agent heartbeat into OrgStore and
// broadcasts an internal-only agent_heartbeat SSE event.
func (o ops) postAgentHeartbeat(ctx context.Context, in *AgentHeartbeatIn) (*AgentHeartbeatOut, error) {
	if in == nil {
		return nil, zip.ErrBadRequest("heartbeat payload is required")
	}
	org, actor, err := requireFleetAuth(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	agentID := strings.TrimSpace(in.AgentID)
	if agentID == "" {
		return nil, zip.ErrBadRequest("agent_id is required")
	}
	targetModel := strings.TrimSpace(in.TargetModel)
	phase := strings.ToLower(strings.TrimSpace(in.Phase))
	if targetModel == "" && phase == "" {
		return nil, zip.ErrBadRequest("target_model or phase is required")
	}
	harness := strings.ToLower(strings.TrimSpace(in.AgentHarness))
	if harness != "" && !validAgentHarnesses[harness] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid agent_harness %q", in.AgentHarness)
	}
	backend := strings.ToLower(strings.TrimSpace(in.GPUBackend))
	if backend != "" && !validGPUBackends[backend] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid gpu_backend %q", in.GPUBackend)
	}
	if phase != "" && !validAgentPhases[phase] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid phase %q", in.Phase)
	}
	if in.StepCurrent < 0 || in.StepTotal < 0 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "step_current and step_total must be non-negative")
	}
	status := strings.ToLower(strings.TrimSpace(in.Status))
	if status == "" {
		status = "active"
	}
	if !validHeartbeatStatuses[status] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid status %q", in.Status)
	}

	nowStr := o.s.State.store.nowUTC().Format(time.RFC3339Nano)
	hb := AgentHeartbeat{
		AgentID: agentID, SessionName: strings.TrimSpace(in.SessionName), AgentHarness: harness,
		AgentLLM: strings.TrimSpace(in.AgentLLM), MachineID: strings.TrimSpace(in.MachineID),
		HardwareClass: strings.TrimSpace(in.HardwareClass), GPUBackend: backend,
		TargetModel: targetModel, StudyID: strings.TrimSpace(in.StudyID), Phase: phase,
		StepCurrent: in.StepCurrent, StepTotal: in.StepTotal, LastMetric: strings.TrimSpace(in.LastMetric),
		JobID: strings.TrimSpace(in.JobID), ETA: strings.TrimSpace(in.ETA),
		TTLSeconds: clampHeartbeatTTL(in.TTLSeconds), Status: status, Actor: actor,
		LastHeartbeatAt: nowStr, UpdatedAt: nowStr,
	}
	if err := o.s.State.store.upsertHeartbeat(ctx, org, hb); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "persist agent heartbeat: %v", err)
	}
	o.publishFleetEvent(org, hb, false)
	return &AgentHeartbeatOut{Visibility: "private_included", Agent: hb}, nil
}

// deleteAgentHeartbeat cleanly deregisters an autonomous agent session and
// broadcasts an internal-only agent_heartbeat completion frame.
func (o ops) deleteAgentHeartbeat(ctx context.Context, in *AgentDeleteIn) (*AgentDeleteOut, error) {
	if in == nil || strings.TrimSpace(in.AgentID) == "" {
		return nil, zip.ErrBadRequest("agent_id is required")
	}
	org, _, err := requireFleetAuth(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	agentID := strings.TrimSpace(in.AgentID)
	if decoded, derr := url.PathUnescape(agentID); derr == nil && strings.TrimSpace(decoded) != "" {
		agentID = strings.TrimSpace(decoded)
	}
	deleted, prev, err := o.s.State.store.deleteHeartbeat(ctx, org, agentID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "delete agent heartbeat: %v", err)
	}
	if !deleted {
		return nil, zip.ErrNotFound("agent session not found")
	}
	prev.Status = "completed"
	prev.UpdatedAt = o.s.State.store.nowUTC().Format(time.RFC3339Nano)
	o.publishFleetEvent(org, prev, true)
	return &AgentDeleteOut{Deleted: true, AgentID: agentID, Status: "completed"}, nil
}

// getFleet returns the authenticated Autonomous Science Fleet summary, live
// agent attribution table, correlated active leases, and structured alerts.
func (o ops) getFleet(ctx context.Context, in *FleetIn) (*FleetOut, error) {
	if in == nil {
		in = &FleetIn{}
	}
	org, _, err := requireFleetAuth(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	now := o.s.State.store.nowUTC()
	rows, err := o.s.State.store.listHeartbeats(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list agent heartbeats: %v", err)
	}
	allLeases, _ := o.s.State.store.listLeases(ctx, org)

	agents, alerts := make([]AgentHeartbeat, 0, len(rows)), make([]FleetAlert, 0)
	activeModels, machinesSeen, busyMachines := map[string]bool{}, map[string]bool{}, map[string]bool{}
	modelClaimants := map[string][]AgentHeartbeat{}
	var summary FleetSummary
	var activeLeasesOut []GenerationLease
	statusF, modelF := strings.ToLower(strings.TrimSpace(in.Status)), strings.ToLower(strings.TrimSpace(in.TargetModel))
	machineF, phaseF := strings.ToLower(strings.TrimSpace(in.MachineID)), strings.ToLower(strings.TrimSpace(in.Phase))

	for _, hb := range rows {
		hb.Status = computeHeartbeatStatus(hb, now)
		if m := strings.ToLower(strings.TrimSpace(hb.MachineID)); m != "" {
			machinesSeen[m] = true
			if hb.Status == "active" && hb.Phase != "idle" {
				busyMachines[m] = true
			}
		}
		switch hb.Status {
		case "active":
			summary.ActiveAgents++
			if tm := strings.ToLower(strings.TrimSpace(hb.TargetModel)); tm != "" {
				activeModels[tm] = true
				if hb.Phase != "idle" {
					modelClaimants[tm] = append(modelClaimants[tm], hb)
				}
			}
		case "stale":
			summary.StaleAgents++
			alerts = append(alerts, FleetAlert{Kind: "stale_heartbeat", Severity: "warning", AgentID: hb.AgentID, TargetModel: hb.TargetModel, MachineID: hb.MachineID, Message: fmt.Sprintf("agent %s heartbeat is stale (>%ds TTL)", hb.AgentID, hb.TTLSeconds)})
		case "expired":
			alerts = append(alerts, FleetAlert{Kind: "expired_lease", Severity: "critical", AgentID: hb.AgentID, TargetModel: hb.TargetModel, MachineID: hb.MachineID, Message: fmt.Sprintf("agent %s heartbeat lease expired (>%ds)", hb.AgentID, 2*hb.TTLSeconds)})
		}
		if (statusF != "" && hb.Status != statusF) || (modelF != "" && !strings.EqualFold(hb.TargetModel, modelF)) ||
			(machineF != "" && !strings.EqualFold(hb.MachineID, machineF)) || (phaseF != "" && !strings.EqualFold(hb.Phase, phaseF)) {
			continue
		}
		agents = append(agents, hb)
	}

	alerts = append(alerts, detectDuplicateClaims(modelClaimants)...)
	for _, l := range allLeases {
		if l.Active {
			activeLeasesOut = append(activeLeasesOut, l)
		} else if leaseExpiredLazily(l) {
			alerts = append(alerts, FleetAlert{Kind: "expired_lease", Severity: "warning", TargetModel: l.Generation, MachineID: l.Node, Message: fmt.Sprintf("generation lease %s/%s held by %s expired at %s", l.Family, l.Generation, l.Holder, l.ExpiresAt)})
		}
	}
	for m := range machinesSeen {
		if !busyMachines[m] {
			summary.IdleMachines++
		}
	}
	summary.ActiveModels, summary.AlertsCount = len(activeModels), len(alerts)
	return &FleetOut{GeneratedAt: now.Format(time.RFC3339), Org: org, Visibility: "private_included", Summary: summary, Agents: agents, Alerts: alerts, Leases: activeLeasesOut}, nil
}

func detectDuplicateClaims(claimants map[string][]AgentHeartbeat) []FleetAlert {
	models := make([]string, 0, len(claimants))
	for tm := range claimants {
		models = append(models, tm)
	}
	sort.Strings(models)
	var out []FleetAlert
	for _, tm := range models {
		group := claimants[tm]
		if len(group) < 2 {
			continue
		}
		jobs, ids := map[string]bool{}, make([]string, 0, len(group))
		for _, a := range group {
			ids = append(ids, a.AgentID)
			jobs[firstNonBlank(strings.TrimSpace(a.JobID), "uncoordinated:"+a.AgentID)] = true
		}
		if len(jobs) < 2 {
			continue
		}
		sort.Strings(ids)
		out = append(out, FleetAlert{Kind: "duplicate_model_claim", Severity: "critical", AgentIDs: ids, TargetModel: group[0].TargetModel, Message: fmt.Sprintf("%d active agents claim %s without coordination: %s", len(ids), group[0].TargetModel, strings.Join(ids, ", "))})
	}
	return out
}

func (o ops) publishFleetEvent(org string, hb AgentHeartbeat, deleted bool) {
	if o.s == nil || o.s.State == nil || o.s.State.hub == nil {
		return
	}
	raw, err := json.Marshal(map[string]any{"deleted": deleted, "agent": hb})
	if err != nil {
		return
	}
	o.s.State.hub.publish(streamEvent{
		Event: "agent_heartbeat", Org: org, Family: inferModelFamily(hb.TargetModel),
		Generation: hb.TargetModel, Visibility: "private", Data: raw,
	})
}

// ── Durable OrgStore Persistence ─────────────────────────────────────────────

const heartbeatCols = `agent_id, session_name, agent_harness, agent_llm, machine_id, hardware_class, gpu_backend, target_model, study_id, phase, step_current, step_total, last_metric, job_id, eta, ttl_seconds, status, actor, last_heartbeat_at, updated_at`

func scanHeartbeat(scan func(...any) error) (AgentHeartbeat, error) {
	var hb AgentHeartbeat
	err := scan(&hb.AgentID, &hb.SessionName, &hb.AgentHarness, &hb.AgentLLM,
		&hb.MachineID, &hb.HardwareClass, &hb.GPUBackend, &hb.TargetModel, &hb.StudyID,
		&hb.Phase, &hb.StepCurrent, &hb.StepTotal, &hb.LastMetric, &hb.JobID, &hb.ETA,
		&hb.TTLSeconds, &hb.Status, &hb.Actor, &hb.LastHeartbeatAt, &hb.UpdatedAt)
	return hb, err
}

func (s *zooStore) upsertHeartbeat(ctx context.Context, org string, hb AgentHeartbeat) error {
	if db := s.dbFor(org); db != nil {
		const q = `INSERT INTO zoo_agent_heartbeats (org, ` + heartbeatCols + `) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(org, agent_id) DO UPDATE SET session_name=excluded.session_name, agent_harness=excluded.agent_harness, agent_llm=excluded.agent_llm, machine_id=excluded.machine_id, hardware_class=excluded.hardware_class, gpu_backend=excluded.gpu_backend, target_model=excluded.target_model, study_id=excluded.study_id, phase=excluded.phase, step_current=excluded.step_current, step_total=excluded.step_total, last_metric=excluded.last_metric, job_id=excluded.job_id, eta=excluded.eta, ttl_seconds=excluded.ttl_seconds, status=excluded.status, actor=excluded.actor, last_heartbeat_at=excluded.last_heartbeat_at, updated_at=excluded.updated_at`
		if _, err := db.ExecContext(ctx, q, org, hb.AgentID, hb.SessionName, hb.AgentHarness, hb.AgentLLM,
			hb.MachineID, hb.HardwareClass, hb.GPUBackend, hb.TargetModel, hb.StudyID,
			hb.Phase, hb.StepCurrent, hb.StepTotal, hb.LastMetric, hb.JobID, hb.ETA,
			hb.TTLSeconds, hb.Status, hb.Actor, hb.LastHeartbeatAt, hb.UpdatedAt); err != nil {
			return err
		}
		s.syncOrg(org)
		return nil
	}
	s.memMu.Lock()
	defer s.memMu.Unlock()
	if s.memHeartbeats[org] == nil {
		s.memHeartbeats[org] = map[string]AgentHeartbeat{}
	}
	s.memHeartbeats[org][hb.AgentID] = hb
	return nil
}

func (s *zooStore) deleteHeartbeat(ctx context.Context, org, agentID string) (bool, AgentHeartbeat, error) {
	if db := s.dbFor(org); db != nil {
		prev, err := scanHeartbeat(db.QueryRowContext(ctx, `SELECT `+heartbeatCols+` FROM zoo_agent_heartbeats WHERE org = ? AND agent_id = ?`, org, agentID).Scan)
		if err == sql.ErrNoRows {
			return false, AgentHeartbeat{}, nil
		}
		if err != nil {
			return false, AgentHeartbeat{}, err
		}
		res, err := db.ExecContext(ctx, `DELETE FROM zoo_agent_heartbeats WHERE org = ? AND agent_id = ?`, org, agentID)
		if err != nil {
			return false, AgentHeartbeat{}, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			s.syncOrg(org)
			return true, prev, nil
		}
		return false, AgentHeartbeat{}, nil
	}
	s.memMu.Lock()
	defer s.memMu.Unlock()
	prev, ok := s.memHeartbeats[org][agentID]
	if !ok {
		return false, AgentHeartbeat{}, nil
	}
	delete(s.memHeartbeats[org], agentID)
	return true, prev, nil
}

func (s *zooStore) listHeartbeats(ctx context.Context, org string) ([]AgentHeartbeat, error) {
	if db := s.dbFor(org); db != nil {
		rows, err := db.QueryContext(ctx, `SELECT `+heartbeatCols+` FROM zoo_agent_heartbeats WHERE org = ? ORDER BY updated_at DESC, agent_id ASC`, org)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make([]AgentHeartbeat, 0)
		for rows.Next() {
			hb, err := scanHeartbeat(rows.Scan)
			if err != nil {
				return nil, err
			}
			out = append(out, hb)
		}
		return out, rows.Err()
	}
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	out := make([]AgentHeartbeat, 0, len(s.memHeartbeats[org]))
	for _, hb := range s.memHeartbeats[org] {
		out = append(out, hb)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].AgentID < out[j].AgentID
	})
	return out, nil
}
