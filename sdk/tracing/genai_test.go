package tracing

import (
	"context"
	"errors"
	"testing"
)

func TestUnifiedTaskIDTracing(t *testing.T) {
	ctx := context.Background()
	taskID := "task-genai-abc-123"

	ctx = WithTaskID(ctx, taskID)
	got := TaskID(ctx)
	if got != taskID {
		t.Fatalf("TaskID = %q, want %q", got, taskID)
	}

	subCtx, end := TraceOp(ctx, SpanNameModelInvoke, map[string]string{
		AttrGenAIModel: "claude-fable-5-2",
	})
	if TaskID(subCtx) != taskID {
		t.Errorf("task ID lost in sub context: %q", TaskID(subCtx))
	}

	end(nil)
	end(errors.New("simulated error"))
}