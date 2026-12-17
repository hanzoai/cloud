package egress

import (
	"context"
	"net/http"

	"hanzo.ai/cloud/sdk/audit"
)

// Appender is what the host's audit chain offers; *audit.Recorder is one.
type Appender interface {
	Append(ctx context.Context, rec audit.Record) (audit.Record, error)
}

// Audit puts what the host refused, and every call that carried a credential it
// added, on the audit chain. An ordinary allowed call is a measurement, not a
// decision, and goes to [Metrics]; a refusal is a decision about a child, and a
// credential use is the platform's key spent, so both are kept.
type Audit struct{ Chain Appender }

// Record implements Recorder.
func (a Audit) Record(ctx context.Context, c Call) {
	if c.Outcome != "refused" && !c.Keyed {
		return
	}
	res, status := "success", c.Status
	action := "egress.call"
	reason := ""
	if c.Outcome == "refused" {
		res, status, action, reason = "deny", http.StatusForbidden, "egress.refuse", c.Reason
	}
	_, _ = a.Chain.Append(ctx, audit.Record{
		Actor:    audit.Actor{Org: c.Org, Agent: c.Child},
		Action:   action,
		Resource: audit.Resource{Type: "egress.host", ID: c.Host},
		Auth:     audit.AuthContext{Method: "none"},
		Outcome:  audit.Outcome{Result: res, Status: status, Reason: reason},
		Method:   c.Method,
	})
}
