// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package resp

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	luxlog "lux.network/log"
	zaplib "lux.network/zap"

	"hanzo.ai/cloud/sdk/zt"
)

func TestRESPProtocolRoundTripAndDowngrade(t *testing.T) {
	var buf bytes.Buffer
	w3 := NewWriter(&buf)
	w3.Proto = 3

	want := Value{
		Kind: KindMap,
		Map: []MapEntry{
			{Key: bulkStr("ok"), Value: Value{Kind: KindBoolean, Bool: true}},
			{Key: bulkStr("nil"), Value: nullVal()},
			{Key: bulkStr("pi"), Value: Value{Kind: KindDouble, Float: 3.5}},
		},
	}
	if err := w3.WriteValue(want); err != nil {
		t.Fatalf("WriteValue(RESP3): %v", err)
	}
	if err := w3.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	got, err := NewReader(&buf).ReadValue()
	if err != nil {
		t.Fatalf("ReadValue: %v", err)
	}
	if got.Kind != KindMap || len(got.Map) != 3 || !got.Map[0].Value.Bool || got.Map[1].Value.Kind != KindNull {
		t.Fatalf("unexpected RESP3 decoded value: %+v", got)
	}

	// RESP2 downgrades Map -> flat Array, Null -> $-1, Bool -> :1/:0.
	buf.Reset()
	w2 := NewWriter(&buf)
	w2.Proto = 2
	if err := w2.WriteValue(want); err != nil {
		t.Fatalf("WriteValue(RESP2): %v", err)
	}
	_ = w2.Flush()
	if !strings.HasPrefix(buf.String(), "*6\r\n") || !strings.Contains(buf.String(), "$-1\r\n") || !strings.Contains(buf.String(), ":1\r\n") {
		t.Fatalf("unexpected RESP2 downgrade: %q", buf.String())
	}
}

func TestZAPKVFrameAndCodecRoundTrip(t *testing.T) {
	req, err := EncodeKVSetReq("acme/prod", "k1", []byte("hello"), 5000, SetFlagNX)
	if err != nil {
		t.Fatalf("EncodeKVSetReq: %v", err)
	}
	frame, err := EncodeZAPFrame(OpKVSet, req)
	if err != nil {
		t.Fatalf("EncodeZAPFrame: %v", err)
	}
	op, payload, err := DecodeZAPFrame(frame)
	if err != nil {
		t.Fatalf("DecodeZAPFrame: %v", err)
	}
	if op != OpKVSet {
		t.Fatalf("op = 0x%x, want 0x%x", op, OpKVSet)
	}
	if !bytes.Equal(payload, req) {
		t.Fatalf("payload mismatch")
	}

	// Correlated wrap/unwrap round-trip matching hanzod :9182.
	wire := zaplib.WrapCorrelated(42, zaplib.ReqFlagReq, frame)
	id, flag, body, ok := zaplib.UnwrapCorrelated(wire)
	if !ok || id != 42 || flag != zaplib.ReqFlagReq || !bytes.Equal(body, frame) {
		t.Fatalf("correlated unwrap mismatch: ok=%v id=%d flag=%d", ok, id, flag)
	}
}

func TestNewZAPKVClientRequiresPurePQ(t *testing.T) {
	if _, err := NewZAPKVClient(ZAPKVConfig{Endpoints: []string{"127.0.0.1:9182"}}); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("expected ErrPurePQRequired for nil TLSConfig, got %v", err)
	}
}

