// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	ds "github.com/hanzo-ds/go"
	zaplogreceiver "hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zappqtls"
	zapreceiver "hanzo.ai/o11y/pkg/zapreceiver"
	luxlog "lux.network/log"
	"zap-proto.io/zip"

	dsdriver "hanzo.ai/cloud/internal/driver/datastore"
	"hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

type datastoreSink struct {
	conn ds.Conn
	zap  *dsdriver.ZAPClient
}

// planeSinkDSN resolves the datastore endpoint for plane ingest, honoring an
// explicit O11Y_DATASTORE_ZAP_DSN ahead of O11Y_DATASTORE_DSN /
// O11Y_TELEMETRYSTORE_DATASTORE_DSN.
func planeSinkDSN() string {
	if z := strings.TrimSpace(env.Or("O11Y_DATASTORE_ZAP_DSN", "")); z != "" {
		return z
	}
	return embeddedDSN()
}

// newDatastoreSink opens (and pings) the Datastore connection from the DSN.
// O11Y_DATASTORE_ZAP_DSN, zap*:// DSNs, and canonical internal Hanzo Datastore
// endpoints (datastore.zt, datastore.hanzo.svc*, :9996) speak Pure-PQ mTLS 1.3
// ZAP (:9996) by default; loopback/dev DSNs keep github.com/hanzo-ds/go (and
// fail closed when HANZO_ZAP_REQUIRE_PQ=true without TLS).
func newDatastoreSink(ctx context.Context, dsn string) (*datastoreSink, error) {
	origDSN := strings.TrimSpace(dsn)
	if z := strings.TrimSpace(env.Or("O11Y_DATASTORE_ZAP_DSN", "")); z != "" {
		if promoted, ok := dsdriver.InternalZAPEndpoint(z); ok {
			dsn = promoted
		} else {
			dsn = z
		}
	}
	if zapDSN, ok := dsdriver.InternalZAPEndpoint(dsn); ok {
		zc, err := dsdriver.OpenZAP(zapDSN)
		if err != nil {
			return nil, fmt.Errorf("open datastore zap: %w", err)
		}
		if err := zc.Ping(ctx); err != nil {
			_ = zc.Close()
			canFallback := origDSN != "" && !dsdriver.IsZAPURL(origDSN) &&
				(!cloudzt.RequirePQ() || dsdriver.IsSecureAddr(origDSN))
			if !dsdriver.IsQueryIDEmptyErr(err) || !canFallback {
				return nil, fmt.Errorf("ping datastore zap: %w", err)
			}
			dsn = origDSN
		} else {
			return &datastoreSink{conn: zc.DriverConn(), zap: zc}, nil
		}
	}
	opt, err := dsdriver.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse datastore dsn: %w", err)
	}
	conn, err := ds.Open(opt)
	if err != nil {
		return nil, fmt.Errorf("open datastore: %w", err)
	}
	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ping datastore: %w", err)
	}
	return &datastoreSink{conn: conn}, nil
}

