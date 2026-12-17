// Package egress is the host side of a plugin's outbound HTTP. A plugin writes
// each request onto one stream of its session ([hanzo.ai/cloud/sdk/egress]); the
// Gate here applies the policy of the child that owns the session, makes the call
// over pooled connections that outlive the request, and records it.
//
// # What decides a call
//
// Who is asking is the session, never a field of the request: [Gate.Serve] is
// handed the child's name by whatever accepted the session, so a child cannot
// borrow another's allowance. The child's [Rule] names the hosts it may reach and
// bounds its concurrency, body bytes and time. Then the address check: the
// upstream's dialer judges the IP the socket is about to connect to, after
// resolution, so a name that is allowed and answers with a private or metadata
// address is refused at the connect, which is what makes DNS rebinding fail. The
// host follows no redirects; each hop is a new request from the child, judged
// afresh.
//
// # What it keeps
//
// Metrics and the audit chain through [Recorder]. See [Call] for what a record
// holds and, as to the point, what it never does.
package egress

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/outbound"

	wire "hanzo.ai/cloud/sdk/egress"
)

// Secrets resolves a sealed credential by reference. Deps.Secret() has this shape.
type Secrets func(ctx context.Context, ref string) ([]byte, error)

// Gate serves the egress streams of every child.
type Gate struct {
	// Policy says what each child may do. Required.
	Policy Policy
	// Upstream makes the calls. Nil means [Upstream], the pooled transport that
	// refuses non-public addresses. A test may substitute one.
	Upstream http.RoundTripper
	// Secrets resolves Rule.Inject. Nil refuses any call that needs one.
	Secrets Secrets
	// Record receives every finished call. Nil records nothing.
	Record Recorder

	mu   sync.Mutex
	sems map[string]chan struct{}
	keys map[string]cached
}

type cached struct {
	value   string
	expires time.Time
}

// credentialTTL is how long a resolved credential is reused before KMS is asked
// again, so a rotated key takes effect within it.
const credentialTTL = time.Minute

// Upstream is the transport the host calls out with: connections pooled per host
// and kept open between calls from every child, no proxy from the environment, no
// redirects, and a dialer that connects only to public addresses.
func Upstream() http.RoundTripper {
	t := outbound.Client(outbound.Options{}).Transport.(*http.Transport)
	t.MaxIdleConnsPerHost = 32
	t.MaxIdleConns = 512
	t.IdleConnTimeout = 90 * time.Second
	return t
}

