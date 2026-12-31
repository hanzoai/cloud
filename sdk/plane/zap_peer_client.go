// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package plane

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/valyala/fasthttp"
	zaplib "lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
)

// DoPeerZAP forwards a fasthttp request to a peer cloud pod over Pure-PQ mTLS
// 1.3 binary ZAP (OpRequest 0x82 / OpResponse 0x83 / StreamFrame 0x84) on the
// primary :9653 ZAP listener. Both unary and streaming (SSE/chunked) responses
// are supported.
func DoPeerZAP(ctx context.Context, addr string, tlsCfg *tls.Config, req *fasthttp.Request, resp *fasthttp.Response) error {
	if tlsCfg == nil {
		return errors.New("plane peer zap: nil Pure-PQ client TLS config")
	}
	target := NormalizePeerAddr(addr)
	if target == "" {
		return errors.New("plane peer zap: empty peer address")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	dialer := &net.Dialer{Timeout: zapHandshakeTimeout}
	raw, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return err
	}
	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	cfg := tlsCfg.Clone()
	cfg.MinVersion = tls.VersionTLS13
	cfg.NextProtos = nil

	tc := tls.Client(raw, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = tc.Close()
		return err
	}
	st := tc.ConnectionState()
	if err := checkPlaneTLSStateNoP256(&st); err != nil {
		_ = tc.Close()
		return err
	}
	if err := zaptransport.VerifyPurePQTLSState(&st); err != nil {
		_ = tc.Close()
		return err
	}

	stopCancel := context.AfterFunc(ctx, func() { _ = tc.Close() })

	method := string(req.Header.Method())
	if method == "" {
		method = fasthttp.MethodGet
	}
	uri := string(req.URI().RequestURI())
	if uri == "" {
		uri = "/"
	}
	hdrs := collectFastHTTPReqHeaders(req)
	frame := buildNativeOpRequest(method+" "+uri, "", hdrs, req.Body())
	if _, err := writeNativeZAPFrame(tc, nil, frame); err != nil {
		stopCancel()
		_ = tc.Close()
		return err
	}

	br := bufio.NewReaderSize(tc, zapConnReadBufSize)
	rbuf, err := readNativeZAPFrameInto(br, nil, maxNativeZAPFrame)
	if err != nil {
		stopCancel()
		_ = tc.Close()
		return err
	}
	msg, err := zaplib.Parse(rbuf)
	if err != nil {
		stopCancel()
		_ = tc.Close()
		return fmt.Errorf("plane peer zap: parse response: %w", err)
	}
	status, edgeFlags, respHdrs, payload, err := readNativeOpResponse(msg)
	if err != nil {
		stopCancel()
		_ = tc.Close()
		return err
	}

	resp.Reset()
	if status == 0 {
		status = fasthttp.StatusOK
	}
	resp.SetStatusCode(int(status))
	streaming := (edgeFlags & edgeFlagStreaming) != 0
	seen := make(map[string]struct{}, len(respHdrs))
	for _, kv := range respHdrs {
		if streaming && strings.EqualFold(kv.Key, "Content-Length") {
			continue
		}
		lk := strings.ToLower(kv.Key)
		if _, dup := seen[lk]; !dup {
			seen[lk] = struct{}{}
			resp.Header.Set(kv.Key, kv.Value)
		} else {
			resp.Header.Add(kv.Key, kv.Value)
		}
	}

	if !streaming {
		stopCancel()
		_ = tc.Close()
		if len(payload) > 0 {
			resp.SetBodyRaw(append([]byte(nil), payload...))
		}
		return nil
	}

	pr, pw := io.Pipe()
	go func() {
		defer stopCancel()
		defer func() { _ = tc.Close() }()
		var sbuf []byte
		for {
			sbuf, err = readNativeZAPFrameInto(br, sbuf, maxNativeZAPFrame)
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = pw.Close()
				} else {
					_ = pw.CloseWithError(err)
				}
				return
			}
			smsg, perr := zaplib.Parse(sbuf)
			if perr != nil {
				_ = pw.CloseWithError(perr)
				return
			}
			_, sflags, data, serr := readNativeStreamFrame(smsg)
			if serr != nil {
				_ = pw.CloseWithError(serr)
				return
			}
			if len(data) > 0 {
				if _, werr := pw.Write(data); werr != nil {
					_ = pw.CloseWithError(werr)
					return
				}
			}
			if (sflags & streamFlagEnd) != 0 {
				_ = pw.Close()
				return
			}
		}
	}()
	resp.SetBodyStream(pr, -1)
	return nil
}

