// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kv

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/kv/zapclient"
	"zap-proto.io/go/transport"
)

// generateMLDSAPKI mints a FIPS 204 ML-DSA-65 CA, server cert, and client cert
// for Pure-PQ mTLS 1.3 tests.
func generateMLDSAPKI(t *testing.T) (caPEM []byte, caPool *x509.CertPool, serverCert, clientCert tls.Certificate, dir string) {
	t.Helper()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-kv-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create mldsa ca cert: %v", err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse mldsa ca cert: %v", err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool = x509.NewCertPool()
	caPool.AddCert(caParsed)

	issue := func(serial int64, cn string, eku x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost", "kv.hanzo.svc"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, key.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert %s: %v", cn, err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("parse leaf cert %s: %v", cn, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal mldsa key: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		return tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  key,
			Leaf:        parsed,
		}, certPEM, keyPEM
	}

	var clientCertPEM, clientKeyPEM []byte
	serverCert, _, _ = issue(2, "kv.hanzo.svc", x509.ExtKeyUsageServerAuth)
	clientCert, clientCertPEM, clientKeyPEM = issue(3, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth)

	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), clientCertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), clientKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return caPEM, caPool, serverCert, clientCert, dir
}

func generateECDSACert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(10),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("ecdsa cert: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse ecdsa cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: parsed}, pool
}

// mockKVZAPServer implements the EXACT wire protocol of hanzoai/kv's
// modules/zap/zap_protocol.h & zap_module.c behind cmd/kvha/pq_zap.go
// (transport.WrapPurePQListener with Pure-PQ mTLS 1.3).
type mockKVZAPServer struct {
	ln              net.Listener
	closePerRequest bool
	arrayMGet       bool

	mu      sync.Mutex
	strings map[string]kvEntry
	hashes  map[string]map[string]string

	handshakes atomic.Int64
	requests   atomic.Int64
}

type kvEntry struct {
	val    string
	expire time.Time
}

func startMockKVZAPServer(t *testing.T, serverCert tls.Certificate, clientCAs *x509.CertPool, closePerRequest, arrayMGet bool) *mockKVZAPServer {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    clientCAs,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	s := &mockKVZAPServer{
		ln:              pqLn,
		closePerRequest: closePerRequest,
		arrayMGet:       arrayMGet,
		strings:         map[string]kvEntry{},
		hashes:          map[string]map[string]string{},
	}
	go s.serve()
	t.Cleanup(func() { _ = pqLn.Close() })
	return s
}

func (s *mockKVZAPServer) addr() string { return s.ln.Addr().String() }

func (s *mockKVZAPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *mockKVZAPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return
	}
	if err := tc.Handshake(); err != nil {
		return
	}
	st := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		return
	}
	s.handshakes.Add(1)

	for {
		frame, err := readZAPKVFrame(tc)
		if err != nil {
			return
		}
		s.requests.Add(1)
		status, body := s.dispatch(frame)
		resp := buildMockKVZAPResponse(status, body)
		if _, err := tc.Write(resp); err != nil {
			return
		}
		if s.closePerRequest {
			return
		}
	}
}

// buildMockKVZAPResponse matches zap_build_response in hanzoai/kv/modules/zap/zap_protocol.h byte-for-byte.
func buildMockKVZAPResponse(status uint32, body []byte) []byte {
	total := (zapKVHeaderSize + 20 + len(body) + 7) &^ 7
	buf := make([]byte, total)
	copy(buf[0:4], zapKVMagic)
	binary.LittleEndian.PutUint16(buf[4:6], zapKVVersion)
	binary.LittleEndian.PutUint16(buf[6:8], zapKVMsgTypeBin)
	binary.LittleEndian.PutUint32(buf[8:12], zapKVHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))
	root := zapKVHeaderSize
	binary.LittleEndian.PutUint32(buf[root+zapKVRespStatus:], status)
	if len(body) > 0 {
		binary.LittleEndian.PutUint32(buf[root+zapKVRespBody:], uint32(int32(20-zapKVRespBody)))
		binary.LittleEndian.PutUint32(buf[root+zapKVRespBody+4:], uint32(len(body)))
		copy(buf[root+20:], body)
	}
	return buf
}

func parseMockKVZAPRequest(frame []byte) (db uint32, op string, args [][]byte, ok bool) {
	if len(frame) < zapKVHeaderSize || string(frame[0:4]) != zapKVMagic {
		return 0, "", nil, false
	}
	if binary.LittleEndian.Uint16(frame[4:6]) != zapKVVersion {
		return 0, "", nil, false
	}
	if binary.LittleEndian.Uint16(frame[6:8]) != zapKVMsgTypeBin {
		return 0, "", nil, false
	}
	root := binary.LittleEndian.Uint32(frame[8:12])
	total := binary.LittleEndian.Uint32(frame[12:16])
	if int(total) > len(frame) || root+20 > total {
		return 0, "", nil, false
	}
	readField := func(off uint32) []byte {
		pos := root + off
		if pos+8 > total {
			return nil
		}
		rel := int32(binary.LittleEndian.Uint32(frame[pos : pos+4]))
		if rel == 0 {
			return nil
		}
		n := binary.LittleEndian.Uint32(frame[pos+4 : pos+8])
		abs := int64(pos) + int64(rel)
		if abs < 0 || abs+int64(n) > int64(total) {
			return nil
		}
		return frame[abs : abs+int64(n)]
	}
	db = binary.LittleEndian.Uint32(frame[root+zapKVReqDB : root+zapKVReqDB+4])
	op = string(readField(zapKVReqOp))
	rawArgs := readField(zapKVReqArgs)
	if len(rawArgs) > 0 {
		if len(rawArgs) < 4 {
			return 0, "", nil, false
		}
		argc := binary.LittleEndian.Uint32(rawArgs[:4])
		off := 4
		args = make([][]byte, argc)
		for i := range argc {
			if off+4 > len(rawArgs) {
				return 0, "", nil, false
			}
			alen := int(binary.LittleEndian.Uint32(rawArgs[off : off+4]))
			off += 4
			if off+alen > len(rawArgs) {
				return 0, "", nil, false
			}
			args[i] = rawArgs[off : off+alen]
			off += alen
		}
	}
	return db, op, args, true
}