// Serve answers the one request on st for child, then closes st. It returns when
// the exchange is over.
func (g *Gate) Serve(child string, st wire.Stream) {
	defer st.Close()
	start := time.Now()
	call := Call{Child: child}
	br := bufio.NewReaderSize(st, 8<<10)
	h, err := wire.ReadRequest(br)
	if err != nil {
		return
	}
	call.Org, call.Method = h.Org, h.Method

	refuse := func(reason string, f string, a ...any) {
		call.Outcome, call.Reason, call.Elapsed = "refused", reason, time.Since(start)
		_ = wire.WriteResponse(st, &wire.Response{Flags: wire.FlagRefused, Message: fmt.Sprintf(f, a...)})
		g.record(call)
	}

	rule, ok := g.Policy.Rule(child)
	if !ok {
		refuse("policy", "no egress policy for %s", child)
		return
	}
	u, err := url.Parse(h.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		refuse("url", "request address is not an http or https URL")
		return
	}
	call.Host = strings.ToLower(u.Host)
	call.Tenant = rule.wildcard()
	if !rule.Permits(u) {
		refuse("host", "host %s is not permitted for %s", call.Host, child)
		return
	}
	release, ok := g.acquire(child, rule)
	if !ok {
		refuse("busy", "%s has %d calls in flight", child, rule.inflight())
		return
	}
	defer release()

	secret := ""
	if in, ok := rule.injection(u); ok {
		if secret, err = g.credential(context.Background(), in.Secret); err != nil {
			refuse("credential", "credential for %s is unavailable", call.Host)
			return
		}
		secret = in.Prefix + secret
		call.Keyed = true
	}

	timeout := rule.duration()
	if h.Timeout > 0 {
		timeout = min(timeout, time.Duration(h.Timeout)*time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var reused atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused.Store(i.Reused) }})

	upgrade := h.Flags&wire.FlagUpgrade != 0
	var in counter
	req, err := http.NewRequestWithContext(ctx, h.Method, u.String(), nil)
	if err != nil {
		refuse("url", "request is malformed")
		return
	}
	req.Host = h.Host
	for _, p := range h.Header {
		switch http.CanonicalHeaderKey(p.Name) {
		case "Host", "Content-Length", "Transfer-Encoding", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer":
			continue
		case "Connection", "Upgrade":
			if !upgrade {
				continue
			}
		}
		if secret != "" && strings.EqualFold(p.Name, injectHeader(rule, u)) {
			continue
		}
		req.Header.Add(p.Name, p.Value)
	}
	if secret != "" {
		req.Header.Set(injectHeader(rule, u), secret)
	}
	switch {
	case upgrade:
		req.Body, req.ContentLength = nil, 0
	case h.ContentLength == 0:
		req.Body, req.ContentLength = http.NoBody, 0
		go g.leave(br, wire.NewChunkReader(br), cancel, true)
	default:
		req.ContentLength = h.ContentLength
		body := in.wrap(&capped{r: wire.NewChunkReader(br), left: rule.request(), what: "request"})
		req.Body = &watched{Reader: body, after: func() { go g.leave(br, nil, cancel, false) }}
	}

	rt := g.Upstream
	if rt == nil {
		rt = defaultUpstream
	}
	resp, err := rt.RoundTrip(req)
	call.Reused = reused.Load()
	call.In = in.n.Load()
	if err != nil {
		call.Outcome, call.Reason = classify(ctx, err)
		call.Elapsed = time.Since(start)
		_ = wire.WriteResponse(st, &wire.Response{Flags: wire.FlagRefused, Message: "upstream: " + call.Reason})
		g.record(call)
		return
	}
	defer resp.Body.Close()
	call.Status = resp.StatusCode

	head := &wire.Response{Status: resp.StatusCode, ContentLength: resp.ContentLength}
	for name, vs := range resp.Header {
		for _, v := range vs {
			head.Header = append(head.Header, wire.Pair{Name: name, Value: v})
		}
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		if rwc, ok := resp.Body.(io.ReadWriteCloser); ok && upgrade {
			head.Flags |= wire.FlagUpgrade
			if err := wire.WriteResponse(st, head); err != nil {
				return
			}
			stop := time.AfterFunc(timeout, func() { _ = rwc.Close() })
			call.In, call.Out = g.pipe(br, st, rwc)
			stop.Stop()
			call.Outcome, call.Elapsed = "ok", time.Since(start)
			g.record(call)
			return
		}
	}
	if err := wire.WriteResponse(st, head); err != nil {
		call.Outcome, call.Reason, call.Elapsed = "canceled", "caller", time.Since(start)
		g.record(call)
		return
	}
	var out counter
	sk := &sink{w: st}
	cw := wire.NewChunkWriter(sk)
	_, rerr := cw.ReadFrom(out.wrap(&capped{r: resp.Body, left: rule.response(), what: "response"}))
	call.Out = out.n.Load()
	call.Elapsed = time.Since(start)
	switch {
	case rerr == nil:
		call.Outcome = "ok"
	case sk.err != nil:
		call.Outcome, call.Reason = "canceled", "caller"
	default:
		call.Outcome, call.Reason = classify(ctx, rerr)
		rerr = errors.New(reasons[call.Reason])
	}
	if call.Outcome != "canceled" {
		_ = cw.End(rerr)
	}
	g.record(call)
}

func (g *Gate) record(c Call) {
	if g.Record != nil {
		g.Record.Record(context.Background(), c)
	}
}

func injectHeader(r Rule, u *url.URL) string {
	in, _ := r.injection(u)
	return in.Header
}

var defaultUpstream = Upstream()

// acquire takes one of the child's in-flight slots without waiting.
func (g *Gate) acquire(child string, r Rule) (func(), bool) {
	g.mu.Lock()
	if g.sems == nil {
		g.sems = map[string]chan struct{}{}
	}
	sem, ok := g.sems[child]
	if !ok || cap(sem) != r.inflight() {
		sem = make(chan struct{}, r.inflight())
		g.sems[child] = sem
	}
	g.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, true
	default:
		return nil, false
	}
}

