package git

import (
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
)

// TestAFaultTheStoreRefusesAsTextStillBacksOff: a delivery whose reason carries a
// byte the store refuses as text (a NUL, here decoded from a YAML "\0" escape in
// runs-on) still counts as an attempt and is not offered again at once.
func TestAFaultTheStoreRefusesAsTextStillBacksOff(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		pushWorkflow(t, app, "acme", "widgets", workflowFor(`"linux\0"`))
		settle(t)
		s := mounted.Load()
		store, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}
		drain(s, t.Context(), "acme")
		owed, err := store.Owed(t.Context(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(owed) != 0 {
			t.Fatalf("a failed delivery is due again at once: attempts=%d retry_at=%d fault=%q",
				owed[0].Attempts, owed[0].RetryAt, owed[0].Fault)
		}
	})
}

// TestEndingLifeEndsTheDeliveryInFlight: ending the life a sweep runs under, the
// first thing Shutdown does, ends the delivery in flight, as it ends an arrival,
// rather than leaving it to run out deliverBudget.
func TestEndingLifeEndsTheDeliveryInFlight(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		h := serveHost(t)
		src, commit := h.repo(t, "acme", "widgets", "# widgets\n", false)
		linkAs(t, app, "acme", "u_acme", "widgets", src)
		s := service(t)

		// From here every read of widgets on its host is held open until released,
		// and the copy here is stale, so a delivery fetches.
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		h.mu.Lock()
		h.private["acme/widgets"] = true
		h.gate = func(string, bool) int {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return http.StatusServiceUnavailable
		}
		h.mu.Unlock()
		s.State.cache.mu.Lock()
		s.State.cache.ttl = 0
		s.State.cache.mu.Unlock()

		st, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}
		ref := "refs/heads/main"
		if err := st.Owe(t.Context(), Note{ID: fact("acme", "", "widgets", ref, commit),
			Org: "acme", Repo: "widgets", Ref: ref, Commit: commit}); err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})
		go func() { defer close(done); sweep(s) }()
		t.Cleanup(func() { <-done })
		t.Cleanup(func() { close(release) })

		select {
		case <-entered:
		case <-time.After(30 * time.Second):
			t.Fatal("the sweep's delivery never reached the host")
		}
		s.State.end()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("life ended and the delivery in flight ran on")
		}
	})
}

// Only a journal with no outstanding notes can leave the sweep. A quiet org
// must get its next attempt even if no request arrives during backoff.
func TestDelayedNoteKeepsJournalInSweep(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		mountApp(t)
		s := service(t)
		st, err := storeFor(s, "acme")
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		empty := func() bool {
			return drainStore(s, ctx, "acme", st, func() bool { return true })
		}
		if !empty() {
			t.Fatal("a new journal should settle")
		}
		e := Note{ID: "delayed", Org: "acme", Repo: "widgets", Ref: "refs/heads/main", Commit: "abc"}
		if err := st.Owe(ctx, e); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(retryCeiling).Unix()
		if _, err := st.db.ExecContext(ctx, "UPDATE journal SET retry_at=$1 WHERE id=$2", deadline, e.ID); err != nil {
			t.Fatal(err)
		}
		if empty() {
			t.Fatal("a delayed note would be dropped from future sweeps")
		}
		before, err := st.owedAt(ctx, 1, deadline-1)
		if err != nil || len(before) != 0 {
			t.Fatalf("early delivery: %+v, %v", before, err)
		}
		due, err := st.owedAt(ctx, 1, deadline)
		if err != nil || len(due) != 1 || due[0].ID != e.ID || due[0].Attempts != 0 {
			t.Fatalf("note at deadline: %+v, %v", due, err)
		}
		if err := st.Took(ctx, e.ID); err != nil {
			t.Fatal(err)
		}
		if !empty() {
			t.Fatal("an acknowledged note kept the journal in the sweep")
		}
	})
}
