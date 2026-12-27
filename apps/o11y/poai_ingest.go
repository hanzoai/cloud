// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	ds "github.com/hanzo-ds/go"
	"hanzo.ai/cloud/internal/host"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"hanzo.ai/o11y/pkg/poaireceipt"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const (
	poaiIngestPath     = o11yPrefix + "/poai/ingest"
	poaiOpWriteTimeout = 5 * time.Second
)

func init() {
	spec.Describe(poaiIngestPath, http.MethodPost,
		"Ingest verified Proof-of-AI compute receipts, epoch commitments, and settlements",
		"Accepts canonical JSON ingest frames (`{\"table\":\"event.compute_receipt\"|"+
			"\"event.poai_epoch_commitment\"|\"event.poai_settlement\",\"row\":{...}}`) "+
			"and writes them to the unified Hanzo Datastore event plane via "+
			"`hanzo.ai/o11y/pkg/poaireceipt.IngestHandler`.\n\n"+
			"Authenticated and fail-closed: callers must present a validated Hanzo IAM "+
			"principal (an org-scoped credential or platform SuperAdmin), and any "+
			"compute receipt claiming `verified: true` is independently re-verified "+
			"against its FIPS 204 ML-DSA-65 signature and optional node/model registries "+
			"before landing. Tampered or unauthorized receipts are rejected with 422 "+
			"Unprocessable Entity; an uninitialized datastore sink fails closed with 503.")
}

var (
	poaiIngestMu sync.RWMutex
	poaiSink     poaireceipt.Sink
)

// datastorePoAISink wraps poaireceipt.Writer so schema DDL is ensured once
// (retrying lazily if Datastore was briefly unavailable at boot) and landed
// rows are reported through cloud's row counter.
type datastorePoAISink struct {
	writer *poaireceipt.Writer

	schemaMu    sync.Mutex
	schemaReady bool
}

func newDatastorePoAISink(conn ds.Conn) *datastorePoAISink {
	return &datastorePoAISink{writer: poaireceipt.NewWriter(conn)}
}

func (s *datastorePoAISink) ensureSchema(ctx context.Context) error {
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	if s.schemaReady {
		return nil
	}
	if err := s.writer.EnsureSchema(ctx); err != nil {
		return err
	}
	s.schemaReady = true
	return nil
}

func (s *datastorePoAISink) WriteReceipt(ctx context.Context, row poaireceipt.ComputeReceiptRow) error {
	if err := s.ensureSchema(ctx); err != nil {
		return err
	}
	if err := s.writer.WriteReceipt(ctx, row); err != nil {
		return err
	}
	host.ObserveRows(poaireceipt.DBName+"."+poaireceipt.TableComputeReceipt, 1)
	return nil
}

func (s *datastorePoAISink) WriteCommitment(ctx context.Context, row poaireceipt.EpochCommitmentRow) error {
	if err := s.ensureSchema(ctx); err != nil {
		return err
	}
	if err := s.writer.WriteCommitment(ctx, row); err != nil {
		return err
	}
	host.ObserveRows(poaireceipt.DBName+"."+poaireceipt.TableEpochCommitment, 1)
	return nil
}

func (s *datastorePoAISink) WriteSettlement(ctx context.Context, row poaireceipt.SettlementRow) error {
	if err := s.ensureSchema(ctx); err != nil {
		return err
	}
	if err := s.writer.WriteSettlement(ctx, row); err != nil {
		return err
	}
	host.ObserveRows(poaireceipt.DBName+"."+poaireceipt.TableSettlement, 1)
	return nil
}

