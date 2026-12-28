// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

// Package cyber mounts Hanzo Cyber's native cloud control plane at /v1/cyber/*.
//
// It provides a multi-tenant, Hanzo IAM-authenticated Go subsystem: engagements,
// org-scoped sandboxes, interactive chat & command execution, task reasoning
// graphs (GOAL -> INTENT -> FINDING -> HINT -> ACTION), captured HTTP traffic,
// deterministic verbatim-proof finding verification, risk-scored action
// approvals, scope/intercept rules, MITRE ATT&CK mapping, Course of Action
// remediation, and enclave hardening posture.
//
// Access is gated behind Hanzo IAM JWT validation (principal.Acting) AND the
// beta.cyber alpha flag (auto-enabled for Hanzo internal orgs and SuperAdmins,
// explicitly granted per user/org via apps/flags for external evaluators).
package cyber

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	aipeer "hanzo.ai/cloud/client/ai"
	"hanzo.ai/cloud/client/flag"
	sandboxpeer "hanzo.ai/cloud/client/sandbox"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// BetaFlagKey is the principal feature flag controlling Hanzo Cyber alpha access.
const BetaFlagKey = "beta.cyber"

const (
	defaultSandboxClass   = "exec"
	defaultSandboxTTLSec  = 3600
	defaultExecTimeoutSec = 60
	chatPlanModel         = "zen5"
	chatPlanTimeout       = 10 * time.Second
	maxStoredOutputBytes  = 256 * 1024
	highRiskGateThreshold = 70
)

// hanzoInternalOrgs always have Hanzo Cyber alpha enabled without requiring a
// separate flag grant (mirrors @hanzo/app lib/betas.ts HANZO_ADMIN_ORGS).
var hanzoInternalOrgs = map[string]bool{
	"admin":      true,
	"hanzo":      true,
	"hanzoai":    true,
	"hanzo-inc":  true,
	"hanzo-apps": true,
	"platform":   true,
}

type alphaChecker func(ctx context.Context, org string) (bool, error)

type state struct {
	store        *Store
	audit        *audit.Recorder
	alphaCheck   alphaChecker
	sandboxLease func(context.Context, *client.LeaseIn) (*client.Leased, error)
	sandboxRun   func(context.Context, *client.RunIn) (*client.Ran, error)
	aiChat       func(context.Context, *client.ChatIn) (*client.Chat, error)
}

var mounted *cloud.Service[state]

// Use wires /v1/cyber/* onto app and opens the deployment's cyber SQL store.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("cyber: nil app")
	}
	if cloud.DataDir() == "" {
		return fmt.Errorf("cyber.Use: empty DataDir")
	}
	store, err := openStore(cloud.DataDir())
	if err != nil {
		return fmt.Errorf("cyber.Use: open store: %w", err)
	}
	s := &cloud.Service[state]{
		Base: cloud.NewBase(deps, "cyber"),
		State: state{
			store:        store,
			audit:        deps.Audit,
			alphaCheck:   defaultAlphaCheck,
			sandboxLease: sandboxpeer.SandboxLease,
			sandboxRun:   sandboxpeer.SandboxRun,
			aiChat:       aipeer.AIChat,
		},
	}
	mounted = s
	routes(app, s)
	s.Log.Info("cyber mounted", "brand", cloud.Brand(), "dir", cloud.DataDir())
	return nil
}

// Shutdown closes the cyber store cleanly. Idempotent; safe if Use never ran.
func Shutdown() error {
	if mounted == nil || mounted.State.store == nil {
		return nil
	}
	err := mounted.State.store.Close()
	mounted = nil
	return err
}

// defaultAlphaCheck enforces Hanzo Cyber alpha access:
// SuperAdmins and Hanzo internal orgs always pass; external orgs must hold the
// beta.cyber principal switch via the flags plane.
func defaultAlphaCheck(ctx context.Context, org string) (bool, error) {
	if principal.SuperFrom(ctx) || hanzoInternalOrgs[strings.ToLower(strings.TrimSpace(org))] {
		return true, nil
	}
	res, err := flag.FlagsOn(ctx, &client.FlagIn{Key: BetaFlagKey})
	if err != nil {
		return false, err
	}
	return res != nil && res.On, nil
}

// routes registers every typed Hanzo Cyber endpoint under /v1/cyber.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc
func routes(app cloud.Router, s *cloud.Service[state]) {
	g := app.Group("/v1/cyber")
	g.Use(cloud.DenyEnvelope())
	o := ops{s: s}

	g.Get("/health", o.health)
	g.Get("/dashboard", o.dashboard)

	g.Get("/engagements", o.listEngagements)
	g.Post("/engagements", o.createEngagement, zip.WithStatus(http.StatusCreated))
	g.Post("/engagements/:id/sandbox", o.provisionSandbox)
	g.Get("/engagements/:id/messages", o.listMessages)
	g.Post("/engagements/:id/chat", o.chatEngagement)

	g.Get("/tasks", o.listTasks)
	g.Post("/tasks", o.createTask, zip.WithStatus(http.StatusCreated))
	g.Get("/tasks/:id/graph", o.getTaskGraph)
	g.Post("/tasks/:id/nodes", o.addGraphNode, zip.WithStatus(http.StatusCreated))

	g.Get("/findings", o.listFindings)
	g.Post("/findings", o.createFinding, zip.WithStatus(http.StatusCreated))
	g.Patch("/findings/:id", o.updateFinding)
	g.Post("/findings/:id/verify", o.verifyFinding)

	g.Get("/traffic", o.listTraffic)
	g.Post("/traffic", o.recordTraffic, zip.WithStatus(http.StatusCreated))

	g.Get("/approvals", o.listApprovals)
	g.Post("/approvals", o.submitApproval, zip.WithStatus(http.StatusCreated))
	g.Post("/approvals/:id/decide", o.decideApproval)

	g.Get("/intercept/rules", o.listRules)
	g.Post("/intercept/rules", o.createRule, zip.WithStatus(http.StatusCreated))
	g.Delete("/intercept/rules/:id", o.deleteRule)

	g.Get("/attack", o.attackMatrix)
	g.Get("/coa", o.courseOfAction)
	g.Get("/hardening", o.hardeningPosture)
}

type ops struct{ s *cloud.Service[state] }

func (o ops) authorize(ctx context.Context) (string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", err
	}
	org = strings.TrimSpace(org)
	if org == "" {
		return "", zip.ErrUnauthorized("authenticated org is required")
	}
	check := o.s.State.alphaCheck
	if check == nil {
		check = defaultAlphaCheck
	}
	ok, flagErr := check(ctx, org)
	if flagErr != nil || !ok {
		return "", zip.ErrForbidden("Hanzo Cyber alpha requires beta.cyber access")
	}
	return org, nil
}

func (o ops) requireEngagement(ctx context.Context, org, engID string) (Engagement, error) {
	eng, err := o.s.State.store.GetEngagement(ctx, org, engID)
	if errors.Is(err, errNotFound) {
		return Engagement{}, zip.ErrNotFound("engagement not found")
	}
	if err != nil {
		return Engagement{}, zip.Errorf(500, "get engagement: %v", err)
	}
	return eng, nil
}

func (o ops) requireTaskInEngagement(ctx context.Context, org, taskID, engID string) (Task, error) {
	t, err := o.s.State.store.GetTask(ctx, org, taskID)
	if errors.Is(err, errNotFound) || (err == nil && engID != "" && t.EngagementID != engID) {
		return Task{}, zip.ErrNotFound("task not found")
	}
	if err != nil {
		return Task{}, zip.Errorf(500, "get task: %v", err)
	}
	return t, nil
}

func (o ops) requireTrafficInEngagement(ctx context.Context, org, trafficID, engID string) (TrafficRecord, error) {
	tr, err := o.s.State.store.GetTraffic(ctx, org, trafficID)
	if errors.Is(err, errNotFound) || (err == nil && engID != "" && tr.EngagementID != engID) {
		return TrafficRecord{}, zip.ErrNotFound("bound traffic record not found")
	}
	if err != nil {
		return TrafficRecord{}, zip.Errorf(500, "get traffic: %v", err)
	}
	return tr, nil
}

func (o ops) actor(ctx context.Context, org string) string {
	if sub, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(sub) != "" {
		return sub
	}
	return org
}

