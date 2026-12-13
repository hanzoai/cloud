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

package cloud

import (
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"hanzo.ai/cloud/sdk/mcp"
	"hanzo.ai/cloud/sdk/tasktrace"
	"zap-proto.io/zip"
)

// TracerName is the instrumentation scope for cloud's HTTP request spans. It is
// resolved off the GLOBAL tracer provider — the ZAP provider installed once by
// the composition root (cloud.Listen initTelemetry, in each plugin) — so a request span ships over
// the SAME ZAP wire to hanzoai/datastore as every log and GenAI span. One
// transport, one provider.
const TracerName = "hanzo-cloud"

// httpTracer is captured at package init, BEFORE the composition root installs
// the global provider. OTel's global delegation upgrades this handle to the real
// (ZAP) provider on the first otel.SetTracerProvider, so the package-level
// capture is safe and binds to ZAP — never to a later, competing provider.
var httpTracer = otel.Tracer(TracerName)

// Propagator is how trace context crosses a process boundary: W3C trace context
// only (never arbitrary W3C baggage on the global propagator). Internal peer
// hops propagate allowlisted task correlation explicitly via sdk/tasktrace.
//
// It is a value HERE rather than a read of otel's global, and that is the point.
// The global default is an EMPTY composite whose Extract silently returns the
// context unchanged, so a middleware that reached for it would join no trace at
// all in any process where installation had not run first — the exact silent
// no-op this file exists to remove. Owning the value makes extraction independent
// of initialization order; initTelemetry publishes this same value to the global
// so anything that does reach for it there agrees.
var Propagator propagation.TextMapPropagator = propagation.TraceContext{}

func init() {
	// Publish the active OpenTelemetry span position onto zip's plane-call hook
	// so every cross-process plane RPC continues the active span tree rather
	// than falling back to the outer HTTP request's header or starting detached.
	zip.Traceparent = tasktrace.Traceparent
}

// traceSkip reports paths that must NOT open a span: the liveness/readiness/
// metrics surface (the ops port at :9090 already owns it) and the per-subsystem
// HIP-0106 health contract (GET /v1/<name>/health). Excluding them keeps traces
// signal — a probe every second is noise, not a request worth a trace.
func traceSkip(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/health", "/livez", "/metrics", "/favicon.ico":
		return true
	}
	// HIP-0106 per-subsystem liveness: GET /v1/<name>/health.
	if strings.HasPrefix(path, "/v1/") && strings.HasSuffix(path, "/health") {
		return true
	}
	return false
}

// traceable reports whether a request path gets a span. Scope is the versioned
// API surface (/v1/*) plus each subsystem's framework MCP door (/mcp, reached
// by client.MCP tools/call hops), minus the health noise above. Non-API paths
// (the console SPA, published <slug>.hanzo.app sites, the /zap WebSocket) are
// not traced here.
func traceable(path string) bool {
	if path == mcp.Framework {
		return true
	}
	if !strings.HasPrefix(path, "/v1/") {
		return false
	}
	return !traceSkip(path)
}

// TracingMiddleware emits ONE OpenTelemetry SERVER span per public-ingress
// /v1/* request through the global (ZAP) tracer provider.
//
// Trust boundary: TracingMiddleware sits at public ingress. It joins W3C
// traceparent (dropping untrusted tracestate and all caller baggage) and records
// any caller-supplied X-Hanzo-Task-Id strictly as an untrusted observability
// label (hanzo.external_correlation_id) — never as the authoritative server-owned
// hanzo.task_id. Downstream handlers (agent runs, A2A tasks) mint their own
// canonical task identity, preserving tenant isolation and billing integrity.
// Authenticated internal peer listeners use InternalTracingMiddleware.
func TracingMiddleware() zip.Handler {
	return tracingMiddleware(false)
}

// InternalTracingMiddleware is the authenticated internal-peer counterpart to
// TracingMiddleware (for unix-socket / co-resident peer hops). It preserves
// trace continuity and extracts the canonical hanzo.task_id while still
// stripping all non-allowlisted baggage keys.
func InternalTracingMiddleware() zip.Handler {
	return tracingMiddleware(true)
}

