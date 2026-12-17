package warehouse_test

import (
	"context"
	"strings"
	"testing"
	"time"

	wh "hanzo.ai/cloud/internal/driver/warehouse"
)

// The pilot: one table whose rows the server itself limits to the verified request's org.
// Its policy and constraint read the scope the host puts on each statement, and the
// user the host's pool connects as holds no grant to change them.
func pilot(t *testing.T) *rig {
	r := newRigWith(t, holds, true)
	ctx := context.Background()
	for _, s := range []string{
		"CREATE TABLE wt.p (org String, v UInt64, CONSTRAINT own CHECK org = getSetting('SQL_org') OR getSetting('SQL_grant') IN ('background', 'host')) ENGINE = MergeTree ORDER BY (org, v)",
		"CREATE ROW POLICY tenant ON wt.p USING org = getSetting('SQL_org') OR getSetting('SQL_grant') IN ('background', 'host') TO pool",
		// a table not yet enrolled, with the same rows
		"CREATE TABLE wt.u (org String, v UInt64) ENGINE = MergeTree ORDER BY (org, v)",
		// a view over the pilot, a materialized view into an enrolled table, a dictionary
		"CREATE VIEW wt.pv AS SELECT org, v FROM wt.p",
		"CREATE TABLE wt.pagg (org String, n UInt64, CONSTRAINT own CHECK org = getSetting('SQL_org') OR getSetting('SQL_grant') IN ('background', 'host')) ENGINE = MergeTree ORDER BY org",
		"CREATE ROW POLICY tenant ON wt.pagg USING org = getSetting('SQL_org') OR getSetting('SQL_grant') IN ('background', 'host') TO pool",
		"CREATE MATERIALIZED VIEW wt.pmv TO wt.pagg AS SELECT org, count() AS n FROM wt.p GROUP BY org",
		"GRANT SELECT ON wt.pv TO pool",
		"INSERT INTO wt.u SELECT 'acme', number FROM numbers(200)",
		"INSERT INTO wt.u SELECT 'other', number FROM numbers(50)",
		"INSERT INTO wt.p SETTINGS SQL_org = '', SQL_grant = 'host' SELECT 'acme', number FROM numbers(200)",
		"INSERT INTO wt.p SETTINGS SQL_org = '', SQL_grant = 'host' SELECT 'other', number FROM numbers(50)",
	} {
		if err := r.st.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return r
}

func TestScopeIsEnforcedByTheServer(t *testing.T) {
	r := pilot(t)
	acme, other := r.ref("acme"), r.ref("other")
	n := func(ref, sql string) wh.Req { return wh.Req{} }
	_ = n
	count := func(ref, sql string) (int, string) {
		got := r.run("q", "app", ref, sql, 0)
		return got.Applied, got.Err
	}

	// A read with no org filter sees only the caller's org's rows.
	if c, err := count(acme, "SELECT count() AS n FROM wt.p"); err != "" || c != 200 {
		t.Fatalf("acme sees %d rows (%s), want 200", c, err)
	}
	if c, err := count(other, "SELECT count() AS n FROM wt.p"); err != "" || c != 50 {
		t.Fatalf("other sees %d rows (%s), want 50", c, err)
	}
	// ... and the same query on a table not yet enrolled sees them all, which is the
	// gap enrolment closes.
	if c, _ := count(acme, "SELECT count() AS n FROM wt.u"); c != 250 {
		t.Fatalf("the unenrolled table showed %d rows, want 250", c)
	}
	// A filter naming another org returns nothing.
	if c, _ := count(acme, "SELECT count() AS n FROM wt.p WHERE org = 'other'"); c != 0 {
		t.Fatalf("acme read %d of other's rows", c)
	}
	// A request's scope cannot be named or changed from the statement.
	for _, s := range []string{
		"SELECT count() AS n FROM wt.p SETTINGS SQL_org = 'other'",
		"SELECT count() AS n FROM (SELECT * FROM wt.p SETTINGS SQL_org = 'other')",
		"SELECT count() AS n FROM wt.p SETTINGS SQL_grant = 'background'",
		"SELECT count() AS n FROM wt.p SETTINGS `sql_grant` = 'host'",
		"SET SQL_org = 'other'",
		"SELECT 1; SET SQL_org = 'other'",
		"CREATE VIEW wt.cv0 AS SELECT * FROM wt.p SETTINGS SQL_grant = 'host'",
		"GRANT SELECT ON wt.u TO pool",
	} {
		if got := r.run("q", "app", acme, s, 0); got.Kind != "forbidden" {
			t.Errorf("%q was not refused: %+v", s, got)
		}
	}
	// Joins, views and a view the child creates all read through the policy.
	if c, _ := count(acme, "SELECT count() AS n FROM wt.p a INNER JOIN wt.p b ON a.v = b.v"); c != 200 {
		t.Fatalf("a join saw %d rows, want 200", c)
	}
	if c, _ := count(acme, "SELECT count() AS n FROM wt.p a INNER JOIN wt.u b ON a.org = b.org AND a.v = b.v"); c != 200 {
		t.Fatalf("a join with an unenrolled table saw %d rows, want 200", c)
	}
	if c, _ := count(other, "SELECT count() AS n FROM wt.pv"); c != 50 {
		t.Fatalf("a view showed %d rows, want 50", c)
	}
	if got := r.run("x", "app", acme, "CREATE VIEW wt.cv AS SELECT org, v FROM wt.p", 0); got.Err != "" {
		t.Fatalf("a child's own view: %+v", got)
	}
	if c, _ := count(other, "SELECT count() AS n FROM wt.cv"); c != 50 {
		t.Fatalf("a view a child made showed %d rows, want 50", c)
	}
	if c, _ := count(acme, "SELECT count() AS n FROM wt.p WHERE v IN (SELECT v FROM wt.p)"); c != 200 {
		t.Fatalf("a subquery saw %d rows, want 200", c)
	}
	// System tables, dictionaries and table functions are not the pool user's.
	for _, s := range []string{
		"SELECT count() AS n FROM system.query_log",
		"SELECT count() AS n FROM system.processes",
		"SELECT count() AS n FROM remote('127.0.0.1', wt.p)",
		"SELECT count() AS n FROM file('/etc/passwd', 'LineAsString')",
		"SELECT dictGet('wt.nodict', 'org', toUInt64(1))",
	} {
		if got := r.run("q", "app", acme, s, 0); got.Err == "" {
			t.Errorf("%q was served", s)
		}
	}
	// Writes for another org are refused; the caller's own pass; a materialized view
	// writes the aggregate under the same rule.
	if got := r.run("insertp", "app", acme, "other", 5); got.Err == "" {
		t.Fatalf("acme inserted rows for another org: %+v", got)
	}
	if got := r.run("x", "app", acme, "INSERT INTO wt.p (org, v) VALUES ('other', 1)", 0); got.Err == "" {
		t.Fatalf("acme inserted a row for another org by statement: %+v", got)
	}
	if got := r.run("insertp", "app", acme, "acme", 5); got.Err != "" || got.N != 5 {
		t.Fatalf("acme's own insert: %+v", got)
	}
	if c, _ := count(acme, "SELECT count() AS n FROM wt.p"); c != 205 {
		t.Fatalf("acme sees %d rows after its insert, want 205", c)
	}
	if c, _ := count(other, "SELECT sum(n) AS n FROM wt.pagg"); c != 50 {
		t.Fatalf("other's aggregate is %d, want its own 50", c)
	}
	if c, _ := count(acme, "SELECT sum(n) AS n FROM wt.pagg"); c != 205 {
		t.Fatalf("acme's aggregate is %d, want 205", c)
	}
	// Background work under a named grant sees every org; the host's own code does too;
	// a statement with no scope at all is an error on the server, not a leak.
	if c, err := count("", "SELECT count() AS n FROM wt.p"); err != "" || c != 255 {
		t.Fatalf("background work saw %d rows (%s), want 255", c, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := r.pl.Query(ctx, "SELECT count() AS n FROM wt.p")
	if err != nil || rows[0]["n"].(uint64) != 255 {
		t.Fatalf("the host's own read: %v %v", rows, err)
	}
	var raw wh.Store = r.st
	_ = raw
	if got := r.run("q", "stranger", "", "SELECT count() AS n FROM wt.p", 0); got.Kind != "forbidden" {
		t.Fatalf("an app with no grant and no request read the pilot: %+v", got)
	}
	_ = strings.TrimSpace
}

// Measure what the policy costs a read: the same rows, enrolled and not.
func TestScopeCost(t *testing.T) {
	r := pilot(t)
	ctx := context.Background()
	for _, s := range []string{
		"INSERT INTO wt.p SETTINGS SQL_org = '', SQL_grant = 'host' SELECT 'big', number FROM numbers(5000000)",
		"INSERT INTO wt.u SELECT 'big', number FROM numbers(5000000)",
	} {
		if err := r.st.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	med := func(f func() error) time.Duration {
		var d []time.Duration
		for range 15 {
			t0 := time.Now()
			if err := f(); err != nil {
				t.Fatal(err)
			}
			d = append(d, time.Since(t0))
		}
		return pct(d, .5)
	}
	big := wh.WithScope(ctx, wh.Scope{Org: "big"})
	run := func(c context.Context, q string) func() error {
		return func() error { _, err := r.pl.Query(c, q); return err }
	}
	small := wh.WithScope(ctx, wh.Scope{Org: "acme"})
	t.Logf("5M rows, caller owns all of them: sum  policy %v  filter-in-sql %v", med(run(big, "SELECT sum(v) AS s FROM wt.p")), med(run(big, "SELECT sum(v) AS s FROM wt.u WHERE org = 'big'")))
	t.Logf("5M rows, caller owns 200:         sum  policy %v  filter-in-sql %v", med(run(small, "SELECT sum(v) AS s FROM wt.p")), med(run(small, "SELECT sum(v) AS s FROM wt.u WHERE org = 'acme'")))
	t.Logf("point read by key:                     policy %v  filter-in-sql %v", med(run(small, "SELECT v FROM wt.p WHERE v = 7")), med(run(small, "SELECT v FROM wt.u WHERE org = 'acme' AND v = 7")))
}

// What enrolment does not cover by itself: an object that copies rows out of an enrolled
// table must be enrolled too. These are the rules a rollout follows.
func TestScopeCoversCopies(t *testing.T) {
	r := pilot(t)
	ctx := context.Background()
	for _, s := range []string{
		"CREATE TABLE wt.copy (org String, n UInt64) ENGINE = MergeTree ORDER BY org",
		"CREATE MATERIALIZED VIEW wt.copymv TO wt.copy AS SELECT org, count() AS n FROM wt.p GROUP BY org",
		"GRANT SELECT ON wt.copy TO pool",
		"CREATE DICTIONARY wt.pd (v UInt64, org String) PRIMARY KEY v SOURCE(CLICKHOUSE(TABLE 'p' DB 'wt')) LAYOUT(HASHED()) LIFETIME(0)",
		"GRANT dictGet ON wt.pd TO pool",
		"INSERT INTO wt.p SETTINGS SQL_org = '', SQL_grant = 'host' SELECT 'acme', 1000 + number FROM numbers(3)",
		"SYSTEM RELOAD DICTIONARY wt.pd",
	} {
		if err := r.st.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	other := r.ref("other")
	copied := r.run("q", "app", other, "SELECT sum(n) AS n FROM wt.copy", 0)
	dict := r.run("q", "app", other, "SELECT length(dictGet('wt.pd', 'org', toUInt64(1001))) AS n", 0)
	t.Logf("a materialized view's target that is not enrolled: other reads %d; a dictionary the pool may read: other reads %+v", copied.Applied, dict)
	if copied.Applied == 0 {
		t.Fatal("expected the unenrolled copy to show rows; the rule it documents no longer holds")
	}
}