func (o ops) emitAudit(ctx context.Context, org, action, resType, resID string, status int) {
	if o.s.State.audit == nil {
		return
	}
	sub, _ := principal.SubjectFrom(ctx)
	_, _ = o.s.State.audit.Append(ctx, audit.Record{
		Actor:    audit.Actor{Org: org, Sub: sub},
		Action:   action,
		Resource: audit.Resource{Type: resType, ID: resID},
		Auth:     audit.AuthContext{Method: "gateway", IsAdmin: principal.SuperFrom(ctx)},
		Outcome:  audit.Outcome{Result: "ok", Status: status},
	})
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func nowMS() int64 { return time.Now().UnixMilli() }

// ---- Wire Types ----

type noIn struct{}

// cyberHealthView reports liveness for the Hanzo Cyber subsystem.
type cyberHealthView struct {
	// Status is "ok" when the cyber control store is open and accepting requests.
	Status string `json:"status"`
	// Flag is the principal feature flag gating alpha access.
	Flag string `json:"flag"`
	// Backend names the native cloud runtime serving /v1/cyber.
	Backend string `json:"backend"`
}

// engagementFilter scopes queries to a single engagement when provided.
type engagementFilter struct {
	// EngagementID narrows results to one engagement when non-empty.
	EngagementID string `json:"engagementId"`
}

// engagementRef addresses a single engagement by path parameter.
type engagementRef struct {
	// ID is the engagement identifier from the URL path.
	ID string `json:"id"`
}

// dashboardView summarizes an org's cyber posture and operational counts.
type dashboardView struct {
	// Org is the authenticated caller organization.
	Org string `json:"org"`
	// Stage marks the release stage of Hanzo Cyber.
	Stage string `json:"stage"`
	// Engagements is the total number of authorized engagements in the org.
	Engagements int `json:"engagements"`
	// Tasks is the number of cyber tasks across the selected scope.
	Tasks int `json:"tasks"`
	// FindingsTotal is the total number of recorded security findings.
	FindingsTotal int `json:"findingsTotal"`
	// FindingsVerified is the number of findings backed by verbatim captured proof.
	FindingsVerified int `json:"findingsVerified"`
	// Critical is the count of critical-severity findings.
	Critical int `json:"critical"`
	// High is the count of high-severity findings.
	High int `json:"high"`
	// Medium is the count of medium-severity findings.
	Medium int `json:"medium"`
	// Low is the count of low-severity findings.
	Low int `json:"low"`
	// PendingApprovals is the number of risk-gated actions waiting on human approval.
	PendingApprovals int `json:"pendingApprovals"`
	// TrafficCount is the number of captured HTTP exchanges available for proof binding.
	TrafficCount int `json:"trafficCount"`
	// RulesCount is the number of active scope and intercept governance rules.
	RulesCount int `json:"rulesCount"`
	// VerificationRate is the percentage (0-100) of findings verified verbatim against traffic.
	VerificationRate int `json:"verificationRate"`
}

// engagementView is one authorized cyber engagement workspace.
type engagementView struct {
	// ID uniquely identifies the engagement.
	ID string `json:"id"`
	// Name is the human-readable engagement title.
	Name string `json:"name"`
	// Target is the primary host, CIDR, or enclave under assessment.
	Target string `json:"target"`
	// Scope lists authorized hostnames, CIDRs, or environments.
	Scope []string `json:"scope"`
	// Mode describes the execution posture (enclave, cloud, hybrid, airgap).
	Mode string `json:"mode"`
	// Status is the engagement lifecycle state (active, paused, completed).
	Status string `json:"status"`
	// SandboxID identifies the isolated org-scoped sandbox provisioned for this engagement.
	SandboxID string `json:"sandboxId,omitempty"`
	// CreatedAt is the creation timestamp in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
	// UpdatedAt is the last update timestamp in Unix milliseconds.
	UpdatedAt int64 `json:"updatedAt"`
}

// engagementList returns an org's engagements.
type engagementList struct {
	// Data holds the engagements ordered newest first.
	Data []engagementView `json:"data"`
}

// createEngagementReq defines a new authorized cyber engagement.
type createEngagementReq struct {
	// Name is the engagement display name.
	Name string `json:"name" validate:"required"`
	// Target is the primary system or enclave host under test.
	Target string `json:"target" validate:"required"`
	// Scope enumerates authorized targets within Rules of Engagement.
	Scope []string `json:"scope"`
	// Mode sets execution mode: enclave, cloud, hybrid, or airgap.
	Mode string `json:"mode"`
}

// provisionSandboxReq provisions or resumes an isolated org-scoped sandbox for an engagement.
type provisionSandboxReq struct {
	// ID is the engagement identifier from the URL path.
	ID string `json:"id"`
	// Class optionally selects the sandbox class (defaults to exec).
	Class string `json:"class,omitempty"`
	// TTLSec optionally bounds the sandbox lease duration in seconds (defaults to 3600).
	TTLSec int `json:"ttlSec,omitempty"`
}

// sandboxView reports the isolated org-scoped sandbox attached to an engagement.
type sandboxView struct {
	// EngagementID identifies the parent engagement.
	EngagementID string `json:"engagementId"`
	// SandboxID uniquely identifies the leased sandbox.
	SandboxID string `json:"sandboxId"`
	// Status reports the sandbox runtime status (running, pending, ready, error).
	Status string `json:"status"`
	// Image identifies the sandbox execution profile or runtime.
	Image string `json:"image"`
	// Workdir is the sandbox working directory.
	Workdir string `json:"workdir,omitempty"`
	// CreatedAt is the provision timestamp in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
}

// messageView is one persisted operator or assistant message inside an engagement chat.
type messageView struct {
	// ID uniquely identifies the message.
	ID string `json:"id"`
	// EngagementID links the message to its engagement.
	EngagementID string `json:"engagementId"`
	// Role is user, assistant, or tool.
	Role string `json:"role"`
	// Content is the human-readable operator or assistant message text.
	Content string `json:"content"`
	// Command is the shell command executed or queued for sandbox execution.
	Command string `json:"command,omitempty"`
	// Target is the host or endpoint targeted by the command.
	Target string `json:"target,omitempty"`
	// Stdout is the verbatim standard output captured from sandbox execution.
	Stdout string `json:"stdout,omitempty"`
	// Stderr is the verbatim standard error captured from sandbox execution.
	Stderr string `json:"stderr,omitempty"`
	// ExitCode is the program exit code when a command executed.
	ExitCode int `json:"exitCode"`
	// ApprovalID links to a risk-gate approval record when held or authorized by approval.
	ApprovalID string `json:"approvalId,omitempty"`
	// CreatedAt is the creation timestamp in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
}

// messageList returns engagement chat messages ordered chronologically.
type messageList struct {
	// Data holds messages ordered oldest first.
	Data []messageView `json:"data"`
}

// chatEngagementReq sends a message or sandbox command to the cyber operator for an engagement.
type chatEngagementReq struct {
	// ID is the engagement identifier from the URL path.
	ID string `json:"id"`
	// Message is the operator prompt or instruction.
	Message string `json:"message"`
	// Command is an optional explicit command to execute inside the engagement's isolated sandbox.
	Command string `json:"command,omitempty"`
	// Target optionally overrides the engagement primary target for scope and risk checks.
	Target string `json:"target,omitempty"`
	// ApprovalID references an approved risk-gate record authorizing execution of a held command.
	ApprovalID string `json:"approvalId,omitempty"`
}

// chatEngagementRes returns the persisted chat turn, optional pending approval, and sandbox status.
type chatEngagementRes struct {
	// UserMessage is the persisted operator message.
	UserMessage messageView `json:"userMessage"`
	// AssistantMessage is the persisted assistant response with any verbatim command output.
	AssistantMessage messageView `json:"assistantMessage"`
	// Approval is populated when the risk gate held the action for human approval.
	Approval *approvalView `json:"approval,omitempty"`
	// Status is completed, pending_approval, or blocked.
	Status string `json:"status"`
	// SandboxID identifies the org-scoped sandbox used for the engagement when provisioned.
	SandboxID string `json:"sandboxId,omitempty"`
}

// taskView is an autonomous or operator-guided cyber objective.
type taskView struct {
	// ID uniquely identifies the task.
	ID string `json:"id"`
	// EngagementID links the task to its parent engagement.
	EngagementID string `json:"engagementId"`
	// Title is the concise task name.
	Title string `json:"title"`
	// Goal states the verification objective.
	Goal string `json:"goal"`
	// Status is active, paused, completed, or blocked.
	Status string `json:"status"`
	// Phase is recon, enumerate, verify, govern, or report.
	Phase string `json:"phase"`
	// CreatedAt is the creation timestamp in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
	// UpdatedAt is the last update timestamp in Unix milliseconds.
	UpdatedAt int64 `json:"updatedAt"`
}

// taskList returns tasks scoped to an org or engagement.
type taskList struct {
	// Data holds the tasks ordered newest first.
	Data []taskView `json:"data"`
}

// createTaskReq creates a task and its root GOAL graph node.
type createTaskReq struct {
	// EngagementID identifies the parent engagement.
	EngagementID string `json:"engagementId" validate:"required"`
	// Title names the cyber task.
	Title string `json:"title" validate:"required"`
	// Goal states the desired verification outcome.
	Goal string `json:"goal"`
	// Phase sets the starting operational phase (defaults to recon).
	Phase string `json:"phase"`
}

// taskRef addresses a single task by path parameter.
type taskRef struct {
	// ID is the task identifier from the URL path.
	ID string `json:"id"`
}

// graphNodeView is one node in a task reasoning graph.
type graphNodeView struct {
	// ID uniquely identifies the node.
	ID string `json:"id"`
	// TaskID links the node to its task.
	TaskID string `json:"taskId"`
	// Kind is goal, intent, finding, hint, or action.
	Kind string `json:"kind"`
	// Label is the concise node caption rendered on the graph canvas.
	Label string `json:"label"`
	// Detail carries full technical context or rationale.
	Detail string `json:"detail"`
	// Status is active, verified, pending, blocked, or done.
	Status string `json:"status"`
	// Severity carries finding severity when kind is finding.
	Severity string `json:"severity,omitempty"`
	// ParentID links to the upstream node in the reasoning chain.
	ParentID string `json:"parentId,omitempty"`
	// CreatedAt is the creation timestamp in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
}

// taskGraphView returns a task together with its ordered reasoning nodes.
type taskGraphView struct {
	// Task is the root task metadata.
	Task taskView `json:"task"`
	// Nodes is the ordered list of GOAL, INTENT, FINDING, HINT, and ACTION nodes.
	Nodes []graphNodeView `json:"nodes"`
}

// addGraphNodeReq appends a node to a task's reasoning graph.
type addGraphNodeReq struct {
	// ID is the task identifier from the URL path.
	ID string `json:"id"`
	// Kind is intent, finding, hint, or action.
	Kind string `json:"kind" validate:"required"`
	// Label is the short node title shown on the graph.
	Label string `json:"label" validate:"required"`
	// Detail provides operator or agent rationale.
	Detail string `json:"detail"`
	// Status sets the node status (defaults to active).
	Status string `json:"status"`
	// Severity sets optional severity for finding nodes.
	Severity string `json:"severity"`
	// ParentID connects this node to an existing upstream node.
	ParentID string `json:"parentId"`
}

// cyberFindingFilter filters finding queries.
type cyberFindingFilter struct {
	// EngagementID narrows findings to one engagement.
	EngagementID string `json:"engagementId"`
	// Severity narrows findings to critical, high, medium, low, or info.
	Severity string `json:"severity"`
	// Status narrows findings to open, verified, remediated, or false_positive.
	Status string `json:"status"`
}

// cyberFindingView is a recorded security finding with verbatim proof state.
type cyberFindingView struct {
	// ID uniquely identifies the finding.
	ID string `json:"id"`
	// EngagementID links the finding to its engagement.
	EngagementID string `json:"engagementId"`
	// TaskID links the finding to the originating task when set.
	TaskID string `json:"taskId,omitempty"`
	// Title summarizes the vulnerability or misconfiguration.
	Title string `json:"title"`
	// Severity ranks impact: critical, high, medium, low, or info.
	Severity string `json:"severity"`
	// Category classifies the vulnerability family.
	Category string `json:"category"`
	// CWE records the Common Weakness Enumeration identifier.
	CWE string `json:"cwe,omitempty"`
	// MitreTechnique records the MITRE ATT&CK technique ID (for example T1078).
	MitreTechnique string `json:"mitreTechnique,omitempty"`
	// MitreTactic records the MITRE ATT&CK tactic name.
	MitreTactic string `json:"mitreTactic,omitempty"`
	// Status is open, verified, remediated, or false_positive.
	Status string `json:"status"`
	// Target names the affected endpoint, host, or service.
	Target string `json:"target"`
	// EvidenceQuote is the exact substring expected verbatim in bound HTTP traffic.
	EvidenceQuote string `json:"evidenceQuote,omitempty"`
	// TrafficID references the captured HTTP exchange backing this finding.
	TrafficID string `json:"trafficId,omitempty"`
	// Verified is true only when EvidenceQuote matched bound traffic verbatim.
	Verified bool `json:"verified"`
	// VerificationNote explains the outcome of verbatim proof verification.
	VerificationNote string `json:"verificationNote,omitempty"`
	// Remediation describes concrete fix steps.
	Remediation string `json:"remediation,omitempty"`
	// CreatedAt is the creation timestamp in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
	// UpdatedAt is the last update timestamp in Unix milliseconds.
	UpdatedAt int64 `json:"updatedAt"`
}

// cyberFindingList returns filtered findings.
type cyberFindingList struct {
	// Data holds the matching findings ordered newest first.
	Data []cyberFindingView `json:"data"`
}

// createFindingReq records a new finding inside an engagement.
type createFindingReq struct {
	// EngagementID identifies the engagement.
	EngagementID string `json:"engagementId" validate:"required"`
	// TaskID optionally binds the finding to a task and appends a graph node.
	TaskID string `json:"taskId"`
	// Title summarizes the finding.
	Title string `json:"title" validate:"required"`
	// Severity is critical, high, medium, low, or info.
	Severity string `json:"severity"`
	// Category names the weakness class.
	Category string `json:"category"`
	// CWE records the CWE identifier.
	CWE string `json:"cwe"`
	// MitreTechnique records the ATT&CK technique ID.
	MitreTechnique string `json:"mitreTechnique"`
	// MitreTactic records the ATT&CK tactic.
	MitreTactic string `json:"mitreTactic"`
	// Target names the affected host or endpoint.
	Target string `json:"target"`
	// EvidenceQuote is the exact proof substring to verify against traffic.
	EvidenceQuote string `json:"evidenceQuote"`
	// TrafficID binds a captured traffic record for verbatim verification.
	TrafficID string `json:"trafficId"`
	// Remediation records concrete remediation guidance.
	Remediation string `json:"remediation"`
}

// updateFindingReq updates finding workflow status, evidence, or remediation.
type updateFindingReq struct {
	// ID is the finding identifier from the URL path.
	ID string `json:"id"`
	// Status transitions the finding to open, verified, remediated, or false_positive.
	Status string `json:"status"`
	// EvidenceQuote updates the proof substring.
	EvidenceQuote string `json:"evidenceQuote"`
	// TrafficID updates the bound captured HTTP exchange.
	TrafficID string `json:"trafficId"`
	// Remediation updates remediation guidance.
	Remediation string `json:"remediation"`
}

// verifyFindingReq triggers deterministic verbatim proof verification against traffic.
type verifyFindingReq struct {
	// ID is the finding identifier from the URL path.
	ID string `json:"id"`
	// TrafficID optionally binds a captured traffic record before verifying.
	TrafficID string `json:"trafficId"`
	// EvidenceQuote optionally supplies the exact proof quote before verifying.
	EvidenceQuote string `json:"evidenceQuote"`
}

// trafficFilter narrows captured HTTP traffic queries.
type trafficFilter struct {
	// EngagementID narrows records to one engagement.
	EngagementID string `json:"engagementId"`
	// Host filters captured exchanges by hostname.
	Host string `json:"host"`
}

// trafficView is one captured HTTP request/response exchange.
type trafficView struct {
	// ID uniquely identifies the captured traffic record.
	ID string `json:"id"`
	// EngagementID links the exchange to its engagement.
	EngagementID string `json:"engagementId"`
	// TaskID links the exchange to a task when present.
	TaskID string `json:"taskId,omitempty"`
	// Method is the HTTP verb.
	Method string `json:"method"`
	// URL is the full request URL.
	URL string `json:"url"`
	// Host is the extracted target hostname.
	Host string `json:"host"`
	// StatusCode is the HTTP response status code.
	StatusCode int `json:"statusCode"`
	// RequestHeaders holds raw request headers.
	RequestHeaders string `json:"requestHeaders"`
	// RequestBody holds raw request payload.
	RequestBody string `json:"requestBody"`
	// ResponseHeaders holds raw response headers.
	ResponseHeaders string `json:"responseHeaders"`
	// ResponseBody holds raw response payload used for verbatim proof checks.
	ResponseBody string `json:"responseBody"`
	// LatencyMS is the observed round-trip latency in milliseconds.
	LatencyMS int `json:"latencyMs"`
	// CreatedAt is the capture timestamp in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
}

// trafficList returns captured HTTP exchanges.
type trafficList struct {
	// Data holds captured exchanges ordered newest first.
	Data []trafficView `json:"data"`
}

// recordTrafficReq ingests a captured HTTP exchange for inspection and proof binding.
type recordTrafficReq struct {
	// EngagementID identifies the engagement.
	EngagementID string `json:"engagementId" validate:"required"`
	// TaskID optionally links the exchange to a task.
	TaskID string `json:"taskId"`
	// Method is the HTTP verb (defaults to GET).
	Method string `json:"method"`
	// URL is the target URL.
	URL string `json:"url" validate:"required"`
	// Host overrides the parsed hostname when provided.
	Host string `json:"host"`
	// StatusCode is the HTTP status code (defaults to 200).
	StatusCode int `json:"statusCode"`
	// RequestHeaders captures serialized request headers.
	RequestHeaders string `json:"requestHeaders"`
	// RequestBody captures the request body.
	RequestBody string `json:"requestBody"`
	// ResponseHeaders captures serialized response headers.
	ResponseHeaders string `json:"responseHeaders"`
	// ResponseBody captures the response body.
	ResponseBody string `json:"responseBody"`
	// LatencyMS records request duration in milliseconds.
	LatencyMS int `json:"latencyMs"`
}

// approvalFilter narrows approval queue queries.
type approvalFilter struct {
	// EngagementID narrows approvals to one engagement.
	EngagementID string `json:"engagementId"`
	// Status narrows approvals to pending, approved, denied, or always_allow.
	Status string `json:"status"`
}

// approvalView is one risk-scored action gate awaiting or recording human decision.
type approvalView struct {
	// ID uniquely identifies the approval request.
	ID string `json:"id"`
	// EngagementID links the request to its engagement.
	EngagementID string `json:"engagementId"`
	// TaskID links the request to its task when present.
	TaskID string `json:"taskId,omitempty"`
	// Action describes the proposed command, probe, or mutation.
	Action string `json:"action"`
	// Command is the queued sandbox shell command when originated from chat execution.
	Command string `json:"command,omitempty"`
	// Target names the host or endpoint affected.
	Target string `json:"target"`
	// Tool names the tool or module requesting execution.
	Tool string `json:"tool"`
	// RiskScore is the deterministic risk score from 0 to 100.
	RiskScore int `json:"riskScore"`
	// RiskLevel categorizes the score as low, medium, high, or critical.
	RiskLevel string `json:"riskLevel"`
	// Rationale explains why the risk gate assigned the score and required review.
	Rationale string `json:"rationale"`
	// LegacyRationale is a compatibility alias carrying the same value as Rationale.
	LegacyRationale string `json:"kaiRationale,omitempty"`
	// Status is pending, approved, denied, or always_allow.
	Status string `json:"status"`
	// DecidedBy records the authenticated IAM subject who made the decision.
	DecidedBy string `json:"decidedBy,omitempty"`
	// DecidedAt records when the decision occurred in Unix milliseconds.
	DecidedAt int64 `json:"decidedAt,omitempty"`
	// CreatedAt is when the action entered the queue in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
}

// approvalList returns risk-gate approvals.
type approvalList struct {
	// Data holds approval items ordered newest first.
	Data []approvalView `json:"data"`
}

// submitApprovalReq queues an action for deterministic risk scoring.
type submitApprovalReq struct {
	// EngagementID identifies the engagement.
	EngagementID string `json:"engagementId" validate:"required"`
	// TaskID optionally links the action to a task.
	TaskID string `json:"taskId"`
	// Action describes the exact command or operation to evaluate.
	Action string `json:"action" validate:"required"`
	// Command optionally supplies the exact sandbox command to execute once approved.
	Command string `json:"command,omitempty"`
	// Target names the host, service, or asset.
	Target string `json:"target" validate:"required"`
	// Tool names the tool requesting execution.
	Tool string `json:"tool"`
}

// decideApprovalReq records a human decision on a risk-gated action.
type decideApprovalReq struct {
	// ID is the approval identifier from the URL path.
	ID string `json:"id"`
	// Decision must be approved, denied, or always_allow.
	Decision string `json:"decision" validate:"required"`
	// Execute runs the queued command in the engagement sandbox immediately when approved.
	Execute bool `json:"execute,omitempty"`
}

// cyberRuleView is one scope or intercept governance rule.
type cyberRuleView struct {
	// ID uniquely identifies the rule.
	ID string `json:"id"`
	// EngagementID scopes the rule to an engagement, or empty for org-wide.
	EngagementID string `json:"engagementId,omitempty"`
	// Name labels the rule.
	Name string `json:"name"`
	// MatchHost is the hostname pattern matched by this rule.
	MatchHost string `json:"matchHost"`
	// MatchPath is the URL path prefix or wildcard matched by this rule.
	MatchPath string `json:"matchPath"`
	// Action is allow, block, require_approval, or tag.
	Action string `json:"action"`
	// Enabled reports whether the rule is enforced.
	Enabled bool `json:"enabled"`
	// CreatedAt is the creation timestamp in Unix milliseconds.
	CreatedAt int64 `json:"createdAt"`
}

// cyberRuleList returns intercept and scope rules.
type cyberRuleList struct {
	// Data holds rules ordered newest first.
	Data []cyberRuleView `json:"data"`
}

// createRuleReq creates a scope or intercept rule.
type createRuleReq struct {
	// EngagementID optionally limits the rule to one engagement.
	EngagementID string `json:"engagementId"`
	// Name describes the rule.
	Name string `json:"name" validate:"required"`
	// MatchHost sets the target host pattern (defaults to *).
	MatchHost string `json:"matchHost"`
	// MatchPath sets the target path pattern (defaults to /*).
	MatchPath string `json:"matchPath"`
	// Action is allow, block, require_approval, or tag.
	Action string `json:"action"`
}

// ruleRef addresses a single intercept rule by path parameter.
type ruleRef struct {
	// ID is the rule identifier from the URL path.
	ID string `json:"id"`
}

// deleteRes confirms deletion of a record.
type deleteRes struct {
	// Deleted is true when the record was removed.
	Deleted bool `json:"deleted"`
	// ID is the deleted record identifier.
	ID string `json:"id"`
}

// attackTechniqueView maps observed findings to one MITRE ATT&CK technique.
type attackTechniqueView struct {
	// TechniqueID is the MITRE ATT&CK technique ID (for example T1190).
	TechniqueID string `json:"techniqueId"`
	// Tactic is the parent MITRE ATT&CK tactic.
	Tactic string `json:"tactic"`
	// Name summarizes the observed technique or finding class.
	Name string `json:"name"`
	// FindingCount is the number of findings mapped to this technique.
	FindingCount int `json:"findingCount"`
	// VerifiedCount is the number of verbatim-verified findings mapped here.
	VerifiedCount int `json:"verifiedCount"`
	// MaxSeverity is the highest severity observed for this technique.
	MaxSeverity string `json:"maxSeverity"`
}

// attackMatrixView summarizes MITRE ATT&CK coverage across an org or engagement.
type attackMatrixView struct {
	// Tactics lists unique MITRE ATT&CK tactics observed.
	Tactics []string `json:"tactics"`
	// Techniques lists observed ATT&CK techniques ranked by severity.
	Techniques []attackTechniqueView `json:"techniques"`
}

// coaItemView is a prioritized Course of Action remediation option.
type coaItemView struct {
	// ID identifies the course of action.
	ID string `json:"id"`
	// Title names the remediation action.
	Title string `json:"title"`
	// Priority is P0, P1, P2, or P3.
	Priority string `json:"priority"`
	// RiskReduction estimates percentage risk reduction (1-100).
	RiskReduction int `json:"riskReduction"`
	// Effort estimates implementation complexity (low, medium, high).
	Effort string `json:"effort"`
	// MitreTechnique names the ATT&CK technique mitigated.
	MitreTechnique string `json:"mitreTechnique,omitempty"`
	// FindingIDs lists finding identifiers closed by this action.
	FindingIDs []string `json:"findingIds"`
	// Summary describes the concrete operational change.
	Summary string `json:"summary"`
}

// coaView returns prioritized Courses of Action computed from open findings.
type coaView struct {
	// Data holds prioritized courses of action ordered highest priority first.
	Data []coaItemView `json:"data"`
}

// hardeningCheckView reports one enclave hardening or governance control check.
type hardeningCheckView struct {
	// ID uniquely identifies the control check.
	ID string `json:"id"`
	// Control names the security control or NIST/DoD baseline check.
	Control string `json:"control"`
	// Status is pass, warn, or fail.
	Status string `json:"status"`
	// Detail explains the live evidence behind the check status.
	Detail string `json:"detail"`
}

// hardeningView summarizes enclave hardening, governance, and SBOM posture.
type hardeningView struct {
	// Score is the aggregate hardening readiness score from 0 to 100.
	Score int `json:"score"`
	// ScopeEnforced reports whether explicit intercept/scope rules are configured.
	ScopeEnforced bool `json:"scopeEnforced"`
	// VerbatimVerified reports how many findings carry verbatim captured proof.
	VerbatimVerified int `json:"verbatimVerified"`
	// OpenCritical reports how many unmitigated critical findings remain.
	OpenCritical int `json:"openCritical"`
	// Checks lists individual posture control evaluations.
	Checks []hardeningCheckView `json:"checks"`
}

// ---- Conversions ----

func toEngagementView(e Engagement) engagementView {
	scope := e.Scope
	if scope == nil {
		scope = []string{}
	}
	return engagementView{
		ID: e.ID, Name: e.Name, Target: e.Target, Scope: scope, Mode: e.Mode,
		Status: e.Status, SandboxID: e.SandboxID, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}
}

func toTaskView(t Task) taskView {
	return taskView{
		ID: t.ID, EngagementID: t.EngagementID, Title: t.Title, Goal: t.Goal,
		Status: t.Status, Phase: t.Phase, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
}

func toNodeView(n GraphNode) graphNodeView {
	return graphNodeView{
		ID: n.ID, TaskID: n.TaskID, Kind: n.Kind, Label: n.Label, Detail: n.Detail,
		Status: n.Status, Severity: n.Severity, ParentID: n.ParentID, CreatedAt: n.CreatedAt,
	}
}

func toFindingView(f Finding) cyberFindingView {
	return cyberFindingView{
		ID: f.ID, EngagementID: f.EngagementID, TaskID: f.TaskID, Title: f.Title,
		Severity: f.Severity, Category: f.Category, CWE: f.CWE,
		MitreTechnique: f.MitreTechnique, MitreTactic: f.MitreTactic,
		Status: f.Status, Target: f.Target, EvidenceQuote: f.EvidenceQuote,
		TrafficID: f.TrafficID, Verified: f.Verified, VerificationNote: f.VerificationNote,
		Remediation: f.Remediation, CreatedAt: f.CreatedAt, UpdatedAt: f.UpdatedAt,
	}
}

func toTrafficView(tr TrafficRecord) trafficView {
	return trafficView{
		ID: tr.ID, EngagementID: tr.EngagementID, TaskID: tr.TaskID, Method: tr.Method,
		URL: tr.URL, Host: tr.Host, StatusCode: tr.StatusCode,
		RequestHeaders: tr.RequestHeaders, RequestBody: tr.RequestBody,
		ResponseHeaders: tr.ResponseHeaders, ResponseBody: tr.ResponseBody,
		LatencyMS: tr.LatencyMS, CreatedAt: tr.CreatedAt,
	}
}

func toApprovalView(a Approval) approvalView {
	rationale := sanitizeRationale(a.Rationale)
	return approvalView{
		ID: a.ID, EngagementID: a.EngagementID, TaskID: a.TaskID, Action: a.Action,
		Command: a.Command, Target: a.Target, Tool: a.Tool, RiskScore: a.RiskScore,
		RiskLevel: a.RiskLevel, Rationale: rationale, LegacyRationale: rationale,
		Status: a.Status, DecidedBy: a.DecidedBy, DecidedAt: a.DecidedAt, CreatedAt: a.CreatedAt,
	}
}

func sanitizeRationale(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "Kai risk gate:") {
		return "Risk gate:" + strings.TrimPrefix(s, "Kai risk gate:")
	}
	return s
}

func toRuleView(r InterceptRule) cyberRuleView {
	return cyberRuleView{
		ID: r.ID, EngagementID: r.EngagementID, Name: r.Name, MatchHost: r.MatchHost,
		MatchPath: r.MatchPath, Action: r.Action, Enabled: r.Enabled, CreatedAt: r.CreatedAt,
	}
}

func toMessageView(m Message) messageView {
	return messageView{
		ID: m.ID, EngagementID: m.EngagementID, Role: m.Role, Content: m.Content,
		Command: m.Command, Target: m.Target, Stdout: m.Stdout, Stderr: m.Stderr,
		ExitCode: m.ExitCode, ApprovalID: m.ApprovalID, CreatedAt: m.CreatedAt,
	}
}

func severityRank(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical":
		return 5
	case "high":
		return 4
	case "medium":
		return 3
	case "low":
		return 2
	case "info":
		return 1
	default:
		return 0
	}
}

func normalizeSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical", "high", "medium", "low", "info":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "medium"
	}
}

// scoreRisk deterministically scores a proposed cyber action before execution.
func scoreRisk(action, target, tool string) (int, string, string) {
	blob := strings.ToLower(action + " " + target + " " + tool)
	score := 25
	reasons := []string{}

	criticalTokens := []string{"sqlmap", "exploit", "msfconsole", "metasploit", "rm -rf", "reverse shell", "nc -e", "dd if=", "mkfs"}
	for _, tok := range criticalTokens {
		if strings.Contains(blob, tok) {
			score += 45
			reasons = append(reasons, fmt.Sprintf("high-impact exploitation/destructive signal (%s)", tok))
		}
	}
	highTokens := []string{"payload", "rce", "exec", "shell", "write", "delete", "drop", "inject", "credential", "dump", "modify", "patch", "lateral"}
	for _, tok := range highTokens {
		if strings.Contains(blob, tok) {
			score += 25
			reasons = append(reasons, fmt.Sprintf("active mutation/exploitation signal (%s)", tok))
		}
	}
	medTokens := []string{"brute", "fuzz", "post", "put", "scan", "enum", "nuclei", "nikto", "ffuf", "c2", "admin", "auth"}
	for _, tok := range medTokens {
		if strings.Contains(blob, tok) {
			score += 12
			reasons = append(reasons, fmt.Sprintf("active probing on sensitive surface (%s)", tok))
		}
	}
	if score > 98 {
		score = 98
	}

	level := "low"
	switch {
	case score >= 85:
		level = "critical"
	case score >= 65:
		level = "high"
	case score >= 40:
		level = "medium"
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "read-only reconnaissance within declared engagement scope")
	}
	return score, level, "Risk gate: " + strings.Join(reasons, "; ")
}

