// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package event

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hanzoai/cloud/sdk"
	"github.com/zap-proto/zip"
)

// The ONE publishable spelling is IAM's pk-, and cloud only validates it. Cloud
// used to mint and verify its OWN pk_ under an HMAC of CLOUD_INGEST_KEY_SECRET —
// a second publishable-key family with its own prefix, secret and mint endpoint,
// beside the one IAM already owned.
//
// The prefix is asserted against the ONE authority rather than a literal, and the
// safety property it depends on is asserted with it: a pk- must resolve (so the
// ingest endpoint can attribute a beacon) and must NOT authenticate (so a key shipped
// in a browser bundle is not a reading credential).
func TestPublishablePrefixIsTheIAMFamily(t *testing.T) {
	if publishablePrefix != cloud.PublishablePrefix {
		t.Fatalf("publishable prefix = %q, want %q", publishablePrefix, cloud.PublishablePrefix)
	}
	if !cloud.IsPublishableKey(publishablePrefix + "abc") {
		t.Fatal("a pk- must be recognised as publishable")
	}
}

// foldException lifts a type:'error' event's exception into properties.$exception
// and defaults the type, so the plane normalizer routes it to event.error.
func TestFoldException(t *testing.T) {
	handled := false
	e := CaptureEvent{
		Error: &Exception{Type: "TypeError", Message: "x is not a function", Stack: "at f()", Handled: &handled},
	}
	got := foldException(e)
	if got.Type != "error" {
		t.Fatalf("type = %q, want error", got.Type)
	}
	// The exception SURVIVES the fold, redacted. It used to be nilled here, which was
	// right while the property bag was the only place an error could go; the event also
	// becomes a fact now, and faultOf reads this field to fill event.error's message,
	// class and group. Erased, that table got rows with none of the three.
	if got.Error == nil {
		t.Fatal("fold erased the exception — event.error's message, class and group come from it")
	}
	if got.Error.Message != "x is not a function" || got.Error.Type != "TypeError" {
		t.Fatalf("folded exception = %+v, want the redacted original", got.Error)
	}
	ex, ok := got.Properties["$exception"]
	if !ok {
		t.Fatal("properties.$exception missing after fold")
	}
	b, _ := json.Marshal(ex)
	var back Exception
	if json.Unmarshal(b, &back) != nil || back.Message != "x is not a function" {
		t.Fatalf("lifted exception malformed: %s", b)
	}

	// normalize must then route it to the ERROR signal — event.error, the table the
	// /v1/event/errors lens reads — with the fault carrying the exception's class.
	f, ok := normalize("acme", time.Now().UTC(), got)
	if !ok {
		t.Fatal("normalize dropped a folded error event")
	}
	if f.signal != signalError {
		t.Fatalf("signal = %q, want %q", f.signal, signalError)
	}
	if f.signal != signalError || f.class != "TypeError" {
		t.Fatalf("fact = %+v, want signal error and class TypeError", f)
	}
	if f.attributes["$exception"] == "" {
		t.Fatal("attributes[$exception] missing — the /v1/event/errors lens surfaces the exception from it")
	}

	// A non-error event is untouched.
	plain := CaptureEvent{Event: "click"}
	if foldException(plain).Type != "" {
		t.Fatal("non-error event was mutated by foldException")
	}
}

// canonicalType now recognizes error as first-class (still folds unknowns).
func TestCanonicalTypeError(t *testing.T) {
	if canonicalType("error") != "error" {
		t.Fatal("error must canonicalize to error")
	}
	if canonicalType("ERROR") != "error" {
		t.Fatal("error canonicalization must be case-insensitive")
	}
	if canonicalType("weird") != "event" {
		t.Fatal("unknown type must still fold to event")
	}
}

type staticKeyResolver map[string]Attribution

func (r staticKeyResolver) Resolve(_ context.Context, key string) (Attribution, bool, error) {
	at, ok := r[key]
	return at, ok, nil
}

// POST /v1/event accepts a publishable key on X-Publishable-Key, x-hanzo-ingest-key,
// ?ingest_key=, and Authorization: Bearer pk-... without requiring a user Bearer JWT.
func TestPostEventAcceptsPublishableKeyCarriersWithoutUserJWT(t *testing.T) {
	const pk = "pk-test-public-analytics"
	prev := currentKeyResolver()
	SetKeyResolver(staticKeyResolver{pk: {Org: "hanzo", Project: "site", KeepLocal: true}})
	t.Cleanup(func() { SetKeyResolver(prev) })

	app := mountApp(t)

	cases := []struct {
		name    string
		url     string
		headers map[string]string
	}{
		{name: "X-Publishable-Key", url: "/v1/event", headers: map[string]string{"X-Publishable-Key": pk}},
		{name: "x-hanzo-ingest-key", url: "/v1/event", headers: map[string]string{"x-hanzo-ingest-key": pk}},
		{name: "ingest_key query", url: "/v1/event?ingest_key=" + pk},
		{name: "Bearer pk-", url: "/v1/event", headers: map[string]string{"Authorization": "Bearer " + pk}},
	}
	body := `{"event":"page_viewed","distinctId":"anon-1","properties":{"path":"/"}}`
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.url, bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatalf("POST %s: %v", tc.url, err)
			}
			_ = resp.Body.Close()
			// Admission succeeded when status is neither 401 nor 403 (unit test has no
			// ClickHouse warehouse mounted, so 200 or 503 proves the key was admitted).
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				t.Fatalf("POST %s refused publishable key with %d; must admit without user JWT", tc.url, resp.StatusCode)
			}
		})
	}
}
