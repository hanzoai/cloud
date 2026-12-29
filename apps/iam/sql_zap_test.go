// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package iam

import (
	"bytes"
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
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/sqlzap"
	"hanzo.ai/cloud/sdk/locus"
	"zap-proto.io/go/transport"
)

func TestIAMSQLAddr_PurePQBinaryZAP_ZeroJSON(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "iam-sqlzap-ca"},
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
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)
	caPath := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)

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

	srvPair, _, _ := makePair("hanzo-pq-zap.internal", 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	_, cliCert, cliKey := makePair("iam-client", 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := transport.WrapPurePQListener(rawLn, transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}))
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu          sync.Mutex
		seenOps     []uint16
		sawIdentity bool
	)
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
					if n < sqlzap.RootOffset+sqlzap.BinReqSlotSize || n > 1<<20 {
						return
					}
					f := make([]byte, n)
					if _, err := io.ReadFull(conn, f); err != nil {
						return
					}
					op := binary.LittleEndian.Uint16(f[6:8]) >> 8
					identity := op == sqlzap.OpSQLQuery && bytes.Contains(f, []byte("AS zap_identity"))
					if identity && (binary.LittleEndian.Uint32(f[sqlzap.RootOffset:]) != sqlzap.FlagReadOnly ||
						binary.LittleEndian.Uint32(f[sqlzap.RootOffset+4:]) != 2 || !bytes.HasSuffix(f, []byte("iam"))) {
						return
					}
					mu.Lock()
					sawIdentity = sawIdentity || identity
					seenOps = append(seenOps, op)
					mu.Unlock()

					var reply []byte
					if op == sqlzap.OpSQLQuery {
						var meta []byte
						var hdr [6]byte
						binary.LittleEndian.PutUint32(hdr[0:4], sqlzap.OIDBool)
						column := "exists"
						if identity {
							column = "zap_identity"
						}
						binary.LittleEndian.PutUint16(hdr[4:6], uint16(len(column)))
						meta = append(meta, hdr[:]...)
						meta = append(meta, column...)
						var data []byte
						data = append(data, 0)
						var vlb [4]byte
						binary.LittleEndian.PutUint32(vlb[:], 1)
						data = append(data, vlb[:]...)
						data = append(data, 't')
						reply = sqlzap.EncodeResponse(0, 1, 1, "", meta, data)
					} else {
						reply = sqlzap.EncodeResponse(0, 0, 1, "", nil, nil)
					}
					if _, err := conn.Write(reply); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	t.Setenv("SQL_ZAP_TLS_CERT", cliCert)
	t.Setenv("SQL_ZAP_TLS_KEY", cliKey)
	t.Setenv("SQL_ZAP_TLS_CA", caPath)
	t.Setenv(locus.SkipBootMigrateEnv, "true")

	addr := "sql+pq://" + rawLn.Addr().String() + "/iam?server_name=hanzo-pq-zap.internal"
	db, err := openSQL("sql", addr)
	if err != nil {
		t.Fatalf("openSQL(sql, %q): %v", addr, err)
	}
	defer db.Close()

	mu.Lock()
	defer mu.Unlock()
	if !sawIdentity || len(seenOps) == 0 || seenOps[0] != sqlzap.OpSQLQuery {
		t.Fatal("expected a read-only identity query before IAM schema access")
	}
	if len(seenOps) == 0 {
		t.Fatal("expected native binary SQL ZAP frames when opening IAM_SQL_ADDR=sql+pq://...")
	}
	for _, op := range seenOps {
		if op == 1 {
			t.Fatal("observed legacy JSON-in-ZAP frame (type=1); want native binary SQL ZAP opcodes (0x10..0x15) only")
		}
		if op < sqlzap.OpSQLQuery || op > sqlzap.OpSQLPing {
			t.Fatalf("unexpected opcode 0x%02x; want 0x10..0x15", op)
		}
	}
}
