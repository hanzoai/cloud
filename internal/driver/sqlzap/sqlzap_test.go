// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package sqlzap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/orm"
	"zap-proto.io/go/transport"
)

type testPKI struct {
	dir        string
	caCert     *x509.Certificate
	caPool     *x509.CertPool
	caPath     string
	serverCert tls.Certificate
	clientCert tls.Certificate
	clientPath string
	keyPath    string
}

func genMLDSAPKI(t *testing.T, dnsName string) testPKI {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("gen CA ML-DSA-65: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-sqlzap-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.PublicKey(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	makeLeaf := func(cn string, serial int64, ext []x509.ExtKeyUsage) (tls.Certificate, string, string) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("gen leaf ML-DSA-65: %v", err)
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
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, key.PublicKey(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert: %v", err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal leaf key: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		cp := filepath.Join(dir, cn+".crt")
		kp := filepath.Join(dir, cn+".key")
		if err := os.WriteFile(cp, certPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kp, keyPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatalf("X509KeyPair: %v", err)
		}
		return pair, cp, kp
	}

	srvCert, _, _ := makeLeaf(dnsName, 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	cliCert, cliPath, keyPath := makeLeaf("cloud-client", 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	return testPKI{
		dir:        dir,
		caCert:     caCert,
		caPool:     pool,
		caPath:     caPath,
		serverCert: srvCert,
		clientCert: cliCert,
		clientPath: cliPath,
		keyPath:    keyPath,
	}
}

func genECDSAClientCert(t *testing.T) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ecdsa-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(dir, "ca.crt")
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	_ = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)
	_ = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600)
	_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
	return certPath, keyPath, caPath
}

type decodedReq struct {
	op         uint16
	flags      uint32
	nargs      uint32
	sql        string
	searchPath string
	args       []Arg
}

func readMockReq(r io.Reader) (*decodedReq, error) {
	var lb [4]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(lb[:])
	f := make([]byte, n)
	if _, err := io.ReadFull(r, f); err != nil {
		return nil, err
	}
	if string(f[0:4]) != Magic {
		return nil, errors.New("bad magic")
	}
	op := binary.LittleEndian.Uint16(f[6:8]) >> 8
	root := binary.LittleEndian.Uint32(f[8:12])
	size := binary.LittleEndian.Uint32(f[12:16])
	readVar := func(off uint32) []byte {
		slot := root + off
		rel := binary.LittleEndian.Uint32(f[slot : slot+4])
		if rel == 0 {
			return nil
		}
		vlen := binary.LittleEndian.Uint32(f[slot+4 : slot+8])
		abs := slot + rel
		if abs+vlen > size {
			return nil
		}
		return f[abs : abs+vlen]
	}
	nargs := binary.LittleEndian.Uint32(f[root+4 : root+8])
	argsBytes := readVar(16)
	var args []Arg
	pos := 0
	for i := uint32(0); i < nargs; i++ {
		isNull := argsBytes[pos] != 0
		oid := binary.LittleEndian.Uint32(argsBytes[pos+1 : pos+5])
		vlen := int(binary.LittleEndian.Uint32(argsBytes[pos+5 : pos+9]))
		pos += 9
		if isNull {
			args = append(args, Arg{Null: true, OID: oid})
		} else {
			val := make([]byte, vlen)
			copy(val, argsBytes[pos:pos+vlen])
			pos += vlen
			args = append(args, Arg{OID: oid, Value: val})
		}
	}
	return &decodedReq{
		op:         op,
		flags:      binary.LittleEndian.Uint32(f[root+0 : root+4]),
		nargs:      nargs,
		sql:        string(readVar(8)),
		searchPath: string(readVar(24)),
		args:       args,
	}, nil
}

func encodeCols(cols []Column) []byte {
	var b []byte
	for _, c := range cols {
		var hdr [6]byte
		binary.LittleEndian.PutUint32(hdr[0:4], c.OID)
		binary.LittleEndian.PutUint16(hdr[4:6], uint16(len(c.Name)))
		b = append(b, hdr[:]...)
		b = append(b, c.Name...)
	}
	return b
}

func encodeRows(rows [][]Cell) []byte {
	var b []byte
	for _, row := range rows {
		for _, cell := range row {
			if cell.Null {
				b = append(b, 1)
				continue
			}
			b = append(b, 0)
			var lb [4]byte
			binary.LittleEndian.PutUint32(lb[:], uint32(len(cell.Value)))
			b = append(b, lb[:]...)
			b = append(b, cell.Value...)
		}
	}
	return b
}