func hostOfTarget(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			return strings.ToLower(u.Hostname())
		}
	}
	s = strings.TrimPrefix(strings.ToLower(s), "https://")
	s = strings.TrimPrefix(s, "http://")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, ":"); i > 0 && !strings.Contains(s, "]") {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func matchHostPattern(pattern, host string) bool {
	pat := strings.ToLower(strings.TrimSpace(pattern))
	h := strings.ToLower(strings.TrimSpace(host))
	if pat == "" || h == "" {
		return false
	}
	neg := false
	if strings.HasPrefix(pat, "!") {
		neg = true
		pat = strings.TrimPrefix(pat, "!")
	}
	matched := false
	switch {
	case pat == "*":
		matched = true
	case strings.HasPrefix(pat, "*."):
		suffix := strings.TrimPrefix(pat, "*.")
		matched = h == suffix || strings.HasSuffix(h, "."+suffix)
	default:
		matched = h == pat || h == hostOfTarget(pat)
	}
	if neg {
		return !matched
	}
	return matched
}

func targetInScope(target, engTarget string, scope []string) bool {
	t := strings.TrimSpace(target)
	if t == "" || strings.EqualFold(t, strings.TrimSpace(engTarget)) {
		return true
	}
	h := hostOfTarget(t)
	if h == "" {
		return true
	}
	if matchHostPattern(engTarget, h) {
		return true
	}
	for _, entry := range scope {
		if matchHostPattern(entry, h) {
			return true
		}
	}
	return false
}

func evaluateRules(rules []InterceptRule, target string) (blocked bool, requireApproval bool, matchedRule string) {
	h := hostOfTarget(target)
	if h == "" {
		return false, false, ""
	}
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		if !matchHostPattern(r.MatchHost, h) {
			continue
		}
		switch r.Action {
		case "block":
			return true, false, r.Name
		case "require_approval":
			requireApproval = true
			if matchedRule == "" {
				matchedRule = r.Name
			}
		}
	}
	return false, requireApproval, matchedRule
}

func truncateText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func sandboxImageLabel(leased *client.Leased) string {
	class := defaultSandboxClass
	if leased != nil && strings.TrimSpace(leased.Class) != "" {
		class = strings.TrimSpace(leased.Class)
	}
	if leased != nil && strings.TrimSpace(leased.Runtime) != "" {
		return fmt.Sprintf("hanzo-sandbox:%s (%s)", class, strings.TrimSpace(leased.Runtime))
	}
	return "hanzo-sandbox:" + class
}

func (o ops) ensureSandbox(ctx context.Context, org string, eng *Engagement, class string, ttlSec int) (*client.Leased, error) {
	if o.s.State.sandboxLease == nil {
		return nil, zip.Errorf(503, "sandbox plane is not configured")
	}
	class = strings.ToLower(strings.TrimSpace(class))
	switch class {
	case "", "exec":
		class = defaultSandboxClass
	case "dev", "desktop", "browser":
	default:
		return nil, zip.ErrBadRequest("class must be exec|dev|desktop|browser")
	}
	if ttlSec <= 0 {
		ttlSec = defaultSandboxTTLSec
	}
	if ttlSec < 60 {
		ttlSec = 60
	}
	if ttlSec > 86400 {
		ttlSec = 86400
	}
	leased, err := o.s.State.sandboxLease(ctx, &client.LeaseIn{
		ID:     eng.SandboxID,
		Class:  class,
		TTLSec: ttlSec,
	})
	if err != nil {
		return nil, zip.Errorf(502, "provision sandbox: %v", err)
	}
	if leased == nil || strings.TrimSpace(leased.ID) == "" {
		return nil, zip.Errorf(502, "provision sandbox: empty sandbox id")
	}
	if leased.ID != eng.SandboxID {
		now := nowMS()
		if err := o.s.State.store.UpdateEngagementSandbox(ctx, org, eng.ID, leased.ID, now); err != nil {
			if errors.Is(err, errNotFound) {
				return nil, zip.ErrNotFound("engagement not found")
			}
			return nil, zip.Errorf(500, "save engagement sandbox: %v", err)
		}
		eng.SandboxID = leased.ID
		eng.UpdatedAt = now
	}
	return leased, nil
}

func (o ops) ensureOperatorTask(ctx context.Context, org string, eng Engagement) (string, error) {
	tasks, err := o.s.State.store.ListTasks(ctx, org, eng.ID)
	if err != nil {
		return "", err
	}
	if len(tasks) > 0 {
		return tasks[0].ID, nil
	}
	now := nowMS()
	task := Task{
		ID: newID("tsk"), Org: org, EngagementID: eng.ID,
		Title:  "Sandbox Operations: " + eng.Name,
		Goal:   "Execute scoped operator probes and verify findings against " + eng.Target,
		Status: "active", Phase: "recon", CreatedAt: now, UpdatedAt: now,
	}
	if err := o.s.State.store.SaveTask(ctx, task); err != nil {
		return "", err
	}
	root := GraphNode{
		ID: newID("nod"), Org: org, TaskID: task.ID, Kind: "goal",
		Label: task.Title, Detail: task.Goal, Status: "active", CreatedAt: now,
	}
	_ = o.s.State.store.SaveNode(ctx, root)
	return task.ID, nil
}

