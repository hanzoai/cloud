package sqltest

// silent.go — a server that stops answering without closing anything, which is what
// a database host that loses power looks like to its clients.

import (
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hanzoai/pgx/v5"
)

// Proxy stands between a test and its PostgreSQL server.
type Proxy struct {
	// DSN reaches the test's database through the proxy.
	DSN string

	ln            net.Listener
	network, addr string

	mu    sync.Mutex
	hole  bool
	links []*atomic.Bool // set: this link passes nothing on, ever again
	conns []net.Conn
}

// Silent puts a proxy in front of dsn, a database [Server] made, and closes it with
// the test.
func Silent(t testing.TB, dsn string) *Proxy {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{network: "tcp", addr: net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))}
	if strings.HasPrefix(cfg.Host, "/") {
		p.network, p.addr = "unix", cfg.Host+"/.s.PGSQL."+strconv.Itoa(int(cfg.Port))
	}
	if p.ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	u := &url.URL{Scheme: "postgres", Host: p.ln.Addr().String(), Path: "/" + cfg.Database, RawQuery: "sslmode=disable"}
	u.User = url.UserPassword(cfg.User, cfg.Password)
	p.DSN = u.String()
	go p.serve()
	t.Cleanup(p.close)
	return p
}

// Hole stops every connection, open or yet to be made, from passing anything on.
func (p *Proxy) Hole() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hole = true
	for _, dead := range p.links {
		dead.Store(true)
	}
}

// Heal lets new connections through. The ones Hole stopped stay silent, as the
// connections of a host that restarted do.
func (p *Proxy) Heal() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hole = false
}

func (p *Proxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial(p.network, p.addr)
		if err != nil {
			_ = client.Close()
			continue
		}
		dead := &atomic.Bool{}
		p.mu.Lock()
		dead.Store(p.hole)
		p.links = append(p.links, dead)
		p.conns = append(p.conns, client, server)
		p.mu.Unlock()
		go pass(server, client, dead)
		go pass(client, server, dead)
	}
}

// pass copies from src to dst until the link dies, and after that reads and discards:
// the sender is acknowledged and hears nothing.
func pass(dst, src net.Conn, dead *atomic.Bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && !dead.Load() {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				err = werr
			}
		}
		if err != nil {
			if !dead.Load() {
				_ = dst.Close()
			}
			return
		}
	}
}

func (p *Proxy) close() {
	_ = p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
}
