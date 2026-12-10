// Copyright © 2026 Hanzo AI. MIT License.

package device

// ws.go — ZAP over WebSocket relay for linked personal devices:
//
//	wss://api.hanzo.ai/v1/devices/<id>/zap
//	wss://zap.hanzo.ai/v1/devices/<id>/zap
//
// Both the linked device (host) and any web/mobile client (peer) dial out over
// standard HTTPS WebSockets (works natively through Cloudflare Tunnel with zero
// UDP 443 exposure). Each binary WebSocket frame carries one raw ZAP RPC
// envelope, wire-compatible with apps/dev/relay.go:
//   - First envelope carries the person's IAM bearer in call.Cap.
//   - Device ownership is verified in-process against the device store.
//   - Host attaches with methodHost (0xFFFF0001) and receives peer requests as
//     pushes `[u32 LE channel][request envelope]`, replying via methodReply
//     (0xFFFF0002) with `[u32 LE channel][response envelope]`.

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
	"zap-proto.io/zip/wsx"
)

const (
	wsDeviceMaxFrameBytes = 16 << 20
	wsDevicePingInterval  = 30 * time.Second
	wsDeviceIdleTimeout   = 90 * time.Second
	wsDeviceWriteTimeout  = 10 * time.Second

	// Wire-compatible with apps/dev/relay.go.
	methodHost  uint32 = 0xFFFF0001
	methodReply uint32 = 0xFFFF0002
)

type wsVerifier interface {
	Validate(raw string) (cloud.VerifiedIdentity, error)
}

var (
	deviceWSValidatorOnce sync.Once
	deviceWSValidator     wsVerifier
)

func defaultDeviceWSValidator() wsVerifier {
	deviceWSValidatorOnce.Do(func() {
		deviceWSValidator = cloud.NewTokenValidator(cloud.DiscoveryURL(), nil)
	})
	return deviceWSValidator
}

type relayPush func(promiseID, status uint32, body []byte) error

type deviceHub struct {
	mu    sync.Mutex
	hosts map[string]*attachedHost
}

var liveDevices = &deviceHub{hosts: map[string]*attachedHost{}}

type attachedHost struct {
	who     cloud.VerifiedIdentity
	push    relayPush
	promise uint32

	mu    sync.Mutex
	next  uint32
	peers map[uint32]relayPush
	gone  bool
}

func (u *deviceHub) attach(id string, h *attachedHost) {
	u.mu.Lock()
	old := u.hosts[id]
	u.hosts[id] = h
	u.mu.Unlock()
	if old != nil {
		old.end()
	}
}

func (u *deviceHub) detach(id string, h *attachedHost) {
	u.mu.Lock()
	if u.hosts[id] == h {
		delete(u.hosts, id)
	}
	u.mu.Unlock()
	h.end()
}

func (u *deviceHub) get(id string) *attachedHost {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hosts[id]
}

func (h *attachedHost) end() {
	h.mu.Lock()
	h.gone = true
	peers := h.peers
	h.peers = nil
	h.mu.Unlock()
	for _, p := range peers {
		_ = p(0, http.StatusConflict, []byte("device offline"))
	}
}

func (h *attachedHost) join(p relayPush) (uint32, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gone {
		return 0, false
	}
	h.next++
	if h.peers == nil {
		h.peers = map[uint32]relayPush{}
	}
	h.peers[h.next] = p
	return h.next, true
}

func (h *attachedHost) leave(ch uint32) {
	h.mu.Lock()
	delete(h.peers, ch)
	gone := h.gone
	h.mu.Unlock()
	if !gone {
		_ = h.push(h.promise, http.StatusOK, frameChannel(ch, nil))
	}
}

func (h *attachedHost) forward(ch uint32, env []byte) error {
	return h.push(h.promise, http.StatusOK, frameChannel(ch, env))
}

func (h *attachedHost) reply(payload []byte) {
	if len(payload) <= 4 {
		return
	}
	ch := binary.LittleEndian.Uint32(payload)
	r, err := rpc.ParseResponse(payload[4:])
	if err != nil {
		return
	}
	h.mu.Lock()
	p := h.peers[ch]
	h.mu.Unlock()
	if p != nil {
		_ = p(r.PromiseID, r.Status, r.Body)
	}
}

func frameChannel(ch uint32, env []byte) []byte {
	out := make([]byte, 4, 4+len(env))
	binary.LittleEndian.PutUint32(out, ch)
	return append(out, env...)
}

// zapWS upgrades GET /v1/devices/:id/zap (and /v1/sources/:id/zap) to a binary
// WebSocket carrying ZAP RPC envelopes.
func (o ops) zapWS(c *zip.Ctx) error {
	return o.serveZapWS(c, defaultDeviceWSValidator(), liveDevices)
}