// Insert writes rows to a table as ONE prepared batch. table is stated
// FULLY QUALIFIED by every caller (event.span, event.log): the DSN names no
// database, so an unqualified name would silently address `default`.
func (s *datastoreSink) Insert(ctx context.Context, table string, columns []string, rows [][]any) error {
	if s.zap != nil {
		if _, err := s.zap.InsertRows(ctx, table, columns, rows); err != nil {
			return err
		}
		host.ObserveRows(table, len(rows))
		return nil
	}
	query := "INSERT INTO " + table + " (" + strings.Join(columns, ", ") + ")"
	batch, err := s.conn.PrepareBatch(ctx, query)
	if err != nil {
		return fmt.Errorf("prepare batch: %w", err)
	}
	for _, row := range rows {
		if err := batch.Append(row...); err != nil {
			return fmt.Errorf("append row: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return err
	}
	host.ObserveRows(table, len(rows))
	return nil
}

// Close releases the underlying connection.
func (s *datastoreSink) Close() error {
	if s.zap != nil {
		return s.zap.Close()
	}
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

// runtimeDir is the directory this pod's sockets live in — the SAME one the
// call plane binds, so telemetry and calls share one answer to "where do our
// sockets go" instead of each keeping its own.
func runtimeDir() string {
	sock := zip.SocketPath("o11y")
	if sock == "" {
		return ""
	}
	dir := filepath.Dir(sock)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	return dir
}

func spanHandler(who sender, id Identify, write func(context.Context, [][]any) error) zapreceiver.Handler {
	return func(ctx context.Context, b *zapreceiver.SpanBatch) error {
		if err := who.spans(b, id); err != nil {
			return err
		}
		return write(ctx, spanRowsOf(b))
	}
}

func (ps *planeSink) logHandler(log luxlog.Logger, who sender, id Identify) zaplogreceiver.Handler {
	return func(ctx context.Context, b *zaplogreceiver.LogBatch) error {
		if err := who.logs(b, id); err != nil {
			return err
		}
		rows := logRowsOf(b)
		if len(rows) == 0 {
			return nil
		}
		ps.rememberResource(ctx, log, logResourceRowsOf(b, time.Now().UTC()))
		return ps.logs.add(ctx, rows)
	}
}

// listen registers span and log ZAP handlers on the primary :9653 Pure-PQ ZAP
// server and opens in-pod Unix sockets. Standalone :4317/:4318 TCP listeners
// stay disabled by default unless explicitly opted-in via O11Y_OTLP_LISTEN or
// O11Y_ZAP_ADDR.
func (ps *planeSink) listen(log luxlog.Logger) {
	id := iamIdentify(cloud.NewTokenValidator("", nil))
	ps.registerZAPMux(log, id)
	spanAddr := planeSpanTCPListen()
	logAddr := planeLogTCPListen()
	if spanAddr != "" || logAddr != "" {
		tlsCfg, err := zappqtls.ServerConfigFromEnv()
		if err != nil {
			log.Warn("plane ingest legacy TCP listeners disabled: invalid PQ mTLS config", "err", err)
		} else {
			ps.listenTCP(log, spanAddr, logAddr, tlsCfg, id)
		}
	}
	if run := runtimeDir(); run != "" {
		ps.listenHostSockets(log, run, id)
	}
}

// listenTCP binds the span and log ZAP receivers directly on TCP using the
// same Go 1.27.1 TLS 1.3 Pure-PQ mTLS path as zapmetricreceiver (:4319).
func (ps *planeSink) listenTCP(log luxlog.Logger, spanAddr, logAddr string, tlsCfg *tls.Config, id Identify) {
	who := senderNetwork
	if tlsCfg != nil && tlsCfg.ClientAuth == tls.RequireAndVerifyClientCert {
		who = senderMesh
		ps.pqMTLS = true
	}
	if spanAddr != "" {
		rcv, err := zapreceiver.New(zapreceiver.Config{
			Listen:        spanAddr,
			RequirePurePQ: true,
			NodeID:        "cloud-o11y-plane",
			TLS:           tlsCfg,
			Logger:        slog.Default(),
			OnBatch: spanHandler(who, id, func(ctx context.Context, rows [][]any) error {
				return ps.insertSpans(ctx, log, rows)
			}),
		})
		if err != nil {
			log.Warn("plane ingest failed to listen", "wire", "spans", "listen", spanAddr, "pq_mtls", tlsCfg != nil, "err", err)
		} else {
			ps.stops = append(ps.stops, rcv.Stop)
			log.Info("o11y zap span receiver listening", "listen", spanAddr, "nodeID", "cloud-o11y-plane", "pq_mtls", tlsCfg != nil)
		}
	}
	if logAddr != "" {
		rcv, err := zaplogreceiver.New(zaplogreceiver.Config{
			Listen:        logAddr,
			RequirePurePQ: true,
			NodeID:        "cloud-o11y-plane",
			TLS:           tlsCfg,
			Logger:        slog.Default(),
			OnBatch:       ps.logHandler(log, who, id),
		})
		if err != nil {
			log.Warn("plane ingest failed to listen", "wire", "logs", "listen", logAddr, "pq_mtls", tlsCfg != nil, "err", err)
		} else {
			ps.stops = append(ps.stops, rcv.Stop)
			log.Info("o11y zap log receiver listening", "listen", logAddr, "nodeID", "cloud-o11y-plane", "pq_mtls", tlsCfg != nil)
		}
	}
}

// listenHostSockets opens the same-pod unix socket ears gated by SO_PEERCRED.
func (ps *planeSink) listenHostSockets(log luxlog.Logger, run string, id Identify) {
	dir, err := os.MkdirTemp("", "plane-")
	if err != nil {
		log.Warn("plane host socket ingest not started: no private directory", "err", err)
		return
	}
	ps.private = dir
	admit := admitHost(log)
	ear := func(wire, public string) {
		private := filepath.Join(dir, wire+"-host.sock")
		var stop func()
		switch wire {
		case "spans":
			rcv, err := zapreceiver.New(zapreceiver.Config{
				Listen: private,
				NodeID: "cloud-o11y-plane",
				OnBatch: spanHandler(senderHost, id, func(ctx context.Context, rows [][]any) error {
					return ps.insertSpans(ctx, log, rows)
				}),
			})
			if err != nil {
				log.Warn("plane ingest failed to start", "wire", wire, "sender", senderHost.String(), "err", err)
				return
			}
			stop = rcv.Stop
		default:
			rcv, err := zaplogreceiver.New(zaplogreceiver.Config{
				Listen:  private,
				NodeID:  "cloud-o11y-plane",
				OnBatch: ps.logHandler(log, senderHost, id),
			})
			if err != nil {
				log.Warn("plane ingest failed to start", "wire", wire, "sender", senderHost.String(), "err", err)
				return
			}
			stop = rcv.Stop
		}
		g, err := newRelay(public, private, admit, log)
		if err != nil {
			stop()
			log.Warn("plane ingest failed to listen", "wire", wire, "listen", public, "err", err)
			return
		}
		ps.stops = append(ps.stops, g.Close, stop)
	}
	ear("spans", filepath.Join(run, planeSpanSocketName))
	ear("logs", filepath.Join(run, planeLogSocketName))
}