func parseCapturedHTTP(stdout, command, target string) (TrafficRecord, bool) {
	trimmed := strings.TrimSpace(stdout)
	if !strings.HasPrefix(trimmed, "HTTP/1.") && !strings.HasPrefix(trimmed, "HTTP/2") {
		return TrafficRecord{}, false
	}
	sep := "\r\n\r\n"
	idx := strings.Index(trimmed, sep)
	if idx < 0 {
		sep = "\n\n"
		idx = strings.Index(trimmed, sep)
	}
	headers := trimmed
	body := ""
	if idx >= 0 {
		headers = trimmed[:idx]
		body = trimmed[idx+len(sep):]
	}
	statusCode := 200
	firstLine := headers
	if nl := strings.IndexAny(headers, "\r\n"); nl >= 0 {
		firstLine = headers[:nl]
	}
	parts := strings.Fields(firstLine)
	if len(parts) >= 2 {
		if code, err := strconv.Atoi(parts[1]); err == nil && code >= 100 && code <= 599 {
			statusCode = code
		}
	}
	rawURL := target
	if !strings.Contains(rawURL, "://") && rawURL != "" {
		rawURL = "https://" + rawURL
	}
	for _, field := range strings.Fields(command) {
		clean := strings.Trim(field, `"'`)
		if strings.HasPrefix(clean, "http://") || strings.HasPrefix(clean, "https://") {
			rawURL = clean
			break
		}
	}
	method := "GET"
	upperCmd := strings.ToUpper(command)
	for _, verb := range []string{"POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"} {
		if strings.Contains(upperCmd, "-X "+verb) || strings.Contains(upperCmd, "--REQUEST "+verb) {
			method = verb
			break
		}
	}
	return TrafficRecord{
		Method:          method,
		URL:             rawURL,
		Host:            hostOfTarget(rawURL),
		StatusCode:      statusCode,
		RequestHeaders:  "Command: " + command,
		ResponseHeaders: headers,
		ResponseBody:    body,
	}, true
}

func (o ops) execInSandbox(ctx context.Context, org string, eng *Engagement, command, target, approvalID string) (Message, error) {
	if o.s.State.sandboxRun == nil {
		return Message{}, zip.Errorf(503, "sandbox execution plane is not configured")
	}
	if _, err := o.ensureSandbox(ctx, org, eng, defaultSandboxClass, defaultSandboxTTLSec); err != nil {
		return Message{}, err
	}
	started := time.Now()
	ran, err := o.s.State.sandboxRun(ctx, &client.RunIn{
		ID:         eng.SandboxID,
		Command:    command,
		TimeoutSec: defaultExecTimeoutSec,
	})
	if err != nil {
		return Message{}, zip.Errorf(502, "sandbox exec failed: %v", err)
	}
	if ran == nil {
		ran = &client.Ran{}
	}
	elapsedMS := int(time.Since(started).Milliseconds())
	stdout := truncateText(ran.Stdout, maxStoredOutputBytes)
	stderr := truncateText(ran.Stderr, maxStoredOutputBytes)

	taskID, _ := o.ensureOperatorTask(ctx, org, *eng)
	if taskID != "" {
		nodeStatus := "done"
		if ran.ExitCode != 0 {
			nodeStatus = "blocked"
		}
		detail := fmt.Sprintf("sandbox=%s target=%s exit=%d", eng.SandboxID, target, ran.ExitCode)
		if outPreview := strings.TrimSpace(stdout); outPreview != "" {
			detail += "\n" + truncateText(outPreview, 512)
		}
		if errPreview := strings.TrimSpace(stderr); errPreview != "" {
			detail += "\nstderr: " + truncateText(errPreview, 256)
		}
		_ = o.s.State.store.SaveNode(ctx, GraphNode{
			ID: newID("nod"), Org: org, TaskID: taskID, Kind: "action",
			Label: truncateText(command, 96), Detail: detail, Status: nodeStatus, CreatedAt: nowMS(),
		})
	}

	capturedTrafficID := ""
	if tr, ok := parseCapturedHTTP(stdout, command, target); ok {
		tr.ID = newID("trf")
		tr.Org = org
		tr.EngagementID = eng.ID
		tr.TaskID = taskID
		tr.LatencyMS = elapsedMS
		tr.CreatedAt = nowMS()
		if err := o.s.State.store.SaveTraffic(ctx, tr); err == nil {
			capturedTrafficID = tr.ID
		}
	}

	summary := fmt.Sprintf("Executed in isolated sandbox %s (exit %d).", eng.SandboxID, ran.ExitCode)
	if capturedTrafficID != "" {
		summary += fmt.Sprintf(" Captured verbatim HTTP traffic %s.", capturedTrafficID)
	}
	assistantMsg := Message{
		ID:           newID("msg"),
		Org:          org,
		EngagementID: eng.ID,
		Role:         "assistant",
		Content:      summary,
		Command:      command,
		Target:       target,
		Stdout:       stdout,
		Stderr:       stderr,
		ExitCode:     ran.ExitCode,
		ApprovalID:   approvalID,
		CreatedAt:    nowMS(),
	}
	if err := o.s.State.store.SaveMessage(ctx, assistantMsg); err != nil {
		return Message{}, zip.Errorf(500, "save assistant message: %v", err)
	}
	o.emitAudit(ctx, org, "cyber.sandbox.exec", "cyber.engagement", eng.ID, http.StatusOK)
	return assistantMsg, nil
}

func (o ops) planChat(ctx context.Context, eng Engagement, target, message string) (reply string, command string) {
	if o.s.State.aiChat != nil {
		planCtx, cancel := context.WithTimeout(ctx, chatPlanTimeout)
		defer cancel()
		sysPrompt := fmt.Sprintf(
			"You are Hanzo Cyber, a security assessment operator for engagement %q (primary target: %s, authorized scope: %s). "+
				"Respond ONLY with JSON: {\"reply\":\"concise operator response\",\"command\":\"optional single shell command to run inside the engagement sandbox, or empty string if no command is needed\"}. "+
				"Never target hosts outside the authorized scope.",
			eng.Name, eng.Target, strings.Join(eng.Scope, ", "),
		)
		reqBytes, _ := json.Marshal(map[string]any{
			"model": chatPlanModel,
			"messages": []map[string]string{
				{"role": "system", "content": sysPrompt},
				{"role": "user", "content": fmt.Sprintf("Target: %s\nRequest: %s", target, message)},
			},
			"temperature":     0,
			"max_tokens":      400,
			"response_format": map[string]string{"type": "json_object"},
		})
		if got, err := o.s.State.aiChat(planCtx, &client.ChatIn{Request: reqBytes}); err == nil && got != nil && got.Status == http.StatusOK {
			var chatResp struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			}
			if json.Unmarshal(got.Body, &chatResp) == nil && len(chatResp.Choices) > 0 {
				raw := strings.TrimSpace(chatResp.Choices[0].Message.Content)
				if i, j := strings.Index(raw, "{"), strings.LastIndex(raw, "}"); i >= 0 && j > i {
					raw = raw[i : j+1]
				}
				var planned struct {
					Reply   string `json:"reply"`
					Command string `json:"command"`
				}
				if json.Unmarshal([]byte(raw), &planned) == nil && (strings.TrimSpace(planned.Reply) != "" || strings.TrimSpace(planned.Command) != "") {
					return strings.TrimSpace(planned.Reply), strings.TrimSpace(planned.Command)
				}
			}
		}
	}
	return fmt.Sprintf("Recorded operator note for engagement %q (target: %s). Provide a `command` to execute directly inside your isolated sandbox.", eng.Name, target), ""
}

// ---- Typed Handlers ----

// health returns liveness status for the native Hanzo Cyber cloud subsystem.
func (o ops) health(_ context.Context, _ *noIn) (*cyberHealthView, error) {
	return &cyberHealthView{
		Status:  "ok",
		Flag:    BetaFlagKey,
		Backend: "hanzo-cloud",
	}, nil
}

// dashboard aggregates engagements, findings, verbatim proof coverage, risk-gate approvals, and traffic counts for the authenticated org.
func (o ops) dashboard(ctx context.Context, in *engagementFilter) (*dashboardView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	engs, err := o.s.State.store.ListEngagements(ctx, org)
	if err != nil {
		return nil, zip.Errorf(500, "list engagements: %v", err)
	}
	tasks, err := o.s.State.store.ListTasks(ctx, org, engID)
	if err != nil {
		return nil, zip.Errorf(500, "list tasks: %v", err)
	}
	findings, err := o.s.State.store.ListFindings(ctx, org, engID, "", "")
	if err != nil {
		return nil, zip.Errorf(500, "list findings: %v", err)
	}
	approvals, err := o.s.State.store.ListApprovals(ctx, org, engID, "pending")
	if err != nil {
		return nil, zip.Errorf(500, "list approvals: %v", err)
	}
	traffic, err := o.s.State.store.ListTraffic(ctx, org, engID, "")
	if err != nil {
		return nil, zip.Errorf(500, "list traffic: %v", err)
	}
	rules, err := o.s.State.store.ListRules(ctx, org, engID)
	if err != nil {
		return nil, zip.Errorf(500, "list rules: %v", err)
	}

	out := &dashboardView{
		Org:              org,
		Stage:            "alpha",
		Engagements:      len(engs),
		Tasks:            len(tasks),
		FindingsTotal:    len(findings),
		PendingApprovals: len(approvals),
		TrafficCount:     len(traffic),
		RulesCount:       len(rules),
	}
	for _, f := range findings {
		if f.Verified {
			out.FindingsVerified++
		}
		switch f.Severity {
		case "critical":
			out.Critical++
		case "high":
			out.High++
		case "medium":
			out.Medium++
		case "low":
			out.Low++
		}
	}
	if out.FindingsTotal > 0 {
		out.VerificationRate = (out.FindingsVerified * 100) / out.FindingsTotal
	}
	return out, nil
}

// listEngagements returns every authorized cyber engagement belonging to the caller's org.
func (o ops) listEngagements(ctx context.Context, _ *noIn) (*engagementList, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := o.s.State.store.ListEngagements(ctx, org)
	if err != nil {
		return nil, zip.Errorf(500, "list engagements: %v", err)
	}
	out := make([]engagementView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toEngagementView(r))
	}
	return &engagementList{Data: out}, nil
}

