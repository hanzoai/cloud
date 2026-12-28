// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package client_test

import (
	"context"
	"net/http"
	"testing"

	"hanzo.ai/cloud/sdk/zap"
)

// TestGraphDispatchesZapRegisteredOperationDirectly proves that when a GraphQL
// operation is registered on zap.Default().HandleDirect, client/graph.go
// resolves it natively in-process with zero fasthttp relay or child hop.
func TestGraphDispatchesZapRegisteredOperationDirectly(t *testing.T) {
	c := echo(t, `{"assertions":[{"value":"from-http-child"}]}`)
	g := endpointTo(t, "graph", c.addr)

	var seenOrg string
	var seenEntity any
	zap.Default().HandleDirect("graphRead", func(_ context.Context, kind string, args map[string]any, headers http.Header) (any, error) {
		seenOrg = headers.Get("X-Org-Id")
		seenEntity = args["entity"]
		return map[string]any{
			"assertions": []any{
				map[string]any{"value": "from-zap-direct-" + kind},
			},
		}, nil
	})
	t.Cleanup(func() { zap.Default().HandleDirect("graphRead", nil) })

	res := run(t, g, `{ graphRead(entity: "acme/svc/zap") { assertions { value } } }`, nil)
	if len(res.Errors) > 0 {
		t.Fatalf("graphRead direct: %v", res.Errors)
	}
	if seenOrg != "acme" || seenEntity != "acme/svc/zap" {
		t.Fatalf("direct handler saw org=%q entity=%v", seenOrg, seenEntity)
	}

	// Child HTTP echo server must NEVER be contacted when ZAP direct handler handled the op.
	c.mu.Lock()
	calls := len(c.calls)
	c.mu.Unlock()
	if calls != 0 {
		t.Fatalf("expected 0 fasthttp/child calls, got %d", calls)
	}

	gr, _ := res.Data["graphRead"].(map[string]any)
	rows, _ := gr["assertions"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["value"] != "from-zap-direct-query" {
		t.Fatalf("unexpected direct response: %+v", res.Data)
	}
}