func TestServerFailClosedAuthAndTenantIsolation(t *testing.T) {
	mem := NewMemoryBackend()
	auth, err := NewStaticAuthenticator(map[string]string{
		"acme/prod":   "tok-acme",
		"globex/prod": "tok-globex",
	})
	if err != nil {
		t.Fatalf("NewStaticAuthenticator: %v", err)
	}
	srv, err := NewServer(ServerConfig{
		Backend: mem,
		Auth:    auth,
		Logger:  luxlog.New("resptest"),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	defer func() {
		_ = srv.Close()
		<-done
	}()

	cmd := func(t *testing.T, r *Reader, w *Writer, parts ...string) Value {
		t.Helper()
		arr := make([]Value, len(parts))
		for i, p := range parts {
			arr[i] = bulkStr(p)
		}
		if err := w.WriteValue(Value{Kind: KindArray, Array: arr}); err != nil {
			t.Fatalf("write cmd %v: %v", parts, err)
		}
		if err := w.Flush(); err != nil {
			t.Fatalf("flush cmd %v: %v", parts, err)
		}
		v, err := r.ReadValue()
		if err != nil {
			t.Fatalf("read reply %v: %v", parts, err)
		}
		return v
	}

	// Client 1: unauthenticated GET MUST fail closed with NOAUTH.
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer c1.Close()
	r1, w1 := NewReader(c1), NewWriter(c1)

	if rep := cmd(t, r1, w1, "PING"); rep.Kind != KindSimpleString || rep.Str != "PONG" {
		t.Fatalf("PING = %+v, want +PONG", rep)
	}
	if rep := cmd(t, r1, w1, "GET", "secret"); rep.Kind != KindError || !strings.HasPrefix(rep.Str, "NOAUTH") {
		t.Fatalf("unauthed GET = %+v, want NOAUTH", rep)
	}
	if rep := cmd(t, r1, w1, "AUTH", "acme/prod", "wrong"); rep.Kind != KindError || !strings.HasPrefix(rep.Str, "WRONGPASS") {
		t.Fatalf("bad AUTH = %+v, want WRONGPASS", rep)
	}
	if rep := cmd(t, r1, w1, "AUTH", "acme/prod", "tok-acme"); rep.Kind != KindSimpleString || rep.Str != "OK" {
		t.Fatalf("good AUTH = %+v, want +OK", rep)
	}
	if rep := cmd(t, r1, w1, "SET", "k", "acme-val"); rep.Kind != KindSimpleString || rep.Str != "OK" {
		t.Fatalf("SET = %+v, want +OK", rep)
	}
	if rep := cmd(t, r1, w1, "GET", "k"); rep.Kind != KindBulkString || string(rep.Bytes) != "acme-val" {
		t.Fatalf("GET = %+v, want acme-val", rep)
	}
	if rep := cmd(t, r1, w1, "INCRBY", "cnt", "5"); rep.Kind != KindInteger || rep.Int != 5 {
		t.Fatalf("INCRBY = %+v, want 5", rep)
	}
	if rep := cmd(t, r1, w1, "HSET", "h1", "f1", "v1"); rep.Kind != KindInteger || rep.Int != 1 {
		t.Fatalf("HSET = %+v, want 1", rep)
	}
	if rep := cmd(t, r1, w1, "LPUSH", "l1", "a", "b"); rep.Kind != KindInteger || rep.Int != 2 {
		t.Fatalf("LPUSH = %+v, want 2", rep)
	}
	if rep := cmd(t, r1, w1, "SADD", "s1", "m1", "m2"); rep.Kind != KindInteger || rep.Int != 2 {
		t.Fatalf("SADD = %+v, want 2", rep)
	}
	if rep := cmd(t, r1, w1, "ZADD", "z1", "10", "x", "20", "y"); rep.Kind != KindInteger || rep.Int != 2 {
		t.Fatalf("ZADD = %+v, want 2", rep)
	}

	// Client 2: HELLO 3 AUTH as globex/prod MUST NOT see acme/prod's keys.
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()
	r2, w2 := NewReader(c2), NewWriter(c2)

	if rep := cmd(t, r2, w2, "HELLO", "3", "AUTH", "globex/prod", "tok-globex"); rep.Kind != KindMap {
		t.Fatalf("HELLO 3 = %+v, want RESP3 Map", rep)
	}
	if rep := cmd(t, r2, w2, "GET", "k"); rep.Kind != KindNull {
		t.Fatalf("cross-tenant GET leaked: %+v", rep)
	}
	if rep := cmd(t, r2, w2, "SET", "k", "globex-val"); rep.Kind != KindSimpleString || rep.Str != "OK" {
		t.Fatalf("globex SET = %+v", rep)
	}
	// Verify acme/prod still holds its own value untouched.
	if rep := cmd(t, r1, w1, "GET", "k"); rep.Kind != KindBulkString || string(rep.Bytes) != "acme-val" {
		t.Fatalf("acme GET after globex SET = %+v, want acme-val", rep)
	}
}

func generateRespPurePQTestPKI(t *testing.T, clientCN string) (serverTLS, clientTLS *tls.Config) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	now := time.Now().Add(-time.Minute)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-resp-pq-test-ca"},
		NotBefore:             now,
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	makeLeaf := func(cn string, serial int64) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("generate leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{"localhost", "hanzo-pq-zap.internal"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    now,
			NotAfter:     now.Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert: %v", err)
		}
		return tls.Certificate{Certificate: [][]byte{der, caDER}, PrivateKey: k}
	}

	srvCert := makeLeaf("hanzo-pq-zap.internal", 2)
	cliCert := makeLeaf(clientCN, 3)

	serverTLS = zt.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    roots,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	clientTLS = zt.PurePQTLSConfig(&tls.Config{
		RootCAs:      roots,
		Certificates: []tls.Certificate{cliCert},
		ServerName:   "hanzo-pq-zap.internal",
	})
	return serverTLS, clientTLS
}