// createEngagement creates a new org-scoped cyber engagement workspace with explicit target scope.
func (o ops) createEngagement(ctx context.Context, in *createEngagementReq) (*engagementView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	target := strings.TrimSpace(in.Target)
	if name == "" || target == "" {
		return nil, zip.ErrBadRequest("name and target are required")
	}
	mode := strings.TrimSpace(in.Mode)
	if mode == "" {
		mode = "enclave"
	}
	scope := in.Scope
	if len(scope) == 0 {
		scope = []string{target}
	}
	now := nowMS()
	eng := Engagement{
		ID: newID("eng"), Org: org, Name: name, Target: target,
		Scope: scope, Mode: mode, Status: "active",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := o.s.State.store.SaveEngagement(ctx, eng); err != nil {
		return nil, zip.Errorf(500, "save engagement: %v", err)
	}
	o.emitAudit(ctx, org, "cyber.engagement.create", "cyber.engagement", eng.ID, http.StatusCreated)
	v := toEngagementView(eng)
	return &v, nil
}

// provisionSandbox provisions or resumes an isolated org-scoped sandbox for an engagement via the sandbox plane.
func (o ops) provisionSandbox(ctx context.Context, in *provisionSandboxReq) (*sandboxView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	eng, err := o.requireEngagement(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, err
	}
	leased, err := o.ensureSandbox(ctx, org, &eng, in.Class, in.TTLSec)
	if err != nil {
		return nil, err
	}
	o.emitAudit(ctx, org, "cyber.sandbox.provision", "cyber.engagement", eng.ID, http.StatusOK)
	status := strings.TrimSpace(leased.Status)
	if status == "" {
		status = "running"
	}
	return &sandboxView{
		EngagementID: eng.ID,
		SandboxID:    leased.ID,
		Status:       status,
		Image:        sandboxImageLabel(leased),
		Workdir:      leased.Workdir,
		CreatedAt:    eng.UpdatedAt,
	}, nil
}

// listMessages returns the chronological operator and assistant message transcript for an org-scoped engagement.
func (o ops) listMessages(ctx context.Context, in *engagementRef) (*messageList, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	eng, err := o.requireEngagement(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, err
	}
	rows, err := o.s.State.store.ListMessages(ctx, org, eng.ID)
	if err != nil {
		return nil, zip.Errorf(500, "list messages: %v", err)
	}
	out := make([]messageView, 0, len(rows))
	for _, m := range rows {
		out = append(out, toMessageView(m))
	}
	return &messageList{Data: out}, nil
}

// chatEngagement processes an operator prompt or sandbox command with scope enforcement, risk-gate approvals, and isolated sandbox execution.
func (o ops) chatEngagement(ctx context.Context, in *chatEngagementReq) (*chatEngagementRes, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	eng, err := o.requireEngagement(ctx, org, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, err
	}

	message := strings.TrimSpace(in.Message)
	command := strings.TrimSpace(in.Command)
	target := strings.TrimSpace(in.Target)
	approvalID := strings.TrimSpace(in.ApprovalID)
	if message == "" && command == "" && approvalID == "" {
		return nil, zip.ErrBadRequest("message, command, or approvalId is required")
	}

	approved := false
	if approvalID != "" {
		apr, err := o.s.State.store.GetApproval(ctx, org, approvalID)
		if errors.Is(err, errNotFound) || (err == nil && apr.EngagementID != eng.ID) {
			return nil, zip.ErrNotFound("approval not found")
		}
		if err != nil {
			return nil, zip.Errorf(500, "get approval: %v", err)
		}
		if apr.Status != "approved" && apr.Status != "always_allow" {
			return nil, zip.ErrForbidden("approval is not approved")
		}
		approved = true
		if command == "" {
			if strings.TrimSpace(apr.Command) != "" {
				command = strings.TrimSpace(apr.Command)
			} else {
				command = strings.TrimSpace(apr.Action)
			}
		}
		if target == "" {
			target = strings.TrimSpace(apr.Target)
		}
		if message == "" {
			message = "Execute approved command: " + command
		}
	}
	if target == "" {
		target = eng.Target
	}
	if message == "" {
		message = command
	}

	userMsg := Message{
		ID:           newID("msg"),
		Org:          org,
		EngagementID: eng.ID,
		Role:         "user",
		Content:      message,
		Command:      command,
		Target:       target,
		ApprovalID:   approvalID,
		CreatedAt:    nowMS(),
	}
	if err := o.s.State.store.SaveMessage(ctx, userMsg); err != nil {
		return nil, zip.Errorf(500, "save user message: %v", err)
	}

	rules, err := o.s.State.store.ListRules(ctx, org, eng.ID)
	if err != nil {
		return nil, zip.Errorf(500, "list rules: %v", err)
	}
	if !targetInScope(target, eng.Target, eng.Scope) {
		assistantMsg := Message{
			ID:           newID("msg"),
			Org:          org,
			EngagementID: eng.ID,
			Role:         "assistant",
			Content:      fmt.Sprintf("Blocked: target %q is outside authorized engagement scope (%s).", target, strings.Join(eng.Scope, ", ")),
			Command:      command,
			Target:       target,
			CreatedAt:    nowMS(),
		}
		if err := o.s.State.store.SaveMessage(ctx, assistantMsg); err != nil {
			return nil, zip.Errorf(500, "save assistant message: %v", err)
		}
		return &chatEngagementRes{
			UserMessage:      toMessageView(userMsg),
			AssistantMessage: toMessageView(assistantMsg),
			Status:           "blocked",
			SandboxID:        eng.SandboxID,
		}, nil
	}
	blockedByRule, requireApprovalByRule, ruleName := evaluateRules(rules, target)
	if blockedByRule {
		assistantMsg := Message{
			ID:           newID("msg"),
			Org:          org,
			EngagementID: eng.ID,
			Role:         "assistant",
			Content:      fmt.Sprintf("Blocked by intercept rule %q for target %q.", ruleName, target),
			Command:      command,
			Target:       target,
			CreatedAt:    nowMS(),
		}
		if err := o.s.State.store.SaveMessage(ctx, assistantMsg); err != nil {
			return nil, zip.Errorf(500, "save assistant message: %v", err)
		}
		return &chatEngagementRes{
			UserMessage:      toMessageView(userMsg),
			AssistantMessage: toMessageView(assistantMsg),
			Status:           "blocked",
			SandboxID:        eng.SandboxID,
		}, nil
	}

	plannedReply := ""
	if command == "" {
		plannedReply, command = o.planChat(ctx, eng, target, message)
	}

	if command == "" {
		assistantMsg := Message{
			ID:           newID("msg"),
			Org:          org,
			EngagementID: eng.ID,
			Role:         "assistant",
			Content:      plannedReply,
			Target:       target,
			CreatedAt:    nowMS(),
		}
		if err := o.s.State.store.SaveMessage(ctx, assistantMsg); err != nil {
			return nil, zip.Errorf(500, "save assistant message: %v", err)
		}
		return &chatEngagementRes{
			UserMessage:      toMessageView(userMsg),
			AssistantMessage: toMessageView(assistantMsg),
			Status:           "completed",
			SandboxID:        eng.SandboxID,
		}, nil
	}

	score, level, rationale := scoreRisk(command, target, "cyber-sandbox")
	if !approved && (score >= highRiskGateThreshold || requireApprovalByRule) {
		if requireApprovalByRule && score < highRiskGateThreshold {
			rationale = fmt.Sprintf("Risk gate: intercept rule %q requires human approval before execution on %s", ruleName, target)
		}
		taskID, _ := o.ensureOperatorTask(ctx, org, eng)
		apr := Approval{
			ID:           newID("apr"),
			Org:          org,
			EngagementID: eng.ID,
			TaskID:       taskID,
			Action:       command,
			Command:      command,
			Target:       target,
			Tool:         "cyber-sandbox",
			RiskScore:    score,
			RiskLevel:    level,
			Rationale:    rationale,
			Status:       "pending",
			CreatedAt:    nowMS(),
		}
		if err := o.s.State.store.SaveApproval(ctx, apr); err != nil {
			return nil, zip.Errorf(500, "save approval: %v", err)
		}
		if taskID != "" {
			_ = o.s.State.store.SaveNode(ctx, GraphNode{
				ID: newID("nod"), Org: org, TaskID: taskID, Kind: "hint",
				Label:     "Risk Gate: Approval Required",
				Detail:    fmt.Sprintf("Approval %s (%s, score %d/100): %s", apr.ID, apr.RiskLevel, apr.RiskScore, apr.Rationale),
				Status:    "pending",
				CreatedAt: nowMS(),
			})
		}
		assistantMsg := Message{
			ID:           newID("msg"),
			Org:          org,
			EngagementID: eng.ID,
			Role:         "assistant",
			Content:      fmt.Sprintf("Action held by risk gate (%s, score %d/100). %s. Approve %s to execute inside the engagement sandbox.", apr.RiskLevel, apr.RiskScore, apr.Rationale, apr.ID),
			Command:      command,
			Target:       target,
			ApprovalID:   apr.ID,
			CreatedAt:    nowMS(),
		}
		if err := o.s.State.store.SaveMessage(ctx, assistantMsg); err != nil {
			return nil, zip.Errorf(500, "save assistant message: %v", err)
		}
		o.emitAudit(ctx, org, "cyber.chat.approval_required", "cyber.approval", apr.ID, http.StatusOK)
		aprView := toApprovalView(apr)
		return &chatEngagementRes{
			UserMessage:      toMessageView(userMsg),
			AssistantMessage: toMessageView(assistantMsg),
			Approval:         &aprView,
			Status:           "pending_approval",
			SandboxID:        eng.SandboxID,
		}, nil
	}

	assistantMsg, err := o.execInSandbox(ctx, org, &eng, command, target, approvalID)
	if err != nil {
		return nil, err
	}
	return &chatEngagementRes{
		UserMessage:      toMessageView(userMsg),
		AssistantMessage: toMessageView(assistantMsg),
		Status:           "completed",
		SandboxID:        eng.SandboxID,
	}, nil
}

// listTasks returns cyber tasks belonging to the caller's org, optionally filtered by engagementId.
func (o ops) listTasks(ctx context.Context, in *engagementFilter) (*taskList, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	rows, err := o.s.State.store.ListTasks(ctx, org, engID)
	if err != nil {
		return nil, zip.Errorf(500, "list tasks: %v", err)
	}
	out := make([]taskView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toTaskView(r))
	}
	return &taskList{Data: out}, nil
}

// createTask creates a cyber task and initializes its root GOAL node in the reasoning graph.
func (o ops) createTask(ctx context.Context, in *createTaskReq) (*taskView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	title := strings.TrimSpace(in.Title)
	if engID == "" || title == "" {
		return nil, zip.ErrBadRequest("engagementId and title are required")
	}
	if _, err := o.requireEngagement(ctx, org, engID); err != nil {
		return nil, err
	}
	phase := strings.TrimSpace(in.Phase)
	if phase == "" {
		phase = "recon"
	}
	now := nowMS()
	task := Task{
		ID: newID("tsk"), Org: org, EngagementID: engID,
		Title: title, Goal: strings.TrimSpace(in.Goal),
		Status: "active", Phase: phase, CreatedAt: now, UpdatedAt: now,
	}
	if err := o.s.State.store.SaveTask(ctx, task); err != nil {
		return nil, zip.Errorf(500, "save task: %v", err)
	}
	root := GraphNode{
		ID: newID("nod"), Org: org, TaskID: task.ID, Kind: "goal",
		Label: task.Title, Detail: task.Goal, Status: "active", CreatedAt: now,
	}
	if err := o.s.State.store.SaveNode(ctx, root); err != nil {
		return nil, zip.Errorf(500, "save root node: %v", err)
	}
	v := toTaskView(task)
	return &v, nil
}

