package session_test

import (
	"testing"
	"time"

	host "hanzo.ai/cloud/internal/session"
	"hanzo.ai/cloud/sdk/session"
)

func TestHostAndSDKShareReferencesAndGrants(t *testing.T) {
	var refs *session.RefTable = host.NewRefTable()
	who := host.Caller{Org: "tenant"}
	ref := refs.Issue("worker", who, time.Minute)
	ctx := session.WithRef(t.Context(), ref)
	if got, ok := refs.Resolve("worker", host.RefOf(ctx)); !ok || got != who {
		t.Fatal("host did not receive SDK request identity")
	}
	if _, ok := refs.Resolve("another", host.RefOf(ctx)); ok {
		t.Fatal("another app resolved the reference")
	}
	if host.RefOf(session.Detach(ctx)) != "" || session.RefOf(host.Detach(ctx)) != "" {
		t.Fatal("detached work retained a request")
	}
	if session.GrantOf(host.AsSystem(t.Context(), "a")) != "a" || host.GrantOf(session.AsSystem(t.Context(), "b")) != "b" {
		t.Fatal("system grant lost across packages")
	}
	refs.Revoke(ref)
	if _, ok := refs.Resolve("worker", host.RefOf(ctx)); ok {
		t.Fatal("revoked reference still valid")
	}
}
