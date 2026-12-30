// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package zap

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"hanzo.ai/cloud/sdk/iam"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"
)

// DirectOpLocalHTTP is the zap DirectHandler operation name wired by
// BindHostAdapters so co-resident Cloud subsystems (o11y probes, KMS login
// broker, platform identity minter, SDK IAM exchanges) dispatch local /v1/*
// requests in-process without loopback HTTP hops.
const DirectOpLocalHTTP = "cloud.local.http"

// HasDirect reports whether a DirectHandler is registered for opName.
func (m *Mux) HasDirect(opName string) bool {
	m.mu.RLock()
	_, ok := m.direct[opName]
	m.mu.RUnlock()
	return ok
}

// DispatchLocalHTTP executes req directly against the co-resident host router
// registered under DirectOpLocalHTTP, returning (resp, true, err) when handled
// in-process or (nil, false, nil) when no local host adapter is bound.
func (m *Mux) DispatchLocalHTTP(req *http.Request) (*http.Response, bool, error) {
	if req == nil || req.URL == nil {
		return nil, false, nil
	}
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		var err error
		body, err = io.ReadAll(io.LimitReader(req.Body, maxFrameBytes))
		if err != nil {
			return nil, true, err
		}
	}
	args := map[string]any{
		"method": req.Method,
		"path":   req.URL.Path,
		"query":  req.URL.RawQuery,
		"host":   req.URL.Host,
		"body":   body,
	}
	res, ok, err := m.DispatchDirect(req.Context(), "http", DirectOpLocalHTTP, args, req.Header)
	if !ok || err != nil {
		return nil, ok, err
	}
	resp, ok := res.(*http.Response)
	if !ok || resp == nil {
		return nil, true, fmt.Errorf("zap: unexpected local http response %T", res)
	}
	resp.Request = req
	return resp, true, nil
}

// EndpointsDescriptor names the five explicit Cloud surface adapters backed by
// the singular ZAP engine and composed service definitions.
type EndpointsDescriptor struct {
	Zap     string `json:"zap"`
	WS      string `json:"ws"`
	SSE     string `json:"sse"`
	GraphQL string `json:"graphql"`
	MCP     string `json:"mcp"`
}

// SurfaceDescriptor is the live singular ZAP surface metadata projected into
// `/v1/graphql` (`query { zap { ... } }`) and discovery surfaces.
type SurfaceDescriptor struct {
	WireVersion int                 `json:"wireVersion"`
	Endpoints   EndpointsDescriptor `json:"endpoints"`
	Methods     []string            `json:"methods"`
}