// DoPeerHTTP sends a standard net/http request to a peer cloud pod over
// Pure-PQ mTLS 1.3 binary ZAP (:9653) and returns the decoded *http.Response.
func DoPeerHTTP(ctx context.Context, addr string, tlsCfg *tls.Config, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, errors.New("plane peer zap: nil request")
	}
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
	}
	var freq fasthttp.Request
	var fresp fasthttp.Response
	freq.Header.SetMethod(req.Method)
	uri := req.URL.RequestURI()
	if uri == "" {
		uri = "/"
	}
	freq.SetRequestURI(uri)
	if req.Host != "" {
		freq.Header.SetHost(req.Host)
	}
	for k, vals := range req.Header {
		for i, v := range vals {
			if i == 0 {
				freq.Header.Set(k, v)
			} else {
				freq.Header.Add(k, v)
			}
		}
	}
	if len(body) > 0 {
		freq.SetBodyRaw(body)
	}
	if err := DoPeerZAP(ctx, addr, tlsCfg, &freq, &fresp); err != nil {
		return nil, err
	}
	defer func() { _ = fresp.CloseBodyStream() }()
	var respBody []byte
	if fresp.IsBodyStream() {
		var err error
		respBody, err = io.ReadAll(fresp.BodyStream())
		if err != nil {
			return nil, err
		}
	} else {
		respBody = append([]byte(nil), fresp.Body()...)
	}
	hdr := make(http.Header)
	fresp.Header.VisitAll(func(k, v []byte) {
		hdr.Add(string(k), string(v))
	})
	code := fresp.StatusCode()
	return &http.Response{
		StatusCode:    code,
		Status:        fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Proto:         "ZAP/1.0",
		ProtoMajor:    1,
		ProtoMinor:    0,
		Header:        hdr,
		Body:          io.NopCloser(bytes.NewReader(respBody)),
		ContentLength: int64(len(respBody)),
		Request:       req,
	}, nil
}

func collectFastHTTPReqHeaders(req *fasthttp.Request) []nativeHeaderPair {
	pairs := make([]nativeHeaderPair, 0, 8)
	if host := string(req.Host()); host != "" {
		pairs = append(pairs, nativeHeaderPair{Key: "Host", Value: host})
	}
	req.Header.VisitAll(func(k, v []byte) {
		ks := string(k)
		if strings.EqualFold(ks, "Host") {
			return
		}
		pairs = append(pairs, nativeHeaderPair{Key: ks, Value: string(v)})
	})
	return pairs
}

func buildNativeOpRequest(opID, streamID string, hdrs []nativeHeaderPair, payload []byte) []byte {
	hdrBytes := encodeNativeHeadersBinary(make([]byte, 0, len(hdrs)*32+2), hdrs)
	b := zaplib.NewBuilder(opReqSlotSize + len(opID) + len(streamID) + len(hdrBytes) + len(payload) + 64)
	ob := b.StartObject(opReqSlotSize)
	ob.SetText(opReqOpID, opID)
	ob.SetText(opReqStreamID, streamID)
	if len(hdrBytes) > 0 {
		ob.SetBytes(opReqHeaders, hdrBytes)
	}
	if len(payload) > 0 {
		ob.SetBytes(opReqPayload, payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(msgTypeOpRequest << 8)
}

func readNativeOpResponse(msg *zaplib.Message) (status, edgeFlags uint32, hdrs []nativeHeaderPair, payload []byte, err error) {
	if msg == nil {
		return 0, 0, nil, nil, errors.New("plane peer zap: nil response message")
	}
	if mt := msg.Flags() >> 8; mt != msgTypeOpResponse {
		return 0, 0, nil, nil, fmt.Errorf("plane peer zap: unexpected response msg_type 0x%02x, want 0x%02x", mt, msgTypeOpResponse)
	}
	root := msg.Root()
	hdrs, err = decodeNativeHeadersBinary(root.Bytes(opRespHeaders))
	if err != nil {
		return 0, 0, nil, nil, err
	}
	return root.Uint32(opRespStatus), root.Uint32(opRespEdgeFlags), hdrs, root.Bytes(opRespPayload), nil
}

func readNativeStreamFrame(msg *zaplib.Message) (seq uint64, flags uint32, data []byte, err error) {
	if msg == nil {
		return 0, 0, nil, errors.New("plane peer zap: nil stream frame")
	}
	if mt := msg.Flags() >> 8; mt != msgTypeStreamFrame {
		return 0, 0, nil, fmt.Errorf("plane peer zap: unexpected stream frame msg_type 0x%02x, want 0x%02x", mt, msgTypeStreamFrame)
	}
	root := msg.Root()
	return root.Uint64(sfSeq), root.Uint32(sfFlags), root.Bytes(sfData), nil
}