func tlvNull() []byte                 { return zapclient.EncodeZAPKVValue(ZAPValue{Kind: zapclient.ZAPValNull}) }
func tlvStr(s string) []byte          { return zapclient.EncodeZAPKVValue(ZAPValue{Kind: zapclient.ZAPValString, Bytes: []byte(s)}) }
func tlvInt(n int64) []byte           { return zapclient.EncodeZAPKVValue(ZAPValue{Kind: zapclient.ZAPValInt64, Int: n}) }
func tlvErr(s string) []byte          { return zapclient.EncodeZAPKVValue(ZAPValue{Kind: zapclient.ZAPValError, Bytes: []byte(s)}) }
func tlvArr(vals ...ZAPValue) []byte  { return zapclient.EncodeZAPKVValue(ZAPValue{Kind: zapclient.ZAPValArray, Array: vals}) }

func (s *mockKVZAPServer) getLocked(k string) (string, bool) {
	e, ok := s.strings[k]
	if !ok {
		return "", false
	}
	if !e.expire.IsZero() && time.Now().After(e.expire) {
		delete(s.strings, k)
		return "", false
	}
	return e.val, true
}

func (s *mockKVZAPServer) dispatch(frame []byte) (uint32, []byte) {
	_, op, rawArgs, ok := parseMockKVZAPRequest(frame)
	if !ok || op == "" {
		return 400, tlvErr("invalid ZAP binary message")
	}
	args := make([]string, len(rawArgs))
	for i, a := range rawArgs {
		args[i] = string(a)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	switch strings.ToUpper(op) {
	case "PING":
		return 200, tlvStr("PONG")
	case "GET":
		if len(args) != 1 {
			return 400, tlvErr("wrong number of arguments")
		}
		v, found := s.getLocked(args[0])
		if !found {
			return 200, tlvNull()
		}
		return 200, tlvStr(v)
	case "SET":
		if len(args) < 2 {
			return 400, tlvErr("wrong number of arguments")
		}
		nx := false
		entry := kvEntry{val: args[1]}
		for i := 2; i < len(args); i++ {
			switch strings.ToUpper(args[i]) {
			case "NX":
				nx = true
			case "PX":
				if i+1 < len(args) {
					ms, _ := strconv.ParseInt(args[i+1], 10, 64)
					entry.expire = time.Now().Add(time.Duration(ms) * time.Millisecond)
					i++
				}
			case "EX":
				if i+1 < len(args) {
					sec, _ := strconv.ParseInt(args[i+1], 10, 64)
					entry.expire = time.Now().Add(time.Duration(sec) * time.Second)
					i++
				}
			}
		}
		if nx {
			if _, exists := s.getLocked(args[0]); exists {
				return 200, tlvNull()
			}
		}
		s.strings[args[0]] = entry
		return 200, tlvStr("OK")
	case "SETNX":
		if len(args) != 2 {
			return 400, tlvErr("wrong number of arguments")
		}
		if _, exists := s.getLocked(args[0]); exists {
			return 200, tlvInt(0)
		}
		s.strings[args[0]] = kvEntry{val: args[1]}
		return 200, tlvInt(1)
	case "DEL":
		var deleted int64
		for _, k := range args {
			if _, ok := s.getLocked(k); ok {
				delete(s.strings, k)
				deleted++
			}
		}
		return 200, tlvInt(deleted)
	case "EXPIRE", "PEXPIRE":
		if len(args) != 2 {
			return 400, tlvErr("wrong number of arguments")
		}
		e, ok := s.strings[args[0]]
		if !ok {
			return 200, tlvInt(0)
		}
		n, _ := strconv.ParseInt(args[1], 10, 64)
		if strings.ToUpper(op) == "EXPIRE" {
			e.expire = time.Now().Add(time.Duration(n) * time.Second)
		} else {
			e.expire = time.Now().Add(time.Duration(n) * time.Millisecond)
		}
		s.strings[args[0]] = e
		return 200, tlvInt(1)
	case "INCR":
		if len(args) != 1 {
			return 400, tlvErr("wrong number of arguments")
		}
		var cur int64
		if v, ok := s.getLocked(args[0]); ok {
			var err error
			cur, err = strconv.ParseInt(v, 10, 64)
			if err != nil {
				return 400, tlvErr("ERR value is not an integer or out of range")
			}
		}
		cur++
		s.strings[args[0]] = kvEntry{val: strconv.FormatInt(cur, 10)}
		return 200, tlvInt(cur)
	case "MGET":
		vals := make([]ZAPValue, len(args))
		for i, k := range args {
			if v, ok := s.getLocked(k); ok {
				vals[i] = ZAPValue{Kind: zapclient.ZAPValString, Bytes: []byte(v)}
			} else {
				vals[i] = ZAPValue{Kind: zapclient.ZAPValNull}
			}
		}
		return 200, tlvArr(vals...)
	case "HSET":
		if len(args) < 3 {
			return 400, tlvErr("wrong number of arguments")
		}
		h := s.hashes[args[0]]
		if h == nil {
			h = map[string]string{}
			s.hashes[args[0]] = h
		}
		_, existed := h[args[1]]
		h[args[1]] = args[2]
		added := int64(1)
		if existed {
			added = 0
		}
		return 200, tlvInt(added)
	case "HGET":
		if len(args) != 2 {
			return 400, tlvErr("wrong number of arguments")
		}
		h := s.hashes[args[0]]
		v, ok := h[args[1]]
		if !ok {
			return 200, tlvNull()
		}
		return 200, tlvStr(v)
	case "HDEL":
		if len(args) < 2 {
			return 400, tlvErr("wrong number of arguments")
		}
		h := s.hashes[args[0]]
		var removed int64
		for _, f := range args[1:] {
			if _, ok := h[f]; ok {
				delete(h, f)
				removed++
			}
		}
		return 200, tlvInt(removed)
	case "EVAL":
		if len(args) < 4 {
			return 400, tlvErr("wrong number of arguments")
		}
		script := args[0]
		key := args[2]
		val := args[3]
		switch {
		case script == memberScriptSrc:
			if len(args) != 7 || args[1] != "3" || args[3] != key+":addr" ||
				args[4] != key+":instance" || args[6] != "60000" {
				return 400, tlvErr("invalid member keys or arguments")
			}
			if args[5] != "job" {
				return 200, tlvArr()
			}
			return 200, tlvArr(
				ZAPValue{Kind: zapclient.ZAPValString, Bytes: []byte("|123|signature")},
				ZAPValue{Kind: zapclient.ZAPValString, Bytes: []byte("cloud-1")},
			)
		case strings.Contains(script, "redis.call('set', KEYS[1], ARGV[1], 'PX', ARGV[2])"):
			cur, ok := s.getLocked(key)
			if !ok || cur == val {
				var exp time.Time
				if len(args) >= 5 {
					if ms, err := strconv.ParseInt(args[4], 10, 64); err == nil && ms > 0 {
						exp = time.Now().Add(time.Duration(ms) * time.Millisecond)
					}
				}
				s.strings[key] = kvEntry{val: val, expire: exp}
				return 200, tlvInt(1)
			}
			return 200, tlvInt(0)
		case strings.Contains(script, "return redis.call('del', KEYS[1])"):
			cur, ok := s.getLocked(key)
			if ok && cur == val {
				delete(s.strings, key)
				return 200, tlvInt(1)
			}
			return 200, tlvInt(0)
		default:
			return 400, tlvErr("unsupported eval script in mock")
		}
	default:
		return 400, tlvErr("unknown command")
	}
}

func TestKVZAPWireGoldenLayout(t *testing.T) {
	req := encodeZAPKVRequest(2, "GET", [][]byte{[]byte("alpha")})
	if len(req)%8 != 0 {
		t.Fatalf("request length %d not 8-byte aligned", len(req))
	}
	db, op, args, ok := parseMockKVZAPRequest(req)
	if !ok {
		t.Fatalf("parseMockKVZAPRequest failed")
	}
	if db != 2 || op != "GET" || len(args) != 1 || string(args[0]) != "alpha" {
		t.Fatalf("decoded db=%d op=%q args=%q", db, op, args)
	}
	resp := buildMockKVZAPResponse(200, tlvStr("beta"))
	status, rbody, err := decodeZAPKVResponse(resp)
	if err != nil {
		t.Fatalf("decodeZAPKVResponse: %v", err)
	}
	val, err := zapclient.DecodeZAPKVValue(rbody)
	if err != nil {
		t.Fatalf("DecodeZAPKVValue: %v", err)
	}
	if status != 200 || val.Kind != zapclient.ZAPValString || string(val.Bytes) != "beta" {
		t.Fatalf("decoded status=%d val=%+v", status, val)
	}
}

func TestKVZAPPurePQRoundTrip(t *testing.T) {
	_, caPool, serverCert, clientCert, tlsDir := generateMLDSAPKI(t)

	for _, tc := range []struct {
		name            string
		closePerRequest bool
		arrayMGet       bool
	}{
		{name: "zap_module_one_shot", closePerRequest: true, arrayMGet: false},
		{name: "keepalive_pooled_array_mget", closePerRequest: false, arrayMGet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := startMockKVZAPServer(t, serverCert, caPool, tc.closePerRequest, tc.arrayMGet)

			t.Setenv(envHanzoPQTLSDIR, tlsDir)
			cli, err := OpenZAP("zap+pq://" + srv.addr())
			if err != nil {
				t.Fatalf("OpenZAP: %v", err)
			}
			defer cli.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// PING
			if err := cli.Ping(ctx); err != nil {
				t.Fatalf("Ping: %v", err)
			}
			st := cli.TLSState()
			if st == nil || st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 {
				t.Fatalf("expected Pure-PQ TLS 1.3 + MLKEM1024, got %+v", st)
			}
			if len(st.PeerCertificates) == 0 || !transport.IsPQCert(st.PeerCertificates[0]) {
				t.Fatalf("expected ML-DSA peer cert")
			}

			// SET + GET
			if err := cli.Set(ctx, "k1", []byte("hello-pq"), 0); err != nil {
				t.Fatalf("Set: %v", err)
			}
			got, err := cli.Get(ctx, "k1")
			if err != nil || string(got) != "hello-pq" {
				t.Fatalf("Get(k1) = %q, %v; want hello-pq", got, err)
			}

			// GET miss
			if _, err := cli.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get(missing) err = %v; want ErrNotFound", err)
			}

			// DEL
			n, err := cli.Del(ctx, "k1")
			if err != nil || n != 1 {
				t.Fatalf("Del(k1) = %d, %v; want 1", n, err)
			}
			if _, err := cli.Get(ctx, "k1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get(k1) after Del err = %v; want ErrNotFound", err)
			}

			// EXPIRE + TTL expiry
			if err := cli.Set(ctx, "ephemeral", []byte("bye"), 0); err != nil {
				t.Fatalf("Set(ephemeral): %v", err)
			}
			ok, err := cli.Expire(ctx, "ephemeral", 30*time.Millisecond)
			if err != nil || !ok {
				t.Fatalf("Expire = %v, %v; want true", ok, err)
			}
			time.Sleep(50 * time.Millisecond)
			if _, err := cli.Get(ctx, "ephemeral"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get(ephemeral) after TTL err = %v; want ErrNotFound", err)
			}

			// INCR
			v1, err := cli.Incr(ctx, "counter")
			if err != nil || v1 != 1 {
				t.Fatalf("Incr #1 = %d, %v; want 1", v1, err)
			}
			v2, err := cli.Incr(ctx, "counter")
			if err != nil || v2 != 2 {
				t.Fatalf("Incr #2 = %d, %v; want 2", v2, err)
			}

			// SetNX
			first, err := cli.SetNX(ctx, "once:1", []byte("1"), time.Minute)
			if err != nil || !first {
				t.Fatalf("SetNX #1 = %v, %v; want true", first, err)
			}
			second, err := cli.SetNX(ctx, "once:1", []byte("1"), time.Minute)
			if err != nil || second {
				t.Fatalf("SetNX #2 = %v, %v; want false", second, err)
			}

			// MGET
			if err := cli.Set(ctx, "m1", []byte("one"), 0); err != nil {
				t.Fatal(err)
			}
			if err := cli.Set(ctx, "m3", []byte("three"), 0); err != nil {
				t.Fatal(err)
			}
			vals, err := cli.MGet(ctx, "m1", "m2", "m3")
			if err != nil {
				t.Fatalf("MGet: %v", err)
			}
			if len(vals) != 3 || string(vals[0]) != "one" || vals[1] != nil || string(vals[2]) != "three" {
				t.Fatalf("MGet = %q; want [one nil three]", vals)
			}

			// HSET / HGET / HDEL
			added, err := cli.HSet(ctx, "h1", "f1", []byte("hv1"))
			if err != nil || added != 1 {
				t.Fatalf("HSet = %d, %v; want 1", added, err)
			}
			hv, err := cli.HGet(ctx, "h1", "f1")
			if err != nil || string(hv) != "hv1" {
				t.Fatalf("HGet = %q, %v; want hv1", hv, err)
			}
			removed, err := cli.HDel(ctx, "h1", "f1")
			if err != nil || removed != 1 {
				t.Fatalf("HDel = %d, %v; want 1", removed, err)
			}

			if !tc.closePerRequest && srv.handshakes.Load() > 2 {
				t.Fatalf("expected pooled reuse on keep-alive server, got %d handshakes for %d requests",
					srv.handshakes.Load(), srv.requests.Load())
			}

			// Verify explicit TLSConfig option works identically without env vars.
			cli2, err := NewZAPClient(ZAPOptions{
				Addr: srv.addr(),
				TLSConfig: &tls.Config{
					RootCAs:      caPool,
					Certificates: []tls.Certificate{clientCert},
					ServerName:   "localhost",
				},
			})
			if err != nil {
				t.Fatalf("NewZAPClient: %v", err)
			}
			defer cli2.Close()
			if err := cli2.Ping(ctx); err != nil {
				t.Fatalf("cli2 Ping: %v", err)
			}
		})
	}
}

