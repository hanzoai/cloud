package auto

// approval.go — a waitpoint is a DECISION, and a decision is a record.
//
// `core.wait_for_approval` used to be a bare signal: any caller of
// POST /v1/auto/runs/:id/resume with any JSON body released it, and the caller
// that could do so was the run's own person — the automation's identity approving
// its own wait (hanzo-inc/cloud#1126, CBE-09). It is now an approval REQUEST that
// the workflow writes when it reaches the step, and that exactly one authorized
// human decides.
//
// WHAT AN APPROVAL IS BOUND TO. The record names the operation, the actor (the
// run's own identity: the person it was made as, else its flow's person), the org,
// the target (this flow, this run, this step), the parameters (the step's own input
// and the steps that run after it, which is the effect being approved), an
// expiry and the policy version in force. The approver is handed a digest of all
// of that (sha256 of the canonical JSON) and must present it back: a decision on
// anything else is refused. The workflow recomputes the same digest from the step
// it is parked on before it lets the effect run, so a record rewritten after the
// request releases nothing.
//
// WHO DECIDES (approverFor, the one place):
//
//   - a PERSON, as the identity boundary attested it — not an application, not a
//     delegated run token (act.sub), not a support session, not an API key;
//   - an admin of THIS org (X-User-IsOrgAdmin). Platform authority (Super) is not
//     org authority and is not enough; a step that names an `approver` narrows this
//     to that person, who must still be an admin of the org;
//   - never the requester: not the run's person, not who pressed Run, not the person
//     of the flow, and not the actor the record was written for.
//
// An unattested request (no boundary ran) decides nothing: the rule fails closed.
//
// THE DECISION IS ONE GUARDED UPDATE (DecideApproval): status still pending, not
// past its expiry, the policy version still in force, the digest the approver saw.
// The first decision wins; every later one is refused. The row, not the signal, is
// the authority: the signal only wakes the workflow, which re-reads the row.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// approvalOperation is what an approval of this step authorizes, in the op
// vocabulary of the audit trail.
const approvalOperation = "core.wait_for_approval"

const (
	// defaultApprovalTTL is how long a request stays open when its step does not say.
	defaultApprovalTTL = 24 * time.Hour
	// maxApprovalTTL bounds what a step may ask for.
	maxApprovalTTL = 7 * 24 * time.Hour
)

// approvalPolicyVersion is the version of THIS rule (who may decide, and what a
// decision is bound to). It is written into every request and checked at the
// decision and again by the workflow, so a request made under one rule is never
// honoured under another: raising it voids every approval still open. It is a
// package var ONLY so a test can state a new version; production never reassigns it.
var approvalPolicyVersion int64 = 1

// The states an approval is in. Only pending moves, and only once.
const (
	approvalPending  = "pending"
	approvalApproved = "approved"
	approvalDenied   = "denied"
	approvalExpired  = "expired"
)

// Approval is a request for a human's decision, as the table holds it.
type Approval struct {
	ID            string `json:"id"`
	Org           string `json:"-"`
	RunID         string `json:"runId"`
	Step          string `json:"step"`
	Operation     string `json:"operation"`
	Actor         string `json:"-"`
	Target        string `json:"target"`
	ParamsDigest  string `json:"paramsDigest"`
	PolicyVersion int64  `json:"policyVersion"`
	// Approver is the person the step names, or "" for any admin of the org.
	Approver string `json:"approver,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Status   string `json:"status"`
	// DecidedBy is who decided, "" while pending.
	DecidedBy string `json:"decidedBy,omitempty"`
	// Note is the approver's note, a JSON value, handed to the steps after the approval.
	Note      string `json:"-"`
	Created   int64  `json:"created"`
	ExpiresAt int64  `json:"expiresAt"`
	DecidedAt int64  `json:"decidedAt,omitempty"`
}

// approvalParams is what an approval is a decision ABOUT, in the one canonical
// form its digest is taken of: the step's own input, and every step that runs
// once it is approved — the effect, by name, connector, action and input.
type approvalParams struct {
	Input map[string]any `json:"input"`
	Then  []approvalThen `json:"then"`
}

type approvalThen struct {
	Name   string         `json:"name"`
	Piece  string         `json:"piece"`
	Action string         `json:"action"`
	Input  map[string]any `json:"input"`
}

// approvalTarget is the one thing an approval is for: this flow, this run, this step.
func approvalTarget(flowID, runID, step string) string {
	return "flows/" + flowID + "/runs/" + runID + "/steps/" + step
}

// approvalDigest is the sha256 of the canonical JSON of everything an approval is
// bound to. encoding/json writes map keys in sorted order, so equal content is equal
// bytes whatever order it was built in.
func approvalDigest(org, operation, actor, target string, step FlowStep, then []FlowStep) string {
	p := approvalParams{Input: step.Input, Then: make([]approvalThen, 0, len(then))}
	for _, s := range then {
		p.Then = append(p.Then, approvalThen{Name: s.Name, Piece: s.ProviderName, Action: s.ActionName, Input: s.Input})
	}
	b, _ := json.Marshal(struct {
		Org       string         `json:"org"`
		Operation string         `json:"operation"`
		Actor     string         `json:"actor"`
		Target    string         `json:"target"`
		Params    approvalParams `json:"params"`
	}{org, operation, actor, target, p})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// approvalTTL reads a step's `ttl_seconds`, bounded.
func approvalTTL(in map[string]any) time.Duration {
	var secs float64
	switch v := in["ttl_seconds"].(type) {
	case float64:
		secs = v
	case int:
		secs = float64(v)
	case int64:
		secs = float64(v)
	}
	d := time.Duration(secs * float64(time.Second))
	switch {
	case d <= 0:
		return defaultApprovalTTL
	case d > maxApprovalTTL:
		return maxApprovalTTL
	}
	return d
}