// getTaskGraph returns a task together with its ordered GOAL -> INTENT -> FINDING -> HINT reasoning graph.
func (o ops) getTaskGraph(ctx context.Context, in *taskRef) (*taskGraphView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	t, err := o.s.State.store.GetTask(ctx, org, strings.TrimSpace(in.ID))
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("task not found")
	}
	if err != nil {
		return nil, zip.Errorf(500, "get task: %v", err)
	}
	nodes, err := o.s.State.store.ListNodes(ctx, org, t.ID)
	if err != nil {
		return nil, zip.Errorf(500, "list nodes: %v", err)
	}
	nv := make([]graphNodeView, 0, len(nodes))
	for _, n := range nodes {
		nv = append(nv, toNodeView(n))
	}
	return &taskGraphView{Task: toTaskView(t), Nodes: nv}, nil
}

// addGraphNode appends an intent, finding, hint, or action node to a task's reasoning graph.
func (o ops) addGraphNode(ctx context.Context, in *addGraphNodeReq) (*graphNodeView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	t, err := o.s.State.store.GetTask(ctx, org, strings.TrimSpace(in.ID))
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("task not found")
	}
	if err != nil {
		return nil, zip.Errorf(500, "get task: %v", err)
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	switch kind {
	case "goal", "intent", "finding", "hint", "action":
	default:
		return nil, zip.ErrBadRequest("kind must be goal|intent|finding|hint|action")
	}
	label := strings.TrimSpace(in.Label)
	if label == "" {
		return nil, zip.ErrBadRequest("label is required")
	}
	parentID := strings.TrimSpace(in.ParentID)
	if parentID != "" {
		if _, err := o.s.State.store.GetNode(ctx, org, t.ID, parentID); err != nil {
			if errors.Is(err, errNotFound) {
				return nil, zip.ErrNotFound("parent node not found")
			}
			return nil, zip.Errorf(500, "get parent node: %v", err)
		}
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "active"
	}
	node := GraphNode{
		ID: newID("nod"), Org: org, TaskID: t.ID, Kind: kind,
		Label: label, Detail: strings.TrimSpace(in.Detail), Status: status,
		Severity: strings.TrimSpace(in.Severity), ParentID: parentID,
		CreatedAt: nowMS(),
	}
	if err := o.s.State.store.SaveNode(ctx, node); err != nil {
		return nil, zip.Errorf(500, "save node: %v", err)
	}
	v := toNodeView(node)
	return &v, nil
}

// listFindings returns org-scoped findings optionally filtered by engagementId, severity, and status.
func (o ops) listFindings(ctx context.Context, in *cyberFindingFilter) (*cyberFindingList, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	sev := strings.ToLower(strings.TrimSpace(in.Severity))
	if sev != "" && severityRank(sev) == 0 {
		return nil, zip.ErrBadRequest("severity must be critical|high|medium|low|info")
	}
	rows, err := o.s.State.store.ListFindings(ctx, org, engID, sev, strings.TrimSpace(in.Status))
	if err != nil {
		return nil, zip.Errorf(500, "list findings: %v", err)
	}
	out := make([]cyberFindingView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toFindingView(r))
	}
	return &cyberFindingList{Data: out}, nil
}

// createFinding records a security finding inside an authorized engagement.
func (o ops) createFinding(ctx context.Context, in *createFindingReq) (*cyberFindingView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	title := strings.TrimSpace(in.Title)
	if engID == "" || title == "" {
		return nil, zip.ErrBadRequest("engagementId and title are required")
	}
	if _, err := o.requireEngagement(ctx, org, engID); err != nil {
		return nil, err
	}
	taskID := strings.TrimSpace(in.TaskID)
	if taskID != "" {
		if _, err := o.requireTaskInEngagement(ctx, org, taskID, engID); err != nil {
			return nil, err
		}
	}
	trafficID := strings.TrimSpace(in.TrafficID)
	if trafficID != "" {
		if _, err := o.requireTrafficInEngagement(ctx, org, trafficID, engID); err != nil {
			return nil, err
		}
	}
	now := nowMS()
	f := Finding{
		ID: newID("fnd"), Org: org, EngagementID: engID, TaskID: taskID,
		Title: title, Severity: normalizeSeverity(in.Severity),
		Category: strings.TrimSpace(in.Category), CWE: strings.TrimSpace(in.CWE),
		MitreTechnique: strings.TrimSpace(in.MitreTechnique), MitreTactic: strings.TrimSpace(in.MitreTactic),
		Status: "open", Target: strings.TrimSpace(in.Target),
		EvidenceQuote: strings.TrimSpace(in.EvidenceQuote), TrafficID: trafficID,
		Remediation: strings.TrimSpace(in.Remediation), CreatedAt: now, UpdatedAt: now,
	}
	if err := o.s.State.store.SaveFinding(ctx, f); err != nil {
		return nil, zip.Errorf(500, "save finding: %v", err)
	}
	o.emitAudit(ctx, org, "cyber.finding.create", "cyber.finding", f.ID, http.StatusCreated)
	v := toFindingView(f)
	return &v, nil
}

// updateFinding updates a finding's status, bound traffic, evidence quote, or remediation text.
func (o ops) updateFinding(ctx context.Context, in *updateFindingReq) (*cyberFindingView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	f, err := o.s.State.store.GetFinding(ctx, org, strings.TrimSpace(in.ID))
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("finding not found")
	}
	if err != nil {
		return nil, zip.Errorf(500, "get finding: %v", err)
	}
	if st := strings.TrimSpace(in.Status); st != "" {
		switch st {
		case "open", "verified", "remediated", "false_positive":
			f.Status = st
		default:
			return nil, zip.ErrBadRequest("status must be open|verified|remediated|false_positive")
		}
	}
	if in.EvidenceQuote != "" {
		f.EvidenceQuote = strings.TrimSpace(in.EvidenceQuote)
		f.Verified = false
	}
	if trID := strings.TrimSpace(in.TrafficID); trID != "" {
		if _, err := o.requireTrafficInEngagement(ctx, org, trID, f.EngagementID); err != nil {
			return nil, err
		}
		f.TrafficID = trID
		f.Verified = false
	}
	if in.Remediation != "" {
		f.Remediation = strings.TrimSpace(in.Remediation)
	}
	f.UpdatedAt = nowMS()
	if err := o.s.State.store.SaveFinding(ctx, f); err != nil {
		return nil, zip.Errorf(500, "save finding: %v", err)
	}
	v := toFindingView(f)
	return &v, nil
}

// verifyFinding performs deterministic verbatim substring verification of a finding's evidenceQuote against its bound captured HTTP traffic record.
func (o ops) verifyFinding(ctx context.Context, in *verifyFindingReq) (*cyberFindingView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	f, err := o.s.State.store.GetFinding(ctx, org, strings.TrimSpace(in.ID))
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("finding not found")
	}
	if err != nil {
		return nil, zip.Errorf(500, "get finding: %v", err)
	}
	if strings.TrimSpace(in.TrafficID) != "" {
		f.TrafficID = strings.TrimSpace(in.TrafficID)
	}
	if strings.TrimSpace(in.EvidenceQuote) != "" {
		f.EvidenceQuote = strings.TrimSpace(in.EvidenceQuote)
	}
	if f.TrafficID == "" || f.EvidenceQuote == "" {
		return nil, zip.ErrBadRequest("trafficId and evidenceQuote are required for verbatim verification")
	}
	tr, err := o.requireTrafficInEngagement(ctx, org, f.TrafficID, f.EngagementID)
	if err != nil {
		return nil, err
	}

	corpus := tr.RequestHeaders + "\n" + tr.RequestBody + "\n" + tr.ResponseHeaders + "\n" + tr.ResponseBody
	if strings.Contains(corpus, f.EvidenceQuote) {
		f.Verified = true
		f.Status = "verified"
		f.VerificationNote = fmt.Sprintf("Verbatim substring confirmed in captured traffic %s (%s %s)", tr.ID, tr.Method, tr.URL)
	} else {
		f.Verified = false
		f.VerificationNote = fmt.Sprintf("Verification failed: exact evidenceQuote not present in traffic %s", tr.ID)
	}
	f.UpdatedAt = nowMS()
	if err := o.s.State.store.SaveFinding(ctx, f); err != nil {
		return nil, zip.Errorf(500, "save finding: %v", err)
	}
	o.emitAudit(ctx, org, "cyber.finding.verify", "cyber.finding", f.ID, http.StatusOK)
	v := toFindingView(f)
	return &v, nil
}

// listTraffic returns captured HTTP exchanges belonging to the caller's org.
func (o ops) listTraffic(ctx context.Context, in *trafficFilter) (*trafficList, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	rows, err := o.s.State.store.ListTraffic(ctx, org, engID, strings.TrimSpace(in.Host))
	if err != nil {
		return nil, zip.Errorf(500, "list traffic: %v", err)
	}
	out := make([]trafficView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toTrafficView(r))
	}
	return &trafficList{Data: out}, nil
}

// recordTraffic stores a captured HTTP exchange for inspection and verbatim finding proof binding.
func (o ops) recordTraffic(ctx context.Context, in *recordTrafficReq) (*trafficView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	rawURL := strings.TrimSpace(in.URL)
	if engID == "" || rawURL == "" {
		return nil, zip.ErrBadRequest("engagementId and url are required")
	}
	if _, err := o.requireEngagement(ctx, org, engID); err != nil {
		return nil, err
	}
	taskID := strings.TrimSpace(in.TaskID)
	if taskID != "" {
		if _, err := o.requireTaskInEngagement(ctx, org, taskID, engID); err != nil {
			return nil, err
		}
	}
	host := strings.TrimSpace(in.Host)
	if host == "" {
		if u, parseErr := url.Parse(rawURL); parseErr == nil {
			host = u.Hostname()
		}
	}
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = "GET"
	}
	statusCode := in.StatusCode
	if statusCode == 0 {
		statusCode = 200
	}
	tr := TrafficRecord{
		ID: newID("trf"), Org: org, EngagementID: engID, TaskID: taskID,
		Method: method, URL: rawURL, Host: host, StatusCode: statusCode,
		RequestHeaders: in.RequestHeaders, RequestBody: in.RequestBody,
		ResponseHeaders: in.ResponseHeaders, ResponseBody: in.ResponseBody,
		LatencyMS: in.LatencyMS, CreatedAt: nowMS(),
	}
	if err := o.s.State.store.SaveTraffic(ctx, tr); err != nil {
		return nil, zip.Errorf(500, "save traffic: %v", err)
	}
	v := toTrafficView(tr)
	return &v, nil
}

// listApprovals returns risk-scored action approvals for the caller's org.
func (o ops) listApprovals(ctx context.Context, in *approvalFilter) (*approvalList, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	rows, err := o.s.State.store.ListApprovals(ctx, org, engID, strings.TrimSpace(in.Status))
	if err != nil {
		return nil, zip.Errorf(500, "list approvals: %v", err)
	}
	out := make([]approvalView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toApprovalView(r))
	}
	return &approvalList{Data: out}, nil
}

