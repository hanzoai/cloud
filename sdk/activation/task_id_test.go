package activation

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/baggage"
	"hanzo.ai/cloud/sdk/tasktrace"
)

func TestActivationCarriesUnifiedTaskIDWithoutGenAIPrefix(t *testing.T) {
	sr := recorder(t)
	m, err := baggage.NewMember("hanzo.task_id", "task_sandbox_001")
	if err != nil {
		t.Fatalf("baggage member: %v", err)
	}
	b, err := baggage.New(m)
	if err != nil {
		t.Fatalf("baggage: %v", err)
	}
	ctx := baggage.ContextWithBaggage(context.Background(), b)

	for _, k := range Kinds() {
		c := Start()
		c.Is(k, k != Cold)
		if !c.End(ctx, "sandbox", "acme", nil) {
			t.Fatalf("%s: activation recorded no span", k)
		}
	}

	// An activation with no task id in ctx must omit hanzo.task_id cleanly.
	bare := Start()
	bare.Is(Warm, true)
	if !bare.End(context.Background(), "sandbox", "acme", nil) {
		t.Fatal("bare activation recorded no span")
	}

	ended := sr.Ended()
	if len(ended) != len(Kinds())+1 {
		t.Fatalf("spans = %d, want %d", len(ended), len(Kinds())+1)
	}
	for i := range Kinds() {
		a := attrs(ended[i])
		if got := a[tasktrace.AttrTaskID]; got != "task_sandbox_001" {
			t.Fatalf("kind %d %s = %q, want %q", i, tasktrace.AttrTaskID, got, "task_sandbox_001")
		}
		for k := range a {
			if strings.HasPrefix(k, "gen_ai.") {
				t.Errorf("activation span carries forbidden gen_ai attribute %q", k)
			}
		}
	}
	if got, ok := attrs(ended[len(Kinds())])[tasktrace.AttrTaskID]; ok {
		t.Fatalf("bare activation stamped %s=%q, want omitted", tasktrace.AttrTaskID, got)
	}
}
