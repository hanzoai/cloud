package client

// CiRunRecord records one completed forge Actions run in the caller's org.
//
// The provider app verifies the forge's signed delivery and tells ci here; ci's
// own reconciler reads the same fact from the forge. Both arrive as this one op,
// so a run reported twice, by either path, is one event.
const CiRunRecord = "ci_run_record"

// CiRunIn is one completed run as the forge reported it. The org is the
// caller's plane identity, never a field, so one org's delivery can never
// record a run into another's ledger.
type CiRunIn struct {
	// Repo is the repository on the forge, owner/name.
	Repo string `json:"repo" validate:"required"`
	// Run is the run's id on the forge.
	Run int64 `json:"run" validate:"required"`
	// Attempt counts re-runs of the same run, from 1. Zero reads as 1.
	Attempt int `json:"attempt,omitempty"`
	// Workflow is the workflow file that ran.
	Workflow string `json:"workflow,omitempty"`
	// Event is what started the run: push, pull_request, schedule.
	Event string `json:"event,omitempty"`
	// Ref is the short ref the run was started on.
	Ref string `json:"ref,omitempty"`
	// Commit is the full commit the run checked out.
	Commit string `json:"commit" validate:"required"`
	// Conclusion is how the run ended: success, failure, cancelled, skipped.
	Conclusion string `json:"conclusion" validate:"required"`
	// Actor is the forge login that started it.
	Actor string `json:"actor,omitempty"`
	// URL is the run's page on the forge.
	URL string `json:"url,omitempty"`
	// CompletedAt is when the run ended, in unix seconds.
	CompletedAt int64 `json:"completedAt,omitempty"`
	// Delivery is the forge's id for the delivery that carried this report, when
	// one did. A delivery id seen before is a replay and changes nothing.
	Delivery string `json:"delivery,omitempty"`
	// Provenance says how the report was authenticated: "webhook" for a delivery
	// whose HMAC signature verified, "reconcile" for a read made with the
	// deployment's own IAM identity.
	Provenance string `json:"provenance" validate:"required"`
}

// CiRunRecorded answers a report.
type CiRunRecorded struct {
	// Key is the event's idempotency key: repo, run id and attempt.
	Key string `json:"key"`
	// Fresh is true when this report created the event, false when the event
	// already existed (a redelivery, or the other path got there first).
	Fresh bool `json:"fresh"`
	// Replay is true when the delivery id had been seen.
	Replay bool `json:"replay,omitempty"`
}
