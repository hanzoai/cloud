package client

// AutoInboxTodoSync upserts or auto-resolves one deduplicated, org- and
// scope-bound Inbox to-do card (for example, a missing required provider
// integration credential). Calling with Resolved=false creates at most one
// open todo card for (org, DedupeKey, Scope); calling with Resolved=true
// closes any open matching todo card once the prerequisite is satisfied.
const AutoInboxTodoSync = "auto_inbox_todo_sync"

// InboxTodoSyncIn carries one idempotent, org-scoped Inbox to-do card
// upsert or auto-resolution. The acting org is carried by the plane; the
// payload cannot choose another tenant.
type InboxTodoSyncIn struct {
	// DedupeKey stably identifies the recurring prerequisite inside the
	// caller's org (e.g. "provider-cred:cloudflare:edge").
	DedupeKey string `json:"dedupeKey" validate:"required"`
	// Scope binds the card to the exact remediation capability
	// (e.g. "provider.connect.cloudflare").
	Scope string `json:"scope" validate:"required"`
	// Action is the exact operator remediation command
	// (e.g. "hanzo provider connect cloudflare").
	Action string `json:"action,omitempty"`
	// Title is the concise Inbox card headline (required when Resolved is false).
	Title string `json:"title,omitempty"`
	// Summary explains what is unconfigured and its operational impact.
	Summary string `json:"summary,omitempty"`
	// Why explains why completing Action resolves the degraded state.
	Why string `json:"why,omitempty"`
	// Agent names the subsystem reporting the prerequisite (e.g. "projects/edge").
	Agent string `json:"agent,omitempty"`
	// Workspace optionally scopes the card to one workspace/project inside Org.
	Workspace string `json:"workspace,omitempty"`
	// Resolved auto-resolves any open matching todo card when true; when false,
	// idempotently ensures one open todo card exists.
	Resolved bool `json:"resolved,omitempty"`
}

// InboxTodoSyncOut reports the outcome of one Inbox to-do sync call.
type InboxTodoSyncOut struct {
	// CardID is the created, existing, or resolved Inbox card ID (empty if none open on resolve).
	CardID string `json:"cardId,omitempty"`
	// Status is the resulting attention status ("needs_you" or "answered").
	Status string `json:"status,omitempty"`
	// Created is true only when this call inserted a new open todo card.
	Created bool `json:"created"`
	// ResolvedCount is the number of open matching todo cards auto-resolved by this call.
	ResolvedCount int `json:"resolvedCount,omitempty"`
}