// installPoAISink wires the native Datastore writer behind /v1/o11y/poai/ingest
// and registers the process-wide sdk.SetPoAIReceiptSink adapter so every
// succeeded billable/compute zip op (and verified community PoAI receipt)
// records into event.compute_receipt.
func installPoAISink(conn ds.Conn, log luxlog.Logger) {
	if conn == nil {
		return
	}
	s := newDatastorePoAISink(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := s.ensureSchema(ctx)
	cancel()
	if err != nil && log != nil {
		log.Warn("poai ingest schema init deferred; will retry on first write", "err", err)
	}
	bindPoAISink(s, log)
}

// bindPoAISink attaches s as the active o11y PoAI sink and registers (or
// clears, when s is nil) the corresponding cloud.SetPoAIReceiptSink adapter.
func bindPoAISink(s poaireceipt.Sink, log luxlog.Logger) {
	poaiIngestMu.Lock()
	poaiSink = s
	poaiIngestMu.Unlock()
	if s == nil {
		cloud.SetPoAIReceiptSink(nil)
		return
	}
	cloud.SetPoAIReceiptSink(makePoAIOpSinkAdapter(log))
}

// clearPoAISink detaches the Datastore writer and clears the process-wide PoAI
// op receipt sink during shutdown so in-flight requests fail closed with 503
// and no queued op receipt touches a closing connection.
func clearPoAISink() {
	bindPoAISink(nil, nil)
}

func currentPoAISink() poaireceipt.Sink {
	poaiIngestMu.RLock()
	defer poaiIngestMu.RUnlock()
	return poaiSink
}

func makePoAIOpSinkAdapter(log luxlog.Logger) cloud.PoAIReceiptSink {
	return func(ctx context.Context, rec cloud.ComputeOpReceipt) {
		sink := currentPoAISink()
		if sink == nil {
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}
		row := computeOpReceiptToRow(rec, strings.TrimSpace(env.Or("O11Y_POAI_NETWORK", "")))
		wctx, cancel := context.WithTimeout(ctx, poaiOpWriteTimeout)
		defer cancel()
		if err := sink.WriteReceipt(wctx, row); err != nil && log != nil {
			log.Warn("poai compute-op receipt write failed",
				"op", rec.OperationID,
				"claim_id", row.ClaimID,
				"err", err,
			)
		}
	}
}

func computeOpClaimDigest(rec cloud.ComputeOpReceipt, emitted time.Time) (claimID string, digestHex string) {
	h := sha256.New()
	for _, part := range []string{
		"hanzo-poai-op-claim-v1",
		strings.TrimSpace(rec.OperationID),
		strings.TrimSpace(rec.Method),
		strings.TrimSpace(rec.Path),
		hex.EncodeToString(rec.SchemaHash[:]),
		strings.TrimSpace(rec.Org),
		strings.TrimSpace(rec.Actor),
		strconv.FormatInt(rec.DurationMs, 10),
		strings.TrimSpace(rec.Status),
		strconv.FormatInt(emitted.UTC().UnixNano(), 10),
		strings.TrimSpace(rec.ReceiptID),
		strings.TrimSpace(rec.NodeID),
		strings.TrimSpace(rec.Nonce),
		strings.TrimSpace(rec.PayloadSHA256),
	} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	digestHex = hex.EncodeToString(h.Sum(nil))
	return "claim-" + digestHex[:32], digestHex
}

func computeOpReceiptToRow(rec cloud.ComputeOpReceipt, defaultNetwork string) poaireceipt.ComputeReceiptRow {
	emitted := rec.EmittedAt.UTC()
	if emitted.IsZero() {
		emitted = time.Now().UTC()
	}

	claimID, digestHex := computeOpClaimDigest(rec, emitted)

	network := strings.TrimSpace(rec.Network)
	if network == "" {
		network = strings.TrimSpace(defaultNetwork)
	}
	if network == "" {
		network = "cloud"
	}

	epoch := rec.Epoch
	if epoch == 0 {
		epoch = uint32(emitted.Year()*10000 + int(emitted.Month())*100 + emitted.Day())
	}

	receiptID := strings.TrimSpace(rec.ReceiptID)
	if receiptID == "" {
		receiptID = "rcpt-" + digestHex[:16]
	}

	payloadSHA := strings.TrimSpace(rec.PayloadSHA256)
	if payloadSHA == "" {
		payloadSHA = digestHex
	}

	nodeID := strings.TrimSpace(rec.NodeID)
	if nodeID == "" {
		nodeID = "cloud-host"
	}

	workloadID := strings.TrimSpace(rec.WorkloadID)
	if workloadID == "" {
		workloadID = strings.TrimSpace(rec.OperationID)
	}
	if workloadID == "" {
		workloadID = strings.TrimSpace(rec.Method) + ":" + strings.TrimSpace(rec.Path)
	}

	model := strings.TrimSpace(rec.Model)
	if model == "" {
		model = strings.TrimSpace(rec.Path)
	}
	if model == "" {
		model = workloadID
	}

	modelHash := strings.TrimSpace(rec.ModelHash)
	if modelHash == "" {
		modelHash = hex.EncodeToString(rec.SchemaHash[:])
	}

	sigAlg := strings.TrimSpace(rec.SigAlg)
	if sigAlg == "" {
		sigAlg = "zip-op-v1"
	}

	nonce := strings.TrimSpace(rec.Nonce)
	if nonce == "" {
		nonce = claimID
	}

	var computeMs uint64
	if rec.DurationMs > 0 {
		computeMs = uint64(rec.DurationMs)
	}

	user := strings.TrimSpace(rec.Actor)
	if user == "" {
		user = strings.TrimSpace(rec.Org)
	}
	provider := strings.TrimSpace(rec.NodeID)
	if provider == "" {
		provider = strings.TrimSpace(rec.Org)
	}
	if provider == "" {
		provider = "hanzo-cloud"
	}

	return poaireceipt.ComputeReceiptRow{
		IngestedAtUnix: emitted.Unix(),
		Network:        network,
		Epoch:          epoch,
		ClaimID:        claimID,
		ReceiptLeaf:    payloadSHA,
		Verified:       rec.Verified,
		User:           user,
		Provider:       provider,
		Requests:       1,
		Receipt: poaireceipt.ComputeReceipt{
			Version:       poaireceipt.ReceiptVersion,
			SigAlg:        sigAlg,
			ReceiptID:     receiptID,
			NodeID:        nodeID,
			Network:       network,
			WorkloadID:    workloadID,
			Model:         model,
			ModelHash:     modelHash,
			InputTokens:   rec.InputTokens,
			OutputTokens:  rec.OutputTokens,
			ComputeMs:     computeMs,
			Epoch:         epoch,
			IssuedAtUnix:  emitted.Unix(),
			Nonce:         nonce,
			PayloadSHA256: payloadSHA,
		},
	}
}

type poaiIngestConfig struct {
	network        string
	allowedNodes   map[string]string
	approvedModels map[string]string
}

func loadPoAIIngestConfig() (poaiIngestConfig, error) {
	cfg := poaiIngestConfig{
		network: strings.TrimSpace(env.Or("O11Y_POAI_NETWORK", "")),
	}
	if raw := strings.TrimSpace(env.Or("O11Y_POAI_ALLOWED_NODES", "")); raw != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return poaiIngestConfig{}, fmt.Errorf("O11Y_POAI_ALLOWED_NODES: %w", err)
		}
		cfg.allowedNodes = m
	}
	if raw := strings.TrimSpace(env.Or("O11Y_POAI_APPROVED_MODELS", "")); raw != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return poaiIngestConfig{}, fmt.Errorf("O11Y_POAI_APPROVED_MODELS: %w", err)
		}
		cfg.approvedModels = m
	}
	return cfg, nil
}

