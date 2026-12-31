// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// See the License for the specific language governing permissions and
// limitations under the License.

package provider

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zap-proto.io/zip"
)

// delivery is one Broadcast POST as OpenRouter sends it: OTLP/JSON carrying a
// generation span and the parent span it wraps that in. The attribute names are
// OpenRouter's own — gen_ai.* for the model, tokens and cost, openrouter.* for the
// identity the Identity category adds. gen_ai.usage.output_tokens is deliberately a
// bare NUMBER while its siblings are strings: OTLP's canonical int64 is a string and
// senders emit both, so one payload proves both decode.
const delivery = `{"resourceSpans":[{
 "resource":{"attributes":[{"key":"service.name","value":{"stringValue":"openrouter"}}]},
 "scopeSpans":[{"spans":[
  {"traceId":"4bf92f3577b34da6a3ce929d0e0e4736","spanId":"00f067aa0ba902b7","name":"chat",
   "startTimeUnixNano":"1767225600000000000","endTimeUnixNano":"1767225601000000000",
   "status":{"code":1},
   "attributes":[
    {"key":"gen_ai.request.model","value":{"stringValue":"anthropic/claude-sonnet-4.5"}},
    {"key":"gen_ai.response.model","value":{"stringValue":"anthropic/claude-sonnet-4.5"}},
    {"key":"gen_ai.usage.input_tokens","value":{"intValue":"1200"}},
    {"key":"gen_ai.usage.output_tokens","value":{"intValue":340}},
    {"key":"gen_ai.usage.total_tokens","value":{"intValue":"1540"}},
    {"key":"gen_ai.usage.input_tokens.cached","value":{"intValue":"1024"}},
    {"key":"gen_ai.usage.total_cost","value":{"doubleValue":0.013542}},
    {"key":"openrouter.api_key_name","value":{"stringValue":"agents-prod"}},
    {"key":"openrouter.provider_name","value":{"stringValue":"Anthropic"}},
    {"key":"user.id","value":{"stringValue":"z@hanzo.ai"}}
   ]},
  {"traceId":"4bf92f3577b34da6a3ce929d0e0e4736","spanId":"1a2b3c4d5e6f7081",
   "name":"Order Processing","startTimeUnixNano":"1767225599000000000",
   "attributes":[{"key":"trace.name","value":{"stringValue":"Order Processing"}}]}
 ]}]}]}`

func decodeDelivery(t *testing.T) otlp {
	t.Helper()
	var o otlp
	if err := json.Unmarshal([]byte(delivery), &o); err != nil {
		t.Fatalf("decode delivery: %v", err)
	}
	return o
}

// TestDeliveryBecomesAUsageRow is the whole point of the endpoint: a real Broadcast
// payload has to arrive in hanzo.cloud_usage as a row the money lenses already read
// — provider `openrouter` so GROUP BY provider finds it, the cost in the nano-USD
// money of record AND in the cents rendering that must agree with it, and the KEY
// THAT SPENT IT in `account`, which is the fact nothing else in the estate can
// supply. The whole row is compared, in openrouterInsert's column order, so a
// mapping that moves a value into the wrong column fails here rather than writing a
// plausible-looking lie into the ledger.
func TestDeliveryBecomesAUsageRow(t *testing.T) {
	o := decodeDelivery(t)
	spans := o.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 2 {
		t.Fatalf("decoded %d spans, want 2", len(spans))
	}
	// The clock only answers for a span that names no start; this one does, so a
	// distinctive `now` proves the span's own instant is what lands.
	now := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	row, ok := usageRow("hanzo", spans[0], now)
	if !ok {
		t.Fatal("the generation span was not metered")
	}
	// $0.013542 == 13_542_000 nano-USD == 1.3542 cents, which rounds to 1.
	want := []any{
		"00f067aa0ba902b7", time.Unix(0, 1767225600000000000).UTC(),
		"hanzo", "z@hanzo.ai", "hanzo",
		"anthropic/claude-sonnet-4.5", "openrouter", "00f067aa0ba902b7",
		uint32(1200), uint32(340), uint32(1540), uint32(1024),
		uint64(1), int64(13_542_000), int64(13_542_000), "usd",
		"success", "",
		"openrouter/agents-prod",
	}
	if !reflect.DeepEqual(row, want) {
		t.Fatalf("row mismatch\n got %#v\nwant %#v", row, want)
	}
	// The column list and the bound arguments are ONE fact written twice; a row that
	// is a value short of its statement is a runtime failure at the warehouse, which
	// is the worst place to find it.
	if n := strings.Count(openrouterInsert, "?"); n != len(want) {
		t.Fatalf("openrouterInsert binds %d values, the row has %d", n, len(want))
	}
	// The parent span names no model, carries no cost, and must not become a row.
	if _, ok := usageRow("hanzo", spans[1], now); ok {
		t.Error("a trace parent was metered as a generation")
	}
}

// book is a warehouse that remembers what it was given.
type book struct {
	mu   sync.Mutex
	rows map[string][]any // org/span id
}

func (b *book) ensure(context.Context) error { return nil }

func (b *book) held(_ context.Context, org string, ids []string) (map[string]bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]bool{}
	for _, id := range ids {
		if _, ok := b.rows[org+"/"+id]; ok {
			out[id] = true
		}
	}
	return out, nil
}

func (b *book) insert(_ context.Context, row []any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rows[row[4].(string)+"/"+row[0].(string)] = row
	return nil
}

