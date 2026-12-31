// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package plane

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/valyala/fasthttp"
	zaplib "lux.network/zap"
	"zap-proto.io/zip"
)

// DefaultZAPPort is the canonical Pure-PQ ZAP port (HIP-0114) used when
// dialing port-less zap://<host> URLs.
const DefaultZAPPort = "9999"

// DefaultPeerZAPPort is the legacy primary Pure-PQ ZAP peer listener port
// (:9653) preserved for bare peer hostnames during fleet cutover.
const DefaultPeerZAPPort = "9653"

// ZAPMsgContext carries connection-level identity for multiplexed ZAP message
// handlers dispatched on the primary Pure-PQ mTLS 1.3 ZAP listener (:9653).
type ZAPMsgContext struct {
	PeerID string
	PQMTLS bool
}

// ZAPMsgHandler handles one incoming binary ZAP message dispatched by msg_type
// (upper byte of ZAP flags) on the primary Pure-PQ ZAP listener (:9653).
type ZAPMsgHandler func(ctx context.Context, meta ZAPMsgContext, msg *zaplib.Message) (*zaplib.Message, error)

var (
	zapMuxMu       sync.RWMutex
	zapMsgHandlers = map[uint16]ZAPMsgHandler{}
	zapRoutes      = map[string]fasthttp.RequestHandler{}
	zapPeerTLS     = map[string]*tls.Config{}
)

// RegisterZAPHandler registers (or removes when h == nil) a binary ZAP message
// handler for msgType on the primary Pure-PQ ZAP listener (:9653).
func RegisterZAPHandler(msgType uint16, h ZAPMsgHandler) {
	zapMuxMu.Lock()
	defer zapMuxMu.Unlock()
	if h == nil {
		delete(zapMsgHandlers, msgType)
		return
	}
	zapMsgHandlers[msgType] = h
}

func lookupZAPHandler(msgType uint16) ZAPMsgHandler {
	zapMuxMu.RLock()
	h := zapMsgHandlers[msgType]
	zapMuxMu.RUnlock()
	return h
}

// RegisterZAPRoute registers (or removes when h == nil) a route served directly
// over the primary Pure-PQ ZAP listener (:9653) ahead of the default router
// (e.g. /v1/o11y/otlp/* and /metrics over ZAP without disturbing browser routes).
func RegisterZAPRoute(method, path string, h fasthttp.RequestHandler) {
	key := strings.ToUpper(strings.TrimSpace(method)) + " " + strings.TrimSpace(path)
	zapMuxMu.Lock()
	defer zapMuxMu.Unlock()
	if h == nil {
		delete(zapRoutes, key)
		return
	}
	zapRoutes[key] = h
}

func lookupZAPRoute(method, path string) fasthttp.RequestHandler {
	key := strings.ToUpper(method) + " " + path
	zapMuxMu.RLock()
	h := zapRoutes[key]
	zapMuxMu.RUnlock()
	return h
}

// RegisterPeerTLS registers (or clears when cfg == nil) a deployment-derived
// Pure-PQ mTLS 1.3 server TLS config keyed by TLS SNI (e.g.
// coord.PeerServerName) so pod-to-pod peer RPCs terminate on the primary :9653
// listener instead of binding a separate :8443 side-listener.
func RegisterPeerTLS(serverName string, cfg *tls.Config) {
	sni := strings.ToLower(strings.TrimSpace(serverName))
	if sni == "" {
		return
	}
	zapMuxMu.Lock()
	defer zapMuxMu.Unlock()
	if cfg == nil {
		delete(zapPeerTLS, sni)
		return
	}
	zapPeerTLS[sni] = wrapPlaneServerTLS(cfg)
}

func lookupPeerTLS(serverName string) *tls.Config {
	sni := strings.ToLower(strings.TrimSpace(serverName))
	if sni == "" {
		return nil
	}
	zapMuxMu.RLock()
	cfg := zapPeerTLS[sni]
	zapMuxMu.RUnlock()
	return cfg
}

func defaultRegisteredPeerTLS() *tls.Config {
	zapMuxMu.RLock()
	defer zapMuxMu.RUnlock()
	for _, cfg := range zapPeerTLS {
		if cfg != nil {
			return cfg
		}
	}
	return nil
}

// NormalizePeerAddr ensures a peer address includes a port.
//
//   - Port-less zap:// (and cutover zap+*://) URLs default to DefaultZAPPort
//     ("9999", HIP-0114), preserving any explicit :port verbatim.
//   - Bare peer hostnames without a scheme default to the primary peer ZAP port
//     (CLOUD_ZAP_LISTEN port or DefaultPeerZAPPort "9653") during cutover.
func NormalizePeerAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if strings.Contains(addr, "://") {
		if u, err := url.Parse(addr); err == nil && u.Hostname() != "" {
			port := u.Port()
			if port == "" {
				port = DefaultZAPPort
			}
			return net.JoinHostPort(u.Hostname(), port)
		}
	}
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	port := DefaultPeerZAPPort
	if z := strings.TrimSpace(os.Getenv("CLOUD_ZAP_LISTEN")); z != "" {
		if _, p, err := net.SplitHostPort(z); err == nil && p != "" {
			port = p
		}
	}
	return net.JoinHostPort(addr, port)
}

// NewPeerZAPServer constructs a Pure-PQ mTLS 1.3 binary ZAP server using an
// explicit server TLS config (used for optional legacy CLOUD_PEER_LISTEN opt-in
// and direct tests).
func NewPeerZAPServer(addr string, tlsCfg *tls.Config, h fasthttp.RequestHandler) zip.Server {
	return &nativePQZAPServer{
		addr:        addr,
		handler:     h,
		fallbackTLS: wrapPlaneServerTLS(tlsCfg),
	}
}

// ServePeerZAPListener serves Pure-PQ mTLS 1.3 binary ZAP over an already-bound
// listener and returns the server handle for cleanup.
func ServePeerZAPListener(ln net.Listener, tlsCfg *tls.Config, h fasthttp.RequestHandler) io.Closer {
	srv := &nativePQZAPServer{
		addr:    ln.Addr().String(),
		handler: h,
	}
	cfg := wrapPlaneServerTLS(tlsCfg)
	go func() {
		_ = srv.serve(ln, cfg)
	}()
	return srv
}

func wrapPlaneServerTLS(base *tls.Config) *tls.Config {
	if base == nil {
		return nil
	}
	cfg := base.Clone()
	prevVerify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := checkPlaneTLSStateNoP256(&cs); err != nil {
			return err
		}
		if prevVerify != nil {
			return prevVerify(cs)
		}
		return nil
	}
	prevGetConfig := cfg.GetConfigForClient
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if hello != nil {
			if peerCfg := lookupPeerTLS(hello.ServerName); peerCfg != nil {
				return peerCfg, nil
			}
		}
		if prevGetConfig != nil {
			return prevGetConfig(hello)
		}
		return nil, nil
	}
	return cfg
}

func invokeZAPHandlerSafe(ctx context.Context, h ZAPMsgHandler, meta ZAPMsgContext, msg *zaplib.Message) (resp *zaplib.Message, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("plane native-pq-zap: msg_type handler panic (peer=%s): %v", meta.PeerID, r)
			resp = nil
			err = nil
		}
	}()
	return h(ctx, meta, msg)
}
