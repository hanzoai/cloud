package dev

// ws.go — ZAP over WebSocket on the HTTP router (/v1/dev/zap/:id), so browsers
// and Cloudflare Tunnel deployments that carry HTTP/2 + WebSocket (without UDP
// 443 QUIC WebTransport) speak the exact same ZAP binary RPC framing.
//
// Each binary WebSocket message carries one raw ZAP RPC envelope (request in,
// response out), reusing the same bridge, IAM bearer verification, and relay
// hub as zap.go.

import (
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/rpc"

	"github.com/hanzoai/cloud/sdk"
	"github.com/zap-proto/zip"
	"github.com/zap-proto/zip/wsx"
)

const (
	wsZapMaxFrameBytes = 16 << 20
	wsZapPingInterval  = 30 * time.Second
	wsZapIdleTimeout   = 90 * time.Second
	wsZapWriteTimeout  = 10 * time.Second
)

var (
	wsValidatorOnce sync.Once
	wsValidator     verifier
)

func defaultWSValidator() verifier {
	wsValidatorOnce.Do(func() {
		wsValidator = cloud.NewTokenValidator(cloud.DiscoveryURL(), nil)
	})
	return wsValidator
}

// wsZap upgrades GET /v1/dev/zap/:id to a binary WebSocket carrying ZAP RPC
// envelopes. Origin is unrestricted because browsers authenticate with an IAM
// bearer in the first ZAP envelope (same model as crossOrigin in zap.go).
func wsZap(c *zip.Ctx) error {
	return serveWSZap(c, defaultWSValidator())
}

func serveWSZap(c *zip.Ctx, valid verifier) error {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" || strings.Contains(id, "/") {
		return zip.ErrBadRequest("dev: session or device id is required")
	}
	query, _ := url.ParseQuery(string(c.Fiber().Request().URI().QueryString()))

	return wsx.Upgrade(func(conn *wsx.Conn) error {
		runWSBridge(conn, id, query, valid)
		return nil
	}, wsx.Config{
		CheckOrigin: func(*fasthttp.RequestCtx) bool { return true },
	})(c)
}

func runWSBridge(conn *wsx.Conn, id string, query url.Values, valid verifier) {
	done := make(chan struct{})
	defer close(done)

	var wmu sync.Mutex
	writeBin := func(payload []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(wsZapWriteTimeout))
		return conn.WriteMessage(wsx.BinaryMessage, payload)
	}

	b := &bridge{
		id:    id,
		valid: valid,
		query: query,
		done:  done,
		push: func(promiseID, status uint32, body []byte) error {
			return writeBin(rpc.BuildResponse(status, promiseID, body))
		},
	}

	conn.SetReadLimit(wsZapMaxFrameBytes)
	_ = conn.SetReadDeadline(time.Now().Add(wsZapIdleTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsZapIdleTimeout))
	})

	ticker := time.NewTicker(wsZapPingInterval)
	defer ticker.Stop()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				wmu.Lock()
				err := conn.WriteControl(wsx.PingMessage, nil, time.Now().Add(wsZapWriteTimeout))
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
		_ = conn.SetReadDeadline(time.Now().Add(wsZapIdleTimeout))
		if typ != wsx.BinaryMessage || len(env) == 0 {
			continue
		}
		reply, err := b.dispatch(env)
		if err != nil {
			return
		}
		if len(reply) > 0 {
			if err := writeBin(reply); err != nil {
				return
			}
		}
	}
}
