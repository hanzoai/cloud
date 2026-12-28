// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package zap

import (
	"context"
	"net/http"
	"testing"

	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"

	cloud "hanzo.ai/cloud/sdk"
	iam "hanzo.ai/iam/pkg/model"
)

func BenchmarkZapMuxPing(b *testing.B) {
	m := New()
	sess := &Session{ID: 1, Org: "hanzo", Subject: "usr-z"}
	call := rpc.Call{Method: MethodPing, PromiseID: 1}
	push := func(uint32, uint32, []byte) error { return nil }
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s := sess
		resp, _ := m.dispatch(ctx, &s, call, push)
		if len(resp) == 0 {
			b.Fatal("empty ping response")
		}
	}
}

func BenchmarkZapMuxPublishNoSubs(b *testing.B) {
	m := New()
	payload := []byte("event-payload-0123456789abcdef")

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if m.Publish("hanzo", "tasks.updated", payload) == 0 {
			b.Fatal("zero seq")
		}
	}
}

func BenchmarkZapMuxGraphQLAndMCP(b *testing.B) {
	m := New()
	m.SetVerifier(stubVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"z-tok": {Subject: "usr-z", User: "usr-z", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
		},
	})
	app := zip.New(zip.Config{
		Logger:                luxlog.NewNoOpLogger(),
		DisableStartupMessage: true,
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
		MCP:                   zip.MCPConfig{Disabled: true},
	})
	app.Raw(http.MethodPost, GraphQLPath, func(c *zip.Ctx) error {
		return c.Bytes(http.StatusOK, []byte(`{"data":{"ok":true}}`))
	})
	app.Raw(http.MethodPost, MCPPath, func(c *zip.Ctx) error {
		return c.Bytes(http.StatusOK, []byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	})
	m.BindHostAdapters(app)
	_ = app.Build()

	sess := &Session{ID: 1, Org: "hanzo", Subject: "usr-z", Bearer: "z-tok"}
	gqlCall := rpc.Call{
		Method:    MethodGraphQL,
		PromiseID: 1,
		Payload:   EncodeGraphQLReqBin("query Q { zap { wireVersion } }", "Q", []byte(`{"a":1}`)),
	}
	mcpCall := rpc.Call{
		Method:    MethodMCP,
		PromiseID: 2,
		Payload:   EncodeMCPReqBin("tools/list", []byte(`{}`)),
	}
	ctx := context.Background()

	b.Run("GraphQL", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			body, status, err := m.Invoke(ctx, sess, gqlCall)
			if err != nil || status != http.StatusOK || len(body) == 0 {
				b.Fatalf("Invoke GraphQL: status=%d err=%v", status, err)
			}
		}
	})
	b.Run("MCP", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			body, status, err := m.Invoke(ctx, sess, mcpCall)
			if err != nil || status != http.StatusOK || len(body) == 0 {
				b.Fatalf("Invoke MCP: status=%d err=%v", status, err)
			}
		}
	})
}
