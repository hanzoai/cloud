// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.

package event

import (
	"maps"
	"net/http"

	"zap-proto.io/zip"
)

// reserved.go — what a browser may not state. A public key is in every page, so
// whatever it can write, anybody can write. Cloud's lenses, webhooks and ad
// destinations read these names and the revenue figure as facts about money.
// The org's secret key and Cloud itself (a peer on the plane) state them.
//
// Names a first-party page sends today are NOT here (order_completed,
// signup_completed, login_completed, checkout_*, identify).

// reservedNames are the billing moments only a server states. A name is matched
// as a webhook subscriber would receive it (subjectFor), so no spelling of one
// reaches its subscribers.
var reservedNames = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range []string{"order_refunded", "subscription_changed", "subscription_canceled",
		"invoice_created", "invoice_paid", "invoice_voided"} {
		m[subjectFor(n)] = true
	}
	return m
}()

// revenueKey is the figure the revenue lenses sum, whatever the event is named.
const revenueKey = "revenue"

// reserve drops the events whose name only a server may state, and takes the
// revenue figure off the rest, for every event the org's secret key did not
// admit. It returns what is left and how many it dropped.
func reserve(evs []CaptureEvent) ([]CaptureEvent, int) {
	out := make([]CaptureEvent, 0, len(evs))
	dropped := 0
	for _, e := range evs {
		if !e.vouched {
			if reservedNames[subjectFor(resolveName(routeOf(e), e))] {
				dropped++
				continue
			}
			e.Revenue = 0
			if _, ok := e.Properties[revenueKey]; ok {
				e.Properties = maps.Clone(e.Properties)
				delete(e.Properties, revenueKey)
			}
		}
		out = append(out, e)
	}
	return out, dropped
}

// errReserved answers a batch of which nothing landed because of reserve.
var errReserved = &zip.HTTPError{
	Status: http.StatusForbidden, Code: "reserved_event",
	Msg: "no event could be stored: these event names are written only with the organization's secret key",
}