type mockSQLZAPServer struct {
	addr string
	ln   net.Listener

	mu       sync.Mutex
	seenOps  []uint16
	accepted int
	lastReq  *decodedReq
	handler  func(req *decodedReq) []byte
}

func startMockSQLZAPServer(t *testing.T, pki testPKI, handler func(req *decodedReq) []byte) *mockSQLZAPServer {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientCAs:    pki.caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	ln := transport.WrapPurePQListener(rawLn, tlsCfg)
	srv := &mockSQLZAPServer{
		addr:    rawLn.Addr().String(),
		ln:      ln,
		handler: handler,
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.accepted++
			srv.mu.Unlock()
			go func(conn net.Conn) {
				defer conn.Close()
				for {
					req, err := readMockReq(conn)
					if err != nil {
						return
					}
					srv.mu.Lock()
					srv.seenOps = append(srv.seenOps, req.op)
					srv.lastReq = req
					srv.mu.Unlock()
					reply := srv.handler(req)
					if reply == nil {
						return
					}
					if _, err := conn.Write(reply); err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return srv
}

func identityResult(value string) []byte {
	return EncodeResponse(0, 1, 1, "", encodeCols([]Column{{OID: OIDBool, Name: "zap_identity"}}),
		encodeRows([][]Cell{{{Null: value == "", Value: []byte(value)}}}))
}

func TestIdentityMismatchStopsBeforeUse(t *testing.T) {
	pki := genMLDSAPKI(t, "hanzo-pq-zap.internal")
	t.Setenv("SQL_ZAP_TLS_CERT", pki.clientPath)
	t.Setenv("SQL_ZAP_TLS_KEY", pki.keyPath)
	t.Setenv("SQL_ZAP_TLS_CA", pki.caPath)
	for _, test := range []struct {
		name  string
		tx    bool
		reply []byte
	}{
		{"statement", false, identityResult("f")},
		{"transaction", true, identityResult("f")},
		{"null", false, identityResult("")},
		{"empty", false, EncodeResponse(0, 0, 0, "", nil, nil)},
		{"wrongColumn", false, EncodeResponse(0, 1, 1, "", encodeCols([]Column{{OID: OIDText, Name: "zap_identity"}}), encodeRows([][]Cell{{{Value: []byte("t")}}}))},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			checked := 0
			srv := startMockSQLZAPServer(t, pki, func(req *decodedReq) []byte {
				mu.Lock()
				defer mu.Unlock()
				if req.op != OpSQLQuery || req.sql != identitySQL || req.searchPath != "" || req.flags != FlagReadOnly ||
					len(req.args) != 2 || string(req.args[0].Value) != "tenant_a" || string(req.args[1].Value) != "cloud" {
					t.Error("unexpected frame before identity proved")
					return nil
				}
				checked++
				if test.tx && checked == 1 {
					return identityResult("t")
				}
				return test.reply
			})
			db, err := Open("sql+pq://tenant_a:unused@" + srv.addr + "/cloud?server_name=hanzo-pq-zap.internal&search_path=tenant_a")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			want := 1
			if test.tx {
				want = 2
				_, err = db.BeginTx(t.Context(), nil)
			} else {
				_, err = db.ExecContext(t.Context(), "UPDATE accounts SET active=true")
			}
			if err == nil || !strings.Contains(err.Error(), "does not match") {
				t.Fatalf("expected worker identity mismatch, got %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if checked != want {
				t.Fatalf("checks=%d want %d", checked, want)
			}
		})
	}
}

func TestBinarySQLZAP_LoopbackPurePQ_DatabaseSQL(t *testing.T) {
	pki := genMLDSAPKI(t, "hanzo-pq-zap.internal")
	t.Setenv("SQL_ZAP_TLS_CERT", pki.clientPath)
	t.Setenv("SQL_ZAP_TLS_KEY", pki.keyPath)
	t.Setenv("SQL_ZAP_TLS_CA", pki.caPath)

	var (
		mu          sync.Mutex
		txBegun     int
		txCommitted int
		txRolled    int
		lastIso     uint32
		lastSP      string
	)
	srv := startMockSQLZAPServer(t, pki, func(req *decodedReq) []byte {
		mu.Lock()
		defer mu.Unlock()
		switch req.op {
		case OpSQLPing:
			return EncodeResponse(0, 0, 0, "PostgreSQL 19.0 (Hanzo SQL)", nil, nil)
		case OpSQLBegin:
			txBegun++
			lastIso = (req.flags >> IsoShift) & 0x7
			return EncodeResponse(0, 0, 0, "", nil, nil)
		case OpSQLCommit:
			txCommitted++
			return EncodeResponse(0, 0, 0, "", nil, nil)
		case OpSQLRollback:
			txRolled++
			return EncodeResponse(0, 0, 0, "", nil, nil)
		case OpSQLExec:
			lastSP = req.searchPath
			if strings.Contains(req.sql, "RAISE_CONFLICT") {
				return EncodeResponse(409, 0, 0, "40001", []byte("could not serialize access"), nil)
			}
			return EncodeResponse(0, 0, 3, "", nil, nil)
		case OpSQLQuery:
			if req.sql == identitySQL {
				return identityResult("t")
			}
			lastSP = req.searchPath
			cols := []Column{
				{OID: OIDInt8, Name: "id"},
				{OID: OIDText, Name: "name"},
				{OID: OIDBool, Name: "active"},
				{OID: OIDFloat8, Name: "score"},
				{OID: OIDBytea, Name: "raw"},
				{OID: OIDJSONB, Name: "meta"},
				{OID: OIDTimestamptz, Name: "created_at"},
				{OID: OIDText, Name: "note"},
			}
			rows := [][]Cell{{
				{Value: []byte("42")},
				{Value: []byte("quantum-safe")},
				{Value: []byte("t")},
				{Value: []byte("98.5")},
				{Value: []byte(`\xdeadbeef`)},
				{Value: []byte(`{"pq":true}`)},
				{Value: []byte("2026-12-28 22:00:00+00")},
				{Null: true},
			}}
			return EncodeResponse(0, uint32(len(cols)), uint64(len(rows)), "", encodeCols(cols), encodeRows(rows))
		default:
			return EncodeResponse(400, 0, 0, "0A000", []byte("unknown op"), nil)
		}
	})

	dsn := "sql+pq://cloud:secret@" + srv.addr + "/cloud?server_name=hanzo-pq-zap.internal&search_path=tenant_a"
	db, err := Open(dsn)
	if err != nil {
		t.Fatalf("Open(%q): %v", dsn, err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Ping (OpSQLPing 0x15)
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("PingContext: %v", err)
	}

	// 2. Parameterized Exec (OpSQLExec 0x11) + search_path propagation
	res, err := db.ExecContext(ctx, "INSERT INTO items (id, name, note, ts) VALUES ($1, $2, $3, $4)",
		int64(42), "quantum-safe", nil, time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	aff, err := res.RowsAffected()
	if err != nil || aff != 3 {
		t.Fatalf("RowsAffected = (%d, %v), want (3, nil)", aff, err)
	}
	mu.Lock()
	gotSP := lastSP
	mu.Unlock()
	if gotSP != "tenant_a" {
		t.Fatalf("search_path = %q, want tenant_a", gotSP)
	}

	// 3. Prepared statement + Query (OpSQLQuery 0x10) with typed OID decoding
	stmt, err := db.PrepareContext(ctx, "SELECT id, name, active, score, raw, meta, created_at, note FROM items WHERE id = $1")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	defer stmt.Close()

	var (
		id      int64
		name    string
		active  bool
		score   float64
		raw     []byte
		meta    []byte
		created time.Time
		note    sql.NullString
	)
	if err := stmt.QueryRowContext(ctx, int64(42)).Scan(&id, &name, &active, &score, &raw, &meta, &created, &note); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if id != 42 || name != "quantum-safe" || !active || score != 98.5 ||
		string(raw) != "\xde\xad\xbe\xef" || string(meta) != `{"pq":true}` ||
		created.UTC().Year() != 2026 || note.Valid {
		t.Fatalf("unexpected scanned values: id=%d name=%q active=%v score=%v raw=%x meta=%s created=%v note=%+v",
			id, name, active, score, raw, meta, created, note)
	}

	// 4. Structured SQLZAPError with SQLState()
	_, err = db.ExecContext(ctx, "RAISE_CONFLICT")
	var zapErr *ZAPError
	if !errors.As(err, &zapErr) || zapErr.SQLState() != "40001" {
		t.Fatalf("expected ZAPError with SQLState 40001, got %v", err)
	}

	// 5. Transaction Commit (OpSQLBegin 0x12 + OpSQLExec + OpSQLCommit 0x13)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		t.Fatalf("BeginTx(Serializable): %v", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE items SET name = $1 WHERE id = $2", "tx-ok", 42); err != nil {
		t.Fatalf("tx.ExecContext: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("tx.Commit: %v", err)
	}

	// 6. Transaction Rollback (OpSQLBegin + OpSQLRollback 0x14)
	tx2, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatalf("BeginTx(RepeatableRead): %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("tx2.Rollback: %v", err)
	}

	mu.Lock()
	if txBegun != 2 || txCommitted != 1 || txRolled != 1 || lastIso != uint32(IsoRepeatableRead) {
		t.Fatalf("tx counters = begun:%d commit:%d rollback:%d lastIso:%d", txBegun, txCommitted, txRolled, lastIso)
	}
	mu.Unlock()

	// 7. SET search_path updates binary search_path slot without extra round-trip
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("db.Conn: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET search_path = "s_tenant_b"`); err != nil {
		t.Fatalf("SET search_path: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO t VALUES ($1)`, "v"); err != nil {
		t.Fatalf("Exec after SET search_path: %v", err)
	}
	mu.Lock()
	gotSP = lastSP
	mu.Unlock()
	if gotSP != `"s_tenant_b"` {
		t.Fatalf("search_path after SET = %q, want %q", gotSP, `"s_tenant_b"`)
	}

	// 8. Verify Driver().IsPostgres() works with hanzo.ai/orm
	if p, ok := db.Driver().(interface{ IsPostgres() bool }); !ok || !p.IsPostgres() {
		t.Fatalf("sqlzap.Driver does not report IsPostgres() == true")
	}
}

func TestBinarySQLZAP_ORMAdaptSQL(t *testing.T) {
	pki := genMLDSAPKI(t, "hanzo-pq-zap.internal")
	t.Setenv("SQL_ZAP_TLS_CERT", pki.clientPath)
	t.Setenv("SQL_ZAP_TLS_KEY", pki.keyPath)
	t.Setenv("SQL_ZAP_TLS_CA", pki.caPath)

	srv := startMockSQLZAPServer(t, pki, func(req *decodedReq) []byte {
		switch req.op {
		case OpSQLBegin, OpSQLCommit, OpSQLRollback, OpSQLExec:
			return EncodeResponse(0, 0, 1, "", nil, nil)
		case OpSQLQuery:
			if req.sql == identitySQL {
				return identityResult("t")
			}
			// initSchema checks pg_indexes EXISTS -> return true so it completes cleanly.
			cols := []Column{{OID: OIDBool, Name: "exists"}}
			rows := [][]Cell{{{Value: []byte("t")}}}
			return EncodeResponse(0, 1, 1, "", encodeCols(cols), encodeRows(rows))
		default:
			return EncodeResponse(0, 0, 0, "", nil, nil)
		}
	})

	db, err := Open("sql+pq://" + srv.addr + "/cloud?server_name=hanzo-pq-zap.internal")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ormDB, err := orm.AdaptSQL(db)
	if err != nil {
		t.Fatalf("orm.AdaptSQL(sqlzap): %v", err)
	}
	defer ormDB.Close()

	// Ensure ONLY native binary SQL ZAP opcodes were seen (zero legacy type=1 JSON frames).
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.seenOps) == 0 {
		t.Fatal("expected binary SQL ZAP ops during orm.AdaptSQL init")
	}
	for _, op := range srv.seenOps {
		if op < OpSQLQuery || op > OpSQLPing {
			t.Fatalf("non-binary SQL ZAP opcode 0x%02x observed; want 0x10..0x15 only", op)
		}
	}
}

func TestBinarySQLZAP_FailClosedSecurity(t *testing.T) {
	pki := genMLDSAPKI(t, "hanzo-pq-zap.internal")
	roguePKI := genMLDSAPKI(t, "hanzo-pq-zap.internal")
	ecCert, ecKey, ecCA := genECDSAClientCert(t)

	// 1. Missing TLS credentials -> fail closed with ErrPurePQRequired.
	t.Run("missing_tls_creds", func(t *testing.T) {
		t.Setenv("SQL_ZAP_TLS_CERT", "")
		t.Setenv("SQL_ZAP_TLS_KEY", "")
		t.Setenv("SQL_ZAP_TLS_CA", "")
		t.Setenv("HANZO_ZAP_TLS_CERT", "")
		t.Setenv("HANZO_ZAP_TLS_KEY", "")
		t.Setenv("HANZO_ZAP_TLS_CA", "")
		t.Setenv("HANZO_PQ_TLS_DIR", t.TempDir())
		_, err := Open("sql+pq://127.0.0.1:9655/cloud")
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("missing creds err = %v, want ErrPurePQRequired", err)
		}
	})

	// 2. Classical ECDSA client certificate -> rejected fail-closed.
	t.Run("reject_ecdsa_client_cert", func(t *testing.T) {
		t.Setenv("SQL_ZAP_TLS_CERT", ecCert)
		t.Setenv("SQL_ZAP_TLS_KEY", ecKey)
		t.Setenv("SQL_ZAP_TLS_CA", ecCA)
		_, err := Open("sql+pq://127.0.0.1:9655/cloud")
		if !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("ECDSA client cert err = %v, want ErrPurePQRequired", err)
		}
	})

	// 3. Plaintext TCP/HTTP server -> rejected fail-closed.
	t.Run("reject_plaintext_server", func(t *testing.T) {
		t.Setenv("SQL_ZAP_TLS_CERT", pki.clientPath)
		t.Setenv("SQL_ZAP_TLS_KEY", pki.keyPath)
		t.Setenv("SQL_ZAP_TLS_CA", pki.caPath)

		plainLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer plainLn.Close()
		go func() {
			for {
				c, err := plainLn.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
				}(c)
			}
		}()
		db, err := Open("sql+pq://" + plainLn.Addr().String() + "/cloud?server_name=hanzo-pq-zap.internal")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err == nil {
			t.Fatal("expected plaintext server to be rejected fail-closed")
		}
	})

	// 4. Classical TLS curve (X25519) and hybrid (X25519MLKEM768) servers -> rejected.
	for _, tc := range []struct {
		name  string
		curve tls.CurveID
	}{
		{"classical_X25519", tls.X25519},
		{"hybrid_X25519MLKEM768", tls.X25519MLKEM768},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			t.Setenv("SQL_ZAP_TLS_CERT", pki.clientPath)
			t.Setenv("SQL_ZAP_TLS_KEY", pki.keyPath)
			t.Setenv("SQL_ZAP_TLS_CA", pki.caPath)
			ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
				Certificates:     []tls.Certificate{pki.serverCert},
				ClientCAs:        pki.caPool,
				ClientAuth:       tls.RequireAndVerifyClientCert,
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tc.curve},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go func(c net.Conn) {
						defer c.Close()
						_ = c.(*tls.Conn).Handshake()
					}(c)
				}
			}()
			db, err := Open("sql+pq://" + ln.Addr().String() + "/cloud?server_name=hanzo-pq-zap.internal")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer db.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := db.PingContext(ctx); err == nil {
				t.Fatalf("expected %s server to be rejected by Pure-PQ MLKEM1024 client", tc.name)
			}
		})
	}

	// 5. Untrusted ML-DSA CA server -> rejected.
	t.Run("reject_untrusted_ca", func(t *testing.T) {
		t.Setenv("SQL_ZAP_TLS_CERT", pki.clientPath)
		t.Setenv("SQL_ZAP_TLS_KEY", pki.keyPath)
		t.Setenv("SQL_ZAP_TLS_CA", pki.caPath)
		srv := startMockSQLZAPServer(t, roguePKI, func(req *decodedReq) []byte {
			return EncodeResponse(0, 0, 0, "", nil, nil)
		})
		db, err := Open("sql+pq://" + srv.addr + "/cloud?server_name=hanzo-pq-zap.internal")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err == nil {
			t.Fatal("expected untrusted ML-DSA CA server to be rejected")
		}
	})
}