func ledgerOf(t *testing.T) *book {
	t.Helper()
	b := &book{rows: map[string][]any{}}
	was := usage
	usage = b
	t.Cleanup(func() { usage = was })
	return b
}

// mint asks for org's webhook secret as an admin, or as a plain member.
func mint(t *testing.T, app *zip.App, org string, admin bool) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/provider/openrouter/webhook/secret", nil)
	req.Header.Set("X-Org-Id", org)
	req.Header.Set("X-User-Id", "u1")
	if admin {
		req.Header.Set("X-User-IsOrgAdmin", "true")
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out openrouterSecretOut
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.Secret
}

func secretOf(t *testing.T, app *zip.App, org string) string {
	t.Helper()
	code, secret := mint(t, app, org, true)
	if code != http.StatusCreated || secret == "" {
		t.Fatalf("mint %s = %d %q", org, code, secret)
	}
	return secret
}

// aged is the fixture with its generation started at.
func aged(at time.Time) string {
	return strings.ReplaceAll(delivery, "1767225600000000000", strconv.FormatInt(at.UnixNano(), 10))
}

// post drives one Broadcast delivery at the endpoint with headers.
func post(t *testing.T, app *zip.App, body string, headers ...string) (int, receipt) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, openrouterPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test POST %s: %v", openrouterPath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var r receipt
	b, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(b, &r)
	return resp.StatusCode, r
}

func TestWebhookSecretIsAccepted(t *testing.T) {
	app := newApp(t, newKMS(t))
	b := ledgerOf(t)
	secret := secretOf(t, app, "hanzo")

	code, r := post(t, app, aged(time.Now()), openrouterHeader, secret)
	if code != http.StatusOK || r.Stored != 1 || r.Dropped != 1 {
		t.Fatalf("delivery = %d %+v, want 200 stored 1 dropped 1", code, r)
	}
	if _, ok := b.rows["hanzo/00f067aa0ba902b7"]; !ok {
		t.Fatalf("the row was not filed under the secret's org: %v", b.rows)
	}
}

// TestKeysAndWrongSecretsAreRefused: no API key writes the ledger, a public one
// least of all, on either header; a secret that is not the sealed one is refused
// before the body is read.
func TestKeysAndWrongSecretsAreRefused(t *testing.T) {
	app := newApp(t, newKMS(t))
	b := ledgerOf(t)
	secret := secretOf(t, app, "hanzo")
	other := secretOf(t, app, "rival")
	// rival's random part under hanzo's name.
	grafted := secret[:strings.LastIndex(secret, "_")] + other[strings.LastIndex(other, "_"):]

	for _, h := range [][]string{
		nil,
		{"Authorization", "Bearer pk-project"},
		{openrouterHeader, "pk-project"},
		{"Authorization", "Bearer sk-server"},
		{openrouterHeader, "sk-server"},
		{openrouterHeader, secret + "0"},
		{openrouterHeader, grafted},
		{openrouterHeader, "orwh__"},
		{openrouterHeader, "orwh_" + hex.EncodeToString([]byte("nobody")) + "_00"},
		{"Authorization", "Bearer " + secret},
	} {
		if code, _ := post(t, app, "{not-json", h...); code != http.StatusUnauthorized {
			t.Errorf("headers %v = %d, want 401", h, code)
		}
	}
	if len(b.rows) != 0 {
		t.Fatalf("a refused delivery wrote %d rows", len(b.rows))
	}
}

func TestMintingReplacesAndNeedsAnAdmin(t *testing.T) {
	app := newApp(t, newKMS(t))
	ledgerOf(t)
	if code, secret := mint(t, app, "hanzo", false); code != http.StatusForbidden || secret != "" {
		t.Fatalf("a member minted: %d", code)
	}
	old := secretOf(t, app, "hanzo")
	fresh := secretOf(t, app, "hanzo")
	if code, _ := post(t, app, "", openrouterHeader, old); code != http.StatusUnauthorized {
		t.Fatalf("a replaced secret answered %d, want 401", code)
	}
	// Test Connection posts an empty payload and must get a 200.
	if code, r := post(t, app, "", openrouterHeader, fresh); code != http.StatusOK || r.Stored != 0 {
		t.Fatalf("empty payload = %d %+v, want 200 stored 0", code, r)
	}
}

// TestADeliveryIsTakenOnce: the same generation again writes nothing, moved in
// time or not, and an old or future one is never written.
func TestADeliveryIsTakenOnce(t *testing.T) {
	app := newApp(t, newKMS(t))
	b := ledgerOf(t)
	secret := secretOf(t, app, "hanzo")
	now := time.Now()

	for _, at := range []time.Time{now.Add(-openrouterMaxAge - time.Minute), now.Add(openrouterSkew + time.Hour)} {
		if _, r := post(t, app, aged(at), openrouterHeader, secret); r.Stored != 0 {
			t.Fatalf("a generation started %v was written", at)
		}
	}
	if _, r := post(t, app, aged(now.Add(-time.Hour)), openrouterHeader, secret); r.Stored != 1 {
		t.Fatalf("first delivery stored %d", r.Stored)
	}
	for _, body := range []string{aged(now.Add(-time.Hour)), aged(now)} {
		code, r := post(t, app, body, openrouterHeader, secret)
		if code != http.StatusOK || r.Stored != 0 || r.Dropped != 2 {
			t.Fatalf("replay = %d %+v, want 200 stored 0 dropped 2", code, r)
		}
	}
	if len(b.rows) != 1 {
		t.Fatalf("%d rows, want 1", len(b.rows))
	}
}
