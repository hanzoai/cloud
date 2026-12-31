// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package o11y

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/pubsub/zapstream"
	luxlog "lux.network/log"
)

const (
	o11yStreamSpans   = "o11y.spans"
	o11yStreamLogs    = "o11y.logs"
	o11yStreamMetrics = "o11y.metrics"

	o11yConsumerSpans   = "o11y-datastore-spans"
	o11yConsumerLogs    = "o11y-datastore-logs"
	o11yConsumerMetrics = "o11y-datastore-metrics"

	defaultO11yZapDBEndpoint = "unix:///run/hanzo/zapdb.sock"
)

func init() {
	gob.Register(time.Time{})
	gob.Register(map[string]string{})
}

// zapdbIngestEnabled reports whether durable Hanzo Streams (ZapDB 0x05)
// buffering is enabled for o11y ingest via O11Y_INGEST_BACKEND=zapdb-streams.
func zapdbIngestEnabled() bool {
	return strings.EqualFold(env.First("O11Y_INGEST_BACKEND", "CLOUD_O11Y_INGEST_BACKEND"), "zapdb-streams")
}

// resolveO11yZapDBEndpoint resolves the ZapDB 0x05 endpoint for durable o11y
// Hanzo Streams buffering.
func resolveO11yZapDBEndpoint() string {
	if ep := env.First("HANZO_ZAPDB_ENDPOINT", "CLOUD_ZAPDB_ENDPOINT"); ep != "" {
		return ep
	}
	if csv := env.First("HANZO_QUASAR_ZAP_ENDPOINTS", "QUASAR_ZAP_ENDPOINTS"); csv != "" {
		for _, part := range strings.Split(csv, ",") {
			if ep := strings.TrimSpace(part); ep != "" {
				return ep
			}
		}
	}
	return defaultO11yZapDBEndpoint
}

func encodePlaneRows(rows [][]any) ([]byte, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(rows); err != nil {
		return nil, fmt.Errorf("o11y zapdb encode rows: %w", err)
	}
	return buf.Bytes(), nil
}

func decodePlaneRows(raw []byte) ([][]any, error) {
	var rows [][]any
	if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&rows); err != nil {
		return nil, fmt.Errorf("o11y zapdb decode rows: %w", err)
	}
	return rows, nil
}

func encodeMetricBatches(batches []*zapmetricreceiver.MetricBatch) ([]byte, error) {
	raw, err := json.Marshal(batches)
	if err != nil {
		return nil, fmt.Errorf("o11y zapdb encode metric batches: %w", err)
	}
	return raw, nil
}

func decodeMetricBatches(raw []byte) ([]*zapmetricreceiver.MetricBatch, error) {
	var batches []*zapmetricreceiver.MetricBatch
	if err := json.Unmarshal(raw, &batches); err != nil {
		return nil, fmt.Errorf("o11y zapdb decode metric batches: %w", err)
	}
	return batches, nil
}

// zapStreamRelay durably buffers telemetry batches in Hanzo Streams (ZapDB 0x05)
// via STREAM_APPEND (<0.1ms on 0600 UDS) and drains them into Hanzo Datastore
// via STREAM_WAIT broadcast subscribe + STREAM_ACK + STREAM_TRIM so zero rows
// drop when Datastore restarts.
type zapStreamRelay struct {
	client   *zapstream.Client
	stream   string
	consumer string
	flush    func(context.Context, []byte) error
	log      luxlog.Logger

	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newZapStreamRelay(
	client *zapstream.Client,
	stream, consumer string,
	flush func(context.Context, []byte) error,
	log luxlog.Logger,
) *zapStreamRelay {
	ctx, cancel := context.WithCancel(context.Background())
	r := &zapStreamRelay{
		client:   client,
		stream:   stream,
		consumer: consumer,
		flush:    flush,
		log:      log,
		cancel:   cancel,
	}
	r.wg.Add(1)
	go r.run(ctx)
	return r
}

func (r *zapStreamRelay) enqueue(ctx context.Context, payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	_, err := r.client.Append(ctx, r.stream, payload)
	return err
}

func (r *zapStreamRelay) run(ctx context.Context) {
	defer r.wg.Done()
	backoff := 250 * time.Millisecond
	const maxBackoff = 5 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}
		err := r.client.Subscribe(ctx, r.stream, r.consumer, func(hctx context.Context, msg zapstream.Message) error {
			flushCtx, cancel := context.WithTimeout(hctx, rowFlushTimeout)
			ferr := r.flush(flushCtx, msg.Payload)
			cancel()
			if ferr != nil {
				// Return without STREAM_ACK so the batch is redelivered once
				// Hanzo Datastore recovers.
				return ferr
			}
			backoff = 250 * time.Millisecond
			// Reclaim previously acknowledged stream history (< msg.Seq).
			if msg.Seq > 1 {
				trimCtx, tcancel := context.WithTimeout(hctx, 2*time.Second)
				_ = r.client.Trim(trimCtx, r.stream, msg.Seq)
				tcancel()
			}
			return nil
		})
		if err == nil || errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return
		}
		if r.log != nil {
			r.log.Warn("o11y zapdb-streams relay backoff; retrying without dropping rows",
				"stream", r.stream, "consumer", r.consumer, "backoff", backoff, "err", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (r *zapStreamRelay) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.cancel()
	})
	r.wg.Wait()
}