func TestBinarySQLZAP_TxPoolReuseStaleRetryAndReap(t *testing.T) {
	pki := genMLDSAPKI(t, "hanzo-pq-zap.internal")
	t.Setenv("SQL_ZAP_TLS_CERT", pki.clientPath)
	t.Setenv("SQL_ZAP_TLS_KEY", pki.keyPath)
	t.Setenv("SQL_ZAP_TLS_CA", pki.caPath)

	t.Run("reuse_skips_redial_and_identity_probe", func(t *testing.T) {
		var (
			identityChecks atomic.Int32
			begins         atomic.Int32
			commits        atomic.Int32
			rollbacks      atomic.Int32
		)
		srv := startMockSQLZAPServer(t, pki, func(req *decodedReq) []byte {
			switch req.op {
			case OpSQLQuery:
				if req.sql == identitySQL {
					identityChecks.Add(1)
					return identityResult("t")
				}
				return EncodeResponse(0, 0, 0, "", nil, nil)
			case OpSQLBegin:
				begins.Add(1)
				return EncodeResponse(0, 0, 0, "", nil, nil)
			case OpSQLCommit:
				commits.Add(1)
				return EncodeResponse(0, 0, 0, "", nil, nil)
			case OpSQLRollback:
				rollbacks.Add(1)
				return EncodeResponse(0, 0, 0, "", nil, nil)
			default:
				return EncodeResponse(0, 0, 1, "", nil, nil)
			}
		})

		db, err := Open("sql+pq://cloud:secret@" + srv.addr + "/cloud?server_name=hanzo-pq-zap.internal")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)

		ctx := context.Background()
		for i := range 3 {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("tx %d BeginTx: %v", i, err)
			}
			if _, err := tx.ExecContext(ctx, "UPDATE items SET n = 1"); err != nil {
				t.Fatalf("tx %d Exec: %v", i, err)
			}
			if i == 1 {
				if err := tx.Rollback(); err != nil {
					t.Fatalf("tx %d Rollback: %v", i, err)
				}
			} else {
				if err := tx.Commit(); err != nil {
					t.Fatalf("tx %d Commit: %v", i, err)
				}
			}
		}

		// 1 stmtConn + 1 reused txConn across all 3 transactions.
		if got := srv.connections(); got != 2 {
			t.Fatalf("accepted connections = %d, want 2 (1 stmt + 1 pooled tx)", got)
		}
		if got := identityChecks.Load(); got != 2 {
			t.Fatalf("identity checks = %d, want 2 (no redundant check on pooled tx reuse)", got)
		}
		if begins.Load() != 3 || commits.Load() != 2 || rollbacks.Load() != 1 {
			t.Fatalf("ops begun=%d commit=%d rollback=%d, want 3/2/1", begins.Load(), commits.Load(), rollbacks.Load())
		}
	})

	t.Run("stale_pooled_socket_retries_once", func(t *testing.T) {
		var begins atomic.Int32
		srv := startMockSQLZAPServer(t, pki, func(req *decodedReq) []byte {
			switch req.op {
			case OpSQLQuery:
				if req.sql == identitySQL {
					return identityResult("t")
				}
				return EncodeResponse(0, 0, 0, "", nil, nil)
			case OpSQLBegin:
				if begins.Add(1) == 2 {
					// Simulate server closing the idle pooled tx socket right before BEGIN.
					return nil
				}
				return EncodeResponse(0, 0, 0, "", nil, nil)
			case OpSQLCommit, OpSQLRollback, OpSQLExec:
				return EncodeResponse(0, 0, 1, "", nil, nil)
			default:
				return EncodeResponse(0, 0, 0, "", nil, nil)
			}
		})

		db, err := Open("sql+pq://cloud:secret@" + srv.addr + "/cloud?server_name=hanzo-pq-zap.internal")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)

		ctx := context.Background()
		tx1, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("tx1 BeginTx: %v", err)
		}
		if err := tx1.Commit(); err != nil {
			t.Fatalf("tx1 Commit: %v", err)
		}

		// Second tx pops stale pooled socket, hits EOF on BEGIN, and retries once cleanly.
		tx2, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("tx2 BeginTx after stale pooled socket: %v", err)
		}
		if err := tx2.Commit(); err != nil {
			t.Fatalf("tx2 Commit: %v", err)
		}
		if got := srv.connections(); got != 3 {
			t.Fatalf("accepted connections = %d, want 3 (1 stmt + 1 stale tx + 1 fresh retry tx)", got)
		}
		if got := begins.Load(); got != 3 {
			t.Fatalf("OpSQLBegin count = %d, want 3", got)
		}
	})

	t.Run("idle_ttl_reaps_tx_socket", func(t *testing.T) {
		srv := startMockSQLZAPServer(t, pki, func(req *decodedReq) []byte {
			if req.op == OpSQLQuery && req.sql == identitySQL {
				return identityResult("t")
			}
			return EncodeResponse(0, 0, 0, "", nil, nil)
		})
		conn, err := OpenConnector("sql+pq://cloud:secret@" + srv.addr + "/cloud?server_name=hanzo-pq-zap.internal")
		if err != nil {
			t.Fatalf("OpenConnector: %v", err)
		}
		conn.txPoolTTL = 60 * time.Millisecond
		db := sql.OpenDB(conn)
		defer db.Close()
		db.SetMaxOpenConns(1)

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("Commit: %v", err)
		}

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			conn.txPoolMu.Lock()
			n := len(conn.txPool)
			conn.txPoolMu.Unlock()
			if n == 0 {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("idle pooled tx socket was not reaped after txPoolTTL")
	})
}
