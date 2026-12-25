package openapi

import (
	"maps"
	"slices"
)

// A PILOT'S OPERATIONS UNDER A GA CAPABILITY.
//
// A stage is a capability's (HIP-0139 §8), and a few operations of a ga
// capability are still a pilot's: served in every environment, refused outside
// the pilot, and in no generated client. [Compose] marks each one alpha, which
// keeps it in the internal document and out of the public one.
//
// An entry is "METHOD /path" at the address the document publishes.
// TestPilotOperationsReachOnlyThePrivateDocument holds each one to an operation
// the internal document carries and the public one does not. An operation that
// becomes the contract leaves this set in the same change.
var piloted = map[string]bool{
	"DELETE /v1/link/activity":       true,
	"GET /v1/link/activity/summary":  true,
	"POST /v1/link/activity":         true,
	"POST /v1/link/activity/consent": true,
}

// Piloted reports the pilot operations, as "METHOD /path".
func Piloted() []string { return slices.Sorted(maps.Keys(piloted)) }
