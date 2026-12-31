package cloud

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// ComputeOpReceipt is the structured PoAI compute-operation receipt emitted via
// zip's App.OnResult hook for succeeded billable or compute operations, or
// forwarded directly after cryptographic verification (e.g. ML-DSA-65 community
// work receipts).
type ComputeOpReceipt struct {
	OperationID string    `json:"operation_id"`
	Method      string    `json:"method"`
	Path        string    `json:"path"`
	SchemaHash  [32]byte  `json:"schema_hash"`
	Org         string    `json:"org"`
	Actor       string    `json:"actor"`
	DurationMs  int64     `json:"duration_ms"`
	Status      string    `json:"status"`
	EmittedAt   time.Time `json:"emitted_at"`

	// Optional canonical PoAI v1 attestation fields populated when forwarding
	// cryptographically verified receipts (such as FIPS 204 ML-DSA-65 community
	// compute receipts).
	ReceiptID     string `json:"receipt_id,omitempty"`
	NodeID        string `json:"node_id,omitempty"`
	Network       string `json:"network,omitempty"`
	WorkloadID    string `json:"workload_id,omitempty"`
	Model         string `json:"model,omitempty"`
	ModelHash     string `json:"model_hash,omitempty"`
	InputTokens   uint64 `json:"input_tokens,omitempty"`
	OutputTokens  uint64 `json:"output_tokens,omitempty"`
	Epoch         uint32 `json:"epoch,omitempty"`
	Nonce         string `json:"nonce,omitempty"`
	PayloadSHA256 string `json:"payload_sha256,omitempty"`
	SigAlg        string `json:"sig_alg,omitempty"`
	Verified      bool   `json:"verified,omitempty"`
}

// PoAIReceiptSink consumes structured compute-op receipts emitted asynchronously
// after succeeded billable/compute operations.
type PoAIReceiptSink func(ctx context.Context, receipt ComputeOpReceipt)

type poaiReceiptWork struct {
	ctx     context.Context
	sink    PoAIReceiptSink
	receipt ComputeOpReceipt
}

const (
	poaiReceiptDomain = "zip/op-schema/v1"
	poaiDispatchCap   = 1024
)

var (
	poaiSinkPtr     atomic.Pointer[PoAIReceiptSink]
	poaiDispatchCh  = make(chan poaiReceiptWork, poaiDispatchCap)
	poaiWorkerStart sync.Once
)

// SetPoAIReceiptSink installs (or clears, when nil) the process-wide sink that
// receives structured PoAI receipts for succeeded billable/compute operations.
// When nil, EmitPoAIReceipt exits after a single atomic load with zero overhead.
func SetPoAIReceiptSink(sink PoAIReceiptSink) {
	if sink == nil {
		poaiSinkPtr.Store(nil)
		return
	}
	s := sink
	poaiSinkPtr.Store(&s)
}

// CurrentPoAIReceiptSink returns the currently installed PoAI receipt sink, or nil.
func CurrentPoAIReceiptSink() PoAIReceiptSink {
	p := poaiSinkPtr.Load()
	if p == nil {
		return nil
	}
	return *p
}

// ComputeOpSchemaHash computes a deterministic SHA-256 operation digest binding
// (Method, Path, OperationID) for receipt attribution.
func ComputeOpSchemaHash(op zip.Op) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(poaiReceiptDomain))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(op.Method))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(op.Path))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(op.OperationID))
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func startPoAIWorker() {
	go func() {
		for w := range poaiDispatchCh {
			func() {
				defer func() { _ = recover() }()
				w.sink(w.ctx, w.receipt)
			}()
		}
	}()
}

func enqueuePoAIReceipt(ctx context.Context, sink PoAIReceiptSink, rec ComputeOpReceipt) {
	if ctx == nil {
		ctx = context.Background()
	} else {
		ctx = context.WithoutCancel(ctx)
	}
	poaiWorkerStart.Do(startPoAIWorker)
	select {
	case poaiDispatchCh <- poaiReceiptWork{
		ctx:     ctx,
		sink:    sink,
		receipt: rec,
	}:
	default:
		// Non-blocking: never stall callers if the receipt sink is saturated.
	}
}