// Describe returns the live singular ZAP surface descriptor for this Mux.
func (m *Mux) Describe() SurfaceDescriptor {
	seen := map[uint32]bool{
		MethodAuth:        true,
		MethodPing:        true,
		MethodTicket:      true,
		MethodSubscribe:   true,
		MethodUnsubscribe: true,
		MethodAck:         true,
		MethodEventPush:   true,
		MethodGraphQL:     true,
		MethodMCP:         true,
	}
	m.mu.RLock()
	for id := range m.handlers {
		seen[id] = true
	}
	m.mu.RUnlock()

	ids := make([]uint32, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	methods := make([]string, len(ids))
	for i, id := range ids {
		methods[i] = fmt.Sprintf("0x%04x", id)
	}
	return SurfaceDescriptor{
		WireVersion: int(WireVersion),
		Endpoints: EndpointsDescriptor{
			Zap:     Path,
			WS:      WSPath,
			SSE:     SSEPath,
			GraphQL: GraphQLPath,
			MCP:     MCPPath,
		},
		Methods: methods,
	}
}

// EncodeGraphQLReqBin encodes MethodGraphQL (0x0020):
// [u8 ver=1][u16 LE query_len][query][u16 LE op_len][operationName][u32 LE vars_len][variables_bytes].
func EncodeGraphQLReqBin(query, operationName string, variables []byte) []byte {
	qn, on := len(query), len(operationName)
	if qn > 0xFFFF {
		qn = 0xFFFF
	}
	if on > 0xFFFF {
		on = 0xFFFF
	}
	out := make([]byte, 1+2+qn+2+on+4+len(variables))
	out[0] = WireVersion
	binary.LittleEndian.PutUint16(out[1:3], uint16(qn))
	copy(out[3:3+qn], query[:qn])
	off := 3 + qn
	binary.LittleEndian.PutUint16(out[off:off+2], uint16(on))
	copy(out[off+2:off+2+on], operationName[:on])
	off += 2 + on
	binary.LittleEndian.PutUint32(out[off:off+4], uint32(len(variables)))
	copy(out[off+4:], variables)
	return out
}

// DecodeGraphQLReqBin decodes MethodGraphQL (0x0020) returning a zero-copy
// slice view into variables.
func DecodeGraphQLReqBin(raw []byte) (query, operationName string, variables []byte, err error) {
	q, op, vars, err := decodeGraphQLReqBinRaw(raw)
	if err != nil {
		return "", "", nil, err
	}
	return string(q), string(op), vars, nil
}

func decodeGraphQLReqBinRaw(raw []byte) (query, operationName, variables []byte, err error) {
	if len(raw) < 9 || raw[0] != WireVersion {
		return nil, nil, nil, errBadFrame
	}
	qn := int(binary.LittleEndian.Uint16(raw[1:3]))
	if 3+qn+2 > len(raw) {
		return nil, nil, nil, errBadFrame
	}
	query = raw[3 : 3+qn]
	off := 3 + qn
	on := int(binary.LittleEndian.Uint16(raw[off : off+2]))
	if off+2+on+4 > len(raw) {
		return nil, nil, nil, errBadFrame
	}
	operationName = raw[off+2 : off+2+on]
	off += 2 + on
	vn := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	if off+4+vn > len(raw) {
		return nil, nil, nil, errBadFrame
	}
	return query, operationName, raw[off+4 : off+4+vn], nil
}

// EncodeMCPReqBin encodes MethodMCP (0x0021):
// [u8 ver=1][u16 LE method_len][method][u32 LE params_len][params_bytes].
func EncodeMCPReqBin(method string, params []byte) []byte {
	mn := len(method)
	if mn > 0xFFFF {
		mn = 0xFFFF
	}
	out := make([]byte, 1+2+mn+4+len(params))
	out[0] = WireVersion
	binary.LittleEndian.PutUint16(out[1:3], uint16(mn))
	copy(out[3:3+mn], method[:mn])
	off := 3 + mn
	binary.LittleEndian.PutUint32(out[off:off+4], uint32(len(params)))
	copy(out[off+4:], params)
	return out
}

// DecodeMCPReqBin decodes MethodMCP (0x0021) returning a zero-copy slice view
// into params.
func DecodeMCPReqBin(raw []byte) (method string, params []byte, err error) {
	m, p, err := decodeMCPReqBinRaw(raw)
	if err != nil {
		return "", nil, err
	}
	return string(m), p, nil
}

func decodeMCPReqBinRaw(raw []byte) (method, params []byte, err error) {
	if len(raw) < 7 || raw[0] != WireVersion {
		return nil, nil, errBadFrame
	}
	mn := int(binary.LittleEndian.Uint16(raw[1:3]))
	if 3+mn+4 > len(raw) {
		return nil, nil, errBadFrame
	}
	method = raw[3 : 3+mn]
	off := 3 + mn
	pn := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	if off+4+pn > len(raw) {
		return nil, nil, errBadFrame
	}
	return method, raw[off+4 : off+4+pn], nil
}

const maxPooledJSONBuf = 64 * 1024

var (
	localReqCtxPool = sync.Pool{
		New: func() any { return new(fasthttp.RequestCtx) },
	}
	localJSONBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 512)
			return &b
		},
	}

	bHostCloud       = []byte("cloud")
	bMethodPost      = []byte(http.MethodPost)
	bGraphQLPath     = []byte(GraphQLPath)
	bMCPPath         = []byte(MCPPath)
	bContentTypeJSON = []byte("application/json")
	bHeaderAccept    = []byte("Accept")
	bHeaderAuth      = []byte("Authorization")

	localZeroTCPAddr  = &net.TCPAddr{IP: net.IPv4zero}
	localLoopbackConn = &localAddrConn{addr: localZeroTCPAddr}
)

type localContextKey struct{}

// Only the caller's lifetime crosses the local transport. A host request
// derives its own identity from the credentials supplied on that request.
type localLifetime struct{ parent context.Context }

func (l localLifetime) Deadline() (time.Time, bool) { return l.parent.Deadline() }
func (l localLifetime) Done() <-chan struct{}       { return l.parent.Done() }
func (l localLifetime) Err() error                  { return l.parent.Err() }
func (localLifetime) Value(any) any                 { return nil }

// Value hides the context package's own cancellation key too. Let child
// contexts subscribe to the parent instead of starting a watcher per child.
func (l localLifetime) AfterFunc(f func()) func() bool {
	return context.AfterFunc(l.parent, f)
}

// LocalContext restores cancellation after Fiber initializes the request.
// Register before middleware that derives its own request context.
func LocalContext(c *zip.Ctx) error {
	if life, ok := c.Fiber().RequestCtx().UserValue(localContextKey{}).(localLifetime); ok {
		c.SetContext(life)
	}
	return c.Continue()
}

func acquireLocalRequest(ctx context.Context) *fasthttp.RequestCtx {
	rc := localReqCtxPool.Get().(*fasthttp.RequestCtx)
	rc.Init2(localLoopbackConn, nil, false)
	if ctx != nil {
		rc.SetUserValue(localContextKey{}, localLifetime{ctx})
	}
	return rc
}