func TestZAPKVClientLivePurePQRoundTripAndFailover(t *testing.T) {
	srvTLS, cliTLS := generateRespPurePQTestPKI(t, "acme/prod")
	mem := NewMemoryBackend()

	// Spin up a real Pure-PQ mTLS 1.3 ZAP v2 server speaking 0x60/0x61.
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln := tls.NewListener(rawLn, srvTLS)
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				hsRaw, err := ReadZAPFrame(c)
				if err != nil {
					return
				}
				if _, ok := zaplib.DecodeNodeIDHandshake(hsRaw); !ok {
					return
				}
				if err := WriteZAPFrame(c, zaplib.EncodeNodeIDHandshake("test-hanzod-9182")); err != nil {
					return
				}
				for {
					raw, err := ReadZAPFrame(c)
					if err != nil {
						return
					}
					reqID, flag, body, ok := zaplib.UnwrapCorrelated(raw)
					if !ok || flag != zaplib.ReqFlagReq {
						return
					}
					op, payload, err := DecodeZAPFrame(body)
					if err != nil {
						return
					}
					var repPayload []byte
					switch op {
					case OpKVSet:
						r := binReader{b: payload}
						ns, _ := r.str16()
						key, _ := r.str16()
						ttl, _ := r.u64()
						flags, _ := r.u8()
						val, _ := r.bytes32()
						okSet, _ := mem.Set(context.Background(), ns, key, val, ttl, flags)
						if okSet {
							repPayload = []byte{StatusOK}
						} else {
							repPayload = []byte{StatusConditionNotMet}
						}
					case OpKVGet:
						r := binReader{b: payload}
						ns, _ := r.str16()
						key, _ := r.str16()
						val, found, _ := mem.Get(context.Background(), ns, key)
						w := newBinWriter(5 + len(val))
						if !found {
							w.u8(StatusNotFound)
						} else {
							w.u8(StatusOK)
							_ = w.bytes32(val)
						}
						repPayload = w.b
					default:
						repPayload = []byte{StatusErr}
					}
					respFrame, _ := EncodeZAPFrame(op, repPayload)
					_ = WriteZAPFrame(c, zaplib.WrapCorrelated(reqID, zaplib.ReqFlagResp, respFrame))
				}
			}(conn)
		}
	}()

	// First endpoint is closed (dead); second is live -> proves automatic failover.
	deadLn, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	client, err := NewZAPKVClient(ZAPKVConfig{
		Endpoints:   []string{deadAddr, ln.Addr().String()},
		ClientID:    "test-resp-client",
		TLSConfig:   cliTLS,
		PoolSize:    1,
		DialTimeout: 2 * time.Second,
		RPCTimeout:  3 * time.Second,
		Logger:      luxlog.New("resptest"),
	})
	if err != nil {
		t.Fatalf("NewZAPKVClient: %v", err)
	}
	defer client.Close()

	ctx := context.Background()
	ok, err := client.Set(ctx, "acme/prod", "hello", []byte("pq-world"), 0, 0)
	if err != nil || !ok {
		t.Fatalf("Set over Pure-PQ ZAP: ok=%v err=%v", ok, err)
	}
	got, found, err := client.Get(ctx, "acme/prod", "hello")
	if err != nil || !found || string(got) != "pq-world" {
		t.Fatalf("Get over Pure-PQ ZAP: found=%v val=%q err=%v", found, got, err)
	}
	// Pure-PQ mTLS client-cert auto-auth on Server (<org>/<project> CN).
	respSrv, err := NewServer(ServerConfig{
		TLSConfig: srvTLS,
		Backend:   client,
		Logger:    luxlog.New("resptest"),
	})
	if err != nil {
		t.Fatalf("NewServer(mTLS): %v", err)
	}
	respLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen resp mTLS: %v", err)
	}
	sctx, scancel := context.WithCancel(context.Background())
	defer scancel()
	sdone := make(chan error, 1)
	go func() { sdone <- respSrv.Serve(sctx, respLn) }()
	defer func() {
		_ = respSrv.Close()
		<-sdone
	}()

	tc, err := zt.DialPurePQTLS(ctx, respLn.Addr().String(), cliTLS)
	if err != nil {
		t.Fatalf("DialPurePQTLS resp server: %v", err)
	}
	defer tc.Close()

	rw, rr := NewWriter(tc), NewReader(tc)
	_ = rw.WriteValue(arrayVal(bulkStr("GET"), bulkStr("hello")))
	_ = rw.Flush()
	rep, err := rr.ReadValue()
	if err != nil || rep.Kind != KindBulkString || string(rep.Bytes) != "pq-world" {
		t.Fatalf("mTLS auto-auth GET = %+v, err=%v", rep, err)
	}
}
