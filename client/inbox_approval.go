package client

// AutoInboxApprovalGate idempotently ensures one org- and payload-bound Inbox
// decision card exists for (org, Scope, Key) and — once a signed human org
// admin approves that exact card in Hanzo Inbox (/v1/auto/inbox/:id/approve) —
// atomically consumes the approval (approved -> consumed) for a single
// downstream side-effect execution (such as dispatching a customer email).
const AutoInboxApprovalGate = "auto_inbox_approval_gate"

// InboxApprovalGateIn requests an approval check/consumption for one bounded
// outbound action in the caller's acting organization.
type InboxApprovalGateIn struct {
	// Key is the deterministic idempotency key for this specific action instance
	// (e.g. "<orderId>:confirmation" or "<orderId>:tracking:<number>").
	Key string `json:"key" validate:"required"`
	// Scope is the exact authorized action identifier (e.g. "customer.message").
	Scope string `json:"scope" validate:"required"`
	// PayloadDigest is the SHA-256 hex digest of the exact canonical payload
	// awaiting approval (e.g. recipient + subject + body). Any mismatch against
	// the bound decision card is refused.
	PayloadDigest string `json:"payloadDigest" validate:"required"`
	// Title is the concise human-facing Inbox decision card headline.
	Title string `json:"title,omitempty"`
	// Summary explains the exact outbound action awaiting human review.
	Summary string `json:"summary,omitempty"`
	// Why explains the policy reason requiring human approval.
	Why string `json:"why,omitempty"`
	// Agent names the originating subsystem (e.g. "commerce").
	Agent string `json:"agent,omitempty"`
	// Metadata carries optional bounded display fields (e.g. recipient, subject).
	Metadata map[string]string `json:"metadata,omitempty"`
}

// InboxApprovalGateOut reports whether this call atomically consumed a human
// approval and therefore authorizes the caller to execute the side effect once.
type InboxApprovalGateOut struct {
	// Approved is true ONLY when this call atomically transitioned an approved
	// HIP-1452 record from approved -> consumed. Every pending, denied, expired,
	// or already-consumed call returns Approved=false.
	Approved bool `json:"approved"`
	// Status is the current authoritative approval state ("pending", "consumed",
	// "denied", or "expired").
	Status string `json:"status"`
	// CardID is the Inbox decision card ID (card_...) bound to this action.
	CardID string `json:"cardId,omitempty"`
	// ApprovalID is the authoritative automations_approvals ID (appr_...).
	ApprovalID string `json:"approvalId,omitempty"`
	// Created is true only when this call created a brand-new decision card.
	Created bool `json:"created,omitempty"`
	// DecidedBy is the signed human org-admin identity that approved the card.
	DecidedBy string `json:"decidedBy,omitempty"`
}
