package guide

import (
	"net/http"
	"testing"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// ventureStoreAt opens the store studio's venture slug keeps, as ventureStore
// lays it out.
func ventureStoreAt(t *testing.T, studio, slug string) *Store {
	t.Helper()
	st, err := mounted.State.stores.For(principal.MustOrgNamespace(studio, slug))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// progressOf is org's own guide progress, read through /v1/guide.
func progressOf(t *testing.T, app *zip.App, org string) progressView {
	t.Helper()
	r := req(t, app, http.MethodGet, "/v1/guide", org, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("%s reads its guide: %d (%s)", org, r.Code, r.Body)
	}
	return decode[overviewView](t, r.Body).Progress
}

// ventureProgress is studio's venture slug's progress, read through its portfolio.
func ventureProgress(t *testing.T, app *zip.App, studio, slug string) progressView {
	t.Helper()
	r := req(t, app, http.MethodGet, "/v1/guide/ventures/"+slug, studio, nil)
	if r.Code != http.StatusOK {
		t.Fatalf("%s reads venture %s: %d (%s)", studio, slug, r.Code, r.Body)
	}
	return decode[VentureRecord](t, r.Body).Progress
}

// A venture's store is no org's guide: the org acme--x, through its own
// /v1/guide, neither sees nor completes acme's venture x, and a studio holding
// the delimiter keeps its ventures apart from the studio its name extends.
func TestAVentureStoreIsNoOrgsGuide(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	if r := req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{"slug": "x", "playbook": "venture"}); r.Code != http.StatusOK {
		t.Fatalf("acme creates venture x: %d (%s)", r.Code, r.Body)
	}
	own := progressOf(t, app, "acme--x")
	if own.Next == "studio-org" {
		t.Fatalf("acme--x's guide reads venture x's checklist: %+v", own)
	}
	if r := req(t, app, http.MethodPost, "/v1/guide/steps/"+own.Next+"/done", "acme--x", nil); r.Code != http.StatusOK {
		t.Fatalf("acme--x marks %q: %d (%s)", own.Next, r.Code, r.Body)
	}
	if v := ventureProgress(t, app, "acme", "x"); v.Done != 0 || v.Next != "studio-org" {
		t.Fatalf("venture x progress %+v after acme--x marked its own step, want done=0 next=studio-org", v)
	}
	if err := ventureStoreAt(t, "acme", "x").SetState(ctx, "studio-org", StateDone, "manual", "", 1); err != nil {
		t.Fatal(err)
	}
	if got := progressOf(t, app, "acme--x"); got.Done != 1 {
		t.Fatalf("acme--x progress %+v after venture x moved, want its own done=1", got)
	}

	// Studio a--b's venture c and studio a's venture b--c are two stores.
	for _, c := range []struct{ studio, slug string }{{"a--b", "c"}, {"a", "b--c"}} {
		if r := req(t, app, http.MethodPost, "/v1/guide/ventures", c.studio, map[string]any{"slug": c.slug, "playbook": "venture"}); r.Code != http.StatusOK {
			t.Fatalf("%s creates venture %s: %d (%s)", c.studio, c.slug, r.Code, r.Body)
		}
	}
	if err := ventureStoreAt(t, "a--b", "c").SetState(ctx, "studio-org", StateDone, "manual", "", 1); err != nil {
		t.Fatal(err)
	}
	if v := ventureProgress(t, app, "a", "b--c"); v.Done != 0 {
		t.Fatalf("a's venture b--c progress %+v, want 0: it reads a--b's venture c", v)
	}

	// A request naming a store has nothing to name it with: victim is never written.
	if r := req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{"slug": "y", "ventureOrg": "victim"}); r.Code != http.StatusOK {
		t.Fatalf("acme creates venture y: %d (%s)", r.Code, r.Body)
	}
	victim, err := storeFor(mounted.State.stores, "victim")
	if err != nil {
		t.Fatal(err)
	}
	if _, custom, err := victim.GetCurriculum(ctx); err != nil || custom {
		t.Fatalf("victim curriculum custom=%v err=%v: acme wrote it", custom, err)
	}
}

