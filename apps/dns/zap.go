package dns

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"

	cloudzt "hanzo.ai/cloud/sdk/zt"
	"zap-proto.io/go/rpc"
	zaptransport "zap-proto.io/go/transport"
)

// Pure-PQ ZAP control-plane wire constants matching hanzoai/dns
// plugin/pkg/transport/transport.go and control.go byte-for-byte.
const (
	zapControlWireVersion byte = 1

	zapMethodControlHealth       uint32 = 0x0010
	zapMethodControlCall         uint32 = 0x0011
	zapMethodControlListZones    uint32 = 0x0012
	zapMethodControlGetZone      uint32 = 0x0013
	zapMethodControlCreateZone   uint32 = 0x0014
	zapMethodControlDeleteZone   uint32 = 0x0015
	zapMethodControlListRecords  uint32 = 0x0016
	zapMethodControlUpsertRecord uint32 = 0x0017
	zapMethodControlDeleteRecord uint32 = 0x0018
	zapMethodControlSync         uint32 = 0x0019

	defaultZAPPort = "9654"
)

// defaultZAPAddrs are the canonical Pure-PQ ZAP control-plane addresses for
// hanzoai/dns (:9654), replacing the dead legacy :8443 HTTP default.
var defaultZAPAddrs = []string{
	"hanzo-dns-zap.kube-system.svc:9654",
	"dns.zt:9654",
}

var errMalformedZAPControlFrame = errors.New("dns: malformed ZAP control frame")

func zapMethodForCall(method, path string) uint32 {
	p := strings.TrimSuffix(path, "/")
	switch {
	case p == "/v1/dns/health" && method == http.MethodGet:
		return zapMethodControlHealth
	case p == "/v1/dns/sync" && method == http.MethodPost:
		return zapMethodControlSync
	case p == "/v1/dns/zones" && method == http.MethodGet:
		return zapMethodControlListZones
	case p == "/v1/dns/zones" && method == http.MethodPost:
		return zapMethodControlCreateZone
	}
	parts := strings.Split(strings.TrimPrefix(p, "/v1/dns/"), "/")
	if len(parts) == 2 && parts[0] == "zones" {
		switch method {
		case http.MethodGet:
			return zapMethodControlGetZone
		case http.MethodDelete:
			return zapMethodControlDeleteZone
		}
	}
	if len(parts) == 3 && parts[0] == "zones" && parts[2] == "records" {
		switch method {
		case http.MethodGet:
			return zapMethodControlListRecords
		case http.MethodPost:
			return zapMethodControlUpsertRecord
		}
	}
	if len(parts) == 4 && parts[0] == "zones" && parts[2] == "records" {
		switch method {
		case http.MethodPut, http.MethodPatch:
			return zapMethodControlUpsertRecord
		case http.MethodDelete:
			return zapMethodControlDeleteRecord
		}
	}
	return zapMethodControlCall
}

func encodeZAPControlRequest(c Call) ([]byte, error) {
	if len(c.Method) > 0xFFFF || len(c.Path) > 0xFFFF || len(c.Query) > 0xFFFF ||
		len(c.Org) > 0xFFFF || len(c.ContentType) > 0xFFFF || len(c.Body) > maxBody {
		return nil, errMalformedZAPControlFrame
	}
	n := 1 + 2 + len(c.Method) + 2 + len(c.Path) + 2 + len(c.Query) + 2 + len(c.Org) + 2 + len(c.ContentType) + 4 + len(c.Body)
	buf := make([]byte, n)
	buf[0] = zapControlWireVersion
	off := 1
	off = zapPutStr16(buf, off, c.Method)
	off = zapPutStr16(buf, off, c.Path)
	off = zapPutStr16(buf, off, c.Query)
	off = zapPutStr16(buf, off, c.Org)
	off = zapPutStr16(buf, off, c.ContentType)
	binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(c.Body)))
	off += 4
	copy(buf[off:], c.Body)
	return buf, nil
}

func decodeZAPControlResponse(status uint32, raw []byte) (Answer, error) {
	if len(raw) == 0 {
		return Answer{Status: int(status)}, nil
	}
	if len(raw) < 1+2+2+4 || raw[0] != zapControlWireVersion {
		return Answer{}, errMalformedZAPControlFrame
	}
	var (
		ct, loc string
		err     error
		off     = 1
	)
	if ct, off, err = zapGetStr16(raw, off); err != nil {
		return Answer{}, err
	}
	if loc, off, err = zapGetStr16(raw, off); err != nil {
		return Answer{}, err
	}
	if off+4 > len(raw) {
		return Answer{}, errMalformedZAPControlFrame
	}
	blen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	off += 4
	if blen < 0 || blen > maxBody || off+blen != len(raw) {
		return Answer{}, errMalformedZAPControlFrame
	}
	var body []byte
	if blen > 0 {
		body = make([]byte, blen)
		copy(body, raw[off:off+blen])
	}
	return Answer{
		Status:      int(status),
		ContentType: ct,
		Location:    loc,
		Body:        body,
	}, nil
}

func zapPutStr16(dst []byte, off int, s string) int {
	binary.LittleEndian.PutUint16(dst[off:off+2], uint16(len(s)))
	off += 2
	copy(dst[off:off+len(s)], s)
	return off + len(s)
}

func zapGetStr16(src []byte, off int) (string, int, error) {
	if off+2 > len(src) {
		return "", 0, errMalformedZAPControlFrame
	}
	n := int(binary.LittleEndian.Uint16(src[off : off+2]))
	off += 2
	if off+n > len(src) {
		return "", 0, errMalformedZAPControlFrame
	}
	return string(src[off : off+n]), off + n, nil
}

