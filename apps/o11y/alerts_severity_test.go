// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package o11y

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// An alert that is for nobody, as it arrives.
const quietPayload = `{
  "receiver": "watchdog-sink",
  "status": "firing",
  "alerts": [
    {"status":"firing",
     "labels":{"alertname":"HanzoQuiet","severity":"none","brand":"hanzo"},
     "annotations":{"summary":"for the record"}}
  ]
}`

// Both kinds in one batch, as a receiver every rule broadcasts to receives them.
const mixedPayload = `{
  "receiver": "hanzo-critical",
  "status": "firing",
  "alerts": [
    {"status":"firing",
     "labels":{"alertname":"HanzoQuiet","severity":"none"},
     "annotations":{"summary":"for the record"}},
    {"status":"firing",
     "labels":{"alertname":"HanzoServiceDown","severity":"critical","service":"help"},
     "annotations":{"summary":"help has failed its health probe for 5m"}}
  ]
}`

// sent counts what reached a human, and keeps the text.
func sent(t *testing.T) *[]string {
	t.Helper()
	texts := &[]string{}
	swapEgress(t, egress{name: "test", send: func(_ context.Context, text string) error {
		*texts = append(*texts, text)
		return nil
	}})
	return texts
}

// A rule whose severity is none is recorded and reaches nobody.
func TestSeverityNoneIsRecordedAndPagesNobody(t *testing.T) {
	a := alertsApp(t)
	texts := sent(t)

	code, body := post(t, a, "/v1/o11y/alerts/hanzo-slack", quietPayload)
	if code != http.StatusOK || body != "ok" {
		t.Fatalf("got %d %q, want 200 ok", code, body)
	}
	if len(*texts) != 0 {
		t.Fatalf("a severity none alert reached a human: %q", *texts)
	}
	_, ring := getAdmin(t, a, "/v1/o11y/alerts/last")
	if !strings.Contains(ring, "ALERT-RECEIVED") || strings.Contains(ring, "ALERT-DELIVERED") {
		t.Fatalf("the ring must hold the receipt and no delivery:\n%s", ring)
	}
}

// One batch can carry one beside a real page. The page goes out alone.
func TestAMixedBatchPagesOnlyTheRealAlerts(t *testing.T) {
	a := alertsApp(t)
	texts := sent(t)

	code, body := post(t, a, "/v1/o11y/alerts/hanzo-slack", mixedPayload)
	if code != http.StatusOK {
		t.Fatalf("mixed: got %d %q", code, body)
	}
	if len(*texts) != 1 {
		t.Fatalf("pages sent = %d, want 1", len(*texts))
	}
	page := (*texts)[0]
	if !strings.Contains(page, "HanzoServiceDown") || strings.Contains(page, "HanzoQuiet") {
		t.Fatalf("the page must carry the real alert alone:\n%s", page)
	}
	if !strings.Contains(page, "1 alert(s)") {
		t.Fatalf("the page counts the quiet one:\n%s", page)
	}
}
