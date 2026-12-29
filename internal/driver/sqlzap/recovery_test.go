// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package sqlzap

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/orm"
)

// Exercise the same ORM cert lookup as the IAM vital probe. Complete
// initialization normally before injecting a fault into an entity lookup.
func recoveryStore(t *testing.T, handle func(*decodedReq) []byte) (*sql.DB, orm.DB, *mockSQLZAPServer) {
	t.Helper()
	pki := genMLDSAPKI(t, "hanzo-pq-zap.internal")
	t.Setenv("SQL_ZAP_TLS_CERT", pki.clientPath)
	t.Setenv("SQL_ZAP_TLS_KEY", pki.keyPath)
	t.Setenv("SQL_ZAP_TLS_CA", pki.caPath)
	srv := startMockSQLZAPServer(t, pki, func(req *decodedReq) []byte {
		if req.sql == identitySQL {
			return identityResult("t")
		}
		if strings.HasPrefix(req.sql, "SELECT data FROM ") || req.sql == "UPDATE recovery" {
			return handle(req)
		}
		if req.op == OpSQLQuery {
			return EncodeResponse(0, 1, 1, "", encodeCols([]Column{{OID: OIDBool, Name: "exists"}}), encodeRows([][]Cell{{{Value: []byte("t")}}}))
		}
		return EncodeResponse(0, 0, 0, "", nil, nil)
	})
	db, err := Open("sql+pq://" + srv.addr + "/cloud?server_name=hanzo-pq-zap.internal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := orm.AdaptSQL(db)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db, store, srv
}

func certRead(ctx context.Context, db orm.DB) error {
	return db.Get(ctx, db.NewKey("cert", "__readyz_probe__", 0, nil), &struct{}{})
}

func absent() []byte {
	return EncodeResponse(0, 1, 0, "", encodeCols([]Column{{OID: OIDText, Name: "data"}}), nil)
}

func (s *mockSQLZAPServer) connections() int { s.mu.Lock(); defer s.mu.Unlock(); return s.accepted }

func TestCanceledReadDiscardsLateReply(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	late := make(chan struct{})
	var calls atomic.Int32
	_, store, srv := recoveryStore(t, func(*decodedReq) []byte {
		if calls.Add(1) == 1 {
			cancel()
			<-late
			return absent()
		}
		return EncodeResponse(500, 0, 0, "XX000", []byte("store unavailable"), nil)
	})
	start := srv.connections()
	err := certRead(ctx, store)
	close(late)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("first lookup: %v", err)
	}
	check, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	for range 2 {
		var denied *ZAPError
		if err := certRead(check, store); !errors.As(err, &denied) || denied.State != "XX000" {
			t.Fatalf("next lookup consumed late reply: %v", err)
		}
	}
	if got := srv.connections() - start; got != 1 {
		t.Fatalf("reconnects=%d, want 1", got)
	}
}

func TestNoReplayAfterLostWriteReply(t *testing.T) {
	var writes atomic.Int32
	db, _, _ := recoveryStore(t, func(*decodedReq) []byte { writes.Add(1); return nil })
	_, err := db.ExecContext(t.Context(), "UPDATE recovery")
	if err == nil || writes.Load() != 1 {
		t.Fatalf("write count=%d, err=%v", writes.Load(), err)
	}
}

func TestReadProbeFailover(t *testing.T) {
	for _, mode := range []string{"healthy", "stall", "disconnect", "down", "rejected", "malformed", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stalled := make(chan struct{})
			defer close(stalled)
			var calls atomic.Int32
			_, store, srv := recoveryStore(t, func(*decodedReq) []byte {
				n := calls.Add(1)
				if n == 1 || mode == "down" {
					switch mode {
					case "stall":
						<-stalled
					case "disconnect", "down":
						return nil
					case "malformed":
						return []byte("HTTP")
					case "rejected":
						return EncodeResponse(403, 0, 0, "42501", []byte("permission denied"), nil)
					case "canceled":
						cancel()
						<-stalled
					}
				}
				return absent()
			})
			start := srv.connections()
			probeCtx, stop := context.WithTimeout(ctx, 900*time.Millisecond)
			defer stop()
			began := time.Now()
			err := certRead(WithReadOnlyProbe(probeCtx), store)
			elapsed := time.Since(began)
			t.Logf("%s: %s, %d requests, %d reconnects", mode, elapsed, calls.Load(), srv.connections()-start)
			wantCalls, wantReconnect := 1, 0
			switch mode {
			case "stall", "disconnect", "down":
				wantCalls, wantReconnect = 2, 1
			}
			if int(calls.Load()) != wantCalls || srv.connections()-start != wantReconnect {
				t.Fatalf("calls=%d reconnects=%d err=%v", calls.Load(), srv.connections()-start, err)
			}
			switch mode {
			case "down", "rejected", "malformed", "canceled":
				if err == nil || orm.IsNotFound(err) {
					t.Fatalf("unhealthy lookup became ready: %v", err)
				}
			default:
				if !orm.IsNotFound(err) || probeCtx.Err() != nil {
					t.Fatalf("lookup failed: %v, ctx=%v", err, probeCtx.Err())
				}
			}
		})
	}
}

func TestReadProbeNeverReplaysTx(t *testing.T) {
	var calls atomic.Int32
	db, _, srv := recoveryStore(t, func(*decodedReq) []byte { calls.Add(1); return nil })
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	start := srv.connections()
	err = tx.QueryRowContext(WithReadOnlyProbe(t.Context()), "SELECT data FROM recovery").Scan(new(string))
	if err == nil || calls.Load() != 1 || srv.connections() != start {
		t.Fatalf("query=%v attempts=%d reconnects=%d", err, calls.Load(), srv.connections()-start)
	}
	if err = tx.Commit(); err == nil {
		t.Fatal("commit after lost transaction reply succeeded")
	}
}

func TestReadProbeCancellationBeforeSendKeepsHealthyConnection(t *testing.T) {
	db, _, srv := recoveryStore(t, func(*decodedReq) []byte { return absent() })
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	start := srv.connections()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := conn.PingContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := conn.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if srv.connections() != start {
		t.Fatal("unnecessary reconnect")
	}
}

func TestUnmarkedQueryIsNeverReplayed(t *testing.T) {
	var reads atomic.Int32
	_, store, srv := recoveryStore(t, func(*decodedReq) []byte {
		if reads.Add(1) == 1 {
			return nil
		}
		return absent()
	})
	start := srv.connections()
	if err := certRead(t.Context(), store); err == nil || orm.IsNotFound(err) || reads.Load() != 1 {
		t.Fatalf("read count=%d, err=%v", reads.Load(), err)
	}
	if err := certRead(t.Context(), store); !orm.IsNotFound(err) || srv.connections() != start+1 {
		t.Fatalf("next read failed: %v, reconnects=%d", err, srv.connections()-start)
	}
}
