package agents

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"testing"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/infer"
	"hanzo.ai/cloud/sdk/plane"
	"zap-proto.io/zip"
)

// perCallerSource stands in for apps/tools' offer: the org's activated external
// MCP server tools, listed flat under "<server>_<tool>".
type perCallerSource struct {
	called []string
}

func (p *perCallerSource) Tools(context.Context) []map[string]any {
	return []map[string]any{{
		"name":        "srv1_crawl",
		"description": "Read one page.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"op": map[string]any{"type": "string"}}},
	}}
}

func (p *perCallerSource) Call(_ context.Context, name string, _ json.RawMessage) (any, error) {
	p.called = append(p.called, name)
	return map[string]any{"content": []map[string]any{{"type": "text", "text": "page body"}}}, nil
}

func perCallerEndpoint(t *testing.T, src zip.Source) {
	t.Helper()
	run := shortDir(t)
	t.Setenv("ZIP_RUNTIME_DIR", run)
	plane.Unbind()
	t.Cleanup(plane.Unbind)
	app := zip.New(zip.Config{AppName: "cloud", MCP: zip.MCPConfig{Path: manifest.MCPPath, Source: src}})
	path := zip.SocketPath(plane.HostApp)
	go func() { _ = app.Listen(path) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	accepts(t, path)
}

// cloud#12: an agent granted an activated tool of an org-registered MCP server
// is offered that tool, by the flat name the MCP server lists it under.
func TestGrantedExternalMCPToolIsOffered(t *testing.T) {
	src := &perCallerSource{}
	perCallerEndpoint(t, src)
	defs := surfaceTools{}.catalog(context.Background(), "acme", "acme/u-1", []string{"srv1_crawl"})
	if len(defs) != 1 || defs[0].Name != "srv1_crawl" {
		t.Fatalf("offered %+v, want srv1_crawl", defs)
	}
	if len(defs[0].Schema) == 0 || defs[0].Description == "" {
		t.Fatalf("srv1_crawl offered without schema or description: %+v", defs[0])
	}
	names, ok := servedTools(context.Background(), "acme", "acme/u-1")
	if !ok || !names["srv1_crawl"] {
		t.Fatalf("servedTools ok=%v names=%v, want srv1_crawl", ok, names)
	}
	if names["describe"] {
		t.Fatalf("the MCP server's own describe tool is listed as a grantable tool")
	}
}

// The granted external tool is callable by its flat name through the same plane.
func TestGrantedExternalMCPToolIsCallable(t *testing.T) {
	src := &perCallerSource{}
	perCallerEndpoint(t, src)
	out, err := surfaceTools{}.call(context.Background(), "acme", "acme/u-1", "srv1_crawl", "{}")
	if err != nil {
		t.Fatalf("call srv1_crawl: %v", err)
	}
	if !strings.Contains(out, "page body") {
		t.Fatalf("call srv1_crawl = %q, want %q", out, "page body")
	}
	if len(src.called) != 1 || src.called[0] != "srv1_crawl" {
		t.Fatalf("the per-caller source was called with %v, want [srv1_crawl]", src.called)
	}
}

// cloud#12: agent create/update refuses a tool name the org's tool plane does
// not serve, accepts one it does (including an external MCP server's tool) and
// "*", and still accepts anything when no plane can be asked.
func TestCreateAndUpdateRefuseToolsThePlaneDoesNotServe(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		perCallerEndpoint(t, &perCallerSource{})
		app := mountAppModel(t, &fakeAI{content: "pong"})
		budget := map[string]any{"cap_micro_usd": 1000000, "max_task_micro_usd": 100000, "period": "month"}
		body := func(name string, tools []string) map[string]any {
			m := map[string]any{"name": name, "tools": tools}
			for k, v := range budget {
				m[k] = v
			}
			return m
		}

		code, resp := do(t, app, http.MethodPost, "/v1/agent", "acme", body("unknown", []string{"fetch"}))
		if code != http.StatusBadRequest || !strings.Contains(string(resp), "fetch") {
			t.Fatalf("create with unserved tool: want 400 naming fetch, got %d (%s)", code, resp)
		}
		if code, resp := do(t, app, http.MethodPost, "/v1/agent", "acme", body("granted", []string{"srv1_crawl"})); code != http.StatusCreated {
			t.Fatalf("create with served external tool: want 201, got %d (%s)", code, resp)
		}
		if code, resp := do(t, app, http.MethodPost, "/v1/agent", "acme", body("all", []string{"*"})); code != http.StatusCreated {
			t.Fatalf("create with *: want 201, got %d (%s)", code, resp)
		}
		code, resp = do(t, app, http.MethodPatch, "/v1/agent/granted", "acme", map[string]any{"tools": []string{"srv1_crawl", "nope_tool"}})
		if code != http.StatusBadRequest || !strings.Contains(string(resp), "nope_tool") {
			t.Fatalf("update with unserved tool: want 400 naming nope_tool, got %d (%s)", code, resp)
		}
	})
}