// submitApproval evaluates a proposed cyber action with deterministic risk scoring and queues it for human approval.
func (o ops) submitApproval(ctx context.Context, in *submitApprovalReq) (*approvalView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	action := strings.TrimSpace(in.Action)
	target := strings.TrimSpace(in.Target)
	if engID == "" || action == "" || target == "" {
		return nil, zip.ErrBadRequest("engagementId, action, and target are required")
	}
	if _, err := o.requireEngagement(ctx, org, engID); err != nil {
		return nil, err
	}
	taskID := strings.TrimSpace(in.TaskID)
	if taskID != "" {
		if _, err := o.requireTaskInEngagement(ctx, org, taskID, engID); err != nil {
			return nil, err
		}
	}
	score, level, rationale := scoreRisk(action, target, in.Tool)
	a := Approval{
		ID: newID("apr"), Org: org, EngagementID: engID, TaskID: taskID,
		Action: action, Command: strings.TrimSpace(in.Command), Target: target, Tool: strings.TrimSpace(in.Tool),
		RiskScore: score, RiskLevel: level, Rationale: rationale,
		Status: "pending", CreatedAt: nowMS(),
	}
	if err := o.s.State.store.SaveApproval(ctx, a); err != nil {
		return nil, zip.Errorf(500, "save approval: %v", err)
	}
	o.emitAudit(ctx, org, "cyber.approval.submit", "cyber.approval", a.ID, http.StatusCreated)
	v := toApprovalView(a)
	return &v, nil
}

// decideApproval records a human Approve, Deny, or Always-Allow decision on a queued risk-gate approval.
func (o ops) decideApproval(ctx context.Context, in *decideApprovalReq) (*approvalView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	a, err := o.s.State.store.GetApproval(ctx, org, strings.TrimSpace(in.ID))
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("approval not found")
	}
	if err != nil {
		return nil, zip.Errorf(500, "get approval: %v", err)
	}
	dec := strings.ToLower(strings.TrimSpace(in.Decision))
	switch dec {
	case "approved", "denied", "always_allow":
	default:
		return nil, zip.ErrBadRequest("decision must be approved|denied|always_allow")
	}
	now := nowMS()
	a.Status = dec
	a.DecidedBy = o.actor(ctx, org)
	a.DecidedAt = now
	if err := o.s.State.store.SaveApproval(ctx, a); err != nil {
		return nil, zip.Errorf(500, "save approval: %v", err)
	}
	if dec == "always_allow" {
		_ = o.s.State.store.SaveRule(ctx, InterceptRule{
			ID: newID("rul"), Org: org, EngagementID: a.EngagementID,
			Name: "Always-Allow: " + a.Tool, MatchHost: a.Target, MatchPath: "/*",
			Action: "allow", Enabled: true, CreatedAt: now,
		})
	}
	if in.Execute && (dec == "approved" || dec == "always_allow") {
		cmd := strings.TrimSpace(a.Command)
		if cmd == "" && a.Tool == "cyber-sandbox" {
			cmd = strings.TrimSpace(a.Action)
		}
		if cmd != "" {
			eng, engErr := o.requireEngagement(ctx, org, a.EngagementID)
			if engErr != nil {
				return nil, engErr
			}
			if _, execErr := o.execInSandbox(ctx, org, &eng, cmd, a.Target, a.ID); execErr != nil {
				return nil, execErr
			}
		}
	}
	o.emitAudit(ctx, org, "cyber.approval."+dec, "cyber.approval", a.ID, http.StatusOK)
	v := toApprovalView(a)
	return &v, nil
}

// listRules returns scope and intercept governance rules for the caller's org.
func (o ops) listRules(ctx context.Context, in *engagementFilter) (*cyberRuleList, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	rows, err := o.s.State.store.ListRules(ctx, org, engID)
	if err != nil {
		return nil, zip.Errorf(500, "list rules: %v", err)
	}
	out := make([]cyberRuleView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toRuleView(r))
	}
	return &cyberRuleList{Data: out}, nil
}

// createRule adds a scope or intercept governance rule for the caller's org.
func (o ops) createRule(ctx context.Context, in *createRuleReq) (*cyberRuleView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, zip.ErrBadRequest("name is required")
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		action = "require_approval"
	}
	switch action {
	case "allow", "block", "require_approval", "tag":
	default:
		return nil, zip.ErrBadRequest("action must be allow|block|require_approval|tag")
	}
	host := strings.TrimSpace(in.MatchHost)
	if host == "" {
		host = "*"
	}
	path := strings.TrimSpace(in.MatchPath)
	if path == "" {
		path = "/*"
	}
	rule := InterceptRule{
		ID: newID("rul"), Org: org, EngagementID: engID,
		Name: name, MatchHost: host, MatchPath: path, Action: action,
		Enabled: true, CreatedAt: nowMS(),
	}
	if err := o.s.State.store.SaveRule(ctx, rule); err != nil {
		return nil, zip.Errorf(500, "save rule: %v", err)
	}
	v := toRuleView(rule)
	return &v, nil
}

// deleteRule removes an org-scoped intercept rule.
func (o ops) deleteRule(ctx context.Context, in *ruleRef) (*deleteRes, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	err = o.s.State.store.DeleteRule(ctx, org, id)
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("rule not found")
	}
	if err != nil {
		return nil, zip.Errorf(500, "delete rule: %v", err)
	}
	return &deleteRes{Deleted: true, ID: id}, nil
}

// attackMatrix projects the org's findings onto MITRE ATT&CK tactics and techniques.
func (o ops) attackMatrix(ctx context.Context, in *engagementFilter) (*attackMatrixView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	findings, err := o.s.State.store.ListFindings(ctx, org, engID, "", "")
	if err != nil {
		return nil, zip.Errorf(500, "list findings: %v", err)
	}
	tacticSet := map[string]bool{}
	techMap := map[string]*attackTechniqueView{}
	for _, f := range findings {
		tid := strings.TrimSpace(f.MitreTechnique)
		if tid == "" {
			tid = "T1595"
		}
		tactic := strings.TrimSpace(f.MitreTactic)
		if tactic == "" {
			tactic = "Discovery"
		}
		tacticSet[tactic] = true
		entry, ok := techMap[tid]
		if !ok {
			name := f.Category
			if name == "" {
				name = f.Title
			}
			entry = &attackTechniqueView{
				TechniqueID: tid, Tactic: tactic, Name: name, MaxSeverity: f.Severity,
			}
			techMap[tid] = entry
		}
		entry.FindingCount++
		if f.Verified {
			entry.VerifiedCount++
		}
		if severityRank(f.Severity) > severityRank(entry.MaxSeverity) {
			entry.MaxSeverity = f.Severity
		}
	}
	tactics := make([]string, 0, len(tacticSet))
	for t := range tacticSet {
		tactics = append(tactics, t)
	}
	sort.Strings(tactics)
	techs := make([]attackTechniqueView, 0, len(techMap))
	for _, v := range techMap {
		techs = append(techs, *v)
	}
	sort.Slice(techs, func(i, j int) bool {
		if severityRank(techs[i].MaxSeverity) != severityRank(techs[j].MaxSeverity) {
			return severityRank(techs[i].MaxSeverity) > severityRank(techs[j].MaxSeverity)
		}
		return techs[i].TechniqueID < techs[j].TechniqueID
	})
	return &attackMatrixView{Tactics: tactics, Techniques: techs}, nil
}

// courseOfAction computes prioritized Courses of Action ranked by severity and risk reduction.
func (o ops) courseOfAction(ctx context.Context, in *engagementFilter) (*coaView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	findings, err := o.s.State.store.ListFindings(ctx, org, engID, "", "")
	if err != nil {
		return nil, zip.Errorf(500, "list findings: %v", err)
	}
	items := make([]coaItemView, 0, len(findings))
	for _, f := range findings {
		if f.Status == "remediated" || f.Status == "false_positive" {
			continue
		}
		priority, reduction, effort := "P2", 45, "medium"
		switch f.Severity {
		case "critical":
			priority, reduction, effort = "P0", 92, "low"
		case "high":
			priority, reduction, effort = "P1", 76, "medium"
		case "low", "info":
			priority, reduction, effort = "P3", 20, "low"
		}
		summary := f.Remediation
		if summary == "" {
			summary = fmt.Sprintf("Patch %s on %s and re-run verbatim proof verification.", f.Title, f.Target)
		}
		items = append(items, coaItemView{
			ID: "coa_" + f.ID, Title: "Remediate: " + f.Title, Priority: priority,
			RiskReduction: reduction, Effort: effort, MitreTechnique: f.MitreTechnique,
			FindingIDs: []string{f.ID}, Summary: summary,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Priority != items[j].Priority {
			return items[i].Priority < items[j].Priority
		}
		return items[i].RiskReduction > items[j].RiskReduction
	})
	return &coaView{Data: items}, nil
}

// hardeningPosture evaluates enclave scope enforcement, verbatim proof coverage, and unresolved critical risk.
func (o ops) hardeningPosture(ctx context.Context, in *engagementFilter) (*hardeningView, error) {
	org, err := o.authorize(ctx)
	if err != nil {
		return nil, err
	}
	engID := strings.TrimSpace(in.EngagementID)
	if engID != "" {
		if _, err := o.requireEngagement(ctx, org, engID); err != nil {
			return nil, err
		}
	}
	findings, err := o.s.State.store.ListFindings(ctx, org, engID, "", "")
	if err != nil {
		return nil, zip.Errorf(500, "list findings: %v", err)
	}
	rules, err := o.s.State.store.ListRules(ctx, org, engID)
	if err != nil {
		return nil, zip.Errorf(500, "list rules: %v", err)
	}
	approvals, err := o.s.State.store.ListApprovals(ctx, org, engID, "pending")
	if err != nil {
		return nil, zip.Errorf(500, "list approvals: %v", err)
	}

	verifiedCount, openCrit := 0, 0
	for _, f := range findings {
		if f.Verified {
			verifiedCount++
		}
		if f.Severity == "critical" && f.Status != "remediated" && f.Status != "false_positive" {
			openCrit++
		}
	}
	scopeEnforced := len(rules) > 0
	score := 100
	if !scopeEnforced {
		score -= 20
	}
	score -= openCrit * 25
	if len(approvals) > 0 {
		score -= 10
	}
	if score < 0 {
		score = 0
	}

	checks := []hardeningCheckView{
		{
			ID: "chk_iam", Control: "Hanzo IAM (hanzo.ai) JWT & Tenant Isolation", Status: "pass",
			Detail: fmt.Sprintf("Every /v1/cyber operation authenticated via Hanzo IAM and scoped to org %q.", org),
		},
		{
			ID: "chk_scope", Control: "Rules of Engagement Scope & Intercept Guardrails",
			Status: map[bool]string{true: "pass", false: "warn"}[scopeEnforced],
			Detail: fmt.Sprintf("%d active scope/intercept governance rule(s) enforced.", len(rules)),
		},
		{
			ID: "chk_proof", Control: "Deterministic Verbatim Proof Verification",
			Status: map[bool]string{true: "pass", false: "warn"}[len(findings) == 0 || verifiedCount > 0],
			Detail: fmt.Sprintf("%d/%d finding(s) cryptographically/verbatim verified against captured HTTP traffic.", verifiedCount, len(findings)),
		},
		{
			ID: "chk_crit", Control: "Zero Unmitigated Critical Findings",
			Status: map[bool]string{true: "pass", false: "fail"}[openCrit == 0],
			Detail: fmt.Sprintf("%d unmitigated critical finding(s) remaining.", openCrit),
		},
		{
			ID: "chk_risk_gate", Control: "Human-in-the-Loop Risk Gate",
			Status: map[bool]string{true: "pass", false: "warn"}[len(approvals) == 0],
			Detail: fmt.Sprintf("%d high-risk action(s) currently held for operator approval.", len(approvals)),
		},
	}

	return &hardeningView{
		Score:            score,
		ScopeEnforced:    scopeEnforced,
		VerbatimVerified: verifiedCount,
		OpenCritical:     openCrit,
		Checks:           checks,
	}, nil
}