func (o ops) serveZapWS(c *zip.Ctx, valid wsVerifier, hub *deviceHub) error {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" || strings.Contains(id, "/") {
		return zip.ErrBadRequest("device id is required")
	}

	return wsx.Upgrade(func(conn *wsx.Conn) error {
		o.runDeviceRelay(conn, id, valid, hub)
		return nil
	}, wsx.Config{
		CheckOrigin: func(*fasthttp.RequestCtx) bool { return true },
	})(c)
}

func (o ops) checkOwnership(ctx context.Context, org, subject, id string) error {
	sto, err := o.s.State.stores.For(namespaceOf(org))
	if err != nil {
		return err
	}
	r, err := sto.Get(ctx, subject, id)
	if err != nil {
		return err
	}
	if r.RevokedAt != 0 {
		return errNotFound
	}
	return nil
}

func (o ops) runDeviceRelay(conn *wsx.Conn, id string, valid wsVerifier, hub *deviceHub) {
	done := make(chan struct{})
	var (
		wmu    sync.Mutex
		closed bool
		host   *attachedHost
		peer   *attachedHost
		ch     uint32
	)
	defer func() {
		wmu.Lock()
		closed = true
		wmu.Unlock()
		close(done)
		if peer != nil {
			peer.leave(ch)
		}
		if host != nil {
			hub.detach(id, host)
		}
	}()

	writeBin := func(payload []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		if closed {
			return errors.New("ws closed")
		}
		_ = conn.SetWriteDeadline(time.Now().Add(wsDeviceWriteTimeout))
		return conn.WriteMessage(wsx.BinaryMessage, payload)
	}
	pushFn := func(promiseID, status uint32, body []byte) error {
		return writeBin(rpc.BuildResponse(status, promiseID, body))
	}

	conn.SetReadLimit(wsDeviceMaxFrameBytes)
	_ = conn.SetReadDeadline(time.Now().Add(wsDeviceIdleTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsDeviceIdleTimeout))
	})

	ticker := time.NewTicker(wsDevicePingInterval)
	defer ticker.Stop()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				wmu.Lock()
				if closed {
					wmu.Unlock()
					return
				}
				err := conn.WriteControl(wsx.PingMessage, nil, time.Now().Add(wsDeviceWriteTimeout))
				wmu.Unlock()
				if err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	for {
		typ, env, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsDeviceIdleTimeout))
		if typ != wsx.BinaryMessage || len(env) == 0 {
			continue
		}
		call, err := rpc.ParseRequest(env)
		if err != nil {
			return
		}

		if host == nil && peer == nil {
			if len(call.Cap) == 0 {
				_ = writeBin(rpc.BuildResponse(rpc.StatusUnauthorized, call.PromiseID, []byte("the first envelope carries the IAM bearer")))
				continue
			}
			who, err := valid.Validate(string(call.Cap))
			if err != nil || who.Subject == "" || who.Owner == "" {
				_ = writeBin(rpc.BuildResponse(rpc.StatusUnauthorized, call.PromiseID, []byte("the bearer is not valid")))
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			ownErr := o.checkOwnership(ctx, who.Owner, who.Subject, id)
			cancel()
			if ownErr != nil {
				_ = writeBin(rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("this device is not yours")))
				continue
			}
			if call.Method == methodHost {
				h := &attachedHost{who: who, push: pushFn, promise: call.PromiseID}
				hub.attach(id, h)
				host = h
				if err := writeBin(rpc.BuildResponse(http.StatusOK, call.PromiseID, nil)); err != nil {
					return
				}
				continue
			}
			h := hub.get(id)
			if h == nil {
				_ = writeBin(rpc.BuildResponse(http.StatusConflict, call.PromiseID, []byte("device offline")))
				continue
			}
			if h.who.Owner != who.Owner || h.who.Subject != who.Subject {
				_ = writeBin(rpc.BuildResponse(http.StatusForbidden, call.PromiseID, []byte("this device is not yours")))
				continue
			}
			cID, ok := h.join(pushFn)
			if !ok {
				_ = writeBin(rpc.BuildResponse(http.StatusConflict, call.PromiseID, []byte("device offline")))
				continue
			}
			peer = h
			ch = cID
		}

		if host != nil {
			if call.Method == methodReply {
				host.reply(call.Payload)
			}
			continue
		}
		if peer != nil {
			if err := peer.forward(ch, env); err != nil {
				_ = writeBin(rpc.BuildResponse(http.StatusConflict, call.PromiseID, []byte("device offline")))
			}
		}
	}
}
