package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
)

// ErrDynamicToolNotFound signals that a DynamicProvider does not own the
// requested tool name for the caller's org, allowing the MCP router to try the
// next provider or return -32602.
var ErrDynamicToolNotFound = errors.New("mcp: dynamic tool not found")

// DynamicTool is one tenant-scoped MCP tool descriptor projected into /v1/mcp
// at request time (for example, tools discovered from a registered kind="mcp"
// plugin).
type DynamicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// DynamicProvider projects tenant-scoped remote MCP tools into the host's ONE
// /v1/mcp server and dispatches calls to them with KMS-backed credentials.
type DynamicProvider interface {
	ListDynamic(ctx context.Context, org string) ([]DynamicTool, error)
	CallDynamic(ctx context.Context, org, name string, args json.RawMessage) (any, error)
}

var (
	dynMu        sync.RWMutex
	dynProviders = map[string]DynamicProvider{}
)

// RegisterDynamic registers a named tenant-scoped MCP tool projector. Calling
// RegisterDynamic with the same name replaces the previous provider; a nil
// provider unregisters it.
func RegisterDynamic(name string, p DynamicProvider) {
	dynMu.Lock()
	defer dynMu.Unlock()
	if p == nil {
		delete(dynProviders, name)
		return
	}
	dynProviders[name] = p
}

// UnregisterDynamic removes a named dynamic MCP tool projector.
func UnregisterDynamic(name string) {
	RegisterDynamic(name, nil)
}

// DynamicProviders returns all registered dynamic providers in deterministic
// name order.
func DynamicProviders() []DynamicProvider {
	dynMu.RLock()
	defer dynMu.RUnlock()
	if len(dynProviders) == 0 {
		return nil
	}
	names := make([]string, 0, len(dynProviders))
	for k := range dynProviders {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]DynamicProvider, 0, len(names))
	for _, k := range names {
		out = append(out, dynProviders[k])
	}
	return out
}
