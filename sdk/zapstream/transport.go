package zapstream

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
	"zap-proto.io/go/transport/quic"
	"zap-proto.io/zip"
	"zap-proto.io/zip/wsx"
)

const beat = 20 * time.Second

// Mount must precede plugins with a /v1/* catch-all. Keep all three paths
// inside the host's existing authentication, rate and billing middleware.
func Mount(app *zip.App, h *Hub) {
	app.Raw(http.MethodPost, "/v1/zap", h.post)
	app.Raw(http.MethodGet, "/v1/ws", h.upgrade)
	app.Raw(http.MethodGet, "/v1/sse", h.sse)
}

func viewer(c *zip.Ctx) Viewer {
	if c.User() == "" {
		return Viewer{}
	}
	return Viewer{User: strings.Clone(c.User()), Org: strings.Clone(c.Org()), Super: c.IsAdmin()}
}

func headers(c *zip.Ctx, media string) {
	c.SetHeader("Content-Type", media)
	c.SetHeader("Cache-Control", "no-store, no-transform")
	c.SetHeader("X-Accel-Buffering", "no")
}

func writeFrame(w *bufio.Writer, msg []byte) error {
	var size [4]byte
	le.PutUint32(size[:], uint32(len(msg)))
	if _, err := w.Write(size[:]); err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	return w.Flush()
}

func (h *Hub) post(c *zip.Ctx) error {
	m, _, err := mime.ParseMediaType(c.Header("Content-Type"))
	if err != nil || m != zip.CallContentType {
		return c.NoContent(415)
	}
	raw := c.Body()
	call, err := parse(raw)
	if err != nil {
		return c.NoContent(400)
	}
	headers(c, zip.CallContentType)
	id := call.PromiseID
	single := func(code int) error {
		b := make([]byte, 4+rpc.ResponseHeaderSize)
		le.PutUint32(b, rpc.ResponseHeaderSize)
		rpc.WriteResponseHeader(b[4:], uint32(code), id, 0)
		return c.Bytes(code, b)
	}
	switch call.Method {
	case Ping:
		if len(call.Cap)+len(call.Payload) > 0 {
			return single(400)
		}
		return single(200)
	case Subscribe:
		sub, ok := decode(call.Payload)
		if !ok || len(call.Cap) > 0 {
			return single(400)
		}
		run, status := h.open(viewer(c), sub.topic, sub.cursor)
		if status != 200 {
			return single(status)
		}
		return c.SendStreamWriter(func(w *bufio.Writer) {
			write := func(code uint32, e *Event) error { return writeFrame(w, frame(id, code, sub, e)) }
			if write(200, nil) != nil {
				return
			}
			err := pump(run, func(e *Event) error {
				if e != nil && sub.size(*e) > maxFrame-rpc.ResponseHeaderSize {
					return errors.New("event exceeds frame size")
				}
				return write(200, e)
			})
			if err != nil {
				_ = write(503, nil)
			} else {
				_ = write(204, nil)
			}
		})
	default:
		return single(501)
	}
}

func (h *Hub) sse(c *zip.Ctx) error {
	name := strings.Clone(c.Query("topic"))
	var cursor uint64
	if v := c.Header("Last-Event-ID"); v != "" {
		var err error
		cursor, err = strconv.ParseUint(v, 10, 64)
		if err != nil {
			return c.NoContent(400)
		}
	}
	run, status := h.open(viewer(c), name, cursor)
	if status != 200 {
		return c.NoContent(status)
	}
	headers(c, "text/event-stream")
	return c.SendStreamWriter(func(w *bufio.Writer) {
		write := func(e *Event) error {
			if e == nil {
				_, _ = w.WriteString(": ready\n\n")
			} else {
				if e.JSON == nil {
					return errors.New("topic has no text adapter")
				}
				b, err := e.JSON()
				if err != nil {
					return err
				}
				if bytes.ContainsAny(b, "\r\n") || len(b) > maxFrame {
					return errors.New("invalid event data")
				}
				if e.Sequence != 0 {
					_, _ = fmt.Fprintf(w, "id: %d\n", e.Sequence)
				}
				_, _ = w.WriteString("data: ")
				_, _ = w.Write(b)
				_, _ = w.WriteString("\n\n")
			}
			return w.Flush()
		}
		if write(nil) == nil {
			_ = pump(run, write)
		}
	})
}

// The HTTP writer is a single owner. A blocked source is cancelled on the
// first failed flush. Never retain the Fiber context beyond the handler.
func pump(run Stream, write func(*Event) error) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan Event)
	written := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(e Event) error {
			select {
			case events <- e:
				// A publisher may reuse its bytes once emit returns.
				return <-written
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	tick := time.NewTicker(beat)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if err := write(nil); err != nil {
				return err
			}
		case e := <-events:
			err := write(&e)
			written <- err
			if err != nil {
				return err
			}
		case err := <-done:
			return err
		}
	}
}

func (h *Hub) upgrade(c *zip.Ctx) error {
	who := viewer(c)
	// Cross-origin browsers can read public feeds. Never borrow ambient
	// authority for a cross-origin socket.
	if origin := c.Header("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, string(c.Fiber().RequestCtx().Host())) {
			who = Viewer{}
		}
	}
	return wsx.Upgrade(func(conn *wsx.Conn) error {
		conn.SetReadLimit(maxFrame)
		refresh := func(string) error { return conn.SetReadDeadline(time.Now().Add(3 * beat)) }
		_ = refresh("")
		conn.SetPongHandler(refresh)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			t := time.NewTicker(beat)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					if conn.WriteControl(wsx.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
						_ = conn.Close()
						return
					}
				}
			}
		}()
		send := func(b []byte) error {
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			err := conn.WriteMessage(wsx.BinaryMessage, b)
			if err != nil {
				_ = conn.Close()
			}
			return err
		}
		s := h.session(who, func(p, status uint32, sub subscription, e *Event) error {
			return send(frame(p, status, sub, e))
		}, func(p, status uint32, body []byte) error {
			return send(rpc.BuildResponse(status, p, body))
		})
		defer s.close()
		for {
			kind, raw, err := conn.ReadMessage()
			if err != nil {
				return nil
			}
			if kind != wsx.BinaryMessage || s.receive(raw) != nil {
				_ = conn.WriteControl(wsx.CloseMessage, []byte{3, 235}, time.Now().Add(time.Second))
				return nil
			}
		}
	})(c)
}

// WebTransport shares the QUIC listener. Opening a stream confers no
// identity. Start the cleanup goroutine only after a successful upgrade.
func (h *Hub) WebTransport(sess *quic.Session) transport.Dispatch {
	var s *session
	return func(raw []byte) ([]byte, error) {
		if s == nil {
			s = h.session(Viewer{}, func(p, status uint32, sub subscription, e *Event) error {
				var b []byte
				if e != nil {
					b = sub.event(make([]byte, 0, sub.size(*e)), *e)
				}
				return sess.Push(p, status, b)
			}, sess.Push)
			go func() { <-sess.Done(); s.close() }()
		}
		return nil, s.receive(raw)
	}
}
