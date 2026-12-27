// Copyright © 2026 Hanzo AI. MIT License.

package zapmux

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"
)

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
	if len(raw) < 9 || raw[0] != WireVersion {
		return "", "", nil, errBadFrame
	}
	qn := int(binary.LittleEndian.Uint16(raw[1:3]))
	if 3+qn+2 > len(raw) {
		return "", "", nil, errBadFrame
	}
	query = string(raw[3 : 3+qn])
	off := 3 + qn
	on := int(binary.LittleEndian.Uint16(raw[off : off+2]))
	if off+2+on+4 > len(raw) {
		return "", "", nil, errBadFrame
	}
	operationName = string(raw[off+2 : off+2+on])
	off += 2 + on
	vn := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	if off+4+vn > len(raw) {
		return "", "", nil, errBadFrame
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
	if len(raw) < 7 || raw[0] != WireVersion {
		return "", nil, errBadFrame
	}
	mn := int(binary.LittleEndian.Uint16(raw[1:3]))
	if 3+mn+4 > len(raw) {
		return "", nil, errBadFrame
	}
	method = string(raw[3 : 3+mn])
	off := 3 + mn
	pn := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	if off+4+pn > len(raw) {
		return "", nil, errBadFrame
	}
	return method, raw[off+4 : off+4+pn], nil
}

var localReqCtxPool = sync.Pool{
	New: func() any { return new(fasthttp.RequestCtx) },
}

type gqlWireReq struct {
	Query         string          `json:"query"`
	OperationName string          `json:"operationName,omitempty"`
	Variables     json.RawMessage `json:"variables,omitempty"`
}

type mcpWireReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint32          `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func isValidJSONObject(b []byte) bool {
	trimmed := bytes.TrimSpace(b)
	return len(trimmed) >= 2 && trimmed[0] == '{' && json.Valid(trimmed)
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

	dispatchLocal := func(_ context.Context, sess *Session, targetPath string, body []byte) ([]byte, uint32, error) {
		r := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(r)
		r.SetHost("cloud")
		r.Header.SetMethod(http.MethodPost)
		r.URI().SetPath(targetPath)
		r.Header.SetContentType("application/json")
		r.Header.Set("Accept", "application/json")
		if sess != nil && sess.Bearer != "" {
			r.Header.Set("Authorization", "Bearer "+sess.Bearer)
		}
		r.SetBody(body)

		rc := localReqCtxPool.Get().(*fasthttp.RequestCtx)
		rc.Init(r, nil, nil)
		defer func() {
			_ = rc.Response.CloseBodyStream()
			rc.Request.Reset()
			rc.Response.Reset()
			localReqCtxPool.Put(rc)
		}()

		app.Fiber().Handler()(rc)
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

	m.Handle(MethodGraphQL, func(ctx context.Context, sess *Session, call rpc.Call) ([]byte, uint32, error) {
		query, opName, varsRaw, err := DecodeGraphQLReqBin(call.Payload)
		if err != nil || query == "" {
			return nil, http.StatusBadRequest, errBadFrame
		}
		req := gqlWireReq{
			Query:         query,
			OperationName: opName,
		}
		if len(varsRaw) > 0 {
			if !isValidJSONObject(varsRaw) {
				return nil, http.StatusBadRequest, fmt.Errorf("zapmux: invalid graphql variables")
			}
			req.Variables = json.RawMessage(varsRaw)
		}
		body, err := json.Marshal(&req)
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		return dispatchLocal(ctx, sess, GraphQLPath, body)
	})

	m.Handle(MethodMCP, func(ctx context.Context, sess *Session, call rpc.Call) ([]byte, uint32, error) {
		method, paramsRaw, err := DecodeMCPReqBin(call.Payload)
		if err != nil || method == "" {
			return nil, http.StatusBadRequest, errBadFrame
		}
		req := mcpWireReq{
			JSONRPC: "2.0",
			ID:      call.PromiseID,
			Method:  method,
		}
		if len(paramsRaw) > 0 {
			req.Params = json.RawMessage(paramsRaw)
		}
		body, err := json.Marshal(&req)
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		return dispatchLocal(ctx, sess, MCPPath, body)
	})
}
