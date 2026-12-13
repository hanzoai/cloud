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
// Trust-boundary policy:
//   - Public ingress (ExtractPublicIngress) accepts only W3C traceparent (with
//     untrusted tracestate stripped), drops all inbound W3C baggage, and records
//     any caller-supplied correlation header strictly as an untrusted label
//     (hanzo.external_correlation_id) — never as the authoritative server-owned
//     hanzo.task_id.
//   - Authenticated internal peers (Extract / ExtractIfMissing / Inject / Detach)
//     propagate trace continuity and the server-owned canonical hanzo.task_id,
//     filtering W3C baggage strictly through an explicit allowlist containing
//     only hanzo.task_id so arbitrary or sensitive baggage members never cross
//     hops or outlive a request.
//   - Remote egress and cross-origin redirects (InjectRemote / StripHeaders /
//     IsInternalHost) never forward arbitrary baggage, tracestate, or internal
//     task identifiers by default.
//
// AttrTaskID is intentionally outside the gen_ai.* attribute namespace so
// non-inference spans (notably sandbox activation, which tests enforce carries
// no gen_ai.* keys) can correlate under the same task id without being counted
// as model completions by LLM observability views.
package tasktrace

import (
	"context"
	"net"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	// AttrTaskID is the authoritative, server-owned task correlation attribute
	// stamped on every span belonging to an agent task across model calls,
	// retrieval, MCP tools, VFS, sandbox startup and billing.
	AttrTaskID = "hanzo.task_id"

	// AttrExternalCorrelationID records an untrusted correlation label supplied
	// by an external caller at public ingress. It is strictly an observability
	// label and must never be used as a durable task, approval, settlement, or
	// tenant identity.
	AttrExternalCorrelationID = "hanzo.external_correlation_id"

	// HeaderTaskID is the internal-peer header carrying the canonical task id
	// across trusted process boundaries alongside W3C traceparent. On public
	// ingress, any caller-supplied value is downgraded to AttrExternalCorrelationID.
	HeaderTaskID = "X-Hanzo-Task-Id"

	// BaggageKeyTaskID is the sole allowlisted W3C baggage member key carrying
	// the server-owned task id across authenticated internal peer hops.
	BaggageKeyTaskID = "hanzo.task_id"

	// MaxTaskIDLen bounds task and correlation ids so malformed or adversarial
	// headers cannot inflate span cardinality or inject unbounded header values.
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

type (
	taskIDKey                struct{}
	externalCorrelationIDKey struct{}
)

var (
	traceContextPropagator = propagation.TraceContext{}
	baggagePropagator      = propagation.Baggage{}
)

// IsAllowedBaggageKey reports whether key is permitted to cross internal
// telemetry boundaries. Only the server-owned opaque task correlation key
// (hanzo.task_id) is allowlisted; all other baggage members are dropped.
func IsAllowedBaggageKey(key string) bool {
	return key == BaggageKeyTaskID
}

// FilterBaggage returns a W3C baggage value containing only allowlisted keys
// whose values pass Sanitize. Non-allowlisted members are stripped.
func FilterBaggage(b baggage.Baggage) baggage.Baggage {
	if b.Len() == 0 {
		return baggage.Baggage{}
	}
	m := b.Member(BaggageKeyTaskID)
	if m.Key() == "" {
		return baggage.Baggage{}
	}
	clean := Sanitize(m.Value())
	if clean == "" {
		return baggage.Baggage{}
	}
	member, err := baggage.NewMember(BaggageKeyTaskID, strings.Clone(clean))
	if err != nil {
		return baggage.Baggage{}
	}
	filtered, err := baggage.New(member)
	if err != nil {
		return baggage.Baggage{}
	}
	return filtered
}

func baggageForTaskID(id string) baggage.Baggage {
	clean := Sanitize(id)
	if clean == "" {
		return baggage.Baggage{}
	}
	m, err := baggage.NewMember(BaggageKeyTaskID, strings.Clone(clean))
	if err != nil {
		return baggage.Baggage{}
	}
	b, err := baggage.New(m)
	if err != nil {
		return baggage.Baggage{}
	}
	return b
}

// Sanitize validates and normalizes a task or correlation identifier. Empty,
// oversized, or character-unsafe values (whitespace, control characters,
// baggage/header delimiters) return "" so untrusted inputs fail closed to
// unattributed rather than corrupting traces or injecting headers.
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

// WithTaskID attaches an authoritative, server-owned task id to ctx. Empty or
// invalid ids return ctx unchanged with zero allocation. The stored string is
// cloned so request arena buffers (fasthttp/Fiber) cannot alias across requests.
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

// EnsureTaskID attaches fallback only when ctx does not already carry an
// authoritative task id, preserving a server-owned outer task id (e.g. an
// internal A2A task or authenticated peer hop) across nested runs and
// subagents. Untrusted external correlation labels never block EnsureTaskID.
func EnsureTaskID(ctx context.Context, fallback string) context.Context {
	if TaskID(ctx) != "" {
		return ctx
	}
	return WithTaskID(ctx, fallback)
}

// TaskID reads the authoritative server-owned task id from ctx, checking the
// fast context value first and falling back only to the allowlisted W3C baggage
// member (hanzo.task_id). It never returns an untrusted ExternalCorrelationID.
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

// WithExternalCorrelationID attaches a sanitized untrusted correlation label
// supplied by an external caller at public ingress. It is stored separately
// from the authoritative task id so caller-chosen labels never overwrite
// server-generated run/task identities or influence authorization/settlement.
func WithExternalCorrelationID(ctx context.Context, label string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := Sanitize(label)
	if clean == "" {
		return ctx
	}
	if cur, ok := ctx.Value(externalCorrelationIDKey{}).(string); ok && cur == clean {
		return ctx
	}
	return context.WithValue(ctx, externalCorrelationIDKey{}, strings.Clone(clean))
}

// ExternalCorrelationID reads the untrusted external caller correlation label
// from ctx, or "" when none was attached at public ingress.
func ExternalCorrelationID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(externalCorrelationIDKey{}).(string); ok {
		return id
	}
	return ""
}

