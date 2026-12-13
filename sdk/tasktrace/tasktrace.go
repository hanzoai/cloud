// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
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

// Package tasktrace correlates every step of one agent execution — model calls,
// retrieval, MCP tools, VFS operations, sandbox startup and billing — under a
// single OpenTelemetry trace and one unified task identifier (hanzo.task_id).
//
// It is a leaf package with no imports from the rest of the repository so every
// SDK leaf (sdk/infer, sdk/activation, sdk/object, sdk/meter), the framework
// (sdk), the MCP client (client) and every subsystem app can stamp and propagate
// the same task identifier without import cycles or parallel mechanisms.
//
// AttrTaskID is intentionally outside the gen_ai.* attribute namespace so
// non-inference spans (notably sandbox activation, which tests enforce carries
// no gen_ai.* keys) can correlate under the same task id without being counted
// as model completions by LLM observability views.
package tasktrace

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	// AttrTaskID is the unified task correlation attribute stamped on every span
	// belonging to an agent task across model calls, retrieval, MCP tools, VFS,
	// sandbox startup and billing.
	AttrTaskID = "hanzo.task_id"

	// HeaderTaskID is the HTTP and internal-socket header carrying the task id
	// across process boundaries alongside W3C traceparent.
	HeaderTaskID = "X-Hanzo-Task-Id"

	// BaggageKeyTaskID is the W3C baggage member key carrying the task id when
	// callers propagate context via standard OpenTelemetry baggage.
	BaggageKeyTaskID = "hanzo.task_id"

	// MaxTaskIDLen bounds task ids so malformed or adversarial headers cannot
	// inflate span cardinality or inject unbounded header values.
	MaxTaskIDLen = 128

	// OpenTelemetry GenAI semantic-convention attribute keys and operation names
	// (open-telemetry/semantic-conventions-genai).
	AttrGenAIOperationName = "gen_ai.operation.name"
	AttrGenAIAgentName     = "gen_ai.agent.name"
	AttrGenAIToolType      = "gen_ai.tool.type"
	AttrGenAIRetrievalTopK = "gen_ai.retrieval.top_k"
	AttrMCPMethodName      = "mcp.method.name"
	AttrErrorType          = "error.type"

	OpInvokeAgent = "invoke_agent"
	OpExecuteTool = "execute_tool"
	OpRetrieval   = "retrieval"
	OpChat        = "chat"
	OpEmbeddings  = "embeddings"

	// Canonical span names for non-completion operations participating in an
	// agent task trace.
	SpanRetrieval        = "hanzo.retrieval"
	SpanVFS              = "hanzo.vfs"
	SpanBillingAuthorize = "hanzo.billing.authorize"
	SpanBillingDebit     = "hanzo.billing.debit"
)

type taskIDKey struct{}

var (
	traceContextPropagator = propagation.TraceContext{}
	baggagePropagator      = propagation.Baggage{}
	wirePropagator         = propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
)

// Sanitize validates and normalizes a task identifier. Empty, oversized, or
// character-unsafe values (whitespace, control characters, baggage/header
// delimiters) return "" so untrusted inputs fail closed to unattributed rather
// than corrupting traces or injecting headers.
func Sanitize(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > MaxTaskIDLen {
		return ""
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':' || c == '/'
		if !ok {
			return ""
		}
	}
	return id
}

// WithTaskID attaches a sanitized task id to ctx. Empty or invalid ids return
// ctx unchanged with zero allocation. The stored string is cloned so request
// arena buffers (fasthttp/Fiber) cannot alias across requests.
func WithTaskID(ctx context.Context, taskID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := Sanitize(taskID)
	if clean == "" {
		return ctx
	}
	if cur, ok := ctx.Value(taskIDKey{}).(string); ok && cur == clean {
		return ctx
	}
	return context.WithValue(ctx, taskIDKey{}, strings.Clone(clean))
}

// EnsureTaskID attaches fallback only when ctx does not already carry a task id,
// preserving an outer caller's id (e.g. an A2A task or HTTP X-Hanzo-Task-Id)
// across nested runs and subagents.
func EnsureTaskID(ctx context.Context, fallback string) context.Context {
	if TaskID(ctx) != "" {
		return ctx
	}
	return WithTaskID(ctx, fallback)
}

// TaskID reads the active task id from ctx, checking the fast context value
// first and falling back to OpenTelemetry W3C baggage (hanzo.task_id).
func TaskID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(taskIDKey{}).(string); ok && id != "" {
		return id
	}
	if m := baggage.FromContext(ctx).Member(BaggageKeyTaskID); m.Key() != "" {
		return Sanitize(m.Value())
	}
	return ""
}

// Stamp writes hanzo.task_id onto span when span is recording and either ctx or
// fallback supplies a valid task id. When tracing is disabled (!IsRecording) it
// performs zero allocations.
func Stamp(ctx context.Context, span trace.Span, fallback ...string) string {
	if span == nil || !span.IsRecording() {
		return ""
	}
	id := TaskID(ctx)
	if id == "" {
		for _, fb := range fallback {
			if id = Sanitize(fb); id != "" {
				break
			}
		}
	}
	if id == "" {
		return ""
	}
	span.SetAttributes(attribute.String(AttrTaskID, id))
	return id
}

