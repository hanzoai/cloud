package ci

import (
	"testing"
	"time"

	upstream "hanzo.ai/ci"
)

func TestNewestSubmissionSurvivesLimitWhileQueued(t *testing.T) {
	runs := []upstream.Execution{
		{ID: 101, Status: "completed", StartedAt: time.Unix(30, 0)},
		{ID: 103, Status: "queued"},
		{ID: 102, Status: "in_progress", StartedAt: time.Unix(20, 0)},
	}
	sortExecutions(runs)
	for i, want := range []int64{103, 102, 101} {
		if runs[i].ID != want {
			t.Fatalf("position %d got %d want %d", i, runs[i].ID, want)
		}
	}
}