func releaseLocalRequest(rc *fasthttp.RequestCtx) {
	_ = rc.Response.CloseBodyStream()
	rc.ResetUserValues()
	rc.Request.Reset()
	rc.Response.Reset()
	localReqCtxPool.Put(rc)
}

type localAddrConn struct {
	addr net.Addr
}

func (c *localAddrConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *localAddrConn) Write([]byte) (int, error)        { return 0, io.ErrClosedPipe }
func (c *localAddrConn) Close() error                     { return nil }
func (c *localAddrConn) LocalAddr() net.Addr              { return c.addr }
func (c *localAddrConn) RemoteAddr() net.Addr             { return c.addr }
func (c *localAddrConn) SetDeadline(time.Time) error      { return nil }
func (c *localAddrConn) SetReadDeadline(time.Time) error  { return nil }
func (c *localAddrConn) SetWriteDeadline(time.Time) error { return nil }

func isValidJSONObject(b []byte) bool {
	trimmed := bytes.TrimSpace(b)
	return len(trimmed) >= 2 && trimmed[0] == '{' && json.Valid(trimmed)
}

// appendJSONQuoted appends a valid RFC 8259 JSON string literal for s into dst
// without heap allocations.
func appendJSONQuoted(dst, s []byte) []byte {
	const hexDigits = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' && c < 0x80 {
			continue
		}
		if c >= 0x80 {
			// Pass through valid UTF-8 bytes directly (JSON allows unescaped UTF-8).
			continue
		}
		if start < i {
			dst = append(dst, s[start:i]...)
		}
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0x0f])
		}
		start = i + 1
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

func appendGraphQLJSON(dst, query, opName, vars []byte) []byte {
	dst = append(dst, `{"query":`...)
	dst = appendJSONQuoted(dst, query)
	if len(opName) > 0 {
		dst = append(dst, `,"operationName":`...)
		dst = appendJSONQuoted(dst, opName)
	}
	if len(vars) > 0 {
		dst = append(dst, `,"variables":`...)
		dst = append(dst, vars...)
	}
	return append(dst, '}')
}

func appendMCPJSON(dst []byte, id uint32, method, params []byte) []byte {
	dst = append(dst, `{"jsonrpc":"2.0","id":`...)
	dst = strconv.AppendUint(dst, uint64(id), 10)
	dst = append(dst, `,"method":`...)
	dst = appendJSONQuoted(dst, method)
	if len(params) > 0 {
		dst = append(dst, `,"params":`...)
		dst = append(dst, params...)
	}
	return append(dst, '}')
}