// Detach copies the active OpenTelemetry SpanContext, W3C baggage and task id
// from from onto base without inheriting cancellation or deadlines. Use it
// whenever work outlives its triggering request (async runs, sandbox leases,
// detached debits) so downstream spans stay parented under the same trace and
// task id.
func Detach(base, from context.Context) context.Context {
	if base == nil {
		base = context.Background()
	}
	if from == nil {
		return base
	}
	if sc := trace.SpanContextFromContext(from); sc.IsValid() {
		base = trace.ContextWithSpanContext(base, sc)
	}
	if b := baggage.FromContext(from); b.Len() > 0 {
		base = baggage.ContextWithBaggage(base, b)
	}
	if id := TaskID(from); id != "" {
		base = WithTaskID(base, id)
	}
	return base
}

// Traceparent returns the W3C traceparent header value for the active span in
// ctx, or "" when ctx carries no valid span context. It is designed to plug
// directly into zip.Traceparent so plane RPCs carry the active span position.
func Traceparent(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	var c traceparentCarrier
	traceContextPropagator.Inject(ctx, &c)
	return c.val
}

type traceparentCarrier struct{ val string }

func (c *traceparentCarrier) Get(string) string { return "" }
func (c *traceparentCarrier) Set(k, v string) {
	if strings.EqualFold(k, "traceparent") {
		c.val = v
	}
}
func (c *traceparentCarrier) Keys() []string { return nil }

// Inject writes W3C traceparent/tracestate, W3C baggage (carrying hanzo.task_id
// alongside any existing baggage members), and X-Hanzo-Task-Id from ctx through
// set. Empty values are omitted.
func Inject(ctx context.Context, set func(key, value string)) {
	if ctx == nil || set == nil {
		return
	}
	c := funcCarrier{set: set}
	traceContextPropagator.Inject(ctx, c)
	id := TaskID(ctx)
	b := baggage.FromContext(ctx)
	if id != "" {
		set(HeaderTaskID, id)
		if b.Len() == 0 {
			// Fast path: id is already restricted by Sanitize to W3C baggage-safe
			// characters, so no percent-encoding or Member allocation is needed.
			set("baggage", BaggageKeyTaskID+"="+id)
			return
		}
		if b.Member(BaggageKeyTaskID).Value() != id {
			if m, err := baggage.NewMember(BaggageKeyTaskID, id); err == nil {
				if updated, err := b.SetMember(m); err == nil {
					b = updated
				}
			}
		}
	}
	if b.Len() > 0 {
		baggagePropagator.Inject(baggage.ContextWithBaggage(context.Background(), b), c)
	}
}

// Extract reads W3C traceparent/tracestate, W3C baggage and X-Hanzo-Task-Id
// through get onto ctx. Header values are cloned before storage so zero-copy
// request buffers (fasthttp/Fiber) cannot corrupt retained span or task state.
func Extract(ctx context.Context, get func(key string) string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if get == nil {
		return ctx
	}
	ctx = wirePropagator.Extract(ctx, funcCarrier{get: get})
	if id := Sanitize(get(HeaderTaskID)); id != "" {
		ctx = WithTaskID(ctx, id)
	} else if m := baggage.FromContext(ctx).Member(BaggageKeyTaskID); m.Key() != "" {
		if id := Sanitize(m.Value()); id != "" {
			ctx = WithTaskID(ctx, id)
		}
	}
	return ctx
}

// ExtractIfMissing extracts W3C trace context only when ctx does not already
// carry a valid SpanContext, and extracts X-Hanzo-Task-Id (or W3C baggage
// hanzo.task_id) only when ctx does not already carry a task id. Use it in
// handlers that may sit either behind TracingMiddleware (which already started
// a local server span) or directly on an internal socket without middleware, so
// an active local server span or existing task id is never overwritten.
func ExtractIfMissing(ctx context.Context, get func(key string) string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if get == nil {
		return ctx
	}
	existingTask := TaskID(ctx)
	c := funcCarrier{get: get}
	if !trace.SpanContextFromContext(ctx).IsValid() {
		ctx = traceContextPropagator.Extract(ctx, c)
	}
	rawBag := ""
	if baggage.FromContext(ctx).Len() == 0 {
		rawBag = get("baggage")
		if rawBag != "" {
			ctx = baggagePropagator.Extract(ctx, c)
		}
	}
	if existingTask != "" {
		return ctx
	}
	if id := Sanitize(get(HeaderTaskID)); id != "" {
		return WithTaskID(ctx, id)
	}
	if id := TaskID(ctx); id != "" {
		return WithTaskID(ctx, id)
	}
	if rawBag == "" && get("baggage") != "" {
		bctx := baggagePropagator.Extract(context.Background(), c)
		if id := TaskID(bctx); id != "" {
			return WithTaskID(ctx, id)
		}
	}
	return ctx
}

type funcCarrier struct {
	get func(string) string
	set func(string, string)
}

func (f funcCarrier) Get(k string) string {
	if f.get == nil {
		return ""
	}
	return strings.Clone(f.get(k))
}

func (f funcCarrier) Set(k, v string) {
	if f.set != nil {
		f.set(k, v)
	}
}

func (f funcCarrier) Keys() []string {
	return []string{"traceparent", "tracestate", "baggage"}
}
