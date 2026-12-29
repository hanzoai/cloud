// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package postgres

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/sqlzap"
	"hanzo.ai/namespace"
	"zap-proto.io/go/transport"
)

func sqlTestIdentities(t *testing.T) (srvPair tls.Certificate, caPool *x509.CertPool, certPath, keyPath, caPath string) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "pg-sqlzap-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.PublicKey(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPool = x509.NewCertPool()
	caPool.AddCert(caCert)
	caPath = filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	makePair := func(cn string, serial int64, ext []x509.ExtKeyUsage) (tls.Certificate, string, string) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{cn, "localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ext,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.PublicKey(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		kDER, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		cp := filepath.Join(dir, cn+".crt")
		kp := filepath.Join(dir, cn+".key")
		_ = os.WriteFile(cp, cPEM, 0o600)
		_ = os.WriteFile(kp, kPEM, 0o600)
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatal(err)
		}
		return pair, cp, kp
	}

	srvPair, _, _ = makePair("hanzo-pq-zap.internal", 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	_, certPath, keyPath = makePair("cloud-client", 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})

	return
}

func startLoopbackSQLZAP(t *testing.T, handler func(op uint16, sqlText, searchPath string) []byte) (addr, certPath, keyPath, caPath string) {
	t.Helper()
	srvPair, caPool, certPath, keyPath, caPath := sqlTestIdentities(t)
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	ln := transport.WrapPurePQListener(rawLn, tlsCfg)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				for {
					var lb [4]byte
					if _, err := io.ReadFull(conn, lb[:]); err != nil {
						return
					}
					n := binary.BigEndian.Uint32(lb[:])
					f := make([]byte, n)
					if _, err := io.ReadFull(conn, f); err != nil {
						return
					}
					op := binary.LittleEndian.Uint16(f[6:8]) >> 8
					root := binary.LittleEndian.Uint32(f[8:12])
					size := binary.LittleEndian.Uint32(f[12:16])
					readVar := func(off uint32) string {
						slot := root + off
						rel := binary.LittleEndian.Uint32(f[slot : slot+4])
						if rel == 0 {
							return ""
						}
						vlen := binary.LittleEndian.Uint32(f[slot+4 : slot+8])
						abs := slot + rel
						if abs+vlen > size {
							return ""
						}
						return string(f[abs : abs+vlen])
					}
					reply := handler(op, readVar(8), readVar(24))
					if _, err := conn.Write(reply); err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return rawLn.Addr().String(), certPath, keyPath, caPath
}

func testEncodeSingleRow(oid uint32, colName, val string) []byte {
	var meta []byte
	var hdr [6]byte
	binary.LittleEndian.PutUint32(hdr[0:4], oid)
	binary.LittleEndian.PutUint16(hdr[4:6], uint16(len(colName)))
	meta = append(meta, hdr[:]...)
	meta = append(meta, colName...)

	var data []byte
	data = append(data, 0)
	var lb [4]byte
	binary.LittleEndian.PutUint32(lb[:], uint32(len(val)))
	data = append(data, lb[:]...)
	data = append(data, val...)
	return sqlzap.EncodeResponse(0, 1, 1, "", meta, data)
}

func TestCloudSQLDSN_PurePQBinaryZAP_EndToEnd(t *testing.T) {
	t.Setenv("CLOUD_ENV", "test-pq-zap")
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_NAMESPACE", "hanzo")

	var (
		mu       sync.Mutex
		seenOps  []uint16
		seenPath []string
	)
	dep := deployment()

	addr, certPath, keyPath, caPath := startLoopbackSQLZAP(t, func(op uint16, sqlText, searchPath string) []byte {
		mu.Lock()
		seenOps = append(seenOps, op)
		if searchPath != "" {
			seenPath = append(seenPath, searchPath)
		}
		mu.Unlock()

		switch op {
		case sqlzap.OpSQLPing:
			return sqlzap.EncodeResponse(0, 0, 0, "PostgreSQL 19.0", nil, nil)
		case sqlzap.OpSQLBegin, sqlzap.OpSQLCommit, sqlzap.OpSQLRollback, sqlzap.OpSQLExec:
			return sqlzap.EncodeResponse(0, 0, 1, "", nil, nil)
		case sqlzap.OpSQLQuery:
			switch {
			case strings.Contains(sqlText, "AS zap_identity"):
				return testEncodeSingleRow(sqlzap.OIDBool, "zap_identity", "t")
			case strings.Contains(sqlText, "SELECT rolsuper"):
				return testEncodeSingleRow(sqlzap.OIDBool, "rolsuper", "f")
			case strings.Contains(sqlText, "SELECT identity FROM public.cloud_deployment"):
				return testEncodeSingleRow(sqlzap.OIDText, "identity", dep)
			case strings.Contains(sqlText, "SELECT COUNT(*) FROM pg_catalog.pg_class"):
				return testEncodeSingleRow(sqlzap.OIDInt8, "count", "3")
			case strings.Contains(sqlText, "FROM public.cloud_schemas"):
				return sqlzap.EncodeResponse(0, 2, 0, "", nil, nil)
			case strings.Contains(sqlText, "SELECT current_schema()"):
				return testEncodeSingleRow(sqlzap.OIDText, "current_schema", strings.Trim(searchPath, `"`))
			default:
				return testEncodeSingleRow(sqlzap.OIDInt8, "v", "99")
			}
		default:
			return sqlzap.EncodeResponse(400, 0, 0, "0A000", []byte("unexpected op"), nil)
		}
	})

	t.Setenv("SQL_ZAP_TLS_CERT", certPath)
	t.Setenv("SQL_ZAP_TLS_KEY", keyPath)
	t.Setenv("SQL_ZAP_TLS_CA", caPath)

	dsn := "sql+pq://cloud:secret@" + addr + "/cloud?server_name=hanzo-pq-zap.internal"
	adminDSN := "sql+pq://admin:secret@" + addr + "/postgres?server_name=hanzo-pq-zap.internal"
	t.Setenv(Env, dsn)
	t.Setenv(AdminEnv, adminDSN)

	// Clear any cached server entry for this test DSN.
	entriesMu.Lock()
	delete(entries, dsn)
	entriesMu.Unlock()
	t.Cleanup(func() {
		entriesMu.Lock()
		if e := entries[dsn]; e != nil && e.s != nil {
			_ = e.s.admin.Close()
		}
		delete(entries, dsn)
		entriesMu.Unlock()
	})

	// 1. engine.Address parses sql+pq:// cleanly.
	netw, gotAddr, ok := (engine{}).Address()
	if !ok || netw != "tcp" || gotAddr != addr {
		t.Fatalf("engine.Address() = (%q, %q, %v), want (tcp, %q, true)", netw, gotAddr, ok, addr)
	}

	// 2. adminURL & tenantDSN accept CLOUD_SQL_ADMIN_DSN=sql+pq://...
	u, ok := adminURL(adminDSN)
	if !ok || u.Scheme != "sql+pq" {
		t.Fatalf("adminURL(%q) = (%v, %v), want sql+pq URL", adminDSN, u, ok)
	}

	// 3. serverOf + Shared + multiplexedPool execute queries over Pure-PQ binary ZAP (zero pgx/:5435).
	s, err := serverOf(dsn)
	if err != nil {
		t.Fatalf("serverOf(sql+pq://): %v", err)
	}
	if s.zapOpts == nil {
		t.Fatal("server.zapOpts is nil for sql+pq:// DSN")
	}

	ns, err := namespace.Org("acme")
	if err != nil {
		t.Fatalf("namespace.Org: %v", err)
	}
	sharedDB, schema, err := Shared(ns, "commerce")
	if err != nil {
		t.Fatalf("Shared(sql+pq://): %v", err)
	}
	if sharedDB == nil || schema == "" {
		t.Fatalf("Shared returned (%v, %q)", sharedDB, schema)
	}

	// Multiplexed per-schema facade sends search_path in native binary ZAP slot!
	storeDB := s.pool(schema)
	defer storeDB.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got int64
	if err := storeDB.QueryRowContext(ctx, "SELECT 99").Scan(&got); err != nil || got != 99 {
		t.Fatalf("storeDB.QueryRowContext = (%d, %v), want (99, nil)", got, err)
	}

	// 4. administrator() uses CLOUD_SQL_ADMIN_DSN=sql+pq:// cleanly over Pure-PQ binary ZAP.
	adminDB, err := s.administrator()
	if err != nil {
		t.Fatalf("administrator(sql+pq://): %v", err)
	}
	if err := adminDB.PingContext(ctx); err != nil {
		t.Fatalf("adminDB.PingContext: %v", err)
	}

	// Verify native binary SQL ZAP opcodes were used and search_path reached the server.
	mu.Lock()
	defer mu.Unlock()
	if len(seenOps) == 0 {
		t.Fatal("expected binary SQL ZAP ops")
	}
	for _, op := range seenOps {
		if op < sqlzap.OpSQLQuery || op > sqlzap.OpSQLPing {
			t.Fatalf("non-binary SQL ZAP opcode 0x%02x observed", op)
		}
	}
	foundSchema := false
	for _, sp := range seenPath {
		if strings.Contains(sp, schema) {
			foundSchema = true
			break
		}
	}
	if !foundSchema {
		t.Fatalf("expected binary search_path containing %q, saw %v", schema, seenPath)
	}
}