func parseZAPAddrs(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		a := normalizeZAPAddr(part)
		if a != "" {
			out = append(out, a)
		}
	}
	return out
}

func normalizeZAPAddr(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, pfx := range []string{"zap+pq://", "zap://"} {
		if strings.HasPrefix(strings.ToLower(s), pfx) {
			s = s[len(pfx):]
			break
		}
	}
	s = strings.TrimRight(s, "/")
	if s == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(s); err != nil {
		return net.JoinHostPort(s, defaultZAPPort)
	}
	return s
}

func isZAPSchemeURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "zap://") || strings.HasPrefix(s, "zap+pq://")
}

// zapPlaneClient speaks Pure-PQ mTLS 1.3 ZAP binary RPC (:9654) to hanzoai/dns.
type zapPlaneClient struct {
	addrs []string

	mu   sync.Mutex
	conn zaptransport.Conn
}

func newZAPPlaneClient(addrs []string) *zapPlaneClient {
	cp := make([]string, len(addrs))
	copy(cp, addrs)
	return &zapPlaneClient{addrs: cp}
}

func (z *zapPlaneClient) Close() error {
	z.mu.Lock()
	c := z.conn
	z.conn = nil
	z.mu.Unlock()
	if c != nil {
		return c.Close()
	}
	return nil
}

func (z *zapPlaneClient) send(ctx context.Context, c Call) (Answer, error) {
	if len(z.addrs) == 0 {
		return Answer{}, ErrUnconfigured
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	method := zapMethodForCall(c.Method, c.Path)
	payload, err := encodeZAPControlRequest(c)
	if err != nil {
		return Answer{}, err
	}

	// Retry once on a stale pooled connection.
	for attempt := range 2 {
		conn, derr := z.getConn(callCtx)
		if derr != nil {
			return Answer{}, fmt.Errorf("%w: %v", ErrUnreachable, derr)
		}
		resp, cerr := zaptransport.CallDirect(callCtx, conn, rpc.Call{
			Method:    method,
			PromiseID: conn.NextPromiseID(),
			Cap:       []byte(c.Bearer),
			Payload:   payload,
		})
		if cerr != nil {
			z.dropConn(conn)
			if attempt == 0 && callCtx.Err() == nil {
				continue
			}
			return Answer{}, fmt.Errorf("%w: %v", ErrUnreachable, cerr)
		}
		ans, decErr := decodeZAPControlResponse(resp.Status, resp.Body)
		if decErr != nil {
			return Answer{}, fmt.Errorf("%w: %v", ErrUnreachable, decErr)
		}
		return ans, nil
	}
	return Answer{}, ErrUnreachable
}

func (z *zapPlaneClient) getConn(ctx context.Context) (zaptransport.Conn, error) {
	z.mu.Lock()
	c := z.conn
	z.mu.Unlock()
	if c != nil {
		return c, nil
	}

	conn, err := z.dialAny(ctx)
	if err != nil {
		return nil, err
	}

	z.mu.Lock()
	if z.conn != nil {
		existing := z.conn
		z.mu.Unlock()
		_ = conn.Close()
		return existing, nil
	}
	z.conn = conn
	z.mu.Unlock()
	return conn, nil
}

func (z *zapPlaneClient) dropConn(target zaptransport.Conn) {
	z.mu.Lock()
	if z.conn == target {
		z.conn = nil
	}
	z.mu.Unlock()
	if target != nil {
		_ = target.Close()
	}
}

func (z *zapPlaneClient) dialAny(ctx context.Context) (zaptransport.Conn, error) {
	files, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{})
	if err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(files.CertFile, files.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load PQ client keypair: %w", err)
	}
	if len(cert.Certificate) > 0 && cert.Leaf == nil {
		cert.Leaf, _ = x509.ParseCertificate(cert.Certificate[0])
	}
	caPEM, err := os.ReadFile(files.CAFile)
	if err != nil {
		return nil, fmt.Errorf("read PQ CA: %w", err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("parse PQ CA: no valid certificates")
	}

	var lastErr error
	var netDialer net.Dialer
	for _, addr := range z.addrs {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		sni := strings.TrimSpace(files.ServerName)
		if sni == "" {
			if cloudzt.IsHost(host) {
				sni = cloudzt.MeshServerName(host, cert)
			} else {
				sni = host
			}
		}
		pqTLS := zaptransport.PurePQTLSConfig(&tls.Config{
			Certificates: []tls.Certificate{cert},
			RootCAs:      caPool,
			ServerName:   sni,
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
		})

		var rawConn net.Conn
		if cloudzt.IsHost(host) {
			rawConn, err = cloudzt.DialAddr(ctx, "tcp", addr)
		} else {
			rawConn, err = netDialer.DialContext(ctx, "tcp", addr)
		}
		if err != nil {
			lastErr = err
			continue
		}
		tlsConn := tls.Client(rawConn, pqTLS)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			lastErr = err
			continue
		}
		st := tlsConn.ConnectionState()
		if err := zaptransport.VerifyPurePQTLSState(&st); err != nil {
			_ = tlsConn.Close()
			lastErr = err
			continue
		}
		return zaptransport.NewConn(tlsConn, nil), nil
	}
	if lastErr == nil {
		lastErr = ErrUnreachable
	}
	return nil, lastErr
}