// Stamp writes hanzo.task_id (from authoritative ctx or fallback) and, when
// present, hanzo.external_correlation_id onto span when span is recording.
// When tracing is disabled (!IsRecording) it performs zero allocations.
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
	ext := ExternalCorrelationID(ctx)
	if id != "" && ext != "" {
		span.SetAttributes(
			attribute.String(AttrTaskID, id),
			attribute.String(AttrExternalCorrelationID, ext),
		)
		return id
	}
	if id != "" {
		span.SetAttributes(attribute.String(AttrTaskID, id))
	}
	if ext != "" {
		span.SetAttributes(attribute.String(AttrExternalCorrelationID, ext))
	}
	return id
}

// Detach copies the active OpenTelemetry SpanContext, authoritative task id,
// untrusted external correlation label, and ONLY allowlisted baggage
// (hanzo.task_id) from from onto base without inheriting cancellation or
// deadlines. Arbitrary/non-allowlisted baggage members are intentionally
// dropped so sensitive caller baggage never leaks into detached work.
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
	if id := TaskID(from); id != "" {
		base = WithTaskID(base, id)
		base = baggage.ContextWithBaggage(base, baggageForTaskID(id))
	} else {
		// Ensure no stale or disallowed baggage survives on base when detaching
		// without an authoritative task id.
		if baggage.FromContext(base).Len() > 0 {
			base = baggage.ContextWithBaggage(base, FilterBaggage(baggage.FromContext(base)))
		}
	}
	if ext := ExternalCorrelationID(from); ext != "" {
		base = WithExternalCorrelationID(base, ext)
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

// StripHeaders removes all telemetry propagation headers (W3C traceparent,
// tracestate, baggage, and X-Hanzo-Task-Id) via del. Call it before forwarding
// to untrusted remote destinations or following cross-origin redirects.
func StripHeaders(del func(key string)) {
	if del == nil {
		return
	}
	del("traceparent")
	del("tracestate")
	del("baggage")
	del(HeaderTaskID)
}

// IsInternalHost reports whether host names a host-local loopback or in-cluster
// internal peer rather than a remote external destination. External hostnames
// and public IP addresses fail closed to false.
func IsInternalHost(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "" {
		return false
	}
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	for _, suffix := range []string{".svc", ".svc.cluster.local", ".internal", ".local"} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// Inject writes W3C traceparent/tracestate, authoritative X-Hanzo-Task-Id, and
// allowlisted W3C baggage (carrying ONLY hanzo.task_id) from ctx through set.
// Use Inject ONLY on authenticated internal peer hops (unix sockets, plane
// RPCs, in-cluster/loopback peers). Non-allowlisted baggage members and
// untrusted external correlation labels are never injected.
func Inject(ctx context.Context, set func(key, value string)) {
	if ctx == nil || set == nil {
		return
	}
	c := funcCarrier{set: set}
	traceContextPropagator.Inject(ctx, c)
	if id := TaskID(ctx); id != "" {
		set(HeaderTaskID, id)
		// Fast path: id is already restricted by Sanitize to W3C baggage-safe
		// characters, and hanzo.task_id is the sole allowlisted baggage key.
		set("baggage", BaggageKeyTaskID+"="+id)
	}
}

// InjectRemote enforces the default-deny egress boundary for remote/external
// destinations and cross-origin redirects: it deliberately emits no baggage,
// no tracestate, and no internal task identifier.
func InjectRemote(_ context.Context, _ func(key, value string)) {}

// ExtractPublicIngress extracts telemetry at an untrusted public ingress
// boundary:
//   - Parses W3C traceparent so edge logs and traces stay joinable, while
//     stripping untrusted caller tracestate.
//   - Drops ALL inbound W3C baggage members (never attaching caller baggage to
//     ctx).
//   - Downgrades any caller-supplied X-Hanzo-Task-Id (or hanzo.task_id baggage
//     member) strictly to an untrusted ExternalCorrelationID — never binding it
//     as the authoritative TaskID.
func ExtractPublicIngress(ctx context.Context, get func(key string) string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if get == nil {
		return ctx
	}
	// Extract only traceparent (never caller tracestate) to keep trace joining
	// intact without accepting untrusted vendor state.
	tpOnly := funcCarrier{get: func(k string) string {
		if strings.EqualFold(k, "traceparent") {
			return get(k)
		}
		return ""
	}}
	ctx = traceContextPropagator.Extract(ctx, tpOnly)
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() && sc.TraceState().Len() > 0 {
		ctx = trace.ContextWithSpanContext(ctx, sc.WithTraceState(trace.TraceState{}))
	}
	// Never retain arbitrary caller baggage on ctx across public ingress.
	if baggage.FromContext(ctx).Len() > 0 {
		ctx = baggage.ContextWithBaggage(ctx, baggage.Baggage{})
	}
	if ext := Sanitize(get(HeaderTaskID)); ext != "" {
		ctx = WithExternalCorrelationID(ctx, ext)
	} else if rawBag := get("baggage"); rawBag != "" {
		ephemeral := baggagePropagator.Extract(context.Background(), funcCarrier{get: func(k string) string {
			if strings.EqualFold(k, "baggage") {
				return rawBag
			}
			return ""
		}})
		if m := baggage.FromContext(ephemeral).Member(BaggageKeyTaskID); m.Key() != "" {
			if ext := Sanitize(m.Value()); ext != "" {
				ctx = WithExternalCorrelationID(ctx, ext)
			}
		}
	}
	return ctx
}

// Extract reads W3C traceparent/tracestate, allowlisted W3C baggage
// (hanzo.task_id only), and authoritative X-Hanzo-Task-Id through get onto ctx
// for an authenticated internal peer hop. Non-allowlisted baggage members are
// stripped. Header values are cloned before storage so zero-copy request
// buffers (fasthttp/Fiber) cannot corrupt retained span or task state.
func Extract(ctx context.Context, get func(key string) string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if get == nil {
		return ctx
	}
	c := funcCarrier{get: get}
	ctx = traceContextPropagator.Extract(ctx, c)
	var bagID string
	if rawBag := get("baggage"); rawBag != "" {
		ephemeral := baggagePropagator.Extract(context.Background(), c)
		filtered := FilterBaggage(baggage.FromContext(ephemeral))
		if m := filtered.Member(BaggageKeyTaskID); m.Key() != "" {
			bagID = Sanitize(m.Value())
		}
	}
	id := Sanitize(get(HeaderTaskID))
	if id == "" {
		id = bagID
	}
	if id != "" {
		ctx = WithTaskID(ctx, id)
		ctx = baggage.ContextWithBaggage(ctx, baggageForTaskID(id))
	} else if baggage.FromContext(ctx).Len() > 0 {
		ctx = baggage.ContextWithBaggage(ctx, FilterBaggage(baggage.FromContext(ctx)))
	}
	return ctx
}

// ExtractIfMissing extracts W3C trace context only when ctx does not already
// carry a valid SpanContext, and extracts authoritative X-Hanzo-Task-Id (or
// allowlisted W3C baggage hanzo.task_id) only when ctx does not already carry
// an authoritative task id. Non-allowlisted baggage members are always stripped.
// Use it on authenticated internal peer hops that may sit either behind
// middleware or directly on an internal socket.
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
	if existingTask != "" {
		ctx = baggage.ContextWithBaggage(ctx, baggageForTaskID(existingTask))
		return ctx
	}
	if id := Sanitize(get(HeaderTaskID)); id != "" {
		ctx = WithTaskID(ctx, id)
		return baggage.ContextWithBaggage(ctx, baggageForTaskID(id))
	}
	if rawBag := get("baggage"); rawBag != "" {
		ephemeral := baggagePropagator.Extract(context.Background(), c)
		filtered := FilterBaggage(baggage.FromContext(ephemeral))
		if m := filtered.Member(BaggageKeyTaskID); m.Key() != "" {
			if id := Sanitize(m.Value()); id != "" {
				ctx = WithTaskID(ctx, id)
				return baggage.ContextWithBaggage(ctx, filtered)
			}
		}
	}
	if baggage.FromContext(ctx).Len() > 0 {
		ctx = baggage.ContextWithBaggage(ctx, FilterBaggage(baggage.FromContext(ctx)))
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
