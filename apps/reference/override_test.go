package reference

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/orm/tenant"
)

var wrote = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func openTestOverrides(t *testing.T) *overrides {
	t.Helper()
	t.Setenv(locus.Env, "")
	t.Setenv(locus.AdminEnv, "")
	s, err := openOverrides(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func keysOf(es []ReferenceOverride) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Key
	}
	return out
}

func TestAnOverrideIsWrittenReadAndCleared(t *testing.T) {
	s := openTestOverrides(t)
	ctx := scoped(context.Background(), "acme")
	n, err := s.put(ctx, "domain", []ReferenceOverride{
		{Key: "b.example", Verdict: Deny, Note: "spam"},
		{Key: "a.example", Verdict: Allow},
		{Key: "A.example", Verdict: Allow},
	}, "u1", wrote)
	if err != nil || n != 3 {
		t.Fatalf("put = %d, %v", n, err)
	}
	if c, err := s.count(ctx, "domain"); err != nil || c != 3 {
		t.Fatalf("count = %d, %v", c, err)
	}
	if c, _ := s.count(ctx, "net"); c != 0 {
		t.Fatalf("another set holds %d", c)
	}
	// Pages in the order of the key's bytes, whichever collation the database has.
	got, err := s.list(ctx, "domain", "", 10)
	if err != nil || !slices.Equal(keysOf(got), []string{"A.example", "a.example", "b.example"}) {
		t.Fatalf("list = %v, %v", keysOf(got), err)
	}
	if got[2].Verdict != Deny || got[2].Note != "spam" || got[2].By != "u1" || got[2].At != wrote.Format(time.RFC3339) {
		t.Fatalf("a row came back as %+v", got[2])
	}
	if page, _ := s.list(ctx, "domain", "a.example", 10); !slices.Equal(keysOf(page), []string{"b.example"}) {
		t.Fatalf("after a.example: %v", keysOf(page))
	}
	// An overwrite replaces and does not add.
	if _, err := s.put(ctx, "domain", []ReferenceOverride{{Key: "b.example", Verdict: Allow, Note: "ok"}}, "u2", wrote); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.count(ctx, "domain"); c != 3 {
		t.Fatalf("an overwrite changed the count to %d", c)
	}
	e, ok, err := s.pick(ctx, "domain", []string{"x.b.example", "b.example", "example"})
	if err != nil || !ok || e.Key != "b.example" || e.Verdict != Allow || e.By != "u2" {
		t.Fatalf("pick = %+v, %v, %v", e, ok, err)
	}
	if _, ok, _ := s.pick(ctx, "domain", []string{"nothing.example"}); ok {
		t.Fatal("picked an override that is not there")
	}
	if gone, err := s.clear(ctx, "domain", "b.example"); err != nil || !gone {
		t.Fatalf("clear = %v, %v", gone, err)
	}
	if gone, _ := s.clear(ctx, "domain", "b.example"); gone {
		t.Fatal("cleared twice")
	}
}

func TestTheWriterIsBoundedAndIsText(t *testing.T) {
	s := openTestOverrides(t)
	ctx := scoped(context.Background(), "acme")
	one := []ReferenceOverride{{Key: "a.example", Verdict: Deny}}
	if _, err := s.put(ctx, "domain", one, strings.Repeat("u", maxActor), wrote); err != nil {
		t.Fatalf("a writer at the bound: %v", err)
	}
	for name, by := range map[string]string{"too long": strings.Repeat("u", maxActor+1), "a NUL": "u\x00", "not UTF-8": "u\xff"} {
		if _, err := s.put(ctx, "domain", one, by, wrote); !errors.Is(err, errActor) {
			t.Errorf("a writer %s: %v, want errActor", name, err)
		}
	}
}

// Text a column cannot hold on hanzo-sql is refused, and reads of it
// find nothing instead of failing.
func TestWhatIsNotTextIsRefusedAndFindsNothing(t *testing.T) {
	s := openTestOverrides(t)
	ctx := scoped(context.Background(), "acme")
	for _, bad := range []string{"a\x00b", "a\xffb"} {
		if _, err := s.put(ctx, "domain", []ReferenceOverride{{Key: bad, Verdict: Deny}}, "u", wrote); err == nil {
			t.Errorf("a key of %q was stored", bad)
		}
		if _, err := s.put(ctx, "domain", []ReferenceOverride{{Key: "a", Verdict: Deny, Note: bad}}, "u", wrote); err == nil {
			t.Errorf("a note of %q was stored", bad)
		}
		if got, err := s.list(ctx, "domain", bad, 10); err != nil || len(got) != 0 {
			t.Errorf("a cursor of %q: %v, %v", bad, got, err)
		}
		if _, ok, err := s.pick(ctx, "domain", []string{bad, "x"}); err != nil || ok {
			t.Errorf("a candidate of %q: %v, %v", bad, ok, err)
		}
		if gone, err := s.clear(ctx, "domain", bad); err != nil || gone {
			t.Errorf("clearing %q: %v, %v", bad, gone, err)
		}
	}
	if c, _ := s.count(ctx, "domain"); c != 0 {
		t.Fatalf("%d entries after refusals", c)
	}
}

// TestOverridesAreIsolatedPerOrg proves the shared locus.Tenants override store
// strictly isolates each org's rows and fails closed on an unscoped context.
func TestOverridesAreIsolatedPerOrg(t *testing.T) {
	s := openTestOverrides(t)
	acme := scoped(context.Background(), "acme")
	globex := scoped(context.Background(), "globex")

	if _, err := s.put(acme, "domain", []ReferenceOverride{
		{Key: "shared.example", Verdict: Allow, Note: "acme allows"},
		{Key: "acme-only.example", Verdict: Deny},
	}, "u_acme", wrote); err != nil {
		t.Fatal(err)
	}
	if _, err := s.put(globex, "domain", []ReferenceOverride{
		{Key: "shared.example", Verdict: Deny, Note: "globex denies"},
	}, "u_globex", wrote); err != nil {
		t.Fatal(err)
	}

	if c, err := s.count(acme, "domain"); err != nil || c != 2 {
		t.Fatalf("acme count = %d, %v", c, err)
	}
	if c, err := s.count(globex, "domain"); err != nil || c != 1 {
		t.Fatalf("globex count = %d, %v", c, err)
	}
	if e, ok, err := s.pick(acme, "domain", []string{"shared.example"}); err != nil || !ok || e.Verdict != Allow || e.Note != "acme allows" {
		t.Fatalf("acme pick = %+v, %v, %v", e, ok, err)
	}
	if e, ok, err := s.pick(globex, "domain", []string{"shared.example"}); err != nil || !ok || e.Verdict != Deny || e.Note != "globex denies" {
		t.Fatalf("globex pick = %+v, %v, %v", e, ok, err)
	}
	if _, ok, err := s.pick(globex, "domain", []string{"acme-only.example"}); err != nil || ok {
		t.Fatalf("globex saw acme-only override: ok=%v err=%v", ok, err)
	}
	if gone, err := s.clear(globex, "domain", "acme-only.example"); err != nil || gone {
		t.Fatalf("globex cleared acme's override: gone=%v err=%v", gone, err)
	}
	if c, _ := s.count(acme, "domain"); c != 2 {
		t.Fatalf("acme lost an override after globex clear: count=%d", c)
	}
	if _, err := s.count(context.Background(), "domain"); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("unscoped count = %v, want ErrNoTenant", err)
	}
}