// mountPoAIIngest registers POST /v1/o11y/poai/ingest on the o11y app router
// before module.Use(a) so PoAI compute receipts, epoch commitments, and
// settlements land on the unified event plane through poaireceipt.IngestHandler.
func mountPoAIIngest(a *zip.App) {
	g := a.Group(o11yPrefix)
	g.Raw(http.MethodPost, "/poai/ingest", poaiIngestHandler)
}

// poaiIngestHandler authenticates the caller via the cloud identity boundary,
// fails closed when the Datastore sink or registry configuration is invalid,
// and delegates verbatim to poaireceipt.IngestHandler.
func poaiIngestHandler(c *zip.Ctx) error {
	if !principal.Validated(c) {
		return principal.Refused(c)
	}
	if _, ok := principal.Org(c); !ok && !principal.Super(c) {
		return principal.Refused(c)
	}

	sink := currentPoAISink()
	if sink == nil {
		return zip.Errorf(http.StatusServiceUnavailable, "poai ingest datastore not initialized")
	}

	cfg, err := loadPoAIIngestConfig()
	if err != nil {
		luxlog.Default().New("subsystem", "o11y-poai-ingest").Error("invalid poai ingest policy config; failing closed", "err", err)
		return zip.Errorf(http.StatusServiceUnavailable, "poai ingest policy misconfigured")
	}

	h := poaireceipt.IngestHandler(sink, cfg.network, cfg.allowedNodes, cfg.approvedModels)

	req, err := http.NewRequestWithContext(c.Context(), http.MethodPost, poaiIngestPath, bytes.NewReader(c.Body()))
	if err != nil {
		return zip.ErrBadRequest(err.Error())
	}
	req.RequestURI = poaiIngestPath
	req.Host = c.Host()
	req.RemoteAddr = c.Fiber().RequestCtx().RemoteAddr().String()
	c.Fiber().Request().Header.VisitAll(func(name, value []byte) {
		req.Header.Add(string(name), string(value))
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := c.Fiber().Response()
	for name, values := range rec.Header() {
		if strings.EqualFold(name, "Content-Length") {
			continue
		}
		for _, v := range values {
			res.Header.Add(name, v)
		}
	}
	return c.Bytes(rec.Code, rec.Body.Bytes())
}