func tracingMiddleware(internalPeer bool) zip.Handler {
	return func(c *zip.Ctx) error {
		// c.Path()/c.Method()/headers are ZERO-COPY views over the fasthttp request
		// buffer (Fiber's default, non-Immutable). The batch span processor
		// serializes a span ASYNCHRONOUSLY, after this request's ctx is recycled
		// for the next request — so a retained view is silently overwritten with
		// the NEXT request's bytes. strings.Clone pins our own copy; without it
		// span attributes corrupt under load (observed live: GET /v1/models spans
		// exported with http.route="/v1/chat/c…"). The span NAME already survives
		// because concatenation allocates, but every retained attribute must copy.
		path := strings.Clone(c.Path())
		if !traceable(path) {
			return c.Continue()
		}
		method := strings.Clone(c.Method())
		start := time.Now()

		// Enforce the ingress trust boundary:
		//   - Public ingress: extract traceparent only (strip caller tracestate
		//     and all baggage); downgrade caller X-Hanzo-Task-Id to an untrusted
		//     external correlation label so caller headers never establish
		//     canonical task identity.
		//   - Authenticated internal peer: accept canonical hanzo.task_id and
		//     allowlisted baggage only.
		headerGet := func(k string) string { return strings.Clone(c.Header(k)) }
		var extracted = c.Context()
		if internalPeer {
			extracted = tasktrace.Extract(extracted, headerGet)
		} else {
			extracted = tasktrace.ExtractPublicIngress(extracted, headerGet)
		}
		ctx, span := httpTracer.Start(
			extracted,
			method+" "+path,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.request.method", method),
				attribute.String("http.route", path),
				attribute.String("url.path", path),
				attribute.String("server.address", strings.Clone(c.Header("Host"))),
			),
		)
		tasktrace.Stamp(ctx, span)
		c.Fiber().SetContext(ctx)
		defer span.End()

		if rid := strings.Clone(c.RequestID()); rid != "" {
			span.SetAttributes(attribute.String("hanzo.request_id", rid))
		}

		// Which of the ~60 co-resident subsystems served this request. Stamped HERE —
		// the one place every /v1 request is already traced — so per-subsystem request
		// rate / error rate / latency / last-error fall out of the trace table the
		// admin board already reads, with no per-package instrumentation and no second
		// metrics path. Empty (nothing owns the path) means no label, never a guess.
		if sub := SubsystemOf(path); sub != "" {
			span.SetAttributes(attribute.String("hanzo.subsystem", sub))
		}

		err := c.Continue()

		// Identity headers are validated upstream (IdentityMiddleware) before the
		// handler runs, so by here c.Org() reflects the authenticated org.
		status := c.Fiber().Response().StatusCode()
		// A handler that RETURNS an error has not written a response yet: fiber
		// unwinds the chain and calls ErrorHandler after, so the response object
		// still holds its default 200 here. The error carries the status the
		// caller receives, and mapError is what ErrorHandler renders with — one
		// answer to what status an error is, and pure. observeRequest below takes
		// the same value, so the span and the metric agree.
		if err != nil {
			status = mapError(err, "").Status
		}
		span.SetAttributes(attribute.Int("http.response.status_code", status))
		org := strings.Clone(c.Org())
		if org != "" {
			span.SetAttributes(attribute.String("hanzo.org", org))
		}

		// The METRIC half of the same observation. It belongs here and nowhere
		// else: this is the one place every /v1 request already has its path,
		// its status and its VALIDATED org in hand, and computing them twice in
		// a second middleware would be the same fact measured two ways.
		//
		// It had been written (metrics_http.go) and never called, so
		// hanzo_http_requests_total did not exist in the store — which is why
		// "/v1/event is 5xx" was unalertable while the Sentry envelope returned
		// 503 for a day with nobody paged. A metric nothing calls is not
		// instrumentation, it is a comment.
		observeRequest(productFromPath(path), org, status, time.Since(start))
		setServerStatus(span, status, err)
		return err
	}
}

// setServerStatus marks a server span by the status the caller received, per the
// OpenTelemetry HTTP semantic conventions for SpanKind.SERVER: 5xx is Error, 4xx
// stays Unset (the request was refused, the server did not fail), anything else is
// Ok. A returned error is recorded as an event whatever its status, so a 4xx still
// carries its reason; only a 5xx carries it as the status message.
//
// Every board that reads span status — the fleet request-success figure, the
// per-subsystem and per-product error rates — therefore counts server failures,
// not a 401, 402, 403 or 404 a handler returned.
func setServerStatus(span trace.Span, status int, err error) {
	if err != nil {
		span.RecordError(err)
	}
	switch {
	case status >= 500 && err != nil:
		span.SetStatus(codes.Error, err.Error())
	case status >= 500:
		span.SetStatus(codes.Error, "")
	case status >= 400:
		// Unset: the default status of a span, stated here so the branch is read.
	default:
		span.SetStatus(codes.Ok, "")
	}
}
