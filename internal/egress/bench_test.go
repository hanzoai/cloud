package egress_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/internal/egress"
	wire "hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/egress/egresstest"
)

// The numbers a plugin pays for going through the host, against calling directly
// as every plugin does today. "Direct" is a child with a transport of its own, as a
// plugin is now; "egress" is the same child over the session to the host's one
// pooled transport. The upstream is a TLS server on loopback, so a new connection
// costs a real handshake, and the session stand-in opens a unix connection per
// stream, which is more than a multiplexed session costs: the egress figures here
// are an upper bound on added latency.

type upstream struct {
	srv   *httptest.Server
	conns atomic.Int64
	cfg   *tls.Config
}

func newUpstream(b *testing.B) *upstream {
	u := &upstream{}
	big := make([]byte, 1<<20)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			for range 64 {
				w.Write(big)
			}
			return
		}
		io.WriteString(w, `{"ok":true,"payload":"0123456789012345678901234567890123456789012345678901234567890123"}`)
	})
	u.srv = httptest.NewUnstartedServer(h)
	u.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			u.conns.Add(1)
		}
	}
	u.srv.StartTLS()
	b.Cleanup(u.srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(u.srv.Certificate())
	u.cfg = &tls.Config{RootCAs: pool}
	return u
}

func (u *upstream) transport() *http.Transport {
	return &http.Transport{TLSClientConfig: u.cfg, MaxIdleConnsPerHost: 32}
}

func (u *upstream) gate(b *testing.B) (*egresstest.Session, *egress.Gate) {
	host := u.srv.Listener.Addr().String()
	g := &egress.Gate{Policy: egress.Table{"c": {Hosts: []string{host}, MaxInflight: 1024, MaxRequest: 1 << 30, MaxResponse: 1 << 30}}, Upstream: u.transport()}
	s := egresstest.New(b, func(st wire.Stream) { g.Serve("c", st) })
	return s, g
}

func get(b *testing.B, c *http.Client, url string) {
	resp, err := c.Get(url)
	if err != nil {
		b.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// One small call on a warm connection: the added latency of the hop.
func BenchmarkWarmCall(b *testing.B) {
	u := newUpstream(b)
	b.Run("direct", func(b *testing.B) {
		c := &http.Client{Transport: u.transport()}
		get(b, c, u.srv.URL)
		b.ResetTimer()
		for range b.N {
			get(b, c, u.srv.URL)
		}
	})
	b.Run("egress", func(b *testing.B) {
		s, _ := u.gate(b)
		c := &http.Client{Transport: &wire.Transport{Open: s.Open}}
		get(b, c, u.srv.URL)
		b.ResetTimer()
		for range b.N {
			get(b, c, u.srv.URL)
		}
	})
}

// The first call a child makes. Direct, it dials and handshakes; through the host
// the connection is already open, because another child, or this one earlier, made
// it. A plugin started on demand makes this call once per start.
func BenchmarkFirstCallOfAFreshChild(b *testing.B) {
	u := newUpstream(b)
	b.Run("direct", func(b *testing.B) {
		for range b.N {
			tr := u.transport()
			get(b, &http.Client{Transport: tr}, u.srv.URL)
			tr.CloseIdleConnections()
		}
	})
	b.Run("egress", func(b *testing.B) {
		s, _ := u.gate(b)
		get(b, &http.Client{Transport: &wire.Transport{Open: s.Open}}, u.srv.URL) // the host's pool is warm
		b.ResetTimer()
		for range b.N {
			get(b, &http.Client{Transport: &wire.Transport{Open: s.Open}}, u.srv.URL)
		}
	})
}

// Many children each making a few calls: how many connections the upstream sees.
func BenchmarkFleet(b *testing.B) {
	const children, calls = 40, 5
	run := func(b *testing.B, mk func() http.RoundTripper, u *upstream) {
		u.conns.Store(0)
		for range b.N {
			var wg sync.WaitGroup
			for range children {
				wg.Add(1)
				go func() {
					defer wg.Done()
					c := &http.Client{Transport: mk()}
					for range calls {
						get(b, c, u.srv.URL)
					}
				}()
			}
			wg.Wait()
		}
		b.ReportMetric(float64(u.conns.Load())/float64(b.N), "upstream-conns/op")
	}
	b.Run("direct", func(b *testing.B) {
		u := newUpstream(b)
		run(b, func() http.RoundTripper { return u.transport() }, u)
	})
	b.Run("egress", func(b *testing.B) {
		u := newUpstream(b)
		s, _ := u.gate(b)
		run(b, func() http.RoundTripper { return &wire.Transport{Open: s.Open} }, u)
	})
}

// 64 MiB down: what the hop costs a large body.
func BenchmarkDownload64MiB(b *testing.B) {
	u := newUpstream(b)
	b.Run("direct", func(b *testing.B) {
		c := &http.Client{Transport: u.transport()}
		b.SetBytes(64 << 20)
		for range b.N {
			get(b, c, u.srv.URL+"/big")
		}
	})
	b.Run("egress", func(b *testing.B) {
		s, _ := u.gate(b)
		c := &http.Client{Transport: &wire.Transport{Open: s.Open}}
		b.SetBytes(64 << 20)
		for range b.N {
			get(b, c, u.srv.URL+"/big")
		}
	})
}

type stub struct{}

func (stub) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{}, ContentLength: 2, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
}

// The hop alone: an upstream that answers at once, so what is measured is the
// session stream, the head, the chunk frames and the goroutines, and nothing of
// the network. The stand-in session opens a unix connection per stream; a
// multiplexed session does not, so this is the ceiling of the hop's cost.
func BenchmarkHop(b *testing.B) {
	g := &egress.Gate{Policy: egress.Table{"c": {Hosts: []string{"x.example"}}}, Upstream: stub{}}
	s := egresstest.New(b, func(st wire.Stream) { g.Serve("c", st) })
	c := &http.Client{Transport: &wire.Transport{Open: s.Open}}
	b.ResetTimer()
	for range b.N {
		get(b, c, "http://x.example/")
	}
}

// The stand-in's own cost: a unix connect, accept and close, with nothing sent.
func BenchmarkStandInStream(b *testing.B) {
	s := egresstest.New(b, func(st wire.Stream) { st.Close() })
	for range b.N {
		st, err := s.Open(context.Background())
		if err != nil {
			b.Fatal(err)
		}
		io.Copy(io.Discard, st)
		st.Close()
	}
}