// credential resolves ref through Secrets, reusing the answer for credentialTTL.
func (g *Gate) credential(ctx context.Context, ref string) (string, error) {
	g.mu.Lock()
	if c, ok := g.keys[ref]; ok && time.Now().Before(c.expires) {
		g.mu.Unlock()
		return c.value, nil
	}
	g.mu.Unlock()
	if g.Secrets == nil {
		return "", errors.New("no secret store")
	}
	b, err := g.Secrets(ctx, ref)
	if err != nil || len(b) == 0 {
		return "", errors.New("secret unavailable")
	}
	v := strings.TrimSpace(string(b))
	g.mu.Lock()
	if g.keys == nil {
		g.keys = map[string]cached{}
	}
	g.keys[ref] = cached{v, time.Now().Add(credentialTTL)}
	g.mu.Unlock()
	return v, nil
}

// leave waits for the child to go. The child keeps its side of the stream open
// until it has read the whole response, so the stream ending first means the
// caller has abandoned the call and the upstream work is wasted.
func (g *Gate) leave(br *bufio.Reader, drain io.Reader, cancel context.CancelFunc, first bool) {
	if first && drain != nil {
		_, _ = io.Copy(io.Discard, drain)
	}
	_, _ = io.Copy(io.Discard, br)
	cancel()
}

// pipe joins the child's stream and an upgraded upstream connection, each way raw,
// until both are done, and returns the bytes that went up and down.
func (g *Gate) pipe(br *bufio.Reader, st wire.Stream, up io.ReadWriteCloser) (in, out int64) {
	done := make(chan int64, 1)
	go func() {
		n, _ := io.Copy(up, br)
		_ = up.Close()
		done <- n
	}()
	out, _ = io.Copy(st, up)
	_ = st.CloseWrite()
	_ = up.Close()
	in = <-done
	return in, out
}

// sink remembers whether a write failed, which is the caller having left: a read
// error from the upstream and a write error to the child come out of the same
// copy and mean different things.
type sink struct {
	w   io.Writer
	err error
}

func (s *sink) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		s.err = err
	}
	return n, err
}

// classify names how a call failed from a closed set, so a record never holds the
// error text, which can carry an address or a URL.
func classify(ctx context.Context, err error) (outcome, reason string) {
	switch {
	case errors.Is(err, outbound.ErrRefused):
		return "refused", "address"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout", "deadline"
	case errors.Is(ctx.Err(), context.Canceled):
		return "canceled", "caller"
	case strings.Contains(err.Error(), "too large"):
		return "error", "toolarge"
	default:
		return "error", "upstream"
	}
}

// reasons is what a child is told of a failure, by class.
var reasons = map[string]string{
	"deadline": "deadline exceeded",
	"caller":   "canceled",
	"toolarge": "body too large",
	"upstream": "upstream failed",
}

// counter counts the bytes read through it.
type counter struct{ n atomic.Int64 }

type counting struct {
	r io.Reader
	c *counter
}

func (c *counting) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.c.n.Add(int64(n))
	return n, err
}

func (c *counter) wrap(r io.Reader) *counting { return &counting{r: r, c: c} }

// capped fails a read past left bytes instead of truncating, so a body over its
// limit is an error and never a short answer that looks complete.
type capped struct {
	r    io.Reader
	left int64
	what string
}

func (c *capped) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, fmt.Errorf("egress: %s body too large", c.what)
	}
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	if int64(n) > c.left {
		n, c.left = int(c.left), -1
		return n, fmt.Errorf("egress: %s body too large", c.what)
	}
	c.left -= int64(n)
	return n, err
}

// watched is a request body that runs after once it ends.
type watched struct {
	io.Reader
	after func()
	once  sync.Once
}

func (w *watched) Close() error { return nil }

func (w *watched) Read(p []byte) (int, error) {
	n, err := w.Reader.Read(p)
	if err != nil {
		w.once.Do(w.after)
	}
	return n, err
}
