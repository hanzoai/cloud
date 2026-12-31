package environment

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/orm/tenant"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	t.Setenv(locus.Env, "")
	t.Setenv(locus.AdminEnv, "")
	s, err := openStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// A codebase's row is read, changed and written back as one transaction, so two
// writes at once each keep their own edit: 24 racing writers of 24 different scripts
// all land, none lost to another's write-back.
func TestRacingChangesAreNeitherLostNorTorn(t *testing.T) {
	s := testStore(t)
	ctx := scoped(context.Background(), "acme")
	const n = 24
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			name := string(rune('a' + i))
			if _, err := s.change(ctx, "site", int64(100+i), func(r *row) { r.secrets = append(r.secrets, name) }); err != nil {
				t.Errorf("change %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	got, ok, err := s.get(ctx, "site")
	if err != nil || !ok || len(got.secrets) != n {
		t.Fatalf("the row holds %d of %d racing names (%v %v)", len(got.secrets), n, ok, err)
	}
}

// Text PostgreSQL would refuse is refused at the store, writes nothing, and a
// read of it finds nothing.
func TestAScriptThatIsNotTextIsRefusedOnBothEngines(t *testing.T) {
	s := testStore(t)
	ctx := scoped(context.Background(), "acme")
	for name, bad := range map[string]string{"NUL": "a\x00b", "not UTF-8": "a\xffb"} {
		_, err := s.change(ctx, "site", 1, func(r *row) { r.install = bad })
		if !errors.Is(err, dialect.ErrText) {
			t.Errorf("change with %s text: %v, want ErrText", name, err)
		}
		if err != nil && strings.Contains(err.Error(), bad) {
			t.Errorf("change with %s text: the error carries the value", name)
		}
		if _, ok, err := s.get(ctx, bad); err != nil || ok {
			t.Errorf("a read of %s text: %v %v, want nothing", name, ok, err)
		}
	}
	if list, err := s.list(ctx); err != nil || len(list) != 0 {
		t.Fatalf("a refused write left a row: %+v %v", list, err)
	}
}

// Cross-org isolation on the shared locus.Tenants store: org A cannot read,
// list, mutate, or forget org B's environments, and an unscoped context fails
// closed with tenant.ErrNoTenant.
func TestCrossOrgIsolation(t *testing.T) {
	s := testStore(t)
	acme := scoped(context.Background(), "acme")
	beta := scoped(context.Background(), "beta")

	if _, err := s.change(acme, "site", 10, func(r *row) { r.install = "make acme" }); err != nil {
		t.Fatalf("acme change: %v", err)
	}
	if _, ok, err := s.get(beta, "site"); err != nil || ok {
		t.Fatalf("beta read acme's environment: ok=%v err=%v", ok, err)
	}
	if rows, err := s.list(beta); err != nil || len(rows) != 0 {
		t.Fatalf("beta listed acme's environments: %+v %v", rows, err)
	}
	if err := s.forget(beta, "site"); err != nil {
		t.Fatalf("beta forget: %v", err)
	}
	if got, ok, err := s.get(acme, "site"); err != nil || !ok || got.install != "make acme" {
		t.Fatalf("acme environment did not survive beta forget: %+v ok=%v err=%v", got, ok, err)
	}
	if _, err := s.list(context.Background()); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("unscoped list = %v, want ErrNoTenant", err)
	}
}
