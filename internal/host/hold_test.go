package host

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/hanzoai/pgx/v5"
	_ "github.com/hanzoai/pgx/v5/stdlib"

	"hanzo.ai/cloud/internal/sqltest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
)

// A server's refusal stops the boot and a passing condition holds it, as they
// come from the server itself, through the same opening the boot does.
// CLOUD_TEST_SQL_DSN names the server; the roles the cases need are made through
// CLOUD_TEST_SQL_ADMIN_DSN, or through it when that may create roles.
func TestUnwritableStore(t *testing.T) {
	dsn := os.Getenv(sqltest.Env)
	if dsn == "" {
		t.Skip(sqltest.Env + " is not set")
	}
	base, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", cmp.Or(os.Getenv("CLOUD_TEST_SQL_ADMIN_DSN"), dsn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	// role makes a login of its own for a case, and gives the DSN that uses it.
	role := func(t *testing.T, name, with, password string) *url.URL {
		t.Helper()
		_, _ = admin.Exec("DROP ROLE IF EXISTS " + name)
		if _, err := admin.Exec("CREATE ROLE " + name + " LOGIN " + with); err != nil {
			t.Skipf("cannot create a role on this server: %v", err)
		}
		t.Cleanup(func() { _, _ = admin.Exec("DROP ROLE IF EXISTS " + name) })
		u := *base
		u.User = url.UserPassword(name, password)
		return &u
	}
	missing := *base
	missing.Path = "/hold_no_such_database"
	nobody := *base
	nobody.User = url.User("hold_no_such_role")

	// opened is the error the boot gets for this DSN.
	opened := func(t *testing.T, u *url.URL) error {
		t.Setenv("CLOUD_SQL_DSN", u.String())
		t.Setenv("CLOUD_ENV", "test")
		rec, err := Recorder(&cloud.Config{DataDir: t.TempDir()}, nil, "cloud", true)
		if err == nil {
			_ = rec.Close()
		}
		return err
	}
	for _, c := range []struct {
		name, code string
		dsn        func(*testing.T) *url.URL
		held       bool
	}{
		{"wrong password", "28P01", func(t *testing.T) *url.URL { return role(t, "hold_password", "PASSWORD 'right'", "wrong") }, false},
		{"no such role", "28000", func(*testing.T) *url.URL { return &nobody }, false},
		{"missing database", "3D000", func(*testing.T) *url.URL { return &missing }, false},
		{"too many connections", "53300", func(t *testing.T) *url.URL { return role(t, "hold_full", "CONNECTION LIMIT 0", "") }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := c.dsn(t)
			if c.code == "28P01" {
				if conn, err := pgx.Connect(context.Background(), u.String()); err == nil {
					_ = conn.Close(context.Background())
					t.Skip("this server trusts the role without a password")
				}
			}
			err := opened(t, u)
			if codes := cloud.SQLStates(err); len(codes) == 0 || codes[0] != c.code {
				t.Fatalf("err = %v, want SQLSTATE %s", err, c.code)
			}
			if got := unwritableStore(err); got != c.held {
				t.Fatalf("held = %v, want %v: %v", got, c.held, err)
			}
		})
	}

	// Several addresses: one that does not answer and one that refuses is a
	// refusal; none answering is not.
	// Where the server is, whichever way the DSN says it: a host or a socket.
	server, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	host, port := server.Host, strconv.Itoa(int(server.Port))
	for _, c := range []struct {
		name, hosts, ports string
		held               bool
	}{
		{"dead then refusing", host + "," + host, "1," + port, false},
		{"all dead", host + "," + host, "1,2", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn, err := pgx.Connect(context.Background(), "host="+c.hosts+" port="+c.ports+
				" user="+server.User+" dbname=hold_no_such_database sslmode=disable")
			if err == nil {
				_ = conn.Close(context.Background())
				t.Fatal("connected")
			}
			if got := unwritableStore(err); got != c.held {
				t.Fatalf("held = %v, want %v: %v", got, c.held, err)
			}
		})
	}
}

// A connection that breaks before any reply is held for.
func TestUnwritableStoreBrokenConnection(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("open audit store: %w", io.ErrUnexpectedEOF),
		fmt.Errorf("reach hanzo-sql: %w", &net.OpError{Op: "dial", Err: errors.New("refused")}),
		context.DeadlineExceeded,
	} {
		if !unwritableStore(err) {
			t.Errorf("%v is not held for", err)
		}
	}
	if unwritableStore(errors.New("the database is bound to another deployment")) {
		t.Error("a binding refusal passes with time, it says")
	}
}

// While the trail cannot open, the port answers alive and not ready; once it
// opens the port is free for the real listener.
func TestHoldForTrail(t *testing.T) {
	prevFirst, prevMax := holdFirst, holdMax
	holdFirst, holdMax = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { holdFirst, holdMax = prevFirst, prevMax })

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	writable := make(chan struct{})
	want := &audit.Recorder{}
	got := make(chan *audit.Recorder, 1)
	go func() {
		rec, err := holdForTrail(addr, nil, io.ErrUnexpectedEOF, func() (*audit.Recorder, error) {
			select {
			case <-writable:
				return want, nil
			default:
				return nil, io.ErrUnexpectedEOF
			}
		})
		if err != nil {
			t.Error(err)
		}
		got <- rec
	}()

	status := func(path string) int {
		for range 100 {
			resp, err := http.Get("http://" + addr + path)
			if err == nil {
				_ = resp.Body.Close()
				return resp.StatusCode
			}
			time.Sleep(10 * time.Millisecond)
		}
		return 0
	}
	for path, code := range map[string]int{"/healthz": 200, "/health": 200, "/v1/health": 200, "/readyz": 503, "/v1/iam/oauth/token": 503} {
		if c := status(path); c != code {
			t.Errorf("%s = %d, want %d", path, c, code)
		}
	}
	close(writable)
	if rec := <-got; rec != want {
		t.Fatal("the opened trail was not returned")
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("the port is still held: %v", err)
	}
	_ = l.Close()
}
