// Copyright © 2026 Hanzo AI. MIT License.

package zapmux

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"

	cloud "hanzo.ai/cloud/sdk"
	iam "hanzo.ai/iam/pkg/model"
)

// TestUnifiedFiveAdaptersBindGraphQLAndMCP verifies that MethodGraphQL (0x0020)
// and MethodMCP (0x0021) tunnel cleanly over binary `/v1/zap` into the host's
// mounted `/v1/graphql` and `/v1/mcp` adapters carrying the validated IAM bearer.
func TestUnifiedFiveAdaptersBindGraphQLAndMCP(t *testing.T) {
	m := New()
	m.SetVerifier(stubVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"z-tok": {Subject: "usr-z", User: "usr-z", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
		},
	})

	app := zip.New(zip.Config{Logger: luxlog.New("test")})

	// Mount test `/v1/graphql` and `/v1/mcp` host endpoints that echo auth + Describe().
	app.Raw(http.MethodPost, GraphQLPath, func(c *zip.Ctx) error {
		auth := string(c.Fiber().Request().Header.Peek("Authorization"))
		if auth != "Bearer z-tok" {
			return c.Fiber().Status(http.StatusUnauthorized).SendString("missing bearer")
		}
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(c.Fiber().Body(), &req)
		return c.JSON(http.StatusOK, map[string]any{
			"data": map[string]any{
				"zap":   m.Describe(),
				"query": req.Query,
			},
		})
	})

	app.Raw(http.MethodPost, MCPPath, func(c *zip.Ctx) error {
		auth := string(c.Fiber().Request().Header.Peek("Authorization"))
		if auth != "Bearer z-tok" {
			return c.Fiber().Status(http.StatusUnauthorized).SendString("missing bearer")
		}
		var req struct {
			JSONRPC string `json:"jsonrpc"`
			ID      any    `json:"id"`
			Method  string `json:"method"`
		}
		_ = json.Unmarshal(c.Fiber().Body(), &req)
		return c.JSON(http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"method": req.Method,
				"tools":  []string{"science.runs.list", "fleet.devices.list"},
			},
		})
	})

	m.Mount(app)
	m.BindHostAdapters(app)

	// 1. Invoke GraphQL natively over binary POST /v1/zap (MethodGraphQL = 0x0020)
	gqlEnv := rpc.BuildRequest(rpc.Call{
		Method:    MethodGraphQL,
		PromiseID: 10,
		Cap:       []byte("z-tok"),
		Payload:   EncodeGraphQLReqBin("{ zap { wireVersion endpoints { zap ws sse graphql mcp } } }", "", nil),
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://cloud"+Path, bytes.NewReader(gqlEnv))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", ContentType)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("POST /v1/zap MethodGraphQL: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	rpcResp, err := rpc.ParseResponse(raw)
	if err != nil || rpcResp.Status != http.StatusOK || rpcResp.PromiseID != 10 {
		t.Fatalf("MethodGraphQL rpc resp: %+v err=%v", rpcResp, err)
	}
	if !strings.Contains(string(rpcResp.Body), `"/v1/graphql"`) || !strings.Contains(string(rpcResp.Body), `"/v1/mcp"`) {
		t.Fatalf("MethodGraphQL body missing endpoints: %s", rpcResp.Body)
	}

	// 2. Invoke MCP natively over binary POST /v1/zap (MethodMCP = 0x0021)
	mcpEnv := rpc.BuildRequest(rpc.Call{
		Method:    MethodMCP,
		PromiseID: 11,
		Cap:       []byte("z-tok"),
		Payload:   EncodeMCPReqBin("tools/list", []byte(`{}`)),
	})
	req2, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://cloud"+Path, bytes.NewReader(mcpEnv))
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Content-Type", ContentType)
	resp2, err := app.Test(req2)
	if err != nil {
		t.Fatalf("POST /v1/zap MethodMCP: %v", err)
	}
	raw2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	rpcResp2, err := rpc.ParseResponse(raw2)
	if err != nil || rpcResp2.Status != http.StatusOK || rpcResp2.PromiseID != 11 {
		t.Fatalf("MethodMCP rpc resp: %+v err=%v", rpcResp2, err)
	}
	if !strings.Contains(string(rpcResp2.Body), `"science.runs.list"`) {
		t.Fatalf("MethodMCP body missing tools: %s", rpcResp2.Body)
	}
}