// A venture kept under the org store <studio>--<slug> moves into its studio's
// namespace on first read, sealed notes and ledger included, and that org store
// is emptied of it. The move happens once.
func TestALegacyVentureStoreMovesOnce(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	_, raw, err := resolvePlaybookChoice("venture")
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := storeFor(mounted.State.stores, "acme--x")
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.SetCurriculum(ctx, raw, 1); err != nil {
		t.Fatal(err)
	}
	if err := legacy.SetState(ctx, "studio-org", StateDone, "manual", "kickoff held", 2); err != nil {
		t.Fatal(err)
	}
	if err := legacy.AddAction(ctx, ActionRecord{ID: "act-1", StepID: "studio-org", Tool: "content.draft", OK: true, CreatedAt: 3}); err != nil {
		t.Fatal(err)
	}
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := acme.SaveVenture(ctx, VentureRecord{Slug: "x", VentureOrg: "acme--x", StudioOrg: "acme", Title: "x", Stage: "intake", Status: "active"}); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if v := ventureProgress(t, app, "acme", "x"); v.Done != 1 || v.Next != "venture-intake" {
			t.Fatalf("venture x progress %+v, want done=1 next=venture-intake", v)
		}
	}
	moved := ventureStoreAt(t, "acme", "x")
	rows, err := moved.States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rows["studio-org"].Note != "kickoff held" {
		t.Fatalf("moved note %q, want kickoff held", rows["studio-org"].Note)
	}
	if acts, err := moved.ListActions(ctx, 10); err != nil || len(acts) != 1 || acts[0].ID != "act-1" {
		t.Fatalf("moved ledger %+v err=%v, want act-1 once", acts, err)
	}
	if _, custom, err := moved.GetCurriculum(ctx); err != nil || !custom {
		t.Fatalf("moved curriculum custom=%v err=%v", custom, err)
	}

	if rows, err := legacy.States(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("acme--x keeps progress %v err=%v", rows, err)
	}
	if acts, err := legacy.ListActions(ctx, 10); err != nil || len(acts) != 0 {
		t.Fatalf("acme--x keeps ledger %+v err=%v", acts, err)
	}
	if _, custom, err := legacy.GetCurriculum(ctx); err != nil || custom {
		t.Fatalf("acme--x keeps curriculum custom=%v err=%v", custom, err)
	}
	if rec, _, err := acme.GetVenture(ctx, "x"); err != nil || rec.VentureOrg != "" {
		t.Fatalf("record still names %q err=%v", rec.VentureOrg, err)
	}
	if got := progressOf(t, app, "acme--x"); got.Done != 0 {
		t.Fatalf("acme--x progress %+v, want none of venture x's", got)
	}
}

// A venture written naming another org's store is served from its own store and
// never reads, moves or writes that org's.
func TestAVentureNamingAnotherOrgIsNeverRead(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	next := progressOf(t, app, "victim").Next
	if r := req(t, app, http.MethodPost, "/v1/guide/steps/"+next+"/done", "victim", nil); r.Code != http.StatusOK {
		t.Fatalf("victim marks %q: %d (%s)", next, r.Code, r.Body)
	}
	acme, err := storeFor(mounted.State.stores, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := acme.SaveVenture(ctx, VentureRecord{Slug: "x", VentureOrg: "victim", StudioOrg: "acme", Title: "x", Stage: "intake", Status: "active"}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name         string
		method, path string
		body         any
	}{
		{"read", http.MethodGet, "/v1/guide/ventures/x", nil},
		{"export", http.MethodPost, "/v1/guide/ventures/x/lifecycle", map[string]any{"action": "export"}},
		{"resume", http.MethodPost, "/v1/guide/ventures", map[string]any{"slug": "x", "playbook": "venture"}},
	} {
		r := req(t, app, c.method, c.path, "acme", c.body)
		if r.Code != http.StatusOK {
			t.Fatalf("%s: %d (%s)", c.name, r.Code, r.Body)
		}
	}
	if v := ventureProgress(t, app, "acme", "x"); v.Done != 0 {
		t.Fatalf("venture x progress %+v, want none of victim's", v)
	}
	victim, err := storeFor(mounted.State.stores, "victim")
	if err != nil {
		t.Fatal(err)
	}
	if _, custom, err := victim.GetCurriculum(ctx); err != nil || custom {
		t.Fatalf("victim curriculum custom=%v err=%v: the resume wrote it", custom, err)
	}
	if got := progressOf(t, app, "victim"); got.Done != 1 {
		t.Fatalf("victim progress %+v, want its own step kept", got)
	}
	if rec, _, err := acme.GetVenture(ctx, "x"); err != nil || rec.VentureOrg != "" {
		t.Fatalf("record still names %q err=%v", rec.VentureOrg, err)
	}
}

// A venture's "acted" steps read the venture's own action ledger, never the
// ledger of the org acme--x.
func TestAVentureAutoDetectsFromItsOwnLedger(t *testing.T) {
	app := newApp(t)
	ctx := t.Context()
	if r := req(t, app, http.MethodPost, "/v1/guide/ventures", "acme", map[string]any{"slug": "x", "playbook": "venture"}); r.Code != http.StatusOK {
		t.Fatalf("acme creates venture x: %d (%s)", r.Code, r.Body)
	}
	other, err := storeFor(mounted.State.stores, "acme--x")
	if err != nil {
		t.Fatal(err)
	}
	ran := ActionRecord{ID: "act-1", StepID: "studio-org", Tool: "post_v1_guide_ventures", OK: true, CreatedAt: 1}
	if err := other.AddAction(ctx, ran); err != nil {
		t.Fatal(err)
	}
	if v := ventureProgress(t, app, "acme", "x"); v.Done != 0 {
		t.Fatalf("venture x progress %+v from acme--x's ledger, want 0", v)
	}
	if err := ventureStoreAt(t, "acme", "x").AddAction(ctx, ran); err != nil {
		t.Fatal(err)
	}
	if v := ventureProgress(t, app, "acme", "x"); v.Done == 0 {
		t.Fatalf("venture x progress %+v, want its own ledger's run detected", v)
	}
}