func TestKVZAPConcurrencyRace(t *testing.T) {
	_, caPool, serverCert, clientCert, _ := generateMLDSAPKI(t)
	srv := startMockKVZAPServer(t, serverCert, caPool, false, true)

	cli, err := NewZAPClient(ZAPOptions{
		Addr: srv.addr(),
		TLSConfig: &tls.Config{
			RootCAs:      caPool,
			Certificates: []tls.Certificate{clientCert},
			ServerName:   "localhost",
		},
		Timeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewZAPClient: %v", err)
	}
	defer cli.Close()

	const workers = 24
	const iters = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			for i := range iters {
				key := fmt.Sprintf("w:%d:%d", id, i)
				val := []byte(fmt.Sprintf("v:%d:%d", id, i))
				if err := cli.Set(ctx, key, val, 0); err != nil {
					errs <- err
					return
				}
				got, err := cli.Get(ctx, key)
				if err != nil || !bytes.Equal(got, val) {
					errs <- fmt.Errorf("get %s: got=%q err=%v", key, got, err)
					return
				}
				if _, err := cli.Incr(ctx, "shared:counter"); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent op failed: %v", err)
	}
	got, err := cli.Get(context.Background(), "shared:counter")
	if err != nil {
		t.Fatalf("Get(shared:counter): %v", err)
	}
	if want := strconv.Itoa(workers * iters); string(got) != want {
		t.Fatalf("shared:counter = %q, want %q", got, want)
	}
}

func TestKVZAPRejectsClassicalAndPlaintextDowngrade(t *testing.T) {
	_, mldsaCAPool, mldsaServerCert, mldsaClientCert, _ := generateMLDSAPKI(t)
	ecdsaCert, ecdsaPool := generateECDSACert(t)

	t.Run("rejects classical ECDSA server cert", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer rawLn.Close()
		ln := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{ecdsaCert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		cli, err := NewZAPClient(ZAPOptions{
			Addr: ln.Addr().String(),
			TLSConfig: &tls.Config{
				RootCAs:      ecdsaPool,
				Certificates: []tls.Certificate{mldsaClientCert},
				ServerName:   "localhost",
			},
			Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		err = cli.Ping(context.Background())
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("expected ErrPurePQRequired against ECDSA server cert, got: %v", err)
		}
	})

	t.Run("rejects classical X25519 curve", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer rawLn.Close()
		ln := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{mldsaServerCert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519},
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		cli, err := NewZAPClient(ZAPOptions{
			Addr: ln.Addr().String(),
			TLSConfig: &tls.Config{
				RootCAs:      mldsaCAPool,
				Certificates: []tls.Certificate{mldsaClientCert},
				ServerName:   "localhost",
			},
			Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		if err := cli.Ping(context.Background()); err == nil {
			t.Fatalf("expected handshake failure against X25519-only server")
		}
	})

	t.Run("rejects hybrid X25519MLKEM768 downgrade", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer rawLn.Close()
		ln := tls.NewListener(rawLn, &tls.Config{
			Certificates:     []tls.Certificate{mldsaServerCert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = io.Copy(io.Discard, nc)
				}(c)
			}
		}()

		cli, err := NewZAPClient(ZAPOptions{
			Addr: ln.Addr().String(),
			TLSConfig: &tls.Config{
				RootCAs:      mldsaCAPool,
				Certificates: []tls.Certificate{mldsaClientCert},
				ServerName:   "localhost",
			},
			Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		if err := cli.Ping(context.Background()); err == nil {
			t.Fatalf("expected Pure-PQ client to reject hybrid X25519MLKEM768-only server")
		}
	})

	t.Run("rejects plaintext server", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer rawLn.Close()
		go func() {
			for {
				c, err := rawLn.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_, _ = nc.Write([]byte("ZAP\x00PLAIN"))
				}(c)
			}
		}()

		cli, err := NewZAPClient(ZAPOptions{
			Addr: rawLn.Addr().String(),
			TLSConfig: &tls.Config{
				RootCAs:      mldsaCAPool,
				Certificates: []tls.Certificate{mldsaClientCert},
				ServerName:   "localhost",
			},
			Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewZAPClient: %v", err)
		}
		defer cli.Close()

		if err := cli.Ping(context.Background()); err == nil {
			t.Fatalf("expected Pure-PQ client to reject plaintext server")
		}
	})

	t.Run("rejects classical ECDSA client cert at construction", func(t *testing.T) {
		_, err := NewZAPClient(ZAPOptions{
			Addr: "127.0.0.1:9653",
			TLSConfig: &tls.Config{
				RootCAs:      mldsaCAPool,
				Certificates: []tls.Certificate{ecdsaCert},
				ServerName:   "localhost",
			},
		})
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("expected ErrPurePQRequired for ECDSA client cert, got: %v", err)
		}
	})
}

func TestKVCoordBackendDispatchesZAPURL(t *testing.T) {
	_, caPool, serverCert, _, tlsDir := generateMLDSAPKI(t)
	srv := startMockKVZAPServer(t, serverCert, caPool, false, true)
	t.Setenv(envHanzoPQTLSDIR, tlsDir)

	for _, scheme := range []string{"zap://", "zap+pq://", "zap+purepq://"} {
		b, err := newZAPCoordBackend(scheme+srv.addr(), time.Second)
		if err != nil {
			t.Fatalf("newZAPCoordBackend(%s): %v", scheme, err)
		}
		defer b.Close()

		r, err := b.Member(t.Context(), "done", "job", time.Minute)
		if err != nil || r == nil || r.ID != "job" || r.Instance != "cloud-1" || r.At != 123 || r.Sig != "signature" {
			t.Fatalf("Member(%s) = %v, %v", scheme, r, err)
		}
		if r, err := b.Member(t.Context(), "done", "absent", time.Minute); err != nil || r != nil {
			t.Fatalf("missing Member(%s) = %v, %v", scheme, r, err)
		}

		ok, err := b.Once(context.Background(), "dedup:"+scheme, time.Minute)
		if err != nil || !ok {
			t.Fatalf("Once(%s) = %v, %v; want true", scheme, ok, err)
		}
		ok2, err := b.Once(context.Background(), "dedup:"+scheme, time.Minute)
		if err != nil || ok2 {
			t.Fatalf("Once(%s) repeat = %v, %v; want false", scheme, ok2, err)
		}
	}
}

func TestKVZAPCoordValuedAndZTParsing(t *testing.T) {
	if !IsZAPURL("zap+pq+zt://kv") || !IsZAPURL("zap+purepq+zt://kv") || !IsZAPURL("zap+pq://kv.zt") {
		t.Fatal("IsZAPURL must recognize ZT ZAP schemes")
	}
	opts, err := ParseZAPURL("zap+pq+zt://kv")
	if err != nil {
		t.Fatalf("ParseZAPURL(zap+pq+zt://kv): %v", err)
	}
	if opts.Addr != "kv.zt:9653" {
		t.Fatalf("ParseZAPURL(zap+pq+zt://kv) Addr = %q, want kv.zt:9653", opts.Addr)
	}

	_, caPool, serverCert, _, tlsDir := generateMLDSAPKI(t)
	srv := startMockKVZAPServer(t, serverCert, caPool, false, true)
	t.Setenv(envHanzoPQTLSDIR, tlsDir)

	b, err := newZAPCoordBackend("zap+pq://"+srv.addr(), time.Second)
	if err != nil {
		t.Fatalf("newZAPCoordBackend: %v", err)
	}
	defer b.Close()

	ctx := context.Background()
	if err := b.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if _, found, err := b.Get(ctx, "val:zap:org1"); err != nil || found {
		t.Fatalf("Get missing = (%v, %v), want (false, nil)", found, err)
	}
	if err := b.Set(ctx, "val:zap:org1", []byte("cursor-42"), time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, found, err := b.Get(ctx, "val:zap:org1")
	if err != nil || !found || string(got) != "cursor-42" {
		t.Fatalf("Get = (%q, %v, %v), want (cursor-42, true, nil)", got, found, err)
	}
	// Renew succeeds for current holder and refuses another holder.
	if ok, err := b.Renew(ctx, "val:zap:org1", []byte("cursor-42"), time.Minute); err != nil || !ok {
		t.Fatalf("Renew same holder = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := b.Renew(ctx, "val:zap:org1", []byte("other-pod"), time.Minute); err != nil || ok {
		t.Fatalf("Renew foreign holder = (%v, %v), want (false, nil)", ok, err)
	}
	// Release ignores foreign holder and deletes for current holder.
	if err := b.Release(ctx, "val:zap:org1", []byte("other-pod")); err != nil {
		t.Fatalf("Release foreign holder: %v", err)
	}
	if _, found, err := b.Get(ctx, "val:zap:org1"); err != nil || !found {
		t.Fatalf("foreign Release deleted key: (%v, %v)", found, err)
	}
	if err := b.Release(ctx, "val:zap:org1", []byte("cursor-42")); err != nil {
		t.Fatalf("Release owner: %v", err)
	}
	if _, found, err := b.Get(ctx, "val:zap:org1"); err != nil || found {
		t.Fatalf("Get after owner Release = (%v, %v), want (false, nil)", found, err)
	}
}

func freeLocalTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("alloc free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func writeMLDSAPKIForRealServer(t *testing.T) (caPool *x509.CertPool, serverDir, clientDir string, clientCert tls.Certificate) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "hanzo-real-kv-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create mldsa ca cert: %v", err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse mldsa ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool = x509.NewCertPool()
	caPool.AddCert(caParsed)

	issue := func(serial int64, cn string, eku x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost", "kv.hanzo.svc"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, key.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert %s: %v", cn, err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("parse leaf cert %s: %v", cn, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal mldsa key: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, certPEM, keyPEM
	}

	_, srvCertPEM, srvKeyPEM := issue(101, "kv.hanzo.svc", x509.ExtKeyUsageServerAuth)
	var cliCertPEM, cliKeyPEM []byte
	clientCert, cliCertPEM, cliKeyPEM = issue(102, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth)

	serverDir = t.TempDir()
	clientDir = t.TempDir()
	for _, f := range []struct {
		p string
		b []byte
	}{
		{filepath.Join(serverDir, "ca.crt"), caPEM},
		{filepath.Join(serverDir, "tls.crt"), srvCertPEM},
		{filepath.Join(serverDir, "tls.key"), srvKeyPEM},
		{filepath.Join(clientDir, "ca.crt"), caPEM},
		{filepath.Join(clientDir, "tls.crt"), cliCertPEM},
		{filepath.Join(clientDir, "tls.key"), cliKeyPEM},
	} {
		if err := os.WriteFile(f.p, f.b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return caPool, serverDir, clientDir, clientCert
}

// TestKVZAPRealServerPurePQInterop exercises byte-for-byte Pure-PQ mTLS 1.3
// pure-binary ZAP interoperability against a real compiled hanzoai/kv server
// loading modules/zap/zap.so when HANZO_KV_BIN and HANZO_KV_ZAP_SO are set.
func TestKVZAPRealServerPurePQInterop(t *testing.T) {
	kvBin := strings.TrimSpace(os.Getenv("HANZO_KV_BIN"))
	zapSo := strings.TrimSpace(os.Getenv("HANZO_KV_ZAP_SO"))
	if kvBin == "" || zapSo == "" {
		t.Skip("set HANZO_KV_BIN and HANZO_KV_ZAP_SO to run real kv-server Pure-PQ ZAP interop")
	}

	caPool, serverDir, clientDir, clientCert := writeMLDSAPKIForRealServer(t)

	// 1. Fail-closed startup test: zap.so MUST refuse to start without TLS certs.
	t.Run("fails closed without TLS certs", func(t *testing.T) {
		p := freeLocalTCPPort(t)
		cmd := exec.Command(kvBin,
			"--port", "0",
			"--save", "",
			"--dir", t.TempDir(),
			"--loadmodule", zapSo, "PORT", strconv.Itoa(p), "BIND", "127.0.0.1",
		)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HANZO_PQ_TLS_DIR=" + t.TempDir(), "HANZO_ZAP_REQUIRE_PQ=true"}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected kv-server with zap.so to fail closed without TLS certs, output:\n%s", out)
		}
	})

	// 2. Live ZAP-only (--port 0) Pure-PQ mTLS 1.3 kv-server interop!
	zapPort := freeLocalTCPPort(t)
	dataDir := t.TempDir()
	cmd := exec.Command(kvBin,
		"--port", "0",
		"--save", "",
		"--appendonly", "no",
		"--dir", dataDir,
		"--loadmodule", zapSo,
		"PORT", strconv.Itoa(zapPort),
		"BIND", "127.0.0.1",
		"TLS_CA", filepath.Join(serverDir, "ca.crt"),
		"TLS_CERT", filepath.Join(serverDir, "tls.crt"),
		"TLS_KEY", filepath.Join(serverDir, "tls.key"),
	)
	cmd.Env = append(os.Environ(), "HANZO_ZAP_REQUIRE_PQ=true")
	logFile, err := os.CreateTemp(t.TempDir(), "kv-server-*.log")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start kv-server: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logFile.Close()
	})

	addr := fmt.Sprintf("127.0.0.1:%d", zapPort)
	t.Setenv(envHanzoPQTLSDIR, clientDir)

	var cli *ZAPClient
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := OpenZAP("zap+pq://" + addr)
		if err == nil {
			if pingErr := c.Ping(context.Background()); pingErr == nil {
				cli = c
				break
			}
			_ = c.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	if cli == nil {
		logBytes, _ := os.ReadFile(logFile.Name())
		t.Fatalf("kv-server Pure-PQ ZAP did not become ready on %s; logs:\n%s", addr, string(logBytes))
	}
	defer cli.Close()

	// Verify negotiated TLS 1.3 + MLKEM1024 + ML-DSA-65.
	st := cli.TLSState()
	if st == nil || st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 {
		t.Fatalf("expected TLS 1.3 + MLKEM1024, got %+v", st)
	}
	if len(st.PeerCertificates) == 0 || !transport.IsPQCert(st.PeerCertificates[0]) {
		t.Fatalf("expected ML-DSA server certificate")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Core KV commands: PING, SET, GET (including raw binary bytes w/ NULs, quotes, newlines), DEL, EXPIRE, INCR, MGET, HSET/HGET/HDEL, PUBLISH.
	if err := cli.Ping(ctx); err != nil {
		t.Fatalf("PING: %v", err)
	}
	binVal := []byte("hello\x00\"quoted\"\nline2\xff\x01")
	if err := cli.Set(ctx, "bin:key", binVal, 0); err != nil {
		t.Fatalf("SET binary: %v", err)
	}
	got, err := cli.Get(ctx, "bin:key")
	if err != nil || !bytes.Equal(got, binVal) {
		t.Fatalf("GET binary = %q (err=%v), want %q", got, err, binVal)
	}
	if _, err := cli.Get(ctx, "does:not:exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GET missing = %v, want ErrNotFound", err)
	}
	nDel, err := cli.Del(ctx, "bin:key")
	if err != nil || nDel != 1 {
		t.Fatalf("DEL = %d, %v; want 1", nDel, err)
	}
	if _, err := cli.Get(ctx, "bin:key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GET after DEL = %v, want ErrNotFound", err)
	}

	// EXPIRE / PEXPIRE
	if err := cli.Set(ctx, "ttl:key", []byte("ephemeral"), 0); err != nil {
		t.Fatalf("SET ttl:key: %v", err)
	}
	if ok, err := cli.Expire(ctx, "ttl:key", 60*time.Millisecond); err != nil || !ok {
		t.Fatalf("EXPIRE = %v, %v; want true", ok, err)
	}
	time.Sleep(110 * time.Millisecond)
	if _, err := cli.Get(ctx, "ttl:key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GET after EXPIRE = %v, want ErrNotFound", err)
	}

	// INCR
	for want := int64(1); want <= 3; want++ {
		gotN, err := cli.Incr(ctx, "ctr:real")
		if err != nil || gotN != want {
			t.Fatalf("INCR = %d, %v; want %d", gotN, err, want)
		}
	}

	// MGET with missing key
	_ = cli.Set(ctx, "mg:1", []byte("one"), 0)
	_ = cli.Set(ctx, "mg:3", []byte("three"), 0)
	mvals, err := cli.MGet(ctx, "mg:1", "mg:missing", "mg:3")
	if err != nil || len(mvals) != 3 || string(mvals[0]) != "one" || mvals[1] != nil || string(mvals[2]) != "three" {
		t.Fatalf("MGET = %q, err=%v", mvals, err)
	}

	// HSET / HGET / HGET missing / HDEL
	if added, err := cli.HSet(ctx, "h:real", "f1", []byte("val1")); err != nil || added != 1 {
		t.Fatalf("HSET = %d, %v", added, err)
	}
	if hv, err := cli.HGet(ctx, "h:real", "f1"); err != nil || string(hv) != "val1" {
		t.Fatalf("HGET = %q, %v", hv, err)
	}
	if _, err := cli.HGet(ctx, "h:real", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("HGET missing = %v, want ErrNotFound", err)
	}
	if rem, err := cli.HDel(ctx, "h:real", "f1"); err != nil || rem != 1 {
		t.Fatalf("HDEL = %d, %v", rem, err)
	}

	// Full cloud coord.Backend + coord.Valued Lua EVAL interop (>8 args, multi-line scripts, nested arrays!)
	b, err := newZAPCoordBackend("zap+pq://"+addr, time.Second)
	if err != nil {
		t.Fatalf("newZAPCoordBackend: %v", err)
	}
	defer b.Close()

	// Publish
	if subs, err := b.Publish(ctx, "ch:real", []byte("msg")); err != nil || subs != 0 {
		t.Fatalf("Publish = %d, %v", subs, err)
	}
	// Once (SetNX + PX)
	if first, err := b.Once(ctx, "once:real", time.Minute); err != nil || !first {
		t.Fatalf("Once #1 = %v, %v", first, err)
	}
	if second, err := b.Once(ctx, "once:real", time.Minute); err != nil || second {
		t.Fatalf("Once #2 = %v, %v", second, err)
	}
	// Commit + Committed + Uncommit (Lua EVAL)
	if tot, err := b.Commit(ctx, "hold:real", "req1", 250, time.Minute); err != nil || tot != 250 {
		t.Fatalf("Commit = %d, %v; want 250", tot, err)
	}
	if tot, err := b.Committed(ctx, "hold:real"); err != nil || tot != 250 {
		t.Fatalf("Committed = %d, %v; want 250", tot, err)
	}
	if err := b.Uncommit(ctx, "hold:real", "req1", 250); err != nil {
		t.Fatalf("Uncommit: %v", err)
	}
	// Spend (Lua EVAL returning [left, reset] int64 array)
	if left, reset, err := b.Spend(ctx, []string{"sp:min", "sp:hr"}, []int{1, 10}, 5, time.Minute); err != nil || left != 4 || reset.IsZero() {
		t.Fatalf("Spend = (%d, %v, %v); want (4, non-zero, nil)", left, reset, err)
	}
	// Quota + Unquota (Lua EVAL returning 2n+1 int64 array)
	if used, wait, ok, err := b.Quota(ctx, []string{"q:1", "q:2"}, []int{10, 20}, []time.Duration{time.Minute, time.Hour}); err != nil || !ok || len(used) != 2 || used[0] != 1 || len(wait) != 2 {
		t.Fatalf("Quota = (%v, %v, %v, %v)", used, wait, ok, err)
	}
	if err := b.Unquota(ctx, []string{"q:1", "q:2"}); err != nil {
		t.Fatalf("Unquota: %v", err)
	}
	// Renew + Release (Lua EVAL)
	if ok, err := b.Renew(ctx, "lock:real", []byte("owner-a"), time.Minute); err != nil || !ok {
		t.Fatalf("Renew = %v, %v", ok, err)
	}
	if ok, err := b.Renew(ctx, "lock:real", []byte("owner-b"), time.Minute); err != nil || ok {
		t.Fatalf("Renew foreign = %v, %v", ok, err)
	}
	if err := b.Release(ctx, "lock:real", []byte("owner-a")); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// Negative fail-closed security tests against REAL kv-server :9653!
	t.Run("rejects plaintext TCP and HTTP JSON fail-closed", func(t *testing.T) {
		for _, payload := range []string{
			"*1\r\n$4\r\nPING\r\n",
			"POST /cmd HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 14\r\n\r\n{\"cmd\":\"PING\"}",
			"ZAP\x00\x01\x00\x2d\x01",
		} {
			raw, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatalf("raw dial: %v", err)
			}
			_ = raw.SetDeadline(time.Now().Add(time.Second))
			_, _ = raw.Write([]byte(payload))
			buf := make([]byte, 256)
			n, rerr := raw.Read(buf)
			_ = raw.Close()
			if rerr == nil && bytes.Contains(buf[:n], []byte("PONG")) {
				t.Fatalf("plaintext payload unexpectedly succeeded: %q -> %q", payload, buf[:n])
			}
			if rerr == nil && (bytes.HasPrefix(buf[:n], []byte("HTTP/")) || bytes.HasPrefix(buf[:n], []byte("ZAP\x00"))) {
				t.Fatalf("plaintext payload got app response instead of TLS rejection: %q", buf[:n])
			}
		}
	})

	t.Run("rejects HTTP JSON and legacy msg_type=301 inside Pure-PQ mTLS", func(t *testing.T) {
		pqCfg := transport.PurePQTLSConfig(&tls.Config{
			RootCAs:      caPool,
			Certificates: []tls.Certificate{clientCert},
			ServerName:   "localhost",
		})
		// Raw HTTP JSON inside TLS -> server closes immediately with zero HTTP response.
		conn, err := tls.Dial("tcp", addr, pqCfg)
		if err != nil {
			t.Fatalf("pq dial: %v", err)
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = conn.Write([]byte("POST /cmd HTTP/1.1\r\nHost: localhost\r\n\r\n{\"cmd\":\"PING\"}"))
		buf := make([]byte, 128)
		n, rerr := conn.Read(buf)
		_ = conn.Close()
		if rerr == nil || n > 0 {
			t.Fatalf("expected immediate EOF on HTTP JSON inside TLS, got n=%d err=%v data=%q", n, rerr, buf[:n])
		}

		// Legacy JSON msg_type=301 inside TLS -> rejected with status 400 and connection closed.
		conn2, err := tls.Dial("tcp", addr, pqCfg)
		if err != nil {
			t.Fatalf("pq dial 2: %v", err)
		}
		defer conn2.Close()
		_ = conn2.SetDeadline(time.Now().Add(time.Second))
		legacy := make([]byte, 40)
		copy(legacy[0:4], zapKVMagic)
		binary.LittleEndian.PutUint16(legacy[4:6], zapKVVersion)
		binary.LittleEndian.PutUint16(legacy[6:8], 301) // legacy JSON msg_type
		binary.LittleEndian.PutUint32(legacy[8:12], 16)
		binary.LittleEndian.PutUint32(legacy[12:16], 40)
		_, _ = conn2.Write(legacy)
		respFrame, err := readZAPKVFrame(conn2)
		if err == nil {
			status, _, decErr := decodeZAPKVResponse(respFrame)
			if decErr != nil || status != 400 {
				t.Fatalf("expected status 400 rejecting legacy msg_type=301, got status=%d err=%v", status, decErr)
			}
		}
	})

	t.Run("rejects classical TLS and missing client cert (mTLS)", func(t *testing.T) {
		// No client cert -> rejected!
		noCertCfg := &tls.Config{
			RootCAs:          caPool,
			ServerName:       "localhost",
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		}
		if c, err := tls.Dial("tcp", addr, noCertCfg); err == nil {
			// In TLS 1.3 server rejects client cert post-ClientHello; first read must fail.
			_ = c.SetDeadline(time.Now().Add(time.Second))
			_, _ = c.Write(encodeZAPKVRequest(0, "PING", nil))
			_, rerr := readZAPKVFrame(c)
			_ = c.Close()
			if rerr == nil {
				t.Fatalf("expected mTLS rejection when no client cert presented")
			}
		}

		// Classical X25519 curve -> rejected!
		x25519Cfg := &tls.Config{
			RootCAs:          caPool,
			Certificates:     []tls.Certificate{clientCert},
			ServerName:       "localhost",
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519},
		}
		if c, err := tls.Dial("tcp", addr, x25519Cfg); err == nil {
			_ = c.Close()
			t.Fatalf("expected handshake failure for classical X25519 KEM")
		}
	})
}
