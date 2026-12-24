package coding

import (
	"context"
	"strings"
	"testing"
)

// A RUN WHOSE TURN'S ANSWER WAS LOST AND CANNOT BE RECOVERED FAILS SAYING
// WHAT STOPPED, not only with the transport's "http: read response: EOF" (#252).
func TestARunWhoseDroppedTurnCannotBeRecoveredSaysTheAgentStopped(t *testing.T) {
	shortenDrop(t)
	p := &turnPod{looks: []string{"stopped"}}
	p.answer = p.script
	servePod(t, &p.pod)
	lost := loseAnswer(t, 1)
	_, err := sandboxRunner{}.Run(context.Background(), "acme", "u_1", aRun(), nil)
	if *lost != 1 {
		t.Fatalf("lost %d answers, want 1", *lost)
	}
	if err == nil || !strings.Contains(err.Error(), "coding: run: the agent stopped") || !strings.Contains(err.Error(), "read response: EOF") {
		t.Fatalf("run error = %v, want it to say the agent stopped and carry the transport error", err)
	}
}