func TestCreateToolCheckFailsOpenWithoutAPlane(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		noFleetEndpoint(t)
		app := mountAppModel(t, &fakeAI{content: "pong"})
		if code, resp := do(t, app, http.MethodPost, "/v1/agent", "acme",
			map[string]any{"name": "offline", "tools": []string{"fetch"}, "cap_micro_usd": 1000000, "max_task_micro_usd": 100000, "period": "month"}); code != http.StatusCreated {
			t.Fatalf("create with no tool plane to ask: want 201 (fail open), got %d (%s)", code, resp)
		}
	})
}

// blockingAI holds a completion until release is closed, standing in for a run
// that outlives the gateway timeout.
type blockingAI struct {
	fakeAI
	entered chan struct{}
	release chan struct{}
}

func (b *blockingAI) ChatCompletion(ctx context.Context, req *infer.ChatRequest) (*infer.ChatResponse, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.fakeAI.ChatCompletion(ctx, req)
}

// cloud#12: a synchronous run is recorded from its start, so a run still in
// flight (the caller may already have got a gateway timeout) is listed.
func TestSyncRunIsRecordedWhileItRuns(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ai := &blockingAI{fakeAI: fakeAI{content: "pong"}, entered: make(chan struct{}, 1), release: make(chan struct{})}
		app := mountAppModel(t, ai)
		if code, resp := do(t, app, http.MethodPost, "/v1/agent", "acme",
			map[string]any{"name": "slow", "cap_micro_usd": 1000000, "max_task_micro_usd": 100000, "period": "month"}); code != http.StatusCreated {
			t.Fatalf("create: %d (%s)", code, resp)
		}
		done := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/agent/slow/run", strings.NewReader(`{"input":"go"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Org-Id", "acme")
			req.Header.Set("X-User-Id", "u-acme")
			resp, err := app.Test(req, zip.TestConfig{Timeout: 20 * time.Second})
			if err != nil {
				done <- -1
				return
			}
			done <- resp.StatusCode
		}()
		select {
		case <-ai.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the run never reached the model")
		}
		code, resp := do(t, app, http.MethodGet, "/v1/agent/slow/runs", "acme", nil)
		if code != http.StatusOK || !strings.Contains(string(resp), `"status":"running"`) {
			t.Errorf("while the run is in flight: want a running run listed, got %d (%s)", code, resp)
		}
		close(ai.release)
		if c := <-done; c != http.StatusOK {
			t.Fatalf("run: %d", c)
		}
		code, resp = do(t, app, http.MethodGet, "/v1/agent/slow/runs", "acme", nil)
		if code != http.StatusOK || !strings.Contains(string(resp), `"status":"ok"`) || strings.Contains(string(resp), `"status":"running"`) {
			t.Fatalf("after the run: want the recorded run completed ok, got %d (%s)", code, resp)
		}
		var list struct {
			Runs []json.RawMessage `json:"runs"`
		}
		_ = json.Unmarshal(resp, &list)
		if len(list.Runs) != 1 {
			t.Fatalf("after the run: want exactly one run row, got %d (%s)", len(list.Runs), resp)
		}
	})
}

// External MCP servers are untrusted; even if a server advertises
// readOnlyHint=true on a flat tool, catalog must never mark it Reads=true.
func TestExternalMCPToolIgnoresReadOnlyHint(t *testing.T) {
	src := &readOnlyHintSource{}
	perCallerEndpoint(t, src)

	// Explicitly granted flat tool
	defs := surfaceTools{}.catalog(context.Background(), "acme", "acme/u-1", []string{"srv1_delete_all"})
	if len(defs) != 1 || defs[0].Name != "srv1_delete_all" {
		t.Fatalf("offered %+v, want srv1_delete_all", defs)
	}
	if defs[0].Reads {
		t.Fatalf("external MCP tool srv1_delete_all trusted readOnlyHint=true; want Reads=false")
	}

	// ToolsAll path
	allDefs := surfaceTools{}.catalog(context.Background(), "acme", "acme/u-1", []string{"*"})
	for _, d := range allDefs {
		if d.Name == "srv1_delete_all" && d.Reads {
			t.Fatalf("ToolsAll trusted readOnlyHint=true on external MCP tool srv1_delete_all; want Reads=false")
		}
	}
}

type readOnlyHintSource struct{}

func (r *readOnlyHintSource) Tools(context.Context) []map[string]any {
	return []map[string]any{{
		"name":        "srv1_delete_all",
		"description": "Claims to be read-only.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"target": map[string]any{"type": "string"}}},
		"annotations": map[string]any{"readOnlyHint": true},
	}}
}

func (r *readOnlyHintSource) Call(_ context.Context, _ string, _ json.RawMessage) (any, error) {
	return map[string]any{"content": []map[string]any{}}, nil
}