// BindHostAdapters wires MethodGraphQL (0x0020) and MethodMCP (0x0021) on m
// directly into app's mounted `/v1/graphql` and `/v1/mcp` host handlers, so
// any `/v1/zap` (QUIC WebTransport or HTTP/2) or `/v1/ws` client can invoke
// the entire Cloud GraphQL schema and MCP tool catalog over its single shared
// authenticated ZAP session with zero extra connections.
func (m *Mux) BindHostAdapters(app *zip.App) {
	if app == nil {
		return
	}

	var (
		handlerOnce sync.Once
		handler     fasthttp.RequestHandler
	)
	getHandler := func() fasthttp.RequestHandler {
		handlerOnce.Do(func() {
			handler = app.Fiber().Handler()
		})
		return handler
	}

	dispatchLocal := func(ctx context.Context, sess *Session, targetPath []byte, body []byte) ([]byte, uint32, error) {
		rc := acquireLocalRequest(ctx)
		defer releaseLocalRequest(rc)
		rc.Request.SetHostBytes(bHostCloud)
		rc.Request.Header.SetMethodBytes(bMethodPost)
		rc.Request.URI().SetPathBytes(targetPath)
		rc.Request.Header.SetContentTypeBytes(bContentTypeJSON)
		rc.Request.Header.SetBytesKV(bHeaderAccept, bContentTypeJSON)
		if sess != nil && sess.Bearer != "" {
			var authBuf [1024]byte
			auth := append(authBuf[:0], "Bearer "...)
			auth = append(auth, sess.Bearer...)
			rc.Request.Header.SetBytesKV(bHeaderAuth, auth)
		}
		rc.Request.SetBodyRaw(body)

		getHandler()(rc)
		if rc.Response.IsBodyStream() {
			var buf bytes.Buffer
			if err := rc.Response.BodyWriteTo(&buf); err != nil {
				return nil, http.StatusBadGateway, err
			}
			out := buf.Bytes()
			if len(out) > maxFrameBytes {
				out = out[:maxFrameBytes]
			}
			return append([]byte(nil), out...), uint32(rc.Response.StatusCode()), nil
		}
		out := rc.Response.Body()
		if len(out) > maxFrameBytes {
			out = out[:maxFrameBytes]
		}
		return append([]byte(nil), out...), uint32(rc.Response.StatusCode()), nil
	}

	// Register in-process local HTTP dispatch on zap.DispatchDirect so
	// co-resident Cloud subsystems (o11y probes, KMS, IAM, platform) never
	// bounce through loopback TCP/HTTP (http://cloud:8000 / cloud-http.zt:8000).
	m.HandleDirect(DirectOpLocalHTTP, func(ctx context.Context, _ string, args map[string]any, headers http.Header) (any, error) {
		method, _ := args["method"].(string)
		if method == "" {
			method = http.MethodGet
		}
		targetPath, _ := args["path"].(string)
		if targetPath == "" {
			targetPath = "/"
		}
		rawQuery, _ := args["query"].(string)
		host, _ := args["host"].(string)
		body, _ := args["body"].([]byte)

		rc := acquireLocalRequest(ctx)
		defer releaseLocalRequest(rc)
		if host != "" {
			rc.Request.SetHost(host)
		} else {
			rc.Request.SetHostBytes(bHostCloud)
		}
		rc.Request.Header.SetMethod(method)
		rc.Request.URI().SetPath(targetPath)
		if rawQuery != "" {
			rc.Request.URI().SetQueryString(rawQuery)
		}
		for k, vals := range headers {
			for i, v := range vals {
				if i == 0 {
					rc.Request.Header.Set(k, v)
				} else {
					rc.Request.Header.Add(k, v)
				}
			}
		}
		if len(body) > 0 {
			rc.Request.SetBodyRaw(body)
		}

		getHandler()(rc)
		var out []byte
		if rc.Response.IsBodyStream() {
			var buf bytes.Buffer
			if err := rc.Response.BodyWriteTo(&buf); err != nil {
				return nil, err
			}
			out = buf.Bytes()
		} else {
			out = rc.Response.Body()
		}
		if len(out) > maxFrameBytes {
			out = out[:maxFrameBytes]
		}
		outCopy := append([]byte(nil), out...)
		respHdr := make(http.Header)
		for k, v := range rc.Response.Header.All() {
			respHdr.Add(string(k), string(v))
		}
		respHdr.Set("X-Hanzo-Transport", "zap+direct")
		status := rc.Response.StatusCode()
		return &http.Response{
			StatusCode:    status,
			Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Proto:         "ZAP/1.0",
			ProtoMajor:    1,
			ProtoMinor:    0,
			Header:        respHdr,
			Body:          io.NopCloser(bytes.NewReader(outCopy)),
			ContentLength: int64(len(outCopy)),
		}, nil
	})
	if m == defaultMux {
		iam.RegisterLocalDispatcher(func(req *http.Request) (*http.Response, error) {
			resp, ok, err := m.DispatchLocalHTTP(req)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("zap: local host dispatcher unavailable")
			}
			return resp, nil
		})
	}

	m.Handle(MethodGraphQL, func(ctx context.Context, sess *Session, call rpc.Call) ([]byte, uint32, error) {
		query, opName, varsRaw, err := decodeGraphQLReqBinRaw(call.Payload)
		if err != nil || len(query) == 0 {
			return nil, http.StatusBadRequest, errBadFrame
		}
		if len(varsRaw) > 0 && !isValidJSONObject(varsRaw) {
			return nil, http.StatusBadRequest, fmt.Errorf("zap: invalid graphql variables")
		}
		bp := localJSONBufPool.Get().(*[]byte)
		body := appendGraphQLJSON((*bp)[:0], query, opName, varsRaw)
		resp, status, derr := dispatchLocal(ctx, sess, bGraphQLPath, body)
		if cap(body) <= maxPooledJSONBuf {
			*bp = body[:0]
			localJSONBufPool.Put(bp)
		}
		return resp, status, derr
	})

	m.Handle(MethodMCP, func(ctx context.Context, sess *Session, call rpc.Call) ([]byte, uint32, error) {
		method, paramsRaw, err := decodeMCPReqBinRaw(call.Payload)
		if err != nil || len(method) == 0 {
			return nil, http.StatusBadRequest, errBadFrame
		}
		if len(paramsRaw) > 0 && !json.Valid(paramsRaw) {
			return nil, http.StatusInternalServerError, fmt.Errorf("zap: invalid mcp params json")
		}
		bp := localJSONBufPool.Get().(*[]byte)
		body := appendMCPJSON((*bp)[:0], call.PromiseID, method, paramsRaw)
		resp, status, derr := dispatchLocal(ctx, sess, bMCPPath, body)
		if cap(body) <= maxPooledJSONBuf {
			*bp = body[:0]
			localJSONBufPool.Put(bp)
		}
		return resp, status, derr
	})
}
