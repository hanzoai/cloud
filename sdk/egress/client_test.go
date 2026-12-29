package egress

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestClientDefaultsAndCloneTransport(t *testing.T) {
	c := Client(0)
	if c.Timeout != DefaultTimeout {
		t.Fatalf("Client(0).Timeout = %v, want %v", c.Timeout, DefaultTimeout)
	}
	if c.Transport != nil {
		t.Fatalf("Client(0).Transport = %T, want nil (delegates to http.DefaultTransport)", c.Transport)
	}

	c2 := Client(5 * time.Second)
	if c2.Timeout != 5*time.Second {
		t.Fatalf("Client(5s).Timeout = %v, want 5s", c2.Timeout)
	}

	tr := CloneTransport()
	if tr == nil || tr.MaxIdleConns == 0 || tr.TLSHandshakeTimeout == 0 {
		t.Fatalf("CloneTransport returned untuned transport: %+v", tr)
	}

	// Verify CloneTransport still returns a tuned transport when http.DefaultTransport is *egress.Transport.
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	Install(func(context.Context, []byte) (Stream, error) { return nil, ErrRefused })

	tr2 := CloneTransport()
	if tr2 == nil || tr2.MaxIdleConns != 100 || !tr2.ForceAttemptHTTP2 {
		t.Fatalf("CloneTransport under egress.Transport = %+v", tr2)
	}

	c3 := ClientWithTransport(12*time.Second, func(tr *http.Transport) {
		tr.MaxIdleConnsPerHost = 32
	})
	if c3.Timeout != 12*time.Second {
		t.Fatalf("ClientWithTransport timeout = %v, want 12s", c3.Timeout)
	}
	if got := c3.Transport.(*http.Transport).MaxIdleConnsPerHost; got != 32 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want 32", got)
	}
	if cStream := ClientWithTransport(-1, nil); cStream.Timeout != 0 {
		t.Fatalf("streaming timeout = %v, want 0", cStream.Timeout)
	}
}

type unwrapRT struct{ base http.RoundTripper }

func (w *unwrapRT) RoundTrip(r *http.Request) (*http.Response, error) { return w.base.RoundTrip(r) }
func (w *unwrapRT) Unwrap() http.RoundTripper                         { return w.base }

func TestCloneTransportUnwrapsWrappedDefaultTransport(t *testing.T) {
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })

	custom := &http.Transport{
		MaxIdleConns:          77,
		IdleConnTimeout:       42 * time.Second,
		TLSHandshakeTimeout:   7 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	http.DefaultTransport = &unwrapRT{base: custom}

	got := CloneTransport()
	if got == custom {
		t.Fatal("CloneTransport returned uncloned pointer")
	}
	if got.MaxIdleConns != 77 || got.IdleConnTimeout != 42*time.Second {
		t.Fatalf("CloneTransport did not preserve unwrapped transport settings: MaxIdleConns=%d IdleConnTimeout=%v", got.MaxIdleConns, got.IdleConnTimeout)
	}

	// Self-referential Unwrap must not loop forever.
	loop := &unwrapRT{}
	loop.base = loop
	http.DefaultTransport = loop
	if fallback := CloneTransport(); fallback == nil || fallback.MaxIdleConns != 100 {
		t.Fatalf("CloneTransport on cyclic Unwrap = %+v, want fallback", fallback)
	}
}
