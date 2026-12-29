// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package postgres

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/hanzoai/pgx/v5"
	"github.com/hanzoai/pgx/v5/pgproto3"
)

// Run a real pgx TLS negotiation and read the PG startup packet, stopping before SQL.
func TestRequireTLSRetainsFileClientCertificate(t *testing.T) {
	server, pool, cert, key, root := sqlTestIdentities(t)
	opts := url.Values{
		"sslmode": {"verify-full"}, "sslcertmode": {"require"}, "sslnegotiation": {"direct"},
		"sslcert": {cert}, "sslkey": {key}, "sslrootcert": {root},
	}
	cfg, err := pgx.ParseConfig("postgres://tenant@127.0.0.1:5432,127.0.0.1:5433/cloud?" + opts.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if err := requireTLS(cfg); err != nil {
		t.Fatal(err)
	}
	for _, port := range []string{"5432", "5433"} {
		t.Run(port, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			c := cfg.Copy()
			client, raw := net.Pipe()
			defer raw.Close()
			defer client.Close()
			deadline, _ := ctx.Deadline()
			raw.SetDeadline(deadline)
			c.DialFunc = func(_ context.Context, _, addr string) (net.Conn, error) {
				if addr != "127.0.0.1:"+port {
					return nil, errors.New("skip other host")
				}
				return client, nil
			}
			done := make(chan error, 1)
			go func() {
				defer raw.Close()
				tc := tls.Server(raw, &tls.Config{
					Certificates: []tls.Certificate{server}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
					MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
					CurvePreferences: []tls.CurveID{tls.MLKEM1024}, NextProtos: []string{"postgresql"},
					SessionTicketsDisabled: true,
				})
				if err := tc.HandshakeContext(ctx); err != nil {
					done <- err
					return
				}
				st := tc.ConnectionState()
				if len(st.VerifiedChains) == 0 || st.CurveID != tls.MLKEM1024 || st.PeerCertificates[0].SignatureAlgorithm != x509.MLDSA65 {
					done <- errors.New("missing verified pure PQ client identity")
					return
				}
				msg, err := pgproto3.NewBackend(tc, tc).ReceiveStartupMessage()
				if err != nil {
					done <- err
					return
				}
				startup, ok := msg.(*pgproto3.StartupMessage)
				if !ok || startup.Parameters["user"] != "tenant" || startup.Parameters["database"] != "cloud" {
					done <- fmt.Errorf("unexpected startup %T or tenant binding", msg)
					return
				}
				done <- nil
			}()
			conn, err := pgx.ConnectConfig(ctx, c)
			if err == nil {
				conn.Close(ctx)
				t.Fatal("stub must not complete authentication")
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}