// DispatchPoAIReceipt delivers a pre-built structured PoAI receipt (such as a
// cryptographically verified FIPS 204 ML-DSA-65 community work receipt) to the
// process-wide PoAI receipt sink on the bounded non-blocking worker.
//
// Zero-overhead when no sink is registered; strictly non-blocking and panic-safe.
func DispatchPoAIReceipt(ctx context.Context, rec ComputeOpReceipt) {
	sink := CurrentPoAIReceiptSink()
	if sink == nil {
		return
	}
	if rec.EmittedAt.IsZero() {
		rec.EmittedAt = time.Now().UTC()
	}
	if rec.Status == "" {
		rec.Status = "ok"
	}
	enqueuePoAIReceipt(ctx, sink, rec)
}

// poaiQuietPrefixes are planes under /v1/ai whose reads compute nothing. Their
// writes are receipted by the rule above the prefix lists.
var poaiQuietPrefixes = []string{"/v1/ai/engine", "/v1/ai/models", "/v1/ai/prompts", "/v1/ai/serving"}

// poaiComputePrefixes names compute/AI/network/device/settlement surfaces whose
// succeeded ops emit PoAI compute receipts even when downstream-metered.
var poaiComputePrefixes = []string{
	"/v1/compute/",
	"/v1/ai/",
	"/v1/network/",
	"/v1/devices/",
	"/v1/sandbox/",
	"/v1/workflow/",
	"/v1/agent/",
	"/v1/studio/",
	"/v1/x402/",
}

func isPoAIReceiptOp(op zip.Op) bool {
	p := op.Path
	if p == "" || p == "/health" || p == "/healthz" || p == "/readyz" || p == "/metrics" || strings.HasSuffix(p, "/health") {
		return false
	}
	if DefaultPrice(op.Method, p) > 0 || Consumes(op.Method, p) {
		return true
	}
	for _, prefix := range poaiQuietPrefixes {
		if PathUnder(p, prefix) {
			return false
		}
	}
	for _, prefix := range poaiComputePrefixes {
		if PathUnder(p, prefix) {
			return true
		}
	}
	return false
}

// EmitPoAIReceipt is the zip App.OnResult hook that emits a structured PoAI
// compute-op receipt for succeeded billable/compute operations.
//
// Zero-overhead when no sink is registered; skips failed operations; strictly
// non-blocking (bounded channel dispatch, dropping rather than stalling callers).
func EmitPoAIReceipt(ctx context.Context, op zip.Op, err error) {
	if err != nil {
		return
	}
	sink := CurrentPoAIReceiptSink()
	if sink == nil {
		return
	}
	if !isPoAIReceiptOp(op) {
		return
	}

	who := Who(ctx)
	org, actor := who.Org, who.User
	var durationMs int64
	if c, live := Request(ctx); live {
		if org == "" {
			if o, ok := principal.Org(c); ok {
				org = o
			}
		}
		if actor == "" {
			actor = strings.TrimSpace(c.User())
		}
		if started := c.Fiber().RequestCtx().Time(); !started.IsZero() {
			if d := time.Since(started).Milliseconds(); d >= 0 {
				durationMs = d
			}
		}
	}
	if org == "" {
		if o, ok := principal.OrgFrom(ctx); ok {
			org = o
		}
	}
	if actor == "" {
		if s, ok := principal.SubjectFrom(ctx); ok {
			actor = s
		}
	}

	rec := ComputeOpReceipt{
		OperationID: op.OperationID,
		Method:      op.Method,
		Path:        op.Path,
		SchemaHash:  ComputeOpSchemaHash(op),
		Org:         org,
		Actor:       actor,
		DurationMs:  durationMs,
		Status:      "ok",
		EmittedAt:   time.Now().UTC(),
	}

	enqueuePoAIReceipt(ctx, sink, rec)
}
