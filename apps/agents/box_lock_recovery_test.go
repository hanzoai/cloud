package agents

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/zap-proto/zip"
)

func TestTagSessionReclaimsSandboxFromOrphanedRunningSession(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		mountInproc(t)
		ctx := context.Background()
		sto := storeOf(t, &mounted.State, "acme")
		old := time.Now().Add(-orphanGrace - time.Minute).Unix()
		now := time.Now().Unix()

		if err := sto.CreateSession(ctx, Session{
			ID: "sess_orphan", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusRunning, RootID: "sess_orphan", Kind: kindCoding,
			Box: "box_stuck", Branch: "agent/orphan", Environment: "sandbox",
			StartedAt: old, CreatedAt: old, UpdatedAt: old, MeteredAt: old,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sto.CreateSession(ctx, Session{
			ID: "sess_next", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusRunning, RootID: "sess_next", Kind: kindCoding,
			StartedAt: now, CreatedAt: now, UpdatedAt: now, MeteredAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		// No pod holds sess_orphan; TagSession must reconcile it and claim box_stuck.
		if err := TagSession(ctx, "acme", "sess_next", Session{Box: "box_stuck"}); err != nil {
			t.Fatalf("TagSession did not reclaim sandbox from orphaned running session: %v", err)
		}
		dead := reload(t, sto, "sess_orphan")
		if dead.Status != StatusError || dead.EndedAt == 0 {
			t.Fatalf("orphaned holder = %+v, want terminal error", dead)
		}
		next := reload(t, sto, "sess_next")
		if next.Box != "box_stuck" {
			t.Fatalf("new session box = %q, want box_stuck", next.Box)
		}

		// A genuinely live, held session must still refuse a competing claim with 409.
		_, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		hold("sess_next", cancel)
		defer release("sess_next")

		if err := sto.CreateSession(ctx, Session{
			ID: "sess_third", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusRunning, RootID: "sess_third", Kind: kindCoding,
			StartedAt: now, CreatedAt: now, UpdatedAt: now, MeteredAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		err := TagSession(ctx, "acme", "sess_third", Session{Box: "box_stuck"})
		var he *zip.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusConflict {
			t.Fatalf("competing claim against live held session answered %v, want 409", err)
		}
	})
}

func TestTagSessionReclaimsSandboxFromStalePausedCodingSession(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		mountInproc(t)
		ctx := context.Background()
		sto := storeOf(t, &mounted.State, "acme")
		old := time.Now().Add(-orphanGrace - time.Minute).Unix()
		now := time.Now().Unix()

		if err := sto.CreateSession(ctx, Session{
			ID: "sess_paused_dead", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusPaused, RootID: "sess_paused_dead", Kind: kindCoding,
			Box: "box_paused", Branch: "agent/paused", Environment: "sandbox",
			StartedAt: old, CreatedAt: old, UpdatedAt: old, EndedAt: old, MeteredAt: old,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sto.CreateSession(ctx, Session{
			ID: "sess_followup", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusRunning, RootID: "sess_followup", Kind: kindCoding,
			StartedAt: now, CreatedAt: now, UpdatedAt: now, MeteredAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		// When a paused coding session is actively held in memory, its lock stays enforced.
		_, cancel := context.WithCancelCause(ctx)
		hold("sess_paused_dead", cancel)
		err := TagSession(ctx, "acme", "sess_followup", Session{Box: "box_paused"})
		var he *zip.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusConflict {
			release("sess_paused_dead")
			cancel(nil)
			t.Fatalf("claim against held paused session = %v, want 409", err)
		}
		release("sess_paused_dead")
		cancel(nil)

		// Once no pod holds the stale paused coding session, TagSession reclaims the sandbox.
		if err := TagSession(ctx, "acme", "sess_followup", Session{Box: "box_paused"}); err != nil {
			t.Fatalf("TagSession did not reclaim sandbox from stale paused session: %v", err)
		}
		if got := reload(t, sto, "sess_paused_dead"); got.Status != StatusStopped {
			t.Fatalf("stale paused holder status = %q, want stopped", got.Status)
		}
		if got := reload(t, sto, "sess_followup"); got.Box != "box_paused" {
			t.Fatalf("followup box = %q, want box_paused", got.Box)
		}
	})
}

func TestStopReleasesSandboxLockEvenWhenProcessAlreadyExited(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		mountInproc(t)
		ctx := context.Background()
		sto := storeOf(t, &mounted.State, "acme")
		now := time.Now().Unix()

		// Case 1: StopSession on a running session whose process already exited (not held in running).
		if err := sto.CreateSession(ctx, Session{
			ID: "sess_run_dead", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusRunning, RootID: "sess_run_dead", Kind: kindCoding,
			Box: "box_cancel_1", Environment: "sandbox",
			StartedAt: now, CreatedAt: now, UpdatedAt: now, MeteredAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if ok, err := StopSession(ctx, "acme", "sess_run_dead", "user stopped"); err != nil || !ok {
			t.Fatalf("StopSession(running) = (%v, %v), want (true, nil)", ok, err)
		}
		if err := sto.CreateSession(ctx, Session{
			ID: "sess_next_1", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusRunning, RootID: "sess_next_1", Kind: kindCoding,
			StartedAt: now, CreatedAt: now, UpdatedAt: now, MeteredAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := TagSession(ctx, "acme", "sess_next_1", Session{Box: "box_cancel_1"}); err != nil {
			t.Fatalf("TagSession after StopSession failed: %v", err)
		}

		// Case 2: StopSessions on a paused coding session (ended_at > 0, park == "") releases its sandbox lock.
		if err := sto.CreateSession(ctx, Session{
			ID: "sess_paused_coding", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusPaused, RootID: "sess_paused_coding", Kind: kindCoding,
			Box: "box_cancel_2", Environment: "sandbox",
			StartedAt: now, CreatedAt: now, UpdatedAt: now, EndedAt: now, MeteredAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		n, err := StopSessions(ctx, "acme", SessionMatch{Actor: "acme/u1", Session: "sess_paused_coding"})
		if err != nil || n != 1 {
			t.Fatalf("StopSessions(paused coding) = (%d, %v), want (1, nil)", n, err)
		}
		if err := sto.CreateSession(ctx, Session{
			ID: "sess_next_2", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusRunning, RootID: "sess_next_2", Kind: kindCoding,
			StartedAt: now, CreatedAt: now, UpdatedAt: now, MeteredAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := TagSession(ctx, "acme", "sess_next_2", Session{Box: "box_cancel_2"}); err != nil {
			t.Fatalf("TagSession after StopSessions(paused coding) failed: %v", err)
		}
	})
}

func TestVisibleReconcilesOrphanedAndStalePausedCodingSessions(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		mountInproc(t)
		ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "u1"})
		sto := storeOf(t, &mounted.State, "acme")
		old := time.Now().Add(-orphanGrace - time.Minute).Unix()

		if err := sto.CreateSession(ctx, Session{
			ID: "sess_vis_orphan", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusRunning, RootID: "sess_vis_orphan", Kind: kindCoding,
			Box: "box_vis_1", Environment: "sandbox",
			StartedAt: old, CreatedAt: old, UpdatedAt: old, MeteredAt: old,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sto.CreateSession(ctx, Session{
			ID: "sess_vis_paused", Org: "acme", Agent: "hanzo", Actor: "acme/u1",
			Status: StatusPaused, RootID: "sess_vis_paused", Kind: kindCoding,
			Box: "box_vis_2", Environment: "sandbox",
			StartedAt: old, CreatedAt: old, UpdatedAt: old, EndedAt: old, MeteredAt: old,
		}); err != nil {
			t.Fatal(err)
		}

		gotRun, err := Visible(ctx, "sess_vis_orphan")
		if err != nil {
			t.Fatalf("Visible(orphan): %v", err)
		}
		if gotRun.Status != StatusError {
			t.Fatalf("Visible(orphan).Status = %q, want error", gotRun.Status)
		}

		gotPaused, err := Visible(ctx, "sess_vis_paused")
		if err != nil {
			t.Fatalf("Visible(stale paused): %v", err)
		}
		if gotPaused.Status != StatusStopped {
			t.Fatalf("Visible(stale paused).Status = %q, want stopped", gotPaused.Status)
		}
	})
}

func TestReapSweepsStalePausedCodingSession(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		st, sto := meterStore(t)
		ctx := context.Background()
		old := time.Now().Add(-orphanGrace - time.Minute).Unix()

		for _, id := range []string{"sess_stale_free", "sess_stale_held"} {
			if err := sto.CreateSession(ctx, Session{
				ID: id, Org: "acme", Agent: "hanzo", Actor: "acme/u1",
				Status: StatusPaused, RootID: id, Kind: kindCoding,
				Box: "box_" + id, Environment: "sandbox",
				StartedAt: old, CreatedAt: old, UpdatedAt: old, EndedAt: old, MeteredAt: old,
			}); err != nil {
				t.Fatal(err)
			}
		}
		_, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		hold("sess_stale_held", cancel)
		defer release("sess_stale_held")

		reap(ctx, st, &record{}, testClocks)

		if got := reload(t, sto, "sess_stale_free"); got.Status != StatusStopped {
			t.Fatalf("unheld stale paused coding session status = %q, want stopped", got.Status)
		}
		if got := reload(t, sto, "sess_stale_held"); got.Status != StatusPaused {
			t.Fatalf("held paused coding session status = %q, want paused", got.Status)
		}
	})
}
