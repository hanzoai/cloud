package tracing

import (
	"context"
	"fmt"
)

// GenAI semantic convention constants per OpenTelemetry GenAI spec.
const (
	SpanNameModelInvoke    = "gen_ai.chat"
	SpanNameRetrieval      = "gen_ai.retrieval"
	SpanNameToolCall       = "gen_ai.tool_call"
	SpanNameVFS            = "hanzo.vfs.operation"
	SpanNameSandboxStartup = "hanzo.sandbox.startup"
	SpanNameBilling        = "hanzo.billing.charge"

	AttrTaskID         = "hanzo.task.id"
	AttrGenAIModel     = "gen_ai.request.model"
	AttrGenAISystem    = "gen_ai.system"
	AttrGenAIPrompt    = "gen_ai.prompt"
	AttrGenAICompletion = "gen_ai.completion"
	AttrToolName       = "gen_ai.tool.name"
	AttrVFSOp          = "hanzo.vfs.op"
	AttrSandboxImage   = "hanzo.sandbox.image"
	AttrBillingAmount  = "hanzo.billing.amount_atomic"
)

type taskIDKey struct{}

// WithTaskID attaches a unified agent execution task ID to the context.
func WithTaskID(ctx context.Context, taskID string) context.Context {
	if taskID == "" {
		return ctx
	}
	return context.WithValue(ctx, taskIDKey{}, taskID)
}

// TaskID extracts the unified agent execution task ID from the context if present.
func TaskID(ctx context.Context) string {
	if id, ok := ctx.Value(taskIDKey{}).(string); ok {
		return id
	}
	return ""
}

// TraceOp represents a unified tracer helper for agent subsystem operations.
func TraceOp(ctx context.Context, opName string, attrs map[string]string) (context.Context, func(err error)) {
	tid := TaskID(ctx)
	if attrs == nil {
		attrs = make(map[string]string)
	}
	if tid != "" {
		attrs[AttrTaskID] = tid
	}
	// Stub implementation for OpenTelemetry span instrumentation under one task ID
	return ctx, func(err error) {
		if err != nil {
			_ = fmt.Sprintf("trace op %s failed: %v (task=%s, attrs=%v)", opName, err, tid, attrs)
		}
	}
}